#!/bin/sh
# Installs agentbox on a Linux machine: the binary, gVisor, and a service
# that starts on boot. Safe to run again; a second run upgrades in place.
#
#   sudo sh install.sh --from ./agentbox-linux-amd64.tar.gz
#
# Run with --help for the options.
set -eu
# Files this script writes are for every user to read (package keyrings are
# read by apt's own user), whatever root's umask is here.
umask 022

# Where releases are downloaded from when --from is not given. Each release
# holds agentbox-linux-amd64.tar.gz and agentbox-linux-arm64.tar.gz, each
# with a .sha256 file beside it.
RELEASE_URL="${AGENTBOX_RELEASE_URL:-}"

FROM="${AGENTBOX_FROM:-}"
SHA256="${AGENTBOX_SHA256:-}"
# These three are settings of the service. Left unset on a second run, each
# keeps the value the service already has.
LISTEN="${AGENTBOX_LISTEN-}"
ISOLATION="${AGENTBOX_ISOLATION-}"
EXTRA_ARGS="${AGENTBOX_EXTRA_ARGS-}"
EXTRA_ARGS_SET="${AGENTBOX_EXTRA_ARGS+yes}"
# The certificate and key the API is served with over HTTPS; both or neither.
TLS_CERT="${AGENTBOX_TLS_CERT-}"
TLS_KEY="${AGENTBOX_TLS_KEY-}"
# Empty, the two say nothing: a script that passes them along unfilled must
# not turn HTTPS off by doing so. Only --no-tls does that.
TLS_SET=""
[ -z "$TLS_CERT$TLS_KEY" ] || TLS_SET=yes
NO_TLS="${AGENTBOX_NO_TLS:-no}"
ENGINE_ONLY="${AGENTBOX_ENGINE_ONLY:-no}"
REQUIRE_DAEMON="${AGENTBOX_REQUIRE_DAEMON:-no}"
INSTALL_DOCKER="${AGENTBOX_INSTALL_DOCKER:-yes}"
INSTALL_GVISOR="${AGENTBOX_INSTALL_GVISOR:-yes}"
INSTALL_NVIDIA_TOOLKIT="${AGENTBOX_INSTALL_NVIDIA_TOOLKIT:-yes}"
SERVICE="${AGENTBOX_SERVICE:-yes}"
SELF_TEST="${AGENTBOX_SELF_TEST:-yes}"
UNINSTALL=no

# ROOT is put in front of every path this script writes. It is empty for a
# real install; the script's tests point it at a scratch folder.
ROOT="${AGENTBOX_INSTALL_ROOT:-}"
BIN_DIR="$ROOT/usr/local/bin"
ETC_DIR="$ROOT/etc/agentbox"
UNIT_DIR="$ROOT/etc/systemd/system"
KEYRING_DIR="$ROOT/usr/share/keyrings"
APT_DIR="$ROOT/etc/apt/sources.list.d"
YUM_DIR="$ROOT/etc/yum.repos.d"
DATA_DIR="/var/lib/agentbox"
# Where earlier runs of this script put programs, which "sudo" on some
# systems leaves off the PATH.
PATH="$BIN_DIR:$PATH"

WARNINGS=""

say() { printf '%s\n' "$*"; }
step() { printf '\n==> %s\n' "$*"; }
warn() {
	printf 'WARNING: %s\n' "$*" >&2
	WARNINGS="${WARNINGS}  - $*
"
}
die() {
	printf 'install.sh: %s\n' "$*" >&2
	exit 1
}
have() { command -v "$1" >/dev/null 2>&1; }

usage() {
	cat <<'EOF'
Installs agentbox on this Linux machine.

  sudo sh install.sh [options]

Options:
  --from <file or URL>     the agentbox release archive (.tar.gz) or binary to
                           install; needed until a release address is set
  --sha256 <hex>           the expected SHA-256 of that file; a downloaded file
                           is refused without a checksum
  --listen <host:port>     address the API listens on (default 127.0.0.1:7070,
                           this machine only)
  --isolation <mode>       auto (gVisor if it works), gvisor (required) or
                           container (shared kernel, trusted code only)
  --tls-cert <file>        serve the API over HTTPS with this certificate
  --tls-key <file>         (PEM, with its chain) and this private key; give
                           both, as full paths
  --no-tls                 go back to plain HTTP on a machine set up for HTTPS
  --extra-args "<flags>"   more flags for "agentbox serve", such as
                           "--max-sandboxes 50"; replaces the ones given before
  --no-docker              do not install Docker if it is missing
  --no-gvisor              do not install gVisor
  --no-nvidia-toolkit      do not install the NVIDIA Container Toolkit
  --no-service             install the binary only; no service
  --no-self-test           do not start a test sandbox at the end
  --require-daemon         fail, where this only warns, when the service does
                           not answer at the end
  --engine-only            set up Docker, gVisor and the GPU tools and stop:
                           no agentbox binary, no service. For a machine that
                           runs the daemon as a container
  --uninstall              remove the service and the binary; keeps the data
                           in /var/lib/agentbox, Docker and gVisor
  -h, --help               show this

Run again, it upgrades in place: sandboxes keep running, and the service
keeps the settings (--listen, --isolation, --tls-cert and --tls-key,
--extra-args) it was not given anew.

Every option can also be given as an environment variable, which is how a
cloud startup script passes them: AGENTBOX_FROM, AGENTBOX_SHA256,
AGENTBOX_LISTEN, AGENTBOX_ISOLATION, AGENTBOX_TLS_CERT, AGENTBOX_TLS_KEY,
AGENTBOX_EXTRA_ARGS, and AGENTBOX_INSTALL_DOCKER, AGENTBOX_INSTALL_GVISOR,
AGENTBOX_INSTALL_NVIDIA_TOOLKIT, AGENTBOX_SERVICE, AGENTBOX_SELF_TEST set to
"no", AGENTBOX_ENGINE_ONLY, AGENTBOX_NO_TLS, AGENTBOX_REQUIRE_DAEMON set to
"yes". An empty AGENTBOX_TLS_CERT or AGENTBOX_TLS_KEY is the same as none.
EOF
}

need_value() {
	[ "$#" -ge 2 ] || die "$1 needs a value"
}

while [ "$#" -gt 0 ]; do
	case "$1" in
	--from) need_value "$@"; FROM="$2"; shift 2 ;;
	--from=*) FROM="${1#*=}"; shift ;;
	--sha256) need_value "$@"; SHA256="$2"; shift 2 ;;
	--sha256=*) SHA256="${1#*=}"; shift ;;
	--listen) need_value "$@"; LISTEN="$2"; shift 2 ;;
	--listen=*) LISTEN="${1#*=}"; shift ;;
	--isolation) need_value "$@"; ISOLATION="$2"; shift 2 ;;
	--isolation=*) ISOLATION="${1#*=}"; shift ;;
	--extra-args) need_value "$@"; EXTRA_ARGS="$2"; EXTRA_ARGS_SET=yes; shift 2 ;;
	--extra-args=*) EXTRA_ARGS="${1#*=}"; EXTRA_ARGS_SET=yes; shift ;;
	--tls-cert) need_value "$@"; TLS_CERT="$2"; TLS_SET=yes; NO_TLS=no; shift 2 ;;
	--tls-cert=*) TLS_CERT="${1#*=}"; TLS_SET=yes; NO_TLS=no; shift ;;
	--tls-key) need_value "$@"; TLS_KEY="$2"; TLS_SET=yes; NO_TLS=no; shift 2 ;;
	--tls-key=*) TLS_KEY="${1#*=}"; TLS_SET=yes; NO_TLS=no; shift ;;
	--no-tls) NO_TLS=yes; shift ;;
	--engine-only) ENGINE_ONLY=yes; shift ;;
	--no-docker) INSTALL_DOCKER=no; shift ;;
	--no-gvisor) INSTALL_GVISOR=no; shift ;;
	--no-nvidia-toolkit) INSTALL_NVIDIA_TOOLKIT=no; shift ;;
	--no-service) SERVICE=no; shift ;;
	--no-self-test) SELF_TEST=no; shift ;;
	--require-daemon) REQUIRE_DAEMON=yes; shift ;;
	--uninstall) UNINSTALL=yes; shift ;;
	-h | --help) usage; exit 0 ;;
	*) die "unknown option $1 (see --help)" ;;
	esac
done

# A switch given through the environment is yes or no. Anything else, such
# as "true", would otherwise be read as one of the two without a word.
for sw in "AGENTBOX_ENGINE_ONLY=$ENGINE_ONLY" "AGENTBOX_INSTALL_DOCKER=$INSTALL_DOCKER" "AGENTBOX_INSTALL_GVISOR=$INSTALL_GVISOR" \
	"AGENTBOX_INSTALL_NVIDIA_TOOLKIT=$INSTALL_NVIDIA_TOOLKIT" "AGENTBOX_SERVICE=$SERVICE" "AGENTBOX_SELF_TEST=$SELF_TEST" \
	"AGENTBOX_NO_TLS=$NO_TLS" "AGENTBOX_REQUIRE_DAEMON=$REQUIRE_DAEMON"; do
	case "${sw#*=}" in
	yes | no) ;;
	*) die "${sw%%=*} must be yes or no, not \"${sw#*=}\"" ;;
	esac
done
if [ "$NO_TLS" = yes ]; then
	TLS_CERT=""
	TLS_KEY=""
	TLS_SET=yes
fi

# ---------------------------------------------------------------- the machine

[ "$(uname -s)" = "Linux" ] || die "agentbox runs sandboxes on Linux; this machine is $(uname -s). On a Mac, build from source and use a local container engine."
if [ -z "$ROOT" ] && [ "$(id -u)" != "0" ]; then
	die "run this as root, for example: sudo sh install.sh"
fi
case "$(uname -m)" in
x86_64 | amd64) ARCH=amd64; GVISOR_ARCH=x86_64 ;;
aarch64 | arm64) ARCH=arm64; GVISOR_ARCH=aarch64 ;;
*) die "unsupported chip type $(uname -m); agentbox is built for x86_64 and arm64" ;;
esac

systemd_running() { [ -d "$ROOT/run/systemd/system" ] && have systemctl; }

# ------------------------------------------------------------------ uninstall

if [ "$UNINSTALL" = yes ]; then
	step "Removing agentbox"
	if systemd_running; then
		systemctl disable --now agentbox.service >/dev/null 2>&1 || true
	fi
	rm -f "$UNIT_DIR/agentbox.service" "$BIN_DIR/agentbox"
	# A cloud that runs its startup script at every boot would otherwise
	# install agentbox again at the next one. The mark is left whether or
	# not that script has left one before: a first boot that did not finish
	# leaves none, and the machine may have been set up by hand since.
	mkdir -p "$ETC_DIR"
	echo "removed=yes" >"$ETC_DIR/installed-by-startup"
	if systemd_running; then
		systemctl daemon-reload || true
	fi
	say "Removed the service and the binary."
	say "Kept: sandboxes that are running, the data in $DATA_DIR (the API key and the"
	say "record of sandboxes), the settings in $ETC_DIR, Docker and gVisor."
	exit 0
fi

# ------------------------------------------------------------------- settings

# The settings file is read the way systemd reads it: blanks before a name
# and around its "=" do not count, the last line for a name is the one in
# force, and a value may be in quotes, which are not part of it.
#
# A line that ends in a backslash goes on in the next one. This script
# rewrites the file line by line and would cut such a setting in two.
if [ -f "$ETC_DIR/agentbox.env" ] && grep -q '^[[:space:]]*AGENTBOX_[A-Z_]*[[:space:]]*=.*\\$' "$ETC_DIR/agentbox.env"; then
	die "a setting in /etc/agentbox/agentbox.env goes on in the next line (it ends in a backslash), which this installer cannot rewrite safely. Put it on one line and run this again. Nothing was changed."
fi
# What the service was set to by an earlier run, for the settings that were
# not given this time.
setting() {
	[ -f "$ETC_DIR/agentbox.env" ] || return 0
	sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*//p" "$ETC_DIR/agentbox.env" | sed -n '$p' |
		sed -e 's/[[:space:]]*$//' -e 's/^"\([^"]*\)"$/\1/' -e "s/^'\([^']*\)'\$/\1/"
}
[ -n "$LISTEN" ] || LISTEN="$(setting AGENTBOX_LISTEN)"
[ -n "$LISTEN" ] || LISTEN=127.0.0.1:7070
[ -n "$ISOLATION" ] || ISOLATION="$(setting AGENTBOX_ISOLATION)"
[ -n "$ISOLATION" ] || ISOLATION=auto
[ -n "$EXTRA_ARGS_SET" ] || EXTRA_ARGS="$(setting AGENTBOX_EXTRA_ARGS)"
if [ -z "$TLS_SET" ]; then
	TLS_CERT="$(setting AGENTBOX_TLS_CERT)"
	TLS_KEY="$(setting AGENTBOX_TLS_KEY)"
fi

case "$ISOLATION" in
auto | gvisor | container) ;;
*) die "--isolation must be auto, gvisor or container, not \"$ISOLATION\"" ;;
esac
case "$LISTEN" in
*:*) ;;
*) die "--listen must be host:port, such as 127.0.0.1:7070, not \"$LISTEN\"" ;;
esac
# These values are written into a file that systemd reads line by line, and
# systemd takes a backslash out of what it reads.
case "$LISTEN$ISOLATION$EXTRA_ARGS$TLS_CERT$TLS_KEY" in
*'
'*) die "options cannot contain a line break" ;;
*\\*) die "options cannot contain a backslash: systemd, which reads the service's settings, would take it out. (Settings kept from /etc/agentbox/agentbox.env count too.)" ;;
esac
# HTTPS is a setting of its own. Among the extra flags it would be lost the
# next time other extra flags were given, and the API would be back on plain
# HTTP at the same address without anyone having asked for that.
case " $EXTRA_ARGS" in
*" --tls-"* | *" -tls-"*) die "give the certificate with --tls-cert and --tls-key, not inside --extra-args (the service's saved settings count too: pass --extra-args again without them)" ;;
esac
if [ -n "$TLS_CERT$TLS_KEY" ]; then
	{ [ -n "$TLS_CERT" ] && [ -n "$TLS_KEY" ]; } || die "--tls-cert and --tls-key go together: give both, or --no-tls for plain HTTP"
	for f in "$TLS_CERT" "$TLS_KEY"; do
		case "$f" in
		/*) ;;
		*) die "give $f as a full path: the service does not start in the folder you are in" ;;
		esac
		[ -f "$f" ] || die "$f is not a file; the service would not start without it"
	done
fi
https() { [ -n "$TLS_CERT" ]; }

# ------------------------------------------------------------------- download

# fetch <url> <file>
fetch() {
	if have curl; then
		curl -fsSL --retry 3 -o "$2" "$1"
	elif have wget; then
		wget -q --tries=3 -O "$2" "$1"
	else
		die "neither curl nor wget is installed; install one and run this again"
	fi
}

# sha_of <256|512> <file>
sha_of() {
	if have "sha${1}sum"; then
		"sha${1}sum" "$2" | cut -d' ' -f1
	elif have shasum; then
		shasum -a "$1" "$2" | cut -d' ' -f1
	else
		die "neither sha${1}sum nor shasum is installed, so the download cannot be checked"
	fi
}

# is_hex <length> <text>: whether the text is a checksum of that length. One
# that is not could never match, and must not be taken for "nothing to check".
is_hex() {
	[ "${#2}" -eq "$1" ] || return 1
	case "$2" in
	*[!0-9a-fA-F]*) return 1 ;;
	esac
}

lower() { printf '%s' "$1" | tr 'A-F' 'a-f'; }

WORK="$(mktemp -d)"
cleanup() { rm -rf "$WORK"; }
trap cleanup EXIT

# -------------------------------------------------------------------- Docker

docker_ready() { have docker && docker info >/dev/null 2>&1; }

# This script changes Docker's settings and then asks systemd to have Docker
# read them, and the agentbox service is started after Docker's. Both need
# Docker to be a systemd service of that name. A Docker from snap, or another
# engine answering to the docker command, is not.
need_docker_unit() {
	systemd_running || return 0
	systemctl cat docker.service >/dev/null 2>&1 || die "Docker on this machine is not run by a systemd service named docker.service (it may be a snap package, or another engine standing in for Docker). Nothing was changed. Install Docker Engine from https://docs.docker.com/engine/install/ and run this again."
}

install_docker() {
	step "Docker"
	if docker_ready; then
		need_docker_unit
		say "Docker is running: $(docker version --format '{{.Server.Version}}' 2>/dev/null || echo 'version unknown')"
		return
	fi
	if have docker && half_installed_docker; then
		[ "$INSTALL_DOCKER" = yes ] || die "Docker's command is on this machine but its service is not, and --no-docker was given. Finish installing Docker Engine and run this again."
		say "Docker's command is on this machine but its service is not: an install that was cut short. Finishing it with Docker's own script from https://get.docker.com"
		run_docker_script
	elif have docker; then
		need_docker_unit
		if systemd_running; then
			say "Docker is installed but not running; starting it."
			systemctl enable --now docker >/dev/null 2>&1 || true
		fi
		docker_ready && return
		die "Docker is installed but \"docker info\" fails. Start Docker, check \"docker info\" as root, and run this again."
	fi
	if ! have docker; then
		[ "$INSTALL_DOCKER" = yes ] || die "Docker is not installed and --no-docker was given. Install Docker and run this again."
		say "Docker is not installed. Installing it with Docker's own script from https://get.docker.com"
		run_docker_script
	fi
	need_docker_unit
	if systemd_running; then
		systemctl enable --now docker
	fi
	docker_ready || die "Docker was installed but \"docker info\" still fails. Check \"systemctl status docker\"."
	say "Docker is running: $(docker version --format '{{.Server.Version}}' 2>/dev/null || echo 'version unknown')"
}

# Docker's command without Docker's engine: what an install leaves when
# something stops it between its packages, the command's being the first.
# Not a snap, not another engine under that name, not Docker Desktop, and
# not an engine that is here and run some other way than by systemd: those
# are whole, and are refused further down, not installed over.
half_installed_docker() {
	systemd_running || return 1
	! have dockerd || return 1
	! systemctl cat docker.service >/dev/null 2>&1 || return 1
	[ ! -e "$ROOT/opt/docker-desktop" ] || return 1
	case "$(command -v docker)" in
	/snap/* | /var/lib/snapd/*) return 1 ;;
	esac
	case "$(docker --version 2>/dev/null)" in
	*podman* | *Podman*) return 1 ;;
	"Docker version "*) return 0 ;;
	esac
	return 1
}

# Docker's script installs packages. Right after a machine's first boot
# other things do too, and only one can at a time: it is given three goes.
run_docker_script() {
	fetch https://get.docker.com "$WORK/get-docker.sh"
	i=1
	until sh "$WORK/get-docker.sh"; do
		[ "$i" -lt 3 ] || die "Docker's install script failed $i times; see its messages above. Nothing of agentbox was installed."
		i=$((i + 1))
		say "Docker's install script failed; trying again shortly."
		sleep 20
	done
}

# Runtimes are part of what Docker reads again on a reload, so containers
# that are running are not disturbed.
reload_docker() {
	if systemd_running; then
		if ! systemctl reload docker 2>/dev/null; then
			# A restart stops every container, sandboxes included. That is
			# only done where there is none to stop, and Docker not saying
			# which run is not Docker saying that none does.
			if ! running="$(docker ps -q 2>/dev/null)" || [ -n "$running" ]; then
				die "Docker did not take a reload of its settings, and restarting it would stop the containers that are running (or it would not say whether any are). When that is acceptable, run \"systemctl restart docker\" and then this installer again."
			fi
			systemctl restart docker
		fi
	elif have pkill; then
		pkill -HUP -x dockerd || true
	else
		warn "Docker could not be told to read its settings again here (no systemd, no pkill): restart Docker yourself for the change to count."
	fi
	# Give Docker a moment to take the change in.
	i=0
	while [ "$i" -lt 20 ]; do
		docker_ready && return 0
		i=$((i + 1))
		sleep 1
	done
	return 0
}

# Package lists are fetched by other things too right after a machine's
# first boot, and only one fetch runs at a time: try again for a while.
apt_update() {
	i=0
	until apt-get update -qq; do
		i=$((i + 1))
		[ "$i" -lt 20 ] || die "\"apt-get update\" keeps failing; see its message above. Nothing more was installed."
		say "The package lists are busy or unreachable; trying again shortly."
		sleep 6
	done
}
# Likewise the package database: wait for whoever holds it.
apt_install() { apt-get -o DPkg::Lock::Timeout=300 install -y -qq "$@"; }

# ------------------------------------------------------------------- NVIDIA

GPU_COUNT=0
GPU_DRIVER=""
# Set when gVisor was meant to be set up here: the daemon is then expected
# to say that sandboxes run under it.
GVISOR_WANTED=no
GVISOR_MISSING=no

detect_gpus() {
	if have nvidia-smi; then
		if out="$(nvidia-smi --query-gpu=driver_version --format=csv,noheader 2>/dev/null)" && [ -n "$out" ]; then
			GPU_COUNT="$(printf '%s\n' "$out" | grep -c .)"
			GPU_DRIVER="$(printf '%s\n' "$out" | head -n 1 | tr -d ' ')"
			return
		fi
		warn "nvidia-smi is installed but does not answer, and the daemon does not start until it does. Check the NVIDIA driver with \"nvidia-smi\"."
		return
	fi
	if have lspci && lspci 2>/dev/null | grep -qi 'nvidia'; then
		warn "this machine has an NVIDIA device but no NVIDIA driver (nvidia-smi is missing), so no GPU will be offered. Install the driver, or start from a machine image that includes it, and run this again."
	fi
}

install_nvidia_toolkit() {
	[ "$GPU_COUNT" -gt 0 ] || return 0
	step "NVIDIA Container Toolkit"
	if have nvidia-ctk || have nvidia-container-runtime; then
		say "The NVIDIA Container Toolkit is installed."
	else
		if [ "$INSTALL_NVIDIA_TOOLKIT" != yes ]; then
			warn "the NVIDIA Container Toolkit is not installed and --no-nvidia-toolkit was given: GPU sandboxes will fail to start until it is installed."
			return 0
		fi
		say "Installing the NVIDIA Container Toolkit from NVIDIA's package repository."
		if have apt-get; then
			export DEBIAN_FRONTEND=noninteractive
			apt_update
			apt_install --no-install-recommends ca-certificates curl gnupg2
			fetch https://nvidia.github.io/libnvidia-container/gpgkey "$WORK/nvidia.gpg"
			mkdir -p "$KEYRING_DIR" "$APT_DIR"
			gpg --batch --yes --dearmor -o "$KEYRING_DIR/nvidia-container-toolkit-keyring.gpg" "$WORK/nvidia.gpg"
			fetch https://nvidia.github.io/libnvidia-container/stable/deb/nvidia-container-toolkit.list "$WORK/nvidia.list"
			sed 's#deb https://#deb [signed-by=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg] https://#g' "$WORK/nvidia.list" >"$APT_DIR/nvidia-container-toolkit.list"
			apt_update
			apt_install nvidia-container-toolkit
		elif have dnf || have yum; then
			mkdir -p "$YUM_DIR"
			fetch https://nvidia.github.io/libnvidia-container/stable/rpm/nvidia-container-toolkit.repo "$YUM_DIR/nvidia-container-toolkit.repo"
			if have dnf; then dnf install -y nvidia-container-toolkit; else yum install -y nvidia-container-toolkit; fi
		else
			warn "this system has neither apt nor dnf, so the NVIDIA Container Toolkit was not installed: GPU sandboxes will fail to start until it is. See https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html"
			return 0
		fi
	fi
	if have nvidia-ctk; then
		# Adds the "nvidia" runtime to Docker's settings; running it again
		# changes nothing.
		nvidia-ctk runtime configure --runtime=docker >/dev/null
		reload_docker
	else
		warn "the NVIDIA Container Toolkit's \"nvidia-ctk\" is not on this machine, so Docker was not told about the NVIDIA runtime here. If Docker does not have it already, GPU sandboxes will fail to start: see \"docker info\"."
	fi
}

# ------------------------------------------------------------------- gVisor

kernel_at_least() {
	want_major="$1"
	want_minor="$2"
	rel="$(uname -r)"
	major="${rel%%.*}"
	rest="${rel#*.}"
	minor="${rest%%[!0-9]*}"
	case "$major$minor" in
	'' | *[!0-9]*) return 0 ;; # unreadable: do not block on it
	esac
	[ "$major" -gt "$want_major" ] || { [ "$major" -eq "$want_major" ] && [ "$minor" -ge "$want_minor" ]; }
}

install_gvisor() {
	step "gVisor"
	if [ "$ISOLATION" = container ]; then
		say "Skipped: --isolation container was chosen. Sandboxes will share this machine's kernel; run only code you trust."
		return 0
	fi
	if ! have runsc; then
		if [ "$INSTALL_GVISOR" != yes ]; then
			if [ "$ISOLATION" = gvisor ]; then
				die "gVisor is not installed, --no-gvisor was given, and --isolation gvisor requires it."
			fi
			warn "gVisor is not installed and --no-gvisor was given: sandboxes will share this machine's kernel. Run only code you trust."
			return 0
		fi
		if ! kernel_at_least 5 6; then
			warn "gVisor needs Linux 5.6 or newer and this kernel is $(uname -r); it may not work here."
		fi
		if have apt-get; then
			say "Installing gVisor from its apt repository."
			export DEBIAN_FRONTEND=noninteractive
			apt_update
			apt_install apt-transport-https ca-certificates curl gnupg
			fetch https://gvisor.dev/archive.key "$WORK/gvisor.key"
			mkdir -p "$KEYRING_DIR" "$APT_DIR"
			gpg --batch --yes --dearmor -o "$KEYRING_DIR/gvisor-archive-keyring.gpg" "$WORK/gvisor.key"
			echo "deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/gvisor-archive-keyring.gpg] https://storage.googleapis.com/gvisor/releases release main" >"$APT_DIR/gvisor.list"
			apt_update
			apt_install runsc
		else
			say "Installing gVisor from its latest release archive."
			url="https://storage.googleapis.com/gvisor/releases/release/latest/$GVISOR_ARCH"
			fetch "$url/gvisor.tar.bz2" "$WORK/gvisor.tar.bz2"
			fetch "$url/gvisor.tar.bz2.sha512" "$WORK/gvisor.tar.bz2.sha512"
			want="$(cut -d' ' -f1 "$WORK/gvisor.tar.bz2.sha512" | head -n 1)"
			is_hex 128 "$want" || die "the checksum published for the gVisor download is not a SHA-512; nothing was installed from it"
			[ "$(sha_of 512 "$WORK/gvisor.tar.bz2")" = "$(lower "$want")" ] || die "the gVisor download did not match its checksum; nothing was installed from it"
			have bzip2 || die "the gVisor download is a .tar.bz2 and this machine has no bzip2 to unpack it; install bzip2 (for example \"dnf install bzip2\") and run this again"
			# Unpacked aside first and then copied in. The copies are new
			# files made by root under this script's umask: whoever the
			# archive names as an owner, and whatever modes it carries (a
			# set-user-ID bit, write access for all), do not reach the folder
			# Docker runs programs from, and the folder itself is not touched.
			mkdir -p "$WORK/gvisor" "$BIN_DIR"
			tar -xjf "$WORK/gvisor.tar.bz2" -C "$WORK/gvisor" --no-same-owner --no-same-permissions
			{ [ -f "$WORK/gvisor/runsc" ] && [ ! -L "$WORK/gvisor/runsc" ]; } || die "the gVisor download holds no \"runsc\" program; nothing was installed from it"
			cp -R "$WORK/gvisor/." "$BIN_DIR/"
		fi
		have runsc || die "gVisor was installed but \"runsc\" is not on the PATH"
	fi
	say "gVisor is installed: $(runsc --version 2>/dev/null | head -n 1)"
	GVISOR_WANTED=yes

	# Docker is told about the runtime here, also when gVisor was already
	# installed, because the settings below matter:
	#   --overlay2=none  a sandbox's file changes are written where Docker
	#                    keeps them, which snapshot, fork and suspend rely on.
	#                    gVisor's default keeps them inside the sandbox, where
	#                    a snapshot would miss them.
	#   --nvproxy        lets a sandbox use an NVIDIA GPU. Only on a machine
	#                    that has one.
	set -- --overlay2=none
	if [ "$GPU_COUNT" -gt 0 ]; then
		set -- "$@" --nvproxy=true
		check_gpu_driver
	fi
	runsc install -- "$@"
	reload_docker
	if docker info 2>/dev/null | grep -q 'runsc'; then
		say "Docker now has the \"runsc\" runtime, with: $*"
	else
		GVISOR_MISSING=yes
		warn "gVisor was set up but Docker does not list the \"runsc\" runtime. Until it does, sandboxes share this machine's kernel (or, with --isolation gvisor, do not start). Check \"docker info\" and /etc/docker/daemon.json, then run this again."
	fi
}

# Says so when gVisor does not know this machine's NVIDIA driver: a GPU
# sandbox would then fail to start under gVisor.
check_gpu_driver() {
	supported="$(runsc nvproxy list-supported-drivers 2>/dev/null || true)"
	[ -n "$supported" ] || return 0
	if printf '%s\n' "$supported" | tr ' ' '\n' | tr ',' '\n' | grep -qxF "$GPU_DRIVER"; then
		say "NVIDIA driver $GPU_DRIVER is one this gVisor supports."
		return 0
	fi
	warn "NVIDIA driver $GPU_DRIVER is not one this gVisor supports, so GPU sandboxes will fail to start under gVisor. Supported: $(printf '%s' "$supported" | tr '\n' ' '). Install one of those drivers; or, for code you trust, run with --isolation container."
}

# ------------------------------------------------------------------ agentbox

install_binary() {
	step "agentbox"
	src="$FROM"
	if [ -z "$src" ]; then
		[ -n "$RELEASE_URL" ] || die "say where to take agentbox from: --from <file or URL> (a release archive or the binary). No release address is set in this script yet."
		RELEASE_URL="${RELEASE_URL%/}"
		src="$RELEASE_URL/agentbox-linux-$ARCH.tar.gz"
		if [ -z "$SHA256" ]; then
			# The checksum comes from the same place as the file, so it is
			# only worth anything over a connection that cannot be altered.
			case "$RELEASE_URL" in
			https://*) ;;
			*) die "the release address $RELEASE_URL is not https; over plain HTTP anyone on the way could swap both the file and its checksum. Use https, or give --sha256 yourself" ;;
			esac
			fetch "$src.sha256" "$WORK/release.sha256"
			SHA256="$(cut -d' ' -f1 "$WORK/release.sha256" | head -n 1)"
			[ -n "$SHA256" ] || die "the checksum file $src.sha256 is empty; nothing was installed"
		fi
	fi
	case "$src" in
	http://* | https://*)
		[ -n "$SHA256" ] || die "a downloaded file is only installed with a checksum: add --sha256 <hex> for $src"
		say "Downloading $src"
		fetch "$src" "$WORK/download"
		file="$WORK/download"
		;;
	*)
		[ -f "$src" ] || die "$src is not a file"
		file="$src"
		;;
	esac
	if [ -n "$SHA256" ]; then
		is_hex 64 "$SHA256" || die "checksum mismatch for $src: \"$SHA256\" is not a SHA-256 (64 hex characters). Nothing was installed."
		got="$(sha_of 256 "$file")"
		[ "$got" = "$(lower "$SHA256")" ] || die "checksum mismatch for $src: expected $SHA256, got $got. Nothing was installed."
		say "Checksum matches."
	fi
	# An archive holds the binary under the name "agentbox"; anything else is
	# taken to be the binary itself.
	if tar -tzf "$file" >/dev/null 2>&1; then
		mkdir -p "$WORK/unpacked"
		tar -xzf "$file" -C "$WORK/unpacked"
		[ -f "$WORK/unpacked/agentbox" ] || die "$src is an archive without an \"agentbox\" file in it"
		file="$WORK/unpacked/agentbox"
	fi
	mkdir -p "$BIN_DIR"
	# Written beside the old one and moved over it, so a daemon that is
	# running keeps a whole binary. The name is this run's own: two runs at
	# once do not write into each other's file.
	new="$BIN_DIR/agentbox.new.$$"
	cp "$file" "$new"
	chmod 755 "$new"
	if ! version="$("$new" version 2>/dev/null)"; then
		rm -f "$new"
		die "$src does not run on this machine (it must be the Linux $ARCH build)"
	fi
	mv -f "$new" "$BIN_DIR/agentbox"
	say "Installed $BIN_DIR/agentbox, version $version"
}

# The command that runs the daemon with the settings chosen, for where no
# service does it.
serve_command() {
	printf 'agentbox serve --listen %s --isolation %s --data-dir %s' "$LISTEN" "$ISOLATION" "$DATA_DIR"
	if https; then printf ' --tls-cert %s --tls-key %s' "$TLS_CERT" "$TLS_KEY"; fi
	if [ -n "$EXTRA_ARGS" ]; then printf ' %s' "$EXTRA_ARGS"; fi
}

# Whether a service runs the daemon when this script is done.
SERVICE_RUNS=no

install_service() {
	step "Service"
	mkdir -p "$ETC_DIR" "$UNIT_DIR"
	# The settings live in a file of their own so that an upgrade keeps them
	# and a person can change them: edit, then "systemctl restart agentbox".
	# Lines a person added to it are kept; the installer's own are rewritten.
	touch "$ETC_DIR/agentbox.env"
	# Every line systemd would read as one of the installer's settings goes,
	# wherever a person put it: the value in force was read above, from the
	# last of them, and is written once.
	grep -v -e '^#agentbox# ' -e '^[[:space:]]*AGENTBOX_LISTEN[[:space:]]*=' -e '^[[:space:]]*AGENTBOX_ISOLATION[[:space:]]*=' \
		-e '^[[:space:]]*AGENTBOX_TLS_CERT[[:space:]]*=' -e '^[[:space:]]*AGENTBOX_TLS_KEY[[:space:]]*=' -e '^[[:space:]]*AGENTBOX_EXTRA_ARGS[[:space:]]*=' \
		-e '^# Settings for the agentbox service\.' -e '^# Sandboxes keep running across a restart\.' -e '^# More flags for "agentbox serve"' \
		"$ETC_DIR/agentbox.env" >"$WORK/kept.env" || true
	{
		cat <<EOF
#agentbox# Settings for the agentbox service. After a change: systemctl restart agentbox
#agentbox# Sandboxes keep running across a restart. The installer rewrites the lines
#agentbox# below when it is given new values, and keeps any other line in this file.
#agentbox# A line further down that sets one of these five again is taken as the
#agentbox# value in force and folded into its line here at the next install.
AGENTBOX_LISTEN=$LISTEN
AGENTBOX_ISOLATION=$ISOLATION
#agentbox# The certificate and key the API is served with over HTTPS; empty for plain HTTP.
AGENTBOX_TLS_CERT=$TLS_CERT
AGENTBOX_TLS_KEY=$TLS_KEY
#agentbox# More flags for "agentbox serve", as on a command line. See: agentbox serve --help
AGENTBOX_EXTRA_ARGS=$EXTRA_ARGS
EOF
		cat "$WORK/kept.env"
	} >"$ETC_DIR/agentbox.env.new"
	chmod 644 "$ETC_DIR/agentbox.env.new"
	mv -f "$ETC_DIR/agentbox.env.new" "$ETC_DIR/agentbox.env"
	cat >"$UNIT_DIR/agentbox.service" <<'EOF'
[Unit]
Description=agentbox: isolated CPU and GPU sandboxes for AI agents
After=docker.service network-online.target
Wants=docker.service network-online.target

[Service]
EnvironmentFile=/etc/agentbox/agentbox.env
# The two certificate flags are always passed; empty values mean plain HTTP.
ExecStart=/usr/local/bin/agentbox serve --listen ${AGENTBOX_LISTEN} --isolation ${AGENTBOX_ISOLATION} --data-dir /var/lib/agentbox --tls-cert ${AGENTBOX_TLS_CERT} --tls-key ${AGENTBOX_TLS_KEY} $AGENTBOX_EXTRA_ARGS
# Docker being stopped does not stop this service: it carries on and finds
# Docker again when Docker is back. Where Docker is not up yet, it leaves
# and is started again until Docker is.
Restart=on-failure
RestartSec=2
# Sandboxes are containers that Docker runs, not children of this service:
# stopping or restarting it leaves them running, and the daemon picks them
# up again when it starts.

[Install]
WantedBy=multi-user.target
EOF
	chmod 644 "$UNIT_DIR/agentbox.service"
	if ! systemd_running; then
		warn "systemd is not running here, so the service was written but not started. Start the daemon yourself: $(serve_command)"
		return 0
	fi
	systemctl daemon-reload
	systemctl enable agentbox.service >/dev/null 2>&1
	# restart, not start: on an upgrade the new binary has to take over.
	systemctl restart agentbox.service
	SERVICE_RUNS=yes
	say "The agentbox service is enabled and started."
}

port_of() { printf '%s' "${1##*:}"; }

# The address a program on this machine reaches the daemon at.
local_url() {
	host="${LISTEN%:*}"
	case "$host" in
	'' | 0.0.0.0 | '[::]' | '::') host=127.0.0.1 ;;
	esac
	scheme=http
	if https; then scheme=https; fi
	printf '%s://%s:%s' "$scheme" "$host" "$(port_of "$LISTEN")"
}

# cli runs the installed agentbox against the daemon on this machine. The
# key is passed, because the CLI reads the key file by itself only for an
# address that is plainly this machine's. Over HTTPS the daemon's certificate
# is for its public name, not the local address, so the CLI is told to
# accept exactly the certificate the service was given and no other.
cli() {
	key="$(cat "$ROOT$DATA_DIR/api-key" 2>/dev/null || true)"
	if https; then
		AGENTBOX_URL="$(local_url)" AGENTBOX_API_KEY="$key" AGENTBOX_PIN_CERT="$TLS_CERT" "$BIN_DIR/agentbox" "$@"
	else
		AGENTBOX_URL="$(local_url)" AGENTBOX_API_KEY="$key" "$BIN_DIR/agentbox" "$@"
	fi
}

wait_for_daemon() {
	i=0
	while [ "$i" -lt 60 ]; do
		if cli info >"$WORK/info" 2>"$WORK/info.err"; then
			return 0
		fi
		i=$((i + 1))
		sleep 1
	done
	return 1
}

self_test() {
	step "Test sandbox"
	if ! id="$(cli create --timeout 2m 2>"$WORK/test.err")"; then
		warn "a test sandbox could not be created: $(tr '\n' ' ' <"$WORK/test.err")"
		return 0
	fi
	out="$(cli exec "$id" 'echo sandbox-ok' 2>&1 || true)"
	cli kill "$id" >/dev/null 2>&1 || true
	case "$out" in
	*sandbox-ok*) say "A sandbox was created, ran a command and was removed." ;;
	*) warn "a test sandbox was created but its command did not answer as expected: $out" ;;
	esac
}

summary() {
	step "Done"
	if [ -s "$WORK/info" ]; then
		cat "$WORK/info"
		say ""
	fi
	if [ "$SERVICE_RUNS" != yes ]; then
		# Nothing runs the daemon here, so nothing is served yet: say how
		# to start it, and no more than that.
		say "No service runs the daemon on this machine. Start it yourself:"
		say ""
		say "    $(serve_command)"
		say ""
		say "The API key is written to $DATA_DIR/api-key when the daemon first starts."
		if [ "$SERVICE" = yes ]; then
			say "Settings for the service, once systemd runs it: /etc/agentbox/agentbox.env"
		fi
		closing_warnings
		return 0
	fi
	if https; then
		say "API address:                  https://<the name the certificate is for>:$(port_of "$LISTEN")"
	else
		say "API address on this machine:  $(local_url)"
	fi
	say "API key (root can read it):   $DATA_DIR/api-key"
	say "Settings:                     /etc/agentbox/agentbox.env"
	say "Logs:                         journalctl -u agentbox"
	say ""
	if https; then
		say "The API is served over HTTPS, with $TLS_CERT. From your own computer:"
		say ""
		say "    export AGENTBOX_URL=https://<the name the certificate is for>:$(port_of "$LISTEN")"
		say "    export AGENTBOX_API_KEY=<the key from $DATA_DIR/api-key>"
		say "    agentbox info"
		say ""
		say "After the certificate is renewed, restart the service to load the new one"
		say "(systemctl restart agentbox); sandboxes keep running across a restart."
	else case "${LISTEN%:*}" in
	127.0.0.1 | localhost | '[::1]')
		say "The API listens on this machine only. To use it from your own computer, open"
		say "a tunnel and point the SDK or CLI at it:"
		say ""
		say "    ssh -N -L $(port_of "$LISTEN"):127.0.0.1:$(port_of "$LISTEN") <user>@<this machine>"
		say "    export AGENTBOX_URL=http://127.0.0.1:$(port_of "$LISTEN")"
		say "    export AGENTBOX_API_KEY=<the key from $DATA_DIR/api-key>"
		;;
	*)
		say "The API listens on $LISTEN over plain HTTP: the key and everything sent travel"
		say "unencrypted. Reach it only over a private network or a tunnel, and keep the"
		say "port closed to the internet in the firewall."
		;;
	esac fi
	closing_warnings
}

closing_warnings() {
	if [ -n "$WARNINGS" ]; then
		say ""
		say "Warnings from this run:"
		printf '%s' "$WARNINGS"
	fi
}

# ------------------------------------------------------------------- the run

install_docker
detect_gpus
if [ "$GPU_COUNT" -gt 0 ]; then
	say ""
	say "Found $GPU_COUNT NVIDIA GPU(s), driver $GPU_DRIVER."
fi
install_nvidia_toolkit
install_gvisor
if [ "$ENGINE_ONLY" = yes ]; then
	step "Done"
	if [ "$GVISOR_MISSING" = yes ]; then
		say "Docker is set up; gVisor is not in use yet (see the warning below). Nothing of"
		say "agentbox was installed (--engine-only)."
	else
		say "Docker and gVisor are set up. Nothing of agentbox was installed (--engine-only):"
		say "run the daemon yourself, for example as a container (see docs/install.md)."
	fi
	closing_warnings
	exit 0
fi
install_binary
ANSWERED=yes
if [ "$SERVICE" = yes ]; then
	install_service
	if systemd_running; then
		if wait_for_daemon; then
			if https; then say "The daemon answers over HTTPS with the certificate it was given."; fi
			# gVisor was set up and "auto" lets the daemon go on without it:
			# that must not pass without a word.
			if [ "$GVISOR_WANTED" = yes ] && ! grep -q '^isolation[: ] *gvisor' "$WORK/info" 2>/dev/null; then
				warn "gVisor was set up on this machine, but the daemon says sandboxes do not run under it: they share this machine's kernel. Run only code you trust until this is put right. The daemon's log says why: journalctl -u agentbox"
			fi
			if grep -q '^sandboxes kept from the cloud metadata service  *no$' "$WORK/info" 2>/dev/null; then
				warn "sandboxes on this machine can reach the cloud's metadata service (169.254.169.254), which hands out the machine's credentials where it has any. The daemon's log says why it could not block that: journalctl -u agentbox"
			fi
			if [ "$SELF_TEST" = yes ]; then self_test; fi
		else
			ANSWERED=no
			warn "the daemon did not answer within a minute: $(tr '\n' ' ' <"$WORK/info.err" 2>/dev/null). See: journalctl -u agentbox"
		fi
	fi
fi
summary
# For a caller that must know, such as a script run at a machine's first
# boot: a service that does not answer is not an install to call done.
if [ "$ANSWERED" = no ] && [ "$REQUIRE_DAEMON" = yes ]; then
	die "the service was installed but the daemon does not answer (--require-daemon)"
fi
