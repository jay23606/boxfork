#!/bin/sh
# Proves the features a user meets first, on a real engine, through the
# boxfork CLI and the Python SDK (scripts/proof/sdk_cli.py): create, run,
# streamed output, a name that resolves, files, the timeout of a sandbox and
# of a command, kill, snapshot, fork, reset, volumes, suspend and wake, a
# warm pool, the error codes, and the isolation the daemon reports. Each
# check reads what a user sees: output, files, ids, exit codes and error
# codes. The docker command then makes sure of the state from the outside.
#
# Section 1a reaches a public name server, so it needs a machine that can
# resolve a name. It needs no package registry.
#
#   URL=http://127.0.0.1:7070 KEY=abx_... ISOLATION=gvisor sh journey.sh
#
# ISOLATION is the isolation the daemon must report: gvisor (the default) or
# container. Needs the boxfork command, python3, curl and docker. Exits 1 if
# a check failed.
set -u
URL="${URL:-http://127.0.0.1:7070}"
KEY="${KEY:?give the API key as KEY}"
ISOLATION="${ISOLATION:-gvisor}"
BOXFORK="${BOXFORK:-boxfork}"
HERE="$(cd "$(dirname "$0")" && pwd)"
T="$(mktemp -d)"
FAILS=0
pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS + 1)); }
check() { what="$1"; shift; if "$@" >/dev/null 2>&1; then pass "$what"; else bad "$what"; fi; }
# same <what> <got> <want>
same() { if [ "$2" = "$3" ]; then pass "$1"; else bad "$1: got [$2], want [$3]"; fi; }
has() { case "$2" in *"$3"*) pass "$1" ;; *) bad "$1: [$2] does not hold [$3]" ;; esac; }
# lacks <what> <text> <command...>: the command succeeds, and its output does
# not hold the text. A listing that failed proves nothing.
lacks() {
	what="$1" text="$2"
	shift 2
	if ! out="$("$@" 2>&1)"; then
		bad "$what: [$*] failed: $out"
		return
	fi
	case "$out" in *"$text"*) bad "$what: [$out] holds [$text]" ;; *) pass "$what" ;; esac
}

export BOXFORK_URL="$URL" BOXFORK_API_KEY="$KEY"
bx() { "$BOXFORK" "$@"; }
sdk() { python3 -I "$HERE/sdk_cli.py" "$@"; }
# api <method> <path>: prints the body; the status is in $T/status.
api() { curl -sS -o "$T/body" -w '%{http_code}' -X "$1" -H "Authorization: Bearer $KEY" "$URL$2" >"$T/status"; cat "$T/body"; }
field() { sed -n "s/.*\"$1\":\"\\([^\"]*\\)\".*/\\1/p" | head -n 1; }
cid() { docker ps -aq --no-trunc --filter "label=boxfork.id=$1"; }
boxes() { docker ps -aq --filter label=boxfork.managed=true | wc -l | tr -d ' '; }
# gone <id>: the API says sandbox_not_found and no container has its label.
gone() { api GET "/v1/sandboxes/$1" | grep -q '"sandbox_not_found"' && [ "$(cat "$T/status")" = 404 ] && [ -z "$(cid "$1")" ]; }
# until_true <tenths of a second> <command...>
until_true() { n="$1"; shift; k=0; while [ "$k" -lt "$n" ]; do "$@" >/dev/null 2>&1 && return 0; sleep 0.1; k=$((k + 1)); done; return 1; }
state() { api GET "/v1/sandboxes/$1" | field state; }
is_state() { [ "$(state "$1")" = "$2" ]; }

echo "== start"
check "no container of boxfork runs" [ "$(boxes)" = 0 ]
info="$(api GET /v1/info)"
same "the daemon reports $ISOLATION isolation" "$(printf '%s' "$info" | field isolation)" "$ISOLATION"
check "the daemon says snapshots work on this host" sh -c "printf '%s' '$info' | grep -q '\"snapshots\":true'"

echo "== 1. create, run, isolation (CLI)"
sb="$(bx create --timeout 10m)"
check "create prints an id" [ -n "$sb" ]
has "ls lists the sandbox" "$(bx ls)" "$sb"
check "one container has the sandbox's label" [ -n "$(cid "$sb")" ]
same "exec prints the output" "$(bx exec "$sb" echo hello)" "hello"
bx exec "$sb" 'exit 7'
same "exec exits with the command's status" "$?" 7
same "the shell runs one argument" "$(bx exec "$sb" 'echo a && echo b | tr b c')" "a
c"
if [ "$ISOLATION" = gvisor ]; then
	same "the engine runs the container with gVisor" "$(docker inspect -f '{{.HostConfig.Runtime}}' "$(cid "$sb")")" runsc
	# gVisor gives the sandbox a kernel of its own; the host's is not seen.
	inner="$(bx exec "$sb" uname -r)"
	check "the sandbox sees a kernel that is not the host's ($inner, the host runs $(uname -r))" test -n "$inner" -a "$inner" != "$(uname -r)"
fi

echo "== 1a. a name resolves in a sandbox"
# An agent in a sandbox runs pip install, npm install and git clone, and
# each of them starts with a name. The check reads what a user sees: the
# addresses that getent prints. A failure prints the facts, so that the
# machine says why, and not a package manager later on.
looked="$(bx exec "$sb" -- getent hosts example.com 2>&1)"
case "$looked" in
*[0-9a-f][.:][0-9a-f]*" example.com"*) pass "a sandbox resolves a public name" ;;
*)
	bad "a sandbox does not resolve a public name: [$looked]"
	echo "      the name servers of the sandbox:"
	bx exec "$sb" -- cat /etc/resolv.conf 2>&1 | sed 's/^/        /'
	echo "      a connection by address, with no name (TCP 1.1.1.1:53):"
	bx exec "$sb" -- bash -c 'if exec 3<>/dev/tcp/1.1.1.1/53; then echo "        open"; else echo "        not open"; fi' 2>&1 | tail -n 1
	# The first name server of the sandbox and a connection to it: this says
	# whether the sandbox was given an address it cannot reach, which is the
	# one fact the rest does not give.
	echo "      the first name server of the sandbox, and a connection to it:"
	bx exec "$sb" -- bash -c 'ns=$(sed -n "s/^nameserver  *//p" /etc/resolv.conf | head -n 1); echo "$ns"; exec 3<>/dev/tcp/$ns/53 && echo "it answers on port 53"' 2>&1 | sed 's/^/        /'
	echo "      what the daemon says a sandbox gets:"
	bx info 2>&1 | grep -i "name server" | sed 's/^/        /'
	echo "      the name servers of the machine:"
	sed 's/^/        /' /etc/resolv.conf 2>&1 | grep -v '^        #'
	if [ -r /run/systemd/resolve/resolv.conf ]; then
		echo "      the name servers that systemd-resolved forwards to:"
		grep -v '^#' /run/systemd/resolve/resolv.conf | sed 's/^/        /'
	fi
	echo "      what the daemon said about names:"
	journalctl -u boxfork --no-pager 2>/dev/null | grep -i 'name server\|names \|resolve\|dns' | tail -n 5 | cut -c1-300 | sed 's/^/        /'
	;;
esac
# A sandbox without a network resolves nothing. The daemon leaves its
# resolver file to the engine and says nothing about it.
nonet="$(bx create --no-network --timeout 5m)"
same "a sandbox without a network runs a command" "$(bx exec "$nonet" -- echo ok)" ok
noout="$(bx exec "$nonet" -- getent hosts example.com 2>&1)"
case "$noout" in
*" example.com"*) bad "a sandbox without a network resolved a name: [$noout]" ;;
*) pass "a sandbox without a network does not resolve a name" ;;
esac
lacks "its resolver file is the one the engine wrote" "Written by boxfork" bx exec "$nonet" -- cat /etc/resolv.conf
lacks "the daemon wrote no warning about its name servers" "$nonet" sh -c "journalctl -u boxfork --no-pager 2>/dev/null | grep -i 'name server'; true"
bx kill "$nonet" >/dev/null

echo "== 2. streamed output (CLI)"
start="$(date +%s.%N)"
bx exec "$sb" 'echo first; sleep 3; echo last' | while IFS= read -r line; do echo "$(date +%s.%N) $line"; done >"$T/stream"
first="$(awk '$2 == "first" { print $1 }' "$T/stream")"
last="$(awk '$2 == "last" { print $1 }' "$T/stream")"
check "both lines arrive" test -n "$first" -a -n "$last"
check "the first line arrives before the command ends" awk -v f="${first:-0}" -v l="${last:-0}" 'BEGIN { exit !(l - f >= 2.5) }'
check "the first line arrives in less than 2.5 s" awk -v s="$start" -v f="${first:-0}" 'BEGIN { exit !(f > 0 && f - s < 2.5) }'

echo "== 3. files (CLI and SDK)"
head -c 1048576 /dev/urandom >"$T/in.bin"
bx cp "$T/in.bin" "$sb:/tmp/in.bin"
bx cp "$sb:/tmp/in.bin" "$T/out.bin"
check "a binary file of 1 MiB comes back the same" cmp "$T/in.bin" "$T/out.bin"
same "the sandbox sees the same bytes" "$(bx exec "$sb" sha256sum /tmp/in.bin | cut -d' ' -f1)" "$(sha256sum "$T/in.bin" | cut -d' ' -f1)"
sdk write "$sb" /work/note.txt "written by the SDK"
same "the SDK reads back what it wrote" "$(sdk read "$sb" /work/note.txt)" "written by the SDK"
same "a command sees the file the SDK wrote" "$(bx exec "$sb" cat /work/note.txt)" "written by the SDK"
same "the SDK runs a command" "$(sdk run "$sb" sh -c 'echo $((6 * 7))')" 42

echo "== 4. timeouts"
t0="$(date +%s)"
bx exec --timeout 1s "$sb" 'sleep 30'
code=$?
same "a command past its timeout exits with 124" "$code" 124
check "the command is stopped in less than 10 s" [ $(($(date +%s) - t0)) -lt 10 ]
short="$(bx create --timeout 4s)"
check "a sandbox with a 4 s timeout starts" [ -n "$short" ]
check "it is gone after its timeout, with sandbox_not_found" until_true 300 gone "$short"

echo "== 5. snapshot, fork, reset"
bx exec "$sb" 'mkdir -p /work && echo original > /work/state' >/dev/null
snap="$(bx snapshot "$sb")"
check "snapshot prints an id" [ -n "$snap" ]
has "snapshots lists it" "$(bx snapshots)" "$snap"
from="$(bx create --snapshot "$snap" --timeout 10m)"
same "a sandbox from the snapshot has its files" "$(bx exec "$from" cat /work/state)" original
bx fork -n 2 "$sb" >"$T/forks"
same "fork -n 2 prints two ids" "$(wc -l <"$T/forks" | tr -d ' ')" 2
c1="$(sed -n 1p "$T/forks")"
c2="$(sed -n 2p "$T/forks")"
same "the first copy has the files" "$(bx exec "$c1" cat /work/state)" original
same "the second copy has the files" "$(bx exec "$c2" cat /work/state)" original
bx exec "$c1" 'echo copy > /work/state' >/dev/null
same "a write in one copy does not reach the other copy" "$(bx exec "$c2" cat /work/state)" original
same "a write in one copy does not reach the original" "$(bx exec "$sb" cat /work/state)" original
bx exec "$sb" 'echo changed > /work/state && touch /work/extra' >/dev/null
same "reset prints the same id" "$(bx reset "$sb" "$snap")" "$sb"
same "after reset the file is as in the snapshot" "$(bx exec "$sb" cat /work/state)" original
same "after reset a file made later is gone" "$(bx exec "$sb" 'test -e /work/extra; echo $?')" 1
sdk_snap="$(sdk snapshot "$c2" | cut -d' ' -f1)"
has "the SDK takes a snapshot that the CLI lists" "$(bx snapshots)" "$sdk_snap"
sdk fork "$c2" 1 >"$T/sdkfork"
sdk_copy="$(sed -n 1p "$T/sdkfork")"
same "a copy forked by the SDK has the files" "$(sdk read "$sdk_copy" /work/state)" original

echo "== 6. kill and the error codes"
same "kill prints the id" "$(bx kill "$c1")" "$c1"
check "a killed sandbox is gone, with sandbox_not_found, and its container too" until_true 50 gone "$c1"
lacks "ls does not list it" "$c1" bx ls
sdk run "$c1" true 2>"$T/err"
check "the SDK says sandbox_not_found for it" grep -q sandbox_not_found "$T/err"
same "the SDK kills a sandbox" "$(sdk kill "$sdk_copy")" killed
check "that sandbox is gone too" until_true 50 gone "$sdk_copy"
bx exec "$c1" true 2>"$T/clierr"
same "the CLI exits with 1 for a sandbox that is not there" "$?" 1
check "the CLI says why" grep -qi "no sandbox" "$T/clierr"
api DELETE "/v1/snapshots/nosuchsnapshot" >/dev/null
same "deleting a snapshot that is not there gives 404" "$(cat "$T/status")" 404
check "with the code snapshot_not_found" grep -q '"snapshot_not_found"' "$T/body"

echo "== 7. volumes (CLI)"
bx mkvolume journeyvol >/dev/null
v1="$(bx create --volume journeyvol:/data --timeout 10m)"
bx exec "$v1" 'echo kept > /data/f' >/dev/null
bx kill "$v1" >/dev/null
v2="$(bx create --volume journeyvol:/data --timeout 10m)"
same "a file on a volume outlives its sandbox" "$(bx exec "$v2" cat /data/f)" kept
ro="$(bx create --volume journeyvol:/data:ro --timeout 10m)"
same "a read-only mount refuses a write" "$(bx exec "$ro" 'if (echo x > /data/g) 2>/dev/null; then echo written; else echo refused; fi')" refused
same "a read-only mount reads the file" "$(bx exec "$ro" cat /data/f)" kept
bx kill "$v2" "$ro" >/dev/null
has "volumes lists the volume" "$(bx volumes)" journeyvol
check "rmvolume removes it" bx rmvolume journeyvol
lacks "volumes no longer lists it" journeyvol bx volumes

echo "== 8. suspend and wake (SDK)"
idle="$(sdk create --suspend-after 10)"
sdk write "$idle" /work/kept.txt "before the suspend"
check "an idle sandbox is suspended" until_true 600 is_state "$idle" suspended
same "the SDK says suspended" "$(sdk state "$idle")" suspended
check "its container goes" until_true 200 sh -c "[ -z \"\$(docker ps -aq --filter label=boxfork.id=$idle)\" ]"
same "a command wakes it, with its files" "$(sdk run "$idle" cat /work/kept.txt)" "before the suspend"
same "it runs again" "$(sdk state "$idle")" running

echo "== 9. a warm pool (SDK)"
pool="$(sdk pool-create 2)"
check "pool-create prints an id" [ -n "$pool" ]
check "the pool fills in 120 s" sdk pool-wait "$pool" 120
has "the pool has 2 ready" "$(sdk pool "$pool")" '"ready": 2'
waiting="$(docker ps -q --no-trunc --filter label=boxfork.managed=true | sort)"
got="$(sdk create)"
check "a create gets a container that was already running" sh -c "printf '%s\n' '$waiting' | grep -qx '$(cid "$got")'"
same "the sandbox from the pool runs a command" "$(sdk run "$got" echo pooled)" pooled
check "pool-delete removes the pool" sdk pool-delete "$pool"

echo "== end"
bx kill "$sb" "$from" "$c2" "$idle" "$got" >/dev/null
bx rmsnapshot "$snap" "$sdk_snap" >/dev/null
check "no container of boxfork stays" until_true 300 sh -c "[ \"\$(docker ps -aq --filter label=boxfork.managed=true | wc -l)\" = 0 ]"
lacks "no snapshot stays" '"id"' bx snapshots --json
echo "== done, $FAILS failed"
[ "$FAILS" = 0 ]
