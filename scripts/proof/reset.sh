#!/bin/sh
# Proves the reset of a sandbox to a snapshot on a real engine, and times it:
# the files come back under the same id; the settings, volumes and timeout
# stay; a command under way is told; a snapshot of another sandbox, a
# suspended sandbox, a paused one, a kill and a daemon restart in the middle;
# no process of the old container after the answer; commands of the old
# container leave those of the new one alone; then resets timed with no
# pool and from a pool of the snapshot.
# Asks the daemon's HTTP API directly, so no CLI start-up is in the numbers.
#
#   URL=http://127.0.0.1:7070 KEY=abx_... N=30 sh reset.sh
set -u
URL="${URL:-http://127.0.0.1:7070}"
KEY="${KEY:?give the API key as KEY}"
N="${N:-30}"
IMAGE="${IMAGE:-ubuntu:24.04}"
T="$(mktemp -d)"
FAILS=0
pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS + 1)); }
check() { what="$1"; shift; if "$@" >/dev/null 2>&1; then pass "$what"; else bad "$what"; fi; }
# has <what> <text> <want>: the text holds want.
has() { case "$2" in *"$3"*) pass "$1" ;; *) bad "$1: $2" ;; esac; }
hasnt() { case "$2" in *"$3"*) bad "$1: $2" ;; *) pass "$1" ;; esac; }

call() {
	if [ -n "${3:-}" ]; then
		curl -sS -o "$T/body" -w '%{http_code} %{time_total}\n' -X "$1" -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -d "$3" "$URL$2" >"$T/status"
	else
		curl -sS -o "$T/body" -w '%{http_code} %{time_total}\n' -X "$1" -H "Authorization: Bearer $KEY" "$URL$2" >"$T/status"
	fi
	cat "$T/body"
}
code() { cut -d' ' -f1 "$T/status"; }
took() { cut -d' ' -f2 "$T/status"; }
field() { sed -n "s/.*\"$1\":\"\\([^\"]*\\)\".*/\\1/p" | head -n 1; }
num() { sed -n "s/.*\"$1\":\\([0-9]*\\).*/\\1/p" | head -n 1; }
run() { call POST "/v1/sandboxes/$1/exec" "{\"cmd\":\"$2\"}" | field stdout | sed 's/\\n$//'; }
stats() {
	sort -n "$1" | awk -v name="$2" '{ v[NR] = $1 * 1000 }
		END { if (NR == 0) { print name ": no samples"; exit }
		  m = v[int((NR + 1) / 2)]; p = v[int(NR * 0.95 + 0.999)]; if (p == "") p = v[NR];
		  printf "%-48s n=%-3d median %7.1f ms   p95 %7.1f ms   max %7.1f ms\n", name, NR, m, p, v[NR] }'
}
boxes() { docker ps -aq --filter label=boxfork.managed=true | wc -l | tr -d ' '; }
# containers <id>: the containers of a sandbox, whatever their name ends in.
containers() { docker ps -aq --no-trunc --filter "name=boxfork-$1" | wc -l | tr -d ' '; }
# cid <id>: the container of a sandbox, as the daemon's state file has it. A
# container from a pool keeps the name of the sandbox that waited in it.
STATE="${STATE:-/var/lib/boxfork/state.json}"
cid() { awk -v id="\"id\": \"$1\"" 'index($0, id) { f = 1 } f && /"container_id"/ { gsub(/[",]/, "", $2); print $2; exit }' "$STATE"; }
ready() { call GET "/v1/pools/$1" | num ready; }
wait_ready() {
	k=0
	while [ "$k" -lt 600 ]; do
		[ "$(ready "$1")" = "$2" ] && return 0
		sleep 0.1
		k=$((k + 1))
	done
	return 1
}
up() {
	k=0
	while [ "$k" -lt 150 ] && ! call GET /v1/info 2>/dev/null | grep -q version; do sleep 0.2; k=$((k + 1)); done
}

echo "== $(call GET /v1/info | sed -n 's/.*"version":"\([^"]*\)".*/version \1/p'), $(sed -n 's/.*"isolation":"\([^"]*\)".*/isolation \1/p' "$T/body"), image $IMAGE, $N rounds"
check "nothing of boxfork runs at the start" [ "$(boxes)" = 0 ]

echo "== 1. a reset gives the files of the snapshot under the same id"
call POST /v1/volumes '{"name":"resetproof"}' >/dev/null
src="$(call POST /v1/sandboxes "{\"image\":\"$IMAGE\",\"timeout_seconds\":1800,\"cpus\":1,\"memory_mb\":512,\"env\":{\"FROM_CREATE\":\"yes\"},\"metadata\":{\"run\":\"proof\"},\"volumes\":[{\"name\":\"resetproof\",\"path\":\"/data\"}]}" | field id)"
[ -n "$src" ] || { echo "could not create a sandbox: $(cat "$T/body")"; exit 1; }
before="$(call GET "/v1/sandboxes/$src")"
run "$src" "mkdir -p /work && echo start > /work/state && echo in-volume > /data/kept" >/dev/null
snap="$(call POST "/v1/sandboxes/$src/snapshot" '{}' | field id)"
check "a snapshot is made" [ -n "$snap" ]
run "$src" "echo changed > /work/state && touch /work/extra && echo later > /data/later && (sleep 1000 > /dev/null 2>&1 &)" >/dev/null
procs="cat /proc/[0-9]*/comm 2>/dev/null | grep -c ^sleep || true"
has "a process runs before the reset" "$(run "$src" "$procs")" "1"
old="$(cid "$src")"
after="$(call POST "/v1/sandboxes/$src/reset" "{\"snapshot\":\"$snap\"}")"
check "the reset answers 200" [ "$(code)" = 200 ]
has "with the same id" "$after" "\"id\":\"$src\""
has "and the snapshot it came from" "$after" "\"snapshot\":\"$snap\""
has "the file is that of the snapshot" "$(run "$src" "cat /work/state")" "start"
has "a file written after the snapshot is gone" "$(run "$src" "ls /work/extra 2>&1 || true")" "No such file"
has "the files in the volume stay, also those written after the snapshot" "$(run "$src" "cat /data/kept /data/later")" "in-volume\\nlater"
has "no process of before runs" "$(run "$src" "$procs")" "0"
exp() { sed -n 's/.*"expires_at":"\([^"]*\)".*/\1/p'; }
check "the timeout is the same" [ "$(echo "$before" | exp)" = "$(echo "$after" | exp)" ]
has "the metadata stays" "$after" "\"metadata\":{\"run\":\"proof\"}"
has "the memory stays" "$after" "\"memory_mb\":512"
has "the volume stays" "$after" "\"name\":\"resetproof\""
new="$(cid "$src")"
check "the sandbox has a new container" [ -n "$new" -a "$new" != "$old" ]
check "the old container is gone" [ -z "$(docker ps -aq --no-trunc --filter "id=$old")" ]
check "and the sandbox has one container" [ "$(containers "$src")" = 1 ]
has "the environment of the create is in the snapshot" "$(run "$src" "echo FROM_CREATE=\$FROM_CREATE")" "FROM_CREATE=yes"
call POST "/v1/sandboxes/$src/reset" "{\"snapshot\":\"$snap\",\"env\":{\"EPISODE\":\"7\"}}" >/dev/null
has "the env of the request reaches the new container" "$(run "$src" "echo EPISODE=\$EPISODE FROM_CREATE=\$FROM_CREATE")" "EPISODE=7 FROM_CREATE=yes"
call POST "/v1/sandboxes/$src/reset" "{\"snapshot\":\"$snap\"}" >/dev/null
has "and the next reset without env drops it" "$(run "$src" "echo EPISODE=\$EPISODE.")" "EPISODE=."
call DELETE "/v1/snapshots/$snap" >/dev/null
has "the snapshot of a sandbox cannot be deleted" "$(cat "$T/body")" "in_use"

echo "== 2. what was under way is told"
# A command on the kept connection, a streamed command, and a file read
# that the client holds open.
call POST "/v1/sandboxes/$src/exec" '{"cmd":"true"}' >/dev/null
( curl -sS -o "$T/plain" -w '%{http_code}' -X POST -H "Authorization: Bearer $KEY" -d '{"cmd":"touch /tmp/plain; sleep 60; echo finished"}' "$URL/v1/sandboxes/$src/exec" >"$T/plain-code" ) &
p1=$!
( curl -sS -N -o "$T/stream" -X POST -H "Authorization: Bearer $KEY" -d '{"cmd":"touch /tmp/streamed; sleep 60; echo finished","stream":true}' "$URL/v1/sandboxes/$src/exec" ) &
p2=$!
k=0
while [ "$k" -lt 100 ] && [ "$(run "$src" "ls /tmp/plain /tmp/streamed 2>/dev/null | wc -l")" != 2 ]; do sleep 0.1; k=$((k + 1)); done
call POST "/v1/sandboxes/$src/reset" "{\"snapshot\":\"$snap\"}" >/dev/null
check "the reset answers 200 with two commands under way" [ "$(code)" = 200 ]
wait $p1 $p2
check "the command on the kept connection gets 409" [ "$(cat "$T/plain-code")" = 409 ]
has "with the code sandbox_reset" "$(cat "$T/plain")" "\"code\":\"sandbox_reset\""
has "the streamed command ends with an error event with that code" "$(tail -n 1 "$T/stream")" "\"code\":\"sandbox_reset\""
hasnt "neither says finished" "$(cat "$T/plain" "$T/stream")" "finished"

echo "== 3. a snapshot of another sandbox, a paused sandbox, a suspended sandbox"
other="$(call POST /v1/sandboxes "{\"image\":\"$IMAGE\",\"timeout_seconds\":1800}" | field id)"
run "$other" "mkdir -p /work && echo other > /work/state" >/dev/null
call POST "/v1/sandboxes/$other/reset" "{\"snapshot\":\"$snap\"}" >/dev/null
check "a reset to the snapshot of another sandbox works" [ "$(code)" = 200 ]
has "and gives its files" "$(run "$other" "cat /work/state")" "start"
call POST "/v1/sandboxes/$other/pause" >/dev/null
call POST "/v1/sandboxes/$other/reset" "{\"snapshot\":\"$snap\"}" >/dev/null
check "a paused sandbox is not reset" [ "$(code)" = 409 ]
has "with sandbox_paused" "$(cat "$T/body")" "sandbox_paused"
call POST "/v1/sandboxes/$other/resume" >/dev/null
call DELETE "/v1/sandboxes/$other" >/dev/null
idle="$(call POST /v1/sandboxes "{\"image\":\"$IMAGE\",\"timeout_seconds\":1800,\"suspend_after_seconds\":10}" | field id)"
run "$idle" "true" >/dev/null
k=0
while [ "$k" -lt 120 ] && ! call GET "/v1/sandboxes/$idle" | grep -q '"state":"suspended"'; do sleep 1; k=$((k + 1)); done
check "a sandbox idle for 10 seconds is suspended" grep -q '"state":"suspended"' "$T/body"
# The state is suspended from the start of the suspend; the container goes
# after its files are saved.
k=0
while [ "$k" -lt 300 ] && [ "$(containers "$idle")" != 0 ]; do sleep 0.1; k=$((k + 1)); done
check "with no container" [ "$(containers "$idle")" = 0 ]
call POST "/v1/sandboxes/$idle/reset" "{\"snapshot\":\"$snap\"}" >/dev/null
has "a suspended sandbox is reset and runs" "$(cat "$T/body")" "\"state\":\"running\""
has "on the files of the snapshot" "$(run "$idle" "cat /work/state")" "start"
check "in one container" [ "$(containers "$idle")" = 1 ]
call DELETE "/v1/sandboxes/$idle" >/dev/null
call POST /v1/sandboxes/sbx_nope/reset "{\"snapshot\":\"$snap\"}" >/dev/null
check "an unknown sandbox gives 404" [ "$(code)" = 404 ]
call POST "/v1/sandboxes/$src/reset" '{"snapshot":"snap_nope"}' >/dev/null
has "an unknown snapshot gives snapshot_not_found" "$(cat "$T/body")" "snapshot_not_found"
check "and the sandbox stays in its container" [ "$(cid "$src")" != "" -a "$(containers "$src")" = 1 ]

echo "== 4. a kill in the middle of a reset"
i=0
while [ "$i" -lt 5 ]; do
	i=$((i + 1))
	victim="$(call POST /v1/sandboxes "{\"snapshot\":\"$snap\",\"timeout_seconds\":600}" | field id)"
	( curl -sS -o /dev/null -X POST -H "Authorization: Bearer $KEY" -d "{\"snapshot\":\"$snap\"}" "$URL/v1/sandboxes/$victim/reset" ) &
	sleep "0.0$i"
	call DELETE "/v1/sandboxes/$victim" >/dev/null
	wait
	k=0
	while [ "$k" -lt 50 ] && [ "$(containers "$victim")" != 0 ]; do sleep 0.1; k=$((k + 1)); done
	check "kill $i, $((i * 10)) ms into the reset, leaves no container" [ "$(containers "$victim")" = 0 ]
done

echo "== 5. the daemon restarts in the middle of a reset"
i=0
# A reset took about 160 ms here: the kills fall before, in and after the
# write of the state file.
while [ "$i" -lt 8 ]; do
	i=$((i + 1))
	run "$src" "echo changed > /work/state" >/dev/null
	( curl -sS -o /dev/null -X POST -H "Authorization: Bearer $KEY" -d "{\"snapshot\":\"$snap\"}" "$URL/v1/sandboxes/$src/reset" 2>/dev/null ) &
	sleep "$(awk -v i="$i" 'BEGIN { printf "%.3f", i * 0.03 }')"
	systemctl kill -s KILL boxfork
	wait
	# Eight starts in a few seconds are past systemd's limit on starts.
	systemctl reset-failed boxfork
	systemctl restart boxfork
	up
	k=0
	while [ "$k" -lt 50 ] && [ "$(containers "$src")" != 1 ]; do sleep 0.2; k=$((k + 1)); done
	state="$(run "$src" "cat /work/state")"
	check "restart $i, killed $((i * 30)) ms into the reset: one container, and it runs commands (/work/state: $state)" [ "$(containers "$src")" = 1 -a -n "$state" ]
	call POST "/v1/sandboxes/$src/reset" "{\"snapshot\":\"$snap\"}" >/dev/null
	got="$(code)"
	check "  the reset asked again works" [ "$got" = 200 -a "$(run "$src" "cat /work/state")" = "start" ]
done
check "no container is left that no sandbox has" [ "$(boxes)" = 1 ]

echo "== 6. no process of the old container goes on after the answer"
# A process of the old container writes to the volume ten times a second.
run "$src" "(while true; do echo x >> /data/tick; sleep 0.1; done > /dev/null 2>&1 &)" >/dev/null
sleep 1
call POST "/v1/sandboxes/$src/reset" "{\"snapshot\":\"$snap\"}" >/dev/null
check "the reset answers 200" [ "$(code)" = 200 ]
a="$(run "$src" "wc -c < /data/tick")"
sleep 1
b="$(run "$src" "wc -c < /data/tick")"
check "the file that it wrote in the volume stops growing at the answer ($a, then $b bytes)" [ -n "$a" -a "$a" != 0 -a "$a" = "$b" ]
run "$src" "rm /data/tick" >/dev/null

echo "== 7. commands of the old container leave those of the new container alone"
# Each round: ten commands on the kept connection of the old container, a
# reset in their middle, then ten commands in the new container. The
# commands of the old container end with 409; none may end a command of the
# new container.
: >"$T/new-codes"
i=0
while [ "$i" -lt 5 ]; do
	i=$((i + 1))
	j=0
	while [ "$j" -lt 10 ]; do
		j=$((j + 1))
		( curl -sS -o /dev/null -X POST -H "Authorization: Bearer $KEY" -d '{"cmd":"sleep 0.3"}' "$URL/v1/sandboxes/$src/exec" ) &
	done
	sleep 0.1
	call POST "/v1/sandboxes/$src/reset" "{\"snapshot\":\"$snap\"}" >/dev/null
	[ "$(code)" = 200 ] || bad "reset in round $i: $(cat "$T/body")"
	j=0
	while [ "$j" -lt 10 ]; do
		j=$((j + 1))
		( curl -sS -o "$T/new-$j" -w '%{http_code}\n' -X POST -H "Authorization: Bearer $KEY" -d '{"cmd":"sleep 0.5; echo ok"}' "$URL/v1/sandboxes/$src/exec" >>"$T/new-codes"; grep -q '"stdout":"ok' "$T/new-$j" || echo "not ok: $(cat "$T/new-$j")" >>"$T/new-codes" ) &
	done
	wait
done
check "all 50 commands of the new containers answer 200 with their output ($(sort "$T/new-codes" | uniq -c | tr -s ' ' | tr '\n' ';'))" [ "$(grep -c '^200$' "$T/new-codes")" = 50 -a "$(wc -l <"$T/new-codes" | tr -d ' ')" = 50 ]

echo "== 8. times"
: >"$T/plain-reset"; : >"$T/kill"; : >"$T/fromsnap"
# The same shape as the pool below: 1 CPU, 512 MiB, network, no volume.
timed="$(call POST /v1/sandboxes "{\"snapshot\":\"$snap\",\"timeout_seconds\":1800,\"cpus\":1,\"memory_mb\":512}" | field id)"
i=0
while [ "$i" -lt "$N" ]; do
	i=$((i + 1))
	run "$timed" "echo changed > /work/state" >/dev/null
	call POST "/v1/sandboxes/$timed/reset" "{\"snapshot\":\"$snap\"}" >/dev/null
	[ "$(code)" = 200 ] || bad "reset $i: $(cat "$T/body")"
	took >>"$T/plain-reset"
	[ "$(run "$timed" "cat /work/state")" = start ] || bad "the files after reset $i"
done
i=0
while [ "$i" -lt "$N" ]; do
	i=$((i + 1))
	id="$(call POST /v1/sandboxes "{\"snapshot\":\"$snap\",\"timeout_seconds\":300,\"cpus\":1,\"memory_mb\":512}" | field id)"
	took >>"$T/fromsnap"
	call DELETE "/v1/sandboxes/$id" >/dev/null
	took >>"$T/kill"
done
pool="$(call POST /v1/pools "{\"snapshot\":\"$snap\",\"size\":4,\"cpus\":1,\"memory_mb\":512}" | field id)"
check "a pool of the snapshot fills" wait_ready "$pool" 4
: >"$T/pool-reset"
served=0
i=0
while [ "$i" -lt "$N" ]; do
	i=$((i + 1))
	docker ps -q --no-trunc --filter label=boxfork.managed=true | sort >"$T/before"
	run "$timed" "echo changed > /work/state" >/dev/null
	call POST "/v1/sandboxes/$timed/reset" "{\"snapshot\":\"$snap\"}" >/dev/null
	[ "$(code)" = 200 ] || bad "reset $i from the pool: $(cat "$T/body")"
	took >>"$T/pool-reset"
	if grep -qx "$(cid "$timed")" "$T/before"; then served=$((served + 1)); fi
	[ "$(run "$timed" "cat /work/state")" = start ] || bad "the files after reset $i from the pool"
	wait_ready "$pool" 4 || bad "the pool was not refilled after reset $i"
done
check "all $N resets took a container that was already running ($served)" [ "$served" = "$N" ]
check "the two sandboxes and the four of the pool are all the containers" [ "$(boxes)" = 6 ]
check "and the container of the sandbox runs" [ -n "$(docker ps -q --no-trunc --filter "id=$(cid "$timed")")" ]
call DELETE "/v1/pools/$pool" >/dev/null
call DELETE "/v1/sandboxes/$timed" >/dev/null

call DELETE "/v1/sandboxes/$src" >/dev/null
call DELETE "/v1/snapshots/$snap" >/dev/null
check "the snapshot can be deleted once no sandbox has it" [ "$(code)" = 204 ]
call DELETE /v1/volumes/resetproof >/dev/null
k=0
while [ "$k" -lt 100 ] && [ "$(boxes)" != 0 ]; do sleep 0.1; k=$((k + 1)); done
check "nothing of boxfork runs at the end" [ "$(boxes)" = 0 ]

echo "== timings"
stats "$T/plain-reset" "reset, no pool"
stats "$T/pool-reset" "reset, from a pool of the snapshot"
stats "$T/fromsnap" "create from the snapshot, no pool"
stats "$T/kill" "kill (the removal of one container)"
echo "== done, $FAILS failed"
[ "$FAILS" = 0 ]
