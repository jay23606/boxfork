#!/bin/sh
# Proves phase 2 of boxfork on Kubernetes, on a kind cluster with gVisor and
# at least two worker nodes:
#
#   a. a fresh install of the chart, with the node agent on each node and
#      the registry, and the API service sees snapshots work;
#   b. a snapshot of a running sandbox holds a file it wrote and lacks a file
#      it deleted; its image is in the registry by digest; the sandbox runs
#      on after;
#   c. a sandbox starts from the snapshot on the other node, with the
#      sandbox's files;
#   d. a fork of the sandbox into 3 copies spread over the nodes, each with
#      the files, each kept from the others' files and network;
#   e. the Python SDK of this checkout does b to d unchanged from one
#      machine;
#   f. deleting the snapshot deletes its image from the registry;
#   g. a pool hands out a running sandbox at once and starts another in its
#      place; the times of a create from the pool and a cold one;
#   h. the registry: nothing is read from it without a login; the pull
#      login of the nodes reads and cannot change or delete an image; the
#      push login of the agent is refused at the node port; neither a
#      sandbox nor another pod reaches it;
#   i. a sandbox that sits idle is suspended, and comes back with its files;
#   j. the node agent and the registry are in a namespace of their own, out
#      of the reach of the API service's rights, and the release's
#      namespace refuses a pod with a hostPath, also from the operator;
#   k. an agent killed (SIGKILL) while a sandbox is paused for its save:
#      the next agent resumes the sandbox, and the snapshot fails with the
#      reason, not tried again;
#   l. a snapshot after the tag of the sandbox's image moved on its node to
#      another image: a sandbox from it has the image the sandbox started
#      from.
#
# Run scripts/proof/k8s-phase1.sh against the same cluster for the checks of
# phase 1: no network, the isolation of sandboxes, gVisor, the release.
#
# It prints PASS or FAIL for each check and exits 1 if one failed. It leaves
# the chart installed and removes what it made for the checks.
#
#   KUBECONFIG=... CLUSTER=boxfork2 scripts/proof/k8s-phase2.sh
#
# With Podman, also KIND_EXPERIMENTAL_PROVIDER=podman and CONTAINER_CONNECTION.
# Make the cluster with WORKERS=2 scripts/kind-gvisor.sh. Settings: CLUSTER
# (kind cluster, default boxfork), NS (default boxfork), RELEASE (default
# bf), SYS (the namespace of the agent and the registry, default
# NS-RELEASE-system), TAG (image tag, default dev), BUILD (no: use the
# images in the nodes), INSTALL (no: use the chart installed), RUNS
# (creates timed of each kind, default 5).
set -u
cd "$(dirname "$0")/../.." || exit 2

CLUSTER="${CLUSTER:-boxfork}"
NS="${NS:-boxfork}"
RELEASE="${RELEASE:-bf}"
SYS="${SYS:-$NS-$RELEASE-system}"
TAG="${TAG:-dev}"
BUILD="${BUILD:-yes}"
INSTALL="${INSTALL:-yes}"
RUNS="${RUNS:-5}"
[ -n "${KUBECONFIG:-}" ] || { echo "set KUBECONFIG to the kubeconfig of the kind cluster"; exit 2; }
if [ "${KIND_EXPERIMENTAL_PROVIDER:-}" = podman ]; then ENGINE=podman; else ENGINE=docker; fi

T="$(mktemp -d)"
FAILS=0
PF=""
CORDONED=""
RETAG=""
pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS + 1)); }
note() { echo "      $*"; }
kc() { kubectl -n "$NS" "$@"; }
ks() { kubectl -n "$SYS" "$@"; }
sdk() { python3 -I scripts/proof/sdk_cli.py "$@"; }
# name_of <id>: the Sandbox of a sandbox the API made.
name_of() {
	kc get sandboxes -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.labels.boxfork\.id}{"\n"}{end}' |
		awk -v id="$1" '$2 == id { print $1 }'
}
node_of() { kc get sandbox "$(name_of "$1")" -o jsonpath='{.status.nodeName}'; }
# has <id> <path>: "present" or "absent", as the sandbox sees the path;
# anything else is an error.
has() { sdk run "$1" sh -c 'if test -e "$1"; then echo present; else echo absent; fi' sh "$2" 2>&1; }
ip_of() { kc get sandbox "$(name_of "$1")" -o jsonpath='{.status.podIP}'; }
# snap_object <snapshot id>: its SandboxSnapshot, as the kube engine names it.
snap_object() { echo "snap-${1#snap_}"; }
# gone <kind> <name>: whether the object is gone within 90 seconds.
gone() {
	k=0
	while [ "$k" -lt 90 ]; do
		kc get "$1" "$2" >/dev/null 2>&1 || return 0
		sleep 1
		k=$((k + 1))
	done
	return 1
}
nodes() { kind get nodes --name "$CLUSTER" 2>/dev/null; }
workers() { kubectl get nodes -l '!node-role.kubernetes.io/control-plane' -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}'; }
# median of the numbers on stdin.
median() { sort -n | awk '{ v[NR] = $1 } END { if (NR % 2) print v[(NR + 1) / 2]; else printf "%.3f\n", (v[NR / 2] + v[NR / 2 + 1]) / 2 }'; }
spread() { sort -n | awk 'NR == 1 { lo = $1 } { hi = $1 } END { printf "%s to %s", lo, hi }'; }
# p90 of the numbers on stdin: the value at 90 percent of the sorted list.
p90() { sort -n | awk '{ v[NR] = $1 } END { i = int(NR * 0.9 + 0.5); if (i < 1) i = 1; print v[i] }'; }
# registry <node> <method> <path> [login]: the HTTP status of a request to
# the registry from a node, at localhost and the node port, as the kubelet
# pulls.
registry() {
	login=""
	[ -n "${4:-}" ] && login="-u $4"
	# shellcheck disable=SC2086
	$ENGINE exec "$1" curl -s -o /dev/null -w '%{http_code}' --max-time 10 $login -X "$2" \
		-H 'Accept: application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json' \
		"http://localhost:$REG_PORT$3" 2>&1
}
cleanup() {
	if [ -n "$RETAG" ]; then
		# shellcheck disable=SC2086
		set -- $RETAG
		$ENGINE exec "$1" ctr -n k8s.io images tag --force "$3" "$2" >/dev/null 2>&1
	fi
	if [ -n "$CORDONED" ]; then
		kubectl uncordon "$CORDONED" >/dev/null 2>&1
	fi
	if [ -n "$PF" ]; then
		kill "$PF" 2>/dev/null
		wait "$PF" 2>/dev/null
	fi
	kc delete pod proof-control --ignore-not-found --wait=false >/dev/null 2>&1
}
trap cleanup EXIT

echo "== cluster $CLUSTER: $(kubectl version -o json 2>/dev/null | sed -n 's/.*"gitVersion": *"\([^"]*\)".*/\1/p' | tail -n 1), nodes: $(nodes | tr '\n' ' ')"
kubectl get runtimeclass gvisor gvisor-offline >/dev/null 2>&1 || { echo "no RuntimeClass gvisor or gvisor-offline: run scripts/kind-gvisor.sh first"; exit 2; }
[ "$(workers | wc -l)" -ge 2 ] || { echo "the cluster has fewer than 2 worker nodes: make it with WORKERS=2 scripts/kind-gvisor.sh"; exit 2; }
kubeadm="$(kubectl -n kube-system get configmap kubeadm-config -o jsonpath='{.data.ClusterConfiguration}')"
POD_CIDR="$(echo "$kubeadm" | sed -n 's/^ *podSubnet: *//p')"
SERVICE_CIDR="$(echo "$kubeadm" | sed -n 's/^ *serviceSubnet: *//p')"
NODE_CIDR="$($ENGINE network inspect kind | sed -n 's/.*"[Ss]ubnet": *"\([0-9.]*\/[0-9]*\)".*/\1/p' | head -n 1)"
[ -n "$POD_CIDR" ] && [ -n "$SERVICE_CIDR" ] && [ -n "$NODE_CIDR" ] || { echo "could not read the cluster's address ranges"; exit 2; }
echo "== the cluster's ranges: pods $POD_CIDR, services $SERVICE_CIDR, nodes $NODE_CIDR"

if [ "$BUILD" = yes ]; then
	echo "== building and loading the images, tag $TAG"
	for img in operator helper; do
		file=operator/Dockerfile
		[ "$img" = helper ] && file=operator/helper.Dockerfile
		$ENGINE build -q --build-arg VERSION="$TAG" -f "$file" -t "localhost/boxfork-$img:$TAG" . >/dev/null || { echo "the $img image did not build"; exit 1; }
		$ENGINE save -o "$T/$img.tar" "localhost/boxfork-$img:$TAG" || exit 1
		kind load image-archive --name "$CLUSTER" "$T/$img.tar" >/dev/null 2>&1 || { echo "the $img image did not load into the nodes"; exit 1; }
	done
fi

echo "== a. a fresh install of the chart, with the node agent and the registry"
if [ "$INSTALL" = yes ]; then
	helm uninstall "$RELEASE" -n "$NS" --wait >/dev/null 2>&1
	kubectl delete namespace "$NS" "$SYS" --ignore-not-found --wait=true --timeout=3m >/dev/null
	kubectl apply --server-side --force-conflicts -f operator/chart/crds/ >/dev/null
	# The namespace of the sandboxes admits only pods of the Pod Security
	# level baseline: the chart and the operator refuse one that admits a
	# hostPath.
	kubectl create namespace "$NS" >/dev/null
	kubectl label namespace "$NS" pod-security.kubernetes.io/enforce=baseline >/dev/null
	if helm install "$RELEASE" operator/chart -n "$NS" \
		--set image.repository=localhost/boxfork-operator --set image.tag="$TAG" \
		--set helperImage.repository=localhost/boxfork-helper --set helperImage.tag="$TAG" \
		--set "networkPolicy.podCIDRs={$POD_CIDR}" --set "networkPolicy.serviceCIDRs={$SERVICE_CIDR}" \
		--set "networkPolicy.nodeCIDRs={$NODE_CIDR}" \
		--wait --timeout 8m >"$T/helm" 2>&1; then
		pass "helm install $RELEASE in the namespace $NS"
	else
		bad "helm install: $(tail -n 3 "$T/helm")"
	fi
fi
for d in "$NS operator" "$NS api" "$SYS registry"; do
	set -- $d
	if kubectl -n "$1" rollout status "deploy/$RELEASE-$2" --timeout=5m >/dev/null 2>&1; then
		pass "the $2 Deployment is Ready in $1"
	else
		bad "the $2 Deployment is not Ready in $1: $(kubectl -n "$1" get pods -l app.kubernetes.io/component="$2" --no-headers 2>&1)"
	fi
done
if ks rollout status "ds/$RELEASE-agent" --timeout=3m >/dev/null 2>&1; then
	pass "the node agent runs in $SYS on $(ks get ds "$RELEASE-agent" -o jsonpath='{.status.numberReady}') nodes: $(ks get pods -l app.kubernetes.io/component=agent -o jsonpath='{range .items[*]}{.spec.nodeName}{" "}{end}')"
else
	bad "the node agent is not Ready in $SYS: $(ks get pods -l app.kubernetes.io/component=agent --no-headers 2>&1)"
fi
REG_PORT="$(ks get service "$RELEASE-registry-pull" -o jsonpath='{.spec.ports[0].nodePort}')"
# login <secret>: user:password of a login of the registry.
login() { echo "$(ks get secret "$1" -o jsonpath='{.data.username}' | base64 -d):$(ks get secret "$1" -o jsonpath='{.data.password}' | base64 -d)"; }
# The nodes' login, which the checks read with; the agent's, to show that the
# node port refuses it.
REG_LOGIN="$(login "$RELEASE-registry-pull-login")"
PUSH_LOGIN="$(login "$RELEASE-registry-login")"

kubectl -n "$NS" port-forward "svc/$RELEASE-api" ":7070" >"$T/pf" 2>&1 &
PF=$!
k=0
until port="$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) .*/\1/p' "$T/pf" | head -n 1)" && [ -n "$port" ] &&
	curl -fsS "http://127.0.0.1:$port/v1/health" >/dev/null 2>&1; do
	k=$((k + 1))
	[ "$k" -lt 30 ] || { bad "the API is not reachable through kubectl port-forward: $(cat "$T/pf")"; exit 1; }
	sleep 1
done
BOXFORK_URL="http://127.0.0.1:$port"
BOXFORK_API_KEY="$(kc get secret "$RELEASE-api-key" -o jsonpath='{.data.api-key}' | base64 -d)"
export BOXFORK_URL BOXFORK_API_KEY
info="$(sdk info)"
note "the API says: $info"
case "$info" in
*'"snapshots": true'*) pass "the API service's check at its start saw a snapshot hold what a sandbox wrote, through the node agent" ;;
*) bad "the API service does not report snapshots: $(kc logs "deploy/$RELEASE-api" 2>&1 | grep -m 1 'snapshot')" ;;
esac

echo "== b. a snapshot of a running sandbox"
a="$(sdk create 2>"$T/err")"
[ -n "$a" ] || { bad "could not make a sandbox: $(cat "$T/err")"; exit 1; }
node_a="$(node_of "$a")"
note "sandbox A $a on $node_a"
sdk run "$a" sh -c 'mkdir -p /work && echo from-A >/work/a.txt && rm /etc/issue' >/dev/null 2>"$T/err" || bad "could not change A's files: $(cat "$T/err")"
out="$(sdk snapshot "$a" 2>"$T/err")"
s="${out% *}"
if [ -n "$s" ]; then
	pass "the SDK took snapshot $s of A in ${out#* } s"
else
	bad "the snapshot failed: $(cat "$T/err")"
	exit 1
fi
obj="$(snap_object "$s")"
phase="$(kc get sandboxsnapshot "$obj" -o jsonpath='{.status.phase} {.status.nodeName} {.status.layers} {.status.size}' 2>&1)"
image="$(kc get sandboxsnapshot "$obj" -o jsonpath='{.status.image}' 2>&1)"
digest="${image#*@}"
case "$phase:$image" in
"Ready $node_a "*":localhost:$REG_PORT/$NS/boxfork-snapshot:$obj@sha256:"*) pass "its SandboxSnapshot $obj is Ready, saved on $node_a, as $image (layers, bytes: ${phase#* * })" ;;
*) bad "its SandboxSnapshot: $phase $image" ;;
esac
code="$(registry "$node_a" HEAD "/v2/$NS/boxfork-snapshot/manifests/$digest" "$REG_LOGIN")"
[ "$code" = 200 ] && pass "the registry has its manifest $digest (HTTP $code)" || bad "the registry has no manifest $digest: HTTP $code"
# The nodes' login reads the image and cannot change or delete it: the
# registry at the node port is read-only.
for m in DELETE PUT; do
	code="$(registry "$node_a" "$m" "/v2/$NS/boxfork-snapshot/manifests/$digest" "$REG_LOGIN")"
	[ "$code" = 405 ] && pass "the nodes' login cannot $m the manifest at the node port (HTTP $code)" || bad "the nodes' login: $m answers HTTP $code"
done
code="$(registry "$node_a" POST "/v2/$NS/boxfork-snapshot/blobs/uploads/" "$REG_LOGIN")"
[ "$code" = 405 ] && pass "nor start an upload (HTTP $code)" || bad "the nodes' login: an upload answers HTTP $code"
code="$(registry "$node_a" HEAD "/v2/$NS/boxfork-snapshot/manifests/$digest" "$REG_LOGIN")"
[ "$code" = 200 ] && pass "the manifest is still there after those tries (HTTP $code)" || bad "the manifest after the tries: HTTP $code"
code="$(registry "$node_a" GET /v2/ "$PUSH_LOGIN")"
[ "$code" = 401 ] && pass "the agent's login is refused at the node port (HTTP $code)" || bad "the agent's login at the node port: HTTP $code"
out="$(sdk run "$a" cat /work/a.txt 2>&1)"
[ "$out" = from-A ] && pass "A runs on after its snapshot: /work/a.txt is \"$out\"" || bad "A after its snapshot: $out"
note "the agent: $(ks logs -l app.kubernetes.io/component=agent --tail=-1 2>/dev/null | grep '"snapshot saved"' | grep "$obj" | sed 's/.*"layer_bytes"/"layer_bytes"/')"

echo "== c. a sandbox from the snapshot, on the other node"
kubectl cordon "$node_a" >/dev/null && CORDONED="$node_a"
out="$(sdk create --snapshot "$s" --time 2>"$T/err")"
b="${out% *}"
kubectl uncordon "$node_a" >/dev/null && CORDONED=""
if [ -n "$b" ]; then
	node_b="$(node_of "$b")"
	[ "$node_b" != "$node_a" ] && pass "B $b started from the snapshot on $node_b, not $node_a, in ${out#* } s (with the pull of the image)" ||
		bad "B started on $node_b, the node of A"
	out="$(sdk read "$b" /work/a.txt 2>&1)"
	[ "$out" = from-A ] && pass "B has the file A wrote: \"$out\"" || bad "B's /work/a.txt: $out"
	out="$(has "$b" /etc/issue)"
	[ "$out" = absent ] && pass "B lacks /etc/issue, which A deleted" || bad "B's /etc/issue: $out"
	pulled="$(kc get sandbox "$(name_of "$b")" -o jsonpath='{.spec.image}')"
	[ "$pulled" = "$image" ] && pass "B's pod runs the image from the registry by digest" || bad "B's image is $pulled"
else
	bad "no sandbox from the snapshot: $(cat "$T/err")"
fi

echo "== d. a fork into 3 copies"
sdk fork "$a" 3 >"$T/fork" 2>"$T/err"
copies="$(head -n 3 "$T/fork")"
if [ "$(echo "$copies" | grep -c .)" -eq 3 ]; then
	pass "the SDK forked A into 3 copies in $(tail -n 1 "$T/fork") s: $(echo "$copies" | tr '\n' ' ')"
	on=""
	for c in $copies; do on="$on $(node_of "$c")"; done
	n="$(echo "$on" | tr ' ' '\n' | grep . | sort -u | wc -l | tr -d ' ')"
	[ "$n" -ge 2 ] && pass "the copies are spread over $n nodes:$on" || bad "the copies are all on one node:$on"
	spread=""
	for c in $copies; do
		spread="$spread $(kc get pod "$(name_of "$c")" -o jsonpath='{.spec.topologySpreadConstraints[0].topologyKey}/{.spec.topologySpreadConstraints[0].labelSelector.matchLabels.boxfork\.dev/image-hash}')"
	done
	[ "$(echo "$spread" | tr ' ' '\n' | grep . | sort -u | wc -l | tr -d ' ')" -eq 1 ] && case "$spread" in *kubernetes.io/hostname/?*) true ;; *) false ;; esac &&
		pass "their pods spread by host among the pods of one image:$(echo "$spread" | cut -d ' ' -f 2)" || bad "their spread constraints:$spread"
	ok=yes
	for c in $copies; do
		out="$(sdk read "$c" /work/a.txt 2>&1)"
		[ "$out" = from-A ] || { ok="$c has /work/a.txt \"$out\""; break; }
		out="$(has "$c" /etc/issue)"
		[ "$out" = absent ] || { ok="$c's /etc/issue: $out"; break; }
	done
	[ "$ok" = yes ] && pass "each copy has A's file and lacks the file A deleted" || bad "$ok"
	c1="$(echo "$copies" | sed -n 1p)"
	c2="$(echo "$copies" | sed -n 2p)"
	c3="$(echo "$copies" | sed -n 3p)"
	sdk write "$c1" /work/c1.txt mine >/dev/null 2>&1
	seen=""
	for c in "$c1" "$c2" "$c3" "$a"; do
		seen="$seen $(has "$c" /work/c1.txt)"
	done
	[ "$seen" = " present absent absent absent" ] && pass "a file copy 1 writes is in copy 1 only, not in copies 2 and 3 nor in A:$seen" || bad "the file of copy 1, in copies 1 to 3 and A:$seen"
	ip2="$(ip_of "$c2")"
	out="$(sdk run "$c1" /.boxfork/guest dial "$ip2:1" 2>&1)"
	case "$out" in
	*"i/o timeout"*) pass "copy 1 cannot reach copy 2's pod IP $ip2 ($out)" ;;
	*) bad "copy 1 reaches copy 2's pod IP $ip2: $out" ;;
	esac
	for c in $copies; do sdk kill "$c" >/dev/null 2>&1; done
else
	bad "the fork: $(cat "$T/fork" "$T/err")"
fi

echo "== e. the SDK"
# Parts b to d ran through the Python SDK, with no code for Kubernetes in it.
# This check makes sure that the SDK they ran is the SDK of this checkout,
# and not a version that is installed on the machine.
want="$(cd sdk/python/src/boxfork 2>/dev/null && pwd -P)"
got="$(sdk where 2>&1)"
if [ -n "$want" ] && [ "$got" = "$want" ]; then
	pass "b to d ran through the SDK of this checkout ($got)"
else
	bad "b to d did not run through the SDK of this checkout: it ran [$got], want [$want]"
fi

echo "== f. deleting the snapshot"
[ -n "${b:-}" ] && sdk kill "$b" >/dev/null 2>&1
if sdk delete-snapshot "$s" 2>"$T/err"; then
	pass "the SDK deleted snapshot $s"
else
	bad "the SDK could not delete the snapshot: $(cat "$T/err")"
fi
gone sandboxsnapshot "$obj" && pass "its SandboxSnapshot $obj is gone" || bad "its SandboxSnapshot is still there: $(kc get sandboxsnapshot "$obj" -o jsonpath='{.status.message}' 2>&1)"
code="$(registry "$node_a" HEAD "/v2/$NS/boxfork-snapshot/manifests/$digest" "$REG_LOGIN")"
[ "$code" = 404 ] && pass "the registry no longer has its manifest $digest (HTTP $code)" || bad "the registry still answers HTTP $code for $digest"
code="$(registry "$node_a" HEAD "/v2/$NS/boxfork-snapshot/manifests/$obj" "$REG_LOGIN")"
[ "$code" = 404 ] && pass "nor its tag $obj (HTTP $code)" || bad "its tag answers HTTP $code"
sdk kill "$a" >/dev/null 2>&1

echo "== g. a pool"
pool="$(sdk pool-create 2 2>"$T/err")"
if [ -n "$pool" ] && took="$(sdk pool-wait "$pool" 300 2>"$T/err")"; then
	pass "pool $pool has 2 sandboxes ready after $took s"
	out="$(sdk create --time 2>"$T/err")"
	p1="${out% *}"
	state="$(sdk pool "$pool" 2>&1)"
	[ -n "$p1" ] && pass "a create the pool serves gives a running sandbox in ${out#* } s; the pool is then $state" || bad "a create from the pool: $(cat "$T/err")"
	out="$(sdk run "$p1" echo served 2>&1)"
	[ "$out" = served ] && pass "it runs commands" || bad "the sandbox from the pool: $out"
	if took="$(sdk pool-wait "$pool" 300 2>"$T/err")"; then
		pass "the pool is full again, 2 of 2, after $took s more"
	else
		bad "the pool does not refill: $(cat "$T/err")"
	fi
	sdk kill "$p1" >/dev/null 2>&1
	# The times: a create the pool serves, the pool full each time, and a
	# cold one, which asks for other CPUs so that no pool serves it.
	: >"$T/warm"
	: >"$T/cold"
	i=0
	while [ "$i" -lt "$RUNS" ]; do
		sdk pool-wait "$pool" 300 >/dev/null 2>&1
		out="$(sdk create --time 2>/dev/null)" && echo "${out#* }" >>"$T/warm" && sdk kill "${out% *}" >/dev/null 2>&1
		out="$(sdk create --cpus 0.5 --time 2>/dev/null)" && echo "${out#* }" >>"$T/cold" && sdk kill "${out% *}" >/dev/null 2>&1
		i=$((i + 1))
	done
	note "create from the pool, $(grep -c . "$T/warm") runs: median $(median <"$T/warm") s, 90th percentile $(p90 <"$T/warm") s, $(spread <"$T/warm") s"
	note "cold create, $(grep -c . "$T/cold") runs: median $(median <"$T/cold") s, 90th percentile $(p90 <"$T/cold") s, $(spread <"$T/cold") s"
	[ "$(grep -c . "$T/warm")" -eq "$RUNS" ] && [ "$(grep -c . "$T/cold")" -eq "$RUNS" ] && pass "timed $RUNS creates of each kind" || bad "some timed creates failed"
	sdk pool-delete "$pool" >/dev/null 2>&1
else
	bad "the pool: $(cat "$T/err")"
fi

echo "== h. the registry"
code="$(registry "$node_a" GET /v2/_catalog)"
[ "$code" = 401 ] && pass "without the login the registry refuses (HTTP $code)" || bad "without the login the registry answers HTTP $code"
kc run proof-control --image="localhost/boxfork-helper:$TAG" --restart=Never --command -- sleep 900 >/dev/null
kc wait pod/proof-control --for=condition=Ready --timeout=2m >/dev/null 2>&1
ip_reg="$(ks get pod -l app.kubernetes.io/component=registry -o jsonpath='{.items[0].status.podIP}')"
node_ip="$(kubectl get node "$node_a" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}')"
for p in 5000 5001; do
	out="$(kc exec proof-control -- /boxfork-guest dial "$ip_reg:$p" 2>&1 | head -n 1)"
	case "$out" in
	*"i/o timeout"*) pass "a pod that is neither the agent nor a node cannot reach the registry at $ip_reg:$p ($out)" ;;
	*) bad "a pod reaches the registry at $ip_reg:$p: $out" ;;
	esac
done
x="$(sdk create 2>"$T/err")"
if [ -n "$x" ]; then
	for addr in "$ip_reg:5000" "$ip_reg:5001" "$node_ip:$REG_PORT"; do
		out="$(sdk run "$x" /.boxfork/guest dial "$addr" 2>&1)"
		case "$out" in
		*"i/o timeout"*) pass "a sandbox cannot reach the registry at $addr ($out)" ;;
		*) bad "a sandbox reaches the registry at $addr: $out" ;;
		esac
	done
	sdk kill "$x" >/dev/null 2>&1
else
	bad "could not make a sandbox: $(cat "$T/err")"
fi

echo "== i. a suspension"
y="$(sdk create --suspend-after 10 2>"$T/err")"
if [ -n "$y" ]; then
	sdk write "$y" /root/kept.txt "kept over a suspension" >/dev/null 2>&1
	# Suspended, its files saved and its Sandbox object deleted. The state
	# says "suspended" from the start of the save.
	k=0
	state=""
	left=1
	while [ "$k" -lt 120 ]; do
		state="$(sdk state "$y" 2>&1)"
		left="$(name_of "$y" | grep -c .)"
		[ "$state" = suspended ] && [ "$left" -eq 0 ] && break
		sleep 1
		k=$((k + 1))
	done
	[ "$state" = suspended ] && [ "$left" -eq 0 ] && pass "a sandbox idle for 10 s is suspended, and its Sandbox object is gone, after about $k s" ||
		bad "the idle sandbox is \"$state\", with $left Sandbox object(s)"
	out="$(sdk read "$y" /root/kept.txt 2>&1)"
	[ "$out" = "kept over a suspension" ] && pass "the next call brings it back, on $(node_of "$y"), with its file: \"$out\"" || bad "after the suspension: $out"
	sdk kill "$y" >/dev/null 2>&1
else
	bad "could not make a sandbox that suspends: $(cat "$T/err")"
fi

echo "== j. the node agent and the registry, out of the API service's reach"
api_sa="system:serviceaccount:$NS:$RELEASE-api"
# The subresource needs --subresource: "pods/exec" alone is the pod named exec.
for verb in create get; do
	out="$(kubectl auth can-i "$verb" pods --subresource=exec -n "$SYS" --as="$api_sa" 2>&1)"
	[ "$out" = no ] && pass "the API service cannot $verb pods/exec in $SYS, where the agent runs (can-i: $out)" ||
		bad "the API service can $verb pods/exec in $SYS: $out"
done
out="$(kubectl auth can-i create pods --subresource=exec -n "$NS" --as="$api_sa" 2>&1)"
[ "$out" = yes ] && pass "it still can in $NS, where the sandboxes run (can-i: $out)" || bad "the API service cannot exec in $NS: $out"
agent_ns="$(kubectl get pods -A -l app.kubernetes.io/component=agent -o jsonpath='{range .items[*]}{.metadata.namespace}{"\n"}{end}' | sort -u | tr '\n' ' ')"
[ "$agent_ns" = "$SYS " ] && pass "the agent pods are in $SYS only" || bad "the agent pods are in: $agent_ns"
level="$(kubectl get namespace "$NS" -o jsonpath='{.metadata.labels.pod-security\.kubernetes\.io/enforce}')"
printf '%s\n' "apiVersion: v1" "kind: Pod" "metadata: {name: proof-hostpath}" "spec:" \
	"  containers: [{name: c, image: \"localhost/boxfork-helper:$TAG\", command: [sleep, \"60\"]}]" \
	"  volumes: [{name: host, hostPath: {path: /run/containerd/containerd.sock}}]" >"$T/hostpath.yaml"
out="$(kc create --as="system:serviceaccount:$NS:$RELEASE-operator" -f "$T/hostpath.yaml" 2>&1)"
case "$out" in
*"violates PodSecurity"*hostPath*) pass "the operator, which may make pods in $NS (level $level), is refused one with a hostPath: $(echo "$out" | head -n 1 | cut -c 1-170)" ;;
*) bad "a pod with a hostPath in $NS: $out"; kc delete pod proof-hostpath --ignore-not-found >/dev/null 2>&1 ;;
esac
if kc logs "deploy/$RELEASE-operator" 2>&1 | grep -q '"pod_security_check":true'; then
	pass "the operator started after its own check: its namespace admits a sandbox's pod and refuses one with a hostPath"
else
	bad "the operator did not check the Pod Security of $NS: $(kc logs "deploy/$RELEASE-operator" 2>&1 | grep -m 1 'reconciling')"
fi
kubectl create namespace "$NS-unlabelled" >/dev/null 2>&1
out="$(helm install proof-unlabelled operator/chart -n "$NS-unlabelled" --dry-run=server 2>&1 | tail -n 1)"
case "$out" in
*"pod-security.kubernetes.io/enforce=baseline"*) pass "helm refuses to install into a namespace without the label: $(echo "$out" | cut -c 1-170)" ;;
*) bad "helm install into a namespace without the label: $out" ;;
esac
kubectl delete namespace "$NS-unlabelled" --ignore-not-found --wait=false >/dev/null 2>&1

echo "== k. an agent killed while a sandbox is paused for its save"
# sandbox_cid <id>: the containerd ID of a sandbox's container.
sandbox_cid() {
	c="$(kc get pod "$(name_of "$1")" -o jsonpath='{.status.containerStatuses[?(@.name=="sandbox")].containerID}')"
	echo "${c#containerd://}"
}
# task_state <node> <container ID>: RUNNING, PAUSED, or another state.
task_state() { $ENGINE exec "$1" ctr -n k8s.io task ls 2>/dev/null | awk -v id="$2" '$1 == id { print $3 }'; }
z="$(sdk create 2>"$T/err")"
if [ -n "$z" ]; then
	node_z="$(node_of "$z")"
	cid="$(sandbox_cid "$z")"
	# About 1 GiB of new files: containerd takes seconds to write their
	# difference, and the sandbox is paused all that time.
	sdk run "$z" sh -c 'dd if=/dev/urandom of=/root/big bs=1M count=1024 2>/dev/null; echo kept >/root/small' >/dev/null 2>"$T/err"
	agent="$(ks get pod -l app.kubernetes.io/component=agent --field-selector spec.nodeName="$node_z" -o jsonpath='{.items[0].metadata.name}')"
	acid="$(ks get pod "$agent" -o jsonpath='{.status.containerStatuses[0].containerID}')"
	restarts="$(ks get pod "$agent" -o jsonpath='{.status.containerStatuses[0].restartCount}')"
	sdk snapshot "$z" >"$T/ksnap" 2>&1 &
	snap_pid=$!
	state=""
	k=0
	while [ "$k" -lt 300 ]; do
		state="$(task_state "$node_z" "$cid")"
		[ "$state" = PAUSED ] && break
		sleep 0.1
		k=$((k + 1))
	done
	if [ "$state" = PAUSED ]; then
		# At once, with no SIGTERM first, as the OOM killer or an eviction
		# past its grace: the agent cannot resume the sandbox on its way out.
		$ENGINE exec "$node_z" crictl stop -t 0 "${acid#containerd://}" >/dev/null 2>&1
		pass "the agent $agent on $node_z was killed while sandbox $z was paused for its save (state: $(task_state "$node_z" "$cid"))"
		k=0
		while [ "$k" -lt 120 ]; do
			now="$(ks get pod "$agent" -o jsonpath='{.status.containerStatuses[0].restartCount} {.status.containerStatuses[0].ready}')"
			[ "$now" = "$((restarts + 1)) true" ] && break
			sleep 1
			k=$((k + 1))
		done
		note "the agent: restarts and ready: $now, after $k s"
		k=0
		while [ "$k" -lt 60 ]; do
			state="$(task_state "$node_z" "$cid")"
			[ "$state" = RUNNING ] && break
			sleep 1
			k=$((k + 1))
		done
		[ "$state" = RUNNING ] && pass "after the agent started again, the sandbox runs (task $state)" || bad "the sandbox after the agent started again: task $state"
		out="$(ks logs "$agent" 2>&1 | grep -m 1 'resumed sandboxes')"
		case "$out" in
		*"$cid"*) pass "the new agent resumed it at its start: $(echo "$out" | cut -c 1-160)" ;;
		*) bad "the new agent did not say it resumed $cid: $out" ;;
		esac
		out="$(sdk run "$z" cat /root/small 2>&1)"
		[ "$out" = kept ] && pass "the sandbox runs commands and has its files: \"$out\"" || bad "the sandbox after it was resumed: $out"
		if wait "$snap_pid"; then
			bad "the snapshot the killed agent was saving did not fail: $(cat "$T/ksnap")"
		else
			case "$(cat "$T/ksnap")" in
			*"did not end"*) pass "the snapshot fails with the reason, and no agent tries it again: $(grep -o 'the save of the files.*evicted' "$T/ksnap" | head -n 1)" ;;
			*) bad "the snapshot failed for another reason: $(cat "$T/ksnap")" ;;
			esac
		fi
	else
		bad "the sandbox was not seen paused in its save (task $state); the save: $(cat "$T/ksnap")"
		wait "$snap_pid"
	fi
	sdk kill "$z" >/dev/null 2>&1
else
	bad "could not make a sandbox: $(cat "$T/err")"
fi

echo "== l. a snapshot after the tag of the sandbox's image moved on its node"
w="$(sdk create 2>"$T/err")"
if [ -n "$w" ]; then
	node_w="$(node_of "$w")"
	pod_w="$(name_of "$w")"
	tag="$(kc get pod "$pod_w" -o jsonpath='{.status.containerStatuses[?(@.name=="sandbox")].image}')"
	id="$(kc get pod "$pod_w" -o jsonpath='{.status.containerStatuses[?(@.name=="sandbox")].imageID}')"
	sdk write "$w" /root/l.txt from-W >/dev/null 2>&1
	# The tag now names another image on the node: the helper's.
	if $ENGINE exec "$node_w" ctr -n k8s.io images tag --force "localhost/boxfork-helper:$TAG" "$tag" >/dev/null 2>"$T/err"; then
		RETAG="$node_w $tag $id"
		note "on $node_w, $tag now names $($ENGINE exec "$node_w" ctr -n k8s.io images ls "name==$tag" 2>/dev/null | awk 'NR == 2 { print $3 }'), not $id"
		out="$(sdk snapshot "$w" 2>"$T/err")"
		$ENGINE exec "$node_w" ctr -n k8s.io images tag --force "$id" "$tag" >/dev/null 2>&1 && RETAG=""
		s2="${out% *}"
		if [ -n "$s2" ]; then
			c="$(sdk create --snapshot "$s2" 2>"$T/err")"
			got="$(sdk run "$c" sh -c '. /etc/os-release; echo "$ID $VERSION_ID $(cat /root/l.txt)"' 2>&1)"
			[ "$got" = "ubuntu 24.04 from-W" ] && pass "a sandbox from snapshot $s2 has the image $w started from and its file: $got" ||
				bad "a sandbox from the snapshot after the tag moved: $got"
			sdk kill "$c" >/dev/null 2>&1
			sdk delete-snapshot "$s2" >/dev/null 2>&1
		else
			case "$(cat "$T/err")" in
			*"not the one under the container"*) pass "the snapshot fails with a clear reason: $(cat "$T/err")" ;;
			*) bad "the snapshot after the tag moved: $(cat "$T/err")" ;;
			esac
		fi
	else
		bad "could not move the tag $tag on $node_w: $(cat "$T/err")"
	fi
	sdk kill "$w" >/dev/null 2>&1
else
	bad "could not make a sandbox: $(cat "$T/err")"
fi

echo
if [ "$FAILS" -eq 0 ]; then
	echo "all checks passed"
else
	echo "$FAILS check(s) failed"
	exit 1
fi
