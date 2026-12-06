#!/bin/sh
# Proves phase 1 of boxfork on Kubernetes, on a kind cluster with gVisor:
#
#   a. a fresh install of the chart, with the operator and the API service
#      Ready;
#   b. a Sandbox made with kubectl runs, under gVisor;
#   c. the Python SDK, through the API service, makes a sandbox, runs a
#      command, writes and reads a file and kills it, and its Sandbox and pod
#      are gone after;
#   d. the Python SDK runs a command in the Sandbox made with kubectl;
#   e. a sandbox cannot reach another sandbox's pod, nor the cloud metadata
#      address 169.254.169.254;
#   f. a Sandbox that asks for a GPU on a cluster without one stays Pending
#      and says why.
#
# It prints PASS or FAIL for each check and exits 1 if one failed. It leaves
# the chart installed and removes what it made for the checks.
#
#   KUBECONFIG=~/.kube/kind-boxfork scripts/proof/k8s-phase1.sh
#
# With Podman, also KIND_EXPERIMENTAL_PROVIDER=podman and CONTAINER_CONNECTION.
# Make the cluster first with scripts/kind-gvisor.sh. Settings: CLUSTER (kind
# cluster, default boxfork), NS (namespace, default boxfork), RELEASE (default
# bf), TAG (image tag, default dev), BUILD (no: use the images in the nodes),
# PORT (local port of the API; default: a free one).
set -u
cd "$(dirname "$0")/../.." || exit 2

CLUSTER="${CLUSTER:-boxfork}"
NS="${NS:-boxfork}"
RELEASE="${RELEASE:-bf}"
TAG="${TAG:-dev}"
BUILD="${BUILD:-yes}"
PORT="${PORT:-}"
METADATA=169.254.169.254
[ -n "${KUBECONFIG:-}" ] || { echo "set KUBECONFIG to the kubeconfig of the kind cluster"; exit 2; }
if [ "${KIND_EXPERIMENTAL_PROVIDER:-}" = podman ]; then ENGINE=podman; else ENGINE=docker; fi

T="$(mktemp -d)"
FAILS=0
PF=""
pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS + 1)); }
note() { echo "      $*"; }
kc() { kubectl -n "$NS" "$@"; }
sdk() { python3 -I scripts/proof/sdk_cli.py "$@"; }
# name_of <id>: the Sandbox of a sandbox the API made.
name_of() {
	kc get sandboxes -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.labels.boxfork\.id}{"\n"}{end}' |
		awk -v id="$1" '$2 == id { print $1 }'
}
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
cleanup() {
	if [ -n "$PF" ]; then
		kill "$PF" 2>/dev/null
		wait "$PF" 2>/dev/null
	fi
	for node in $(nodes); do
		$ENGINE exec "$node" ip addr del "$METADATA/32" dev lo >/dev/null 2>&1
	done
	kc delete sandbox proof-kubectl proof-gpu --ignore-not-found --wait=false >/dev/null 2>&1
	kc delete pod proof-control --ignore-not-found --wait=false >/dev/null 2>&1
}
trap cleanup EXIT

echo "== cluster $CLUSTER: $(kubectl version -o json 2>/dev/null | sed -n 's/.*"gitVersion": *"\([^"]*\)".*/\1/p' | tail -n 1), nodes: $(nodes | tr '\n' ' ')"
kubectl get runtimeclass gvisor >/dev/null 2>&1 || { echo "no RuntimeClass gvisor: run scripts/kind-gvisor.sh first"; exit 2; }

# The images, built from this checkout and loaded into every node.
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

echo "== a. a fresh install of the chart"
helm uninstall "$RELEASE" -n "$NS" --wait >/dev/null 2>&1
kubectl delete namespace "$NS" --ignore-not-found --wait=true --timeout=3m >/dev/null
kubectl apply --server-side --force-conflicts -f operator/chart/crds/ >/dev/null
if helm install "$RELEASE" operator/chart -n "$NS" --create-namespace \
	--set image.repository=localhost/boxfork-operator --set image.tag="$TAG" \
	--set helperImage.repository=localhost/boxfork-helper --set helperImage.tag="$TAG" \
	--wait --timeout 6m >"$T/helm" 2>&1; then
	pass "helm install $RELEASE in the namespace $NS"
else
	bad "helm install: $(tail -n 3 "$T/helm")"
fi
for d in operator api; do
	if kc rollout status "deploy/$RELEASE-$d" --timeout=5m >/dev/null 2>&1; then
		pass "the $d Deployment is Ready"
	else
		bad "the $d Deployment is not Ready: $(kc get pods -l app.kubernetes.io/component="$d" --no-headers 2>&1)"
	fi
done

# kubectl picks a free local port and says which, unless PORT names one. It
# is started as itself, not through kc, so that $! is its process.
kubectl -n "$NS" port-forward "svc/$RELEASE-api" "$PORT:7070" >"$T/pf" 2>&1 &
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
*'"isolation": "gvisor"'*'"network_isolated": true'*) pass "the API service runs sandboxes under gVisor and saw the network keep them apart" ;;
*) bad "the API service does not report gVisor and network isolation" ;;
esac

echo "== b. a Sandbox made with kubectl"
kc apply -f - >/dev/null <<'EOF'
apiVersion: boxfork.dev/v1alpha1
kind: Sandbox
metadata:
  name: proof-kubectl
spec:
  image: ubuntu:24.04
EOF
if kc wait sandbox/proof-kubectl --for=jsonpath='{.status.phase}'=Running --timeout=3m >/dev/null 2>&1; then
	pass "kubectl apply of a Sandbox gives a Running pod: $(kc get sandbox proof-kubectl --no-headers 2>&1)"
else
	bad "the Sandbox made with kubectl does not run: $(kc get sandbox proof-kubectl -o jsonpath='{.status.phase}: {.status.message}' 2>&1)"
fi
class="$(kc get pod proof-kubectl -o jsonpath='{.spec.runtimeClassName}' 2>&1)"
[ "$class" = gvisor ] && pass "its pod has runtimeClassName gvisor" || bad "its pod has runtimeClassName \"$class\""
log="$(kc exec proof-kubectl -c sandbox -- dmesg 2>&1)"
case "$log" in
*"Starting gVisor"*) pass "its kernel log says \"$(echo "$log" | grep -m 1 'Starting gVisor')\"" ;;
*) bad "its kernel log does not say \"Starting gVisor\": $(echo "$log" | head -n 2)" ;;
esac
kernel="$(kc exec proof-kubectl -c sandbox -- uname -r 2>&1)"
case "$kernel" in
*-gvisor) pass "its uname -r is $kernel" ;;
*) bad "its uname -r is \"$kernel\", not gVisor's" ;;
esac

echo "== c. the Python SDK through the API service"
id="$(sdk create 2>"$T/err")"
if [ -n "$id" ]; then
	name="$(name_of "$id")"
	pass "Sandbox.create gave $id, the Sandbox $name"
	pod_class="$(kc get pod "$name" -o jsonpath='{.status.phase} {.spec.runtimeClassName}' 2>&1)"
	[ "$pod_class" = "Running gvisor" ] && pass "its pod $name is Running under gvisor" || bad "its pod: \"$pod_class\""
	out="$(sdk run "$id" uname -r 2>&1)"
	case "$out" in
	*-gvisor) pass "run(\"uname -r\") gives $out" ;;
	*) bad "run(\"uname -r\") gives \"$out\"" ;;
	esac
	sdk write "$id" /tmp/proof.txt "written through the SDK on Kubernetes" 2>"$T/err" || bad "files.write: $(cat "$T/err")"
	out="$(sdk read "$id" /tmp/proof.txt 2>&1)"
	[ "$out" = "written through the SDK on Kubernetes" ] && pass "files.write then files.read give back \"$out\"" || bad "files.read gives \"$out\""
	out="$(sdk kill "$id" 2>&1)"
	[ "$out" = killed ] && pass "kill()" || bad "kill(): $out"
	if gone sandbox "$name" && gone pod "$name"; then
		pass "after kill() the Sandbox $name and its pod are gone"
	else
		bad "after kill(): $(kc get sandbox,pod "$name" --no-headers 2>&1)"
	fi
else
	bad "Sandbox.create: $(cat "$T/err")"
fi

echo "== d. the Python SDK in the Sandbox made with kubectl"
k=0
out=""
while [ "$k" -lt 30 ]; do
	out="$(sdk run proof-kubectl hostname 2>&1)" && break
	sleep 1
	k=$((k + 1))
done
[ "$out" = proof-kubectl ] && pass "Sandbox.connect(\"proof-kubectl\").run(\"hostname\") gives $out" || bad "the SDK in the Sandbox made with kubectl: $out"
out="$(sdk run proof-kubectl uname -r 2>&1)"
case "$out" in
*-gvisor) pass "and run(\"uname -r\") gives $out" ;;
*) bad "run(\"uname -r\") gives \"$out\"" ;;
esac

echo "== e. the network"
ip_api="$(kc get pod -l app.kubernetes.io/component=api -o jsonpath='{.items[0].status.podIP}')"
a="$(sdk create 2>"$T/err")"
b="$(sdk create 2>>"$T/err")"
if [ -n "$a" ] && [ -n "$b" ]; then
	ip_b="$(kc get sandbox "$(name_of "$b")" -o jsonpath='{.status.podIP}')"
	note "sandbox A $a, sandbox B $b at $ip_b, the API pod at $ip_api"
	# Port 1 is closed everywhere: an address in reach answers "connection
	# refused" at once, one that is cut off answers nothing.
	out="$(sdk run "$a" /.boxfork/guest dial "$ip_api:1" 2>&1)"
	case "$out" in
	*"connection refused"*) pass "control: A reaches a pod that is not a sandbox ($out)" ;;
	*) bad "control: A does not reach the API pod: $out" ;;
	esac
	out="$(sdk run "$a" /.boxfork/guest dial "$ip_b:1" 2>&1)"
	case "$out" in
	*"i/o timeout"*) pass "A cannot reach B's pod IP $ip_b ($out)" ;;
	*) bad "A reaches B's pod IP $ip_b: $out" ;;
	esac
	# Something must answer at the metadata address for its block to show:
	# each node gets the address, and a pod that is not a sandbox reaches it.
	for node in $(nodes); do
		$ENGINE exec "$node" ip addr add "$METADATA/32" dev lo 2>/dev/null
	done
	kc run proof-control --image="localhost/boxfork-helper:$TAG" --restart=Never --command -- sleep 600 >/dev/null
	kc wait pod/proof-control --for=condition=Ready --timeout=2m >/dev/null 2>&1
	out="$(kc exec proof-control -- /boxfork-guest dial "$METADATA:80" 2>"$T/err")"
	case "$out" in
	*"connection refused"* | OK*) pass "control: a pod that is not a sandbox reaches $METADATA ($out)" ;;
	*) bad "control: a pod that is not a sandbox does not reach $METADATA: $out $(cat "$T/err")" ;;
	esac
	out="$(sdk run "$a" /.boxfork/guest dial "$METADATA:80" 2>&1)"
	case "$out" in
	*"i/o timeout"*) pass "A cannot reach $METADATA ($out)" ;;
	*) bad "A reaches $METADATA: $out" ;;
	esac
	sdk kill "$a" >/dev/null 2>&1
	sdk kill "$b" >/dev/null 2>&1
else
	bad "could not make two sandboxes: $(cat "$T/err")"
fi
# A sandbox made with network=False reaches nothing, not even the pod that
# A reached above, from its first command on. A network plugin can apply a
# policy to a new pod some time after the pod runs, more so while other pods
# come and go, as A and B just did: the API service hands out a sandbox only
# once the operator saw the policy in effect on its pod.
c="$(sdk create --no-network 2>"$T/err")"
if [ -n "$c" ]; then
	out="$(sdk run "$c" /.boxfork/guest dial "$ip_api:1" 2>&1)"
	case "$out" in
	*"i/o timeout"* | *"unreachable"*) pass "a sandbox without network cannot reach the API pod, at its first command ($out)" ;;
	*) bad "a sandbox without network reaches the API pod: $out" ;;
	esac
	note "its conditions: $(kc get sandbox "$(name_of "$c")" -o jsonpath='{range .status.conditions[*]}{.type}={.status} {end}')"
	sdk kill "$c" >/dev/null 2>&1
else
	bad "could not make a sandbox without network: $(cat "$T/err")"
fi

echo "== f. a GPU on a cluster without one"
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
msg=""
while [ "$k" -lt 60 ]; do
	msg="$(kc get sandbox proof-gpu -o jsonpath='{.status.message}' 2>/dev/null)"
	case "$msg" in *nvidia.com/gpu*) break ;; esac
	sleep 1
	k=$((k + 1))
done
sleep 10
phase="$(kc get sandbox proof-gpu -o jsonpath='{.status.phase}' 2>&1)"
case "$phase:$msg" in
Pending:*"Insufficient nvidia.com/gpu"*) pass "a Sandbox asking for 1 GPU stays Pending: $msg" ;;
*) bad "the Sandbox asking for 1 GPU is \"$phase\": $msg" ;;
esac

echo
if [ "$FAILS" -eq 0 ]; then
	echo "all checks passed"
else
	echo "$FAILS check(s) failed"
	exit 1
fi
