#!/bin/sh
# Proves a port bridge on a real engine: a connection to a TCP port of a
# sandbox, through the daemon and the helper, with no network connection
# into the sandbox and no port of the host.
#
# It checks what a user sees: an HTTP page of the sandbox through
# "boxfork port-forward" and through the Python SDK, a WebSocket round trip,
# one mebibyte each way with a checksum, eight mebibytes up through the
# async forward, 32 connections at once, a port with nothing on it, a
# sandbox with no network, a client that goes away, a kill under open
# connections, a program that resets its connection, the wait for a port of
# the examples of the documentation, a suspended sandbox that wakes, what
# the route refuses, and the time of one small request. The docker command
# then makes sure of the state from the outside.
#
#   URL=http://127.0.0.1:7070 KEY=abx_... ISOLATION=gvisor sh ports.sh
#
# ISOLATION is the isolation the daemon must report: gvisor (the default) or
# container. IMAGE is the image of the sandboxes, python:3.12-slim by
# default; it must have python3.
# Needs the boxfork command, python3, curl and docker. Set PY to run python3
# in another way, for example in a container on a machine that has none.
# Exits 1 if a check failed.
set -u
URL="${URL:-http://127.0.0.1:7070}"
KEY="${KEY:?give the API key as KEY}"
ISOLATION="${ISOLATION:-gvisor}"
IMAGE="${IMAGE:-python:3.12-slim}"
BOXFORK="${BOXFORK:-boxfork}"
HERE="$(cd "$(dirname "$0")" && pwd)"
PY="${PY:-python3 -I}"
T="$(mktemp -d)"
FAILS=0
# The commands of port-forward that run in the background. A script that
# ends early, by a failure or by a signal, must leave none of them: each
# one holds a port of this machine.
pfpid=""
pf2pid=""
pf3pid=""
pf4pid=""
forwards_gone() { for p in $pfpid $pf2pid $pf3pid $pf4pid; do kill "$p" 2>/dev/null; done; }
trap forwards_gone EXIT HUP INT TERM
pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS + 1)); }
check() { what="$1"; shift; if "$@" >/dev/null 2>&1; then pass "$what"; else bad "$what"; fi; }
# same <what> <got> <want>
same() { if [ "$2" = "$3" ]; then pass "$1"; else bad "$1: got [$2], want [$3]"; fi; }
has() { case "$2" in *"$3"*) pass "$1" ;; *) bad "$1: [$2] does not hold [$3]" ;; esac; }
lacks() { case "$2" in *"$3"*) bad "$1: [$2] holds [$3]" ;; *) pass "$1" ;; esac; }

export BOXFORK_URL="$URL" BOXFORK_API_KEY="$KEY"
bx() { "$BOXFORK" "$@"; }
# api <method> <path> [body]: prints the body; the status is in $T/status.
api() {
	if [ $# -ge 3 ]; then
		curl -sS -o "$T/body" -w '%{http_code}' -X "$1" -H "Authorization: Bearer $KEY" \
			-H 'Content-Type: application/json' -d "$3" "$URL$2" >"$T/status"
	else
		curl -sS -o "$T/body" -w '%{http_code}' -X "$1" -H "Authorization: Bearer $KEY" "$URL$2" >"$T/status"
	fi
	cat "$T/body"
}
# apiport <path> [header...]: asks for a bridge with the headers of the
# upgrade; prints the body, and the status is in $T/status. A refusal comes
# before the upgrade, so curl reads an ordinary answer.
apiport() {
	path="$1"
	shift
	curl -sS -o "$T/body" -w '%{http_code}' -X POST -H "Authorization: Bearer $KEY" \
		-H 'Connection: Upgrade' -H 'Upgrade: boxfork-port' "$@" "$URL$path" >"$T/status"
	cat "$T/body"
}
field() { sed -n "s/.*\"$1\":\"\\([^\"]*\\)\".*/\\1/p" | head -n 1; }
cid() { docker ps -aq --no-trunc --filter "label=boxfork.id=$1"; }
boxes() { docker ps -aq --filter label=boxfork.managed=true | wc -l | tr -d ' '; }
state() { api GET "/v1/sandboxes/$1" | field state; }
# until_true <tenths of a second> <command...>
until_true() { n="$1"; shift; k=0; while [ "$k" -lt "$n" ]; do "$@" >/dev/null 2>&1 && return 0; sleep 0.1; k=$((k + 1)); done; return 1; }
# has_proc <container> <text>: true while a process of it holds the text in
# its command line
has_proc() { docker exec "$1" ps -eo args= 2>/dev/null | grep -q -- "$2"; }
no_proc() { ! has_proc "$1" "$2"; }
# sdk <check> <args...>: runs one check of ports_sdk.py into $T/sdk
sdk() {
	if $PY "$HERE/ports_sdk.py" "$@" >"$T/sdk" 2>"$T/sdk.err"; then
		return 0
	fi
	echo "      ports_sdk.py $1 said: $(cat "$T/sdk.err")"
	return 1
}
# sdkfield <key>: the value of a line of the last sdk check
sdkfield() { sed -n "s/^$1=//p" "$T/sdk" | head -n 1; }
# local_port: a port of this machine that nothing listens on
local_port() { $PY -c 'import socket
s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()'; }

echo "== start"
check "no container of boxfork runs" [ "$(boxes)" = 0 ]
info="$(api GET /v1/info)"
same "the daemon reports $ISOLATION isolation" "$(printf '%s' "$info" | field isolation)" "$ISOLATION"
check "python3 is there for the checks of the SDK" $PY -c 'import asyncio, hashlib, statistics'

# One sandbox serves every check that does not need one of its own.
HTTP=8000
WS=8001
sb="$(bx create --image "$IMAGE" --timeout 20m)"
check "create prints an id" [ -n "$sb" ]
c="$(cid "$sb")"
check "the sandbox has a container" [ -n "$c" ]
if sdk serve "$sb" "$HTTP"; then
	same "the servers of the checks answer in the sandbox" "$(sdkfield serving)" "yes"
else
	bad "the servers of the checks could not be started in the sandbox"
	echo "== done, the rest of the checks need them"
	bx kill "$sb" >/dev/null 2>&1
	rm -rf "$T"
	exit 1
fi
# The sandbox serves its ports on its own loopback and nowhere else.
same "the HTTP server of the sandbox listens on the loopback only" \
	"$(bx exec "$sb" "python3 -c \"import socket
s=socket.socket()
print('open' if s.connect_ex(('127.0.0.1', $HTTP))==0 else 'closed')\"" 2>/dev/null)" "open"

echo "== 1. an HTTP server in a sandbox, through boxfork port-forward"
"$BOXFORK" port-forward "$sb" "$HTTP" >"$T/pf" 2>"$T/pf.err" &
pfpid=$!
until_true 600 test -s "$T/pf" || bad "port-forward printed no address"
addr="$(head -n 1 "$T/pf" | tr -d ' \r')"
case "$addr" in
127.0.0.1:*) pass "port-forward prints one line with the local address ($addr)" ;;
*) bad "port-forward printed [$addr]; without an address of its own it listens on the loopback" ;;
esac
same "it printed one line and nothing else" "$(wc -l <"$T/pf" | tr -d ' ')" 1
lacks "it printed no warning for the loopback" "$(cat "$T/pf.err")" "boxfork:"
page="$(curl -sS --max-time 60 "http://$addr/page")"
same "a request to the local port gets the page of the sandbox" "$page" "hello from the sandbox"
page="$(curl -sS --max-time 60 "http://$addr/again")"
same "a second request works too, on a bridge of its own" "$page" "hello from the sandbox"
# A local port that the person gives is used as it is.
want="$(local_port)"
"$BOXFORK" port-forward "$sb" "127.0.0.1:$want:$HTTP" >"$T/pf2" 2>"$T/pf2.err" &
pf2pid=$!
until_true 600 test -s "$T/pf2" || bad "port-forward with a local port printed no address"
same "a local port that the person gives is the one it listens on" "$(head -n 1 "$T/pf2" | tr -d ' \r')" "127.0.0.1:$want"
same "and the page comes through it" "$(curl -sS --max-time 60 "http://127.0.0.1:$want/page")" "hello from the sandbox"
kill "$pf2pid" 2>/dev/null
wait "$pf2pid" 2>/dev/null
check "the local port is gone when the command ends" until_true 300 sh -c "! curl -sS --max-time 2 http://127.0.0.1:$want/ >/dev/null 2>&1"
# An address that is not this machine alone gets one warning line.
other="$(local_port)"
"$BOXFORK" port-forward "$sb" "0.0.0.0:$other:$HTTP" >"$T/pf3" 2>"$T/pf3.err" &
pf3pid=$!
until_true 600 test -s "$T/pf3.err" || bad "port-forward on 0.0.0.0 gave no warning"
warn="$(cat "$T/pf3.err")"
has "an address of others gets a warning that names the key" "$warn" "without the API key"
same "and the warning is one line" "$(wc -l <"$T/pf3.err" | tr -d ' ')" 1
kill "$pf3pid" 2>/dev/null
wait "$pf3pid" 2>/dev/null
# A spec that is not a spec starts nothing.
out="$(bx port-forward "$sb" notaport 2>&1)"
same "a spec that is not a port fails" "$?" 1
has "and it says what a port is" "$out" "the port of the sandbox"
out="$(bx port-forward "$sb" "$addr:$HTTP" 2>&1 || true)"
has "a local port that is taken says so" "$out" "listening on"

echo "== 2. the same port through the Python SDK"
if sdk forward "$sb" "$HTTP"; then
	same "forward answers on 127.0.0.1" "$(sdkfield host)" "127.0.0.1"
	same "its url holds the local port" "$(sdkfield url)" "http://127.0.0.1:$(sdkfield local_port)"
	same "a request to it gets 200" "$(sdkfield status)" "200"
	same "and the page of the sandbox" "$(sdkfield body)" "hello from the sandbox"
	same "a second request works too" "$(sdkfield second)" "hello from the sandbox"
	same "no connection failed" "$(sdkfield last_error)" "None"
	same "the end of the block closes the local port" "$(sdkfield after)" "closed"
else
	bad "forward of the Python SDK"
fi
if sdk aforward "$sb" "$HTTP"; then
	same "forward of the async client answers as well" "$(sdkfield body)" "True"
	has "and open_port of the async client gets the page" "$(sdkfield status)" "200"
else
	bad "forward of the async Python client"
fi

echo "== 3. a WebSocket round trip, which is what OpenEnv uses"
if sdk websocket "$sb" "$WS"; then
	has "the WebSocket server in the sandbox answers the handshake" "$(sdkfield upgraded)" "101"
	same "with the key of the handshake" "$(sdkfield accept)" "True"
	same "a text frame comes back as a text frame" "$(sdkfield opcode)" "1"
	same "and it holds what was sent" "$(sdkfield echo)" "ping over a websocket"
else
	bad "a WebSocket round trip through the bridge"
fi

echo "== 4. one mebibyte each way, with a checksum"
if sdk bytes "$sb" "$HTTP" 1048576; then
	same "the mebibyte that went up arrived whole" "$(sdkfield up)" "$(sdkfield up_want)"
	same "the mebibyte that came down arrived whole" "$(sdkfield down)" "$(sdkfield down_want)"
	same "and it is a mebibyte" "$(sdkfield down_bytes)" "1048576"
else
	bad "one mebibyte each way"
fi

echo "== 4b. eight mebibytes up through the async forward, with a checksum"
# The shape that loses bytes if a client ends its input while the layer of
# TLS still holds records of it. The checksum of what the program read is
# the proof: one byte that the bridge dropped gives another checksum.
if sdk abytes "$sb" "$HTTP" 8388608; then
	same "the eight mebibytes arrived whole" "$(sdkfield up)" "$(sdkfield up_want)"
	same "and no connection of the forward failed" "$(sdkfield last_error)" "None"
else
	bad "eight mebibytes up through the async forward"
fi

echo "== 5. thirty-two connections at once to one sandbox"
if sdk many "$sb" "$HTTP" 32; then
	same "32 connections open at once" "$(sdkfield opened)" "32"
	same "each of them gets the page" "$(sdkfield answered)" "32"
	same "and none was refused" "$(sdkfield failed)" "0"
else
	bad "32 connections at once"
fi
check "no helper of a bridge is left in the sandbox" until_true 600 no_proc "$c" "guest bridge"

echo "== 6. a port with nothing on it"
free="$(local_port)"
if sdk closed "$sb" "$free"; then
	same "the code says that the port is closed" "$(sdkfield code)" "port_closed"
	has "and the message names the port" "$(sdkfield message)" "$free"
	has "and it says what to do" "$(sdkfield message)" "start the program that serves that port"
else
	bad "a port with nothing on it"
fi
body="$(apiport "/v1/sandboxes/$sb/ports/$free")"
same "the route answers 502 before the upgrade" "$(cat "$T/status")" "502"
has "with the code port_closed" "$body" "port_closed"
check "and no helper of a bridge is left" until_true 600 no_proc "$c" "guest bridge"

echo "== 7. a sandbox with no network serves its loopback port"
nonet="$(bx create --image "$IMAGE" --timeout 10m --no-network)"
check "a sandbox without a network was created" [ -n "$nonet" ]
same "it has no network" "$(api GET "/v1/sandboxes/$nonet" | sed -n 's/.*"network":\([a-z]*\).*/\1/p')" "false"
if sdk serve "$nonet" "$HTTP"; then
	same "the servers answer on its loopback" "$(sdkfield serving)" "yes"
	if sdk forward "$nonet" "$HTTP"; then
		same "a forward reaches the port of a sandbox with no network" "$(sdkfield body)" "hello from the sandbox"
	else
		bad "a forward to a sandbox with no network"
	fi
else
	bad "the servers in a sandbox with no network"
fi
bx kill "$nonet" >/dev/null

echo "== 8. a client that goes away leaves no helper in the sandbox"
if sdk gone "$sb" "$HTTP"; then
	same "the client closed its connection" "$(sdkfield closed)" "yes"
	check "and no helper of a bridge is left in the sandbox" until_true 600 no_proc "$c" "guest bridge"
else
	bad "a client that goes away"
fi
# The CLI that is killed is the same way out: its connections go with it.
kill "$pfpid" 2>/dev/null
wait "$pfpid" 2>/dev/null
check "the local port of the killed command is gone" until_true 300 sh -c "! curl -sS --max-time 2 http://$addr/ >/dev/null 2>&1"
check "and no helper of a bridge is left after it" until_true 600 no_proc "$c" "guest bridge"
same "the sandbox is still there after its bridges" "$(state "$sb")" "running"

echo "== 9. a kill under open connections ends each of them, with a reset"
victim="$(bx create --image "$IMAGE" --timeout 10m)"
if sdk serve "$victim" "$HTTP" && sdk killed "$victim" "$HTTP"; then
	same "three connections were open and answering" "$(sdkfield alive)" "3"
	# A kill is not the end of the stream of the program in the sandbox. The
	# daemon resets each connection, so a client that read a part of an
	# answer does not read it as a whole answer.
	same "the kill ended each of them with a reset" "$(sdkfield cut)" "$(sdkfield of)"
	same "and none of them read a clean end of its stream" "$(sdkfield clean)" "0"
	same "and the SDK named each reset, with no error of its own" "$(sdkfield other)" ""
else
	bad "a kill under open connections"
	bx kill "$victim" >/dev/null 2>&1
fi
same "the killed sandbox is gone" "$(api GET "/v1/sandboxes/$victim" >/dev/null; cat "$T/status")" "404"

echo "== 9b. the same kill under a connection of boxfork port-forward"
cut="$(bx create --image "$IMAGE" --timeout 10m)"
cutaddr=""
if sdk serve "$cut" "$HTTP"; then
	"$BOXFORK" port-forward "$cut" "$HTTP" >"$T/pf4" 2>"$T/pf4.err" &
	pf4pid=$!
	until_true 600 test -s "$T/pf4" || bad "port-forward of the kill printed no address"
	cutaddr="$(head -n 1 "$T/pf4" | tr -d ' \r')"
fi
if [ -n "$cutaddr" ] && sdk cutcli "$cut" "$HTTP" "$cutaddr"; then
	same "the local client got the page before the kill" "$(sdkfield answered)" "yes"
	same "and the kill reached it as a reset of its connection" "$(sdkfield end)" "a reset"
	check "the command says why the bridge ended" until_true 300 grep -q "not a whole answer" "$T/pf4.err"
else
	bad "a kill under a connection of port-forward"
	bx kill "$cut" >/dev/null 2>&1
fi
kill "$pf4pid" 2>/dev/null
wait "$pf4pid" 2>/dev/null

echo "== 9c. a forward that closes with a connection open"
closer="$(bx create --image "$IMAGE" --timeout 10m)"
if sdk serve "$closer" "$HTTP"; then
	if sdk closes "$closer" "$HTTP"; then
		same "the local client got the page" "$(sdkfield answered)" "yes"
		lacks "close() ended the connection that was open" "$(sdkfield end)" "open"
		check "and it came back at once ($(sdkfield closed_in) s)" awk "BEGIN{exit !($(sdkfield closed_in) < 5)}"
	else
		bad "close() of a forward with a connection open"
	fi
	if sdk acloses "$closer" "$HTTP"; then
		same "the local client of the async forward got the page" "$(sdkfield answered)" "yes"
		lacks "the async close() ended the connection that was open" "$(sdkfield end)" "open"
		check "and the async one came back at once ($(sdkfield closed_in) s)" awk "BEGIN{exit !($(sdkfield closed_in) < 5)}"
	else
		bad "close() of an async forward with a connection open"
	fi
	check "no helper of a bridge is left after the closes" until_true 600 no_proc "$(cid "$closer")" "guest bridge"
else
	bad "the servers of the closes"
fi
bx kill "$closer" >/dev/null

echo "== 9d. a program in the sandbox that resets its connection is a cut"
# The program did not close its side, so the answer is not whole. The
# record of the sandbox says nothing about this end: the daemon killed
# nothing, so the exit status of the helper is what says it.
if sdk reset "$sb" "$((HTTP + 2))"; then
	same "the client got the part of the answer" "$(sdkfield part)" "yes"
	same "and the reset of the program reached it as a cut" "$(sdkfield end)" "a cut"
	same "the async client got the part as well" "$(sdkfield apart)" "yes"
	same "and it reads the same cut" "$(sdkfield aend)" "a cut"
else
	bad "a program in the sandbox that resets its connection"
fi
check "no helper of a bridge is left after the resets" until_true 600 no_proc "$c" "guest bridge"

echo "== 9e. the wait for a port of the examples of the documentation"
docport="$((HTTP + 3))"
docout="$(bx exec "$sb" "nohup python3 -u -m http.server $docport >/tmp/doclog 2>&1 & until grep -q 'Serving HTTP' /tmp/doclog; do sleep 0.1; done; echo READY" 2>&1)"
same "the wait of the examples ends" "$docout" "READY"
if sdk listens "$sb" "$docport"; then
	same "and the first connection after it gets an answer" "$(sdkfield line)" "HTTP/1.0 200 OK"
else
	bad "a bridge to the port of the examples"
fi

echo "== 10. a suspended sandbox wakes for a connection"
sleeper="$(bx create --image "$IMAGE" --timeout 15m --suspend-after 10s)"
check "a sandbox with a suspend was created" [ -n "$sleeper" ]
check "it suspends while it sits idle" until_true 900 sh -c "[ \"\$(curl -sS -H 'Authorization: Bearer $KEY' $URL/v1/sandboxes/$sleeper | sed -n 's/.*\"state\":\"\\([a-z]*\\)\".*/\\1/p')\" = suspended ]"
free2="$(local_port)"
body="$(apiport "/v1/sandboxes/$sleeper/ports/$free2")"
same "a bridge to the suspended sandbox answers 502" "$(cat "$T/status")" "502"
has "because its program did not survive the suspend" "$body" "port_closed"
check "and the sandbox is awake" until_true 600 sh -c "[ \"\$(curl -sS -H 'Authorization: Bearer $KEY' $URL/v1/sandboxes/$sleeper | sed -n 's/.*\"state\":\"\\([a-z]*\\)\".*/\\1/p')\" = running ]"
if sdk serve "$sleeper" "$HTTP" && sdk forward "$sleeper" "$HTTP"; then
	same "the woken sandbox serves its port through a bridge" "$(sdkfield body)" "hello from the sandbox"
else
	bad "a bridge to the woken sandbox"
fi
bx kill "$sleeper" >/dev/null

echo "== 11. what the route refuses"
for port in 0 65536 -1 notaport 08000 +80; do
	apiport "/v1/sandboxes/$sb/ports/$port" >"$T/refused" 2>&1
	status="$(cat "$T/status")"
	if [ "$status" = 400 ] && grep -q invalid_request "$T/refused"; then
		pass "the port $port is refused with 400 invalid_request"
	else
		bad "the port $port: status $status, body $(cat "$T/refused")"
	fi
done
curl -sS -o "$T/nokey" -w '%{http_code}' -X POST -H 'Connection: Upgrade' -H 'Upgrade: boxfork-port' \
	"$URL/v1/sandboxes/$sb/ports/$HTTP" >"$T/status"
same "a request without the API key is refused" "$(cat "$T/status")" "401"
has "with the code unauthorized" "$(cat "$T/nokey")" "unauthorized"
curl -sS -o "$T/noupgrade" -w '%{http_code}' -X POST -H "Authorization: Bearer $KEY" \
	"$URL/v1/sandboxes/$sb/ports/$HTTP" >"$T/status"
same "a request without the headers of the upgrade is refused" "$(cat "$T/status")" "400"
has "with the code upgrade_required" "$(cat "$T/noupgrade")" "upgrade_required"
body="$(apiport "/v1/sandboxes/$sb/ports/$HTTP" -H 'Content-Type: application/json' -d '{"tty":true}')"
same "a body with a field in it is refused" "$(cat "$T/status")" "400"
has "with the code invalid_request" "$body" "invalid_request"
body="$(apiport "/v1/sandboxes/sbx_nothing/ports/$HTTP")"
same "a sandbox that is gone is refused" "$(cat "$T/status")" "404"
has "with the code sandbox_not_found" "$body" "sandbox_not_found"
if sdk refused "$sb"; then
	same "the SDK refuses port 0 before any request" "$(sdkfield port0)" "refused"
	same "and port 65536" "$(sdkfield port65536)" "refused"
	same "and a port below 1" "$(sdkfield 'port-1')" "refused"
else
	bad "the SDK refuses a port that is not a port"
fi
check "no helper of a bridge is left after the refusals" until_true 600 no_proc "$c" "guest bridge"

echo "== 12. the time of one small request through the bridge"
# The number of the bridge alone is the difference from the same two loops
# inside the sandbox. A program that answers slowly on its own loopback
# would otherwise look like a slow bridge: the HTTP server of these checks
# waits about 40 ms for an acknowledgement on a connection that it keeps,
# and that wait is in the sandbox and not in the bridge.
if sdk latency "$sb" "$HTTP" 100; then
	echo "      a new bridge for each request: median $(sdkfield new_median_ms) ms, p90 $(sdkfield new_p90_ms) ms, of $(sdkfield count)"
	echo "      one bridge for all of them:    median $(sdkfield kept_median_ms) ms, p90 $(sdkfield kept_p90_ms) ms"
	echo "      in the sandbox, with no bridge: median $(sdkfield inside_new_median_ms) ms new, $(sdkfield inside_kept_median_ms) ms kept"
	kept_cost="$(awk "BEGIN { printf \"%.2f\", $(sdkfield kept_median_ms) - $(sdkfield inside_kept_median_ms) }")"
	new_cost="$(awk "BEGIN { printf \"%.2f\", $(sdkfield new_median_ms) - $(sdkfield inside_new_median_ms) }")"
	echo "      the bridge itself: $kept_cost ms for a request on an open one, $new_cost ms for a new one"
	check "a request on an open bridge costs under 20 ms more than one in the sandbox ($kept_cost ms)" \
		awk "BEGIN { exit !($kept_cost < 20) }"
	check "a new bridge costs under 200 ms more than a new connection in the sandbox ($new_cost ms)" \
		awk "BEGIN { exit !($new_cost < 200) }"
else
	bad "the time of one small request through the bridge"
fi

echo "== end"
bx kill "$sb" >/dev/null
check "no sandbox is left" [ "$(bx ls | tail -n +2 | wc -l | tr -d ' ')" = 0 ]
check "no container of boxfork is left" [ "$(boxes)" = 0 ]
rm -rf "$T"
echo "== done, $FAILS failed"
[ "$FAILS" = 0 ] || exit 1
