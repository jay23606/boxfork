#!/bin/sh
# Proves an interactive terminal in a sandbox, on a real engine, through the
# boxfork CLI: a session through a pipe, a session on a real
# pseudo-terminal (scripts/proof/shell_pty.py), the size of the terminal and
# a change of it, Ctrl-C, the settings of the client's own terminal, the
# exit status, a sandbox that is killed under a session, a suspended sandbox
# that wakes for one, and more than one session of one sandbox. Each check
# reads what a user sees. The docker command then makes sure of the state
# from the outside.
#
#   URL=http://127.0.0.1:7070 KEY=abx_... ISOLATION=gvisor sh shell.sh
#
# ISOLATION is the isolation the daemon must report: gvisor (the default) or
# container. Under gVisor the kernel in the sandbox must be gVisor's own.
# Needs the boxfork command, python3, curl and docker. Set PY to run python3
# in another way, for example in a container on a machine that has none.
# Exits 1 if a check failed.
set -u
URL="${URL:-http://127.0.0.1:7070}"
KEY="${KEY:?give the API key as KEY}"
ISOLATION="${ISOLATION:-gvisor}"
BOXFORK="${BOXFORK:-boxfork}"
HERE="$(cd "$(dirname "$0")" && pwd)"
PY="${PY:-python3 -I}"
T="$(mktemp -d)"
FAILS=0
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
# pty <check> <sandbox>: runs one check of shell_pty.py into $T/pty
pty() {
	if $PY "$HERE/shell_pty.py" "$1" "$2" >"$T/pty" 2>"$T/pty.err"; then
		return 0
	fi
	echo "      shell_pty.py $1 said: $(cat "$T/pty.err")"
	return 1
}
# ptyfield <key>: the value of a line of the last pty check
ptyfield() { sed -n "s/^$1=//p" "$T/pty" | head -n 1; }

echo "== start"
check "no container of boxfork runs" [ "$(boxes)" = 0 ]
info="$(api GET /v1/info)"
same "the daemon reports $ISOLATION isolation" "$(printf '%s' "$info" | field isolation)" "$ISOLATION"
check "python3 can drive a pseudo-terminal" $PY -c 'import pty, termios, fcntl'

echo "== 1. a session through a pipe"
sb="$(bx create --timeout 15m)"
check "create prints an id" [ -n "$sb" ]
out="$(printf 'printf "OUT:%%s\\n" hello\nexit 7\n' | bx shell "$sb" 2>"$T/err")"
status=$?
same "the status of boxfork is the status of the program" "$status" 7
has "the output of the session reaches the client" "$out" "OUT:hello"
lacks "nothing is printed on standard error" "$(cat "$T/err")" "boxfork:"
# A terminal is given to the program even when the client has none.
out="$(printf 'printf "TTY:%%s\\n" "$(tty)"\nexit 0\n' | bx shell "$sb")"
has "the program in the sandbox has a terminal" "$out" "TTY:/dev/pts/"
same "a session that ends by itself exits 0" "$(printf 'exit 0\n' | bx shell "$sb" >/dev/null; echo $?)" 0
same "input that reaches its end ends the shell" "$(printf '' | bx shell "$sb" >/dev/null; echo $?)" 0
# A command of its own, after the two dashes.
out="$(printf 'ignored\n' | bx shell "$sb" -- /bin/echo own-command)"
has "a command of its own runs in the place of the shell" "$out" "own-command"
same "the sandbox is still there after its sessions" "$(state "$sb")" "running"

echo "== 2. a session on a real pseudo-terminal"
if pty size "$sb"; then
	has "tty in the sandbox names a terminal" "$(ptyfield tty)" "/dev/pts/"
	same "the program sees its input as a terminal" "$(ptyfield isatty)" "yes"
	same "stty size is the size the client asked for" "$(ptyfield size)" "40 100"
	has "TERM is set in the session" "$(ptyfield term)" "xterm"
	same "the client exits 0 when the shell exits 0" "$(ptyfield status)" "0"
	if [ "$ISOLATION" = gvisor ]; then
		has "the kernel in the session is gVisor's" "$(ptyfield kernel)" "gvisor"
		check "the engine runs the container with gVisor" \
			sh -c "[ \"\$(docker inspect -f '{{.HostConfig.Runtime}}' \"$(cid "$sb")\")\" = runsc ]"
	fi
else
	bad "a session on a pseudo-terminal could not be opened"
fi

echo "== 3. the size of the terminal changes"
if pty resize "$sb"; then
	same "the session starts at the size of the client's terminal" "$(ptyfield before)" "30 90"
	same "the sandbox has the new size after the terminal changed" "$(ptyfield after)" "45 120"
	same "the client exits 0 after a resize" "$(ptyfield status)" "0"
else
	bad "the size of the terminal could not be changed"
fi
if pty winch "$sb"; then
	same "the program in the sandbox gets SIGWINCH with the new size" "$(ptyfield winch)" "41 111"
else
	bad "SIGWINCH did not reach the program in the sandbox"
fi

echo "== 4. Ctrl-C"
if pty interrupt "$sb"; then
	same "the client is still running after Ctrl-C" "$(ptyfield client_running)" "yes"
	check "the program in the sandbox ended within seconds ($(ptyfield back_in_seconds)s, and it was told to sleep 600)" \
		awk "BEGIN { exit !($(ptyfield back_in_seconds) < 10) }"
	has "the session still carries what is typed" "$(ptyfield alive)" "alive"
	same "the client exits 0 when the shell is then told to exit 0" "$(ptyfield status)" "0"
else
	bad "Ctrl-C could not be sent"
fi

echo "== 5. the client's own terminal"
if pty restore "$sb"; then
	same "the client's terminal is in raw mode while the session is open" "$(ptyfield raw_during)" "yes"
	same "the settings of the client's terminal are back after it ends" "$(ptyfield restored)" "yes"
else
	bad "the settings of the client's terminal could not be read"
fi
if pty exitcode "$sb"; then
	same "the status of the client is the status of the program" "$(ptyfield status)" "42"
else
	bad "the exit status could not be read"
fi

echo "== 6. more than one session of one sandbox"
printf 'printf "ONE:%%s\\n" one\nsleep 5\nexit 0\n' | bx shell "$sb" >"$T/one" 2>&1 &
one=$!
printf 'printf "TWO:%%s\\n" two\nsleep 5\nexit 0\n' | bx shell "$sb" >"$T/two" 2>&1 &
two=$!
wait "$one"; one_status=$?
wait "$two"; two_status=$?
same "the first of two sessions at once exits 0" "$one_status" 0
same "the second of two sessions at once exits 0" "$two_status" 0
has "the first session got its own output" "$(cat "$T/one")" "ONE:one"
has "the second session got its own output" "$(cat "$T/two")" "TWO:two"

echo "== 7. an open session keeps its sandbox, and the timeout still ends it"
# A sandbox that would be suspended after 10 seconds of idleness.
idle="$(bx create --timeout 15m --suspend-after 10s)"
printf 'printf "IDLE:%%s\\n" open\nsleep 25\nexit 0\n' | bx shell "$idle" >"$T/idle" 2>&1 &
idlepid=$!
until_true 150 sh -c "grep -q IDLE:open '$T/idle'" || bad "the session of the idle sandbox did not start"
sleep 15
same "a sandbox with an open session is not suspended while it sits idle" "$(state "$idle")" "running"
wait "$idlepid"
same "that session exits 0" "$?" 0
until_true 300 sh -c "[ \"\$(curl -sS -H 'Authorization: Bearer $KEY' '$URL/v1/sandboxes/$idle' | sed -n 's/.*\"state\":\"\\([^\"]*\\)\".*/\\1/p')\" = suspended ]" \
	&& pass "the sandbox is suspended once no session is open" \
	|| bad "the sandbox was not suspended after its session ended (state $(state "$idle"))"

echo "== 8. a suspended sandbox wakes for a session"
out="$(printf 'printf "WOKE:%%s\\n" "$(uname -r)"\nexit 0\n' | bx shell "$idle")"
has "a session brings a suspended sandbox back" "$out" "WOKE:"
same "the sandbox runs again" "$(state "$idle")" "running"
check "the sandbox has a container again" [ -n "$(cid "$idle")" ]
bx kill "$idle" >/dev/null

echo "== 9. a kill ends an open session"
killme="$(bx create --timeout 15m)"
if pty killed "$killme"; then
	# The engine may keep the exec of the container it removed and report
	# that the program was killed; where it does not, the client says the
	# session was cut short. Either way the person is told it is over.
	check "the client ends the session, as $(ptyfield end)" \
		sh -c "[ '$(ptyfield end)' = cut-short ] || [ '$(ptyfield end)' = killed ]"
	check "the client exits with a status that is not zero ($(ptyfield status))" [ "$(ptyfield status)" != 0 ]
else
	bad "a session could not be opened for the kill"
fi
check "the killed sandbox is gone" sh -c "[ -z \"\$(cid '$killme')\" ]"

echo "== 10. a client that goes away leaves nothing running"
gone="$(bx create --timeout 15m)"
gcid="$(cid "$gone")"
# The input comes from a file and not from a pipe, so that the background
# job is the client itself and $! is its own process.
printf 'printf "GONE:%%s\\n" open\nsleep 600\n' >"$T/in"
# The command, and not the function bx: a function in the background runs in
# a shell of its own, and $! would be that shell and not the client.
"$BOXFORK" shell "$gone" <"$T/in" >"$T/gone" 2>&1 &
gonepid=$!
until_true 300 grep -q GONE:open "$T/gone" || bad "the session did not start"
if until_true 300 has_proc "$gcid" "sleep 600"; then
	pass "the program of the session runs while its client is there"
else
	bad "sleep 600 did not run in the sandbox"
fi
kill -9 "$gonepid" 2>/dev/null
wait "$gonepid" 2>/dev/null
# The engine keeps the terminal of the exec open after the daemon closes its
# connection to it, so the daemon sends the hangup itself.
if until_true 600 no_proc "$gcid" "sleep 600"; then
	pass "the program of a client that went away is not left running"
else
	bad "sleep 600 is still running in the sandbox after its client went away"
fi
# The shell of the session goes with it, and not only what the shell ran.
if until_true 300 no_proc "$gcid" "/bin/bash"; then
	pass "the shell of the session is gone too"
else
	bad "the shell of the session is still running in the sandbox"
fi
bx kill "$gone" >/dev/null

echo "== 11. what the daemon refuses"
paused="$(bx create --timeout 15m)"
bx pause "$paused" >/dev/null
api POST "/v1/sandboxes/$paused/shell" '{}' >/dev/null
same "a session in a paused sandbox is a 409" "$(cat "$T/status")" "409"
has "and its code says why" "$(cat "$T/body")" "sandbox_paused"
bx resume "$paused" >/dev/null
bx kill "$paused" >/dev/null
api POST "/v1/sandboxes/sbx_nope/shell" '{}' >/dev/null
same "a session in a sandbox that does not exist is a 404" "$(cat "$T/status")" "404"
has "and its code says why" "$(cat "$T/body")" "sandbox_not_found"
api POST "/v1/sandboxes/$sb/shell" '{"cols": -1}' >/dev/null
same "a size that is not a size is a 400" "$(cat "$T/status")" "400"
has "and its code says why" "$(cat "$T/body")" "invalid_request"
api POST "/v1/sandboxes/$sb/shell" '{"colls": 80}' >/dev/null
same "a field the daemon does not know is a 400" "$(cat "$T/status")" "400"
curl -sS -o "$T/body" -w '%{http_code}' -X POST "$URL/v1/sandboxes/$sb/shell" >"$T/status"
same "a session with no API key is a 401" "$(cat "$T/status")" "401"

echo "== end"
bx kill "$sb" >/dev/null
check "no sandbox is left" [ "$(bx ls | tail -n +2 | wc -l | tr -d ' ')" = 0 ]
check "no container of boxfork is left" [ "$(boxes)" = 0 ]
rm -rf "$T"
echo "== done, $FAILS failed"
[ "$FAILS" = 0 ] || exit 1
