#!/bin/sh
# Proves the warm pool on a real engine and times it: creating a sandbox with
# no pool, from a pool of an image and from a pool of a snapshot, a burst
# larger than the pool, the refill, a daemon restart, and deleting the pool.
# Asks the daemon's HTTP API directly, so no CLI start-up is in the numbers.
#
#   URL=http://127.0.0.1:7070 KEY=abx_... N=20 sh pool.sh
set -u
URL="${URL:-http://127.0.0.1:7070}"
KEY="${KEY:?give the API key as KEY}"
N="${N:-20}"
IMAGE="${IMAGE:-ubuntu:24.04}"
T="$(mktemp -d)"
FAILS=0
pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS + 1)); }
check() { what="$1"; shift; if "$@" >/dev/null 2>&1; then pass "$what"; else bad "$what"; fi; }

call() {
	if [ -n "${3:-}" ]; then
		curl -sS -o "$T/body" -w '%{time_total}\n' -X "$1" -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -d "$3" "$URL$2" >"$T/time"
	else
		curl -sS -o "$T/body" -w '%{time_total}\n' -X "$1" -H "Authorization: Bearer $KEY" "$URL$2" >"$T/time"
	fi
	cat "$T/body"
}
field() { sed -n "s/.*\"$1\":\"\\([^\"]*\\)\".*/\\1/p" | head -n 1; }
num() { sed -n "s/.*\"$1\":\\([0-9]*\\).*/\\1/p" | head -n 1; }
stats() {
	sort -n "$1" | awk -v name="$2" '{ v[NR] = $1 * 1000 }
		END { if (NR == 0) { print name ": no samples"; exit }
		  m = v[int((NR + 1) / 2)]; p = v[int(NR * 0.9 + 0.999)]; if (p == "") p = v[NR];
		  printf "%-44s n=%-3d median %7.1f ms   p90 %7.1f ms   max %7.1f ms\n", name, NR, m, p, v[NR] }'
}
ready() { call GET "/v1/pools/$1" | num ready; }
# wait_ready <pool> <n>: until the pool has n ready, at most a minute.
wait_ready() {
	k=0
	while [ "$k" -lt 600 ]; do
		[ "$(ready "$1")" = "$2" ] && return 0
		sleep 0.1
		k=$((k + 1))
	done
	return 1
}
boxes() { docker ps -q --filter label=agentbox.managed=true | wc -l | tr -d ' '; }
listed() { call GET /v1/sandboxes | tr ',' '\n' | grep -c '"id":"sbx_'; }

echo "== $(call GET /v1/info | sed -n 's/.*"version":"\([^"]*\)".*/version \1/p'), $(cat "$T/body" | sed -n 's/.*"isolation":"\([^"]*\)".*/isolation \1/p'), image $IMAGE, $N rounds"
check "nothing of agentbox runs at the start" [ "$(boxes)" = 0 ]

# The image is pulled before anything is timed.
id="$(call POST /v1/sandboxes "{\"image\":\"$IMAGE\",\"timeout_seconds\":300}" | field id)"
[ -n "$id" ] || { echo "could not create a sandbox: $(cat "$T/body")"; exit 1; }
call DELETE "/v1/sandboxes/$id" >/dev/null

echo "== 1. no pool"
: >"$T/plain"; : >"$T/plain-exec"
i=0
while [ "$i" -lt "$N" ]; do
	i=$((i + 1))
	id="$(call POST /v1/sandboxes "{\"image\":\"$IMAGE\",\"timeout_seconds\":300}" | field id)"
	cat "$T/time" >>"$T/plain"
	call POST "/v1/sandboxes/$id/exec" '{"cmd":"true"}' >/dev/null
	cat "$T/time" >>"$T/plain-exec"
	call DELETE "/v1/sandboxes/$id" >/dev/null
done

echo "== 2. a pool of the image"
pool="$(call POST /v1/pools "{\"image\":\"$IMAGE\",\"size\":4}" | field id)"
echo "pool: $pool"
check "the pool is made" [ -n "$pool" ]
check "it fills" wait_ready "$pool" 4
check "four containers wait" [ "$(boxes)" = 4 ]
check "and none of them is listed as a sandbox" [ "$(listed)" = 0 ]
docker ps -q --no-trunc --filter label=agentbox.managed=true | sort >"$T/waiting"
: >"$T/pooled"; : >"$T/pooled-exec"; : >"$T/refill"
i=0
served=0
while [ "$i" -lt "$N" ]; do
	i=$((i + 1))
	docker ps -q --no-trunc --filter label=agentbox.managed=true | sort >"$T/before"
	id="$(call POST /v1/sandboxes "{\"image\":\"$IMAGE\",\"timeout_seconds\":300,\"metadata\":{\"round\":\"$i\"}}" | field id)"
	cat "$T/time" >>"$T/pooled"
	# The container of the sandbox handed out was running before the request.
	cid="$(docker ps -q --no-trunc --filter "label=agentbox.id=$id")"
	[ -n "$cid" ] || cid="$(docker ps -q --no-trunc --filter "name=agentbox-$id")"
	if [ -n "$cid" ] && grep -qx "$cid" "$T/before"; then served=$((served + 1)); fi
	call POST "/v1/sandboxes/$id/exec" '{"cmd":"true"}' >/dev/null
	cat "$T/time" >>"$T/pooled-exec"
	out="$(call POST "/v1/sandboxes/$id/exec" '{"cmd":"echo from-$(hostname) && id -u"}')"
	got="$(call GET "/v1/sandboxes/$id")"
	case "$got" in *"\"round\":\"$i\""*"\"expires_at\":\"2"* | *"\"expires_at\":\"2"*"\"round\":\"$i\""*) ;; *) bad "the request's metadata and timeout on the sandbox handed out in round $i: $got" ;; esac
	case "$out" in *from-*) ;; *) bad "a command in the sandbox handed out in round $i: $out" ;; esac
	call DELETE "/v1/sandboxes/$id" >/dev/null
	wait_ready "$pool" 4 || bad "the pool was not refilled in round $i"
done
check "all $N were containers that were already running ($served)" [ "$served" = "$N" ]
# How long the pool is one short: from the answer to a create until the pool
# says four are ready again, asked every 10 ms.
i=0
while [ "$i" -lt "$N" ]; do
	i=$((i + 1))
	id="$(call POST /v1/sandboxes "{\"image\":\"$IMAGE\",\"timeout_seconds\":300}" | field id)"
	start="$(date +%s.%N)"
	k=0
	while [ "$k" -lt 3000 ] && [ "$(ready "$pool")" != 4 ]; do sleep 0.01; k=$((k + 1)); done
	echo "$(date +%s.%N) $start" | awk '{ print $1 - $2 }' >>"$T/refill"
	call DELETE "/v1/sandboxes/$id" >/dev/null
done

echo "== 3. a request of another kind is started the ordinary way"
before="$(boxes)"
id="$(call POST /v1/sandboxes "{\"image\":\"$IMAGE\",\"timeout_seconds\":300,\"env\":{\"A\":\"1\"}}" | field id)"
check "one more container runs" [ "$(boxes)" = "$((before + 1))" ]
check "and the pool still has its four" [ "$(ready "$pool")" = 4 ]
out="$(call POST "/v1/sandboxes/$id/exec" '{"cmd":"echo A=$A"}')"
case "$out" in *A=1*) pass "with its environment" ;; *) bad "its environment: $out" ;; esac
call DELETE "/v1/sandboxes/$id" >/dev/null

echo "== 4. a burst of 8 on a pool of 4"
: >"$T/burst"
ids=""
i=0
while [ "$i" -lt 8 ]; do
	i=$((i + 1))
	id="$(call POST /v1/sandboxes "{\"image\":\"$IMAGE\",\"timeout_seconds\":300}" | field id)"
	cat "$T/time" >>"$T/burst"
	[ -n "$id" ] || bad "burst request $i failed: $(cat "$T/body")"
	ids="$ids $id"
done
echo "burst, in order (ms): $(awk '{ printf "%.0f ", $1 * 1000 }' "$T/burst")"
check "eight sandboxes are listed" [ "$(listed)" = 8 ]
check "the pool fills again behind them" wait_ready "$pool" 4
for id in $ids; do call DELETE "/v1/sandboxes/$id" >/dev/null; done
check "only the pool's four are left" [ "$(boxes)" = 4 ]

echo "== 5. a pool of a snapshot"
src="$(call POST /v1/sandboxes "{\"image\":\"$IMAGE\",\"timeout_seconds\":900,\"cpus\":1}" | field id)"
call POST "/v1/sandboxes/$src/exec" '{"cmd":"mkdir -p /work && head -c 20000000 /dev/urandom > /work/data && echo ready > /work/state"}' >/dev/null
snap="$(call POST "/v1/sandboxes/$src/snapshot" '{}' | field id)"
call DELETE "/v1/sandboxes/$src" >/dev/null
: >"$T/snap-plain"; : >"$T/snap-pooled"
i=0
while [ "$i" -lt "$N" ]; do
	i=$((i + 1))
	id="$(call POST /v1/sandboxes "{\"snapshot\":\"$snap\",\"timeout_seconds\":300}" | field id)"
	cat "$T/time" >>"$T/snap-plain"
	call DELETE "/v1/sandboxes/$id" >/dev/null
done
spool="$(call POST /v1/pools "{\"snapshot\":\"$snap\",\"size\":4}" | field id)"
check "the snapshot's pool fills" wait_ready "$spool" 4
i=0
while [ "$i" -lt "$N" ]; do
	i=$((i + 1))
	id="$(call POST /v1/sandboxes "{\"snapshot\":\"$snap\",\"timeout_seconds\":300}" | field id)"
	cat "$T/time" >>"$T/snap-pooled"
	out="$(call POST "/v1/sandboxes/$id/exec" '{"cmd":"cat /work/state && wc -c < /work/data"}')"
	case "$out" in *ready*20000000*) ;; *) bad "the snapshot's files in the sandbox handed out in round $i: $out" ;; esac
	call DELETE "/v1/sandboxes/$id" >/dev/null
	wait_ready "$spool" 4 || bad "the snapshot's pool was not refilled in round $i"
done
call DELETE "/v1/snapshots/$snap" >/dev/null
case "$(cat "$T/body")" in *in_use*"$spool"*) pass "the snapshot cannot be deleted under its pool" ;; *) bad "deleting the snapshot under its pool: $(cat "$T/body")" ;; esac

echo "== 6. the daemon restarts"
docker ps -q --no-trunc --filter label=agentbox.managed=true | sort >"$T/before"
systemctl restart agentbox
k=0
while [ "$k" -lt 100 ] && ! call GET /v1/info 2>/dev/null | grep -q version; do sleep 0.2; k=$((k + 1)); done
check "the pools are still there, full" sh -c "[ \"\$(curl -sS -H 'Authorization: Bearer $KEY' $URL/v1/pools/$pool | sed -n 's/.*\"ready\":\\([0-9]*\\).*/\\1/p')\" = 4 ] && [ \"\$(curl -sS -H 'Authorization: Bearer $KEY' $URL/v1/pools/$spool | sed -n 's/.*\"ready\":\\([0-9]*\\).*/\\1/p')\" = 4 ]"
docker ps -q --no-trunc --filter label=agentbox.managed=true | sort >"$T/after"
check "with the same eight containers as before" cmp -s "$T/before" "$T/after"
id="$(call POST /v1/sandboxes "{\"image\":\"$IMAGE\",\"timeout_seconds\":300}" | field id)"
echo "first create after the restart: $(awk '{ printf "%.1f ms", $1 * 1000 }' "$T/time")"
cid="$(docker ps -q --no-trunc --filter "label=agentbox.id=$id")"
[ -n "$cid" ] || cid="$(docker ps -q --no-trunc --filter "name=agentbox-$id")"
check "it is one of them" grep -qx "$cid" "$T/before"
call DELETE "/v1/sandboxes/$id" >/dev/null

echo "== 6b. waiting sandboxes killed behind the daemon's back"
wait_ready "$pool" 4
# The four of the image's pool: those not built on the snapshot.
docker ps --no-trunc --filter label=agentbox.managed=true --format '{{.ID}} {{.Image}}' | awk -v image="$IMAGE" '$2 == image { print $1 }' | sort >"$T/image-pool"
check "the image's pool has four containers" [ "$(wc -l <"$T/image-pool" | tr -d ' ')" = 4 ]
head -n 3 "$T/image-pool" | while read -r c; do docker kill "$c" >/dev/null; done
dead=0; ids=""
i=0
while [ "$i" -lt 4 ]; do
	i=$((i + 1))
	id="$(call POST /v1/sandboxes "{\"image\":\"$IMAGE\",\"timeout_seconds\":300}" | field id)"
	echo "create with three of four waiting sandboxes dead, request $i: $(awk '{ printf "%.1f ms", $1 * 1000 }' "$T/time")"
	out="$(call POST "/v1/sandboxes/$id/exec" '{"cmd":"echo alive"}')"
	case "$out" in *alive*) ;; *) dead=$((dead + 1)); echo "  dead: $out" ;; esac
	ids="$ids $id"
done
check "none of four requests was given a dead sandbox" [ "$dead" = 0 ]
for id in $ids; do call DELETE "/v1/sandboxes/$id" >/dev/null; done
check "the pool is full again, of sandboxes that run" wait_ready "$pool" 4
k=0
while [ "$k" -lt 100 ] && [ "$(docker ps -aq --filter label=agentbox.managed=true | wc -l | tr -d ' ')" != 8 ]; do sleep 0.1; k=$((k + 1)); done
check "and the dead containers are gone" [ "$(docker ps -aq --filter label=agentbox.managed=true | wc -l | tr -d ' ')" = 8 ]

echo "== 6c. the host's limit, and a size changed by the pool's id"
call POST /v1/pools "{\"image\":\"$IMAGE\",\"size\":61,\"memory_mb\":512}" >/dev/null
case "$(cat "$T/body")" in *limit_reached*) pass "a pool beyond what the host keeps ready is refused" ;; *) bad "a pool of 61 beside two of 4: $(cat "$T/body")" ;; esac
call PATCH "/v1/pools/$pool" '{"size":61}' >/dev/null
case "$(cat "$T/body")" in *limit_reached*) pass "and so is growing a pool beyond it" ;; *) bad "growing to 61: $(cat "$T/body")" ;; esac
check "a size given by the pool's id is taken" sh -c "curl -sS -X PATCH -H 'Authorization: Bearer $KEY' -d '{\"size\":2}' $URL/v1/pools/$pool | grep -q '\"size\":2'"
k=0
while [ "$k" -lt 300 ] && [ "$(boxes)" != 6 ]; do sleep 0.1; k=$((k + 1)); done
check "and what is too many is removed" [ "$(boxes)" = 6 ]
call PATCH /v1/pools/pool_none '{"size":2}' >/dev/null
case "$(cat "$T/body")" in *pool_not_found*) pass "a pool that does not exist is not made by resizing it" ;; *) bad "resizing no pool: $(cat "$T/body")" ;; esac
call PATCH "/v1/pools/$pool" '{"size":4}' >/dev/null
wait_ready "$pool" 4

echo "== 6d. the daemon comes back with other name servers"
docker ps -q --no-trunc --filter label=agentbox.managed=true | sort >"$T/before"
cp /etc/agentbox/agentbox.env "$T/env"
sed -i 's/^AGENTBOX_EXTRA_ARGS=\(.*\)$/AGENTBOX_EXTRA_ARGS=\1 --dns 9.9.9.9/' /etc/agentbox/agentbox.env
systemctl restart agentbox
k=0
while [ "$k" -lt 100 ] && ! call GET /v1/info 2>/dev/null | grep -q version; do sleep 0.2; k=$((k + 1)); done
id="$(call POST /v1/sandboxes "{\"image\":\"$IMAGE\",\"timeout_seconds\":300}" | field id)"
cid="$(docker ps -q --no-trunc --filter "label=agentbox.id=$id")"
check "a request right after is not given a sandbox set up with the old ones" sh -c "! grep -qx '$cid' '$T/before'"
out="$(call POST "/v1/sandboxes/$id/exec" '{"cmd":"cat /etc/resolv.conf"}')"
case "$out" in *9.9.9.9*) pass "and its name server is the new one" ;; *) bad "resolv.conf of the new sandbox: $out" ;; esac
call DELETE "/v1/sandboxes/$id" >/dev/null
check "the image's pool fills again" wait_ready "$pool" 4
check "and the snapshot's" wait_ready "$spool" 4
docker ps -q --no-trunc --filter label=agentbox.managed=true | sort >"$T/after"
check "with eight containers, none of them from before" sh -c "[ \"\$(wc -l <'$T/after' | tr -d ' ')\" = 8 ] && [ -z \"\$(comm -12 '$T/before' '$T/after')\" ]"
cp "$T/env" /etc/agentbox/agentbox.env
systemctl restart agentbox
k=0
while [ "$k" -lt 100 ] && ! call GET /v1/info 2>/dev/null | grep -q version; do sleep 0.2; k=$((k + 1)); done

echo "== 7. the pool shrinks, and the pools are deleted"
wait_ready "$pool" 4
call POST /v1/pools "{\"image\":\"$IMAGE\",\"size\":1}" >/dev/null
k=0
while [ "$k" -lt 300 ] && [ "$(boxes)" != 5 ]; do sleep 0.1; k=$((k + 1)); done
check "a pool made smaller removes what is too many" [ "$(boxes)" = 5 ]
call DELETE "/v1/pools/$pool" >/dev/null
call DELETE "/v1/pools/$spool" >/dev/null
check "nothing of agentbox runs once the pools are deleted" [ "$(boxes)" = 0 ]
call DELETE "/v1/snapshots/$snap" >/dev/null
check "and the snapshot can be deleted" sh -c "! curl -sS -H 'Authorization: Bearer $KEY' $URL/v1/snapshots | grep -q $snap"
check "no pools are left" sh -c "curl -sS -H 'Authorization: Bearer $KEY' $URL/v1/pools | grep -q '\"pools\":\\[\\]'"

echo "== timings"
stats "$T/plain" "create, no pool"
stats "$T/pooled" "create, from a pool of the image"
stats "$T/plain-exec" "first command, no pool"
stats "$T/pooled-exec" "first command, from the pool"
stats "$T/snap-plain" "create from a snapshot, no pool"
stats "$T/snap-pooled" "create from a snapshot, from its pool"
stats "$T/refill" "pool full again after a hand-out"
echo "== done, $FAILS failed"
