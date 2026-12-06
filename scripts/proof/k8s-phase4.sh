#!/bin/sh
# Proves phase 4 of boxfork on Kubernetes, on a kind cluster with gVisor and
# at least two worker nodes:
#
#   a. a fresh install of the chart, with the API service, the operator and
#      the registry on one worker: their claims are on the disk of that
#      node, and the drain is of the other worker;
#   b. a cordon: no new sandbox goes to a cordoned node;
#   c. each sandbox has a PodDisruptionBudget, and a plain eviction of its
#      pod is refused;
#   d. kubectl drain of the node of four sandboxes, three from the SDK and
#      one made with kubectl: each moves to the other worker with its
#      files, under the same ID and the same Sandbox object. A command sent
#      while it moves waits and runs in the next pod. Its processes do not
#      move;
#   e. a node agent told to stop in a save ends the save first, and its
#      snapshot is Ready;
#   f. an upgrade of the node agents replaces one at a time;
#   g. a Sandbox that asks for a GPU on a cluster with none leaves a pod
#      that waits with a request of nvidia.com/gpu and the reason
#      Unschedulable: what the cluster autoscaler adds a node for.
#
# Run scripts/proof/k8s-phase1.sh and k8s-phase2.sh against the same
# cluster for the checks of the earlier phases.
#
# It prints PASS or FAIL for each check and exits 1 if one failed. It leaves
# the chart installed, the nodes uncordoned, and removes what it made for
# the checks.
#
#   KUBECONFIG=... CLUSTER=boxfork2 scripts/proof/k8s-phase4.sh
#
# With Podman, also KIND_EXPERIMENTAL_PROVIDER=podman and CONTAINER_CONNECTION.
# Make the cluster with WORKERS=2 scripts/kind-gvisor.sh. Settings: CLUSTER
# (kind cluster, default boxfork), NS (default boxfork), RELEASE (default
# bf), SYS (the namespace of the agent and the registry, default
# NS-RELEASE-system), TAG (image tag, default dev), BUILD (no: use the
# images in the nodes), SAVE_MB (the size of the file of the save that the
# agent ends when it is told to stop, default 512).
set -u
cd "$(dirname "$0")/../.." || exit 2

CLUSTER="${CLUSTER:-boxfork}"
NS="${NS:-boxfork}"
RELEASE="${RELEASE:-bf}"
SYS="${SYS:-$NS-$RELEASE-system}"
TAG="${TAG:-dev}"
BUILD="${BUILD:-yes}"
SAVE_MB="${SAVE_MB:-512}"
[ -n "${KUBECONFIG:-}" ] || { echo "set KUBECONFIG to the kubeconfig of the kind cluster"; exit 2; }
if [ "${KIND_EXPERIMENTAL_PROVIDER:-}" = podman ]; then ENGINE=podman; else ENGINE=docker; fi

T="$(mktemp -d)"
FAILS=0
PF=""
CORDONED=""
pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS + 1)); }
note() { echo "      $*"; }
kc() { kubectl -n "$NS" "$@"; }
ks() { kubectl -n "$SYS" "$@"; }
sdk() { python3 -I scripts/proof/sdk_cli.py "$@"; }
# name_of <id>: the Sandbox of a sandbox the API made; a Sandbox made with
# kubectl has its ID as its name.
name_of() {
	n="$(kc get sandboxes -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.labels.boxfork\.id}{"\n"}{end}' |
		awk -v id="$1" '$2 == id { print $1 }')"
	echo "${n:-$1}"
}
sbx() { kc get sandbox "$(name_of "$1")" -o jsonpath="$2" 2>&1; }
# sleeping <id>: how many "sleep 1000" run in the sandbox. The pattern does
# not match the command line of the shell or of grep that look.
sleeping() { sdk run "$1" sh -c 'for p in /proc/[0-9]*/cmdline; do tr "\0" " " <"$p"; echo; done 2>/dev/null | grep -c "^[s]leep 1000 *$"' 2>&1; }
nodes() { kind get nodes --name "$CLUSTER" 2>/dev/null; }
workers() { kubectl get nodes -l '!node-role.kubernetes.io/control-plane' -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}'; }
now() { python3 -c 'import time; print("%.3f" % time.time())'; }
since() { python3 -c "import sys, time; print('%.1f' % (time.time() - float(sys.argv[1])))" "$1"; }
median() { sort -n | awk '{ v[NR] = $1 } END { if (NR % 2) print v[(NR + 1) / 2]; else printf "%.1f\n", (v[NR / 2] + v[NR / 2 + 1]) / 2 }'; }
cleanup() {
	for n in $CORDONED; do
		kubectl uncordon "$n" >/dev/null 2>&1
	done
	if [ -n "$PF" ]; then
		kill "$PF" 2>/dev/null
		wait "$PF" 2>/dev/null
	fi
	kc delete sandbox proof-drain proof-gpu --ignore-not-found --wait=false >/dev/null 2>&1
}
trap cleanup EXIT
cordon() { kubectl cordon "$1" >/dev/null && CORDONED="$CORDONED $1"; }
uncordon() {
	kubectl uncordon "$1" >/dev/null
	CORDONED="$(echo "$CORDONED" | tr ' ' '\n' | grep -vx "$1" | tr '\n' ' ')"
}

echo "== cluster $CLUSTER: $(kubectl version -o json 2>/dev/null | sed -n 's/.*"gitVersion": *"\([^"]*\)".*/\1/p' | tail -n 1), nodes: $(nodes | tr '\n' ' ')"
kubectl get runtimeclass gvisor gvisor-offline >/dev/null 2>&1 || { echo "no RuntimeClass gvisor or gvisor-offline: run scripts/kind-gvisor.sh first"; exit 2; }
[ "$(workers | wc -l)" -ge 2 ] || { echo "the cluster has fewer than 2 worker nodes: make it with WORKERS=2 scripts/kind-gvisor.sh"; exit 2; }
kubeadm="$(kubectl -n kube-system get configmap kubeadm-config -o jsonpath='{.data.ClusterConfiguration}')"
POD_CIDR="$(echo "$kubeadm" | sed -n 's/^ *podSubnet: *//p')"
SERVICE_CIDR="$(echo "$kubeadm" | sed -n 's/^ *serviceSubnet: *//p')"
NODE_CIDR="$($ENGINE network inspect kind | sed -n 's/.*"[Ss]ubnet": *"\([0-9.]*\/[0-9]*\)".*/\1/p' | head -n 1)"
[ -n "$POD_CIDR" ] && [ -n "$SERVICE_CIDR" ] && [ -n "$NODE_CIDR" ] || { echo "could not read the cluster's address ranges"; exit 2; }
INFRA="$(workers | sed -n 1p)"
TARGET="$(workers | sed -n 2p)"
echo "== the API service, the operator and the registry go to $INFRA; the drain is of $TARGET"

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

echo "== a. a fresh install of the chart, on $INFRA"
# The agents remove the finalizers of the SandboxSnapshots: delete them first.
kc delete sandboxsnapshots --all --wait=true --timeout=2m >/dev/null 2>&1
helm uninstall "$RELEASE" -n "$NS" --wait >/dev/null 2>&1
kubectl delete namespace "$NS" "$SYS" --ignore-not-found --wait=true --timeout=3m >/dev/null
kubectl apply --server-side --force-conflicts -f operator/chart/crds/ >/dev/null
kubectl create namespace "$NS" >/dev/null
kubectl label namespace "$NS" pod-security.kubernetes.io/enforce=baseline >/dev/null
# The other workers take nothing during the install: the parts with a
# claim, the API service and the registry, stay on the node of their disk.
for w in $(workers); do
	[ "$w" = "$INFRA" ] || cordon "$w"
done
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
for d in "$NS operator" "$NS api" "$SYS registry"; do
	set -- $d
	if kubectl -n "$1" rollout status "deploy/$RELEASE-$2" --timeout=5m >/dev/null 2>&1; then
		on="$(kubectl -n "$1" get pods -l app.kubernetes.io/component="$2" -o jsonpath='{.items[0].spec.nodeName}')"
		[ "$on" = "$INFRA" ] && pass "the $2 runs on $INFRA" || bad "the $2 runs on $on, not $INFRA"
	else
		bad "the $2 Deployment is not Ready in $1: $(kubectl -n "$1" get pods -l app.kubernetes.io/component="$2" --no-headers 2>&1)"
	fi
done
ks rollout status "ds/$RELEASE-agent" --timeout=3m >/dev/null 2>&1 || bad "the node agent is not Ready: $(ks get pods --no-headers 2>&1)"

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
case "$(sdk info)" in
*'"snapshots": true'*) pass "the API service reports snapshots: the node agent saves" ;;
*) bad "the API service does not report snapshots: $(kc logs "deploy/$RELEASE-api" 2>&1 | grep -m 1 'snapshot')" ;;
esac
case "$(kc logs "deploy/$RELEASE-operator" 2>&1 | grep -m 1 'reconciling Sandboxes')" in
*'"move_on_drain":true'*) pass "the operator moves the sandboxes of a drained node (--move-on-drain)" ;;
*) bad "the operator does not move sandboxes: $(kc logs "deploy/$RELEASE-operator" 2>&1 | grep -m 1 'reconciling')" ;;
esac
for w in $(workers); do
	[ "$w" = "$INFRA" ] || uncordon "$w"
done

echo "== b. a cordon: no new sandbox goes to $INFRA"
cordon "$INFRA"
ids=""
for _ in 1 2 3; do
	id="$(sdk create 2>"$T/err")"
	[ -n "$id" ] || { bad "could not make a sandbox: $(cat "$T/err")"; exit 1; }
	ids="$ids $id"
done
kc apply -f - >/dev/null <<'EOF'
apiVersion: boxfork.dev/v1alpha1
kind: Sandbox
metadata:
  name: proof-drain
spec:
  image: ubuntu:24.04
EOF
if kc wait sandbox/proof-drain --for=jsonpath='{.status.phase}'=Running --timeout=3m >/dev/null 2>&1; then
	# The API service takes it in within --adopt-every.
	k=0
	until sdk run proof-drain true >/dev/null 2>&1 || [ "$k" -ge 30 ]; do
		sleep 1
		k=$((k + 1))
	done
	ids="$ids proof-drain"
else
	bad "the Sandbox made with kubectl does not run: $(kc get sandbox proof-drain -o jsonpath='{.status.phase}: {.status.message}' 2>&1)"
fi
for id in $ids; do
	on="$(sbx "$id" '{.status.nodeName}')"
	[ "$on" = "$TARGET" ] && pass "$id went to $on, not to the cordoned $INFRA" || bad "$id is on $on"
done
uncordon "$INFRA"

echo "== c. each sandbox has a budget, and a plain eviction of its pod is refused"
for id in $ids; do
	name="$(name_of "$id")"
	sdk run "$id" sh -c "mkdir -p /work && echo 'files of $id' >/work/note.txt && head -c 20000000 /dev/urandom >/work/blob && sha256sum /work/blob | cut -c 1-64 >/work/blob.sum && (nohup sleep 1000 >/dev/null 2>&1 &)" >/dev/null 2>"$T/err" ||
		bad "could not write the files of $id: $(cat "$T/err")"
	echo "$id $(sdk run "$id" cat /work/blob.sum 2>/dev/null)" >>"$T/sums"
	procs="$(sleeping "$id")"
	[ "$procs" = 1 ] || bad "$id: the check of its processes does not see its \"sleep 1000\": $procs"
	allowed="$(kc get pdb "$name" -o jsonpath='{.spec.minAvailable} {.status.disruptionsAllowed} {.spec.selector.matchLabels.boxfork\.dev/sandbox}' 2>&1)"
	[ "$allowed" = "1 0 $name" ] && pass "$id: its PodDisruptionBudget $name has minAvailable 1 and allows 0 disruptions" || bad "$id: its budget: $allowed"
done
first="${ids# }"
first="${first%% *}"
pod="$(sbx "$first" '{.status.podName}')"
printf '{"apiVersion":"policy/v1","kind":"Eviction","metadata":{"name":"%s","namespace":"%s"}}' "$pod" "$NS" >"$T/eviction.json"
out="$(kubectl create --raw "/api/v1/namespaces/$NS/pods/$pod/eviction" -f "$T/eviction.json" 2>&1)"
case "$out" in
*"disruption budget"*) pass "an eviction of the pod $pod is refused: $(echo "$out" | sed 's/^Error from server (TooManyRequests): //' | cut -c 1-110)" ;;
*) bad "an eviction of the pod $pod: $out" ;;
esac
[ "$(sbx "$first" '{.status.podName}{.status.move}')" = "$pod" ] && pass "the pod $pod still runs, and no move started" || bad "after the refused eviction: $(sbx "$first" '{.status}')"

echo "== d. kubectl drain $TARGET"
before=""
for id in $ids; do
	before="$before $id=$(sbx "$id" '{.metadata.uid}')"
done
start="$(now)"
kubectl drain "$TARGET" --ignore-daemonsets --delete-emptydir-data --timeout=10m >"$T/drain" 2>&1 &
drain_pid=$!
CORDONED="$CORDONED $TARGET"
# A command while the sandbox moves, after the save: the old pod is deleted,
# and the command waits for the next pod. Under gVisor, /proc/uptime counts
# from the start of the pod: less than the time since the drain started
# shows that the next pod ran it.
k=0
until [ "$(sbx "$first" '{.status.move.step}')" = Starting ] || [ "$k" -ge 300 ]; do
	sleep 0.05
	k=$((k + 1))
done
step="$(sbx "$first" '{.status.move.step}')"
cmd_start="$(now)"
out="$(sdk run "$first" sh -c 'cat /work/note.txt; cut -d " " -f 1 /proc/uptime' 2>&1)"
cmd_took="$(since "$cmd_start")"
drain_took="$(since "$start")"
note_got="$(echo "$out" | sed -n 1p)"
up="$(echo "$out" | sed -n 2p)"
if [ "$step" = Starting ] && [ "$note_got" = "files of $first" ] && [ -n "$up" ] &&
	python3 -c 'import sys; sys.exit(0 if float(sys.argv[1]) < float(sys.argv[2]) else 1)' "$up" "$drain_took"; then
	pass "a command sent while $first moved (step $step) waited $cmd_took s and ran in the next pod, up $up s of the $drain_took s since the drain: \"$note_got\""
else
	bad "a command while $first moved (step \"$step\"): \"$out\", $drain_took s since the drain"
fi
if wait "$drain_pid"; then
	pass "kubectl drain $TARGET ended in $(since "$start") s"
else
	bad "kubectl drain $TARGET: $(tail -n 5 "$T/drain")"
fi
note "the drain: $(grep -c 'will retry after' "$T/drain") evictions refused while the operator moved the sandboxes; $(grep -c '^pod/.* evicted' "$T/drain") pods evicted"
left="$(kc get pods --field-selector "spec.nodeName=$TARGET" -o name 2>&1)"
[ -z "$left" ] && pass "no pod of $NS is left on $TARGET" || bad "pods on $TARGET: $left"
for id in $ids; do
	name="$(name_of "$id")"
	st="$(sbx "$id" '{.status.phase} {.status.nodeName} {.status.moves} {.status.podName}')"
	uid="$(sbx "$id" '{.metadata.uid}')"
	case " $before " in
	*" $id=$uid "*) same=yes ;;
	*) same=no ;;
	esac
	if [ "$st" = "Running $INFRA 1 $name-m1" ] && [ "$same" = yes ] && [ -z "$(sbx "$id" '{.status.move}')" ]; then
		pass "$id moved to $INFRA: the same Sandbox $name (uid $uid), its pod now $name-m1"
	else
		bad "$id after the drain: $st, same uid $same, move $(sbx "$id" '{.status.move}')"
	fi
	got="$(sdk run "$id" sh -c 'cat /work/note.txt; sha256sum /work/blob | cut -c 1-64; hostname' 2>&1 | tr '\n' ' ')"
	want="files of $id $(awk -v id="$id" '$1 == id { print $2 }' "$T/sums") $name "
	[ "$got" = "$want" ] && pass "$id has its files through the SDK, by its ID: note, 20 MB blob with the same sha256, host name $name" ||
		bad "$id after the move: \"$got\", want \"$want\""
	procs="$(sleeping "$id")"
	[ "$procs" = 0 ] && pass "$id: its processes did not move: the \"sleep 1000\" that ran before the drain is gone (files only)" || bad "$id: \"sleep 1000\" runs after the move: $procs"
	policy="$(sbx "$id" '{.status.conditions[?(@.type=="NetworkPolicy")].status}')"
	[ "$policy" = True ] && pass "$id: the operator saw the network policy in effect on its next pod" || bad "$id: NetworkPolicy condition \"$policy\""
done
kc logs "deploy/$RELEASE-operator" 2>/dev/null | grep '"a sandbox moved"' | sed -n 's/.*"seconds":\([0-9.]*\).*/\1/p' >"$T/moves"
note "the operator's moves: $(wc -l <"$T/moves" | tr -d ' '), seconds from the cordon to the next pod under the policy: $(sort -n "$T/moves" | tr '\n' ' ')(median $(median <"$T/moves"))"
note "the agent's saves: $(ks logs -l app.kubernetes.io/component=agent --tail=-1 2>/dev/null | grep '"snapshot saved"' | grep -- '-move' | sed 's/.*"layer_bytes":\([0-9]*\).*"save_ms":\([0-9]*\).*"push_ms":\([0-9]*\).*/\1 B save \2 ms push \3 ms;/' | tr '\n' ' ')"
uncordon "$TARGET"

echo "== e. a node agent told to stop in a save ends the save first"
z="$(sdk create 2>"$T/err")"
if [ -n "$z" ]; then
	node_z="$(sbx "$z" '{.status.nodeName}')"
	sdk run "$z" sh -c "head -c ${SAVE_MB}000000 /dev/urandom >/root/big && echo kept >/root/small" >/dev/null 2>"$T/err" || bad "could not write $SAVE_MB MB in $z: $(cat "$T/err")"
	agent="$(ks get pods -l app.kubernetes.io/component=agent --field-selector "spec.nodeName=$node_z" -o jsonpath='{.items[0].metadata.name}')"
	sdk snapshot "$z" >"$T/zsnap" 2>&1 &
	snap_pid=$!
	k=0
	obj=""
	while [ "$k" -lt 100 ]; do
		obj="$(kc get sandboxsnapshots -o jsonpath='{range .items[*]}{.metadata.name} {.spec.sandbox} {.status.phase}{"\n"}{end}' | awk -v n="$(name_of "$z")" '$2 == n && $3 == "Pending" { print $1 }')"
		[ -n "$obj" ] && break
		sleep 0.1
		k=$((k + 1))
	done
	ks logs -f "$agent" >"$T/agentlog" 2>&1 &
	log_pid=$!
	stop_start="$(now)"
	kubectl -n "$SYS" delete pod "$agent" --wait=true --timeout=6m >/dev/null 2>&1
	stopped="$(since "$stop_start")"
	kill "$log_pid" 2>/dev/null
	wait "$log_pid" 2>/dev/null
	if wait "$snap_pid"; then
		pass "the agent $agent of $node_z, told to stop while it saved $obj, took $stopped s to stop, and the snapshot is Ready: $(cut -d ' ' -f 1 "$T/zsnap")"
	else
		bad "the snapshot of $z while its agent stopped: $(cat "$T/zsnap"), the agent stopped in $stopped s"
	fi
	case "$(grep '"snapshot saved"' "$T/agentlog")" in
	*"$obj"*) pass "the stopped agent's log has the save of $obj: $(grep '"snapshot saved"' "$T/agentlog" | grep "$obj" | sed 's/.*"layer_bytes"/"layer_bytes"/' | cut -c 1-80)" ;;
	*) bad "the stopped agent's log has no save of $obj: $(tail -n 3 "$T/agentlog" | cut -c 1-200)" ;;
	esac
	sdk kill "$z" >/dev/null 2>&1
	ks rollout status "ds/$RELEASE-agent" --timeout=3m >/dev/null 2>&1
	sdk delete-snapshot "$(cut -d " " -f 1 "$T/zsnap")" >/dev/null 2>"$T/err" || bad "could not delete the snapshot of $z: $(cat "$T/err")"
else
	bad "could not make a sandbox: $(cat "$T/err")"
fi

echo "== f. an upgrade of the node agents replaces one at a time"
strategy="$(ks get ds "$RELEASE-agent" -o jsonpath='{.spec.updateStrategy.type} {.spec.updateStrategy.rollingUpdate.maxUnavailable} {.spec.template.spec.terminationGracePeriodSeconds}')"
note "the DaemonSet: $strategy"
ks rollout restart "ds/$RELEASE-agent" >/dev/null
most=0
k=0
while [ "$k" -lt 600 ]; do
	down="$(ks get ds "$RELEASE-agent" -o jsonpath='{.status.numberUnavailable}')"
	[ "${down:-0}" -gt "$most" ] && most="${down:-0}"
	ks rollout status "ds/$RELEASE-agent" --timeout=1s >/dev/null 2>&1 && break
	sleep 0.2
	k=$((k + 1))
done
total="$(ks get ds "$RELEASE-agent" -o jsonpath='{.status.desiredNumberScheduled}')"
if [ "$most" -le 1 ] && ks rollout status "ds/$RELEASE-agent" --timeout=1s >/dev/null 2>&1; then
	pass "the rollout of $total agents ended with at most $most agent down at a time ($strategy)"
else
	bad "the rollout: at most $most agents down at a time, of $total"
fi

echo "== g. a sandbox that waits for a GPU"
kc apply -f - >/dev/null <<'EOF'
apiVersion: boxfork.dev/v1alpha1
kind: Sandbox
metadata:
  name: proof-gpu
spec:
  image: ubuntu:24.04
  gpus: 1
EOF
k=0
until [ -n "$(kc get pod proof-gpu -o jsonpath='{.status.conditions[?(@.type=="PodScheduled")].reason}' 2>/dev/null)" ] || [ "$k" -ge 60 ]; do
	sleep 1
	k=$((k + 1))
done
sched="$(kc get pod proof-gpu -o jsonpath='{.status.phase} {.spec.containers[0].resources.requests.nvidia\.com/gpu} {.status.conditions[?(@.type=="PodScheduled")].reason}' 2>&1)"
why="$(kc get pod proof-gpu -o jsonpath='{.status.conditions[?(@.type=="PodScheduled")].message}' 2>&1)"
case "$sched:$why" in
"Pending 1 Unschedulable:"*"nvidia.com/gpu"*) pass "its pod waits with a request of 1 nvidia.com/gpu and the reason Unschedulable, the signal of the cluster autoscaler: $why" ;;
*) bad "the pod of a GPU sandbox: $sched: $why" ;;
esac
note "the Sandbox says: $(kc get sandbox proof-gpu -o jsonpath='{.status.phase}: {.status.message}' 2>&1)"
kc delete sandbox proof-gpu --wait=true --timeout=1m >/dev/null 2>&1

for id in $ids; do
	if [ "$id" = proof-drain ]; then
		kc delete sandbox proof-drain --wait=true --timeout=2m >/dev/null 2>&1
	else
		sdk kill "$id" >/dev/null 2>&1
	fi
done
# The garbage collector of Kubernetes deletes them through their owner
# reference, and the agent then deletes their images: give it a minute.
k=0
gone_start="$(now)"
until left="$(kc get sandboxsnapshots -o name 2>/dev/null | grep -c -- '-move')" && [ "$left" = 0 ] || [ "$k" -ge 60 ]; do
	sleep 1
	k=$((k + 1))
done
[ "$left" = 0 ] && pass "the snapshots of the moves went with their Sandboxes, in $(since "$gone_start") s" || bad "$left snapshots of moves are left: $(kc get sandboxsnapshots --no-headers 2>&1)"

echo
if [ "$FAILS" -eq 0 ]; then
	echo "all checks passed"
else
	echo "$FAILS check(s) failed"
	exit 1
fi
