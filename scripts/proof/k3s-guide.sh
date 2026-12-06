#!/bin/sh
# Does the steps of docs/k3s.md on three Linux machines on Google Cloud, from
# this computer, and checks the result of each step:
#
#   k3s     k3s on the server, and the agents join it with the token of the
#           server; the kubeconfig comes to this computer, through an SSH
#           tunnel to the API server;
#   gvisor  gVisor on each node, two containerd runtimes in the template of
#           k3s, and the RuntimeClasses: a pod with gvisor on each node runs
#           under gVisor, and a pod with gvisor-offline has only lo;
#   images  the two images built here for the chip type of the nodes, and
#           imported into containerd on each node with k3s ctr;
#   chart   the chart, with the address ranges of k3s and the socket of the
#           containerd of k3s; the API service saw the network policies of
#           k3s keep sandboxes apart, and a sandbox reaches the internet but
#           not another sandbox, the metadata service, the API service, the
#           Kubernetes API server or a kubelet;
#   sdk     the first Python block of docs/k3s.md, as it is: create, run,
#           write and read a file, fork into 3; the copies are on different
#           nodes;
#   drain   kubectl drain of the agent with the most sandboxes: each moves to
#           a different node with its files, under its ID; then the kill of
#           all sandboxes;
#   remove  the chart and k3s go, and gVisor too.
#
# It prints PASS or FAIL for each check and exits 1 if one failed.
#
#   SERVER=boxfork-k3s-1 AGENTS="boxfork-k3s-2 boxfork-k3s-3" ZONE=us-central1-a \
#     PROJECT=my-project scripts/proof/k3s-guide.sh
#
# The machines must exist: Ubuntu 24.04, with gcloud compute ssh to each. It
# does not make or delete machines. Settings: STEPS (the steps to do, in
# order; default all), K3S_VERSION, GVISOR_RELEASE, NODE_CIDR (the subnet of
# the machines; default: from gcloud), TAG (image tag, default k3s), BUILD
# (no: the images are in the nodes), KPORT (the local port of the tunnel to
# the API server, default 16443).
set -u
cd "$(dirname "$0")/../.." || exit 2

SERVER="${SERVER:?set SERVER to the name of the server machine}"
AGENTS="${AGENTS:?set AGENTS to the names of the agent machines}"
ZONE="${ZONE:?set ZONE to the zone of the machines}"
PROJECT="${PROJECT:-$(gcloud config get-value project 2>/dev/null)}"
STEPS="${STEPS:-k3s gvisor images chart sdk drain remove}"
K3S_VERSION="${K3S_VERSION:-v1.37.3+k3s1}"
GVISOR_RELEASE="${GVISOR_RELEASE:-20261130.0}"
TAG="${TAG:-k3s}"
BUILD="${BUILD:-yes}"
KPORT="${KPORT:-16443}"
NODE_CIDR="${NODE_CIDR:-}"
POD_CIDR=10.42.0.0/16
SERVICE_CIDR=10.43.0.0/16
NS=boxfork
RELEASE=bf
SYS="$NS-$RELEASE-system"
SOCKET=/run/k3s/containerd/containerd.sock
METADATA=169.254.169.254
INTERNET="${INTERNET:-1.1.1.1:443}"
MACHINES="$SERVER $AGENTS"

T="$(mktemp -d)"
chmod 700 "$T"
FAILS=0
TUNNEL=""
PF=""
pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS + 1)); }
note() { echo "      $*"; }
now() { python3 -c 'import time; print("%.3f" % time.time())'; }
since() { python3 -c "import sys, time; print('%.0f' % (time.time() - float(sys.argv[1])))" "$1"; }
step() { case " $STEPS " in *" $1 "*) return 0 ;; esac; return 1; }
# on <machine> <command>: runs the command on the machine through SSH.
on() {
	m="$1"
	shift
	gcloud compute ssh "$m" --project "$PROJECT" --zone "$ZONE" --quiet --command "$*" -- -o LogLevel=ERROR
}
kc() { kubectl -n "$NS" "$@"; }
ks() { kubectl -n "$SYS" "$@"; }
sdk() { python3 -I scripts/proof/sdk_cli.py "$@"; }
name_of() {
	kc get sandboxes -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.labels.boxfork\.id}{"\n"}{end}' |
		awk -v id="$1" '$2 == id { print $1 }'
}
sbx() { kc get sandbox "$(name_of "$1")" -o jsonpath="$2" 2>&1; }
# node <machine>: the name of its node. k3s names a node by the host name,
# which on Google Cloud is the machine name and its domain.
node() { kubectl get nodes -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' | grep -E "^$1(\.|$)"; }
cleanup() {
	[ -n "$PF" ] && kill "$PF" 2>/dev/null
	[ -n "$TUNNEL" ] && kill "$TUNNEL" 2>/dev/null
	wait 2>/dev/null
	# The kubeconfig holds the keys of the cluster.
	rm -rf "$T"
}
trap cleanup EXIT

export KUBECONFIG="$T/kubeconfig"
# tunnel: the kubeconfig of the server, and an SSH tunnel to its API server.
tunnel() {
	on "$SERVER" 'sudo cat /etc/rancher/k3s/k3s.yaml' 2>/dev/null | sed "s#https://127.0.0.1:6443#https://127.0.0.1:$KPORT#" >"$KUBECONFIG"
	chmod 600 "$KUBECONFIG"
	gcloud compute ssh "$SERVER" --project "$PROJECT" --zone "$ZONE" --quiet -- -o LogLevel=ERROR \
		-o ExitOnForwardFailure=yes -N -L "$KPORT:127.0.0.1:6443" >"$T/tunnel" 2>&1 &
	TUNNEL=$!
	k=0
	until kubectl get --raw /readyz >/dev/null 2>&1; do
		k=$((k + 1))
		[ "$k" -lt 30 ] || { bad "the API server of k3s is not reachable through the tunnel: $(cat "$T/tunnel")"; exit 1; }
		sleep 1
	done
}
# api: the API service of boxfork on a local port, and its key.
api() {
	kc port-forward "svc/$RELEASE-api" ":7070" >"$T/pf" 2>&1 &
	PF=$!
	k=0
	until port="$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) .*/\1/p' "$T/pf" | head -n 1)" && [ -n "$port" ] &&
		curl -fsS "http://127.0.0.1:$port/v1/health" >/dev/null 2>&1; do
		k=$((k + 1))
		[ "$k" -lt 30 ] || { bad "the API service is not reachable through kubectl port-forward: $(cat "$T/pf")"; exit 1; }
		sleep 1
	done
	BOXFORK_URL="http://127.0.0.1:$port"
	BOXFORK_API_KEY="$(kc get secret "$RELEASE-api-key" -o jsonpath='{.data.api-key}' | base64 -d)"
	export BOXFORK_URL BOXFORK_API_KEY
}

IP="$(gcloud compute instances describe "$SERVER" --project "$PROJECT" --zone "$ZONE" --format='get(networkInterfaces[0].networkIP)')"
if [ -z "$NODE_CIDR" ]; then
	subnet="$(gcloud compute instances describe "$SERVER" --project "$PROJECT" --zone "$ZONE" --format='get(networkInterfaces[0].subnetwork)')"
	NODE_CIDR="$(gcloud compute networks subnets describe "$subnet" --format='get(ipCidrRange)')"
fi
[ -n "$IP" ] && [ -n "$NODE_CIDR" ] || { echo "could not read the address of $SERVER or the range of its subnet"; exit 2; }
echo "== machines: $MACHINES in $ZONE; server $SERVER at $IP; subnet $NODE_CIDR; steps: $STEPS"
for m in $MACHINES; do
	note "$m: $(on "$m" '. /etc/os-release; echo "$PRETTY_NAME, kernel $(uname -r), $(uname -m), $(nproc) CPUs, $(free -g | awk "/Mem:/ { print \$2 }") GiB"' 2>&1)"
done

if step k3s; then
	echo "== 1. k3s $K3S_VERSION on the server, then the agents"
	start="$(now)"
	on "$SERVER" "curl -sfL https://get.k3s.io | INSTALL_K3S_VERSION='$K3S_VERSION' sh -" >"$T/k3s-server" 2>&1 ||
		bad "the install of k3s on $SERVER: $(tail -n 3 "$T/k3s-server")"
	# The token goes from the server to each agent through a pipe: it is in no
	# command line and in no output.
	for a in $AGENTS; do
		on "$SERVER" 'sudo cat /var/lib/rancher/k3s/server/node-token' 2>/dev/null |
			on "$a" 'sudo mkdir -p /etc/rancher/k3s && sudo sh -c "umask 077; cat >/etc/rancher/k3s/token"' 2>/dev/null
		on "$a" "curl -sfL https://get.k3s.io | INSTALL_K3S_VERSION='$K3S_VERSION' K3S_URL=https://$IP:6443 K3S_TOKEN_FILE=/etc/rancher/k3s/token sh -" >"$T/k3s-$a" 2>&1 ||
			bad "the install of the k3s agent on $a: $(tail -n 3 "$T/k3s-$a")"
	done
	tunnel
	if kubectl wait --for=condition=Ready node --all --timeout=3m >/dev/null 2>&1 && [ "$(kubectl get nodes --no-headers | wc -l | tr -d ' ')" = 3 ]; then
		pass "3 nodes are Ready, $(since "$start") s after the start of the install: $(kubectl get nodes -o jsonpath='{range .items[*]}{.metadata.name}={.status.nodeInfo.kubeletVersion},{.status.nodeInfo.containerRuntimeVersion} {end}')"
	else
		bad "the nodes: $(kubectl get nodes --no-headers 2>&1 | tr '\n' ';')"
	fi
	note "$(on "$SERVER" 'k3s --version | head -n 1' 2>/dev/null)"
else
	tunnel
fi

if step gvisor; then
	echo "== 2. gVisor $GVISOR_RELEASE on each node"
	start="$(now)"
	for m in $MACHINES; do
		unit=k3s-agent
		[ "$m" = "$SERVER" ] && unit=k3s
		# The commands of the guide, step 2, as one script.
		on "$m" "sudo sh -s $GVISOR_RELEASE $unit" >"$T/gvisor-$m" 2>&1 <<'EOF'
set -eu
release="$1"
unit="$2"
dir="$(mktemp -d)"
cd "$dir"
command -v bzip2 >/dev/null || apt-get install -y -q bzip2 >/dev/null
url="https://storage.googleapis.com/gvisor/releases/release/$release/$(uname -m)"
curl -fsSL -O "$url/gvisor.tar.bz2" -O "$url/gvisor.tar.bz2.sha512"
sha512sum -c gvisor.tar.bz2.sha512
tar -xjf gvisor.tar.bz2
install -m 755 runsc containerd-shim-runsc-v1 /usr/local/bin/
mkdir -p /usr/local/bin/gvisor-bin
cp -r gvisor-bin/. /usr/local/bin/gvisor-bin/
chmod -R a+rx /usr/local/bin/gvisor-bin
mkdir -p /etc/containerd
cat >/etc/containerd/runsc.toml <<'TOML'
[runsc_config]
  overlay2 = "none"
TOML
cat >/etc/containerd/runsc-offline.toml <<'TOML'
[runsc_config]
  overlay2 = "none"
  network = "none"
TOML
cat >/var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.tmpl <<'TOML'
{{ template "base" . }}

[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc]
  runtime_type = "io.containerd.runsc.v1"
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc.options]
  TypeUrl = "io.containerd.runsc.v1.options"
  ConfigPath = "/etc/containerd/runsc.toml"

[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc-offline]
  runtime_type = "io.containerd.runsc.v1"
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc-offline.options]
  TypeUrl = "io.containerd.runsc.v1.options"
  ConfigPath = "/etc/containerd/runsc-offline.toml"
TOML
systemctl restart "$unit"
runsc --version | head -n 1
grep -c "runtimes.runsc" /var/lib/rancher/k3s/agent/etc/containerd/config.toml
EOF
		if [ "$?" = 0 ]; then
			pass "$m: gVisor installed, $(sed -n '/^runsc version/p' "$T/gvisor-$m"); the containerd of k3s has $(tail -n 1 "$T/gvisor-$m") lines of the runsc runtimes"
		else
			bad "$m: the install of gVisor: $(tail -n 5 "$T/gvisor-$m" | tr '\n' ';')"
		fi
	done
	kubectl wait --for=condition=Ready node --all --timeout=3m >/dev/null 2>&1 || bad "the nodes after the restart: $(kubectl get nodes --no-headers | tr '\n' ';')"
	kubectl apply -f - >/dev/null <<'EOF'
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: gvisor
handler: runsc
---
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: gvisor-offline
handler: runsc-offline
EOF
	# A pod with gvisor on each node, and one with gvisor-offline.
	pods=""
	for m in $MACHINES; do
		kubectl run "gvisor-check-$m" --image=busybox:1.37 --restart=Never \
			--overrides='{"spec":{"runtimeClassName":"gvisor","nodeName":"'"$(node "$m")"'"}}' -- sleep 300 >/dev/null
		pods="$pods gvisor-check-$m"
	done
	kubectl run gvisor-offline-check --image=busybox:1.37 --restart=Never \
		--overrides='{"spec":{"runtimeClassName":"gvisor-offline"}}' -- sleep 300 >/dev/null
	for p in $pods gvisor-offline-check; do
		kubectl wait --for=condition=Ready "pod/$p" --timeout=3m >/dev/null 2>&1 || bad "the pod $p: $(kubectl get pod "$p" --no-headers 2>&1)"
	done
	for m in $MACHINES; do
		kernel="$(kubectl exec "gvisor-check-$m" -- uname -r 2>&1)"
		started="$(kubectl exec "gvisor-check-$m" -- dmesg 2>&1 | grep -c 'Starting gVisor')"
		case "$kernel" in
		*-gvisor) [ "$started" -ge 1 ] && pass "a pod with the RuntimeClass gvisor on $m runs under gVisor: uname -r gives $kernel, dmesg says \"Starting gVisor\"" ||
			bad "the pod on $m: dmesg does not say \"Starting gVisor\"" ;;
		*) bad "the pod with gvisor on $m: uname -r gives \"$kernel\"" ;;
		esac
	done
	links="$(kubectl exec gvisor-offline-check -- cat /proc/net/dev 2>&1 | sed -n 's/^ *\([^:]*\):.*/\1/p' | tr '\n' ' ')"
	[ "$links" = "lo " ] && pass "a pod with gvisor-offline has the network devices: $links" || bad "the pod with gvisor-offline has the network devices \"$links\""
	kubectl delete pod $pods gvisor-offline-check --wait=false >/dev/null
	note "step 2 took $(since "$start") s"
fi

if step images; then
	echo "== 3. the images, built here, into containerd on each node"
	start="$(now)"
	arch="$(kubectl get node "$(node "$SERVER")" -o jsonpath='{.status.nodeInfo.architecture}')"
	if [ "$BUILD" = yes ]; then
		for img in operator helper; do
			file=operator/Dockerfile
			[ "$img" = helper ] && file=operator/helper.Dockerfile
			podman build -q --platform "linux/$arch" --build-arg VERSION="$TAG" -f "$file" -t "localhost/boxfork-$img:$TAG" . >/dev/null 2>"$T/build" ||
				{ bad "the $img image did not build: $(tail -n 3 "$T/build")"; exit 1; }
		done
	fi
	podman save -o "$T/boxfork-images.tar" "localhost/boxfork-operator:$TAG" "localhost/boxfork-helper:$TAG" >/dev/null 2>&1 ||
		{ bad "could not save the images"; exit 1; }
	note "the images, linux/$arch: $(du -m "$T/boxfork-images.tar" | cut -f 1) MB, built in $(since "$start") s"
	for m in $MACHINES; do
		gcloud compute scp "$T/boxfork-images.tar" "$m:/tmp/boxfork-images.tar" --project "$PROJECT" --zone "$ZONE" --quiet >/dev/null 2>&1 &&
			out="$(on "$m" "sudo k3s ctr -n k8s.io images import /tmp/boxfork-images.tar >/dev/null && sudo k3s crictl images | grep -c boxfork-" 2>&1)" &&
			[ "$out" = 2 ] && pass "$m has the two images in containerd: k3s crictl images" || bad "$m: the import of the images: $out"
	done
	note "step 3 took $(since "$start") s"
fi

if step chart; then
	echo "== 4. the chart"
	start="$(now)"
	kubectl create namespace "$NS" >/dev/null 2>&1
	kubectl label namespace "$NS" pod-security.kubernetes.io/enforce=baseline --overwrite >/dev/null
	# The guide cordons the agents for the install: the API service and the
	# registry keep their volumes on the disk of the server (local-path).
	for a in $AGENTS; do kubectl cordon "$(node "$a")" >/dev/null; done
	# The flannel tunnel address of each node: the first address of its pod
	# range. A node pulls from the registry on another node from it.
	TUNNELS="$(kubectl get nodes -o jsonpath='{range .items[*]}{.spec.podCIDR}{"\n"}{end}' | sed 's#/[0-9]*$#/32#' | paste -sd , -)"
	note "networkPolicy.nodeCIDRs: $NODE_CIDR,$TUNNELS"
	if helm upgrade --install "$RELEASE" operator/chart -n "$NS" \
		--set image.repository=localhost/boxfork-operator --set image.tag="$TAG" \
		--set helperImage.repository=localhost/boxfork-helper --set helperImage.tag="$TAG" \
		--set "networkPolicy.podCIDRs={$POD_CIDR}" --set "networkPolicy.serviceCIDRs={$SERVICE_CIDR}" \
		--set "networkPolicy.nodeCIDRs={$NODE_CIDR,$TUNNELS}" \
		--set "snapshots.agent.containerdSocket=$SOCKET" \
		--wait --timeout 10m >"$T/helm" 2>&1; then
		pass "helm install $RELEASE in $(since "$start") s"
	else
		bad "helm install: $(tail -n 3 "$T/helm")"
	fi
	for a in $AGENTS; do kubectl uncordon "$(node "$a")" >/dev/null; done
	for d in "$NS api" "$NS operator" "$SYS registry"; do
		set -- $d
		on_node="$(kubectl -n "$1" get pods -l app.kubernetes.io/component="$2" -o jsonpath='{.items[0].spec.nodeName}')"
		[ "$on_node" = "$(node "$SERVER")" ] && pass "the $2 runs on the server $SERVER" || bad "the $2 runs on \"$on_node\""
	done
	# containerd on each node pulls the snapshots at localhost:30500. Without
	# the login the registry answers 401: the node reaches it.
	for m in $MACHINES; do
		code="$(on "$m" "curl -s -o /dev/null -w '%{http_code}' --max-time 5 http://127.0.0.1:30500/v2/" 2>&1)"
		[ "$code" = 401 ] && pass "$m reaches the registry of the snapshots at localhost:30500 (HTTP 401 without the login)" || bad "$m and the registry at localhost:30500: $code"
	done
	ks rollout status "ds/$RELEASE-agent" --timeout=3m >/dev/null 2>&1 &&
		pass "the node agent runs on $(ks get ds "$RELEASE-agent" -o jsonpath='{.status.numberReady}') nodes, with the socket $SOCKET" ||
		bad "the node agent: $(ks get pods -o wide --no-headers 2>&1 | tr '\n' ';')"
	serving="$(kc logs "deploy/$RELEASE-api" 2>&1 | grep 'is serving')"
	case "$serving" in
	*'"network_isolated":true'*) pass "the API service saw the network policies of k3s keep sandboxes apart: network_isolated true" ;;
	*) bad "the API service: $serving" ;;
	esac
	case "$serving" in
	*'"snapshots":true'*) pass "the API service reports snapshots: true" ;;
	*) bad "no snapshots: $serving" ;;
	esac
	api
	info="$(sdk info)"
	note "the API says: $info"
	case "$info" in
	*'"isolation": "gvisor"'*'"metadata_blocked": true'*'"network_isolated": true'*) pass "GET /v1/info: isolation gvisor, metadata_blocked true, network_isolated true" ;;
	*) bad "GET /v1/info does not report gVisor, the metadata service blocked and network isolation" ;;
	esac

	echo "== 4b. what a sandbox reaches"
	ip_api="$(kc get service "$RELEASE-api" -o jsonpath='{.spec.clusterIP}'):7070"
	k8s="$(kubectl -n default get service kubernetes -o jsonpath='{.spec.clusterIP}'):443"
	kubelet="$(kubectl get node "$(node "$SERVER")" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}'):10250"
	kc run proof-control --image="localhost/boxfork-helper:$TAG" --restart=Never --command -- sleep 900 >/dev/null 2>&1
	kc wait pod/proof-control --for=condition=Ready --timeout=2m >/dev/null 2>&1
	a="$(sdk create 2>"$T/err")"
	b="$(sdk create 2>>"$T/err")"
	if [ -n "$a" ] && [ -n "$b" ]; then
		ip_b="$(sbx "$b" '{.status.podIP}')"
		out="$(sdk run "$a" /.boxfork/guest dial "$INTERNET" 2>&1)"
		case "$out" in
		OK*) pass "a sandbox reaches the internet at $INTERNET ($out)" ;;
		*) bad "a sandbox does not reach the internet: $out" ;;
		esac
		out="$(sdk run "$a" getent hosts kubernetes.default.svc.cluster.local 2>&1)"
		case "$out" in
		"${k8s%:*} "*) pass "it looks names up at the name servers of the cluster ($out)" ;;
		*) bad "it does not look names up: $out" ;;
		esac
		# kube-router rejects what a policy denies: a sandbox gets "connection
		# refused" from an address that takes connections. So each address
		# here takes connections, and the sandbox is kept from it if it gets
		# no answer or a refusal.
		listening="$(sdk run "$b" sh -c '(sleep 900 | /.boxfork/guest listen 2 >/tmp/listen.out 2>&1 &); sleep 1; cat /tmp/listen.out' 2>&1)"
		out="$(sdk run "$a" /.boxfork/guest dial "$ip_b:2" 2>&1)"
		case "$listening:$out" in
		"OK:"*"i/o timeout" | "OK:"*"connection refused") pass "B listens on port 2 (\"$listening\"); A cannot connect to it at $ip_b:2 ($out)" ;;
		*) bad "the pod of another sandbox: B listens \"$listening\", A gets \"$out\"" ;;
		esac
		for target in "the metadata service=$METADATA:80" "the API service=$ip_api" "the Kubernetes API server=$k8s" "a kubelet=$kubelet"; do
			what="${target%%=*}"
			addr="${target#*=}"
			ctl="$(kc exec proof-control -- /boxfork-guest dial "$addr" 2>&1 | head -n 1)"
			out="$(sdk run "$a" /.boxfork/guest dial "$addr" 2>&1)"
			case "$ctl" in
			OK*)
				case "$out" in
				*"i/o timeout" | *"connection refused") pass "a pod that is not a sandbox connects to $what at $addr; the sandbox cannot ($out)" ;;
				*) bad "the sandbox and $what at $addr: $out" ;;
				esac ;;
			*) bad "a pod that is not a sandbox does not connect to $what at $addr: $ctl" ;;
			esac
		done
	else
		bad "could not make two sandboxes: $(cat "$T/err")"
	fi
	sdk kill "$a" >/dev/null 2>&1
	sdk kill "$b" >/dev/null 2>&1
	kc delete pod proof-control --wait=false >/dev/null 2>&1
	note "step 4 took $(since "$start") s"
fi

ids=""
if step sdk; then
	echo "== 5. the Python SDK, with the first Python block of docs/k3s.md"
	[ -n "$PF" ] || api
	start="$(now)"
	# The block is in a numbered list: its lines have the indent of the list.
	awk '/^ *```python$/ { on = 1; n = index($0, "`") - 1; next } on && /^ *```$/ { exit } on { print substr($0, n + 1) }' docs/k3s.md >"$T/guide.py"
	if [ -s "$T/guide.py" ] && PYTHONPATH="$PWD/sdk/python/src" python3 "$T/guide.py" >"$T/guide.out" 2>&1 && grep -q '^sandbox ' "$T/guide.out"; then
		pass "the block ran in $(since "$start") s: $(tr '\n' ';' <"$T/guide.out")"
	else
		bad "the block of the guide ($(wc -l <"$T/guide.py" | tr -d ' ') lines): $(tail -n 5 "$T/guide.out" 2>&1 | tr '\n' ';')"
	fi
	parent="$(awk '$1 == "sandbox" { print $2 }' "$T/guide.out")"
	copies="$(awk '$1 == "copy" { print $2 }' "$T/guide.out")"
	case "$(awk '$1 == "sandbox" { print $3 }' "$T/guide.out")" in
	*-gvisor) pass "the sandbox $parent runs under gVisor" ;;
	*) bad "the kernel of the sandbox: $(awk '$1 == "sandbox"' "$T/guide.out")" ;;
	esac
	[ "$(awk '$1 == "read" { print $2, $3, $4 }' "$T/guide.out")" = "hello from k3s" ] && pass "it wrote and read /work/hello.txt" || bad "the file: $(awk '$1 == "read"' "$T/guide.out")"
	n="$(echo "$copies" | grep -c .)"
	ok="$(awk '$1 == "copy" && $3 " " $4 " " $5 == "hello from k3s"' "$T/guide.out" | wc -l | tr -d ' ')"
	[ "$n" = 3 ] && [ "$ok" = 3 ] && pass "3 copies, each with the file" || bad "$n copies, $ok with the file"
	on_nodes=""
	for c in $parent $copies; do
		on_nodes="$on_nodes $c=$(sbx "$c" '{.status.nodeName}')"
	done
	spread="$(for c in $copies; do sbx "$c" '{.status.nodeName}'; echo; done | sort -u | grep -c .)"
	[ "$spread" -ge 2 ] && pass "the copies are on $spread different nodes:$on_nodes" || bad "the copies are on one node:$on_nodes"
	kc get sandboxes -o wide >"$T/sandboxes"
	note "kubectl get sandboxes -o wide:"
	sed 's/^/        /' "$T/sandboxes"
	ids="$parent $copies"
fi

if step drain; then
	echo "== 6. kubectl drain of an agent"
	[ -n "$PF" ] || api
	[ -n "$ids" ] || ids="$(sdk list)"
	# The agent with the most sandboxes.
	TARGET="$(for id in $ids; do sbx "$id" '{.status.nodeName}'; echo; done | grep -vx "$(node "$SERVER")" | grep . | sort | uniq -c | sort -rn | awk 'NR == 1 { print $2 }')"
	moving=""
	for id in $ids; do
		[ "$(sbx "$id" '{.status.nodeName}')" = "$TARGET" ] && moving="$moving $id"
	done
	if [ -z "$TARGET" ]; then
		bad "no agent has a sandbox to move"
	else
		for id in $moving; do
			sdk run "$id" sh -c "head -c 20000000 /dev/urandom >/work/blob && sha256sum /work/blob | cut -c 1-64" >"$T/sum-$id" 2>&1 ||
				bad "could not write in $id: $(cat "$T/sum-$id")"
			echo "$(sbx "$id" '{.metadata.uid}')" >"$T/uid-$id"
		done
		note "the drain of $TARGET, with the sandboxes$moving"
		start="$(now)"
		if kubectl drain "$TARGET" --ignore-daemonsets --delete-emptydir-data --timeout=10m >"$T/drain" 2>&1; then
			pass "kubectl drain $TARGET ended in $(since "$start") s"
		else
			bad "kubectl drain $TARGET: $(tail -n 5 "$T/drain" | tr '\n' ';')"
		fi
		for id in $moving; do
			name="$(name_of "$id")"
			st="$(sbx "$id" '{.status.phase} {.status.moves} {.status.nodeName}')"
			uid="$(sbx "$id" '{.metadata.uid}')"
			got="$(sdk run "$id" sh -c 'cat /work/hello.txt; sha256sum /work/blob | cut -c 1-64; hostname' 2>&1 | tr '\n' ' ')"
			want="hello from k3s $(cat "$T/sum-$id") $name "
			case "$st" in
			"Running 1 $TARGET" | Running\ 1\ ) bad "$id after the drain: $st" ;;
			"Running 1 "*) [ "$uid" = "$(cat "$T/uid-$id")" ] && pass "$id moved from $TARGET to ${st#Running 1 }: the same Sandbox $name (uid $uid)" ||
				bad "$id: the uid is $uid, not $(cat "$T/uid-$id")" ;;
			*) bad "$id after the drain: $st" ;;
			esac
			[ "$got" = "$want" ] && pass "$id has its files through the SDK, by its ID: /work/hello.txt, a 20 MB file with the same sha256, host name $name" ||
				bad "$id after the move: \"$got\", want \"$want\""
		done
		left="$(kc get pods --field-selector "spec.nodeName=$TARGET" -o name 2>&1)"
		[ -z "$left" ] && pass "no pod of $NS is left on $TARGET" || bad "pods on $TARGET: $left"
		note "the moves, in seconds from the cordon to the next pod under the policy: $(kc logs "deploy/$RELEASE-operator" 2>/dev/null | grep '"a sandbox moved"' | sed -n 's/.*"seconds":\([0-9.]*\).*/\1/p' | tr '\n' ' ')"
		note "the saves of the agent: $(ks logs -l app.kubernetes.io/component=agent --tail=-1 2>/dev/null | grep '"snapshot saved"' | grep -- '-move' | sed 's/.*"layer_bytes":\([0-9]*\).*"save_ms":\([0-9]*\).*"push_ms":\([0-9]*\).*/\1 B, save \2 ms, push \3 ms;/' | tr '\n' ' ')"
		kubectl uncordon "$TARGET" >/dev/null
	fi
	for id in $ids; do
		sdk kill "$id" >/dev/null 2>&1
	done
	k=0
	until [ -z "$(kc get sandboxes -o name 2>/dev/null)" ] || [ "$k" -ge 90 ]; do
		sleep 1
		k=$((k + 1))
	done
	[ -z "$(kc get sandboxes -o name 2>/dev/null)" ] && pass "after the kill of the sandboxes, no Sandbox is left" || bad "Sandboxes left: $(kc get sandboxes --no-headers 2>&1 | tr '\n' ';')"
fi

if step remove; then
	echo "== 7. remove boxfork, k3s and gVisor"
	start="$(now)"
	[ -n "$PF" ] && kill "$PF" 2>/dev/null && PF=""
	kc delete sandboxsnapshots --all --wait=true --timeout=2m >/dev/null 2>&1
	helm uninstall "$RELEASE" -n "$NS" --wait >/dev/null 2>&1 && pass "helm uninstall $RELEASE" || bad "helm uninstall"
	kubectl delete namespace "$NS" --wait=true --timeout=3m >/dev/null 2>&1
	kubectl delete crd sandboxes.boxfork.dev sandboxsnapshots.boxfork.dev >/dev/null 2>&1
	kubectl delete runtimeclass gvisor gvisor-offline >/dev/null 2>&1
	left="$(kubectl get namespace "$NS" "$SYS" -o name 2>/dev/null; kubectl get crd -o name | grep boxfork)"
	[ -z "$left" ] && pass "no namespace and no CRD of boxfork is left" || bad "left: $left"
	kill "$TUNNEL" 2>/dev/null && TUNNEL=""
	for m in $AGENTS $SERVER; do
		u=k3s-agent-uninstall.sh
		[ "$m" = "$SERVER" ] && u=k3s-uninstall.sh
		out="$(on "$m" "sudo /usr/local/bin/$u >/dev/null 2>&1; sudo rm -rf /usr/local/bin/runsc /usr/local/bin/containerd-shim-runsc-v1 /usr/local/bin/gvisor-bin /etc/containerd/runsc.toml /etc/containerd/runsc-offline.toml /tmp/boxfork-images.tar; ls -d /var/lib/rancher/k3s /etc/rancher/k3s /usr/local/bin/k3s /usr/local/bin/runsc 2>&1 | grep -vc 'No such file'" 2>&1 | tr '\n' ' ')"
		# Alone: the command line of the shell of the call above names k3s.
		out="$out$(on "$m" "pgrep -c -f '[k]3s|[c]ontainerd' || true" 2>&1) "
		[ "$out" = "0 0 " ] && pass "$m: k3s and gVisor are gone: no /var/lib/rancher/k3s, no /etc/rancher/k3s, no k3s, no runsc, no process of k3s or containerd" || bad "$m after the removal: $out"
	done
	note "step 7 took $(since "$start") s"
fi

echo
if [ "$FAILS" -eq 0 ]; then
	echo "all checks passed"
else
	echo "$FAILS check(s) failed"
	exit 1
fi
