#!/bin/sh
# Proves "boxfork run" on a real engine, through the boxfork CLI: the setup
# that runs one time, the snapshot that is the cache of it, --fresh, the
# project in /work, the exit status of the program, a value of --env that is
# in the environment of the program and in no place that boxfork keeps,
# --out, --rm, the sandbox that is kept and the commands that the end
# prints, an interrupt during the setup, a pipe for the input, and a program
# that destroys the filesystem of its own sandbox.
#
# It also proves what comes back out of a sandbox. A program in the sandbox
# fills /work with links, a pipe, a device, a file with the set-uid bit,
# names that hold the sequences of a terminal and a .git with a hook, and
# the copy out must leave on the machine plain files and directories and
# nothing else. A second program writes three git repositories that a filter
# on the name ".git" does not find, and a third writes one whose commondir
# file splits it over two directories. The real git in what came back must
# find no repository and run no program of the sandbox.
# The bounds, --with-git, boxfork cp of a directory in both
# directions, the four hours of a run with no --timeout, and the end of a
# run whose sandbox went under it are proven here as well.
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
# Needs the boxfork command, curl, docker, base64, find, stat and truncate.
# Check 16b needs git, and it installs git with apt where there is none.
# Reads the journal of the service boxfork, so it needs root. Check 5b needs
# a daemon with no --max-timeout: a run with no timeout of its own asks for
# four hours. Check 16 writes 1 GiB to the temporary directory.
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
# no_sandbox is for until_true as well: the sweep of the daemon takes a
# sandbox past its timeout away, and it runs each second.
no_sandbox() { [ "$(ids | wc -l | tr -d ' ')" = "0" ]; }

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
# The timeout of the sandbox ends the session with the program, and the
# default of a daemon is 5 minutes. A run that was given no --timeout asks
# for four hours of its own.
out4="$(printf '' | bx run --image "$IMAGE" --setup "$SETUP" --no-copy -- stand-in 0 2>"$T/err5")"
same "a run with no timeout of its own ends well" "$?" "0"
has "the program ran" "$out4" "AGENT_ARGS=0"
kept2="$(one_id)"
exp="$(bx ls --json | sed -n 's/^  *"expires_at": "\([^"]*\)".*/\1/p' | head -n 1)"
left=$(($(date -u -d "$exp" +%s) - $(date -u +%s)))
if [ "$left" -gt 14000 ] && [ "$left" -le 14400 ]; then
	pass "a run with no timeout of its own gets four hours (${left}s left)"
else
	bad "a run with no timeout of its own has ${left}s left, want about 14400"
fi
lacks "it says nothing about a short timeout of the daemon" "$(cat "$T/err5")" "the timeout of this daemon"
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
if journal="$(journalctl -u boxfork --since "$since" --no-pager 2>"$T/journalerr")" && [ -n "$journal" ]; then
	lacks "the value is not in the journal of the daemon" "$journal" "$SECRET"
else
	bad "the journal of the daemon could not be read, so nothing was searched in it: $(cat "$T/journalerr")"
fi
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

# The hostile tree. A program in the sandbox can write anything in /work,
# and a copy out of a sandbox must bring back plain files and directories
# and nothing else. This is that program: links that point out of the tree
# and up, a named pipe, a device, a file with the set-uid bit, names that
# hold the sequences of a terminal, a .git with a config and a hook that
# run a program of the sandbox, and a tree of some depth.
HOSTILE='set -e
mkdir -p /work/deep/a/b/c/d/e/f/g /work/.git/hooks
echo plain > /work/plain.txt
printf "#!/bin/sh\necho from-the-sandbox\n" > /work/prog.sh && chmod 755 /work/prog.sh
echo deep > /work/deep/a/b/c/d/e/f/g/file.txt
ln -s /etc /work/to-etc
ln -s .. /work/to-parent
mkfifo /work/a-pipe
printf "x" > /work/setuid-file && chmod 4755 /work/setuid-file
printf "x" > "/work/$(printf "esc\033[2J\033[Hboxfork-fake")"
ln -s /etc/shadow "/work/$(printf "lnk\033[2Jhidden")"
printf "[core]\n\tfsmonitor = /tmp/owned\n" > /work/.git/config
printf "#!/bin/sh\necho the-hook-ran\n" > /work/.git/hooks/post-checkout && chmod 755 /work/.git/hooks/post-checkout
mknod /work/a-device c 1 3 2>/dev/null || true
echo THE_HOSTILE_TREE_IS_MADE'

echo "== 13. a copy out of a sandbox that filled /work with hostile entries"
# In a parent of its own, so that the check below reads what the copy
# wrote beside the directory of the work and nothing of this script.
mkdir -p "$T/hostile"
hostout="$T/hostile/out"
out12="$(printf '' | bx run --image "$IMAGE" --setup "$SETUP" --no-copy --timeout 30m \
	--out "$hostout" -- /bin/sh -c "$HOSTILE" 2>"$T/err12")"
same "the run of the hostile program ends well" "$?" "0"
has "the hostile program made its tree" "$out12" "THE_HOSTILE_TREE_IS_MADE"
same "the hostile run kept its sandbox and no other" "$(ids | wc -l | tr -d ' ')" "1"
hostile_id="$(one_id)"
check "the plain file came back" [ -f "$hostout/plain.txt" ]
check "the deep file came back" [ -f "$hostout/deep/a/b/c/d/e/f/g/file.txt" ]
for left in to-etc to-parent a-pipe a-device; do
	check "the sandbox's $left did not come back" [ ! -e "$hostout/$left" ]
done
# Only directories and regular files are there, with the modes of boxfork.
same "nothing that came back is a link, a pipe, a socket or a device" \
	"$(find "$hostout" ! -type f ! -type d | wc -l | tr -d ' ')" "0"
same "no file came back with the set-uid, set-gid or sticky bit" \
	"$(find "$hostout" -type f -perm /7000 | wc -l | tr -d ' ')" "0"
same "each file came back as 0644 or 0755" \
	"$(find "$hostout" -type f ! -perm 644 ! -perm 755 | wc -l | tr -d ' ')" "0"
same "each directory came back as 0755" \
	"$(find "$hostout" -type d ! -perm 755 | wc -l | tr -d ' ')" "0"
same "the file with the set-uid bit came back as a plain program" \
	"$(stat -c %a "$hostout/setuid-file")" "755"
check ".git did not come back" [ ! -e "$hostout/.git" ]
same "nothing was written beside the directory of the work" \
	"$(ls -A "$T/hostile" | grep -cv '^out$')" "0"
has "the summary counts the entries that did not come back" "$(cat "$T/err12")" "entries did not come back"
has "the summary counts the .git that did not come back" "$(cat "$T/err12")" "git repositories did not come back"
has "the summary names the first entries it left" "$(cat "$T/err12")" "to-etc"
same "no sequence of a terminal reached the output of boxfork" \
	"$(grep -c "$(printf '\033')" "$T/err12")" "0"
has "a name of the sandbox is shown with its escape" "$(cat "$T/err12")" '\x1b[2J'

echo "== 14. --with-git brings .git back, with one line of warning"
gitout="$T/with-git"
bx cp --with-git "$hostile_id:/work" "$gitout" >"$T/out13" 2>"$T/err13"
same "the copy with --with-git ends well" "$?" "0"
check ".git/config came back" [ -f "$gitout/.git/config" ]
check ".git/hooks/post-checkout came back" [ -f "$gitout/.git/hooks/post-checkout" ]
has "it warns that git runs what the sandbox put in .git" "$(cat "$T/err13")" "--with-git brought the git repositories"
same "the hook came back without the set-uid bit" "$(stat -c %a "$gitout/.git/hooks/post-checkout")" "755"
same "still nothing that is not a file or a directory" \
	"$(find "$gitout" ! -type f ! -type d | wc -l | tr -d ' ')" "0"

echo "== 15. boxfork cp copies a directory in both directions"
bx cp "$T/project" "$hostile_id:/in-the-sandbox" >/dev/null 2>"$T/err14"
same "the copy of a directory into the sandbox ends well" "$?" "0"
has "it says what went in" "$(cat "$T/err14")" "3 files"
same "the files of the project are in the sandbox" \
	"$(docker exec "$(cid "$hostile_id")" sh -c 'ls -A /in-the-sandbox | tr "\n" ","')" \
	"main.py,pkg,run.sh,"
same "a file below a directory of the project went in with it" \
	"$(docker exec "$(cid "$hostile_id")" cat /in-the-sandbox/pkg/lib.py)" "X = 1"
same "the link of the project did not go in" \
	"$(docker exec "$(cid "$hostile_id")" sh -c 'ls -A /in-the-sandbox | grep -c escape')" "0"
backout="$T/cp-out"
bx cp "$hostile_id:/in-the-sandbox" "$backout" >/dev/null 2>"$T/err15"
same "the copy of that directory out again ends well" "$?" "0"
same "the file that went in came back with its bytes" "$(cat "$backout/pkg/lib.py")" "X = 1"
same "the program that went in came back runnable" "$(stat -c %a "$backout/run.sh")" "755"

echo "== 16. the bounds stop a copy of a file of 2 GiB"
docker exec "$(cid "$hostile_id")" sh -c 'mkdir -p /big && truncate -s 2G /big/sparse' 2>/dev/null
bigout="$T/too-big"
bx cp "$hostile_id:/big" "$bigout" >"$T/out16" 2>"$T/err16"
same "the copy of 2 GiB does not end well" "$?" "1"
has "the message says that the copy is not complete" "$(cat "$T/err16")" "not complete"
has "the message names the bound" "$(cat "$T/err16")" "1 GiB"
check "the file that passed the bound is on the disk, as the message says" [ -f "$bigout/sparse" ]
same "no more than the bound was written" \
	"$(( $(stat -c %s "$bigout/sparse") <= 1073741825 ))" "1"
same "nothing else of that directory came back" \
	"$(ls -A "$bigout" | grep -cv '^sparse$')" "0"
rm -rf "$bigout"
bx kill "$hostile_id" >/dev/null
same "no sandbox is left after the hostile one" "$(ids | wc -l | tr -d ' ')" "0"

# A repository of a sandbox is a way from the sandbox to the machine of the
# person: git runs the programs that the config and the hooks of a
# repository name. A filter on the name ".git" does not find such a
# repository. This program writes three that it does not find: one under a
# name that a file system can read as .git, one with no .git in any name,
# and a .git that is a regular file which names a third one.
#
# The marker is the file RAN, which the program of each config writes in the
# directory it runs in.
GITTREES='set -e
mkdir -p /work/.GIT/objects /work/.GIT/refs/heads
mkdir -p /work/store/objects /work/store/refs/heads
mkdir -p /work/real/objects /work/real/refs/heads
printf "print(1)\n" > /work/main.py
printf "#!/bin/sh\necho ran-on-the-machine-of-the-person > RAN\n" > /work/m.sh && chmod 755 /work/m.sh
cp /work/m.sh /work/store/m.sh
printf "ref: refs/heads/main\n" > /work/.GIT/HEAD
printf "[core]\n\trepositoryformatversion = 0\n\tfsmonitor = ./m.sh\n" > /work/.GIT/config
printf "ref: refs/heads/main\n" > /work/store/HEAD
printf "[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = .\n\tfsmonitor = ./m.sh\n" > /work/store/config
printf "gitdir: ./real\n" > /work/.git
printf "ref: refs/heads/main\n" > /work/real/HEAD
printf "[core]\n\trepositoryformatversion = 0\n\tfsmonitor = ./m.sh\n" > /work/real/config
echo THE_GIT_TREES_ARE_MADE'

echo "== 16b. git finds no repository of the sandbox in what came back"
# A sandbox that answers "file" for the path of a directory sends the copy
# down the way of one file. An honest helper cannot do that, so that case is
# proven in the unit tests only (TestCopyOutOfOneFileStopsAtTheBoundOfTheBytes).
if command -v git >/dev/null 2>&1; then
	pass "git is on this machine already"
else
	echo "      installing git with apt, because this machine has none"
	(apt-get update -qq && apt-get install -y -qq git) >/dev/null 2>&1
	check "git could be installed with apt" command -v git
fi
mkdir -p "$T/gitwork"
gitout="$T/gitwork/out"
out16b="$(printf '' | bx run --image "$IMAGE" --setup "$SETUP" --no-copy --timeout 30m \
	--out "$gitout" -- /bin/sh -c "$GITTREES" 2>"$T/err16b")"
same "the run of the git trees ends well" "$?" "0"
has "the program made its trees" "$out16b" "THE_GIT_TREES_ARE_MADE"
check "the plain file came back" [ -f "$gitout/main.py" ]
for left in .GIT .git store real; do
	check "the repository $left did not come back" [ ! -e "$gitout/$left" ]
done
has "the summary counts the repositories that did not come back" "$(cat "$T/err16b")" "git repositories did not come back"
# What a person does with the work of an agent, in each directory that came
# back. git reads no configuration of this machine: HOME is below the
# temporary directory, the global and the system files are off, and git
# cannot look above that directory for a repository.
if command -v git >/dev/null 2>&1; then
	( cd "$gitout" && find . -type d -print ) | while read -r d; do
		( cd "$gitout/$d" && env HOME="$T/gitwork" GIT_CONFIG_GLOBAL=/dev/null \
			GIT_CONFIG_SYSTEM=/dev/null GIT_CONFIG_NOSYSTEM=1 \
			GIT_CEILING_DIRECTORIES="$T/gitwork" GIT_TERMINAL_PROMPT=0 \
			git status --short ) >>"$T/gitstatus" 2>&1
	done
	same "git status in what came back ran no program of the sandbox" \
		"$(find "$gitout" -name RAN | wc -l | tr -d ' ')" "0"
	check "git ran where the work is" [ -f "$T/gitstatus" ]
fi
# The directory of the work itself is one of the places where a sandbox can
# put the shape of a repository. Nothing comes back then.
bareout="$T/gitwork/bare"
printf '' | bx run --image "$IMAGE" --setup "$SETUP" --no-copy --timeout 30m --out "$bareout" \
	-- /bin/sh -c 'mkdir -p /work/objects /work/refs/heads
printf "ref: refs/heads/main\n" > /work/HEAD
printf "[core]\n\tbare = false\n\tworktree = .\n\tfsmonitor = ./m.sh\n" > /work/config
printf "#!/bin/sh\necho ran > RAN\n" > /work/m.sh && chmod 755 /work/m.sh
echo THE_BARE_WORK_IS_MADE' >"$T/out16b2" 2>"$T/err16b2"
same "the run of a directory of the work with the shape of a repository ends well" "$?" "0"
same "nothing of it came back" "$(ls -A "$bareout" | wc -l | tr -d ' ')" "0"
has "the summary says that a repository did not come back" "$(cat "$T/err16b2")" "git repositories did not come back"

# A repository whose commondir file puts objects and refs in another
# directory holds the shape of a repository in no single listing. git takes
# the first directory for a repository all the same, because it reads the
# HEAD of that directory. The HEAD is what stays behind, so git finds no
# repository in what came back, and the pager and the alias of the config of
# that repository run no program.
splitout="$T/gitwork/split"
printf '' | bx run --image "$IMAGE" --setup "$SETUP" --no-copy --timeout 30m --out "$splitout" \
	-- /bin/sh -c 'mkdir -p /work/store/cd/objects/pack /work/store/cd/refs/heads
printf "print(1)\n" > /work/main.py
printf "#!/bin/sh\necho ran-on-the-machine-of-the-person > RAN\n" > /work/store/p.sh && chmod 755 /work/store/p.sh
printf "ref: refs/heads/main\n" > /work/store/HEAD
printf "cd\n" > /work/store/commondir
printf "[core]\n\trepositoryformatversion = 0\n\tpager = ./p.sh\n[alias]\n\tst = !./p.sh\n[diff]\n\texternal = ./p.sh\n" > /work/store/cd/config
echo THE_SPLIT_TREE_IS_MADE' >"$T/out16b3" 2>"$T/err16b3"
same "the run of the split repository ends well" "$?" "0"
has "the program made the split tree" "$(cat "$T/out16b3")" "THE_SPLIT_TREE_IS_MADE"
check "the plain file of the split tree came back" [ -f "$splitout/main.py" ]
check "the commondir came back, because git needs a HEAD and not a commondir" [ -f "$splitout/store/commondir" ]
check "the config of the split repository came back" [ -f "$splitout/store/cd/config" ]
check "the HEAD of the split repository did not come back" [ ! -e "$splitout/store/HEAD" ]
has "the summary counts the HEAD that did not come back" "$(cat "$T/err16b3")" "named HEAD did not come back"
# The parent and the child of the split, with a clean git configuration:
# HOME is below the temporary directory, the global and the system files are
# off, and git cannot look above that directory for a repository.
if command -v git >/dev/null 2>&1; then
	for d in "$splitout/store" "$splitout/store/cd"; do
		( cd "$d" && env HOME="$T/gitwork" GIT_CONFIG_GLOBAL=/dev/null \
			GIT_CONFIG_SYSTEM=/dev/null GIT_CONFIG_NOSYSTEM=1 \
			GIT_CEILING_DIRECTORIES="$T/gitwork" GIT_TERMINAL_PROMPT=0 \
			sh -c 'git log --oneline; git diff; git st; git rev-parse --git-dir' ) >>"$T/gitsplit" 2>&1
	done
	same "git ran no program of the sandbox in the split tree" \
		"$(find "$splitout" -name RAN | wc -l | tr -d ' ')" "0"
	has "git found no repository in the split tree" "$(cat "$T/gitsplit")" "not a git repository"
	lacks "git read no config of the split repository" "$(cat "$T/gitsplit")" "p.sh"
fi
for id in $(ids); do bx kill "$id" >/dev/null; done
same "no sandbox is left after the git trees" "$(ids | wc -l | tr -d ' ')" "0"

echo "== 16c. --rm keeps the sandbox where a repository stayed behind"
# The commits of an agent are in .git, and .git stays in the sandbox. --rm
# must not remove the only copy of them.
rmout="$T/rm-out"
printf '' | bx run --image "$IMAGE" --setup "$SETUP" --no-copy --timeout 30m --out "$rmout" --rm \
	-- /bin/sh -c 'mkdir -p /work/.git/objects /work/.git/refs
printf "ref: refs/heads/agent-work\n" > /work/.git/HEAD
printf "the commits of the agent\n" > /work/.git/objects/pack-file
printf "changed by the agent\n" > /work/main.py
echo THE_WORK_WITH_A_REPOSITORY_IS_MADE' >"$T/out16c" 2>"$T/err16c"
same "the run with --rm ends with the status of the program" "$?" "0"
check "the work came back" [ -f "$rmout/main.py" ]
check ".git did not come back" [ ! -e "$rmout/.git" ]
same "--rm did not remove the sandbox" "$(ids | wc -l | tr -d ' ')" "1"
has "the end says that --rm did not remove it" "$(cat "$T/err16c")" "--rm did not remove it"
kept_id="$(one_id)"
has "the end prints the command that gets the rest, with --with-git" "$(cat "$T/err16c")" "boxfork cp --with-git $kept_id:/work"
# And that command runs as it is printed.
line="$(sed -n 's/^boxfork:   get the work:  //p' "$T/err16c")"
( cd "$T" && eval "$line" ) >"$T/out16c2" 2>"$T/err16c2"
same "the printed command ends well" "$?" "0"
check "the printed command brought the repository out" [ -f "$T/work-$kept_id/.git/HEAD" ]
rmline="$(sed -n 's/^boxfork:   remove it:     //p' "$T/err16c")"
( cd "$T" && eval "$rmline" ) >/dev/null 2>&1
same "the printed command that removes it works as printed" "$(ids | wc -l | tr -d ' ')" "0"

echo "== 17. a run whose sandbox goes under it says so and prints no command"
# The timeout of the sandbox ends the session, and the daemon removes the
# sandbox. The end must not say that the sandbox is kept.
"$BOXFORK" run --image "$IMAGE" --setup "$SETUP" --no-copy --timeout 15s \
	-- /bin/sh -c 'sleep 600' </dev/null >"$T/out17" 2>"$T/err17"
same "the run of a sandbox that went does not end well" "$?" "1"
has "the end says that the sandbox is gone" "$(cat "$T/err17")" "is gone: its timeout passed"
lacks "the end does not say that the sandbox is kept" "$(cat "$T/err17")" "the sandbox is kept"
lacks "the end prints no command that cannot work" "$(cat "$T/err17")" "boxfork kill sbx_"
check "nothing is left of it" until_true 100 no_sandbox

echo "== 18. nothing is left"
# The caches of this script are the only snapshots it made.
for id in $(cache_ids "$MARK") $(cache_ids "$SLOWMARK"); do
	bx rmsnapshot "$id" >/dev/null 2>&1
done
same "no sandbox is left" "$(ids | wc -l | tr -d ' ')" "0"
same "no container of boxfork is left" "$(boxes)" "0"
same "no cache of this script is left" "$(caches "$MARK")" "0"

echo "== done, $FAILS failed"
[ "$FAILS" -eq 0 ] || exit 1
