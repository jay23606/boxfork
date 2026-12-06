#!/bin/sh
# Proves what a reset does when the engine does not remove the old
# container: it stops the container's processes before it answers, and when
# the engine does not stop them either, it says so. The daemon runs through
# faultproxy (scripts/proof/faultproxy) for the time of the script, which
# refuses the removal and the kill of the containers it is told. Needs root,
# on a test machine: it changes the daemon's settings and restarts it, and
# puts them back at the end.
#
#   CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o faultproxy ./scripts/proof/faultproxy
#   PROXY=./faultproxy sh reset-faults.sh
set -u
U="${URL:-http://127.0.0.1:7070}"
KEY="${KEY:-$(cat /var/lib/boxfork/api-key)}"
PROXY="${PROXY:?give the faultproxy program as PROXY}"
T="$(mktemp -d)"
FAILS=0
pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS + 1)); }
check() { what="$1"; shift; if "$@" >/dev/null 2>&1; then pass "$what"; else bad "$what"; fi; }
call() {
	if [ -n "${3:-}" ]; then
		curl -sS -o "$T/body" -w '%{http_code}\n' -X "$1" -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -d "$3" "$U$2" >"$T/status"
	else
		curl -sS -o "$T/body" -w '%{http_code}\n' -X "$1" -H "Authorization: Bearer $KEY" "$U$2" >"$T/status"
	fi
	cat "$T/body"
}
code() { cat "$T/status"; }
field() { sed -n "s/.*\"$1\":\"\\([^\"]*\\)\".*/\\1/p" | head -n 1; }
run() { call POST "/v1/sandboxes/$1/exec" "{\"cmd\":\"$2\"}" | field stdout | sed 's/\\n$//'; }
cid() { awk -v id="\"id\": \"$1\"" 'index($0, id) { f = 1 } f && /"container_id"/ { gsub(/[",]/, "", $2); print $2; exit }' /var/lib/boxfork/state.json; }
running() { [ "$(docker inspect -f '{{.State.Running}}' "$1" 2>/dev/null)" = true ]; }
exists() { [ -n "$(docker ps -aq --no-trunc --filter "id=$1")" ]; }
up() { k=0; while [ "$k" -lt 150 ] && ! call GET /v1/info 2>/dev/null | grep -q version; do sleep 0.2; k=$((k + 1)); done; }

mkdir -p /run/faulty; : >/run/faulty/remove; : >/run/faulty/kill
"$PROXY" >"$T/faultproxy.log" 2>&1 &
proxy=$!
sleep 0.5
cp /etc/boxfork/boxfork.env "$T/env"
sed -i 's|^BOXFORK_EXTRA_ARGS=.*|BOXFORK_EXTRA_ARGS=--docker-host unix:///run/faultydocker.sock|' /etc/boxfork/boxfork.env
systemctl restart boxfork; up
echo "== $(call GET /v1/info | sed -n 's/.*"version":"\([^"]*\)".*/version \1/p'), through faultproxy"

call POST /v1/volumes '{"name":"faultproof"}' >/dev/null
sb="$(call POST /v1/sandboxes '{"image":"ubuntu:24.04","timeout_seconds":900,"volumes":[{"name":"faultproof","path":"/data"}]}' | field id)"
snap="$(call POST "/v1/sandboxes/$sb/snapshot" '{}' | field id)"
writer="(while true; do echo x >> /data/tick; sleep 0.1; done > /dev/null 2>&1 &)"

echo "== 1. the engine does not remove the old container: its processes stop before the answer"
run "$sb" "$writer" >/dev/null
sleep 1
c1="$(cid "$sb")"
echo "$c1" >/run/faulty/remove
since="$(date +%s)"
call POST "/v1/sandboxes/$sb/reset" "{\"snapshot\":\"$snap\"}" >/dev/null
check "the reset answers 200" [ "$(code)" = 200 ]
check "the old container is still there" exists "$c1"
check "and it does not run" sh -c "! [ \"\$(docker inspect -f '{{.State.Running}}' $c1)\" = true ]"
a="$(run "$sb" "wc -c < /data/tick")"; sleep 1; b="$(run "$sb" "wc -c < /data/tick")"
check "the file its process wrote in the volume stops growing ($a, then $b bytes)" [ -n "$a" -a "$a" != 0 -a "$a" = "$b" ]
check "the daemon logs that it stopped the processes" sh -c "journalctl -u boxfork --since @$since | grep -q 'its processes are stopped'"

echo "== 2. the engine neither removes nor kills the old container: the reset says so"
run "$sb" "$writer" >/dev/null
sleep 1
c2="$(cid "$sb")"
echo "$c2" >/run/faulty/remove; echo "$c2" >/run/faulty/kill
call POST "/v1/sandboxes/$sb/reset" "{\"snapshot\":\"$snap\"}" >/dev/null
check "the reset answers 500 ($(code))" [ "$(code)" = 500 ]
case "$(cat "$T/body")" in *"may still run"*) pass "the message says that processes of the old container may still run" ;; *) bad "message: $(cat "$T/body")" ;; esac
check "the old container still runs" running "$c2"
c3="$(cid "$sb")"
check "the sandbox is in a new container" [ -n "$c3" -a "$c3" != "$c2" ]
check "which runs commands" [ "$(run "$sb" "echo up")" = up ]

echo "== 3. the engine recovers: the daemon removes both old containers"
: >/run/faulty/remove; : >/run/faulty/kill
k=0
while [ "$k" -lt 60 ] && { exists "$c1" || exists "$c2"; }; do sleep 1; k=$((k + 1)); done
check "the first old container is gone after ${k} s" sh -c "! docker ps -aq --no-trunc --filter id=$c1 | grep -q ."
check "the second old container is gone" sh -c "! docker ps -aq --no-trunc --filter id=$c2 | grep -q ."
check "the sandbox's container is the only one of boxfork" [ "$(docker ps -aq --no-trunc --filter label=boxfork.managed=true)" = "$(cid "$sb")" ]

call DELETE "/v1/sandboxes/$sb" >/dev/null
call DELETE "/v1/snapshots/$snap" >/dev/null
call DELETE /v1/volumes/faultproof >/dev/null
cp "$T/env" /etc/boxfork/boxfork.env
systemctl restart boxfork; up
kill "$proxy"
check "the daemon runs again on the Docker socket" sh -c "! grep -q faultydocker /etc/boxfork/boxfork.env"
check "nothing of boxfork runs at the end" [ "$(docker ps -aq --filter label=boxfork.managed=true | wc -l)" = 0 ]
echo "== done, $FAILS failed"
[ "$FAILS" = 0 ]
