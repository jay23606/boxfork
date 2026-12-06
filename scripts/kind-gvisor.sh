#!/bin/sh
# Makes a kind cluster whose nodes run pods under gVisor, or brings one that
# exists in line: run it again and it changes only what is not right yet.
#
#   scripts/kind-gvisor.sh
#
# For every node it installs gVisor (runsc, its containerd shim and the
# gvisor-bin folder) and adds two containerd runtimes: "runsc" with
# overlay2=none (a sandbox's file changes go where containerd keeps them,
# which snapshots need), and "runsc-offline", the same with network=none (no
# network device but loopback). It makes the RuntimeClasses "gvisor" and
# "gvisor-offline" for them. Then it starts one pod with each and checks it.
#
# Settings, from the environment:
#   CLUSTER          the kind cluster (default: boxfork)
#   KUBECONFIG_OUT   the kubeconfig file to write (default: ~/.kube/kind-$CLUSTER)
#   WORKERS          worker nodes of a new cluster (default: 0)
#   GVISOR_RELEASE   the gVisor release to download (default: 20261130.0)
#   GVISOR_DIR       an unpacked gVisor release to use instead of a download
#   KIND_EXPERIMENTAL_PROVIDER=podman, with CONTAINER_CONNECTION, for Podman
set -eu

CLUSTER="${CLUSTER:-boxfork}"
KUBECONFIG_OUT="${KUBECONFIG_OUT:-$HOME/.kube/kind-$CLUSTER}"
WORKERS="${WORKERS:-0}"
GVISOR_RELEASE="${GVISOR_RELEASE:-20261130.0}"
GVISOR_DIR="${GVISOR_DIR:-}"

say() { printf '%s\n' "kind-gvisor: $*"; }
die() { printf '%s\n' "kind-gvisor: $*" >&2; exit 1; }

if [ "${KIND_EXPERIMENTAL_PROVIDER:-}" = podman ]; then
	ENGINE=podman
else
	ENGINE=docker
fi
command -v kind >/dev/null || die "kind is not installed"
command -v kubectl >/dev/null || die "kubectl is not installed"
command -v "$ENGINE" >/dev/null || die "$ENGINE is not installed"

kc() { kubectl --kubeconfig "$KUBECONFIG_OUT" "$@"; }

# Small files of this run. A download is kept in a cache by release, so a
# second run does not fetch it again.
WORK="$(mktemp -d)"
CACHE="${XDG_CACHE_HOME:-$HOME/.cache}/boxfork/gvisor-$GVISOR_RELEASE"

# 1. The cluster.
if ! kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
	say "making the cluster $CLUSTER with $WORKERS worker node(s)"
	{
		echo "kind: Cluster"
		echo "apiVersion: kind.x-k8s.io/v1alpha4"
		echo "nodes:"
		echo "  - role: control-plane"
		i=0
		while [ "$i" -lt "$WORKERS" ]; do
			echo "  - role: worker"
			i=$((i + 1))
		done
	} >"$WORK/kind.yaml"
	mkdir -p "$(dirname "$KUBECONFIG_OUT")"
	kind create cluster --name "$CLUSTER" --config "$WORK/kind.yaml" --kubeconfig "$KUBECONFIG_OUT" --wait 3m
else
	for node in $(kind get nodes --name "$CLUSTER"); do
		if [ "$($ENGINE inspect -f '{{.State.Running}}' "$node")" != true ]; then
			say "starting the stopped node $node"
			$ENGINE start "$node" >/dev/null
		fi
	done
fi
mkdir -p "$(dirname "$KUBECONFIG_OUT")"
kind export kubeconfig --name "$CLUSTER" --kubeconfig "$KUBECONFIG_OUT" >/dev/null 2>&1
kc wait --for=condition=Ready nodes --all --timeout=3m >/dev/null

NODES="$(kind get nodes --name "$CLUSTER")"
first="$(echo "$NODES" | head -n 1)"

# 2. gVisor, for the nodes' chip type.
if [ -z "$GVISOR_DIR" ]; then
	case "$($ENGINE exec "$first" uname -m)" in
	x86_64) arch=x86_64 ;;
	aarch64) arch=aarch64 ;;
	*) die "no gVisor release for the nodes' chip type" ;;
	esac
	GVISOR_DIR="$CACHE/$arch"
	if [ ! -x "$GVISOR_DIR/runsc" ]; then
		url="https://storage.googleapis.com/gvisor/releases/release/$GVISOR_RELEASE/$arch"
		say "downloading gVisor $GVISOR_RELEASE for $arch"
		curl -fsSL -o "$WORK/gvisor.tar.bz2" "$url/gvisor.tar.bz2"
		curl -fsSL -o "$WORK/gvisor.tar.bz2.sha512" "$url/gvisor.tar.bz2.sha512"
		want="$(cut -d' ' -f1 "$WORK/gvisor.tar.bz2.sha512")"
		if command -v sha512sum >/dev/null; then
			got="$(sha512sum "$WORK/gvisor.tar.bz2" | cut -d' ' -f1)"
		else
			got="$(shasum -a 512 "$WORK/gvisor.tar.bz2" | cut -d' ' -f1)"
		fi
		[ "$got" = "$want" ] || die "the gVisor download did not match its checksum"
		mkdir -p "$WORK/gvisor" "$CACHE"
		tar -xjf "$WORK/gvisor.tar.bz2" -C "$WORK/gvisor"
		mv "$WORK/gvisor" "$GVISOR_DIR"
	fi
fi
for f in runsc containerd-shim-runsc-v1 gvisor-bin; do
	[ -e "$GVISOR_DIR/$f" ] || die "$GVISOR_DIR has no $f: it is not an unpacked gVisor release"
done

# 3. Each node: the programs, the runtime settings, the containerd runtimes.
# runsc-offline is runsc with no network: a sandbox without network runs with
# it, and then has no way out whatever the network plugin does.
CRI='plugins."io.containerd.grpc.v1.cri".containerd.runtimes'
cat >"$WORK/runsc.toml" <<'EOF'
[runsc_config]
  overlay2 = "none"
EOF
cat >"$WORK/runsc-offline.toml" <<'EOF'
[runsc_config]
  overlay2 = "none"
  network = "none"
EOF
for node in $NODES; do
	changed=no
	want="$(cksum <"$GVISOR_DIR/runsc")"
	have="$($ENGINE exec "$node" sh -c 'cksum </usr/local/bin/runsc' 2>/dev/null || true)"
	if [ "$want" != "$have" ] || ! $ENGINE exec "$node" test -x /usr/local/bin/gvisor-bin/gvisor_sentry; then
		say "$node: installing gVisor"
		$ENGINE cp "$GVISOR_DIR/runsc" "$node:/usr/local/bin/runsc"
		$ENGINE cp "$GVISOR_DIR/containerd-shim-runsc-v1" "$node:/usr/local/bin/containerd-shim-runsc-v1"
		$ENGINE exec "$node" mkdir -p /usr/local/bin/gvisor-bin
		$ENGINE cp "$GVISOR_DIR/gvisor-bin/." "$node:/usr/local/bin/gvisor-bin/"
		$ENGINE exec "$node" chmod -R a+rx /usr/local/bin/runsc /usr/local/bin/containerd-shim-runsc-v1 /usr/local/bin/gvisor-bin
		changed=yes
	fi
	for rt in runsc runsc-offline; do
		if ! $ENGINE exec "$node" cat "/etc/containerd/$rt.toml" 2>/dev/null | cmp -s - "$WORK/$rt.toml"; then
			say "$node: writing /etc/containerd/$rt.toml"
			$ENGINE cp "$WORK/$rt.toml" "$node:/etc/containerd/$rt.toml"
			changed=yes
		fi
	done
	# The containerd configuration without any runsc runtime, then the ones
	# this script wants. Blank lines are held back until more text follows,
	# so none pile up at the end from one run to the next.
	$ENGINE exec "$node" cat /etc/containerd/config.toml >"$WORK/config.toml"
	awk -v cri="$CRI" '
		$0 == "[" cri ".runsc]" || $0 == "[" cri ".runsc.options]" ||
		$0 == "[" cri ".runsc-offline]" || $0 == "[" cri ".runsc-offline.options]" { skip = 1; next }
		/^\[/ { skip = 0 }
		skip { next }
		$0 == "" { blank++; next }
		{ while (blank > 0) { print ""; blank-- } print }' "$WORK/config.toml" >"$WORK/config.new"
	for rt in runsc runsc-offline; do
		cat >>"$WORK/config.new" <<EOF

[$CRI.$rt]
  runtime_type = "io.containerd.runsc.v1"
[$CRI.$rt.options]
  TypeUrl = "io.containerd.runsc.v1.options"
  ConfigPath = "/etc/containerd/$rt.toml"
EOF
	done
	if ! cmp -s "$WORK/config.toml" "$WORK/config.new"; then
		say "$node: adding the runsc runtimes to containerd"
		$ENGINE cp "$WORK/config.new" "$node:/etc/containerd/config.toml"
		changed=yes
	fi
	if [ "$changed" = yes ]; then
		say "$node: restarting containerd"
		$ENGINE exec "$node" systemctl restart containerd
	fi
done
kc wait --for=condition=Ready nodes --all --timeout=3m >/dev/null

# 4. The RuntimeClasses.
kc apply -f - >/dev/null <<'EOF'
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

# 5. One pod with each RuntimeClass, checked from inside and from the node.
check_pod() { # <pod> <RuntimeClass>
	kc delete pod "$1" --ignore-not-found --wait=true >/dev/null
	kc apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: $1
spec:
  runtimeClassName: $2
  restartPolicy: Never
  containers:
    - name: check
      image: busybox:1.37
      command: [sleep, "300"]
EOF
	kc wait --for=condition=Ready "pod/$1" --timeout=3m >/dev/null
}
check_pod kind-gvisor-check gvisor
check_pod kind-gvisor-offline-check gvisor-offline
kernel="$(kc exec kind-gvisor-check -- uname -r)"
started="$(kc exec kind-gvisor-check -- dmesg | grep -c 'Starting gVisor' || true)"
node="$(kc get pod kind-gvisor-check -o jsonpath='{.spec.nodeName}')"
overlay="$($ENGINE exec "$node" sh -c 'ps -eo args | grep -c "[r]unsc.*--overlay2=none"' || true)"
offline_kernel="$(kc exec kind-gvisor-offline-check -- uname -r)"
# The network devices of the pod without network, from its kernel's list.
links="$(kc exec kind-gvisor-offline-check -- cat /proc/net/dev | sed -n 's/^ *\([^:]*\):.*/\1/p' | tr '\n' ' ')"
kc delete pod kind-gvisor-check kind-gvisor-offline-check --wait=false >/dev/null
case "$kernel" in
*-gvisor) ;;
*) die "the check pod's kernel is $kernel, not gVisor's" ;;
esac
[ "$started" -ge 1 ] || die "the check pod's kernel log does not say \"Starting gVisor\""
[ "$overlay" -ge 1 ] || die "runsc on $node does not run with --overlay2=none"
case "$offline_kernel" in
*-gvisor) ;;
*) die "the kernel of the pod without network is $offline_kernel, not gVisor's" ;;
esac
[ "$links" = "lo " ] || die "the pod with gvisor-offline has the network devices $links, not only lo"
say "ready: cluster $CLUSTER, kubeconfig $KUBECONFIG_OUT; pods with runtimeClassName gvisor run under gVisor ($kernel, overlay2=none), and with gvisor-offline under gVisor with no network device but lo"
