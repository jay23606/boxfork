#!/bin/sh
# Tests for install.sh. Nothing is installed: the script writes under a
# scratch folder, and Docker, gVisor, the NVIDIA tools, systemd, apt and the
# network are stand-ins that record how they were called.
#
#   sh scripts/install_test.sh            run with sh
#   TEST_SH=dash sh scripts/install_test.sh
set -u

HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPT="$HERE/install.sh"
STARTUP="$HERE/cloud-startup.sh"
# The shell is named by its full path: the machines the tests build have none
# of this computer's folders on their PATH.
SH="$(command -v "${TEST_SH:-sh}")" || { echo "no such shell: ${TEST_SH:-sh}" >&2; exit 2; }
TOP="$(mktemp -d)"
trap 'rm -rf "$TOP"' EXIT

FAILED=0
COUNT=0

# Checksums, with whichever tool this computer has.
sum256() { if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d' ' -f1; }
sum512() { if command -v sha512sum >/dev/null 2>&1; then sha512sum "$1"; else shasum -a 512 "$1"; fi | cut -d' ' -f1; }

# ---------------------------------------------------------------- a machine

# new_machine makes an empty machine: $M is its folder, $M/root its disk,
# $M/bin the programs on it, $M/calls what was run, $M/urls what the network
# serves. Programs are added with the functions below.
new_machine() {
	M="$TOP/m$COUNT"
	mkdir -p "$M/root" "$M/bin" "$M/urls" "$M/tools"
	: >"$M/calls"
	# Only these real programs exist on the machine, so that whatever is
	# installed on the computer running the tests cannot leak in.
	for t in sh cat sed grep tar mktemp cp mv chmod cut head tr printf mkdir rm id dirname basename wc env ls touch bzip2 gzip shasum sha256sum sha512sum test true false expr sort tee date; do
		real="$(command -v "$t" 2>/dev/null || true)"
		case "$real" in /*) ln -sf "$real" "$M/tools/$t" ;; esac
	done
	stub uname 'case "$1" in -s) echo "${STUB_OS:-Linux}" ;; -m) echo "${STUB_ARCH:-x86_64}" ;; -r) echo "${STUB_KERNEL:-6.8.0-45-generic}" ;; esac'
	# Waits are recorded, not waited out. As the real one does on systems
	# that follow the standard to the letter, it takes whole seconds only.
	stub sleep '
echo "sleep $*" >>"$M/calls"
case "${1:-}" in "" | *[!0-9]*) echo "sleep: invalid time interval: ${1:-}" >&2; exit 1 ;; esac'
	# As the real one: an address that is not there is only a failure when
	# -f was given. Without it the error page is saved and all is well.
	stub curl '
out=""; url=""; strict=no
while [ "$#" -gt 0 ]; do
	case "$1" in
	-o) out="$2"; shift 2 ;;
	--retry | --retry-delay) shift 2 ;;
	--*) shift ;;
	-*f*) strict=yes; shift ;;
	-*) shift ;;
	*) url="$1"; shift ;;
	esac
done
echo "curl $url" >>"$M/calls"
f="$M/urls/$(printf %s "$url" | tr "/:" "__")"
if [ ! -f "$f" ]; then
	if [ "$strict" = yes ]; then echo "curl: (22) not found: $url" >&2; exit 22; fi
	echo "<html>404 Not Found</html>" >"$out"; exit 0
fi
cp "$f" "$out"'
}

# stub <name> <body>: a program on the machine. Its body sees $M.
stub() {
	{
		printf '%s\n' '#!/bin/sh' "M='$M'" "$2"
	} >"$M/bin/$1"
	chmod +x "$M/bin/$1"
}

# serve <url> <file>: the network answers that address with that file.
serve() { cp "$2" "$M/urls/$(printf %s "$1" | tr '/:' '__')"; }
serve_text() { printf '%s\n' "$2" >"$M/urls/$(printf %s "$1" | tr '/:' '__')"; }

with_docker() {
	stub docker '
echo "docker $*" >>"$M/calls"
case "$1" in
info)
	# After a reload Docker can take a moment to answer again.
	n="$(cat "$M/docker-slow" 2>/dev/null || echo 0)"
	if [ "$n" -gt 0 ]; then echo $((n - 1)) >"$M/docker-slow"; exit 1; fi
	[ ! -f "$M/docker-down" ] || exit 1
	# The runtimes Docker has: gVisor once "runsc install" has told it.
	if [ -f "$M/runsc-registered" ] && [ ! -f "$M/no-runsc-runtime" ]; then
		echo " Runtimes: io.containerd.runc.v2 runc runsc"
	else
		echo " Runtimes: io.containerd.runc.v2 runc"
	fi ;;
version) echo "27.3.1" ;;
--version) echo "Docker version 27.3.1, build ce12230" ;;
ps) [ ! -f "$M/docker-ps-fails" ] || exit 1; cat "$M/docker-ps" 2>/dev/null || true ;;
esac'
	# The engine itself, which Docker's packages put beside the command.
	stub dockerd 'exit 0'
}

with_systemd() {
	mkdir -p "$M/root/run/systemd/system"
	stub systemctl '
echo "systemctl $*" >>"$M/calls"
case "$*" in
"enable --now docker"|"start docker") rm -f "$M/docker-down" ;;
"cat docker.service") [ ! -f "$M/no-docker-unit" ] || exit 1 ;;
"reload docker")
	[ ! -f "$M/reload-fails" ] || exit 1
	[ ! -f "$M/slow-after-reload" ] || cat "$M/slow-after-reload" >"$M/docker-slow" ;;
"restart agentbox.service")
	# The daemon writes its key when it first starts.
	mkdir -p "$M/root/var/lib/agentbox"
	echo abx_test_key >"$M/root/var/lib/agentbox/api-key" ;;
"is-active --quiet agentbox.service") [ ! -f "$M/service-down" ] || exit 3 ;;
esac
exit 0'
}

# with_runsc [supported drivers...]
with_runsc() {
	echo "$*" >"$M/runsc-drivers"
	stub runsc '
echo "runsc $*" >>"$M/calls"
case "$*" in
--version) echo "runsc version release-20261117.0" ;;
"nvproxy list-supported-drivers") tr " " "\n" <"$M/runsc-drivers" ;;
install*) : >"$M/runsc-registered" ;;
esac'
}

# with_gpus <count> <driver>
with_gpus() {
	echo "$1 $2" >"$M/gpus"
	stub nvidia-smi '
read -r n driver <"$M/gpus"
[ "$n" -gt 0 ] || exit 9
i=0; while [ "$i" -lt "$n" ]; do echo "$driver"; i=$((i+1)); done'
}

with_apt() {
	stub dpkg 'echo amd64'
	stub gpg '
echo "gpg $*" >>"$M/calls"
while [ "$#" -gt 0 ]; do case "$1" in -o) out="$2"; shift 2 ;; *) shift ;; esac; done
echo keyring >"$out"'
	# Installing a package puts its programs on the machine.
	# $M/apt-busy is how many more times "apt-get update" finds the package
	# lists held by something else.
	stub apt-get '
echo "apt-get $*" >>"$M/calls"
case " $* " in
*" update "*)
	n="$(cat "$M/apt-busy" 2>/dev/null || echo 0)"
	if [ "$n" -gt 0 ]; then
		echo $((n - 1)) >"$M/apt-busy"
		echo "E: Could not get lock /var/lib/apt/lists/lock. It is held by process 812 (apt-get)" >&2
		exit 100
	fi ;;
esac
for a in "$@"; do
	case "$a" in
	runsc) cp "$M/packages/runsc" "$M/bin/runsc" ;;
	nvidia-container-toolkit) cp "$M/packages/nvidia-ctk" "$M/bin/nvidia-ctk" ;;
	esac
done
exit 0'
	mkdir -p "$M/packages"
	(
		with_runsc ${RUNSC_DRIVERS:-}
		mv "$M/bin/runsc" "$M/packages/runsc"
	)
	stub nvidia-ctk 'echo "nvidia-ctk $*" >>"$M/calls"'
	mv "$M/bin/nvidia-ctk" "$M/packages/nvidia-ctk"
	serve_text https://gvisor.dev/archive.key "gvisor key"
	serve_text https://nvidia.github.io/libnvidia-container/gpgkey "nvidia key"
	serve_text https://nvidia.github.io/libnvidia-container/stable/deb/nvidia-container-toolkit.list "deb https://nvidia.github.io/libnvidia-container/stable/deb/\$(ARCH) /"
}

# An agentbox build: a program that answers as the real one does where the
# installer looks. $M/agentbox-exec-says is what a command in a sandbox
# prints, $M/agentbox-info-says what "info" prints.
#
# As with the real one, everything but "version" is a question to the
# daemon, and the daemon answers only a caller that sends its key, which the
# real CLI finds by itself only for an address that is plainly this machine.
# Over HTTPS the daemon's certificate is for its public name, so at a local
# address it is trusted only when the caller was told which one to expect.
make_agentbox() {
	cat >"$1" <<EOF
#!/bin/sh
echo "agentbox \$* [\${AGENTBOX_URL:-}]" >>"$M/calls"
[ -z "\${AGENTBOX_PIN_CERT:-}" ] || echo "agentbox-pin \$AGENTBOX_PIN_CERT" >>"$M/calls"
if [ "\$1" = version ]; then echo "${2:-0.1.0}"; exit 0; fi
[ ! -f "$M/daemon-down" ] || { echo "cannot reach the daemon" >&2; exit 1; }
key="\${AGENTBOX_API_KEY:-}"
case "\${AGENTBOX_URL:-}" in
https://*) [ -n "\${AGENTBOX_PIN_CERT:-}" ] || { echo "the certificate is not valid for this address" >&2; exit 1; } ;;
http://127.0.0.1:* | http://localhost:*) [ -n "\$key" ] || key="\$(cat "$M/root/var/lib/agentbox/api-key" 2>/dev/null)" ;;
esac
[ -n "\$key" ] && [ "\$key" = "\$(cat "$M/root/var/lib/agentbox/api-key" 2>/dev/null)" ] || { echo "unauthorized: missing or wrong API key" >&2; exit 1; }
case "\$1" in
info) cat "$M/agentbox-info-says" 2>/dev/null || echo "isolation                                       gvisor" ;;
create) [ ! -f "$M/create-fails" ] || { echo "no image" >&2; exit 1; }; echo sbx_test ;;
exec) cat "$M/agentbox-exec-says" 2>/dev/null || echo sandbox-ok ;;
kill) echo sbx_test ;;
esac
EOF
	chmod +x "$1"
}

# install [options...]: runs the installer on the machine. Its output goes
# to $M/out, its exit status to $STATUS.
install() {
	(
		cd "$M" || exit 99
		umask "${UMASK:-022}"
		env -i PATH="$M/bin:$M/tools" HOME="$M" AGENTBOX_INSTALL_ROOT="$M/root" \
			STUB_OS="${STUB_OS:-Linux}" STUB_ARCH="${STUB_ARCH:-x86_64}" STUB_KERNEL="${STUB_KERNEL:-6.8.0-45-generic}" \
			${EXTRA_ENV:-} "$SH" "$SCRIPT" "$@"
	) >"$M/out" 2>&1
	STATUS=$?
}

# startup [VAR=value...]: runs the cloud first-boot script on the machine.
startup() {
	(
		cd "$M" || exit 99
		env -i PATH="$M/bin:$M/tools" HOME="$M" AGENTBOX_INSTALL_ROOT="$M/root" \
			STUB_OS="${STUB_OS:-Linux}" STUB_ARCH="${STUB_ARCH:-x86_64}" STUB_KERNEL="${STUB_KERNEL:-6.8.0-45-generic}" \
			"$@" "$SH" "$STARTUP"
	) >"$M/out" 2>&1
	STATUS=$?
}

# a_release: the network serves a whole release at https://releases.example.com/v1.
a_release() {
	make_agentbox "$M/agentbox"
	(cd "$M" && tar -czf a.tar.gz agentbox)
	serve https://releases.example.com/v1/agentbox-linux-amd64.tar.gz "$M/a.tar.gz"
	serve_text https://releases.example.com/v1/agentbox-linux-amd64.tar.gz.sha256 "$(sum256 "$M/a.tar.gz")  agentbox-linux-amd64.tar.gz"
	serve https://releases.example.com/v1/install.sh "$SCRIPT"
}

# ------------------------------------------------------------------- checks

t() {
	COUNT=$((COUNT + 1))
	NAME="$1"
	OK=1
	unset STUB_OS STUB_ARCH STUB_KERNEL EXTRA_ENV RUNSC_DRIVERS UMASK
	new_machine
}
fail() {
	OK=0
	FAILED=$((FAILED + 1))
	printf 'FAIL %s: %s\n' "$NAME" "$1"
	sed 's/^/    | /' "$M/out" 2>/dev/null | tail -n 25
}
done_t() { [ "$OK" = 0 ] || printf 'ok   %s\n' "$NAME"; }

status() { [ "$STATUS" = "$1" ] || fail "exit status $STATUS, want $1"; }
refused() { [ "$STATUS" != 0 ] || fail "it went through, want a refusal"; }
says() { grep -qF -- "$1" "$M/out" || fail "output lacks: $1"; }
says_not() { ! grep -qF -- "$1" "$M/out" || fail "output has: $1"; }
# said <n> <text>: on how many lines of the output the text is.
said() { [ "$(grep -cF -- "$2" "$M/out")" = "$1" ] || fail "said $(grep -cF -- "$2" "$M/out") times, want $1: $2"; }
called() { grep -qF -- "$1" "$M/calls" || fail "never ran: $1"; }
not_called() { ! grep -qF -- "$1" "$M/calls" || fail "ran: $1"; }
exists() { [ -e "$M/root$1" ] || fail "missing: $1"; }
absent() { [ ! -e "$M/root$1" ] || fail "should not exist: $1"; }
file_has() { grep -qF -- "$2" "$M/root$1" 2>/dev/null || fail "$1 lacks: $2"; }
file_lacks() { ! grep -qF -- "$2" "$M/root$1" 2>/dev/null || fail "$1 has: $2"; }
# file_line <path> <line>: the file has exactly this line, whole.
file_line() { grep -qxF -- "$2" "$M/root$1" 2>/dev/null || fail "$1 has no line: $2"; }
# lines <n> <path> <pattern>: how many lines of the file match.
lines() { [ "$(grep -c -- "$3" "$M/root$2" 2>/dev/null)" = "$1" ] || fail "$2 has $(grep -c -- "$3" "$M/root$2" 2>/dev/null) lines matching $3, want $1"; }
# ran <n> <text>: how often something was run. (Not named "times": that is a
# command of the shell itself, which a function cannot stand in for.)
ran() { [ "$(grep -cF -- "$2" "$M/calls")" = "$1" ] || fail "ran $(grep -cF -- "$2" "$M/calls") times, want $1: $2"; }
# mode <path> <as ls shows it>
mode() { [ "$(ls -l "$M/root$1" 2>/dev/null | cut -c1-10)" = "$2" ] || fail "$1 is $(ls -l "$M/root$1" 2>/dev/null | cut -c1-10), want $2"; }
# A certificate and key for the tests of HTTPS: the installer only looks at
# whether the files are there.
with_cert() {
	echo "-----BEGIN CERTIFICATE-----" >"$M/box.pem"
	echo "-----BEGIN PRIVATE KEY-----" >"$M/box.key"
}

# A machine as most are: Docker and systemd running, gVisor installed, no
# GPU, and an agentbox build at $M/agentbox.
usual() {
	with_docker
	with_systemd
	with_runsc
	make_agentbox "$M/agentbox"
}

# ------------------------------------------------------------------ refusals

t "only Linux"
usual
STUB_OS=Darwin install --from "$M/agentbox"
refused; says "runs sandboxes on Linux"; absent /usr/local/bin/agentbox
done_t

t "an unknown chip type"
usual
STUB_ARCH=riscv64 install --from "$M/agentbox"
refused; says "unsupported chip type riscv64"
done_t

t "an unknown option"
usual
install --frm "$M/agentbox"
refused; says "unknown option --frm"
done_t

t "an option without its value"
usual
install --listen
refused; says "--listen needs a value"
done_t

t "an isolation that does not exist"
usual
install --from "$M/agentbox" --isolation strong
refused; says 'must be auto, gvisor or container'; absent /usr/local/bin/agentbox
done_t

t "a listen address without a port"
usual
install --from "$M/agentbox" --listen 0.0.0.0
refused; says "must be host:port"
done_t

t "a line break in a setting"
usual
install --from "$M/agentbox" --extra-args "--max-sandboxes 4
ExecStartPre=/bin/evil"
refused; says "cannot contain a line break"; absent /etc/agentbox/agentbox.env
done_t

# Without the scratch folder the installer would write to this computer, so
# this one is only run by a user who is not root, whom it must refuse.
if [ "$(id -u)" != 0 ]; then
	t "not root"
	usual
	(
		cd "$M" && env -i PATH="$M/bin:$M/tools" "$SH" "$SCRIPT" --from "$M/agentbox"
	) >"$M/out" 2>&1
	STATUS=$?
	refused; says "run this as root"; not_called "docker"
	done_t
fi

# -------------------------------------------------------------------- Docker

t "no Docker, and told not to install it"
with_systemd; with_runsc; make_agentbox "$M/agentbox"
install --from "$M/agentbox" --no-docker
refused; says "Docker is not installed and --no-docker was given"; not_called "curl https://get.docker.com"
done_t

t "no Docker: it is installed with Docker's script"
with_systemd; with_runsc; make_agentbox "$M/agentbox"
cat >"$M/get-docker.sh" <<EOF
echo "get-docker ran" >>"$M/calls"
cat >"$M/bin/docker" <<'EOD'
#!/bin/sh
case "\$1" in info) echo " Runtimes: runc runsc" ;; version) echo 27.3.1 ;; esac
EOD
chmod +x "$M/bin/docker"
EOF
serve https://get.docker.com "$M/get-docker.sh"
install --from "$M/agentbox"
status 0; called "get-docker ran"; called "systemctl enable --now docker"; says "Docker is running: 27.3.1"
ran 1 "get-docker ran"; not_called "sleep 20"
done_t

# Docker's script as it is when something else holds the package manager:
# it fails $1 times and then installs Docker.
flaky_docker_script() {
	echo "$1" >"$M/docker-script-fails"
	cat >"$M/get-docker.sh" <<EOF
echo "get-docker ran" >>"$M/calls"
n="\$(cat "$M/docker-script-fails")"
if [ "\$n" -gt 0 ]; then echo \$((n - 1)) >"$M/docker-script-fails"; echo "E: Could not get lock /var/lib/dpkg/lock-frontend" >&2; exit 100; fi
cat >"$M/bin/docker" <<'EOD'
#!/bin/sh
case "\$1" in info) echo " Runtimes: runc runsc" ;; version) echo 27.3.1 ;; esac
EOD
chmod +x "$M/bin/docker"
rm -f "$M/no-docker-unit"
EOF
	serve https://get.docker.com "$M/get-docker.sh"
}

t "no Docker: Docker's script is given another go when it fails"
with_systemd; with_runsc; make_agentbox "$M/agentbox"
flaky_docker_script 2
install --from "$M/agentbox"
status 0; ran 3 "get-docker ran"; ran 2 "sleep 20"; says "trying again shortly"; says "Docker is running: 27.3.1"; exists /usr/local/bin/agentbox
done_t

t "no Docker: Docker's script that keeps failing is given up on"
with_systemd; with_runsc; make_agentbox "$M/agentbox"
flaky_docker_script 9
install --from "$M/agentbox"
refused; ran 3 "get-docker ran"; ran 2 "sleep 20"; says "Docker's install script failed 3 times"; absent /usr/local/bin/agentbox
done_t

t "Docker's script that leaves no service of that name is not taken for a working Docker"
with_systemd; with_runsc; make_agentbox "$M/agentbox"
flaky_docker_script 0
printf '%s\n' ": >'$M/no-docker-unit'" >>"$M/get-docker.sh"
serve https://get.docker.com "$M/get-docker.sh"
install --from "$M/agentbox"
refused; says "not run by a systemd service named docker.service"; not_called "runsc install"; absent /usr/local/bin/agentbox
done_t

t "Docker's command without its engine, from an install that was cut short: the install is finished"
usual
rm -f "$M/bin/dockerd"; : >"$M/no-docker-unit"; : >"$M/docker-down"
flaky_docker_script 0
install --from "$M/agentbox"
status 0; says "an install that was cut short"; ran 1 "get-docker ran"; says_not "not run by a systemd service"; exists /usr/local/bin/agentbox
# Not when told to leave Docker alone.
: >"$M/no-docker-unit"; : >"$M/docker-down"; with_docker; rm -f "$M/bin/dockerd"; : >"$M/calls"
install --from "$M/agentbox" --no-docker
refused; says "its service is not, and --no-docker was given"; not_called "get-docker ran"
done_t

t "Docker Desktop, or another engine under Docker's name, is not installed over"
usual
rm -f "$M/bin/dockerd"; : >"$M/no-docker-unit"; : >"$M/docker-down"
flaky_docker_script 0
mkdir -p "$M/root/opt/docker-desktop"
install --from "$M/agentbox"
refused; says "not run by a systemd service named docker.service"; not_called "get-docker ran"
rm -rf "$M/root/opt/docker-desktop"
stub docker 'case "$1" in --version) echo "podman version 5.2.2" ;; info) exit 1 ;; esac'
install --from "$M/agentbox"
refused; says "not run by a systemd service named docker.service"; not_called "get-docker ran"
done_t

t "Docker installed but stopped: it is started"
usual
: >"$M/docker-down"
install --from "$M/agentbox"
status 0; called "systemctl enable --now docker"; says "starting it"
done_t

t "Docker installed and will not start"
usual
: >"$M/docker-down"
stub systemctl 'echo "systemctl $*" >>"$M/calls"; exit 0'
install --from "$M/agentbox"
refused; says '"docker info" fails'; absent /usr/local/bin/agentbox
# It stops there: a Docker that is installed is not installed again over.
says_not "Installing it with Docker's own script"; not_called "get.docker.com"
done_t

t "Docker that is not a systemd service of that name: refused before anything is changed"
usual
: >"$M/no-docker-unit"
install --from "$M/agentbox"
refused; says "not run by a systemd service named docker.service"; says "Nothing was changed"
not_called "runsc install"; not_called "systemctl reload docker"; absent /usr/local/bin/agentbox; absent /etc/systemd/system/agentbox.service
done_t

t "Docker without that service, stopped: not started by guesswork either"
usual
: >"$M/no-docker-unit"; : >"$M/docker-down"
install --from "$M/agentbox"
refused; says "not run by a systemd service named docker.service"; not_called "systemctl enable --now docker"
done_t

t "Docker that will not reload its settings is not restarted under running containers"
usual
: >"$M/reload-fails"; echo "3f2a9c1d0b7e" >"$M/docker-ps"
install --from "$M/agentbox"
refused; says "restarting it would stop the containers that are running"; not_called "systemctl restart docker"; absent /usr/local/bin/agentbox
done_t

t "Docker that will not reload its settings and will not say what runs is not restarted"
usual
: >"$M/reload-fails"; : >"$M/docker-ps-fails"
install --from "$M/agentbox"
refused; says "would not say whether any are"; not_called "systemctl restart docker"; absent /usr/local/bin/agentbox
done_t

t "Docker that will not reload its settings is restarted when nothing runs in it"
usual
: >"$M/reload-fails"
install --from "$M/agentbox"
status 0; called "systemctl restart docker"; exists /usr/local/bin/agentbox
done_t

t "Docker is given a moment after a reload, in whole seconds"
usual
echo 2 >"$M/slow-after-reload"
install --from "$M/agentbox"
status 0; ran 2 "sleep 1"; called "agentbox create"
done_t

t "an upgrade does not restart Docker"
usual
install --from "$M/agentbox"
make_agentbox "$M/agentbox2" 0.2.0
install --from "$M/agentbox2"
status 0; says "version 0.2.0"; not_called "systemctl restart docker"; not_called "systemctl stop docker"
done_t

t "without systemd Docker is told to read its settings again by signal"
with_docker; with_runsc; make_agentbox "$M/agentbox"
stub pkill 'echo "pkill $*" >>"$M/calls"'
install --from "$M/agentbox"
status 0; called "pkill -HUP -x dockerd"; not_called "systemctl"; says_not "restart Docker yourself"
done_t

t "without systemd and without pkill the person is told to restart Docker"
with_docker; with_runsc; make_agentbox "$M/agentbox"
install --from "$M/agentbox"
status 0; says "restart Docker yourself for the change to count"; says "Warnings from this run"
done_t

t "only the engine: Docker and gVisor are set up and nothing of agentbox is installed"
usual
install --engine-only
status 0; called "runsc install -- --overlay2=none"; called "systemctl reload docker"
says "Nothing of agentbox was installed"; says "Docker and gVisor are set up"; says_not "Warnings from this run"
absent /usr/local/bin/agentbox; absent /etc/systemd/system/agentbox.service; absent /etc/agentbox/agentbox.env; not_called "systemctl restart agentbox"
EXTRA_ENV="AGENTBOX_ENGINE_ONLY=yes" install
status 0; absent /usr/local/bin/agentbox
done_t

t "only the engine: what went wrong is repeated at the end there too"
with_docker; with_systemd
install --engine-only --no-gvisor
status 0; says "Nothing of agentbox was installed"; says "Warnings from this run"
said 2 "sandboxes will share this machine's kernel"
[ "$(sed -n '/^Warnings from this run:/,$p' "$M/out" | grep -c "sandboxes will share this machine's kernel")" = 1 ] || fail "the warning is not repeated under the heading at the end"
done_t

# -------------------------------------------------------------------- gVisor

t "gVisor present: Docker is given the runtime with file changes on disk"
usual
install --from "$M/agentbox"
status 0; called "runsc install -- --overlay2=none"; not_called "nvproxy=true"; called "systemctl reload docker"
not_called "apt-get"; says 'Docker now has the "runsc" runtime'; says_not "Warnings from this run"
done_t

t "Docker that does not list the runtime after gVisor was set up is called out"
usual
: >"$M/no-runsc-runtime"
install --from "$M/agentbox"
status 0; says 'Docker does not list the "runsc" runtime'; says_not 'Docker now has the "runsc" runtime'; says "Warnings from this run"
install --engine-only
status 0; says "gVisor is not in use yet"; says_not "Docker and gVisor are set up"; says "Warnings from this run"
done_t

t "gVisor set up, and the daemon says sandboxes do not run under it: called out"
usual
printf '%s\n' 'isolation                                       container (trusted code only)' 'why not gvisor                                  the runsc runtime did not start a container' >"$M/agentbox-info-says"
install --from "$M/agentbox"
status 0; says "the daemon says sandboxes do not run under it"; says "Warnings from this run"
# Asked for, it is no surprise.
install --from "$M/agentbox" --isolation container
status 0; says_not "the daemon says sandboxes do not run under it"
done_t

t "the daemon saying sandboxes run under gVisor is taken at its word"
usual
printf '%s\n' 'isolation                                       gvisor' 'gVisor version                                  release-20261117.0' >"$M/agentbox-info-says"
install --from "$M/agentbox"
status 0; says_not "do not run under it"; says_not "Warnings from this run"
done_t

t "no gVisor, apt: installed from gVisor's repository"
with_docker; with_systemd; with_apt; make_agentbox "$M/agentbox"
install --from "$M/agentbox"
status 0; called "apt-get -o DPkg::Lock::Timeout=300 install -y -qq runsc"; called "runsc install -- --overlay2=none"
file_has /etc/apt/sources.list.d/gvisor.list "https://storage.googleapis.com/gvisor/releases release main"
file_has /etc/apt/sources.list.d/gvisor.list "signed-by=/usr/share/keyrings/gvisor-archive-keyring.gpg"
exists /usr/share/keyrings/gvisor-archive-keyring.gpg
done_t

# The release archive as gVisor publishes it, with its checksum file.
gvisor_archive() {
	mkdir -p "$M/gv/gvisor-bin"
	(
		with_runsc
		mv "$M/bin/runsc" "$M/gv/runsc"
	)
	echo sidecar >"$M/gv/gvisor-bin/sentry"
	(cd "$M/gv" && tar -cjf "$M/gvisor.tar.bz2" runsc gvisor-bin)
	sum="$(sum512 "$M/gvisor.tar.bz2")"
	[ -z "${1:-}" ] || sum="$1"
	echo "$sum  gvisor.tar.bz2" >"$M/gvisor.tar.bz2.sha512"
	serve "https://storage.googleapis.com/gvisor/releases/release/latest/$2/gvisor.tar.bz2" "$M/gvisor.tar.bz2"
	serve "https://storage.googleapis.com/gvisor/releases/release/latest/$2/gvisor.tar.bz2.sha512" "$M/gvisor.tar.bz2.sha512"
}

t "no gVisor, no apt: installed from the release archive, checksum checked"
with_docker; with_systemd; make_agentbox "$M/agentbox"
gvisor_archive "" x86_64
install --from "$M/agentbox"
status 0; exists /usr/local/bin/runsc; exists /usr/local/bin/gvisor-bin/sentry; called "runsc install -- --overlay2=none"
done_t

t "the gVisor archive's owners and modes do not reach the folder Docker runs programs from"
with_docker; with_systemd; make_agentbox "$M/agentbox"
gvisor_archive "" x86_64
chmod 4777 "$M/gv/gvisor-bin/sentry"; chmod 777 "$M/gv/gvisor-bin"
(cd "$M/gv" && tar -cjf "$M/gvisor.tar.bz2" runsc gvisor-bin)
echo "$(sum512 "$M/gvisor.tar.bz2")  gvisor.tar.bz2" >"$M/gvisor.tar.bz2.sha512"
serve https://storage.googleapis.com/gvisor/releases/release/latest/x86_64/gvisor.tar.bz2 "$M/gvisor.tar.bz2"
serve https://storage.googleapis.com/gvisor/releases/release/latest/x86_64/gvisor.tar.bz2.sha512 "$M/gvisor.tar.bz2.sha512"
install --from "$M/agentbox"
status 0; mode /usr/local/bin/gvisor-bin/sentry "-rwxr-xr-x"; mode /usr/local/bin/runsc "-rwxr-xr-x"
[ "$(ls -ld "$M/root/usr/local/bin/gvisor-bin" | cut -c1-10)" = "drwxr-xr-x" ] || fail "gvisor-bin is $(ls -ld "$M/root/usr/local/bin/gvisor-bin" | cut -c1-10)"
done_t

t "a gVisor archive without runsc in it, or with a link in its place, is not installed"
with_docker; with_systemd; make_agentbox "$M/agentbox"
mkdir -p "$M/gv/gvisor-bin"; echo sidecar >"$M/gv/gvisor-bin/sentry"
(cd "$M/gv" && tar -cjf "$M/gvisor.tar.bz2" gvisor-bin)
echo "$(sum512 "$M/gvisor.tar.bz2")  gvisor.tar.bz2" >"$M/gvisor.tar.bz2.sha512"
serve https://storage.googleapis.com/gvisor/releases/release/latest/x86_64/gvisor.tar.bz2 "$M/gvisor.tar.bz2"
serve https://storage.googleapis.com/gvisor/releases/release/latest/x86_64/gvisor.tar.bz2.sha512 "$M/gvisor.tar.bz2.sha512"
install --from "$M/agentbox"
refused; says 'holds no "runsc" program'; absent /usr/local/bin/gvisor-bin; absent /usr/local/bin/agentbox
ln -s /bin/sh "$M/gv/runsc"
(cd "$M/gv" && tar -cjf "$M/gvisor.tar.bz2" runsc gvisor-bin)
echo "$(sum512 "$M/gvisor.tar.bz2")  gvisor.tar.bz2" >"$M/gvisor.tar.bz2.sha512"
serve https://storage.googleapis.com/gvisor/releases/release/latest/x86_64/gvisor.tar.bz2 "$M/gvisor.tar.bz2"
serve https://storage.googleapis.com/gvisor/releases/release/latest/x86_64/gvisor.tar.bz2.sha512 "$M/gvisor.tar.bz2.sha512"
install --from "$M/agentbox"
refused; says 'holds no "runsc" program'; absent /usr/local/bin/runsc; absent /usr/local/bin/gvisor-bin
done_t

t "the archive for the machine's chip type is the one fetched"
with_docker; with_systemd; make_agentbox "$M/agentbox"
gvisor_archive "" aarch64
STUB_ARCH=aarch64 install --from "$M/agentbox"
status 0; called "releases/release/latest/aarch64/gvisor.tar.bz2"; exists /usr/local/bin/runsc
done_t

t "a gVisor archive that fails its checksum is not installed"
with_docker; with_systemd; make_agentbox "$M/agentbox"
echo other >"$M/other"
gvisor_archive "$(sum512 "$M/other")" x86_64
install --from "$M/agentbox"
refused; says "did not match its checksum"; absent /usr/local/bin/runsc; absent /usr/local/bin/agentbox
done_t

t "a gVisor checksum file that holds no checksum does not pass for one"
with_docker; with_systemd; make_agentbox "$M/agentbox"
gvisor_archive "<html>not found</html>" x86_64
install --from "$M/agentbox"
refused; says "is not a SHA-512"; says_not "did not match its checksum"; absent /usr/local/bin/runsc; absent /usr/local/bin/agentbox
done_t

t "a gVisor checksum in capitals is the same checksum"
with_docker; with_systemd; make_agentbox "$M/agentbox"
gvisor_archive "" x86_64
tr 'a-f' 'A-F' <"$M/gvisor.tar.bz2.sha512" | sed 's/GVISOR.TAR.BZ2/gvisor.tar.bz2/' >"$M/upper"
serve https://storage.googleapis.com/gvisor/releases/release/latest/x86_64/gvisor.tar.bz2.sha512 "$M/upper"
install --from "$M/agentbox"
status 0; exists /usr/local/bin/runsc
done_t

t "gVisor from an earlier run is found though root's PATH leaves its folder out"
with_docker; with_systemd; make_agentbox "$M/agentbox"
(with_runsc; mkdir -p "$M/root/usr/local/bin"; mv "$M/bin/runsc" "$M/root/usr/local/bin/runsc")
install --from "$M/agentbox"
status 0; called "runsc install -- --overlay2=none"; not_called "curl https://storage.googleapis.com/gvisor"; not_called "apt-get"
done_t

t "no gVisor, no apt, and nothing to unpack its archive with"
with_docker; with_systemd; make_agentbox "$M/agentbox"
rm -f "$M/tools/bzip2"
gvisor_archive "" x86_64
install --from "$M/agentbox"
refused; says "no bzip2 to unpack it"; absent /usr/local/bin/runsc; absent /usr/local/bin/agentbox
# Said before anything is unpacked, not after tar has failed at it.
absent /usr/local/bin; says_not "Cannot exec"; says_not "tar:"
done_t

t "package lists that are busy are waited for"
with_docker; with_systemd; with_apt; make_agentbox "$M/agentbox"
echo 2 >"$M/apt-busy"
install --from "$M/agentbox"
status 0; ran 2 "sleep 6"; says "trying again shortly"; called "apt-get -o DPkg::Lock::Timeout=300 install -y -qq runsc"; called "runsc install"
done_t

t "package lists that never come are given up on"
with_docker; with_systemd; with_apt; make_agentbox "$M/agentbox"
echo 1000 >"$M/apt-busy"
install --from "$M/agentbox"
refused; says '"apt-get update" keeps failing'; ran 19 "sleep 6"; absent /usr/local/bin/agentbox
done_t

t "files are written for everyone to read, whatever root's umask"
with_docker; with_systemd; with_apt; make_agentbox "$M/agentbox"
# A settings file half-written by a run that was cut short, readable by
# root alone, does not pass that on.
mkdir -p "$M/root/etc/agentbox"; : >"$M/root/etc/agentbox/agentbox.env.new"; chmod 600 "$M/root/etc/agentbox/agentbox.env.new"
UMASK=077 install --from "$M/agentbox"
status 0; absent /etc/agentbox/agentbox.env.new
mode /usr/share/keyrings/gvisor-archive-keyring.gpg "-rw-r--r--"; mode /etc/apt/sources.list.d/gvisor.list "-rw-r--r--"
mode /etc/agentbox/agentbox.env "-rw-r--r--"; mode /usr/local/bin/agentbox "-rwxr-xr-x"
done_t

t "no gVisor, told not to install it: a warning, and the install goes on"
with_docker; with_systemd; make_agentbox "$M/agentbox"
install --from "$M/agentbox" --no-gvisor
status 0; says "Warnings from this run"; exists /usr/local/bin/agentbox
# Said where it happens, and again at the end where it is not scrolled past.
said 2 "sandboxes will share this machine's kernel"
[ "$(sed -n '/^Warnings from this run:/,$p' "$M/out" | grep -c "sandboxes will share this machine's kernel")" = 1 ] || fail "the warning is not repeated under the heading at the end"
done_t

t "no gVisor, told not to install it, and gVisor required"
with_docker; with_systemd; make_agentbox "$M/agentbox"
install --from "$M/agentbox" --no-gvisor --isolation gvisor
refused; says "--isolation gvisor requires it"; absent /usr/local/bin/agentbox
done_t

t "isolation container: gVisor is left alone"
usual
install --from "$M/agentbox" --isolation container
status 0; not_called "runsc install"; says "run only code you trust"; file_has /etc/agentbox/agentbox.env "AGENTBOX_ISOLATION=container"
done_t

t "an old kernel is called out"
with_docker; with_systemd; with_apt; make_agentbox "$M/agentbox"
STUB_KERNEL=5.4.0-200-generic install --from "$M/agentbox"
status 0; says "gVisor needs Linux 5.6 or newer and this kernel is 5.4.0-200-generic"
done_t

t "a new enough kernel is not"
with_docker; with_systemd; with_apt; make_agentbox "$M/agentbox"
STUB_KERNEL=5.6.0 install --from "$M/agentbox"
status 0; says_not "gVisor needs Linux 5.6"
done_t

# ---------------------------------------------------------------------- GPUs

t "a GPU machine: toolkit installed, Docker told, gVisor given the GPU switch"
with_docker; with_systemd; RUNSC_DRIVERS="550.54.15 560.35.03" with_apt; make_agentbox "$M/agentbox"
with_gpus 2 560.35.03
install --from "$M/agentbox"
status 0; says "Found 2 NVIDIA GPU(s), driver 560.35.03"
called "apt-get -o DPkg::Lock::Timeout=300 install -y -qq nvidia-container-toolkit"; called "nvidia-ctk runtime configure --runtime=docker"
called "runsc install -- --overlay2=none --nvproxy=true"
says "NVIDIA driver 560.35.03 is one this gVisor supports"; says_not "Warnings from this run"
file_has /etc/apt/sources.list.d/nvidia-container-toolkit.list "signed-by=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg"
done_t

t "a driver gVisor does not know is called out"
usual
with_runsc 550.54.15 560.35.03
stub nvidia-ctk 'echo "nvidia-ctk $*" >>"$M/calls"'
with_gpus 1 570.86.10
install --from "$M/agentbox"
status 0; says "NVIDIA driver 570.86.10 is not one this gVisor supports"; says "Supported: 550.54.15 560.35.03"; says "Warnings from this run"
done_t

t "a driver that is only the start of a supported one is not taken for it"
usual
with_runsc 550.54.150
stub nvidia-ctk 'echo "nvidia-ctk $*" >>"$M/calls"'
with_gpus 1 550.54.15
install --from "$M/agentbox"
status 0; says "550.54.15 is not one this gVisor supports"
done_t

t "a GPU machine without apt: the toolkit comes from NVIDIA's rpm repository"
with_docker; with_systemd; with_runsc 550.90.07; with_gpus 1 550.90.07; make_agentbox "$M/agentbox"
serve_text https://nvidia.github.io/libnvidia-container/stable/rpm/nvidia-container-toolkit.repo "[nvidia-container-toolkit]"
stub nvidia-ctk 'echo "nvidia-ctk $*" >>"$M/calls"'; mv "$M/bin/nvidia-ctk" "$M/ctk"
stub dnf 'echo "dnf $*" >>"$M/calls"; case "$*" in *nvidia-container-toolkit*) cp "$M/ctk" "$M/bin/nvidia-ctk" ;; esac'
install --from "$M/agentbox"
status 0; called "dnf install -y nvidia-container-toolkit"; file_has /etc/yum.repos.d/nvidia-container-toolkit.repo "[nvidia-container-toolkit]"
called "nvidia-ctk runtime configure --runtime=docker"; called "runsc install -- --overlay2=none --nvproxy=true"; not_called "apt-get"
done_t

t "a GPU machine with yum only"
with_docker; with_systemd; with_runsc 550.90.07; with_gpus 1 550.90.07; make_agentbox "$M/agentbox"
serve_text https://nvidia.github.io/libnvidia-container/stable/rpm/nvidia-container-toolkit.repo "[nvidia-container-toolkit]"
stub yum 'echo "yum $*" >>"$M/calls"'
install --from "$M/agentbox"
status 0; called "yum install -y nvidia-container-toolkit"; not_called "dnf"
# The package left no nvidia-ctk here, so Docker was not told: said, not passed over.
says "Docker was not told about the NVIDIA runtime"; says "Warnings from this run"; not_called "nvidia-ctk runtime configure"
done_t

t "the toolkit already there is not installed again"
usual
stub nvidia-ctk 'echo "nvidia-ctk $*" >>"$M/calls"'
with_gpus 1 560.35.03
install --from "$M/agentbox"
status 0; not_called "apt-get"; called "nvidia-ctk runtime configure --runtime=docker"
done_t

t "a GPU machine, told not to install the toolkit"
usual
with_gpus 1 560.35.03
install --from "$M/agentbox" --no-nvidia-toolkit
status 0; says "GPU sandboxes will fail to start until it is installed"; not_called "nvidia-ctk"
done_t

t "no GPU: nothing of NVIDIA's is touched"
usual
install --from "$M/agentbox"
status 0; not_called "nvidia"; says_not "NVIDIA"
done_t

t "nvidia-smi that does not answer"
usual
with_gpus 0 none
install --from "$M/agentbox"
status 0; says "nvidia-smi is installed but does not answer, and the daemon does not start until it does"; not_called "nvproxy=true"
done_t

t "an NVIDIA device without a driver"
usual
stub lspci 'echo "00:1e.0 3D controller: NVIDIA Corporation Tesla T4 (rev a1)"'
install --from "$M/agentbox"
status 0; says "has an NVIDIA device but no NVIDIA driver"
done_t

# ----------------------------------------------------------------- agentbox

t "nowhere to take agentbox from"
usual
install
refused; says "say where to take agentbox from"; says_not "is not https"; says_not "Downloading"; absent /usr/local/bin/agentbox
done_t

t "a file that is not there"
usual
install --from "$M/nothing-here"
refused; says "is not a file"
done_t

t "the binary itself"
usual
install --from "$M/agentbox"
status 0; exists /usr/local/bin/agentbox; says "version 0.1.0"; absent /usr/local/bin/agentbox.new
done_t

t "a release archive"
usual
(cd "$M" && tar -czf agentbox-linux-amd64.tar.gz agentbox)
install --from "$M/agentbox-linux-amd64.tar.gz"
status 0; exists /usr/local/bin/agentbox; says "version 0.1.0"
done_t

t "an archive with no agentbox in it"
usual
echo hello >"$M/README"
(cd "$M" && tar -czf other.tar.gz README)
install --from "$M/other.tar.gz"
refused; says 'without an "agentbox" file'; absent /usr/local/bin/agentbox
says_not "No such file"; absent /usr/local/bin/agentbox.new; absent /usr/local/bin
done_t

t "a download without a checksum is refused"
usual
serve https://example.com/agentbox.tar.gz "$M/agentbox"
install --from https://example.com/agentbox.tar.gz
refused; says "only installed with a checksum"; not_called "curl https://example.com/agentbox.tar.gz"
done_t

t "a download whose checksum matches"
usual
serve https://example.com/agentbox "$M/agentbox"
install --from https://example.com/agentbox --sha256 "$(sum256 "$M/agentbox")"
status 0; says "Checksum matches"; exists /usr/local/bin/agentbox
done_t

t "a machine with wget and no curl"
usual
rm -f "$M/bin/curl"
stub wget '
out=""; url=""; tries=""
while [ "$#" -gt 0 ]; do
	case "$1" in
	-O) out="$2"; shift 2 ;;
	--tries=*) tries="$1"; shift ;;
	-*) shift ;;
	*) url="$1"; shift ;;
	esac
done
echo "wget $tries $url" >>"$M/calls"
f="$M/urls/$(printf %s "$url" | tr "/:" "__")"
[ -f "$f" ] || exit 8
cp "$f" "$out"'
serve https://dl.example.com/agentbox "$M/agentbox"
install --from https://dl.example.com/agentbox --sha256 "$(sum256 "$M/agentbox")"
status 0; called "wget --tries=3 https://dl.example.com/agentbox"; exists /usr/local/bin/agentbox
done_t

t "a download whose checksum does not match"
usual
serve https://example.com/agentbox "$M/agentbox"
install --from https://example.com/agentbox --sha256 0000000000000000000000000000000000000000000000000000000000000000
refused; says "checksum mismatch"; absent /usr/local/bin/agentbox
done_t

t "a local file is checked too when a checksum is given"
usual
echo other >"$M/other"
install --from "$M/agentbox" --sha256 "$(sum256 "$M/other")"
refused; says "checksum mismatch"; absent /usr/local/bin/agentbox
done_t

t "a checksum that is not one is refused, not skipped"
usual
install --from "$M/agentbox" --sha256 abc
refused; says "is not a SHA-256"; says_not "expected abc"; absent /usr/local/bin/agentbox
# The right length, and not a checksum all the same.
install --from "$M/agentbox" --sha256 zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz
refused; says "is not a SHA-256"; says_not "expected zzzz"; absent /usr/local/bin/agentbox
done_t

t "an empty checksum file at the release address"
usual
(cd "$M" && tar -czf a.tar.gz agentbox)
serve https://releases.example.com/v1/agentbox-linux-amd64.tar.gz "$M/a.tar.gz"
: >"$M/empty"
serve https://releases.example.com/v1/agentbox-linux-amd64.tar.gz.sha256 "$M/empty"
EXTRA_ENV="AGENTBOX_RELEASE_URL=https://releases.example.com/v1" install
refused; says "is empty"; says_not "only installed with a checksum"; says_not "Downloading"; absent /usr/local/bin/agentbox
done_t

t "a release address: the archive for this chip type and its checksum"
usual
(cd "$M" && tar -czf a.tar.gz agentbox)
serve https://releases.example.com/v1/agentbox-linux-arm64.tar.gz "$M/a.tar.gz"
serve_text https://releases.example.com/v1/agentbox-linux-arm64.tar.gz.sha256 "$(sum256 "$M/a.tar.gz")  agentbox-linux-arm64.tar.gz"
STUB_ARCH=aarch64 EXTRA_ENV="AGENTBOX_RELEASE_URL=https://releases.example.com/v1" install
status 0; called "curl https://releases.example.com/v1/agentbox-linux-arm64.tar.gz.sha256"; says "Checksum matches"; exists /usr/local/bin/agentbox
done_t

t "a build for another machine leaves the old one in place"
usual
install --from "$M/agentbox"
printf '#!/bin/sh\nexit 126\n' >"$M/wrong"; chmod +x "$M/wrong"
install --from "$M/wrong"
refused; says "does not run on this machine"; absent /usr/local/bin/agentbox.new
[ "$("$M/root/usr/local/bin/agentbox" version)" = 0.1.0 ] || fail "the working binary was replaced"
[ "$(ls "$M/root/usr/local/bin" | grep -c .)" = 1 ] || fail "something was left beside the binary: $(ls "$M/root/usr/local/bin" | tr '\n' ' ')"
done_t

t "another run's half-written binary is not written into"
usual
mkdir -p "$M/root/usr/local/bin"; echo "another run's" >"$M/root/usr/local/bin/agentbox.new"
install --from "$M/agentbox"
status 0; exists /usr/local/bin/agentbox; file_line /usr/local/bin/agentbox.new "another run's"
[ "$(ls "$M/root/usr/local/bin" | grep -c .)" = 2 ] || fail "this run left a file of its own: $(ls "$M/root/usr/local/bin" | tr '\n' ' ')"
done_t

# ------------------------------------------------------------------ service

t "the service: settings, unit, enabled and started"
usual
install --from "$M/agentbox" --listen 10.0.0.5:8443 --isolation gvisor --extra-args "--max-sandboxes 8 --gpu-idle-suspend 15m"
status 0
file_has /etc/agentbox/agentbox.env "AGENTBOX_LISTEN=10.0.0.5:8443"
file_has /etc/agentbox/agentbox.env "AGENTBOX_ISOLATION=gvisor"
file_has /etc/agentbox/agentbox.env "AGENTBOX_EXTRA_ARGS=--max-sandboxes 8 --gpu-idle-suspend 15m"
file_line /etc/agentbox/agentbox.env "AGENTBOX_TLS_CERT="; file_line /etc/agentbox/agentbox.env "AGENTBOX_TLS_KEY="
file_has /etc/systemd/system/agentbox.service 'ExecStart=/usr/local/bin/agentbox serve --listen ${AGENTBOX_LISTEN} --isolation ${AGENTBOX_ISOLATION} --data-dir /var/lib/agentbox --tls-cert ${AGENTBOX_TLS_CERT} --tls-key ${AGENTBOX_TLS_KEY} $AGENTBOX_EXTRA_ARGS'
# Docker is wanted, not required: stopping Docker must not stop the daemon
# for good.
file_has /etc/systemd/system/agentbox.service "Wants=docker.service"
file_has /etc/systemd/system/agentbox.service "After=docker.service"
file_lacks /etc/systemd/system/agentbox.service "Requires="
called "systemctl daemon-reload"; called "systemctl enable agentbox.service"; called "systemctl restart agentbox.service"
says "plain HTTP"; says_not "ssh -N -L"; says_not "HTTPS"
# The daemon is asked at its private address too, which takes its key.
called "agentbox info [http://10.0.0.5:8443]"; called "agentbox create --timeout 2m [http://10.0.0.5:8443]"; says "A sandbox was created"
mode /usr/local/bin/agentbox "-rwxr-xr-x"; mode /etc/agentbox/agentbox.env "-rw-r--r--"; mode /etc/systemd/system/agentbox.service "-rw-r--r--"
done_t

t "by default the API is for this machine only, and the tunnel is shown"
usual
install --from "$M/agentbox"
status 0; file_has /etc/agentbox/agentbox.env "AGENTBOX_LISTEN=127.0.0.1:7070"; file_has /etc/agentbox/agentbox.env "AGENTBOX_ISOLATION=auto"
says "ssh -N -L 7070:127.0.0.1:7070"; says_not "plain HTTP"
done_t

t "the test sandbox: created, used, removed"
usual
install --from "$M/agentbox"
status 0; called "agentbox create --timeout 2m"; called "agentbox exec sbx_test echo sandbox-ok"; called "agentbox kill sbx_test"
says "A sandbox was created, ran a command and was removed."
done_t

t "a test sandbox that answers wrongly is called out, and still removed"
usual
echo "exec format error" >"$M/agentbox-exec-says"
install --from "$M/agentbox"
status 0; says "did not answer as expected: exec format error"; called "agentbox kill sbx_test"; says "Warnings from this run"
done_t

t "a test sandbox that cannot be created is called out"
usual
: >"$M/create-fails"
install --from "$M/agentbox"
status 0; says "Warnings from this run"; said 2 "a test sandbox could not be created: no image"
done_t

t "no test sandbox when told so"
usual
install --from "$M/agentbox" --no-self-test
status 0; not_called "agentbox create"
done_t

t "a daemon that never answers is called out"
usual
: >"$M/daemon-down"
install --from "$M/agentbox"
status 0; says "journalctl -u agentbox"; not_called "agentbox create"
says "Warnings from this run"; said 2 "the daemon did not answer within a minute"
done_t

t "a daemon that never answers fails the install for a caller that asks for that"
usual
: >"$M/daemon-down"
install --from "$M/agentbox" --require-daemon
refused; says "the daemon does not answer (--require-daemon)"; says "Warnings from this run"; exists /usr/local/bin/agentbox
EXTRA_ENV="AGENTBOX_REQUIRE_DAEMON=yes" install --from "$M/agentbox"
refused; says "the daemon does not answer (--require-daemon)"
rm -f "$M/daemon-down"
install --from "$M/agentbox" --require-daemon
status 0; says_not "--require-daemon"
# Where nothing was to start the daemon there is nothing to hold against it.
: >"$M/daemon-down"
install --from "$M/agentbox" --require-daemon --no-service
status 0
done_t

t "the daemon is asked at the address it listens on"
usual
install --from "$M/agentbox" --listen 0.0.0.0:9000
status 0; called "agentbox info [http://127.0.0.1:9000]"; called "agentbox kill sbx_test [http://127.0.0.1:9000]"
done_t

t "no service when told so: what is said at the end is true of that"
usual; with_cert
install --from "$M/agentbox" --no-service --listen 0.0.0.0:8443 --isolation gvisor --tls-cert "$M/box.pem" --tls-key "$M/box.key" --extra-args "--max-sandboxes 4"
status 0; exists /usr/local/bin/agentbox; absent /etc/systemd/system/agentbox.service; not_called "systemctl restart agentbox"
says "No service runs the daemon on this machine"
says "    agentbox serve --listen 0.0.0.0:8443 --isolation gvisor --data-dir /var/lib/agentbox --tls-cert $M/box.pem --tls-key $M/box.key --max-sandboxes 4"
# Nothing is served yet, and no settings file was written.
says_not "The API is served over HTTPS"; says_not "journalctl"; says_not "agentbox.env"; says_not "API address"
absent /etc/agentbox/agentbox.env
done_t

t "without systemd the files are written and the person is told how to start the daemon as it was set"
with_docker; with_runsc; make_agentbox "$M/agentbox"; with_cert
stub pkill 'exit 0'
install --from "$M/agentbox" --listen 0.0.0.0:8443 --tls-cert "$M/box.pem" --tls-key "$M/box.key" --extra-args "--max-sandboxes 4"
status 0; exists /etc/systemd/system/agentbox.service; says "systemd is not running here"; not_called "agentbox create"
said 3 "agentbox serve --listen 0.0.0.0:8443 --isolation auto --data-dir /var/lib/agentbox --tls-cert $M/box.pem --tls-key $M/box.key --max-sandboxes 4"
says_not "The API is served over HTTPS"; says_not "journalctl"; says "once systemd runs it: /etc/agentbox/agentbox.env"
done_t

t "plain settings, no service: the command to run has no HTTPS in it"
usual
install --from "$M/agentbox" --no-service
status 0; says "    agentbox serve --listen 127.0.0.1:7070 --isolation auto --data-dir /var/lib/agentbox"; says_not "--tls-cert"
done_t

# ------------------------------------------------------- again, and removal

t "a second run upgrades and keeps the settings it was not given"
usual
install --from "$M/agentbox" --listen 10.0.0.5:8443 --isolation gvisor --extra-args "--max-sandboxes 8"
make_agentbox "$M/agentbox2" 0.2.0
install --from "$M/agentbox2"
status 0; says "version 0.2.0"
file_has /etc/agentbox/agentbox.env "AGENTBOX_LISTEN=10.0.0.5:8443"
file_has /etc/agentbox/agentbox.env "AGENTBOX_ISOLATION=gvisor"
file_has /etc/agentbox/agentbox.env "AGENTBOX_EXTRA_ARGS=--max-sandboxes 8"
[ "$(grep -c 'systemctl restart agentbox.service' "$M/calls")" = 2 ] || fail "the service was not restarted for the new binary"
done_t

t "a second run changes the settings it is given"
usual
install --from "$M/agentbox" --listen 10.0.0.5:8443 --extra-args "--max-sandboxes 8"
install --from "$M/agentbox" --listen 127.0.0.1:7070 --extra-args ""
status 0
file_has /etc/agentbox/agentbox.env "AGENTBOX_LISTEN=127.0.0.1:7070"
! grep -q "max-sandboxes" "$M/root/etc/agentbox/agentbox.env" || fail "the extra flags were kept though they were set to nothing"
done_t

t "HTTPS: the daemon is asked over HTTPS, trusting the certificate it was given"
usual; with_cert
install --from "$M/agentbox" --listen 0.0.0.0:443 --tls-cert "$M/box.pem" --tls-key "$M/box.key"
status 0
file_has /etc/agentbox/agentbox.env "AGENTBOX_TLS_CERT=$M/box.pem"
file_has /etc/agentbox/agentbox.env "AGENTBOX_TLS_KEY=$M/box.key"
called "agentbox info [https://127.0.0.1:443]"; called "agentbox-pin $M/box.pem"; called "agentbox create --timeout 2m [https://127.0.0.1:443]"
says "The daemon answers over HTTPS"; says "A sandbox was created"
says "The API is served over HTTPS"; says "https://<the name the certificate is for>:443"; says_not "plain HTTP"; says_not "ssh -N -L"
done_t

t "HTTPS: a daemon that does not answer over it is called out"
usual; with_cert
: >"$M/daemon-down"
install --from "$M/agentbox" --listen 0.0.0.0:443 --tls-cert "$M/box.pem" --tls-key "$M/box.key"
status 0; says "the daemon did not answer within a minute"; says_not "The daemon answers over HTTPS"; not_called "agentbox create"
done_t

t "HTTPS: a certificate without its key"
usual; with_cert
install --from "$M/agentbox" --tls-cert "$M/box.pem"
refused; says "--tls-cert and --tls-key go together"; absent /etc/agentbox/agentbox.env; absent /usr/local/bin/agentbox
# That is the whole complaint: the missing one is not also called a bad path.
says_not "as a full path"; says_not "is not a file"
install --from "$M/agentbox" --tls-key "$M/box.key"
refused; says "--tls-cert and --tls-key go together"; says_not "as a full path"; says_not "is not a file"
done_t

t "HTTPS: a certificate that is not there, or not given by its full path"
usual; with_cert
install --from "$M/agentbox" --tls-cert "$M/nowhere.pem" --tls-key "$M/box.key"
refused; says "nowhere.pem is not a file"; absent /usr/local/bin/agentbox
install --from "$M/agentbox" --tls-cert "$M/box.pem" --tls-key "$M/nowhere.key"
refused; says "nowhere.key is not a file"
install --from "$M/agentbox" --tls-cert box.pem --tls-key box.key
refused; says "give box.pem as a full path"; absent /etc/agentbox/agentbox.env
done_t

t "HTTPS: the certificate is not taken among the extra flags, where it would be lost later"
usual; with_cert
install --from "$M/agentbox" --extra-args "--max-sandboxes 4 --tls-cert $M/box.pem --tls-key $M/box.key"
refused; says "with --tls-cert and --tls-key, not inside --extra-args"; absent /etc/agentbox/agentbox.env; absent /usr/local/bin/agentbox
install --from "$M/agentbox" --extra-args "-tls-cert $M/box.pem -tls-key $M/box.key"
refused; says "not inside --extra-args"
done_t

t "HTTPS: other settings given later leave it on"
usual; with_cert
install --from "$M/agentbox" --listen 0.0.0.0:443 --tls-cert "$M/box.pem" --tls-key "$M/box.key"
install --from "$M/agentbox" --extra-args "--max-sandboxes 50"
status 0
file_has /etc/agentbox/agentbox.env "AGENTBOX_TLS_CERT=$M/box.pem"
file_has /etc/agentbox/agentbox.env "AGENTBOX_TLS_KEY=$M/box.key"
file_has /etc/agentbox/agentbox.env "AGENTBOX_EXTRA_ARGS=--max-sandboxes 50"
file_has /etc/agentbox/agentbox.env "AGENTBOX_LISTEN=0.0.0.0:443"
says "The API is served over HTTPS"; says_not "plain HTTP"
done_t

t "HTTPS: turned off only when asked"
usual; with_cert
install --from "$M/agentbox" --listen 0.0.0.0:443 --tls-cert "$M/box.pem" --tls-key "$M/box.key"
install --from "$M/agentbox" --no-tls --listen 127.0.0.1:7070
status 0
file_lacks /etc/agentbox/agentbox.env "box.pem"; file_lacks /etc/agentbox/agentbox.env "box.key"
says_not "The API is served over HTTPS"; called "agentbox info [http://127.0.0.1:7070]"
done_t

t "HTTPS: empty certificate settings in the environment say nothing, and do not turn it off"
usual; with_cert
install --from "$M/agentbox" --listen 0.0.0.0:443 --tls-cert "$M/box.pem" --tls-key "$M/box.key"
EXTRA_ENV="AGENTBOX_TLS_CERT= AGENTBOX_TLS_KEY=" install --from "$M/agentbox"
status 0
file_line /etc/agentbox/agentbox.env "AGENTBOX_TLS_CERT=$M/box.pem"; file_line /etc/agentbox/agentbox.env "AGENTBOX_TLS_KEY=$M/box.key"
says "The API is served over HTTPS"
# The environment's way to turn it off is a switch of its own.
EXTRA_ENV="AGENTBOX_NO_TLS=yes" install --from "$M/agentbox" --listen 127.0.0.1:7070
status 0
file_line /etc/agentbox/agentbox.env "AGENTBOX_TLS_CERT="; file_line /etc/agentbox/agentbox.env "AGENTBOX_TLS_KEY="
says_not "The API is served over HTTPS"; called "agentbox info [http://127.0.0.1:7070]"
# A certificate given beside the switch wins: it was asked for by name.
EXTRA_ENV="AGENTBOX_NO_TLS=yes" install --from "$M/agentbox" --listen 0.0.0.0:443 --tls-cert "$M/box.pem" --tls-key "$M/box.key"
status 0; file_line /etc/agentbox/agentbox.env "AGENTBOX_TLS_CERT=$M/box.pem"
done_t

t "plain HTTP beyond this machine is called out"
usual
install --from "$M/agentbox" --listen 0.0.0.0:7070
status 0; says "over plain HTTP"; says_not "The API is served over HTTPS"; called "agentbox info"
done_t

t "settings given through the environment"
usual
EXTRA_ENV="AGENTBOX_FROM=$M/agentbox AGENTBOX_LISTEN=0.0.0.0:7070 AGENTBOX_SELF_TEST=no AGENTBOX_INSTALL_GVISOR=no" install
status 0; file_has /etc/agentbox/agentbox.env "AGENTBOX_LISTEN=0.0.0.0:7070"; not_called "agentbox create"
done_t

t "a switch in the environment that is neither yes nor no is refused, not guessed at"
usual
for sw in AGENTBOX_INSTALL_GVISOR AGENTBOX_INSTALL_DOCKER AGENTBOX_INSTALL_NVIDIA_TOOLKIT AGENTBOX_SERVICE AGENTBOX_SELF_TEST AGENTBOX_ENGINE_ONLY AGENTBOX_NO_TLS AGENTBOX_REQUIRE_DAEMON; do
	EXTRA_ENV="$sw=true" install --from "$M/agentbox"
	refused; says "$sw must be yes or no, not \"true\""
done
EXTRA_ENV="AGENTBOX_INSTALL_GVISOR=No" install --from "$M/agentbox"
refused; says "AGENTBOX_INSTALL_GVISOR must be yes or no"
not_called "docker"; absent /usr/local/bin/agentbox; absent /etc/agentbox/agentbox.env
done_t

t "uninstall removes the service and the binary and keeps the rest"
usual
install --from "$M/agentbox"
install --uninstall
status 0; absent /usr/local/bin/agentbox; absent /etc/systemd/system/agentbox.service; exists /etc/agentbox/agentbox.env
called "systemctl disable --now agentbox.service"; says "Kept:"
# Left for a cloud that runs its startup script at every boot, whether or
# not that script has run here before.
file_line /etc/agentbox/installed-by-startup "removed=yes"
done_t

t "uninstall on a machine that has no settings folder left"
usual
install --uninstall
status 0; file_line /etc/agentbox/installed-by-startup "removed=yes"
done_t

t "uninstall works whatever is in the settings file"
usual
install --from "$M/agentbox"
printf '%s\n' 'AGENTBOX_LISTEN=nonsense' 'AGENTBOX_ISOLATION=strongest' 'AGENTBOX_EXTRA_ARGS=--tls-cert /gone.pem \' '  --more' >"$M/root/etc/agentbox/agentbox.env"
install --uninstall
status 0; absent /usr/local/bin/agentbox; absent /etc/systemd/system/agentbox.service
done_t

t "settings a person added to the file are kept, and the installer's own are not doubled"
usual
install --from "$M/agentbox" --listen 10.0.0.5:8443
printf '%s\n' '# ours: the proxy the daemon pulls images through' 'HTTPS_PROXY=http://proxy.internal:3128' >>"$M/root/etc/agentbox/agentbox.env"
install --from "$M/agentbox" --extra-args "--max-sandboxes 8"
install --from "$M/agentbox"
status 0
file_has /etc/agentbox/agentbox.env "HTTPS_PROXY=http://proxy.internal:3128"
file_has /etc/agentbox/agentbox.env "# ours: the proxy the daemon pulls images through"
file_has /etc/agentbox/agentbox.env "AGENTBOX_LISTEN=10.0.0.5:8443"
file_has /etc/agentbox/agentbox.env "AGENTBOX_EXTRA_ARGS=--max-sandboxes 8"
for line in '^AGENTBOX_LISTEN=' '^AGENTBOX_ISOLATION=' '^AGENTBOX_TLS_CERT=' '^AGENTBOX_TLS_KEY=' '^AGENTBOX_EXTRA_ARGS=' '^HTTPS_PROXY=' 'Settings for the agentbox service'; do
	[ "$(grep -c -- "$line" "$M/root/etc/agentbox/agentbox.env")" = 1 ] || fail "the settings file has $(grep -c -- "$line" "$M/root/etc/agentbox/agentbox.env") lines matching $line"
done
done_t

t "a settings file written by an earlier installer is taken over as it is"
usual
mkdir -p "$M/root/etc/agentbox"
printf '%s\n' '# Settings for the agentbox service. After a change: systemctl restart agentbox' '# Sandboxes keep running across a restart.' 'AGENTBOX_LISTEN=10.0.0.5:8443' 'AGENTBOX_ISOLATION=gvisor' '# More flags for "agentbox serve", as on a command line. See: agentbox serve --help' 'AGENTBOX_EXTRA_ARGS=--max-sandboxes 8' >"$M/root/etc/agentbox/agentbox.env"
install --from "$M/agentbox"
status 0
file_has /etc/agentbox/agentbox.env "AGENTBOX_LISTEN=10.0.0.5:8443"; file_has /etc/agentbox/agentbox.env "AGENTBOX_ISOLATION=gvisor"; file_has /etc/agentbox/agentbox.env "AGENTBOX_EXTRA_ARGS=--max-sandboxes 8"
[ "$(grep -c 'Settings for the agentbox service' "$M/root/etc/agentbox/agentbox.env")" = 1 ] || fail "the old heading was kept beside the new one"
[ "$(grep -c 'More flags for' "$M/root/etc/agentbox/agentbox.env")" = 1 ] || fail "the old note on extra flags was kept beside the new one"
done_t

t "a value a person put in quotes is read without them"
usual
install --from "$M/agentbox"
printf '%s\n' 'AGENTBOX_LISTEN="10.0.0.5:8443"' 'AGENTBOX_ISOLATION="container"' 'AGENTBOX_EXTRA_ARGS="--max-sandboxes 8"' >"$M/root/etc/agentbox/agentbox.env"
install --from "$M/agentbox"
status 0
file_has /etc/agentbox/agentbox.env "AGENTBOX_LISTEN=10.0.0.5:8443"; file_has /etc/agentbox/agentbox.env "AGENTBOX_ISOLATION=container"; file_has /etc/agentbox/agentbox.env "AGENTBOX_EXTRA_ARGS=--max-sandboxes 8"
called "agentbox info [http://10.0.0.5:8443]"
done_t

t "a value in single quotes, or with blanks after it, is read as systemd reads it"
usual
install --from "$M/agentbox"
printf '%s\n' "AGENTBOX_LISTEN='10.0.0.5:8443'  " "AGENTBOX_ISOLATION=container	" "AGENTBOX_EXTRA_ARGS='--max-sandboxes 8'" >"$M/root/etc/agentbox/agentbox.env"
install --from "$M/agentbox"
status 0
file_line /etc/agentbox/agentbox.env "AGENTBOX_LISTEN=10.0.0.5:8443"; file_line /etc/agentbox/agentbox.env "AGENTBOX_ISOLATION=container"; file_line /etc/agentbox/agentbox.env "AGENTBOX_EXTRA_ARGS=--max-sandboxes 8"
called "agentbox info [http://10.0.0.5:8443]"
done_t

t "quotes inside the extra flags are kept, as systemd honours them"
usual
install --from "$M/agentbox" --extra-args '--volume "team models:/models:ro" --max-sandboxes 8'
install --from "$M/agentbox"
status 0; file_line /etc/agentbox/agentbox.env 'AGENTBOX_EXTRA_ARGS=--volume "team models:/models:ro" --max-sandboxes 8'
done_t

t "a setting a person set again further down is the one in force, and ends up on one line"
usual
install --from "$M/agentbox" --listen 10.0.0.5:8443 --extra-args "--max-sandboxes 8"
# As systemd reads the file: blanks before a name and around its "=" do not
# count, and the last line for a name wins.
printf '%s\n' '  AGENTBOX_LISTEN = 10.0.0.9:9000' 'AGENTBOX_EXTRA_ARGS=--max-sandboxes 3' 'AGENTBOX_EXTRA_ARGS = --max-sandboxes 5' '	AGENTBOX_ISOLATION	= container' 'HTTPS_PROXY=http://proxy.internal:3128' >>"$M/root/etc/agentbox/agentbox.env"
: >"$M/calls"
install --from "$M/agentbox"
status 0
file_line /etc/agentbox/agentbox.env "AGENTBOX_LISTEN=10.0.0.9:9000"; file_line /etc/agentbox/agentbox.env "AGENTBOX_EXTRA_ARGS=--max-sandboxes 5"
file_line /etc/agentbox/agentbox.env "AGENTBOX_ISOLATION=container"
file_line /etc/agentbox/agentbox.env "HTTPS_PROXY=http://proxy.internal:3128"
lines 1 /etc/agentbox/agentbox.env 'AGENTBOX_LISTEN'; lines 1 /etc/agentbox/agentbox.env 'AGENTBOX_EXTRA_ARGS[[:space:]]*='; lines 1 /etc/agentbox/agentbox.env 'AGENTBOX_ISOLATION'
# And the daemon is asked where it now listens.
called "agentbox info [http://10.0.0.9:9000]"; not_called "agentbox info [http://10.0.0.5:8443]"
# A setting given now still wins over all of them.
printf '%s\n' ' AGENTBOX_LISTEN=10.0.0.7:7000' >>"$M/root/etc/agentbox/agentbox.env"
install --from "$M/agentbox" --listen 127.0.0.1:7070
status 0; file_line /etc/agentbox/agentbox.env "AGENTBOX_LISTEN=127.0.0.1:7070"; lines 1 /etc/agentbox/agentbox.env 'AGENTBOX_LISTEN'
done_t

t "a setting that goes on in the next line is not rewritten: the installer stops"
usual
install --from "$M/agentbox"
printf '%s\n' 'AGENTBOX_LISTEN=127.0.0.1:7070' 'AGENTBOX_ISOLATION=auto' 'AGENTBOX_EXTRA_ARGS=--max-sandboxes 8 \' '  --gpu-idle-suspend 15m' >"$M/root/etc/agentbox/agentbox.env"
cp "$M/root/etc/agentbox/agentbox.env" "$M/env-before"; : >"$M/calls"
install --from "$M/agentbox"
refused; says "goes on in the next line"; says "Nothing was changed"; not_called "docker"; not_called "systemctl"
cmp -s "$M/env-before" "$M/root/etc/agentbox/agentbox.env" || fail "the settings file was changed"
# A line of the person's own that does so is theirs, and is left alone.
printf '%s\n' 'AGENTBOX_LISTEN=127.0.0.1:7070' 'NO_PROXY=10.0.0.0/8,\' '  localhost' >"$M/root/etc/agentbox/agentbox.env"
install --from "$M/agentbox"
status 0; file_line /etc/agentbox/agentbox.env 'NO_PROXY=10.0.0.0/8,\'; file_line /etc/agentbox/agentbox.env '  localhost'
done_t

t "a backslash in a setting, which systemd would take out, is refused"
usual
install --from "$M/agentbox" --extra-args '--volume team\ models:/models'
refused; says "cannot contain a backslash"; absent /etc/agentbox/agentbox.env; absent /usr/local/bin/agentbox
done_t

t "options written as --name=value"
usual; with_cert
install "--from=$M/agentbox" "--sha256=$(sum256 "$M/agentbox")" --listen=0.0.0.0:8443 --isolation=gvisor "--tls-cert=$M/box.pem" "--tls-key=$M/box.key" "--extra-args=--max-sandboxes 8"
status 0
file_has /etc/agentbox/agentbox.env "AGENTBOX_LISTEN=0.0.0.0:8443"; file_has /etc/agentbox/agentbox.env "AGENTBOX_ISOLATION=gvisor"
file_has /etc/agentbox/agentbox.env "AGENTBOX_TLS_CERT=$M/box.pem"; file_has /etc/agentbox/agentbox.env "AGENTBOX_TLS_KEY=$M/box.key"
file_has /etc/agentbox/agentbox.env "AGENTBOX_EXTRA_ARGS=--max-sandboxes 8"
install "--from=$M/agentbox" "--sha256=$(sum256 "$M/box.pem")"
refused; says "checksum"
done_t

t "the daemon saying sandboxes can reach the cloud's metadata service is passed on"
usual
printf '%s\n' 'isolation                                       gvisor' 'sandboxes kept from the cloud metadata service  no' >"$M/agentbox-info-says"
install --from "$M/agentbox"
status 0; says "can reach the cloud's metadata service"; says "Warnings from this run"
printf '%s\n' 'isolation                                       gvisor' 'sandboxes kept from the cloud metadata service  yes' 'snapshot and fork                               no' >"$M/agentbox-info-says"
install --from "$M/agentbox"
status 0; says_not "can reach the cloud's metadata service"; says_not "Warnings from this run"
done_t

t "help changes nothing"
usual
install --help
status 0; says "--from <file or URL>"; absent /usr/local/bin/agentbox; not_called "docker"
done_t

t "a release address that is not https is refused without a checksum of your own"
usual
(cd "$M" && tar -czf a.tar.gz agentbox)
serve http://releases.example.com/v1/agentbox-linux-amd64.tar.gz "$M/a.tar.gz"
serve_text http://releases.example.com/v1/agentbox-linux-amd64.tar.gz.sha256 "$(sum256 "$M/a.tar.gz")"
EXTRA_ENV="AGENTBOX_RELEASE_URL=http://releases.example.com/v1" install
refused; says "is not https"; absent /usr/local/bin/agentbox; not_called "curl http://releases.example.com/v1/agentbox-linux-amd64.tar.gz.sha256"
EXTRA_ENV="AGENTBOX_RELEASE_URL=http://releases.example.com/v1" install --sha256 "$(sum256 "$M/a.tar.gz")"
status 0; exists /usr/local/bin/agentbox
done_t

t "a release address with a slash at its end"
usual; a_release
EXTRA_ENV="AGENTBOX_RELEASE_URL=https://releases.example.com/v1/" install
status 0; called "curl https://releases.example.com/v1/agentbox-linux-amd64.tar.gz"
done_t

# ------------------------------------------------- the cloud first-boot script

t "first boot: the release address was not filled in"
usual; a_release
startup
refused; says "RELEASE was not set"; not_called "curl"; absent /usr/local/bin/agentbox
file_has /var/log/agentbox-install.log "RELEASE was not set"
done_t

t "first boot: a release address that is not https"
usual; a_release
startup RELEASE=http://releases.example.com/v1
refused; says "must be an https address"; not_called "curl"; absent /usr/local/bin/agentbox
done_t

t "first boot: agentbox is installed from the release, for this machine only"
usual; a_release
startup RELEASE=https://releases.example.com/v1/
status 0; exists /usr/local/bin/agentbox; exists /etc/systemd/system/agentbox.service
file_has /etc/agentbox/agentbox.env "AGENTBOX_LISTEN=127.0.0.1:7070"
file_has /etc/agentbox/agentbox.env "AGENTBOX_ISOLATION=auto"
file_has /var/log/agentbox-install.log "A sandbox was created, ran a command and was removed."
says "installed; the API key is in /var/lib/agentbox/api-key"; says_not "with warnings"
called "curl https://releases.example.com/v1/install.sh"
# The installer is kept, for a later boot that has to run it again.
cmp -s "$SCRIPT" "$M/root/etc/agentbox/install.sh" || fail "the installer was not kept in /etc/agentbox/install.sh"
absent /run/agentbox-startup.lock
done_t

t "first boot: warnings of the installer are pointed at"
usual; a_release
: >"$M/no-runsc-runtime"
startup RELEASE=https://releases.example.com/v1
status 0; says "installed, with warnings: see"; file_has /var/log/agentbox-install.log 'Docker does not list the "runsc" runtime'
done_t

t "first boot: settings given in the script reach the service"
usual; a_release
startup RELEASE=https://releases.example.com/v1 AGENTBOX_LISTEN=10.0.0.5:7070 AGENTBOX_ISOLATION=gvisor "AGENTBOX_EXTRA_ARGS=--gpu-idle-suspend 15m"
status 0
file_has /etc/agentbox/agentbox.env "AGENTBOX_LISTEN=10.0.0.5:7070"
file_has /etc/agentbox/agentbox.env "AGENTBOX_ISOLATION=gvisor"
file_has /etc/agentbox/agentbox.env "AGENTBOX_EXTRA_ARGS=--gpu-idle-suspend 15m"
done_t

t "a later boot: nothing is downloaded or changed"
usual; a_release
startup RELEASE=https://releases.example.com/v1
status 0; file_has /etc/agentbox/installed-by-startup "gpus=0"
: >"$M/calls"
startup RELEASE=https://releases.example.com/v1
status 0; not_called "curl"; not_called "systemctl"; not_called "docker"
done_t

t "first boot: a service that did not come up is not called installed, and the next boot tries again"
usual; a_release
: >"$M/service-down"
startup RELEASE=https://releases.example.com/v1
refused; says "its service is not running"; says "journalctl -u agentbox"; absent /etc/agentbox/installed-by-startup
rm -f "$M/service-down"; : >"$M/calls"
startup RELEASE=https://releases.example.com/v1
status 0; called "curl https://releases.example.com/v1/install.sh"; called "systemctl restart agentbox.service"; exists /etc/agentbox/installed-by-startup
done_t

t "first boot: a daemon that does not answer is not called installed either"
usual; a_release
: >"$M/daemon-down"
startup RELEASE=https://releases.example.com/v1
# systemd holds the service up, and that alone is not enough.
refused; says "the installer failed 3 times"; absent /etc/agentbox/installed-by-startup
file_has /var/log/agentbox-install.log "the daemon does not answer (--require-daemon)"
rm -f "$M/daemon-down"
startup RELEASE=https://releases.example.com/v1
status 0; file_line /etc/agentbox/installed-by-startup "gpus=0"
done_t

t "a boot on a machine set up by hand, which has no mark: its settings and its build are kept"
usual; a_release; with_cert
make_agentbox "$M/agentbox9" 0.9.0
install --from "$M/agentbox9" --listen 0.0.0.0:443 --isolation gvisor --tls-cert "$M/box.pem" --tls-key "$M/box.key" --extra-args "--max-sandboxes 8"
status 0; : >"$M/calls"
# The script's own settings and its release's checksums are for a first
# install: none of them is held against what is here.
startup RELEASE=https://releases.example.com/v1 AGENTBOX_LISTEN=127.0.0.1:7070 AGENTBOX_ISOLATION=auto "AGENTBOX_EXTRA_ARGS=--max-sandboxes 2" AGENTBOX_TLS_CERT= AGENTBOX_TLS_KEY= ARCHIVE_SHA256_AMD64="$(sum256 "$M/a.tar.gz")"
status 0; says "agentbox is on this machine already"; says_not "installing from"
file_line /etc/agentbox/agentbox.env "AGENTBOX_LISTEN=0.0.0.0:443"; file_line /etc/agentbox/agentbox.env "AGENTBOX_ISOLATION=gvisor"
file_line /etc/agentbox/agentbox.env "AGENTBOX_EXTRA_ARGS=--max-sandboxes 8"
file_line /etc/agentbox/agentbox.env "AGENTBOX_TLS_CERT=$M/box.pem"; file_line /etc/agentbox/agentbox.env "AGENTBOX_TLS_KEY=$M/box.key"
[ "$("$M/root/usr/local/bin/agentbox" version)" = 0.9.0 ] || fail "the build was replaced by the release's: $("$M/root/usr/local/bin/agentbox" version)"
not_called "curl https://releases.example.com/v1/agentbox-linux-amd64.tar.gz"
file_line /etc/agentbox/installed-by-startup "gpus=0"
# And with the mark there, the next boot does nothing.
: >"$M/calls"
startup RELEASE=https://releases.example.com/v1
status 0; not_called "curl"; not_called "systemctl"
done_t

t "a boot after agentbox was set up by hand and removed by hand: it stays removed"
usual; a_release
install --from "$M/agentbox"
install --uninstall
: >"$M/calls"
startup RELEASE=https://releases.example.com/v1
status 0; not_called "curl"; absent /usr/local/bin/agentbox; not_called "systemctl"
done_t

t "two runs of the first-boot script at once: the second leaves the install to the first"
usual; a_release
mkdir -p "$M/root/run/agentbox-startup.lock"; echo "$$" >"$M/root/run/agentbox-startup.lock/pid"
startup RELEASE=https://releases.example.com/v1
status 0; says "another run of this script is at work (process $$)"; not_called "curl"; absent /usr/local/bin/agentbox
exists /run/agentbox-startup.lock/pid
# On a machine that has agentbox it does not claim to be running the installer.
install --from "$M/agentbox"; : >"$M/calls"
startup RELEASE=https://releases.example.com/v1
status 0; says "another run of this script is at work"; says_not "running the installer"; not_called "curl"; not_called "systemctl"
absent /etc/agentbox/installed-by-startup
done_t

t "a lock left by a run that was killed is taken over"
usual; a_release
gone="$(sh -c 'echo $$')"
mkdir -p "$M/root/run/agentbox-startup.lock"; echo "$gone" >"$M/root/run/agentbox-startup.lock/pid"
startup RELEASE=https://releases.example.com/v1
status 0; exists /usr/local/bin/agentbox; absent /run/agentbox-startup.lock
# One with nothing in it, too.
install --uninstall; rm -f "$M/root/etc/agentbox/installed-by-startup" "$M/root/etc/agentbox/agentbox.env"
mkdir -p "$M/root/run/agentbox-startup.lock"
startup RELEASE=https://releases.example.com/v1
status 0; exists /usr/local/bin/agentbox; absent /run/agentbox-startup.lock
done_t

t "first boot: a log that cannot be written does not stop the install"
usual; a_release
mkdir -p "$M/root/var/log/agentbox-install.log"
startup RELEASE=https://releases.example.com/v1
status 0; exists /usr/local/bin/agentbox; says "installed; the API key is in"; file_line /etc/agentbox/installed-by-startup "gpus=0"
done_t

t "first boot: an installer that fails once is run again"
usual; a_release
{
	printf '%s\n' "if [ ! -f '$M/failed-once' ]; then : >'$M/failed-once'; echo 'mirror out of reach'; exit 100; fi"
	cat "$SCRIPT"
} >"$M/flaky.sh"
serve https://releases.example.com/v1/install.sh "$M/flaky.sh"
startup RELEASE=https://releases.example.com/v1
status 0; ran 1 "sleep 60"; says "trying again in a minute"; exists /usr/local/bin/agentbox; exists /etc/agentbox/installed-by-startup
file_has /var/log/agentbox-install.log "mirror out of reach"
done_t

t "a later boot after agentbox was removed on purpose: it stays removed"
usual; a_release
startup RELEASE=https://releases.example.com/v1
install --uninstall
status 0; file_has /etc/agentbox/installed-by-startup "removed=yes"
: >"$M/calls"
startup RELEASE=https://releases.example.com/v1
status 0; not_called "curl"; absent /usr/local/bin/agentbox
# Even when a GPU has turned up since.
with_gpus 1 550.90.07
startup RELEASE=https://releases.example.com/v1
status 0; not_called "curl"; absent /usr/local/bin/agentbox
done_t

t "a later boot with a GPU that was not there at the install: it is set up, and settings and a build changed since are kept"
with_docker; with_systemd; with_runsc 550.90.07; a_release; with_cert
stub nvidia-ctk 'echo "nvidia-ctk $*" >>"$M/calls"'
startup RELEASE=https://releases.example.com/v1
status 0; file_has /etc/agentbox/installed-by-startup "gpus=0"; not_called "nvproxy"
# Since then: other settings, HTTPS, a newer build, and the release is gone
# from its address.
make_agentbox "$M/agentbox2" 0.2.0
install --listen 10.0.0.5:7070 --extra-args "--max-sandboxes 8" --tls-cert "$M/box.pem" --tls-key "$M/box.key" --from "$M/agentbox2"
rm -f "$M/urls/"*
with_gpus 2 550.90.07
: >"$M/calls"
startup RELEASE=https://releases.example.com/v1 AGENTBOX_TLS_CERT= AGENTBOX_TLS_KEY=
status 0; says "has an NVIDIA GPU now"; called "runsc install -- --overlay2=none --nvproxy=true"
not_called "curl"
[ "$("$M/root/usr/local/bin/agentbox" version)" = 0.2.0 ] || fail "the newer build was replaced: $("$M/root/usr/local/bin/agentbox" version)"
file_has /etc/agentbox/installed-by-startup "gpus=2"
file_has /etc/agentbox/agentbox.env "AGENTBOX_LISTEN=10.0.0.5:7070"; file_has /etc/agentbox/agentbox.env "AGENTBOX_EXTRA_ARGS=--max-sandboxes 8"
file_line /etc/agentbox/agentbox.env "AGENTBOX_TLS_CERT=$M/box.pem"
# And then it is done with.
: >"$M/calls"
startup RELEASE=https://releases.example.com/v1
status 0; not_called "curl"; not_called "runsc"
done_t

t "a GPU that starts answering while the installer runs is not written down as set up"
usual; a_release; with_gpus 0 550.90.07
stub nvidia-ctk 'echo "nvidia-ctk $*" >>"$M/calls"'
echo 550.90.07 >"$M/runsc-drivers"
# An installer at the end of which the driver has come up.
{
	cat "$SCRIPT"
	printf '%s\n' "echo '1 550.90.07' >'$M/gpus'"
} >"$M/late-gpu.sh"
serve https://releases.example.com/v1/install.sh "$M/late-gpu.sh"
startup RELEASE=https://releases.example.com/v1
status 0; not_called "nvproxy=true"; file_line /etc/agentbox/installed-by-startup "gpus=0"
# So the next boot sets it up.
startup RELEASE=https://releases.example.com/v1
status 0; says "has an NVIDIA GPU now"; called "runsc install -- --overlay2=none --nvproxy=true"; file_line /etc/agentbox/installed-by-startup "gpus=1"
done_t

t "first boot: a checksum with a blank before it is still the checksum"
usual; a_release
echo other >"$M/other"
startup RELEASE=https://releases.example.com/v1 "INSTALL_SHA256= $(sum256 "$M/other")"
refused; says "is not the one expected"; absent /usr/local/bin/agentbox
startup RELEASE=https://releases.example.com/v1 "ARCHIVE_SHA256_AMD64=  $(sum256 "$M/other")  agentbox-linux-amd64.tar.gz"
refused; file_has /var/log/agentbox-install.log "checksum mismatch"; absent /usr/local/bin/agentbox
startup RELEASE=https://releases.example.com/v1 "INSTALL_SHA256=	$(sum256 "$SCRIPT")" "ARCHIVE_SHA256_AMD64= $(sum256 "$M/a.tar.gz")"
status 0; exists /usr/local/bin/agentbox
done_t

t "first boot: a checksum that is not one is refused, not passed over"
usual; a_release
startup RELEASE=https://releases.example.com/v1 INSTALL_SHA256=see-the-release-page
refused; says "INSTALL_SHA256 in the startup script is not a SHA-256"; not_called "curl"; absent /usr/local/bin/agentbox
startup RELEASE=https://releases.example.com/v1 INSTALL_SHA256="$(sum256 "$SCRIPT" | cut -c1-40)"
refused; says "INSTALL_SHA256 in the startup script is not a SHA-256"; not_called "curl"
startup RELEASE=https://releases.example.com/v1 INSTALL_SHA256="$(sum256 "$SCRIPT" | cut -c1-63)z"
refused; says "INSTALL_SHA256 in the startup script is not a SHA-256"; not_called "curl"
startup RELEASE=https://releases.example.com/v1 ARCHIVE_SHA256_AMD64=abc123
refused; says "ARCHIVE_SHA256_AMD64 in the startup script is not a SHA-256"; absent /usr/local/bin/agentbox
# The other chip type's is not this machine's to judge.
startup RELEASE=https://releases.example.com/v1 ARCHIVE_SHA256_ARM64=abc123
status 0; exists /usr/local/bin/agentbox
done_t

t "first boot: the archive is the one expected for this machine's chip type"
usual; a_release
echo other >"$M/other"
startup RELEASE=https://releases.example.com/v1 ARCHIVE_SHA256_AMD64="$(sum256 "$M/a.tar.gz")" ARCHIVE_SHA256_ARM64="$(sum256 "$M/other")"
status 0; exists /usr/local/bin/agentbox
not_called "curl https://releases.example.com/v1/agentbox-linux-amd64.tar.gz.sha256"
done_t

t "first boot: an archive that is not the one expected is not installed"
usual; a_release
echo other >"$M/other"
startup RELEASE=https://releases.example.com/v1 ARCHIVE_SHA256_AMD64="$(sum256 "$M/other")" ARCHIVE_SHA256_ARM64="$(sum256 "$M/a.tar.gz")"
refused; says "the installer failed 3 times"; absent /usr/local/bin/agentbox; absent /etc/agentbox/installed-by-startup
file_has /var/log/agentbox-install.log "checksum mismatch"
done_t

t "first boot: on arm64 the arm64 archive's checksum is the one used"
usual
make_agentbox "$M/agentbox"
(cd "$M" && tar -czf a.tar.gz agentbox)
serve https://releases.example.com/v1/agentbox-linux-arm64.tar.gz "$M/a.tar.gz"
serve https://releases.example.com/v1/install.sh "$SCRIPT"
echo other >"$M/other"
STUB_ARCH=aarch64 startup RELEASE=https://releases.example.com/v1 ARCHIVE_SHA256_ARM64="$(sum256 "$M/a.tar.gz")" ARCHIVE_SHA256_AMD64="$(sum256 "$M/other")"
status 0; exists /usr/local/bin/agentbox; called "curl https://releases.example.com/v1/agentbox-linux-arm64.tar.gz"
done_t

t "first boot: a checksum pasted as the whole line of its file"
usual; a_release
startup RELEASE=https://releases.example.com/v1 "INSTALL_SHA256=$(sum256 "$SCRIPT")  install.sh" "ARCHIVE_SHA256_AMD64=$(sum256 "$M/a.tar.gz")  agentbox-linux-amd64.tar.gz"
status 0; exists /usr/local/bin/agentbox
done_t

t "first boot: the installer is the one expected"
usual; a_release
startup RELEASE=https://releases.example.com/v1 INSTALL_SHA256="$(sum256 "$SCRIPT" | tr 'a-f' 'A-F')"
status 0; exists /usr/local/bin/agentbox
done_t

t "first boot: an installer that is not the one expected is not run"
usual; a_release
echo other >"$M/other"
startup RELEASE=https://releases.example.com/v1 INSTALL_SHA256="$(sum256 "$M/other")"
refused; says "is not the one expected"; absent /usr/local/bin/agentbox; not_called "docker"
done_t

t "first boot: no installer at the address"
usual
startup RELEASE=https://releases.example.com/v1
refused; says "could not download https://releases.example.com/v1/install.sh"; absent /usr/local/bin/agentbox
# And nothing is run in its place.
says_not "the installer failed"; says_not "installing from"; not_called "sleep"
done_t

t "first boot: an installer that fails is reported, with where to look"
usual; a_release
printf '%s\n' 'echo "broken on purpose"; exit 7' >"$M/bad.sh"
serve https://releases.example.com/v1/install.sh "$M/bad.sh"
startup RELEASE=https://releases.example.com/v1
refused; says "the installer failed 3 times; see"; file_has /var/log/agentbox-install.log "broken on purpose"
ran 2 "sleep 60"; absent /etc/agentbox/installed-by-startup
done_t

echo
if [ "$FAILED" = 0 ]; then
	echo "install.sh: $COUNT tests passed (run with $SH)"
else
	echo "install.sh: $FAILED of $COUNT tests FAILED (run with $SH)"
	exit 1
fi
