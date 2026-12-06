#!/bin/sh
# Proves phase 1 of boxfork on Kubernetes, on a kind cluster with gVisor:
#
#   a. a fresh install of the chart, with the operator and the API service
#      Ready;
#   b. a Sandbox made with kubectl runs, under gVisor and the runtime's
#      default syscall filter;
#   c. the Python SDK, through the API service, makes a sandbox, runs a
#      command, writes and reads a file and kills it, and its Sandbox and pod
#      are gone after; the Sandbox carries the label of its release;
#   d. the Python SDK runs a command in the Sandbox made with kubectl;
#   e. a sandbox reaches the internet and looks up names, but not another
#      sandbox's pod, the cloud metadata address 169.254.169.254, the API
#      service, the operator, the Kubernetes API server or a kubelet, each of
#      which a pod that is not a sandbox reaches; a sandbox without network
#      runs under gvisor-offline, has no network device but lo, and reaches
#      nothing;
#   f. a Sandbox that asks for a GPU on a cluster without one stays Pending
#      and says why.
#
# It prints PASS or FAIL for each check and exits 1 if one failed. It leaves
# the chart installed and removes what it made for the checks.
#
#   KUBECONFIG=~/.kube/kind-boxfork scripts/proof/k8s-phase1.sh
#
# With Podman, also KIND_EXPERIMENTAL_PROVIDER=podman and CONTAINER_CONNECTION.
# Make the cluster first with scripts/kind-gvisor.sh. The chart is given the
# cluster's address ranges as kind has them. Settings: CLUSTER (kind
# cluster, default boxfork), NS (namespace, default boxfork), RELEASE (default
# bf), TAG (image tag, default dev), BUILD (no: use the images in the nodes;
# released: use the images of the release from GHCR, which are the defaults
# of the chart),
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
# An address on the internet that answers on port 443.
INTERNET="${INTERNET:-1.1.1.1:443}"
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
kubectl get runtimeclass gvisor gvisor-offline >/dev/null 2>&1 || { echo "no RuntimeClass gvisor or gvisor-offline: run scripts/kind-gvisor.sh first"; exit 2; }
# The cluster's address ranges as kind has them: its pods and services from
# kubeadm's settings, its nodes from the network "kind" of Docker or Podman.
kubeadm="$(kubectl -n kube-system get configmap kubeadm-config -o jsonpath='{.data.ClusterConfiguration}')"
POD_CIDR="$(echo "$kubeadm" | sed -n 's/^ *podSubnet: *//p')"
SERVICE_CIDR="$(echo "$kubeadm" | sed -n 's/^ *serviceSubnet: *//p')"
NODE_CIDR="$($ENGINE network inspect kind | sed -n 's/.*"[Ss]ubnet": *"\([0-9.]*\/[0-9]*\)".*/\1/p' | head -n 1)"
[ -n "$POD_CIDR" ] && [ -n "$SERVICE_CIDR" ] && [ -n "$NODE_CIDR" ] || { echo "could not read the cluster's address ranges: pods \"$POD_CIDR\", services \"$SERVICE_CIDR\", nodes \"$NODE_CIDR\""; exit 2; }
echo "== the cluster's ranges: pods $POD_CIDR, services $SERVICE_CIDR, nodes $NODE_CIDR"

# The images. With BUILD=released the chart gets no image values: its
# defaults are the images of the release, and the nodes pull them from GHCR.
if [ "$BUILD" = released ]; then
	APP_VERSION="$(sed -n 's/^appVersion: *"\{0,1\}\([^"]*\)"\{0,1\} *$/\1/p' operator/chart/Chart.yaml)"
	[ -n "$APP_VERSION" ] || { echo "could not read appVersion from operator/chart/Chart.yaml"; exit 2; }
	HELPER_IMAGE="ghcr.io/mvplab-ai/boxfork-helper:$APP_VERSION"
	IMAGE_SETS=""
	echo "== the images of the release $APP_VERSION, from GHCR"
else
	HELPER_IMAGE="localhost/boxfork-helper:$TAG"
	IMAGE_SETS="--set image.repository=localhost/boxfork-operator --set image.tag=$TAG --set helperImage.repository=localhost/boxfork-helper --set helperImage.tag=$TAG"
fi
# Built from this checkout and loaded into every node.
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
kubectl delete namespace "$NS" "$NS-$RELEASE-system" --ignore-not-found --wait=true --timeout=3m >/dev/null
kubectl apply --server-side --force-conflicts -f operator/chart/crds/ >/dev/null
# The namespace of the sandboxes admits only pods of the Pod Security level
# baseline: the chart and the operator refuse one that admits a hostPath.
kubectl create namespace "$NS" >/dev/null
kubectl label namespace "$NS" pod-security.kubernetes.io/enforce=baseline >/dev/null
# shellcheck disable=SC2086 # IMAGE_SETS is a list of arguments.
if helm install "$RELEASE" operator/chart -n "$NS" $IMAGE_SETS \
	--set "networkPolicy.podCIDRs={$POD_CIDR}" --set "networkPolicy.serviceCIDRs={$SERVICE_CIDR}" \
	--set "networkPolicy.nodeCIDRs={$NODE_CIDR}" \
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
*'"isolation": "gvisor"'*'"metadata_blocked": true'*'"network_isolated": true'*) pass "the API service runs sandboxes under gVisor and saw the network keep them apart, what comes in and what goes out" ;;
*) bad "the API service does not report gVisor, the metadata service blocked and network isolation" ;;
esac
# The operator trusts its probe only once a pod no policy covers refused it.
if kc logs "deploy/$RELEASE-operator" 2>&1 | grep -q '"network_policy_check":true'; then
	pass "the operator saw a pod no policy covers refuse it, and probes each sandbox's pod"
else
	bad "the operator does not probe: $(kc logs "deploy/$RELEASE-operator" 2>&1 | grep -m 1 'network policy check')"
fi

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
# From the node: containerd runs the pod with gVisor's handler. (dmesg in the
# sandbox cannot show it: the default syscall filter refuses syslog(2).)
node="$(kc get pod proof-kubectl -o jsonpath='{.spec.nodeName}')"
handler="$($ENGINE exec "$node" sh -c 'crictl inspectp "$(crictl pods --namespace '"$NS"' --name proof-kubectl -q)"' 2>&1 | sed -n 's/.*"[Rr]untimeHandler": *"\([^"]*\)".*/\1/p' | head -n 1)"
[ "$handler" = runsc ] && pass "on its node $node, containerd runs its pod with the handler $handler" || bad "on its node, the runtime handler of its pod is \"$handler\""
kernel="$(kc exec proof-kubectl -c sandbox -- uname -r 2>&1)"
case "$kernel" in
*-gvisor) pass "its uname -r is $kernel" ;;
*) bad "its uname -r is \"$kernel\", not gVisor's" ;;
esac
profile="$(kc get pod proof-kubectl -o jsonpath='{.spec.securityContext.seccompProfile.type}' 2>&1)"
filter="$(kc exec proof-kubectl -c sandbox -- grep Seccomp: /proc/self/status 2>&1 | tr -s ' \t' ' ')"
userns="$(kc exec proof-kubectl -c sandbox -- unshare -U true 2>&1 | head -n 1)"
# The default filter refuses a new user namespace; without it, gVisor allows one.
case "$userns" in *"not permitted"*) refused=yes ;; *) refused=no ;; esac
if [ "$profile" = RuntimeDefault ] && [ "$filter" = "Seccomp: 2" ] && [ "$refused" = yes ]; then
	pass "its pod has the seccomp profile $profile, and gVisor applies it: $filter, unshare -U gives \"$userns\""
else
	bad "the seccomp profile: \"$profile\", \"$filter\", unshare -U gives \"$userns\""
fi

echo "== c. the Python SDK through the API service"
id="$(sdk create 2>"$T/err")"
if [ -n "$id" ]; then
	name="$(name_of "$id")"
	pass "Sandbox.create gave $id, the Sandbox $name"
	pod_class="$(kc get pod "$name" -o jsonpath='{.status.phase} {.spec.runtimeClassName}' 2>&1)"
	[ "$pod_class" = "Running gvisor" ] && pass "its pod $name is Running under gvisor" || bad "its pod: \"$pod_class\""
	rel="$(kc get sandbox "$name" -o jsonpath='{.metadata.labels.boxfork\.dev/release}' 2>&1)"
	[ "$rel" = "$RELEASE" ] && pass "the Sandbox carries the label boxfork.dev/release=$rel" || bad "the Sandbox's release label is \"$rel\""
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
ip_op="$(kc get pod -l app.kubernetes.io/component=operator -o jsonpath='{.items[0].status.podIP}')"
svc_api="$(kc get service "$RELEASE-api" -o jsonpath='{.spec.clusterIP}'):7070"
svc_k8s="$(kubectl -n default get service kubernetes -o jsonpath='{.spec.clusterIP}'):443"
kubelet="$(kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}'):10250"
# A pod that is not a sandbox, for the controls: what it reaches, a sandbox
# is kept from by the policy, not by chance.
kc run proof-control --image="$HELPER_IMAGE" --restart=Never --command -- sleep 900 >/dev/null
kc wait pod/proof-control --for=condition=Ready --timeout=2m >/dev/null 2>&1
a="$(sdk create 2>"$T/err")"
b="$(sdk create 2>>"$T/err")"
# cut_off <what> <address>: the control reaches it, sandbox A does not. An
# address in reach answers at once, if only "connection refused"; one that is
# cut off answers nothing.
cut_off() {
	out="$(kc exec proof-control -- /boxfork-guest dial "$2" 2>&1 | head -n 1)"
	case "$out" in
	OK* | *"connection refused"*) pass "control: a pod that is not a sandbox reaches $1 at $2 ($out)" ;;
	*) bad "control: a pod that is not a sandbox does not reach $1 at $2: $out" ;;
	esac
	out="$(sdk run "$a" /.boxfork/guest dial "$2" 2>&1)"
	case "$out" in
	*"i/o timeout"*) pass "A cannot reach $1 at $2 ($out)" ;;
	*) bad "A reaches $1 at $2: $out" ;;
	esac
}
if [ -n "$a" ] && [ -n "$b" ]; then
	ip_b="$(kc get sandbox "$(name_of "$b")" -o jsonpath='{.status.podIP}')"
	note "sandbox A $a, sandbox B $b at $ip_b, the API pod at $ip_api, the operator's at $ip_op"
	out="$(sdk run "$a" /.boxfork/guest dial "$INTERNET" 2>&1)"
	case "$out" in
	OK*) pass "control: A reaches the internet at $INTERNET ($out)" ;;
	*) bad "A does not reach the internet at $INTERNET: $out" ;;
	esac
	out="$(sdk run "$a" getent hosts kubernetes.default.svc.cluster.local 2>&1)"
	case "$out" in
	"${svc_k8s%:*} "*) pass "A looks names up at the cluster's name servers ($out)" ;;
	*) bad "A does not look names up: $out" ;;
	esac
	out="$(sdk run "$a" /.boxfork/guest dial "$ip_b:1" 2>&1)"
	case "$out" in
	*"i/o timeout"*) pass "A cannot reach B's pod IP $ip_b ($out)" ;;
	*) bad "A reaches B's pod IP $ip_b: $out" ;;
	esac
	# Something must answer at the metadata address for its block to show:
	# each node gets the address on its loopback device.
	for node in $(nodes); do
		$ENGINE exec "$node" ip addr add "$METADATA/32" dev lo 2>/dev/null
	done
	cut_off "the metadata address" "$METADATA:80"
	cut_off "the API service" "$svc_api"
	cut_off "the Kubernetes API server" "$svc_k8s"
	cut_off "a kubelet" "$kubelet"
	# No pod reaches the operator; its own node does. A network policy
	# always lets in the pod's own node, and the operator's lets in nothing
	# else, so another node does not reach it either.
	node="$(kc get pod -l app.kubernetes.io/component=operator -o jsonpath='{.items[0].spec.nodeName}')"
	code="$($ENGINE exec "$node" curl -s -o /dev/null -w '%{http_code}' --max-time 5 "http://$ip_op:8081/healthz" 2>&1)"
	[ "$code" = 200 ] && pass "control: its node $node reaches the operator at $ip_op:8081 (HTTP $code)" || bad "control: its node $node does not reach the operator: $code"
	out="$(sdk run "$a" /.boxfork/guest dial "$ip_op:8081" 2>&1)"
	case "$out" in
	*"i/o timeout"*) pass "A cannot reach the operator at $ip_op:8081 ($out)" ;;
	*) bad "A reaches the operator at $ip_op:8081: $out" ;;
	esac
	out="$(kc exec proof-control -- /boxfork-guest dial "$ip_op:8081" 2>&1 | head -n 1)"
	case "$out" in
	*"i/o timeout"*) pass "nor does a pod that is not a sandbox ($out)" ;;
	*) bad "a pod reaches the operator at $ip_op:8081: $out" ;;
	esac
	sdk kill "$a" >/dev/null 2>&1
	sdk kill "$b" >/dev/null 2>&1
else
	bad "could not make two sandboxes: $(cat "$T/err")"
fi
# A sandbox made with network=False runs under gVisor with no network: it
# has no network device but lo, whatever the network plugin does, and
# reaches nothing from its first command on.
c="$(sdk create --no-network 2>"$T/err")"
if [ -n "$c" ]; then
	name_c="$(name_of "$c")"
	class="$(kc get pod "$name_c" -o jsonpath='{.spec.runtimeClassName}' 2>&1)"
	[ "$class" = gvisor-offline ] && pass "a sandbox without network runs with the RuntimeClass $class" || bad "a sandbox without network runs with the RuntimeClass \"$class\""
	links="$(sdk run "$c" cat /proc/net/dev 2>&1 | sed -n 's/^ *\([^:]*\):.*/\1/p' | tr '\n' ' ')"
	[ "$links" = "lo " ] && pass "its network devices, from /proc/net/dev: $links" || bad "its network devices are \"$links\", not only lo"
	out="$(sdk run "$c" /.boxfork/guest dial "$INTERNET" 2>&1)"
	case "$out" in
	*"unreachable"* | *"i/o timeout"*) pass "it cannot reach the internet ($out)" ;;
	*) bad "it reaches the internet: $out" ;;
	esac
	out="$(sdk run "$c" /.boxfork/guest dial "$svc_api" 2>&1)"
	case "$out" in
	*"unreachable"* | *"i/o timeout"*) pass "nor the API service ($out)" ;;
	*) bad "it reaches the API service: $out" ;;
	esac
	note "its conditions: $(kc get sandbox "$name_c" -o jsonpath='{range .status.conditions[*]}{.type}={.status} {end}')"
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
