#!/bin/sh
# Proves the connection a sandbox keeps for commands on a real engine, and
# times it. Asks the daemon's HTTP API directly.
#
#   KEY=abx_... N=30 sh conn.sh
set -u
URL="${URL:-http://127.0.0.1:7070}"
KEY="${KEY:?give the API key as KEY}"
N="${N:-30}"
IMAGE="${IMAGE:-ubuntu:24.04}"
ENVFILE=/etc/boxfork/boxfork.env
T="$(mktemp -d)"
FAILS=0
pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS + 1)); }
check() { what="$1"; shift; if "$@" >/dev/null 2>&1; then pass "$what"; else bad "$what"; fi; }

# call <method> <path> [body] [max seconds]: prints the body, leaves the time
# in $T/time and the status in $T/status.
call() {
	if [ -n "${3:-}" ]; then
		curl -sS --max-time "${4:-60}" -o "$T/body" -w '%{time_total} %{http_code}\n' -X "$1" -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -d "$3" "$URL$2" >"$T/tc" 2>"$T/curlerr"
	else
		curl -sS --max-time "${4:-60}" -o "$T/body" -w '%{time_total} %{http_code}\n' -X "$1" -H "Authorization: Bearer $KEY" "$URL$2" >"$T/tc" 2>"$T/curlerr"
	fi
	cut -d' ' -f1 "$T/tc" >"$T/time"
	cut -d' ' -f2 "$T/tc" >"$T/status"
	cat "$T/body" 2>/dev/null
}
field() { sed -n "s/.*\"$1\":\"\\([^\"]*\\)\".*/\\1/p" | head -n 1; }
num() { sed -n "s/.*\"$1\":\\([0-9]*\\).*/\\1/p" | head -n 1; }
stats() {
	sort -n "$1" | awk -v name="$2" '{ v[NR] = $1 * 1000 }
		END { if (NR == 0) { print name ": no samples"; exit }
		  m = v[int((NR + 1) / 2)]; p = v[int(NR * 0.9 + 0.999)]; if (p == "") p = v[NR];
		  printf "%-52s n=%-3d median %7.1f ms   p90 %7.1f ms   max %7.1f ms\n", name, NR, m, p, v[NR] }'
}
new() { call POST /v1/sandboxes "${1:-{\"image\":\"$IMAGE\",\"timeout_seconds\":900\}}" | field id; }
cid() { docker ps -q --no-trunc --filter "label=boxfork.id=$1"; }
run() { call POST "/v1/sandboxes/$1/exec" "$2" "${3:-60}"; }
out() { run "$1" "{\"cmd\":\"$2\"}" | field stdout; }
# What runs in a sandbox, one command line a line, seen from the host.
inside() { docker exec "$1" sh -c 'for p in /proc/[0-9]*; do tr "\000" " " <"$p/cmdline" 2>/dev/null; echo; done' 2>/dev/null; }
serving() { inside "$1" | grep -c '^/.boxfork/guest serve *$'; }
restart_with() {
	sed -i '/^BOXFORK_EXTRA_ARGS=/d' "$ENVFILE"
	echo "BOXFORK_EXTRA_ARGS=$1" >>"$ENVFILE"
	systemctl restart boxfork
	k=0
	while [ "$k" -lt 100 ]; do
		call GET /v1/info >/dev/null 2>&1
		[ "$(cat "$T/status" 2>/dev/null)" = 200 ] && return 0
		sleep 0.2
		k=$((k + 1))
	done
	return 1
}
ARGS="$(sed -n 's/^BOXFORK_EXTRA_ARGS=//p' "$ENVFILE" | tail -n 1)"

echo "== $(call GET /v1/info | sed -n 's/.*"version":"\([^"]*\)".*/version \1/p'), $(cat "$T/body" | sed -n 's/.*"isolation":"\([^"]*\)".*/isolation \1/p'), image $IMAGE, $N rounds"
check "nothing of boxfork runs at the start" [ "$(docker ps -q --filter label=boxfork.managed=true | wc -l | tr -d ' ')" = 0 ]

echo "== 1. the first command and the ones after"
sb="$(new "{\"image\":\"$IMAGE\",\"timeout_seconds\":900,\"env\":{\"FROM_CREATE\":\"yes\"}}")"
[ -n "$sb" ] || { echo "could not create a sandbox: $(cat "$T/body")"; exit 1; }
c="$(cid "$sb")"
check "before any command the sandbox runs no helper that serves" [ "$(serving "$c")" = 0 ]
: >"$T/first"; : >"$T/later"; : >"$T/own"
run "$sb" '{"cmd":"true"}' >/dev/null; cat "$T/time" >>"$T/first"
check "after one command it runs one" [ "$(serving "$c")" = 1 ]
i=0
while [ "$i" -lt "$N" ]; do
	i=$((i + 1))
	got="$(run "$sb" "{\"cmd\":\"echo n$i\"}" | field stdout)"
	cat "$T/time" >>"$T/later"
	[ "$got" = "n$i\\n" ] || bad "command $i answered $got"
	run "$sb" '{"cmd":"true","stream":true}' >/dev/null; cat "$T/time" >>"$T/own"
done
check "after $N more, still one" [ "$(serving "$c")" = 1 ]
# The first command of other sandboxes, for a number that is more than one sample.
i=0
while [ "$i" -lt 9 ]; do
	i=$((i + 1))
	o="$(new)"
	run "$o" '{"cmd":"true"}' >/dev/null; cat "$T/time" >>"$T/first"
	call DELETE "/v1/sandboxes/$o" >/dev/null
done

echo "== 2. a command is run as it was before"
probe='id -u; id -g; pwd; echo $FROM_CREATE; echo $HOME; echo $PATH; ulimit -n; umask; cat /proc/self/cgroup | head -n 1; ls -ld /tmp | cut -c1-10'
run "$sb" "{\"cmd\":\"$probe\"}" >"$T/kept.json"
check "the sandbox's own environment reaches it" grep -q 'yes' "$T/kept.json"
run "$sb" '{"cmd":"cat; echo; exit 7","stdin":"fed"}' >"$T/a.json"
check "stdin and exit status" grep -q '"stdout":"fed\\n","stderr":"","exit_code":7' "$T/a.json"
run "$sb" '{"cmd":"sleep 30","timeout_seconds":0.3}' >"$T/a.json"
check "a command's own timeout" grep -q '"timed_out":true' "$T/a.json"
run "$sb" '{"argv":["/no/such/binary"]}' >"$T/a.json"
check "a command that cannot start" grep -q '"exit_code":127' "$T/a.json"
run "$sb" '{"cmd":"head -c 30000000 /dev/zero | tr \"\\\\0\" x"}' >"$T/big.json"
check "more output than is kept is cut, and said to be" grep -q '"truncated":true' "$T/big.json"
echo "       (kept $(wc -c <"$T/big.json" | tr -d ' ') bytes of an answer to 30 MB of output)"

echo "== 3. twenty commands at once"
i=0
while [ "$i" -lt 20 ]; do
	i=$((i + 1))
	curl -sS --max-time 60 -o "$T/par$i" -X POST -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -d "{\"cmd\":\"sleep 0.5; echo par$i\"}" "$URL/v1/sandboxes/$sb/exec" &
done
start="$(date +%s.%N)"
wait
took="$(echo "$(date +%s.%N) $start" | awk '{ printf "%.1f", $1 - $2 }')"
ok=0; i=0
while [ "$i" -lt 20 ]; do
	i=$((i + 1))
	grep -q "\"stdout\":\"par$i\\\\n\"" "$T/par$i" && ok=$((ok + 1))
done
check "each got its own answer ($ok of 20, in $took s)" [ "$ok" = 20 ]
check "over one connection" [ "$(serving "$c")" = 1 ]

echo "== 4. paused and resumed"
call POST "/v1/sandboxes/$sb/pause" >/dev/null
run "$sb" '{"cmd":"true"}' >/dev/null
check "a paused sandbox refuses a command (status $(cat "$T/status"))" [ "$(cat "$T/status")" = 409 ]
call POST "/v1/sandboxes/$sb/resume" >/dev/null
check "after resuming, a command is answered" [ "$(out "$sb" 'echo resumed')" = 'resumed\n' ]
check "by the helper that was there before" [ "$(serving "$c")" = 1 ]

echo "== 5. the helper is killed from inside the sandbox"
killer='for p in /proc/[0-9]*; do if [ \"$(tr \"\\\\000\" \" \" <$p/cmdline 2>/dev/null)\" = \"/.boxfork/guest serve \" ]; then kill -9 ${p#/proc/}; fi; done; sleep 2'
run "$sb" "{\"cmd\":\"$killer\"}" >/dev/null
echo "       (the command that killed it was answered with status $(cat "$T/status"): $(cut -c1-110 "$T/body"))"
check "the command after it is answered" [ "$(out "$sb" 'echo after kill')" = 'after kill\n' ]
check "by one new helper" [ "$(serving "$c")" = 1 ]

echo "== 6. the helper is stopped from inside the sandbox"
st="$(new)"
run "$st" '{"cmd":"true"}' >/dev/null
stopper='for p in /proc/[0-9]*; do if [ \"$(tr \"\\\\000\" \" \" <$p/cmdline 2>/dev/null)\" = \"/.boxfork/guest serve \" ]; then kill -STOP ${p#/proc/}; fi; done'
run "$st" "{\"cmd\":\"$stopper\"}" 4 >/dev/null
echo "       (the command that stopped it: status $(cat "$T/status"), $(cat "$T/curlerr" | cut -c1-70))"
run "$st" '{"cmd":"echo unanswered"}' 30 >/dev/null
unanswered="$(cat "$T/time")"
echo "       (the command after it: status $(cat "$T/status") after $unanswered s: $(cut -c1-140 "$T/body"))"
check "it is not left waiting for good" sh -c "[ \"$(cat "$T/status")\" != 000 ] && echo $unanswered | awk '{ exit !(\$1 < 20) }'"
check "the one after that is answered" [ "$(out "$st" 'echo after stop')" = 'after stop\n' ]
run "$st" '{"cmd":"true"}' >/dev/null
check "and quickly again ($(cat "$T/time") s)" awk '{ exit !($1 < 0.5) }' "$T/time"

call DELETE "/v1/sandboxes/$st" >/dev/null
echo "== 7. a sandbox killed while its command runs"
k="$(new)"
kc="$(cid "$k")"
curl -sS --max-time 60 -o "$T/cut" -w '%{http_code}' -X POST -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -d '{"cmd":"touch /root/started; exec sleep 30"}' "$URL/v1/sandboxes/$k/exec" >"$T/cutstatus" &
# The kill comes only after the command made its file: it runs, it is not still on its way.
i=0
while [ "$i" -lt 300 ] && ! docker exec "$kc" test -e /root/started 2>/dev/null; do sleep 0.1; i=$((i + 1)); done
check "the command runs before the kill" docker exec "$kc" test -e /root/started
call DELETE "/v1/sandboxes/$k" >/dev/null
wait
check "the command is told there is no such sandbox (status $(cat "$T/cutstatus"), $(cut -c1-80 "$T/cut"))" [ "$(cat "$T/cutstatus")" = 404 ]

echo "== 8. a sandbox without a network"
n="$(new "{\"image\":\"$IMAGE\",\"timeout_seconds\":300,\"network\":false}")"
run "$n" '{"cmd":"true"}' >/dev/null
check "commands follow one another there too" [ "$(out "$n" 'echo offline')" = 'offline\n' ]
check "over a kept connection" [ "$(serving "$(cid "$n")")" = 1 ]
call DELETE "/v1/sandboxes/$n" >/dev/null

echo "== 9. an idle sandbox is still suspended, and comes back"
s="$(new "{\"image\":\"$IMAGE\",\"timeout_seconds\":900,\"suspend_after_seconds\":10}")"
run "$s" '{"cmd":"echo kept > /root/file"}' >/dev/null
sc="$(cid "$s")"
check "it has a connection open" [ "$(serving "$sc")" = 1 ]
k=0
while [ "$k" -lt 80 ] && [ "$(call GET "/v1/sandboxes/$s" | field state)" != suspended ]; do sleep 0.5; k=$((k + 1)); done
check "it is suspended with the connection still open (state $(call GET "/v1/sandboxes/$s" | field state))" [ "$(call GET "/v1/sandboxes/$s" | field state)" = suspended ]
# The state says so first; the files are saved and the container removed next.
k=0
while [ "$k" -lt 40 ] && [ -n "$(cid "$s")" ]; do sleep 0.5; k=$((k + 1)); done
check "its container is gone" [ -z "$(cid "$s")" ]
check "a command brings it back with its files" [ "$(out "$s" 'cat /root/file')" = 'kept\n' ]
check "in a new container, over a new connection" sh -c "[ -n \"$(cid "$s")\" ] && [ \"$(cid "$s")\" != \"$sc\" ] && [ \"$(serving "$(cid "$s")")\" = 1 ]"
call DELETE "/v1/sandboxes/$s" >/dev/null

echo "== 10. the daemon restarts"
before="$(out "$sb" 'echo before')"
systemctl restart boxfork
k=0
while [ "$k" -lt 100 ]; do call GET /v1/info >/dev/null 2>&1; [ "$(cat "$T/status")" = 200 ] && break; sleep 0.2; k=$((k + 1)); done
sleep 1
check "the helper it kept open has gone with it" [ "$(serving "$c")" = 0 ]
check "a command is answered after it" [ "$(out "$sb" 'echo after restart')" = 'after restart\n' ]

echo "== 11. a connection nobody uses is closed"
restart_with "$ARGS --connection-idle 3s" || bad "the daemon did not come back with --connection-idle 3s"
run "$sb" '{"cmd":"true"}' >/dev/null
check "open after a command" [ "$(serving "$c")" = 1 ]
mem="$(docker exec "$c" sh -c 'for p in /proc/[0-9]*; do if [ "$(tr "\000" " " <$p/cmdline 2>/dev/null)" = "/.boxfork/guest serve " ]; then grep VmRSS $p/status; fi; done' 2>/dev/null | awk '{ print $2, $3 }')"
echo "       (the helper that serves holds $mem inside the sandbox)"
sleep 6
check "closed six seconds later: the sandbox runs its first process and nothing else" [ "$(inside "$c" | grep -v '^$' | grep -v '^sh -c' | grep -v '^tr ' | grep -vc '^/.boxfork/guest init')" = 0 ]
check "the next command opens another" [ "$(out "$sb" 'echo reopened')" = 'reopened\n' ]

echo "== 12. with no connection kept"
restart_with "$ARGS --connection-idle 0" || bad "the daemon did not come back with --connection-idle 0"
: >"$T/none"
i=0
while [ "$i" -lt "$N" ]; do
	i=$((i + 1))
	run "$sb" '{"cmd":"true"}' >/dev/null; cat "$T/time" >>"$T/none"
done
check "no helper stays behind" [ "$(serving "$c")" = 0 ]
run "$sb" "{\"cmd\":\"$probe\"}" >"$T/own.json"
check "a command sees the same sandbox either way" cmp -s "$T/kept.json" "$T/own.json"
cmp -s "$T/kept.json" "$T/own.json" || { echo "kept: $(cat "$T/kept.json")"; echo "own:  $(cat "$T/own.json")"; }
restart_with "$ARGS" || bad "the daemon did not come back with its own settings"
check "the settings file is as it was" [ "$(sed -n 's/^BOXFORK_EXTRA_ARGS=//p' "$ENVFILE" | tail -n 1)" = "$ARGS" ]

call DELETE "/v1/sandboxes/$sb" >/dev/null
check "nothing of boxfork is left running" [ "$(docker ps -aq --filter label=boxfork.managed=true | wc -l | tr -d ' ')" = 0 ]

echo "== timings"
stats "$T/first" "a command, the first in its sandbox"
stats "$T/later" "a command, after the first"
stats "$T/own" "a streamed command (a connection of its own)"
stats "$T/none" "a command with --connection-idle 0"
echo "== done, $FAILS failed"
[ "$FAILS" = 0 ]
