#!/bin/sh
# Proves the process isolation mode on a real kernel: a sandbox is a folder
# and a Linux user of its own, and its programs are plain processes of the
# container the daemon runs in. There is no container for a sandbox, so the
# kernel alone keeps two sandboxes apart: a user for each, Landlock, a
# seccomp filter, no new privileges, and a limit of processes.
#
# It checks what a user sees: two sandboxes run commands; one cannot read,
# list or write the folder of the other, cannot signal its processes and
# cannot read their environment, not even off a command line; a write
# outside its folder is refused; a system call the seccomp filter refuses
# is refused, and a program still starts programs and threads; a socket of
# the internet that is not TCP is refused, so the kernel's port rules hold;
# a sandbox with its network off reaches no port at all; the limit of
# processes holds; a port bridge reaches the sandbox's own range of ports
# and no other; a snapshot, a fork and a reset work; the daemon is killed
# and started again and the sandbox is still there and answers; a shared
# volume keeps each sandbox's files from the other; a volume is not
# mounted in a folder that a sandbox owns; no sandbox gets the user or the
# group of an account of the machine; where the machine has an NVIDIA GPU,
# a sandbox given the GPU uses it and a sandbox given none cannot open its
# device file; and nothing is left at the end, neither a folder nor a user.
#
#   CONFINED=/tmp/confined BOXFORK=/tmp/boxfork sh process.sh
#
# A sandbox runs the probe as a user of its own, so put the probe where
# every user may read and run it, such as /tmp or /usr/local/bin, and not
# in /root: the proof stops at its start where the probe is not there.
#
# Run it in a container with the default rights of Docker, with no
# --privileged and no --cap-add: that is the shape of the rented container
# this mode is for. Give the container an init as well, with --init. The
# processes of a sandbox are not tied to the life of the daemon, so they
# are collected by the container's init when they end, and a container
# without one leaves them as they are. A run without --init proves the
# same checks and ends with those processes left behind.
#
# It starts a daemon of its own, because the mode is a flag of the daemon
# and because one check kills the daemon and starts it again. The daemon
# needs root in its container for the users, which a container gives by
# default.
#
# Needs the boxfork command, the confined probe of scripts/proof/confined,
# and python3 for the server of the port bridge and for its client. Build
# the probe for the chip of the container:
#
#   CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /tmp/confined \
#       ./scripts/proof/confined
#
# A shell cannot make most of the system calls this proof is about, and
# the ones it can were already refused by the rights of the container,
# which proves nothing about the seccomp filter. The probe makes them
# itself and prints the kernel's own answer.
# Exits 1 if a check failed.
set -u
BOXFORK="${BOXFORK:-boxfork}"
CONFINED="${CONFINED:?give the path of the confined probe as CONFINED, built with: CGO_ENABLED=0 GOOS=linux go build -o /tmp/confined ./scripts/proof/confined}"
# Not 7070: a daemon of the machine may have that one.
PORT="${PORT:-7171}"
# The most processes one sandbox's user may have at once. Low enough that a
# sandbox reaches it in a moment, high enough for the commands of the other
# checks.
PIDS="${PIDS:-48}"
PY="${PY:-python3 -I}"
T="$(mktemp -d)"
DATA="${DATA:-$T/data}"
FAILS=0
# The daemon and the port bridges run in the background. A script that ends
# early, by a failure or by a signal, must leave none of them: the daemon
# holds a port of this container and each bridge holds another.
daemon=""
pfpid=""
pf2pid=""
# The accounts that the proof puts in the machine's own lists are taken out
# again however it ends; see the section "start".
unaccount() {
	for f in /etc/passwd /etc/group; do
		grep -v '^proof\(image\|group\)[0-9]*:' "$f" >"$f.proof" && cat "$f.proof" >"$f"
		rm -f "$f.proof"
	done
}
gone() {
	for p in $pfpid $pf2pid $daemon; do kill "$p" 2>/dev/null; done
	unaccount
}
trap gone EXIT HUP INT TERM
pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS + 1)); }
check() { what="$1"; shift; if "$@" >/dev/null 2>&1; then pass "$what"; else bad "$what"; fi; }
# same <what> <got> <want>
same() { if [ "$2" = "$3" ]; then pass "$1"; else bad "$1: got [$2], want [$3]"; fi; }
has() { case "$2" in *"$3"*) pass "$1" ;; *) bad "$1: [$2] does not hold [$3]" ;; esac; }
lacks() { case "$2" in *"$3"*) bad "$1: [$2] holds [$3]" ;; *) pass "$1" ;; esac; }

export BOXFORK_URL="http://127.0.0.1:$PORT"
bx() { "$BOXFORK" "$@"; }
# until_true <tenths of a second> <command...>
until_true() { n="$1"; shift; k=0; while [ "$k" -lt "$n" ]; do "$@" >/dev/null 2>&1 && return 0; sleep 0.1; k=$((k + 1)); done; return 1; }
# The daemon prints its report as JSON with one field a line.
field() { sed -n "s/.*\"$1\": *\"\\([^\"]*\\)\".*/\\1/p" | head -n 1; }
flag() { sed -n "s/.*\"$1\": *\\([a-z]*\\).*/\\1/p" | head -n 1; }
number() { sed -n "s/.*\"$1\": *\\([0-9]*\\).*/\\1/p" | head -n 1; }
# serve starts the daemon and waits until it answers.
#
# --block-metadata off is needed: a sandbox of this mode is on the network
# of the container, and the daemon cannot keep it from the cloud metadata
# service, so "require" refuses to start and "auto" only warns.
#
# The API key is written into the data directory at the first start, so it
# is read after the start and not before.
# The daemon's own environment holds what a rented container's does: a
# search path of its own, a variable of the GPU stack, a token, and one more
# name that --pass-env gives to sandboxes.
DAEMON_PATH="/opt/proof/bin:$PATH"
serve() {
	env PATH="$DAEMON_PATH" NVIDIA_DRIVER_CAPABILITIES=compute PROOF_TOKEN=tok_not_for_sandboxes PROOF_PASSED=passed \
		"$BOXFORK" serve --isolation process --listen "127.0.0.1:$PORT" --data-dir "$DATA" \
		--block-metadata off --pids-limit "$PIDS" --pass-env PROOF_PASSED >>"$T/daemon.log" 2>&1 &
	daemon=$!
	k=0
	while [ "$k" -lt 600 ]; do
		if [ -f "$DATA/api-key" ]; then
			BOXFORK_API_KEY="$(cat "$DATA/api-key")"
			export BOXFORK_API_KEY
			"$BOXFORK" info >/dev/null 2>&1 && return 0
		fi
		sleep 0.1
		k=$((k + 1))
	done
	return 1
}
# answers <sandbox>: true while a command runs in the sandbox
answers() { bx exec "$1" -- true >/dev/null 2>&1; }
# named_port <sandbox>: true once the server in the sandbox has named the
# port of its own range that it took
named_port() { bx exec "$1" 'grep -q "^port " serve.log' >/dev/null 2>&1; }
# boxes: how many sandboxes the daemon has
boxes() { bx ls | tail -n +2 | wc -l | tr -d ' '; }
# users: how many users of sandboxes the machine's own list of users holds
users() { grep -c '^boxfork[0-9]' /etc/passwd || true; }
# folders: how many sandbox folders the engine has
folders() { ls -A "$DATA/process/sandboxes" 2>/dev/null | wc -l | tr -d ' '; }
no_folder() { [ "$(folders)" = 0 ]; }
no_user() { [ "$(users)" = 0 ]; }

# The server of the port bridge. It walks the sandbox's own range and takes
# the first port it can, so that no check rests on one port staying free,
# and it names the port it got.
cat >"$T/server.py" <<'EOF'
import os, socket, sys

lo, hi = int(os.environ["BOXFORK_PORT_MIN"]), int(os.environ["BOXFORK_PORT_MAX"])
page = b"hello from the sandbox"
s = socket.socket()
for port in range(lo, hi + 1):
    try:
        s.bind(("127.0.0.1", port))
        break
    except OSError:
        continue
else:
    print("no port of %d to %d is free" % (lo, hi), flush=True)
    sys.exit(1)
s.listen(16)
print("port %d" % s.getsockname()[1], flush=True)
while True:
    conn, _ = s.accept()
    conn.recv(65536)
    conn.sendall(b"HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s" % (len(page), page))
    conn.close()
EOF
# Its client: one request to the local address the bridge printed, and what
# came back after the headers. A bridge that is refused answers nothing, so
# the client says what ended the connection instead.
cat >"$T/client.py" <<'EOF'
import socket, sys

host, port = sys.argv[1].rsplit(":", 1)
got = b""
try:
    s = socket.create_connection((host, int(port)), 30)
    s.settimeout(30)
    s.sendall(b"GET / HTTP/1.0\r\n\r\n")
    while True:
        part = s.recv(65536)
        if not part:
            break
        got += part
    s.close()
except OSError as err:
    print("the connection ended: %s" % err)
print(got.decode("utf-8", "replace").rsplit("\r\n\r\n", 1)[-1])
EOF
# How many processes a sandbox can start before the kernel refuses it one
# more. A shell says this in its own words, and the shell of a container is
# not always the same shell, so the count and the kernel's reason are read
# from a program that forks itself.
cat >"$T/forks.py" <<'EOF'
import os, sys, time

want = int(sys.argv[1])
n = 0
try:
    while n < want:
        if os.fork() == 0:
            time.sleep(120)
            os._exit(0)
        n += 1
except OSError as err:
    print("stopped at %d: %s" % (n, err))
else:
    print("not stopped: %d started" % n)
EOF

# The watcher of section 12. It runs in one sandbox as that sandbox's user
# and reads every command line and every environment of the machine it can,
# over and over, for a secret it reads from a file of its own folder: on its
# own command line the secret would be found there by itself. A word that
# is base64 is read packed as well, because that is how a spec on a command
# line would carry it. It counts the launchers it saw, because a watch that
# saw none proves nothing.
cat >"$T/watch.py" <<'EOF'
import base64, os, re

secret = open("secret.txt", "rb").read().strip()
seen = found = 0
where = ""
# A word that can be base64 of either alphabet, without its padding.
PACKED = re.compile(rb"^[A-Za-z0-9_+/-]{16,}$")


def holds(data):
    if secret in data:
        return True
    for word in data.split(b"\0"):
        word = word.rstrip(b"=")
        # A length that leaves one character over is no base64 at all.
        if not PACKED.match(word) or len(word) % 4 == 1:
            continue
        if secret in base64.urlsafe_b64decode(word + b"=" * (-len(word) % 4)):
            return True
    return False


while not os.path.exists("stop"):
    for pid in os.listdir("/proc"):
        if not pid.isdigit():
            continue
        for name in ("cmdline", "environ"):
            try:
                with open("/proc/%s/%s" % (pid, name), "rb") as f:
                    data = f.read()
            except OSError:
                continue
            if name == "cmdline" and b"\0confine\0" in data:
                seen += 1
            if holds(data):
                found += 1
                where = "%s of %s: %s" % (name, pid, data[:200].replace(b"\0", b" ").decode("utf-8", "replace"))
print("seen %d found %d" % (seen, found))
if where:
    print("where " + where)
EOF
# Makes a sandbox with a secret in its environment, read from a file. On
# the command line of boxfork create the secret would be on the command
# line of a process of this container, where the watcher finds it, and
# that would be this script's doing and not the daemon's.
cat >"$T/create.py" <<'EOF'
import json, os, sys, urllib.request

secret = open(sys.argv[1]).read().strip()
req = urllib.request.Request(
    os.environ["BOXFORK_URL"] + "/v1/sandboxes",
    data=json.dumps({"env": {"THE_SECRET": secret}, "timeout_seconds": 1800}).encode(),
    headers={"Authorization": "Bearer " + os.environ["BOXFORK_API_KEY"], "Content-Type": "application/json"},
    method="POST",
)
print(json.load(urllib.request.urlopen(req, timeout=120))["id"])
EOF

# What a program of the C library does to start another program or a
# thread. glibc tries clone3 first for a thread and for posix_spawn, and
# falls back to clone when the call does not exist.
cat >"$T/spawn.py" <<'EOF'
import os, subprocess, threading

pid = os.fork()
if pid == 0:
    os._exit(7)
_, status = os.waitpid(pid, 0)
print("fork ok" if os.WEXITSTATUS(status) == 7 else "fork failed")
box = []
t = threading.Thread(target=lambda: box.append(1))
t.start()
t.join()
print("thread ok" if box == [1] else "thread failed")
print("subprocess ok" if subprocess.run(["/bin/sh", "-c", "exit 3"]).returncode == 3 else "subprocess failed")
pid = os.posix_spawn("/bin/sh", ["sh", "-c", "exit 5"], dict(os.environ))
_, status = os.waitpid(pid, 0)
print("posix_spawn ok" if os.WEXITSTATUS(status) == 5 else "posix_spawn failed")
EOF

# runnable <path>: true where a user that is not root may read and run the
# file at path. A sandbox runs as such a user, and a program it cannot run
# answers nothing: each check that runs it would fail with an empty answer
# and say nothing of why. The user is nobody (65534); a container that
# maps no such user is asked about the mode of the file and of each
# directory on the way to it instead.
runnable() {
	$PY -c '
import os, sys
path = sys.argv[1]
try:
    os.setgroups([])
    os.setgid(65534)
    os.setuid(65534)
except OSError:
    p = os.path.realpath(path)
    ok = os.stat(p).st_mode & 0o005 == 0o005
    while ok and p != "/":
        p = os.path.dirname(p)
        ok = os.stat(p).st_mode & 0o001 != 0
    sys.exit(0 if ok else 1)
sys.exit(0 if os.access(path, os.R_OK | os.X_OK) else 1)
' "$1" 2>/dev/null
}
# stop_unless_runnable <what> <path>: stops the proof where a sandbox could
# not run the file, and says where to put it
stop_unless_runnable() {
	if runnable "$2"; then
		pass "a user that is not root can read and run $1 ($2), as a sandbox has to"
		return
	fi
	bad "a user that is not root cannot read and run $1, $2, so a sandbox cannot run it"
	echo "      Put it where every user may read and run it, with mode 0755 and each directory on the way open to every user, such as /tmp or /usr/local/bin and not /root. $3"
	echo "== done, every other check needs it"
	rm -rf "$T"
	exit 1
}

echo "== start"
check "python3 is there for the server of the bridge and for its client" $PY -c 'import socket'
check "the confined probe is there and runs" "$CONFINED" write "$T/probe.txt"
stop_unless_runnable "the confined probe" "$CONFINED" "Then give its path as CONFINED."
same "this container is root, which the mode needs for the users" "$(id -u)" "0"
# The premise of the mode. A container that can make namespaces makes a
# container for each sandbox, and then nothing below is the kernel's own
# doing. CAP_SYS_ADMIN is bit 21 of the set, and the default rights of
# Docker leave it out.
caps="$(sed -n 's/^CapEff:[[:space:]]*//p' /proc/self/status)"
check "it has no CAP_SYS_ADMIN, so it can make no namespace of its own (capabilities $caps)" \
	[ "$((0x$caps >> 21 & 1))" = 0 ]
same "no user of a sandbox is in the machine's list of users yet" "$(users)" "0"
# An image keeps accounts of its own, and the engine must give a sandbox no
# user and no group of one: that sandbox would own the account's files. So
# the proof puts an account where each window of users the engine has had
# starts: 1000, where it started in a container of 65,536 users before
# release 0.4.1 (the image of the first rented container had ubuntu there);
# 40000, where it starts there now; and 500000, where it starts in a
# container that maps every user. A user of each, and a group at the next
# number. The lists as they are then are what the checks of section 1 read.
for id in 1000 40000 500000; do
	printf 'proofimage%s:x:%s:%s::/nonexistent:/usr/sbin/nologin\n' "$id" "$id" "$id" >>/etc/passwd
	printf 'proofgroup%s:x:%s:\n' "$((id + 1))" "$((id + 1))" >>/etc/group
done
cp /etc/passwd "$T/passwd.before"
cp /etc/group "$T/group.before"
if serve; then
	pass "the daemon came up in the process isolation mode"
else
	bad "the daemon did not come up"
	echo "      the daemon said: $(tail -n 5 "$T/daemon.log")"
	echo "== done, every other check needs it"
	rm -rf "$T"
	exit 1
fi
# The daemon puts its helper there, and a sandbox runs every program of
# its own through it.
stop_unless_runnable "the helper of the daemon" /.boxfork/guest "The daemon puts it there itself, so a directory on the way that only root may enter is the machine's doing."
info="$(bx info --json)"
same "it reports the process isolation" "$(printf '%s' "$info" | field isolation)" "process"
same "and that it makes no container" "$(printf '%s' "$info" | field engine)" "process"
has "it warned at its start that the kernel is open to every sandbox" "$(cat "$T/daemon.log")" "Run only code you trust"
release="$(printf '%s' "$info" | field release)"
abi="$(printf '%s' "$info" | number landlock_abi)"
ports="$(printf '%s' "$info" | flag ports)"
check "it reports the kernel it runs on ($release)" [ -n "$release" ]
check "and how much Landlock that kernel has (ABI $abi)" [ "${abi:-0}" -ge 1 ]
case "$ports" in
true | false) pass "and whether the kernel holds a sandbox to its own range of ports ($ports)" ;;
*) bad "it reports no measurement of the ports of a sandbox: [$ports]" ;;
esac

echo "== 1. two sandboxes run commands"
a="$(bx create --timeout 30m)"
b="$(bx create --timeout 30m)"
check "the first sandbox was created" [ -n "$a" ]
check "the second was created" [ -n "$b" ]
if [ -z "$a" ] || [ -z "$b" ]; then
	bad "two sandboxes are what every check below is about"
	echo "      the daemon said: $(tail -n 5 "$T/daemon.log")"
	echo "== done, $FAILS failed"
	rm -rf "$T"
	exit 1
fi
same "a command runs in the first" "$(bx exec "$a" -- echo one)" "one"
same "and in the second" "$(bx exec "$b" -- echo two)" "two"
same "both are running" "$(boxes)" "2"
uida="$(bx exec "$a" -- id -u)"
uidb="$(bx exec "$b" -- id -u)"
# two_numbers <a> <b>: true where both are numbers and not the same one
two_numbers() {
	for n in "$1" "$2"; do case "$n" in "" | *[!0-9]*) return 1 ;; esac; done
	[ "$1" != "$2" ]
}
check "each runs as a user of its own ($uida and $uidb)" two_numbers "$uida" "$uidb"
# The accounts of the machine, as the lists named them before the daemon
# made a sandbox, whose user or group is the number: none may be a
# sandbox's. A floor such as "1000 or more" cannot fail where the engine
# itself starts there, and ubuntu has 1000.
account() { awk -F: -v id="$1" '$3 == id || $4 == id { print $1 }' "$T/passwd.before"; awk -F: -v id="$1" '$3 == id { print $1 }' "$T/group.before"; }
gida="$(bx exec "$a" -- id -g)"
gidb="$(bx exec "$b" -- id -g)"
same "each is in the group of its own number" "$gida $gidb" "$uida $uidb"
same "and neither is the user or the group of an account of the machine itself (groups $gida and $gidb)" \
	"$(account "$uida")$(account "$gida")$(account "$uidb")$(account "$gidb")" ""
# The engine writes the user into the machine's own list, so that a program
# of the sandbox that asks who it is gets an answer.
same "the user of the first has a name on the machine" "$(bx exec "$a" -- whoami)" "boxfork$uida"
same "and the user of the second as well" "$(bx exec "$b" -- whoami)" "boxfork$uidb"
same "the machine's list of users holds the two of them" "$(users)" "2"
dira="$(bx exec "$a" -- pwd)"
dirb="$(bx exec "$b" -- pwd)"
check "each starts in a folder of its own" [ "$dira" != "$dirb" ]
case "$dira" in
"$DATA/process/sandboxes/"?*) pass "and the folder is the one the engine made for it ($dira)" ;;
*) bad "the folder of the first sandbox is [$dira], not one under $DATA/process/sandboxes" ;;
esac
same "the engine has a folder for each of them" "$(folders)" "2"
# What a sandbox takes from the daemon's environment: the search paths and
# the variables of the GPU stack, and a name --pass-env gives; no other
# variable, such as a token of the machine's owner.
same "a sandbox has the daemon's PATH" "$(bx exec "$a" 'echo $PATH')" "$DAEMON_PATH"
same "and a variable of the GPU stack" "$(bx exec "$a" 'echo $NVIDIA_DRIVER_CAPABILITIES')" "compute"
same "and the name --pass-env gives" "$(bx exec "$a" 'echo $PROOF_PASSED')" "passed"
same "and no other variable of the daemon, such as a token" "$(bx exec "$a" 'echo ${PROOF_TOKEN:-absent}')" "absent"
own="$(bx create --timeout 5m --env PATH=/usr/bin:/bin)"
same "a creator's own PATH wins over the daemon's" "$(bx exec "$own" 'echo $PATH')" "/usr/bin:/bin"
bx kill "$own" >/dev/null 2>&1
# The folder is the one place a client may write a file, and it is told so.
same "the sandbox reports that folder as its workdir" "$(bx ls | awk -v id="$a" '$1 == id {print $NF}')" "$dira"
# Nothing holds a sandbox of this mode to a number of CPUs or to an amount
# of memory, so a sandbox reports neither and a request for one is refused.
out="$($PY -c '
import json, os, sys, urllib.request
req = urllib.request.Request(os.environ["BOXFORK_URL"] + "/v1/sandboxes/" + sys.argv[1], headers={"Authorization": "Bearer " + os.environ["BOXFORK_API_KEY"]})
d = json.load(urllib.request.urlopen(req, timeout=60))
print("cpus=%s memory_mb=%s" % (d.get("cpus"), d.get("memory_mb")))' "$a" 2>&1)"
same "the sandbox reports no limit of CPUs or of memory, since none holds" "$out" "cpus=0 memory_mb=0"
out="$(bx create --timeout 5m --memory-mb 64 2>&1)"
same "a request for an amount of memory is refused" "$?" "1"
has "and the refusal says why" "$out" "control groups are read-only"

echo "== 2. a sandbox writes in its own folder and nowhere else"
has "it writes a file in its folder" "$(bx exec "$a" -- "$CONFINED" write "$dira/mine.txt")" "allowed"
same "and reads it back" "$(bx exec "$a" -- cat "$dira/mine.txt")" "confined"
out="$(bx exec "$a" -- "$CONFINED" write /tmp/escape)"
has "a write to /tmp is refused" "$out" "refused"
has "and the kernel's reason is that it may not" "$out" "permission denied"
out="$(bx exec "$a" -- "$CONFINED" write /usr/local/escape)"
has "a write to /usr/local is refused" "$out" "refused"
has "and the kernel's reason there as well" "$out" "permission denied"
check "nothing of the sandbox is in /tmp" [ ! -e /tmp/escape ]
check "nor in /usr/local" [ ! -e /usr/local/escape ]
# What refused the write to /tmp was Landlock and not the rights of the
# folder: /tmp is open to every user of this container, so the user of the
# sandbox would be free to write there.
has "and /tmp is open to every user here, so nothing but Landlock refused that write" "$(ls -ld /tmp)" "rwxrwxrwt"
printf 'copied\n' >"$T/local.txt"
out="$(bx cp "$T/local.txt" "$a:/tmp/local.txt" 2>&1)"
has "a file a client copies to /tmp is refused" "$out" "outside the paths this sandbox may write"
has "and the refusal names the folder it may be written in" "$out" "$dira"
check "a file a client copies into the folder is written" bx cp "$T/local.txt" "$a:$dira/local.txt"
same "and the sandbox reads it" "$(bx exec "$a" -- cat local.txt)" "copied"
out="$(bx run --no-copy --image process:local -- /bin/true 2>&1)"
has "boxfork run is refused in this mode, and says what to use instead" "$out" "boxfork create"

echo "== 3. one sandbox cannot reach the files of another"
out="$(bx exec "$b" -- ls "$dira" 2>&1)"
st=$?
check "it cannot list the folder of the other" [ "$st" != 0 ]
has "and the kernel's reason is that it may not" "$out" "Permission denied"
lacks "and the listing names no file of the other" "$out" "mine.txt"
out="$(bx exec "$b" -- cat "$dira/mine.txt" 2>&1)"
st=$?
check "it cannot read a file of the other" [ "$st" != 0 ]
has "and the kernel's reason there as well" "$out" "Permission denied"
lacks "and it reads nothing of that file" "$out" "confined"
out="$(bx exec "$b" -- "$CONFINED" write "$dira/theirs.txt")"
has "it cannot write into the folder of the other" "$out" "refused"
check "and no file of it was made there" [ ! -e "$dira/theirs.txt" ]
# Two walls and not one: Landlock gives a sandbox no path into the engine's
# folder but its own folder and its volumes. So a folder that its owner
# opened to every user is still not readable by another sandbox.
bx exec "$a" 'chmod 755 . && echo opened-to-all >open.txt && chmod 644 open.txt' >/dev/null
has "the first sandbox opened its folder and a file in it to every user" "$(ls -ld "$dira")" "drwxr-xr-x"
out="$(bx exec "$b" -- cat "$dira/open.txt" 2>&1)"
st=$?
check "the other still cannot read that file" [ "$st" != 0 ]
has "and what refuses it is Landlock, since its user would be let in" "$out" "Permission denied"
lacks "and it reads nothing of it" "$out" "opened-to-all"
bx exec "$a" 'chmod 700 .' >/dev/null
# The cost of that wall, which the docs name: / is on the way to the
# engine's folder, so a sandbox cannot list it.
bx exec "$a" -- ls / >/dev/null 2>&1
st=$?
check "a sandbox cannot list /, which is on the way to the engine's folder" [ "$st" != 0 ]

echo "== 4. one sandbox cannot signal the processes of another, nor read their environment"
pida="$(bx exec "$a" 'nohup sleep 300 >/dev/null 2>&1 & echo $!')"
# The default is a name and not a number: /proc of an empty number is /proc
# itself, which is there, and the check would pass without a process.
check "a process of the first sandbox runs ($pida)" until_true 300 test -d "/proc/${pida:-none}"
# Through the shell of the sandbox: kill is a shell builtin, and a
# container need carry no program of that name.
out="$(bx exec "$b" "kill -TERM $pida" 2>&1)"
st=$?
check "the other sandbox cannot signal it" [ "$st" != 0 ]
has "and the kernel's reason is that it may not" "$out" "Operation not permitted"
check "and the process is still there" test -d "/proc/$pida"
out="$(bx exec "$b" -- cat "/proc/$pida/environ" 2>&1)"
st=$?
check "the other sandbox cannot read its environment" [ "$st" != 0 ]
has "and the kernel's reason there as well" "$out" "Permission denied"
lacks "and it reads no variable of it" "$out" "BOXFORK_PORT_MIN"
# A limit of this mode, which the design accepts and the docs name: the
# processes of every sandbox are processes of one container, so their
# command lines are there for all of them to read.
has "it does read the command line of that process, which this mode does not hide" \
	"$(bx exec "$b" "tr '\\0' ' ' </proc/$pida/cmdline")" "sleep"

echo "== 5. what the seccomp filter refuses"
# ptrace is the filter's own proof. Nothing else stops a process from
# asking to be traced: a container of the default rights of Docker allows
# it to a process of its own user, so the refusal is the filter's and
# nothing else's. Measured: a daemon whose launcher applies no filter lets
# this one through, and nothing else refuses it.
out="$(bx exec "$a" -- "$CONFINED" ptrace)"
has "ptrace is refused" "$out" "refused"
has "and by the filter, which answers EPERM" "$out" "operation not permitted"
# io_uring is refused as well, but not by this filter alone: the seccomp
# profile of the container refuses it on a machine whose Docker has it in
# that profile, and then the filter is the second of two. The check is
# that a sandbox cannot make the call, whichever of the two refused it.
out="$(bx exec "$a" -- "$CONFINED" iouring)"
has "io_uring is refused as well" "$out" "refused"
has "and with EPERM" "$out" "operation not permitted"

# A filter that refused what a program needs to start another program or
# a thread would be a sandbox nothing runs in. The filter refuses clone
# only for the flags that make a namespace, and answers clone3 "no such
# call", which the C library takes as the sign to fall back to clone. The
# programs of this container are linked against glibc, which tries clone3
# first for a thread and for posix_spawn; Go's runtime uses clone.
has "a Go program starts a program and threads" "$(bx exec "$a" -- "$CONFINED" spawn)" "spawn: allowed"
has "a plain fork made with clone goes through" "$(bx exec "$a" -- "$CONFINED" clone none)" "clone none: allowed"
has "clone3 is answered as a call that does not exist" "$(bx exec "$a" -- "$CONFINED" clone3)" "function not implemented"
has "a clone that makes a user namespace is refused" "$(bx exec "$a" -- "$CONFINED" clone newuser)" "refused (operation not permitted)"
has "and one that makes a namespace of the network" "$(bx exec "$a" -- "$CONFINED" clone newnet)" "refused (operation not permitted)"
bx exec --stdin "$a" 'cat >spawn.py' <"$T/spawn.py" >/dev/null
out="$(bx exec "$a" -- python3 -I spawn.py 2>&1)"
has "a program of the C library forks" "$out" "fork ok"
has "and starts a thread" "$out" "thread ok"
has "and starts a program through subprocess" "$out" "subprocess ok"
has "and through posix_spawn" "$out" "posix_spawn ok"

echo "== 6. each sandbox has a range of TCP ports of its own"
pmina="$(bx exec "$a" 'echo $BOXFORK_PORT_MIN')"
pmaxa="$(bx exec "$a" 'echo $BOXFORK_PORT_MAX')"
pminb="$(bx exec "$b" 'echo $BOXFORK_PORT_MIN')"
pmaxb="$(bx exec "$b" 'echo $BOXFORK_PORT_MAX')"
check "the first sandbox is told a range ($pmina to $pmaxa)" [ "${pmina:-0}" -lt "${pmaxa:-0}" ]
check "the second is told another ($pminb to $pmaxb)" [ "${pminb:-0}" -lt "${pmaxb:-0}" ]
check "and the two ranges do not meet" [ "$pmaxa" -lt "$pminb" ]
# The window of the ranges lies below the ports the kernel picks for itself,
# so that no such port is ever in a sandbox's range: neither the local port
# of an outgoing connection nor a port a program asks the kernel to pick.
eph="$(awk '{print $1}' /proc/sys/net/ipv4/ip_local_port_range)"
pfrom="$(printf '%s' "$info" | number ports_from)"
pto="$(printf '%s' "$info" | number ports_to)"
check "the daemon reports the window the ranges come from ($pfrom to $pto)" [ "${pto:-0}" -gt "${pfrom:-0}" ]
check "and the window ends below the ports the kernel picks for itself, from $eph" [ "${pto:-99999}" -lt "${eph:-0}" ]
check "the range of each sandbox is inside the window" sh -c "[ $pmina -ge ${pfrom:-99999} ] && [ $pmaxb -le ${pto:-0} ]"
check "and touches no port the kernel picks for itself" sh -c "[ $pmaxa -lt ${eph:-0} ] && [ $pmaxb -lt ${eph:-0} ]"
# So a program of a sandbox with a network may ask the kernel to pick a
# port, as a kernel of Jupyter or a test runner does: the port it gets is no
# sandbox's.
out="$(bx exec "$a" -- "$CONFINED" anyport)"
got="$(printf '%s' "$out" | sed -n 's/^anyport: allowed \([0-9]*\).*/\1/p')"
check "a sandbox with a network binds port 0 and gets a port ($out)" [ -n "$got" ]
check "and the port is outside the window of every sandbox's range" [ "${got:-0}" -gt "${pto:-99999}" ]
has "a port of its own range answers the first sandbox" "$(bx exec "$a" -- "$CONFINED" ports)" "of $pmina to $pmaxa"
has "and one of its own answers the second" "$(bx exec "$b" -- "$CONFINED" ports)" "of $pminb to $pmaxb"
# The daemon measures at its start whether the kernel really holds a
# sandbox to its range, because a kernel can report the Landlock ABI, take
# the rules without a word and hold nothing to them. The check here is that
# the report is honest in both directions: a daemon that says yes where the
# kernel enforces nothing promises what it cannot keep, and one that says
# no where the kernel does enforce refuses a sandbox with no network for no
# reason.
# The daemon measures at its start whether the kernel really holds a
# sandbox to its range: it holds a thread to a sandbox's own Landlock rules
# and seccomp filter, and listens on a port no rule allows and connects to
# one, each with the system call itself and with the Go library. The check
# here is that the report is honest in both directions: a daemon that says
# yes where the kernel enforces nothing promises what it cannot keep, and
# one that says no where the kernel does enforce refuses a sandbox with no
# network for no reason.
own="$(bx exec "$a" -- "$CONFINED" ports | sed -n 's/^ports: \([0-9]*\) of.*/\1/p')"
has "a raw bind of a port of its own range answers the first sandbox" "$(bx exec "$a" -- "$CONFINED" rawbind "${own:-0}")" "allowed"
if [ "$ports" = true ]; then
	out="$(bx exec "$b" -- "$CONFINED" bind "$pmina")"
	has "the kernel refuses the second sandbox a listener of the Go library on a port of the first one's range" "$out" "refused"
	has "and the reason is a rule of the kernel" "$out" "permission denied"
	out="$(bx exec "$b" -- "$CONFINED" rawbind "$pmina")"
	has "and refuses it the bind call itself on that port" "$out" "refused (permission denied)"
else
	check "the daemon says why it holds no sandbox to its ports" [ -n "$(printf '%s' "$info" | field ports_why)" ]
	echo "      it says: $(printf '%s' "$info" | field ports_why)"
	has "and the kernel does let the second sandbox take a port of the first one's range, as reported" "$(bx exec "$b" -- "$CONFINED" bind "$pmina")" "allowed"
fi
# Landlock governs TCP and nothing else, so the filter refuses every socket
# of the internet but TCP, and UDP and ping where the sandbox has a
# network. Each with the answer the kernel gives for such a socket, which
# is what makes Go's net.Listen fall back from multipath TCP to plain TCP.
has "a socket of multipath TCP is refused, which Landlock's port rules do not govern" \
	"$(bx exec "$a" -- "$CONFINED" socket inet stream 262)" "refused (protocol not supported)"
has "and one of SCTP" "$(bx exec "$a" -- "$CONFINED" socket inet stream 132)" "refused (protocol not supported)"
has "and a packet socket" "$(bx exec "$a" -- "$CONFINED" socket packet raw 768)" "refused (address family not supported by protocol)"
has "and a socket of the kernel's crypto" "$(bx exec "$a" -- "$CONFINED" socket alg seqpacket 0)" "refused (address family not supported by protocol)"
has "and a netlink socket of sock_diag, which lists the sockets of every sandbox" \
	"$(bx exec "$a" -- "$CONFINED" socket netlink raw 4)" "refused (protocol not supported)"
has "a netlink socket of NETLINK_ROUTE is made, which the C library asks the interfaces over" \
	"$(bx exec "$a" -- "$CONFINED" socket netlink raw 0)" "allowed"
has "a pair of sockets of the machine itself is made" "$(bx exec "$a" -- "$CONFINED" socketpair unix)" "allowed"
has "a pair of sockets of the internet is not, and the filter says so" "$(bx exec "$a" -- "$CONFINED" socketpair inet)" "refused (address family not supported by protocol)"
# A limit the docs name: nothing holds a UDP port to a range, so a sandbox
# with a network takes any UDP port that is free.
has "a sandbox with a network takes a UDP port outside its range, which the docs name as a limit" \
	"$(bx exec "$b" -- "$CONFINED" udp "$pmina")" "allowed"

echo "== 7. a port bridge reaches the sandbox's own range and no other"
bx exec --stdin "$a" 'cat >server.py' <"$T/server.py" >/dev/null
bx exec "$a" 'nohup python3 -u server.py >serve.log 2>&1 & echo started' >/dev/null
if until_true 600 named_port "$a"; then
	sp="$(bx exec "$a" 'sed -n "s/^port //p" serve.log | head -n 1')"
	pass "the server in the sandbox took port $sp"
	check "and it is a port of the range the sandbox was told" [ "${sp:-0}" -ge "$pmina" ]
	check "and not above that range" [ "${sp:-0}" -le "$pmaxa" ]
	"$BOXFORK" port-forward "$a" "$sp" >"$T/pf" 2>"$T/pf.err" &
	pfpid=$!
	if until_true 600 test -s "$T/pf"; then
		addr="$(head -n 1 "$T/pf" | tr -d ' \r')"
		case "$addr" in
		127.0.0.1:*) pass "port-forward prints one line with the local address ($addr)" ;;
		*) bad "port-forward printed [$addr], not an address of this container's loopback" ;;
		esac
		same "a request to the local port gets the page of the sandbox" "$($PY "$T/client.py" "$addr" 2>&1)" "hello from the sandbox"
		same "a second request works too, on a bridge of its own" "$($PY "$T/client.py" "$addr" 2>&1)" "hello from the sandbox"
	else
		bad "port-forward printed no address: $(cat "$T/pf.err")"
	fi
	kill "$pfpid" 2>/dev/null
	wait "$pfpid" 2>/dev/null
	pfpid=""
else
	bad "the server in the sandbox named no port: $(bx exec "$a" 'cat serve.log' 2>&1)"
fi
# The daemon holds the bridge to the range itself, so this holds on every
# kernel, whatever the kernel does about the ports of a sandbox.
"$BOXFORK" port-forward "$a" "$pminb" >"$T/pf2" 2>"$T/pf2.err" &
pf2pid=$!
if until_true 600 test -s "$T/pf2"; then
	addr2="$(head -n 1 "$T/pf2" | tr -d ' \r')"
	out="$($PY "$T/client.py" "$addr2" 2>&1)"
	lacks "a bridge to a port outside the sandbox's range carries no page" "$out" "hello from the sandbox"
	check "and the command says the bridge was refused" until_true 600 grep -q "is not this sandbox's" "$T/pf2.err"
	err="$(cat "$T/pf2.err")"
	has "and names the range of the sandbox" "$err" "$pmina to $pmaxa"
	has "and where a server in the sandbox reads that range" "$err" "BOXFORK_PORT_MIN"
else
	bad "port-forward to a port outside the range printed no address: $(cat "$T/pf2.err")"
fi
kill "$pf2pid" 2>/dev/null
wait "$pf2pid" 2>/dev/null
pf2pid=""

echo "== 7b. a sandbox with its network off reaches no port at all"
# A rule of Landlock names a port and no address, so a sandbox without a
# network connects to no TCP port at all: a rule for its own ports would be
# a rule for those port numbers on every host there is. Its programs talk
# over sockets of the machine itself. It listens on its own range only,
# where the port bridge reaches it, and it makes no UDP socket.
if [ "$ports" = true ]; then
	nonet="$(bx create --timeout 10m --no-network)"
	check "a sandbox with its network off is made on this kernel ($nonet)" [ -n "$nonet" ]
	same "a command runs in it" "$(bx exec "$nonet" -- echo off)" "off"
	has "it cannot make a UDP socket" "$(bx exec "$nonet" -- "$CONFINED" udp 53)" "refused (socket type not supported)"
	has "nor ask the kernel for a port of its choice" "$(bx exec "$nonet" -- "$CONFINED" anyport)" "refused (permission denied)"
	has "nor a socket for ping" "$(bx exec "$nonet" -- "$CONFINED" socket inet dgram 1)" "refused (socket type not supported)"
	out="$(bx exec "$nonet" -- "$CONFINED" rawconnect "$PORT")"
	has "the connect call to the daemon's port is refused" "$out" "refused (permission denied)"
	has "and a connection of the Go library to it" "$(bx exec "$nonet" -- "$CONFINED" connect "$PORT")" "permission denied"
	has "and a connection with TCP Fast Open, which makes no connect call" "$(bx exec "$nonet" -- "$CONFINED" fastopen "$PORT")" "refused (operation not supported)"
	out="$($PY -c 'import socket,sys; s=socket.create_connection(("127.0.0.1", int(sys.argv[1])), 5); print("connected")' "$PORT" 2>&1)"
	has "while a program of this container that is in no sandbox connects to that port" "$out" "connected"
	if [ -n "${sp:-}" ]; then
		has "a connection to the server of the first sandbox is refused" "$(bx exec "$nonet" -- "$CONFINED" rawconnect "$sp")" "refused (permission denied)"
	else
		bad "the first sandbox has no server to connect to: section 7 named no port"
	fi
	bx exec --stdin "$nonet" 'cat >server.py' <"$T/server.py" >/dev/null
	bx exec "$nonet" 'nohup python3 -u server.py >serve.log 2>&1 & echo started' >/dev/null
	if until_true 600 named_port "$nonet"; then
		np="$(bx exec "$nonet" 'sed -n "s/^port //p" serve.log | head -n 1')"
		nmin="$(bx exec "$nonet" 'echo $BOXFORK_PORT_MIN')"
		nmax="$(bx exec "$nonet" 'echo $BOXFORK_PORT_MAX')"
		pass "its server listens on a port of its own range ($np of $nmin to $nmax)"
		has "a connection to its own server is refused as well" "$(bx exec "$nonet" -- "$CONFINED" rawconnect "$np")" "refused (permission denied)"
		has "a bind outside its range is refused" "$(bx exec "$nonet" -- "$CONFINED" rawbind "$pmina")" "refused (permission denied)"
		"$BOXFORK" port-forward "$nonet" "$np" >"$T/pf4" 2>"$T/pf4.err" &
		pfpid=$!
		if until_true 600 test -s "$T/pf4"; then
			addr="$(head -n 1 "$T/pf4" | tr -d ' \r')"
			same "the port bridge reaches its server" "$($PY "$T/client.py" "$addr" 2>&1)" "hello from the sandbox"
		else
			bad "port-forward printed no address: $(cat "$T/pf4.err")"
		fi
		kill "$pfpid" 2>/dev/null
		wait "$pfpid" 2>/dev/null
		pfpid=""
	else
		bad "the server in the sandbox with its network off named no port: $(bx exec "$nonet" 'cat serve.log' 2>&1)"
	fi
	same "its programs talk over a socket of the machine itself" \
		"$(bx exec "$nonet" -- python3 -I -c 'import socket; a, b = socket.socketpair(); a.sendall(b"unix"); print(b.recv(4).decode())')" "unix"
	bx kill "$nonet" >/dev/null 2>&1
else
	out="$(bx create --timeout 5m --no-network 2>&1)"
	same "a sandbox with its network off is refused on a kernel that does not hold a process to its port rules" "$?" "1"
	has "and the refusal says why" "$out" "does not hold a process to those rules"
fi

echo "== 8. the limit of processes holds"
# In a sandbox of its own, and killed after it: the processes this check
# starts hold the slots of its user until they end, so a later check in the
# same sandbox would fail for this check's reason and not for its own.
many="$(bx create --timeout 10m)"
check "a sandbox for this check was created" [ -n "$many" ]
bx exec --stdin "$many" 'cat >forks.py' <"$T/forks.py" >/dev/null
out="$(bx exec "$many" -- python3 -I forks.py 400 2>&1)"
has "a sandbox that starts processes without end is stopped" "$out" "stopped at"
has "and the kernel's reason is that the user may have no more" "$out" "Resource temporarily unavailable"
started="$(printf '%s' "$out" | sed -n 's/^stopped at \([0-9]*\).*/\1/p' | head -n 1)"
check "it was stopped below the limit the daemon was given ($started of $PIDS)" [ "${started:-999999}" -lt "$PIDS" ]
bx kill "$many" >/dev/null 2>&1
same "the other sandboxes are untouched by it" "$(bx exec "$a" -- echo still-here)" "still-here"

echo "== 9. a snapshot, a fork and a reset"
snap="$(bx snapshot "$a")"
check "a snapshot of the first sandbox was made" [ -n "$snap" ]
bx exec "$a" -- sh -c 'echo later >later.txt' >/dev/null
forked="$(bx fork "$a")"
check "a fork of it was made" [ -n "$forked" ]
same "the fork holds the file the sandbox had" "$(bx exec "$forked" -- cat mine.txt)" "confined"
check "and it has a folder of its own" [ "$(bx exec "$forked" -- pwd)" != "$dira" ]
check "and a user of its own" [ "$(bx exec "$forked" -- id -u)" != "$uida" ]
has "and it cannot write into the folder it was copied from" \
	"$(bx exec "$forked" -- "$CONFINED" write "$dira/from-the-fork.txt")" "refused"
same "a reset gives the sandbox the files of the snapshot under the same id" "$(bx reset "$a" "$snap")" "$a"
check "the sandbox answers after the reset" until_true 600 answers "$a"
same "its file from before the snapshot is there" "$(bx exec "$a" -- cat mine.txt)" "confined"
same "and the file it got after the snapshot is gone" "$(bx exec "$a" 'test -f later.txt && echo there || echo gone')" "gone"
dira="$(bx exec "$a" -- pwd)"
bx kill "$forked" >/dev/null 2>&1

echo "== 10. the daemon is killed and started again"
# The daemon this check kills must be the daemon that was started: one that
# ended on its own is a failure of its own, and every check below it would
# read as a failure of the restart.
check "the daemon is still the one that was started" kill -0 "$daemon"
same "the two sandboxes are the ones that are left" "$(boxes)" "2"
keeper="$(bx exec "$a" 'nohup sleep 1800 >/dev/null 2>&1 & echo $!')"
check "a process of the first sandbox runs before the restart ($keeper)" until_true 300 test -d "/proc/${keeper:-none}"
kill -9 "$daemon"
wait "$daemon" 2>/dev/null
check "the daemon is gone" until_true 300 sh -c "! kill -0 $daemon 2>/dev/null"
check "and that process went on without the daemon" test -d "/proc/${keeper:-none}"
if serve; then
	pass "the daemon came up again on the same data directory"
else
	bad "the daemon did not come up again: $(tail -n 5 "$T/daemon.log")"
fi
same "it found the two sandboxes again" "$(boxes)" "2"
has "the first one is among them, under the same id" "$(bx ls)" "$a"
has "and the second as well" "$(bx ls)" "$b"
same "a command runs in the first" "$(bx exec "$a" -- echo after-the-restart)" "after-the-restart"
same "and its files are the ones it had" "$(bx exec "$a" -- cat mine.txt)" "confined"
same "a command runs in the second too" "$(bx exec "$b" -- echo so-does-this-one)" "so-does-this-one"
has "and the second still cannot read the files of the first" \
	"$(bx exec "$b" -- cat "$dira/mine.txt" 2>&1)" "Permission denied"

echo "== 10b. the daemon is killed in the hard moments"
# kill_daemon ends the daemon at once, as a machine that runs out of memory
# does, and waits until it is gone.
kill_daemon() { kill -9 "$daemon" 2>/dev/null; wait "$daemon" 2>/dev/null; until_true 300 sh -c "! kill -0 $daemon 2>/dev/null"; }
# state <pid>: the letter /proc gives the state of a process, T when stopped
state() { sed 's/.*) //' "/proc/$1/stat" 2>/dev/null | cut -d' ' -f1; }
stopped() { [ "$(state "$1")" = T ]; }
# whole: what the daemon has and what the machine has agree: a folder and a
# user for each sandbox, and no user and no range of ports twice
whole() {
	n="$(boxes)"
	[ "$(folders)" = "$n" ] || return 1
	[ "$(users)" = "$n" ] || return 1
	ids="$(bx ls | tail -n +2 | cut -d' ' -f1)"
	for id in $ids; do bx exec "$id" 'echo "$(id -u) $BOXFORK_PORT_MIN"' || return 1; done >"$T/held"
	[ "$(cut -d' ' -f1 "$T/held" | sort | uniq -d | wc -l)" = 0 ] || return 1
	[ "$(cut -d' ' -f2 "$T/held" | sort | uniq -d | wc -l)" = 0 ] || return 1
	[ "$(wc -l <"$T/held" | tr -d ' ')" = "$n" ]
}
check "before: every sandbox has a folder, a user and a range of ports of its own" whole
# In the middle of a command.
bx exec "$a" 'sleep 3; echo finished' >"$T/mid" 2>&1 &
mid=$!
sleep 1
kill_daemon
wait "$mid" 2>/dev/null
check "the daemon was killed while a command ran" [ -s "$T/mid" ]
has "and the client was told that the command's end is not known" "$(cat "$T/mid")" "not known"
if serve; then pass "the daemon came up again"; else bad "the daemon did not come up again: $(tail -n 5 "$T/daemon.log")"; fi
same "the sandboxes are there" "$(boxes)" "2"
same "and the one that ran the command answers" "$(bx exec "$a" -- echo answers)" "answers"
# In the middle of a create. Whether the create got as far as its record
# or not, nothing of it may be left without one.
bx create --timeout 10m >"$T/mid-create" 2>&1 &
mid=$!
sleep 0.3
kill_daemon
wait "$mid" 2>/dev/null
if serve; then pass "the daemon came up again after a kill during a create"; else bad "the daemon did not come up again: $(tail -n 5 "$T/daemon.log")"; fi
check "every sandbox has a folder, a user and a range of ports of its own, and nothing is left without a sandbox" until_true 300 whole
for id in $(bx ls | tail -n +2 | cut -d' ' -f1); do
	case "$id" in "$a" | "$b") ;; *) bx kill "$id" >/dev/null 2>&1 ;; esac
done
same "the two sandboxes of before are the ones left" "$(boxes)" "2"
# In the middle of a snapshot: the sandbox's processes are stopped while
# its folder is copied, and a daemon killed then must not leave them so.
bx exec "$a" 'mkdir -p big && i=0 && while [ $i -lt 20000 ]; do echo "$i" >big/f$i; i=$((i + 1)); done; echo made' >/dev/null
keeper="$(bx exec "$a" 'nohup sleep 1800 >/dev/null 2>&1 & echo $!')"
check "a process of the sandbox runs ($keeper)" until_true 300 test -d "/proc/${keeper:-none}"
bx snapshot "$a" >"$T/mid-snap" 2>&1 &
mid=$!
if until_true 600 stopped "$keeper"; then
	kill_daemon
	pass "the daemon was killed while the snapshot held the sandbox still"
else
	bad "the snapshot never held the sandbox still, so this case was not reached"
	kill_daemon
fi
wait "$mid" 2>/dev/null
check "the sandbox's process is still stopped while no daemon runs" stopped "$keeper"
if serve; then pass "the daemon came up again after a kill during a snapshot"; else bad "the daemon did not come up again: $(tail -n 5 "$T/daemon.log")"; fi
check "the restarted daemon let the sandbox carry on" until_true 300 sh -c "[ \"\$(sed 's/.*) //' /proc/$keeper/stat | cut -d' ' -f1)\" != T ]"
same "it answers" "$(bx exec "$a" -- echo carries-on)" "carries-on"
same "and it is not reported as paused" "$(bx ls | awk -v id="$a" '$1 == id {print $3}')" "running"
check "the half-made snapshot was deleted" sh -c "! ls -d '$DATA'/process/images/*,partial 2>/dev/null | grep -q ."
bx exec "$a" 'rm -rf big' >/dev/null
# A snapshot whose files are gone is dropped at the next start.
gone="$(bx snapshot "$a")"
check "a snapshot was made ($gone)" [ -n "$gone" ]
tag="${gone#snap_}"
check "its files are where the engine keeps them" test -d "$DATA/process/images/boxfork-snapshot_3a$tag"
mv "$DATA/process/images/boxfork-snapshot_3a$tag" "$T/moved-$tag"
# Twice in a row.
kill_daemon
if serve; then pass "the daemon came up again"; else bad "the daemon did not come up again: $(tail -n 5 "$T/daemon.log")"; fi
kill_daemon
if serve; then pass "and again after a second kill straight after"; else bad "the daemon did not come up a second time: $(tail -n 5 "$T/daemon.log")"; fi
same "the sandboxes are there after two kills in a row" "$(boxes)" "2"
same "the first answers" "$(bx exec "$a" -- echo one)" "one"
same "and the second" "$(bx exec "$b" -- echo two)" "two"
lacks "a snapshot whose files were gone is not listed any more" "$(bx snapshots)" "$gone"
has "and the daemon said why it dropped it" "$(cat "$T/daemon.log")" "dropping a snapshot whose files are gone"
check "after: every sandbox has a folder, a user and a range of ports of its own" whole
keeper=""

echo "== 11. a volume that two sandboxes share"
# Each of them writes there as its own user, so neither can write over what
# the other made. The folder of the volume carries the sticky bit, which is
# what keeps each one from a delete or a rename of the other's files: a
# delete and a new file of the same name would be a write over it.
vol="shared-$$"
check "a volume was made" bx mkvolume "$vol"
m="$(bx create --timeout 10m --volume "$vol:/mnt/s")"
p="$(bx create --timeout 10m --volume "$vol:/mnt/s")"
check "a sandbox that mounts it was created" [ -n "$m" ]
check "and a second one that mounts the same volume" [ -n "$p" ]
# The daemon names the volume of an engine after the one a client asked
# for, with its own prefix.
has "the folder of the volume carries the sticky bit" "$(ls -ld "$DATA/process/volumes/boxfork-vol-$vol")" "rwxrwxrwt"
same "the first sandbox writes a file of its own there" "$(bx exec "$m" 'echo mine >/mnt/s/mfile.txt && cat /mnt/s/mfile.txt')" "mine"
same "the second reads it, which a shared volume is for" "$(bx exec "$p" -- cat /mnt/s/mfile.txt)" "mine"
outsider="$(bx create --timeout 10m)"
out="$(bx exec "$outsider" -- cat "$DATA/process/volumes/boxfork-vol-$vol/mfile.txt" 2>&1)"
has "a sandbox that did not mount the volume cannot read that file by its path, though it is open to every user" "$out" "Permission denied"
lacks "and it reads nothing of it" "$out" "mine"
bx kill "$outsider" >/dev/null 2>&1
out="$(bx exec "$p" 'rm -f /mnt/s/mfile.txt' 2>&1)"
st=$?
check "the second cannot delete it" [ "$st" != 0 ]
has "and the kernel's reason is that it may not" "$out" "Operation not permitted"
out="$(bx exec "$p" 'mv /mnt/s/mfile.txt /mnt/s/theirs.txt' 2>&1)"
has "nor rename it" "$out" "Operation not permitted"
out="$(bx exec "$p" 'echo theirs >/mnt/s/mfile.txt' 2>&1)"
has "nor write over it" "$out" "Permission denied"
out="$(bx exec "$p" 'echo theirs >/mnt/s/p2.txt && mv /mnt/s/p2.txt /mnt/s/mfile.txt' 2>&1)"
has "nor replace it with a file of its own" "$out" "Operation not permitted"
same "so the file is still the one the first sandbox wrote" "$(bx exec "$m" -- cat /mnt/s/mfile.txt)" "mine"
same "the second writes a file of its own there" "$(bx exec "$p" 'echo theirs >/mnt/s/pfile.txt && cat /mnt/s/pfile.txt')" "theirs"
same "and the first reads that one" "$(bx exec "$m" -- cat /mnt/s/pfile.txt)" "theirs"
# The sticky bit holds nobody from the files of their own: a sandbox works
# in a volume as it works in its own folder.
same "the first sandbox replaces its own file with a new one" "$(bx exec "$m" 'echo new >/mnt/s/m2.txt && mv /mnt/s/m2.txt /mnt/s/mfile.txt && cat /mnt/s/mfile.txt')" "new"
same "the first sandbox writes over its own file" "$(bx exec "$m" 'echo again >/mnt/s/mfile.txt && cat /mnt/s/mfile.txt')" "again"
same "renames it" "$(bx exec "$m" 'mv /mnt/s/mfile.txt /mnt/s/moved.txt && cat /mnt/s/moved.txt')" "again"
same "and deletes it" "$(bx exec "$m" 'rm -f /mnt/s/moved.txt; test -e /mnt/s/moved.txt && echo there || echo gone')" "gone"
for id in $m $p; do bx kill "$id" >/dev/null 2>&1; done
check "the volume can be removed once no sandbox has it" until_true 600 bx rmvolume "$vol"

echo "== 11b. a volume is not mounted in a folder of a sandbox"
# The daemon makes the link of a volume as root, at a path the client
# chose. A folder on that path can be a sandbox's own, such as one that a
# sandbox made in a volume it shares. That sandbox could put a link to any
# folder of the machine in the place of its folder, so that root makes the
# link there, or a link of its own in the place of the volume's link, so
# that the rules of the other sandbox lead where it wants. So the daemon
# mounts a volume only in a folder of root's that no other user changes:
# here a second sandbox asks for a volume in the folder of the first, and
# is refused. A volume in the folder of a volume, which has the sticky
# bit, is mounted, and the first sandbox cannot take that link away.
nest="nest-$$"
inner="inner-$$"
check "a volume was made for a folder of a sandbox" bx mkvolume "$nest"
check "a volume was made to mount in that folder" bx mkvolume "$inner"
o="$(bx create --timeout 10m --volume "$nest:/mnt/nest")"
check "the sandbox that owns the folder was created" [ -n "$o" ]
same "it makes the folder in its volume" "$(bx exec "$o" 'mkdir /mnt/nest/sub && echo made')" "made"
out="$(bx create --timeout 10m --volume "$inner:/mnt/nest/sub/in" 2>&1)"
st=$?
check "a sandbox that mounts a volume in that folder is refused" [ "$st" != 0 ]
has "and the refusal says why" "$out" "is not root's"
check "and the daemon made no link there" [ ! -L "$DATA/process/volumes/boxfork-vol-$nest/sub/in" ]
v="$(bx create --timeout 10m --volume "$inner:/mnt/nest/in")"
check "a sandbox mounts that volume in the folder of the first volume, which has the sticky bit" [ -n "$v" ]
same "and writes in it" "$(bx exec "$v" 'echo inner >/mnt/nest/in/f.txt && cat /mnt/nest/in/f.txt')" "inner"
out="$(bx exec "$o" 'rm /mnt/nest/in' 2>&1)"
has "the first sandbox cannot take that link away" "$out" "Operation not permitted"
same "so the second still reaches its own volume there" "$(bx exec "$v" -- cat /mnt/nest/in/f.txt)" "inner"
for id in $o $v; do bx kill "$id" >/dev/null 2>&1; done
for x in $nest $inner; do check "volume $x can be removed once no sandbox has it" until_true 600 bx rmvolume "$x"; done

echo "== 12. no sandbox reads the environment of another off a command line"
# The command line of every process is there for every sandbox to read, so
# the daemon puts nothing of a sandbox's spec on one: the launcher reads its
# spec from a pipe. The watcher runs in the second sandbox while a third is
# made with a secret and does everything that starts a process: commands,
# a session without a terminal, a session on a terminal and a port bridge.
secret="sk-proof-$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')"
printf '%s\n' "$secret" >"$T/secret.txt"
bx exec --stdin "$b" 'cat >secret.txt' <"$T/secret.txt" >/dev/null
bx exec --stdin "$b" 'cat >watch.py' <"$T/watch.py" >/dev/null
bx exec "$b" 'rm -f stop watch.out; nohup python3 -I watch.py >watch.out 2>&1 & echo started' >/dev/null
sec="$($PY "$T/create.py" "$T/secret.txt" 2>"$T/create.err")"
check "a sandbox with a secret in its environment was made ($sec)" [ -n "$sec" ]
want="$(printf '%s' "$secret" | sha256sum | cut -d' ' -f1)"
same "it has the secret" "$(bx exec "$sec" 'printf %s "$THE_SECRET" | sha256sum | cut -d" " -f1')" "$want"
k=0
while [ "$k" -lt 40 ]; do
	bx exec "$sec" -- sh -c 'test -n "$THE_SECRET"' >/dev/null 2>&1
	k=$((k + 1))
done
has "a session without a terminal runs in it" "$(printf 'test -n "$THE_SECRET" && echo PIPE-OK\nexit 0\n' | bx shell "$sec" 2>&1)" "PIPE-OK"
has "and a session on a terminal" "$(printf 'test -n "$THE_SECRET" && echo TTY-OK\nexit 0\n' | bx shell --tty "$sec" 2>&1)" "TTY-OK"
bx exec --stdin "$sec" 'cat >server.py' <"$T/server.py" >/dev/null
bx exec "$sec" 'nohup python3 -u server.py >serve.log 2>&1 & echo started' >/dev/null
if until_true 600 named_port "$sec"; then
	sp="$(bx exec "$sec" 'sed -n "s/^port //p" serve.log | head -n 1')"
	"$BOXFORK" port-forward "$sec" "$sp" >"$T/pf3" 2>"$T/pf3.err" &
	pfpid=$!
	if until_true 600 test -s "$T/pf3"; then
		addr="$(head -n 1 "$T/pf3" | tr -d ' \r')"
		same "and a port bridge carries its page" "$($PY "$T/client.py" "$addr" 2>&1)" "hello from the sandbox"
		$PY "$T/client.py" "$addr" >/dev/null 2>&1
	else
		bad "port-forward printed no address: $(cat "$T/pf3.err")"
	fi
	kill "$pfpid" 2>/dev/null
	wait "$pfpid" 2>/dev/null
	pfpid=""
else
	bad "the server in the sandbox with the secret named no port"
fi
bx exec "$b" 'touch stop' >/dev/null
check "the watcher ended" until_true 600 bx exec "$b" 'grep -q "^seen" watch.out'
watched="$(bx exec "$b" 'cat watch.out')"
seen="$(printf '%s' "$watched" | sed -n 's/^seen \([0-9]*\).*/\1/p')"
check "the watcher saw the command lines of the launcher ($seen of them), so it could have seen the secret on one" [ "${seen:-0}" -gt 0 ]
has "and the secret was on none of them, nor in any environment the other sandbox can read" "$watched" "found 0"
lacks "and on no command line of any other process" "$watched" "where "
bx kill "$sec" >/dev/null 2>&1

echo "== 13. a sandbox uses the GPU it was given, and only that one"
# A program uses an NVIDIA GPU through device files, which every user may
# open in a container that a cloud rents. Landlock lets a sandbox open the
# control files of the driver and the file of each GPU it was given, and a
# sandbox given no GPU none of them, not even to read. The section runs
# only where the daemon found a GPU; elsewhere it says so and proves
# nothing about GPUs.
# gpu_of <sandbox>: the UUID of the GPU the daemon gave the sandbox
gpu_of() { bx gpus --json | $PY -c 'import json, sys; print(",".join(g["uuid"] for g in json.load(sys.stdin) if g.get("sandbox_id") == sys.argv[1]))' "$1"; }
# minor_of <uuid>: the number of the GPU's device file, as the driver says
minor_of() {
	for f in /proc/driver/nvidia/gpus/*/information; do
		grep -q "^GPU UUID:[[:space:]]*$1[[:space:]]*\$" "$f" 2>/dev/null && sed -n 's/^Device Minor:[[:space:]]*//p' "$f"
	done
}
NOGPU=""
if [ "$(printf '%s' "$info" | number gpus)" -ge 1 ] 2>/dev/null; then
	g="$(bx create --gpu 1 --timeout 30m)"
	check "a sandbox with a GPU was made ($g)" [ -n "$g" ]
	uuid="$(gpu_of "$g")"
	minor="$(minor_of "$uuid")"
	check "the driver names the device file of its GPU $uuid (/dev/nvidia$minor)" test -e "/dev/nvidia${minor:-none}"
	same "it is told the GPU is its own, for CUDA" "$(bx exec "$g" 'echo "$CUDA_VISIBLE_DEVICES"')" "$uuid"
	same "and for the tools of NVIDIA" "$(bx exec "$g" 'echo "$NVIDIA_VISIBLE_DEVICES"')" "$uuid"
	has "it opens the device file of its GPU to read and write" "$(bx exec "$g" -- "$CONFINED" open "/dev/nvidia$minor" write)" "allowed"
	has "and the control file of the driver" "$(bx exec "$g" -- "$CONFINED" open /dev/nvidiactl write)" "allowed"
	same "nvidia-smi in it shows that GPU" "$(bx exec "$g" -- nvidia-smi --query-gpu=uuid --format=csv,noheader 2>&1)" "$uuid"
	# Whether PyTorch is there is asked without an import, and only an answer
	# of "no" skips the call of CUDA. An import of torch loads numpy, whose
	# OpenBLAS starts a thread for each CPU, and Linux counts each thread
	# against the limit of processes of the sandbox's user: --pids-limit
	# $PIDS here. On a host with more CPUs than that the import fails, and a
	# check that took each failure for "not there" skipped the one call of
	# CUDA on the first run with two GPUs. The call itself keeps the pools of
	# the CPU to one thread each, so that it fits in that limit on a host of
	# any size: it is about the GPU.
	torch="$(bx exec "$g" -- python3 -c 'import importlib.util; print("torch", "yes" if importlib.util.find_spec("torch") else "no")' 2>&1)"
	case "$torch" in
	"torch yes")
		same "PyTorch in it finds one GPU and computes on it" \
			"$(bx exec --env OMP_NUM_THREADS=1 --env OPENBLAS_NUM_THREADS=1 --env MKL_NUM_THREADS=1 "$g" -- \
				python3 -c 'import torch; print(torch.cuda.device_count(), (torch.ones(4, device="cuda") * 2).sum().item())' 2>&1 | tail -n 1)" "1 8.0"
		;;
	"torch no") echo "SKIP  PyTorch is not in this container, so no call of CUDA ran" ;;
	*) bad "the sandbox could not say whether PyTorch is there: [$torch]" ;;
	esac
	# The first sandbox was given no GPU.
	same "a sandbox given no GPU is told it has none, for CUDA" "$(bx exec "$a" 'echo "[$CUDA_VISIBLE_DEVICES]"')" "[]"
	same "and for the tools of NVIDIA" "$(bx exec "$a" 'echo "$NVIDIA_VISIBLE_DEVICES"')" "void"
	has "it is refused the device file of the GPU, to read and write" "$(bx exec "$a" -- "$CONFINED" open "/dev/nvidia$minor" write)" "permission denied"
	has "and to read" "$(bx exec "$a" -- "$CONFINED" open "/dev/nvidia$minor" read)" "permission denied"
	has "and the control file of the driver" "$(bx exec "$a" -- "$CONFINED" open /dev/nvidiactl read)" "permission denied"
	lacks "nvidia-smi in it shows no GPU" "$(bx exec "$a" -- nvidia-smi --query-gpu=uuid --format=csv,noheader 2>&1)" "$uuid"
	# The file of another GPU of this container, where it has one.
	for f in /dev/nvidia[0-9]*; do
		[ -e "$f" ] && [ "$f" != "/dev/nvidia$minor" ] || continue
		has "the sandbox with a GPU is refused the device file of another GPU, $f" "$(bx exec "$g" -- "$CONFINED" open "$f" read)" "permission denied"
	done
	bx kill "$g" >/dev/null 2>&1
else
	NOGPU="skipped: no GPU. The daemon found no NVIDIA GPU here, so section 13 did not run and this run proves nothing about GPUs"
	echo "SKIP  $NOGPU"
fi

echo "== end"
for id in $a $b; do bx kill "$id" >/dev/null 2>&1; done
check "the snapshot can be removed once no sandbox came from it" until_true 600 bx rmsnapshot "$snap"
same "no sandbox is left" "$(boxes)" "0"
check "no folder of a sandbox is left" until_true 600 no_folder
check "no user of a sandbox is left in the machine's list of users" until_true 600 no_user
unaccount
lacks "and the accounts the proof put there are gone again" "$(cat /etc/passwd /etc/group)" "proofimage"
kill "$daemon" 2>/dev/null
wait "$daemon" 2>/dev/null
daemon=""
if [ "$FAILS" != 0 ]; then
	echo "== the last lines of the daemon's own log"
	tail -n 20 "$T/daemon.log"
fi
rm -rf "$T"
echo "== done, $FAILS failed"
[ -z "$NOGPU" ] || echo "== $NOGPU"
[ "$FAILS" = 0 ] || exit 1
