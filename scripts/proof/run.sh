#!/bin/sh
# Proves "boxfork run" on a real engine, through the boxfork CLI: the setup
# that runs one time, the snapshot that is the cache of it, --fresh, the
# project in /work, the exit status of the program, a value of --env that is
# in the environment of the program and in no place that boxfork keeps,
# --out, --rm, the sandbox that is kept and the commands that the end
# prints, an interrupt during the setup, a pipe for the input, and a program
# that destroys the filesystem of its own sandbox.
#
# The program here is a stand-in for an agent: the setup writes it, so the
# script needs no key of a model and no package registry. The two real
# recipes are proven in a job of their own; see docs/testing.md.
#
#   URL=http://127.0.0.1:7070 KEY=abx_... ISOLATION=gvisor sh run.sh
#
# ISOLATION is the isolation the daemon must report: gvisor (the default) or
# container. Under gVisor the kernel in the sandbox must be gVisor's own.
# IMAGE is the image of the sandboxes, ubuntu:24.04 by default.
# Needs the boxfork command, curl, docker and base64. Reads the journal of
# the service boxfork, so it needs root. Check 5b needs the default timeout
# of the daemon, 5m, which is less than the 30m of the line it reads.
# Exits 1 if a check failed.
set -u
URL="${URL:-http://127.0.0.1:7070}"
KEY="${KEY:?give the API key as KEY}"
ISOLATION="${ISOLATION:-gvisor}"
IMAGE="${IMAGE:-ubuntu:24.04}"
BOXFORK="${BOXFORK:-boxfork}"
T="$(mktemp -d)"
FAILS=0
pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS + 1)); }
check() { what="$1"; shift; if "$@" >/dev/null 2>&1; then pass "$what"; else bad "$what"; fi; }
same() { if [ "$2" = "$3" ]; then pass "$1"; else bad "$1: got [$2], want [$3]"; fi; }
has() { case "$2" in *"$3"*) pass "$1" ;; *) bad "$1: [$2] does not hold [$3]" ;; esac; }
lacks() { case "$2" in *"$3"*) bad "$1: [$2] holds [$3]" ;; *) pass "$1" ;; esac; }
# until_true <tenths of a second> <command...>
until_true() { n="$1"; shift; k=0; while [ "$k" -lt "$n" ]; do "$@" >/dev/null 2>&1 && return 0; sleep 0.1; k=$((k + 1)); done; return 1; }

export BOXFORK_URL="$URL" BOXFORK_API_KEY="$KEY"
bx() { "$BOXFORK" "$@"; }
boxes() { docker ps -aq --filter label=boxfork.managed=true | wc -l | tr -d ' '; }
cid() { docker ps -aq --no-trunc --filter "label=boxfork.id=$1"; }
# cache_ids <mark> gives the snapshots that boxfork run keeps for one
# setup, which it marks with the metadata boxfork.run.setup.
cache_ids() {
	bx snapshots --json | awk -v m="$1" '
		/^  \{/ { id = "" }
		/"id":/ && id == "" { gsub(/[",]/, ""); id = $2 }
		$0 ~ "\"boxfork.run.setup\": \"" m "\"" { print id }
	'
}
caches() { cache_ids "$1" | wc -l | tr -d ' '; }
# ms gives the milliseconds since the epoch.
ms() { echo $(($(date +%s%N) / 1000000)); }
# ids are the sandboxes the daemon has, one to a line.
ids() { bx ls --json | sed -n 's/^  *"id": "\(sbx_[^"]*\)",*$/\1/p'; }
# one_id is the one sandbox the daemon has, or empty.
one_id() { ids | head -n 1; }
# a_sandbox is for until_true, which takes a command: the value of one_id
# in its place would be read one time and then tested again and again.
a_sandbox() { [ -n "$(one_id)" ]; }

# The stand-in for an agent. It says where it runs and what it sees, writes
# a file as an agent writes one, reads its input as a program that a person
# talks to does, and ends with the status it is given.
cat >"$T/stand-in" <<'AGENT'
#!/bin/sh
echo "AGENT_PWD=$PWD"
echo "AGENT_ARGS=$*"
echo "AGENT_KEY=${MARKED_KEY:-none}"
echo "AGENT_SEES=$(ls -A . 2>/dev/null | sort | tr '\n' ',')"
echo "agent was here" >>./made-by-agent.txt 2>/dev/null
cat >/dev/null
exit "${1:-0}"
AGENT
B64="$(base64 "$T/stand-in" | tr -d '\n')"
# The setup line of the stand-in. It writes the program and then makes a
# file of 30 MB, which stands in for the bytes that a real install puts in
# the image: the snapshot of the setup then holds something.
SETUP="printf %s $B64 | base64 -d >/usr/local/bin/stand-in && chmod 755 /usr/local/bin/stand-in && dd if=/dev/zero of=/opt/payload bs=1M count=30 2>/dev/null && echo the-setup-ran"
MARK="$(printf '%s\n%s' "$IMAGE" "$SETUP" | sha256sum | cut -c1-24)"
SECRET="marked-secret-9f3a7c1e"

# The project that each run copies. One file in a directory, one that a
# program runs, and a link that points outside the project.
mkdir -p "$T/project/pkg"
echo "print('hello')" >"$T/project/main.py"
echo "X = 1" >"$T/project/pkg/lib.py"
printf '#!/bin/sh\necho from-the-project\n' >"$T/project/run.sh"
chmod 755 "$T/project/run.sh"
echo "a file the person did not mean to send" >"$T/outside-the-project"
ln -s "$T/outside-the-project" "$T/project/escape"

echo "== start"
check "no container of boxfork runs" [ "$(boxes)" = 0 ]
info="$(curl -sS -H "Authorization: Bearer $KEY" "$URL/v1/info")"
has "the daemon reports $ISOLATION isolation" "$info" "\"isolation\":\"$ISOLATION\""
same "no sandbox is there at the start" "$(ids | wc -l | tr -d ' ')" "0"
same "no cache of this setup is there at the start" "$(caches "$MARK")" "0"
# The image is pulled before the first measurement, so that the two times
# below differ by the setup and the snapshot and not by a download.
warm="$(bx create --image "$IMAGE" --timeout 5m)" && bx kill "$warm" >/dev/null

echo "== 1. the first run does the setup and keeps it as a snapshot"
start="$(ms)"
out="$(printf '' | bx run --image "$IMAGE" --setup "$SETUP" --dir "$T/project" --timeout 30m -- stand-in 0 2>"$T/err1")"
status=$?
first=$(($(ms) - start))
same "the first run ends well" "$status" "0"
has "the setup ran, and its output reached the person" "$(cat "$T/err1")" "the-setup-ran"
lacks "the output of the setup is not in the output of the command" "$out" "the-setup-ran"
same "the first run kept one cache of this setup" "$(caches "$MARK")" "1"
has "the end says which snapshot the next run starts from" "$(cat "$T/err1")" "the setup is kept as the snapshot"
kept1="$(one_id)"
check "the first run kept its sandbox" [ -n "$kept1" ]

echo "== 2. the project is in /work, and the program starts there"
has "the program starts in /work" "$out" "AGENT_PWD=/work"
has "the program got the arguments of the line" "$out" "AGENT_ARGS=0"
has "the files of the project arrived" "$out" "main.py"
has "the directories of the project arrived" "$out" "pkg,"
has "the hidden files of the project are not invented" "$out" "run.sh"
lacks "the link that points outside the project did not arrive" "$out" "escape"
has "the person is told that a link is left" "$(cat "$T/err1")" "not copied"
same "the file that the link points at is nowhere in /work" \
	"$(docker exec "$(cid "$kept1")" sh -c 'grep -rl "did not mean to send" /work 2>/dev/null | wc -l' | tr -d ' ')" "0"
check "the file that the program wrote is in the sandbox" \
	docker exec "$(cid "$kept1")" test -f /work/made-by-agent.txt
same "the kernel in the sandbox is gVisor's own" \
	"$(docker exec "$(cid "$kept1")" uname -r | grep -c gvisor)" "1"

echo "== 3. the end prints the sandbox, and the commands it prints work as printed"
has "the end names the sandbox that is kept" "$(cat "$T/err1")" "$kept1"
has "the end says when the sandbox goes" "$(cat "$T/err1")" "it goes in "
getline="$(sed -n 's/^boxfork:   get the work:  //p' "$T/err1")"
killline="$(sed -n 's/^boxfork:   remove it:     //p' "$T/err1")"
check "the end prints a command that gets the work" [ -n "$getline" ]
check "the end prints a command that removes the sandbox" [ -n "$killline" ]
(cd "$T" && eval "$getline" >"$T/get.log" 2>&1)
same "the command that gets the work runs as printed" "$?" "0"
check "the work came out with the file that the program wrote" [ -f "$T/work-$kept1/made-by-agent.txt" ]
check "the work came out with the files of the project" [ -f "$T/work-$kept1/pkg/lib.py" ]
eval "$killline" >/dev/null 2>&1
same "the command that removes the sandbox runs as printed" "$?" "0"
same "no sandbox is left after it" "$(ids | wc -l | tr -d ' ')" "0"

echo "== 4. the second run starts from the cache: no setup, and faster"
start="$(ms)"
out2="$(printf '' | bx run --image "$IMAGE" --setup "$SETUP" --dir "$T/project" --timeout 30m --rm -- stand-in 0 2>"$T/err2")"
status=$?
second=$(($(ms) - start))
same "the second run ends well" "$status" "0"
lacks "the second run did no setup" "$(cat "$T/err2")" "the-setup-ran"
same "the second run kept no second cache" "$(caches "$MARK")" "1"
has "the second run has the program of the setup" "$out2" "AGENT_PWD=/work"
check "the second run is faster than the first (${second}ms against ${first}ms)" [ "$second" -lt "$first" ]
echo "      the first run took ${first} ms, the second ${second} ms; the difference is the setup and the snapshot"
same "--rm left no sandbox" "$(ids | wc -l | tr -d ' ')" "0"
same "--rm left no container" "$(boxes)" "0"

echo "== 5. --fresh does the setup again and keeps a new cache"
out3="$(printf '' | bx run --fresh --image "$IMAGE" --setup "$SETUP" --no-copy --timeout 30m --rm -- stand-in 0 2>"$T/err3")"
same "the run with --fresh ends well" "$?" "0"
has "--fresh did the setup again" "$(cat "$T/err3")" "the-setup-ran"
same "--fresh kept a second cache of this setup" "$(caches "$MARK")" "2"
lacks "--no-copy copied no project" "$out3" "main.py"
# And the run after it uses the newest cache, with no setup.
printf '' | bx run --image "$IMAGE" --setup "$SETUP" --no-copy --timeout 30m --rm -- stand-in 0 >/dev/null 2>"$T/err4"
lacks "the run after --fresh did no setup" "$(cat "$T/err4")" "the-setup-ran"

echo "== 5b. a run with no timeout of its own, and one that copies nothing"
# The timeout of the sandbox ends the session, and the default of a daemon
# is 5 minutes. A run that asks for no timeout says so before the setup.
out4="$(printf '' | bx run --image "$IMAGE" --setup "$SETUP" --no-copy -- stand-in 0 2>"$T/err5")"
same "a run with no timeout of its own ends well" "$?" "0"
has "it says that its sandbox goes soon" "$(cat "$T/err5")" "which is the timeout of this daemon"
has "the program ran" "$out4" "AGENT_ARGS=0"
kept2="$(one_id)"
has "the end of a run that copied nothing offers a terminal" "$(cat "$T/err5")" "boxfork shell $kept2"
lacks "the end of a run that copied nothing does not name /work" "$(cat "$T/err5")" "the work in /work"
bx kill "$kept2" >/dev/null
same "no sandbox is left after that one" "$(ids | wc -l | tr -d ' ')" "0"

echo "== 6. the exit status of the program is the status of the command"
printf '' | bx run --image "$IMAGE" --setup "$SETUP" --no-copy --timeout 30m --rm -- stand-in 23 >/dev/null 2>&1
same "the status of the program passes through" "$?" "23"

echo "== 7. a pipe for the input reaches the program"
out5="$(printf 'typed into the program\n' | bx run --image "$IMAGE" --setup "$SETUP" --no-copy --timeout 30m --rm -- stand-in 0 2>/dev/null)"
same "a run whose input is a pipe ends well" "$?" "0"
has "the program of a pipe ran" "$out5" "AGENT_PWD="

echo "== 8. a value of --env is in the program and in no place that boxfork keeps"
since="$(date '+%Y-%m-%d %H:%M:%S')"
out6="$(printf '' | bx run --image "$IMAGE" --setup "$SETUP" --dir "$T/project" --timeout 30m \
	--env "MARKED_KEY=$SECRET" -- stand-in 0 2>"$T/err6")"
same "the run with --env ends well" "$?" "0"
has "the value is in the environment of the program" "$out6" "AGENT_KEY=$SECRET"
withenv="$(one_id)"
lacks "the value is not in what the command printed" "$(cat "$T/err6")" "$SECRET"
lacks "the value is not in the state file of the daemon" "$(cat /var/lib/boxfork/state.json)" "$SECRET"
lacks "the value is not in boxfork ls --json" "$(bx ls --json)" "$SECRET"
lacks "the value is not in the metadata of any snapshot" "$(bx snapshots --json)" "$SECRET"
lacks "the value is not in the container of the sandbox" "$(docker inspect "$(cid "$withenv")")" "$SECRET"
lacks "the value is not in the journal of the daemon" "$(journalctl -u boxfork --since "$since" --no-pager 2>/dev/null)" "$SECRET"
# The one place it is: the environment of the program, which it printed
# above. The sandbox itself does not have it, so a command that runs in the
# same sandbox later does not see it either.
same "the value is not in the environment of the first process of the sandbox" \
	"$(docker exec "$(cid "$withenv")" sh -c "tr '\\0' '\\n' </proc/1/environ | grep -c MARKED_KEY")" "0"
lacks "a command that runs later in the same sandbox does not see the value" \
	"$(bx exec "$withenv" 'echo "SEEN=${MARKED_KEY:-none}"')" "$SECRET"

echo "== 9. --out brings the changed files back"
same "the sandbox of check 8 is still there" "$(ids | wc -l | tr -d ' ')" "1"
bx kill "$withenv" >/dev/null
outdir="$T/brought-back"
printf '' | bx run --image "$IMAGE" --setup "$SETUP" --dir "$T/project" --timeout 30m \
	--out "$outdir" --rm -- stand-in 0 >/dev/null 2>"$T/err7"
same "the run with --out ends well" "$?" "0"
check "the file that the program wrote came back" [ -f "$outdir/made-by-agent.txt" ]
check "the files of the project came back" [ -f "$outdir/pkg/lib.py" ]
same "the file that the program wrote holds what it wrote" "$(cat "$outdir/made-by-agent.txt")" "agent was here"
has "the person is told what came back" "$(cat "$T/err7")" "is in $outdir"
same "--out with --rm left no sandbox" "$(ids | wc -l | tr -d ' ')" "0"
# A directory that holds something is refused, and nothing starts.
bx run --image "$IMAGE" --setup "$SETUP" --no-copy --out "$outdir" -- stand-in 0 >/dev/null 2>"$T/err8"
same "--out into a directory that holds something is refused" "$?" "1"
has "the refusal says why" "$(cat "$T/err8")" "not empty"
same "the refusal started nothing" "$(ids | wc -l | tr -d ' ')" "0"

echo "== 10. an interrupt during the setup leaves no sandbox and no cache"
SLOW="echo the-slow-setup-started && sleep 60"
SLOWMARK="$(printf '%s\n%s' "$IMAGE" "$SLOW" | sha256sum | cut -c1-24)"
# The command itself, and not through a pipe or the bx function: the signal
# below must reach boxfork, and $! gives the process of a function or of a
# pipeline and not the program inside it.
"$BOXFORK" run --image "$IMAGE" --setup "$SLOW" --no-copy --timeout 30m -- stand-in 0 </dev/null >"$T/out9" 2>"$T/err9" &
runpid=$!
if until_true 600 a_sandbox; then
	until_true 600 grep -q the-slow-setup-started "$T/err9"
	kill -INT "$runpid" 2>/dev/null
	wait "$runpid" 2>/dev/null
	same "the interrupted run does not end well" "$?" "1"
	has "the setup had started" "$(cat "$T/err9")" "the-slow-setup-started"
	same "the interrupt left no sandbox" "$(ids | wc -l | tr -d ' ')" "0"
	same "the interrupt left no container" "$(boxes)" "0"
	same "the interrupt left no cache of that setup" "$(caches "$SLOWMARK")" "0"
else
	bad "the run with a slow setup never made a sandbox"
	kill -INT "$runpid" 2>/dev/null
	wait "$runpid" 2>/dev/null
fi

echo "== 11. a program that destroys the filesystem of its own sandbox"
# The one check for the film: an agent can do anything in its sandbox, and
# the machine, the daemon and the next run must not care.
printf '' | bx run --image "$IMAGE" --setup "$SETUP" --dir "$T/project" --timeout 30m --rm \
	-- /bin/sh -c 'rm -rf --no-preserve-root / 2>/dev/null; echo DESTROYED; exit 0' >"$T/out10" 2>"$T/err10"
status=$?
has "the program that destroyed its sandbox ran" "$(cat "$T/out10")" "DESTROYED"
same "the run of it ended" "$status" "0"
same "it left no sandbox" "$(ids | wc -l | tr -d ' ')" "0"
same "the daemon is still running" "$(systemctl is-active boxfork 2>/dev/null)" "active"
check "the machine still has its own files" [ -f /var/lib/boxfork/state.json ]
check "the engine still answers" docker info
out11="$(printf '' | bx run --image "$IMAGE" --setup "$SETUP" --dir "$T/project" --timeout 30m --rm -- stand-in 0 2>"$T/err11")"
same "a run from the cache works at once after it" "$?" "0"
lacks "that run did no setup" "$(cat "$T/err11")" "the-setup-ran"
has "that run has the project in /work" "$out11" "main.py"

echo "== 12. nothing is left"
# The caches of this script are the only snapshots it made.
for id in $(cache_ids "$MARK") $(cache_ids "$SLOWMARK"); do
	bx rmsnapshot "$id" >/dev/null 2>&1
done
same "no sandbox is left" "$(ids | wc -l | tr -d ' ')" "0"
same "no container of boxfork is left" "$(boxes)" "0"
same "no cache of this script is left" "$(caches "$MARK")" "0"

echo "== done, $FAILS failed"
[ "$FAILS" -eq 0 ] || exit 1
