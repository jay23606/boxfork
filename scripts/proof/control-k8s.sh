#!/bin/sh
# Proves that the API service of a Kubernetes cluster joins boxfork-control
# as one cluster, as a daemon does, on two kind clusters with gVisor and one
# test server (a plain daemon) on this machine:
#
#   a. the chart, with the values of join, on each kind cluster: its API
#      service opens the connections to one boxfork-control over HTTPS, with
#      a certificate authority from a Secret and the join token from a
#      Secret; the control service sees the two clusters and the test server
#      with the labels that their tokens fix, and no GPUs for the clusters;
#   b. the Python SDK, given only the address of the control service, puts a
#      sandbox on each cluster by its labels: kubectl on each cluster finds
#      it there, and not on the other; a placement that no cluster has makes
#      no sandbox; a GPU sandbox goes to the test server, the one cluster
#      that reports a GPU;
#   c. through the control service, on a Kubernetes cluster: commands under
#      gVisor, files, a snapshot (a SandboxSnapshot object on that cluster)
#      and a fork into 2 copies (Sandbox objects on that cluster), each copy
#      with the files;
#   d. the list of the control service has the sandboxes of all clusters;
#   e. the control service killed (SIGKILL): the sandboxes run on, on both
#      clusters (kubectl) and on the test server; a restart from the same
#      SQLite file sends each call to its cluster again, from the file;
#   f. the image of the API service refuses a join over http:// to an
#      address of another machine without --join-insecure, also when a
#      control service listens there: that control service sees no join;
#   g. a kill through the control service deletes the Sandbox objects.
#
# It prints PASS or FAIL for each check and exits 1 if one failed. It leaves
# the charts installed, joined to a control service that has stopped.
#
#   KUBECONFIG_A=... KUBECONFIG_B=... scripts/proof/control-k8s.sh
#
# With Podman, also KIND_EXPERIMENTAL_PROVIDER=podman and CONTAINER_CONNECTION.
# Make each cluster with scripts/kind-gvisor.sh; cluster B needs at least
# one worker for the node agent. Settings: CLUSTER_A and CLUSTER_B (kind
# clusters, default boxfork and boxfork2), NS (default boxfork), RELEASE
# (default bf), TAG (image tag, default dev), BUILD (no: use the images in
# the nodes), INSTALL (no: keep the charts that a run with the same STATE
# installed), STATE (a directory for the certificates, the tokens and the
# file of the control service; default a new one), HOST (the address at
# which a pod reaches this machine; default host.containers.internal or
# host.docker.internal of a node). The control service listens on
# 127.0.0.1: Podman and Docker Desktop send the traffic to HOST there.
set -u
cd "$(dirname "$0")/../.." || exit 2

CLUSTER_A="${CLUSTER_A:-boxfork}"
CLUSTER_B="${CLUSTER_B:-boxfork2}"
NS="${NS:-boxfork}"
RELEASE="${RELEASE:-bf}"
SYS="$NS-$RELEASE-system"
TAG="${TAG:-dev}"
BUILD="${BUILD:-yes}"
INSTALL="${INSTALL:-yes}"
STATE="${STATE:-$(mktemp -d)}"
[ -n "${KUBECONFIG_A:-}" ] && [ -n "${KUBECONFIG_B:-}" ] || { echo "set KUBECONFIG_A and KUBECONFIG_B to the kubeconfigs of the two kind clusters"; exit 2; }
if [ "${KIND_EXPERIMENTAL_PROVIDER:-}" = podman ]; then ENGINE=podman; else ENGINE=docker; fi
BIN="$PWD/bin"
T="$STATE"
DATA="$T/control"
FAILS=0
CTL=""
CTL2=""
LOCAL=""
pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS + 1)); }
note() { echo "      $*"; }
kubeconfig() { if [ "$1" = a ]; then echo "$KUBECONFIG_A"; else echo "$KUBECONFIG_B"; fi; }
cluster_of() { if [ "$1" = a ]; then echo "$CLUSTER_A"; else echo "$CLUSTER_B"; fi; }
# kc <a|b> args...: kubectl in the namespace of the release on that cluster.
kc() {
	k="$1"
	shift
	KUBECONFIG="$(kubeconfig "$k")" kubectl -n "$NS" "$@"
}
sdk() { python3 -I scripts/proof/sdk_cli.py "$@"; }
# name_of <a|b> <id>: the Sandbox object of a sandbox on that cluster, or
# nothing.
name_of() {
	kc "$1" get sandboxes -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.labels.boxfork\.id}{"\n"}{end}' |
		awk -v id="$2" '$2 == id { print $1 }'
}
phase_of() {
	n="$(name_of "$1" "$2")"
	[ -n "$n" ] && kc "$1" get sandbox "$n" -o jsonpath='{.status.phase}/{.status.runtime}'
}
pod_phase_of() {
	n="$(name_of "$1" "$2")"
	[ -n "$n" ] && kc "$1" get pod "$n" -o jsonpath='{.status.phase}'
}
count_sandboxes() { kc "$1" get sandboxes --no-headers 2>/dev/null | wc -l | tr -d ' '; }
ctl_get() { curl -fsS --max-time 10 --cacert "$T/ca.pem" -H "Authorization: Bearer $KEY" "$URL$1"; }
# clusters: one line for each cluster of the control service: name, labels,
# GPUs, connected, version.
clusters() {
	ctl_get /v1/clusters | python3 -I -c 'import json, sys
for c in json.load(sys.stdin)["clusters"]:
    labels = ",".join("%s=%s" % kv for kv in sorted((c.get("labels") or {}).items()))
    print(c["name"], labels, len(c.get("gpus") or []), "connected" if c["connected"] else "away", c.get("version", ""))'
}
# wait_connected <seconds> <name>...: whether each cluster is connected in
# that time.
wait_connected() {
	secs="$1"
	shift
	k=0
	while [ "$k" -lt "$secs" ]; do
		c="$(clusters 2>/dev/null)"
		all=yes
		for n in "$@"; do
			echo "$c" | grep -q "^$n .* connected " || all=no
		done
		[ "$all" = yes ] && return 0
		sleep 1
		k=$((k + 1))
	done
	return 1
}
start_control() {
	"$BIN/boxfork-control" serve --listen "127.0.0.1:$PORT" --data-dir "$DATA" \
		--tls-cert "$T/tls.pem" --tls-key "$T/tls.key" >"$T/$1" 2>&1 &
	CTL=$!
	k=0
	until curl -fsS --max-time 2 --cacert "$T/ca.pem" "$URL/v1/health" >/dev/null 2>&1; do
		k=$((k + 1))
		[ "$k" -lt 100 ] || return 1
		sleep 0.2
	done
}
cleanup() {
	[ -n "$LOCAL" ] && exec 3>&-
	for p in $CTL $CTL2; do
		kill "$p" 2>/dev/null
		wait "$p" 2>/dev/null
	done
	kc b delete pod proof-join-plain proof-reach --ignore-not-found --wait=false >/dev/null 2>&1
}
trap cleanup EXIT

if [ -z "${HOST:-}" ]; then
	node="$(kind get nodes --name "$CLUSTER_A" 2>/dev/null | head -n 1)"
	HOST="$($ENGINE exec "$node" getent hosts host.containers.internal host.docker.internal 2>/dev/null | awk 'NR == 1 { print $1 }')"
fi
[ -n "$HOST" ] || { echo "could not find the address at which a pod reaches this machine: set HOST"; exit 2; }
for c in a b; do
	KUBECONFIG="$(kubeconfig $c)" kubectl get runtimeclass gvisor gvisor-offline >/dev/null 2>&1 ||
		{ echo "cluster $(cluster_of $c) has no RuntimeClass gvisor or gvisor-offline: run scripts/kind-gvisor.sh first"; exit 2; }
done
echo "== clusters $CLUSTER_A and $CLUSTER_B; a pod reaches this machine at $HOST; state in $T"

echo "== building"
make -s control testserver >/dev/null || { echo "the binaries did not build"; exit 1; }
if [ "$BUILD" = yes ]; then
	for img in operator helper; do
		file=operator/Dockerfile
		[ "$img" = helper ] && file=operator/helper.Dockerfile
		$ENGINE build -q --build-arg VERSION="$TAG" -f "$file" -t "localhost/boxfork-$img:$TAG" . >/dev/null || { echo "the $img image did not build"; exit 1; }
		$ENGINE save -o "$T/$img.tar" "localhost/boxfork-$img:$TAG" || exit 1
		for c in a b; do
			kind load image-archive --name "$(cluster_of $c)" "$T/$img.tar" >/dev/null 2>&1 || { echo "the $img image did not load into $(cluster_of $c)"; exit 1; }
		done
	done
fi

# The certificate authority of the proof, the certificate of the control
# service for this machine and for HOST, the port and the join tokens. A
# run with the same STATE uses them again.
if [ ! -f "$T/port" ]; then
	san="IP:127.0.0.1"
	case "$HOST" in
	*[!0-9.]*) san="$san,DNS:$HOST" ;;
	*) san="$san,IP:$HOST" ;;
	esac
	openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 7 -subj "/CN=boxfork proof CA" \
		-addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" \
		-keyout "$T/ca.key" -out "$T/ca.pem" >/dev/null 2>&1 || { echo "openssl could not make the certificate authority"; exit 1; }
	openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=boxfork-control" \
		-keyout "$T/tls.key" -out "$T/tls.csr" >/dev/null 2>&1 || exit 1
	printf 'subjectAltName=%s\nbasicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=serverAuth\nauthorityKeyIdentifier=keyid\nsubjectKeyIdentifier=hash\n' "$san" >"$T/tls.ext"
	openssl x509 -req -in "$T/tls.csr" -CA "$T/ca.pem" -CAkey "$T/ca.key" -CAcreateserial -days 7 \
		-extfile "$T/tls.ext" -out "$T/tls.pem" >/dev/null 2>&1 || { echo "openssl could not make the certificate"; exit 1; }
	# make_token <cluster> <label> <label>: a token that fixes the labels.
	make_token() { "$BIN/boxfork-control" token --data-dir "$DATA" --label "$2" --label "$3" "$1" | tr -d '\n' >"$T/token-$1"; }
	make_token k8s-a cloud=kind-a platform=kubernetes || exit 1
	make_token k8s-b cloud=kind-b platform=kubernetes || exit 1
	make_token local cloud=mac platform=daemon || exit 1
	python3 -I -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])' >"$T/port"
fi
PORT="$(cat "$T/port")"
URL="https://127.0.0.1:$PORT"
JOIN="https://$HOST:$PORT"

echo "== a. the API service of each cluster joins one control service at $JOIN"
start_control control.log || { bad "the control service did not start: $(tail -n 5 "$T/control.log")"; exit 1; }
KEY="$(cat "$DATA/api-key")"
pass "boxfork-control serves HTTPS at $URL, with the certificate of the proof's own authority"

install_chart() {
	c="$1"
	name="$2"
	cloud="$3"
	KUBECONFIG="$(kubeconfig "$c")"
	export KUBECONFIG
	kubeadm="$(kubectl -n kube-system get configmap kubeadm-config -o jsonpath='{.data.ClusterConfiguration}')"
	pods="$(echo "$kubeadm" | sed -n 's/^ *podSubnet: *//p')"
	services="$(echo "$kubeadm" | sed -n 's/^ *serviceSubnet: *//p')"
	nodes="$($ENGINE network inspect kind | sed -n 's/.*"[Ss]ubnet": *"\([0-9.]*\/[0-9]*\)".*/\1/p' | head -n 1)"
	[ -n "$pods" ] && [ -n "$services" ] && [ -n "$nodes" ] || { echo "could not read the address ranges of the cluster"; return 1; }
	helm uninstall "$RELEASE" -n "$NS" --wait >/dev/null 2>&1
	kubectl delete namespace "$NS" "$SYS" --ignore-not-found --wait=true --timeout=3m >/dev/null || return 1
	kubectl apply --server-side --force-conflicts -f operator/chart/crds/ >/dev/null || return 1
	kubectl create namespace "$NS" >/dev/null || return 1
	kubectl label namespace "$NS" pod-security.kubernetes.io/enforce=baseline >/dev/null || return 1
	# The token and the certificate authority are Secrets, never values.
	kubectl -n "$NS" create secret generic "$RELEASE-join" --from-file=token="$T/token-$name" >/dev/null || return 1
	kubectl -n "$NS" create secret generic "$RELEASE-join-ca" --from-file=ca.crt="$T/ca.pem" >/dev/null || return 1
	helm install "$RELEASE" operator/chart -n "$NS" \
		--set image.repository=localhost/boxfork-operator --set image.tag="$TAG" \
		--set helperImage.repository=localhost/boxfork-helper --set helperImage.tag="$TAG" \
		--set "networkPolicy.podCIDRs={$pods}" --set "networkPolicy.serviceCIDRs={$services}" \
		--set "networkPolicy.nodeCIDRs={$nodes}" \
		--set join.control="$JOIN" --set join.clusterName="$name" \
		--set join.labels.cloud="$cloud" --set join.labels.platform=kubernetes \
		--set join.tokenSecret.name="$RELEASE-join" --set join.caSecret.name="$RELEASE-join-ca" \
		--wait --timeout 10m
}
if [ "$INSTALL" = yes ]; then
	(install_chart a k8s-a kind-a >"$T/install-a.log" 2>&1) &
	pa=$!
	(install_chart b k8s-b kind-b >"$T/install-b.log" 2>&1) &
	pb=$!
	wait "$pa"
	ra=$?
	wait "$pb"
	rb=$?
	for c in a b; do
		r="$ra"
		[ "$c" = b ] && r="$rb"
		if [ "$r" = 0 ]; then
			pass "helm install on $(cluster_of $c), with join.control=$JOIN, the token and the authority from Secrets"
		else
			bad "helm install on $(cluster_of $c): $(tail -n 3 "$T/install-$c.log")"
		fi
	done
fi
for c in a b; do
	if kc "$c" rollout status "deploy/$RELEASE-api" --timeout=5m >/dev/null 2>&1; then
		pass "the API service is Ready on $(cluster_of $c)"
	else
		bad "the API service is not Ready on $(cluster_of $c): $(kc "$c" get pods --no-headers 2>&1 | tr '\n' ';')"
	fi
done

mkfifo "$T/local.in" 2>/dev/null
BOXFORK_JOIN_TOKEN="$(cat "$T/token-local")" "$BIN/boxfork-testserver" --gpus 1 --join "$URL" --join-ca "$T/ca.pem" \
	--cluster-name local --cluster-label cloud=mac --cluster-label platform=daemon \
	<"$T/local.in" >"$T/local.out" 2>"$T/local.log" &
LOCAL=$!
# The test server runs until its standard input closes: this end holds it.
exec 3>"$T/local.in"

if wait_connected 120 k8s-a k8s-b local; then
	pass "the control service has the two clusters and the test server connected"
else
	bad "not all clusters connected in 120 s: $(clusters 2>&1 | tr '\n' ';')"
fi
c="$(clusters 2>&1)"
note "GET /v1/clusters:"
echo "$c" | sed 's/^/        /'
for want in "k8s-a cloud=kind-a,platform=kubernetes 0 connected $TAG" "k8s-b cloud=kind-b,platform=kubernetes 0 connected $TAG" \
	"local cloud=mac,platform=daemon 1 connected test"; do
	if echo "$c" | grep -qx "$want"; then
		pass "cluster ${want%% *}: the labels that its token fixes, $(echo "$want" | awk '{print $3}') GPUs, version $(echo "$want" | awk '{print $5}')"
	else
		bad "no cluster \"$want\""
	fi
done
for c in a b; do
	if kc "$c" logs "deploy/$RELEASE-api" 2>/dev/null | grep -q '"msg":"joined the control service"'; then
		pass "the log of the API service on $(cluster_of $c) says it joined, at $(kc "$c" logs "deploy/$RELEASE-api" | grep -m 1 '"msg":"joining a control service"' | sed -n 's/.*"control":"\([^"]*\)".*/\1/p')"
	else
		bad "the API service on $(cluster_of $c) did not log the join: $(kc "$c" logs "deploy/$RELEASE-api" 2>&1 | grep -i join | tail -n 2)"
	fi
done

BOXFORK_URL="$URL"
BOXFORK_API_KEY="$KEY"
SSL_CERT_FILE="$T/ca.pem"
export BOXFORK_URL BOXFORK_API_KEY SSL_CERT_FILE

echo "== b. the SDK puts a sandbox on each cluster by its labels"
a="$(sdk create --placement cloud=kind-a 2>"$T/err")"
[ -n "$a" ] || bad "the SDK could not make a sandbox with cloud=kind-a: $(tail -n 2 "$T/err")"
b="$(sdk create --placement cloud=kind-b 2>"$T/err")"
[ -n "$b" ] || bad "the SDK could not make a sandbox with cloud=kind-b: $(tail -n 2 "$T/err")"
l="$(sdk create --placement cloud=mac 2>"$T/err")"
[ -n "$l" ] || bad "the SDK could not make a sandbox with cloud=mac: $(tail -n 2 "$T/err")"
[ -n "$a" ] && [ -n "$b" ] && [ -n "$l" ] || exit 1
note "sandbox A $a, sandbox B $b, sandbox L $l"
# sandbox_on <a|b>: the sandbox that the SDK put on that cluster.
sandbox_on() { if [ "$1" = a ]; then echo "$a"; else echo "$b"; fi; }
for c in a b; do
	set -- "$c" "$(sandbox_on "$c")"
	other=b
	[ "$1" = b ] && other=a
	here="$(phase_of "$1" "$2")"
	there="$(name_of "$other" "$2")"
	if [ "$here" = Running/gvisor ] && [ -z "$there" ]; then
		pass "kubectl on $(cluster_of "$1") has the Sandbox $(name_of "$1" "$2") of $2, Running under gvisor; $(cluster_of "$other") has none"
	else
		bad "the sandbox $2: on $(cluster_of "$1") \"$here\", on $(cluster_of "$other") \"$there\""
	fi
done
if [ -z "$(name_of a "$l")$(name_of b "$l")" ] && curl -fsS -H "Authorization: Bearer $(sed -n 's/.*"key":"\([^"]*\)".*/\1/p' "$T/local.out")" \
	"$(sed -n 's/.*"url":"\([^"]*\)".*/\1/p' "$T/local.out")/v1/sandboxes/$l" >/dev/null 2>&1; then
	pass "the sandbox with cloud=mac is on the test server, and on neither cluster"
else
	bad "the sandbox $l is not on the test server alone"
fi
na="$(count_sandboxes a)"
nb="$(count_sandboxes b)"
if out="$(sdk create --placement cloud=nowhere 2>&1)"; then
	bad "a placement that no cluster has made the sandbox $out"
elif echo "$out" | grep -q "^APIError no_cluster:" && [ "$(count_sandboxes a)" = "$na" ] && [ "$(count_sandboxes b)" = "$nb" ]; then
	pass "a placement that no cluster has: no_cluster, and no new Sandbox object on either cluster"
else
	bad "a placement that no cluster has: $(echo "$out" | tail -n 1), Sandbox objects $na -> $(count_sandboxes a) and $nb -> $(count_sandboxes b)"
fi
g="$(sdk create --gpu 1 2>"$T/err")"
if [ -n "$g" ] && [ -z "$(name_of a "$g")$(name_of b "$g")" ]; then
	pass "a sandbox with a GPU goes to the test server, the one cluster that reports a GPU (a pretend one), not to a Kubernetes cluster"
else
	bad "a sandbox with a GPU: \"$g\" $(tail -n 1 "$T/err")"
fi
if out="$(sdk create --gpu 1 --placement platform=kubernetes 2>&1)"; then
	bad "a GPU sandbox on a Kubernetes cluster was made: $out"
elif echo "$out" | grep -q "^GPUUnavailable gpu_unavailable:"; then
	pass "a sandbox with a GPU and platform=kubernetes: gpu_unavailable from the control service, as the clusters report no GPUs"
else
	bad "a sandbox with a GPU and platform=kubernetes: $(echo "$out" | tail -n 1)"
fi

echo "== c. commands, files, a snapshot and a fork through the control service, on $CLUSTER_B"
for c in a b; do
	set -- "$c" "$(sandbox_on "$c")"
	# gVisor, as k8s-phase1.sh shows it: the kernel that the command sees,
	# and the runtime handler of the pod on its node. (dmesg in a sandbox
	# cannot show it: the default syscall filter refuses syslog(2).)
	k="$(sdk run "$2" uname -r 2>&1)"
	name="$(name_of "$1" "$2")"
	node="$(kc "$1" get pod "$name" -o jsonpath='{.spec.nodeName}')"
	inspect="crictl inspectp \"\$(crictl pods --namespace $NS --name $name -q)\""
	handler="$($ENGINE exec "$node" sh -c "$inspect" 2>&1 |
		sed -n 's/.*"[Rr]untimeHandler": *"\([^"]*\)".*/\1/p' | head -n 1)"
	case "$k $handler" in
	*-gvisor" runsc") pass "on $(cluster_of "$1"), a command through the control service gives uname -r $k; on $node, containerd runs its pod with the handler runsc" ;;
	*) bad "on $(cluster_of "$1"): uname -r \"$k\", the handler of its pod \"$handler\"" ;;
	esac
done
sdk write "$b" /work/through-control.txt "written through boxfork-control" 2>"$T/err" || bad "write: $(tail -n 1 "$T/err")"
if [ "$(sdk read "$b" /work/through-control.txt 2>&1)" = "written through boxfork-control" ] &&
	[ "$(kc b exec "$(name_of b "$b")" -c sandbox -- cat /work/through-control.txt 2>&1)" = "written through boxfork-control" ]; then
	pass "a file written through the control service reads back through it, and kubectl exec on $CLUSTER_B reads it in the pod"
else
	bad "the file through the control service: $(sdk read "$b" /work/through-control.txt 2>&1 | tail -n 1)"
fi
out="$(sdk snapshot "$b" 2>"$T/err")"
s="${out% *}"
if [ -n "$s" ]; then
	obj="snap-${s#snap_}"
	sp="$(kc b get sandboxsnapshot "$obj" -o jsonpath='{.status.phase}' 2>&1)"
	if [ "$sp" = Ready ] && ! kc a get sandboxsnapshot "$obj" >/dev/null 2>&1; then
		pass "the snapshot $s through the control service in ${out#* } s: the SandboxSnapshot $obj is Ready on $CLUSTER_B, and not on $CLUSTER_A"
	else
		bad "the snapshot $s: on $CLUSTER_B \"$sp\""
	fi
else
	bad "the snapshot through the control service failed: $(tail -n 1 "$T/err")"
fi
sdk fork "$b" 2 >"$T/fork" 2>"$T/err"
copies="$(sed '$d' "$T/fork")"
n=0
good=0
for f in $copies; do
	n=$((n + 1))
	if [ "$(phase_of b "$f")" = Running/gvisor ] && [ -z "$(name_of a "$f")" ] &&
		[ "$(sdk read "$f" /work/through-control.txt 2>&1)" = "written through boxfork-control" ]; then
		good=$((good + 1))
	fi
done
if [ "$n" = 2 ] && [ "$good" = 2 ]; then
	pass "a fork into 2 through the control service in $(tail -n 1 "$T/fork") s: each copy is a Sandbox on $CLUSTER_B, Running under gvisor, with the file"
else
	bad "the fork: $n copies, $good good: $(cat "$T/fork" "$T/err" | tail -n 3)"
fi

echo "== d. the list of the control service merges the clusters"
list="$(sdk list 2>&1)"
missing=""
for x in "$a" "$b" "$l" "$g" $copies; do
	echo "$list" | grep -qx "$x" || missing="$missing $x"
done
if [ -z "$missing" ]; then
	pass "the list through the control service has the sandboxes of $CLUSTER_A, $CLUSTER_B and the test server: $(echo "$list" | wc -l | tr -d ' ') sandboxes"
else
	bad "the list misses$missing: $list"
fi

echo "== e. the control service killed, and started again from its file"
kill -9 "$CTL"
wait "$CTL" 2>/dev/null
CTL=""
if out="$(sdk run "$a" true 2>&1)"; then
	bad "a call went through a killed control service"
elif echo "$out" | grep -q "^DaemonUnreachable"; then
	pass "with the control service killed, a call fails at once: DaemonUnreachable"
else
	bad "with the control service killed: $(echo "$out" | tail -n 1)"
fi
sleep 15
for c in a b; do
	set -- "$c" "$(sandbox_on "$c")"
	if [ "$(phase_of "$1" "$2")" = Running/gvisor ] && [ "$(pod_phase_of "$1" "$2")" = Running ]; then
		pass "15 s later, kubectl on $(cluster_of "$1") has the sandbox $2 and its pod Running"
	else
		bad "15 s later, the sandbox $2 on $(cluster_of "$1"): $(phase_of "$1" "$2") $(pod_phase_of "$1" "$2")"
	fi
done
start_control control-restarted.log || { bad "the control service did not start again: $(tail -n 5 "$T/control-restarted.log")"; exit 1; }
started="$(date +%s)"
ok=0
for x in "$a" "$b" "$l"; do
	[ "$(sdk run "$x" echo routed again 2>"$T/err")" = "routed again" ] && ok=$((ok + 1))
done
if [ "$ok" = 3 ]; then
	pass "the restarted control service sends a call on each sandbox to its cluster, in $(($(date +%s) - started)) s for the three"
else
	bad "after the restart, $ok of 3 calls went through: $(tail -n 1 "$T/err")"
fi
if grep -q -e "did not know" -e "found an object" "$T/control-restarted.log"; then
	bad "the restarted control service looked for a sandbox: $(grep -m 1 -e 'did not know' -e 'found an object' "$T/control-restarted.log")"
else
	pass "those calls were sent by the SQLite file: the restarted service looked for nothing"
fi
if wait_connected 60 k8s-a k8s-b local; then
	pass "the two clusters and the test server are connected again"
else
	bad "after the restart: $(clusters 2>&1 | tr '\n' ';')"
fi

echo "== f. a join over http:// to another machine is refused without --join-insecure"
DATA2="$T/control-plain"
"$BIN/boxfork-control" token --data-dir "$DATA2" k8s-x | tr -d '\n' >"$T/token-x"
PORT2="$(python3 -I -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')"
"$BIN/boxfork-control" serve --listen "127.0.0.1:$PORT2" --data-dir "$DATA2" >"$T/control-plain.log" 2>&1 &
CTL2=$!
sleep 1
kc b run proof-reach --image=docker.io/library/busybox:1.37 --restart=Never -- \
	wget -q -O - "http://$HOST:$PORT2/v1/health" >/dev/null 2>&1
kc b wait pod/proof-reach --for=jsonpath='{.status.phase}'=Succeeded --timeout=2m >/dev/null 2>&1
reach="$(kc b logs proof-reach 2>&1)"
kc b delete pod proof-reach --wait=false >/dev/null 2>&1
case "$reach" in
*'"ok"'*) pass "a pod on $CLUSTER_B reaches a control service at http://$HOST:$PORT2: $reach" ;;
*) bad "no pod reaches http://$HOST:$PORT2: $reach" ;;
esac
kc b run proof-join-plain --image="localhost/boxfork-operator:$TAG" --image-pull-policy=Never --restart=Never \
	--env=BOXFORK_API_KEY=abx_proof_key_0123456789 --env=BOXFORK_JOIN_TOKEN="$(cat "$T/token-x")" -- \
	api --namespace="$NS" --release="$RELEASE" --join="http://$HOST:$PORT2" --cluster-name=k8s-x >/dev/null
kc b wait pod/proof-join-plain --for=jsonpath='{.status.phase}'=Failed --timeout=2m >/dev/null 2>&1
log="$(kc b logs proof-join-plain 2>&1)"
seen="$(curl -fsS -H "Authorization: Bearer $(cat "$DATA2/api-key")" "http://127.0.0.1:$PORT2/v1/clusters" 2>&1)"
case "$log" in
*"plain text"*)
	case "$seen" in
	*'"last_seen"'* | *'"connected":true'*) bad "the control service at http://$HOST:$PORT2 saw a join: $seen" ;;
	*) pass "the API service's image refuses http://$HOST:$PORT2 at its start, and that control service saw no join: $log" ;;
	esac
	;;
*) bad "the API service with http://$HOST:$PORT2: $(kc b get pod proof-join-plain -o jsonpath='{.status.phase}') $log" ;;
esac
kc b delete pod proof-join-plain --wait=false >/dev/null 2>&1

echo "== g. a kill through the control service"
for x in "$a" "$b" "$l" "$g" $copies; do
	sdk kill "$x" >/dev/null 2>"$T/err" || bad "kill $x: $(tail -n 1 "$T/err")"
done
[ -n "$s" ] && { sdk delete-snapshot "$s" >/dev/null 2>"$T/err" || bad "delete the snapshot $s: $(tail -n 1 "$T/err")"; }
left=""
for c in a b; do
	set -- "$c" "$(sandbox_on "$c")"
	[ -n "$(name_of "$1" "$2")" ] && left="$left $2"
done
for f in $copies; do
	[ -n "$(name_of b "$f")" ] && left="$left $f"
done
if [ -z "$left" ] && [ -z "$(sdk list 2>&1)" ]; then
	pass "each kill through the control service deleted its Sandbox object, and the list is empty"
else
	bad "after the kills, these are left:$left; list: $(sdk list 2>&1 | tr '\n' ' ')"
fi

echo "logs and state in $T"
if [ "$FAILS" -gt 0 ]; then
	echo "$FAILS check(s) FAILED"
	exit 1
fi
echo "all checks PASS"
