#!/bin/sh
# Proves a session in a sandbox, on a real engine, through the boxfork CLI:
# a session without a terminal for input from a pipe, a session on a real
# pseudo-terminal (scripts/proof/shell_pty.py), the size of the terminal and
# a change of it, Ctrl-C, the settings of the client's own terminal, the
# exit status, a sandbox that is killed under a session, a suspended sandbox
# that wakes for one, and more than one session of one sandbox.
#
# It also proves the end of a session: a client that goes away leaves no
# program, also while the program writes to its error output; an image
# without tr and without grep gets the hangup all the same; a restart of
# the daemon leaves no program of a session, and keeps a job that a session
# left in the background; a paste of one mebibyte arrives whole; and a
# client that reads slowly keeps its output and its exit status. Each check
# reads what a user sees. The docker command then makes sure of the state
# from the outside.
#
#   URL=http://127.0.0.1:7070 KEY=abx_... ISOLATION=gvisor sh shell.sh
#
# ISOLATION is the isolation the daemon must report: gvisor (the default) or
# container. Under gVisor the kernel in the sandbox must be gVisor's own.
# RESTART is the command that restarts the daemon, such as
# "systemctl restart boxfork"; the check of a restart needs it.
# Needs the boxfork command, python3, curl and docker. Set PY to run python3
# in another way, for example in a container on a machine that has none.
# Exits 1 if a check failed.
set -u
URL="${URL:-http://127.0.0.1:7070}"
KEY="${KEY:?give the API key as KEY}"
ISOLATION="${ISOLATION:-gvisor}"
RESTART="${RESTART:-}"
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
# apiterm <path> [body]: asks for a session, with the headers of the
# upgrade; prints the body, and the status is in $T/status. A refusal comes
# before the upgrade, so curl reads an ordinary answer.
apiterm() {
	if [ $# -ge 2 ]; then
		curl -sS -o "$T/body" -w '%{http_code}' -X POST -H "Authorization: Bearer $KEY" \
			-H 'Content-Type: application/json' -H 'Connection: Upgrade' -H 'Upgrade: boxfork-shell' \
			-d "$2" "$URL$1" >"$T/status"
	else
		curl -sS -o "$T/body" -w '%{http_code}' -X POST -H "Authorization: Bearer $KEY" \
			-H 'Connection: Upgrade' -H 'Upgrade: boxfork-shell' "$URL$1" >"$T/status"
	fi
	cat "$T/body"
}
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

echo "== 1. a session through a pipe, which has no terminal"
sb="$(bx create --timeout 15m)"
check "create prints an id" [ -n "$sb" ]
out="$(printf 'printf "OUT:%%s\\n" hello\nexit 7\n' | bx shell "$sb" 2>"$T/err")"
status=$?
same "the status of boxfork is the status of the program" "$status" 7
has "the output of the session reaches the client" "$out" "OUT:hello"
lacks "nothing is printed on standard error" "$(cat "$T/err")" "boxfork:"
# Input from a pipe means no terminal in the sandbox, as ssh without -t.
out="$(printf 'tty; printf "ISTTY:%%s\\n" "$?"\n' | bx shell "$sb" 2>/dev/null)"
has "the program of a session from a pipe has no terminal" "$out" "ISTTY:1"
# And --tty asks for one all the same.
out="$(printf 'printf "TTY:%%s\\n" "$(tty)"\nexit 0\n' | bx shell --tty "$sb")"
has "--tty gives the program a terminal although the client has none" "$out" "TTY:/dev/pts/"
same "a session that ends by itself exits 0" "$(printf 'exit 0\n' | bx shell "$sb" >/dev/null; echo $?)" 0
same "input that reaches its end ends the shell" "$(printf '' | bx shell "$sb" >/dev/null; echo $?)" 0
# A command of its own, after the two dashes.
out="$(printf 'ignored\n' | bx shell "$sb" -- /bin/echo own-command)"
has "a command of its own runs in the place of the shell" "$out" "own-command"
same "the sandbox is still there after its sessions" "$(state "$sb")" "running"

echo "== 1a. the end of the input ends a command that runs longer than the shell takes to start"
# The defect this proves: the client sent the end-of-file character ten
# times over five seconds, and a command that was still running then never
# saw the end of its input. The session never ended.
start="$(date +%s)"
printf 'sleep 10\n' | bx shell "$sb" >"$T/sleep" 2>&1
status=$?
took=$(( $(date +%s) - start ))
same "a pipe that ends while sleep 10 runs still ends the session" "$status" 0
check "and it ends when the command ends (${took}s)" awk "BEGIN { exit !($took >= 9 && $took < 40) }"
# The same with a command of its own, and input that is already at its end.
out="$(bx shell "$sb" -- /bin/sh -c 'sleep 10; printf "SLEPT:%s\\n" done; exit 3' </dev/null 2>&1)"
status=$?
has "a command of its own that sleeps still reports its output" "$out" "SLEPT:done"
same "and its exit status reaches the client" "$status" 3

echo "== 1b. a large output reaches the client whole"
# The defect this proves: the daemon closed its end of the engine's stream
# while output was unread in it, and a client frame that arrived after the
# program ended was enough to do that. The tail of the output was lost.
printf 'head -c 4000000 /dev/urandom | base64\nexit 0\n' | bx shell "$sb" >"$T/big" 2>"$T/big.err"
status=$?
same "a session whose program writes megabytes exits 0" "$status" 0
big=$(wc -c <"$T/big" | tr -d " ")
check "the whole output arrives ($big bytes)" awk "BEGIN { exit !($big > 5000000) }"
lacks "and the client reports no cut session" "$(cat "$T/big.err")" "ended before the program"
# The same through a file, byte for byte. cksum is in POSIX, and it gives
# the sum and the length of what it read.
sum_of() { cksum | tr -s " " | cut -d" " -f1,2; }
want="$(bx exec "$sb" 'head -c 3000000 /dev/urandom > /tmp/blob; cksum < /tmp/blob' | tr -s " " | cut -d" " -f1,2)"
bx shell "$sb" -- /bin/cat /tmp/blob </dev/null >"$T/blob" 2>"$T/blob.err"
status=$?
same "a session that writes a file of 3 MB exits 0" "$status" 0
got="$(sum_of <"$T/blob")"
same "every byte of a binary file comes through a session unchanged ($want)" "$got" "$want"

echo "== 1c. the two outputs of a program without a terminal stay apart"
printf 'printf "O:%%s\\n" out; printf "E:%%s\\n" err >&2; exit 0\n' | bx shell "$sb" >"$T/out" 2>"$T/err"
has "what the program writes to its output is the output of boxfork" "$(cat "$T/out")" "O:out"
has "what it writes to its error output is the error output of boxfork" "$(cat "$T/err")" "E:err"
lacks "and the two do not mix" "$(cat "$T/out")" "E:err"
# A terminal joins them, as a terminal does.
out="$(printf 'printf "O:%%s\\n" out; printf "E:%%s\\n" err >&2; exit 0\n' | bx shell --tty "$sb" 2>/dev/null)"
has "a terminal joins the two outputs into one" "$out" "E:err"
# The example that the guide and the CLI reference print, run as it is
# printed and at a keyboard: "boxfork shell --no-tty <sandbox> -- make
# 2> errors.txt". The defect this proves: the example without the flag
# opens a session with a terminal, because the client reads only its own
# standard input, and the file then stays empty.
if pty errfile "$sb"; then
	has "the documented example puts the error output in the file" "$(ptyfield err)" "E:err"
	lacks "and the file holds nothing of the output" "$(ptyfield err)" "O:out"
	has "the output of the program is the standard output" "$(ptyfield out)" "O:out"
	same "the status of the program reaches the client" "$(ptyfield status)" 2
	same "and the terminal of the person is as it was" "$(ptyfield raw_at_the_end)" "no"
else
	bad "the documented example with a file for the error output, at a keyboard"
fi

echo "== 1d. a paste of one mebibyte arrives whole"
# The defect this proves: the queue to the program held one frame and
# dropped what did not fit, so a paste lost about a third of its bytes and
# a script of 300 KB on a pipe hung for good.
head -c 3000000 /dev/urandom | base64 | head -c 1048576 >"$T/paste"
want="$(cksum <"$T/paste" | tr -s " " | cut -d" " -f1,2)"
out="$(bx shell --tty "$sb" -- /bin/sh -c \
	'head -c 1048576 >/tmp/paste; printf "\nSUM:%s\n" "$(cksum </tmp/paste | tr -s " " | cut -d" " -f1,2)"' \
	<"$T/paste" 2>"$T/paste.err")"
status=$?
same "a session that takes a paste of one mebibyte exits 0" "$status" 0
has "every byte of the paste reaches the program ($want)" "$out" "SUM:$want"
lacks "and the client reports no cut session" "$(cat "$T/paste.err")" "ended before the program"
# The same on a pipe, where the script must end the program itself.
out="$(printf '%s\nexit 3\n' "$(head -c 300000 /dev/urandom | base64 | head -c 300000 | tr -d '\n')" | bx shell --tty "$sb" 2>/dev/null)"
status=$?
same "a script of 300 KB on a pipe into --tty ends the session" "$status" 3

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

echo "== 5a. --no-tty at a keyboard leaves the terminal of the person alone"
# The defect this proves: the client put the terminal of the person into
# raw mode although the program in the sandbox had no terminal. Nothing
# echoed, and no key ended the session.
if pty notty "$sb"; then
	same "the echo of the person's terminal is still on" "$(ptyfield echo_during)" "yes"
	same "the settings of that terminal are untouched" "$(ptyfield cooked_during)" "yes"
	same "Ctrl-D ends the input, and the client exits 0" "$(ptyfield status)" "0"
	same "the settings are still the same afterwards" "$(ptyfield restored)" "yes"
else
	bad "a session with --no-tty on a pseudo-terminal could not be driven"
fi

echo "== 5b. a client whose output is closed while the program keeps writing"
# The defect this proves: "boxfork shell sbx | head -1" on a program that
# draws all the time left the client running with the terminal still raw.
if pty closedout "$sb"; then
	check "the client ends when its output is closed (status $(ptyfield status))" [ "$(ptyfield status)" != 0 ]
	same "and the settings of the terminal are back" "$(ptyfield restored)" "yes"
else
	bad "the client did not end when its output was closed"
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

echo "== 10a. a client that goes away while the program writes to its error output"
# The defect this proves: the driver of the engine fed two streams from one
# goroutine. A client that left while the program wrote to its error
# output stopped that goroutine for good: no hangup was sent, the program
# kept running, and the handler of the daemon leaked.
noisy="$(bx create --timeout 15m)"
ncid="$(cid "$noisy")"
printf 'printf "NOISY:%%s\n" open >&2\nwhile :; do printf "noise\n" >&2; done\n' >"$T/in"
"$BOXFORK" shell --no-tty "$noisy" <"$T/in" >/dev/null 2>"$T/noisy" &
noisypid=$!
until_true 300 grep -q NOISY:open "$T/noisy" || bad "the session that writes to its error output did not start"
kill -9 "$noisypid" 2>/dev/null
wait "$noisypid" 2>/dev/null
if until_true 600 no_proc "$ncid" "/bin/bash"; then
	pass "the program of the session is ended although it wrote to its error output"
else
	bad "the shell of the session is still running after its client went away"
fi
check "and the daemon still answers" sh -c "curl -sfS -H 'Authorization: Bearer $KEY' '$URL/v1/info' >/dev/null"
bx kill "$noisy" >/dev/null

echo "== 10b. an image without tr and without grep gets the hangup too"
# The hangup was a line of shell that needed tr and grep. An image without
# them answered that the hangup was done when it had done nothing. The
# helper does the work itself now.
bare="$(bx create --timeout 15m)"
bcid="$(cid "$bare")"
docker exec "$bcid" sh -c 'mv "$(command -v tr)" /tr.away && mv "$(command -v grep)" /grep.away' >/dev/null 2>&1 \
	&& pass "tr and grep are moved aside in the sandbox" \
	|| bad "tr and grep could not be moved aside"
check "the sandbox has no tr" sh -c "! docker exec '$bcid' sh -c 'command -v tr'"
check "the sandbox has no grep" sh -c "! docker exec '$bcid' sh -c 'command -v grep'"
printf 'printf "BARE:%%s\\n" open\nsleep 600\n' >"$T/in"
"$BOXFORK" shell "$bare" <"$T/in" >"$T/bare" 2>&1 &
barepid=$!
until_true 300 grep -q BARE:open "$T/bare" || bad "the session in the bare sandbox did not start"
until_true 300 has_proc "$bcid" "sleep 600" || bad "sleep 600 did not run in the bare sandbox"
kill -9 "$barepid" 2>/dev/null
wait "$barepid" 2>/dev/null
if until_true 600 no_proc "$bcid" "sleep 600"; then
	pass "the program is ended in an image that has no tr and no grep"
else
	bad "sleep 600 is still running in a sandbox without tr and grep"
fi
bx kill "$bare" >/dev/null

echo "== 10c. a restart of the daemon leaves no program of a session"
if [ -n "$RESTART" ]; then
	# The connection of a session is the client's connection with this
	# daemon, and it goes when the daemon does. The engine keeps the
	# terminal of the exec open all the same.
	rs="$(bx create --timeout 15m)"
	rcid="$(cid "$rs")"
	printf 'printf "RS:%%s\\n" open\nsleep 600\n' >"$T/in"
	"$BOXFORK" shell "$rs" <"$T/in" >"$T/rs" 2>&1 &
	rspid=$!
	until_true 300 grep -q RS:open "$T/rs" || bad "the session did not start before the restart"
	until_true 300 has_proc "$rcid" "sleep 600" || bad "sleep 600 did not run before the restart"
	$RESTART >/dev/null 2>&1 || bad "the daemon could not be restarted with: $RESTART"
	until_true 600 sh -c "curl -sfS -H 'Authorization: Bearer $KEY' '$URL/v1/info' >/dev/null" \
		&& pass "the daemon answers again after the restart" \
		|| bad "the daemon does not answer after the restart"
	kill -9 "$rspid" 2>/dev/null
	wait "$rspid" 2>/dev/null
	if until_true 600 no_proc "$rcid" "sleep 600"; then
		pass "the program of a session is not left running by a restart"
	else
		bad "sleep 600 is still running after the daemon restarted"
	fi
	same "the sandbox itself keeps running" "$(state "$rs")" "running"
	bx kill "$rs" >/dev/null
else
	echo "SKIP  a restart of the daemon: give RESTART, such as RESTART=\"systemctl restart boxfork\""
fi

echo "== 10d. a job left in the background survives a restart of the daemon"
# The defect this proves: the start of the daemon sent one hangup for every
# process with a BOXFORK_SESSION in each running sandbox. A job that a
# session left in the background carries that mark for as long as it runs,
# so an upgrade of the daemon killed the work of a user.
if [ -n "$RESTART" ]; then
	jb="$(bx create --timeout 15m)"
	jcid="$(cid "$jb")"
	printf 'sleep 900 &\nprintf "JOB:%%s\\n" started\nexit 0\n' | bx shell "$jb" >"$T/job" 2>&1
	same "the session that left a job in the background exits 0" "$?" 0
	has "and it says that the job started" "$(cat "$T/job")" "JOB:started"
	until_true 300 has_proc "$jcid" "sleep 900" || bad "the job does not run in the sandbox"
	# The job carries the mark of the session that started it, which is
	# what the start of the daemon used to look for.
	marked="$(docker exec "$jcid" sh -c 'for d in /proc/[0-9]*; do [ -d "$d" ] || continue; grep -q sleep "$d/cmdline" 2>/dev/null || continue; tr "\0" "\n" <"$d/environ" 2>/dev/null | grep "^BOXFORK_SESSION=" && break; done' 2>/dev/null)"
	has "the job carries the mark of its session" "$marked" "BOXFORK_SESSION=term_"
	$RESTART >/dev/null 2>&1 || bad "the daemon could not be restarted with: $RESTART"
	until_true 600 sh -c "curl -sfS -H 'Authorization: Bearer $KEY' '$URL/v1/info' >/dev/null" \
		&& pass "the daemon answers again after the restart" \
		|| bad "the daemon does not answer after the restart"
	if has_proc "$jcid" "sleep 900"; then
		pass "the job that the session left is still running after the restart"
	else
		bad "the restart of the daemon killed a job that a session left in the background"
	fi
	same "and the sandbox keeps running" "$(state "$jb")" "running"
	bx kill "$jb" >/dev/null
else
	echo "SKIP  a job in the background across a restart: give RESTART"
fi

echo "== 11. what the daemon refuses"
paused="$(bx create --timeout 15m)"
bx pause "$paused" >/dev/null
apiterm "/v1/sandboxes/$paused/shell" '{}' >/dev/null
same "a session in a paused sandbox is a 409" "$(cat "$T/status")" "409"
has "and its code says why" "$(cat "$T/body")" "sandbox_paused"
bx resume "$paused" >/dev/null
bx kill "$paused" >/dev/null
apiterm "/v1/sandboxes/sbx_nope/shell" '{}' >/dev/null
same "a session in a sandbox that does not exist is a 404" "$(cat "$T/status")" "404"
has "and its code says why" "$(cat "$T/body")" "sandbox_not_found"
apiterm "/v1/sandboxes/$sb/shell" '{"cols": -1}' >/dev/null
same "a size that is not a size is a 400" "$(cat "$T/status")" "400"
has "and its code says why" "$(cat "$T/body")" "invalid_request"
apiterm "/v1/sandboxes/$sb/shell" '{"colls": 80}' >/dev/null
same "a field the daemon does not know is a 400" "$(cat "$T/status")" "400"
apiterm "/v1/sandboxes/$sb/shell" '{"cmd": ["/bin/sh"]}' >/dev/null
same "the field cmd, which this route does not have, is a 400" "$(cat "$T/status")" "400"
apiterm "/v1/sandboxes/$sb/shell" '{"tty": false, "cols": 100}' >/dev/null
same "a size for a session that asks for no terminal is a 400" "$(cat "$T/status")" "400"
# Without the headers of the upgrade the route starts nothing.
api POST "/v1/sandboxes/$sb/shell" '{}' >/dev/null
same "a session without the headers of the upgrade is a 400" "$(cat "$T/status")" "400"
has "and its code says why" "$(cat "$T/body")" "upgrade_required"
if no_proc "$(cid "$sb")" "/bin/bash"; then
	pass "and it started no program in the sandbox"
else
	bad "a request without the headers of the upgrade started a shell in the sandbox"
fi
curl -sS -o "$T/body" -w '%{http_code}' -X POST "$URL/v1/sandboxes/$sb/shell" >"$T/status"
same "a session with no API key is a 401" "$(cat "$T/status")" "401"

echo "== 12. a client that reads slowly keeps its output and its exit status"
# The defect this proves: the exit frame had a write deadline of 30
# seconds, so a reader such as "boxfork shell sbx | less" lost the exit
# status of its program.
mkfifo "$T/slow"
( exec 3<"$T/slow"; sleep 40; cat <&3 >"$T/slow.out" ) &
slowpid=$!
start="$(date +%s)"
bx shell "$sb" -- /bin/sh -c 'head -c 2000000 /dev/urandom | base64; exit 5' </dev/null >"$T/slow" 2>"$T/slow.err"
status=$?
took=$(( $(date +%s) - start ))
wait "$slowpid"
same "the client that read nothing for 40s still gets the exit status" "$status" 5
check "and it waited for that reader (${took}s)" awk "BEGIN { exit !($took >= 35) }"
slow=$(wc -c <"$T/slow.out" | tr -d " ")
check "the whole output reaches it ($slow bytes)" awk "BEGIN { exit !($slow > 2500000) }"
lacks "and nothing says the session was cut short" "$(cat "$T/slow.err")" "ended before the program"
# A peer that is really gone is found by TCP keep-alive, which Go puts on
# each connection that it accepts.
if command -v ss >/dev/null 2>&1; then
	port="${URL##*:}"
	printf 'printf "KA:%%s\n" open\nsleep 30\n' >"$T/in"
	"$BOXFORK" shell "$sb" <"$T/in" >"$T/ka" 2>&1 &
	kapid=$!
	until_true 300 grep -q KA:open "$T/ka" || bad "the session for the keep-alive check did not start"
	# Every connection of the daemon that is open now, and the session is
	# one of them: a check that reads the first socket with a timer cannot
	# fail for the session alone.
	ss -tno state established "sport = :$port" 2>/dev/null | tail -n +2 >"$T/socks"
	open=$(wc -l <"$T/socks" | tr -d ' ')
	withka=$(grep -c keepalive "$T/socks")
	ka="$(sed -n 's/.*timer:(\(keepalive[^)]*\)).*/\1/p' "$T/socks" | head -n 1)"
	if [ "$open" -ge 1 ] && [ "$open" = "$withka" ]; then
		pass "each of the $open connections of the daemon has TCP keep-alive on (timer $ka)"
	else
		bad "$withka of the $open connections of the daemon have a keep-alive timer: $(head -n 3 "$T/socks")"
	fi
	kill -9 "$kapid" 2>/dev/null
	wait "$kapid" 2>/dev/null
else
	echo "SKIP  the keep-alive of the connection: this machine has no ss"
fi

echo "== end"
bx kill "$sb" >/dev/null
check "no sandbox is left" [ "$(bx ls | tail -n +2 | wc -l | tr -d ' ')" = 0 ]
check "no container of boxfork is left" [ "$(boxes)" = 0 ]
rm -rf "$T"
echo "== done, $FAILS failed"
[ "$FAILS" = 0 ] || exit 1
