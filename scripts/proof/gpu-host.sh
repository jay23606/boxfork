#!/bin/sh
# Proves the GPU path of one boxfork daemon on a Linux machine with one
# NVIDIA GPU, after the installer ran (sudo sh install.sh ...). Run it as root
# on that machine:
#
#   sudo sh scripts/proof/gpu-host.sh
#
#   a. the daemon runs sandboxes under gVisor and counts the GPU;
#   b. a sandbox with --gpu 1 runs nvidia-smi, and its kernel is gVisor's;
#   c. a second GPU sandbox is refused while the only GPU is taken;
#   d. a kill gives the GPU back, and a CUDA program (vectorAdd) passes in a
#      new GPU sandbox;
#   e. a CPU sandbox still works;
#   f. an idle GPU sandbox gives its GPU back (--suspend-after), and its next
#      command gets its files and the GPU again.
#
# Prints PASS or FAIL for each check; exits 1 if any check failed. It pulls
# nvidia/cuda:12.9.1-base-ubuntu24.04 and
# nvcr.io/nvidia/k8s/cuda-sample:vectoradd-cuda12.5.0.
set -u
B=${BOXFORK:-/usr/local/bin/boxfork}
FAILED=0
pass(){ echo "PASS $*"; }
fail(){ echo "FAIL $*"; FAILED=1; }
ms(){ echo $(( ($(date +%s%N) - $1) / 1000000 )); }
CUDA=nvidia/cuda:12.9.1-base-ubuntu24.04
echo "== host"; nvidia-smi --query-gpu=name,driver_version,memory.total --format=csv,noheader; uname -r; runsc --version | head -1
echo "== info"; $B info
$B info --json | grep -q '"isolation": *"gvisor"' && pass "isolation is gvisor" || fail "isolation is not gvisor"
$B gpus
echo "== GPU sandbox: nvidia-smi"
T0=$(date +%s%N); SB=$($B create --gpu 1 --image nvidia/cuda:12.9.1-base-ubuntu24.04 --timeout 20m) && pass "create with --gpu 1 in $(( ($(date +%s%N)-T0)/1000000 )) ms: $SB" || { fail "create with --gpu 1"; exit 1; }
$B gpus
$B exec "$SB" nvidia-smi && pass "nvidia-smi inside the sandbox" || fail "nvidia-smi inside the sandbox"
$B exec "$SB" 'dmesg 2>/dev/null | head -2; uname -r' 
K=$($B exec "$SB" 'uname -r'); case "$K" in *gvisor*) pass "the sandbox kernel is gVisor ($K; host $(uname -r))";; *) fail "the sandbox kernel is not gVisor: $K";; esac
echo "== second GPU sandbox while the only GPU is taken"
if out=$($B create --gpu 1 --image nvidia/cuda:12.9.1-base-ubuntu24.04 --timeout 5m 2>&1); then fail "a second GPU sandbox was created on a 1-GPU host: $out"; $B kill "$out"; else pass "second GPU sandbox refused: $(echo "$out" | head -1)"; fi
echo "== kill releases the GPU"
$B kill "$SB" && pass "kill"
$B gpus
echo "== CUDA compute job (vectorAdd)"
SB2=$($B create --gpu 1 --image nvcr.io/nvidia/k8s/cuda-sample:vectoradd-cuda12.5.0 --timeout 20m) && pass "create after kill: GPU was released ($SB2)" || fail "create after kill"
T0=$(date +%s%N); $B exec "$SB2" /cuda-samples/vectorAdd > /tmp/vadd.txt 2>&1; echo "vectorAdd took $(( ($(date +%s%N)-T0)/1000000 )) ms"; cat /tmp/vadd.txt
grep -q 'Test PASSED' /tmp/vadd.txt && pass "vectorAdd ran on the GPU inside gVisor" || fail "vectorAdd"
$B kill "$SB2"
echo "== CPU sandbox still works"
SB3=$($B create --timeout 5m) && $B exec "$SB3" 'echo hi' | grep -q hi && pass "CPU sandbox" || fail "CPU sandbox"
[ -n "${SB3:-}" ] && $B kill "$SB3"
echo "== idle suspend"
SB=$($B create --gpu 1 --image nvidia/cuda:12.9.1-base-ubuntu24.04 --suspend-after 10s --timeout 15m) || { fail create; exit 1; }
$B exec "$SB" 'echo kept > /root/note.txt; nvidia-smi -L'
sleep 40
$B gpus
$B gpus --json | grep -q "$SB" && fail "GPU still held after 40 s idle" || pass "idle sandbox released its GPU"
$B ls
T0=$(date +%s%N)
$B exec "$SB" 'cat /root/note.txt; nvidia-smi -L' > /tmp/wake.txt 2>&1; echo "wake + exec took $(( ($(date +%s%N)-T0)/1000000 )) ms"; cat /tmp/wake.txt
grep -q kept /tmp/wake.txt && pass "file kept through suspend" || fail "file lost"
grep -q '^GPU 0:' /tmp/wake.txt && pass "GPU back after wake" || fail "no GPU after wake"
$B kill "$SB"

n=$(docker ps -aq --filter label=boxfork.managed=true | wc -l)
[ "$n" -eq 0 ] && pass "no sandbox containers left" || fail "$n sandbox containers left"
exit $FAILED
