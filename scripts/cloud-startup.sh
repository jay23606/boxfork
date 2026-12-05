#!/bin/sh
# Installs agentbox on a new cloud machine at its first boot.
#
# Paste this into the field the cloud gives for a script to run at boot:
#   AWS EC2                 "User data"      (Advanced details, when launching)
#   Google Compute Engine   "Startup script" (Automation, when creating)
# Any other cloud that runs a first-boot script as root works the same way.
#
# Before pasting, set RELEASE below to the https address of the folder that
# holds a release: install.sh and the agentbox-linux-*.tar.gz archives with
# their .sha256 files, as "make dist" writes them. "make dist RELEASE=<that
# address>" writes it into the copy of this script in dist/.
#
# What it did is written to /var/log/agentbox-install.log on the machine.
set -eu

RELEASE="${RELEASE:-https://REPLACE-WITH-YOUR-RELEASE-ADDRESS}"

# The SHA-256 of that release's install.sh and of its two archives (each is
# in the .sha256 file beside it). With these set, a file that is not the one
# expected is refused, so whoever can write to the release address still
# cannot change what gets installed. Left empty, the files are trusted as far
# as the https address is. "make dist" fills them in, in the copy of this
# script it puts in dist/.
INSTALL_SHA256="${INSTALL_SHA256:-}"
ARCHIVE_SHA256_AMD64="${ARCHIVE_SHA256_AMD64:-}"
ARCHIVE_SHA256_ARM64="${ARCHIVE_SHA256_ARM64:-}"

# Settings of the service; see "install.sh --help" for all of them.
#
# The API listens on the machine itself only, which is the safe start: reach
# it through an SSH tunnel. To serve it to other machines, change the address
# and read the guide for the cloud first; it then needs the firewall opened.
# HTTPS cannot be set here: it needs a certificate on the machine, which a
# new machine does not have. Turn it on afterwards, with "install.sh
# --tls-cert ... --tls-key ..." (docs/install.md).
#
# These are for the first install only. Where agentbox is on the machine
# already, the settings its service has are the ones kept.
export AGENTBOX_LISTEN="${AGENTBOX_LISTEN:-127.0.0.1:7070}"
export AGENTBOX_ISOLATION="${AGENTBOX_ISOLATION:-auto}"
export AGENTBOX_EXTRA_ARGS="${AGENTBOX_EXTRA_ARGS:-}"

ROOT="${AGENTBOX_INSTALL_ROOT:-}" # empty, except in this script's tests
LOG="$ROOT/var/log/agentbox-install.log"
# Written when an install has finished and the service runs; holds how many
# GPUs the machine had when that install began.
MARK="$ROOT/etc/agentbox/installed-by-startup"
ENV_FILE="$ROOT/etc/agentbox/agentbox.env"
BIN="$ROOT/usr/local/bin/agentbox"
# The installer that set this machine up, kept for running it again.
KEPT="$ROOT/etc/agentbox/install.sh"
LOCK="$ROOT/run/agentbox-startup.lock"

# A log that cannot be written is gone without: it must not be what stops
# the install.
mkdir -p "$(dirname "$LOG")" 2>/dev/null || true
note() { printf '%s agentbox: %s\n' "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" "$*" | tee -a "$LOG" >&2 || true; }
stop() {
	note "$*"
	exit 1
}

# How many NVIDIA GPUs answer right now.
gpus_now() {
	if command -v nvidia-smi >/dev/null 2>&1 && out="$(nvidia-smi --query-gpu=driver_version --format=csv,noheader 2>/dev/null)" && [ -n "$out" ]; then
		printf '%s\n' "$out" | grep -c .
	else
		echo 0
	fi
}

# Whether agentbox is on this machine already, with settings of its own:
# from a first boot that did not finish, from an install made by hand, or
# from the install this script finished earlier.
existing=no
if [ -f "$ENV_FILE" ] && [ -x "$BIN" ]; then
	existing=yes
fi

# Some clouds run the script at every boot. Once an install has finished
# there is nothing left to do: the service starts on its own. An install
# that did not finish has left no mark, and is done again.
why=""
if [ -f "$MARK" ]; then
	# Removed on purpose with "install.sh --uninstall": it stays removed.
	if grep -q '^removed=yes$' "$MARK"; then
		exit 0
	fi
	# One thing can still be missing: the GPU. A driver that finishes
	# installing after the first boot was not there for the installer to
	# set up, and sandboxes would get no GPU until it is run again.
	had="$(sed -n 's/^gpus=//p' "$MARK" | head -n 1)"
	if [ "${had:-0}" != 0 ] || [ "$(gpus_now)" = 0 ]; then
		exit 0
	fi
	why="this machine has an NVIDIA GPU now and had none when agentbox was installed; running the installer again to set it up"
elif [ "$existing" = yes ]; then
	why="agentbox is on this machine already, without the mark of a finished first-boot install; running the installer again, with the settings and the build that are here"
fi

# One run at a time. The lock is in a folder that is emptied at every boot,
# and one left by a run that was killed is taken over.
mkdir -p "$ROOT/run" 2>/dev/null || true
if ! mkdir "$LOCK" 2>/dev/null; then
	other="$(cat "$LOCK/pid" 2>/dev/null || true)"
	if [ -n "$other" ] && kill -0 "$other" 2>/dev/null; then
		note "another run of this script is at work (process $other); leaving the install to it"
		exit 0
	fi
	rm -rf "$LOCK"
	mkdir "$LOCK" 2>/dev/null || stop "could not take the lock $LOCK; nothing was installed"
fi
echo "$$" >"$LOCK/pid"
# Said only by the run that does it.
[ -z "$why" ] || note "$why"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK" "$LOCK"' EXIT

if [ "$existing" = yes ]; then
	# The service keeps the settings it has, which may have been changed
	# since they were written, and the build it has, which may be a newer
	# one than this script's release: the installer is given none of its
	# own, and the binary that is here to install.
	unset AGENTBOX_LISTEN AGENTBOX_ISOLATION AGENTBOX_EXTRA_ARGS AGENTBOX_TLS_CERT AGENTBOX_TLS_KEY AGENTBOX_NO_TLS AGENTBOX_SHA256
	AGENTBOX_FROM="$BIN"
	export AGENTBOX_FROM
fi

# trim <text>: a checksum as it may have been pasted, with blanks before it
# or as the whole line of its .sha256 file, the file's name after it.
trim() { printf '%s' "$1" | tr 'A-F' 'a-f' | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]].*$//'; }
# A checksum that was given and is not one must not pass for none given:
# the file would then be trusted as far as the release address is.
must_be_sum() {
	[ -n "$2" ] || return 0
	case "$2" in
	*[!0-9a-f]*) stop "$1 in the startup script is not a SHA-256 (64 hex characters); nothing was installed" ;;
	esac
	[ "${#2}" -eq 64 ] || stop "$1 in the startup script is not a SHA-256 (64 hex characters); nothing was installed"
}

if [ "$existing" = yes ] && [ -f "$KEPT" ]; then
	# Nothing is downloaded: the release may have moved or gone since.
	installer="$KEPT"
else
	RELEASE="${RELEASE%/}"
	case "$RELEASE" in
	*REPLACE-WITH-YOUR-RELEASE-ADDRESS*) stop "RELEASE was not set in the startup script, so nothing was installed" ;;
	https://*) ;;
	*) stop "RELEASE must be an https address, and is $RELEASE; nothing was installed" ;;
	esac
	INSTALL_SHA256="$(trim "$INSTALL_SHA256")"
	must_be_sum INSTALL_SHA256 "$INSTALL_SHA256"

	# The network can come up after the script starts: both tools try again.
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL --retry 10 --retry-delay 3 --retry-connrefused -o "$WORK/install.sh" "$RELEASE/install.sh" || stop "could not download $RELEASE/install.sh"
	elif command -v wget >/dev/null 2>&1; then
		wget -q --tries=10 --waitretry=3 -O "$WORK/install.sh" "$RELEASE/install.sh" || stop "could not download $RELEASE/install.sh"
	else
		stop "neither curl nor wget is on this machine; nothing was installed"
	fi
	if [ -n "$INSTALL_SHA256" ]; then
		if command -v sha256sum >/dev/null 2>&1; then
			got="$(sha256sum "$WORK/install.sh" | cut -d' ' -f1)"
		else
			got="$(shasum -a 256 "$WORK/install.sh" | cut -d' ' -f1)"
		fi
		[ "$got" = "$INSTALL_SHA256" ] || stop "install.sh from $RELEASE is not the one expected (SHA-256 $got); nothing was installed"
	fi
	installer="$WORK/install.sh"
fi

if [ "$existing" != yes ]; then
	# The archive the installer downloads is checked by the installer,
	# against the checksum given here for this machine's chip type.
	case "$(uname -m)" in
	x86_64 | amd64) archive_sum="$(trim "$ARCHIVE_SHA256_AMD64")"; must_be_sum ARCHIVE_SHA256_AMD64 "$archive_sum" ;;
	aarch64 | arm64) archive_sum="$(trim "$ARCHIVE_SHA256_ARM64")"; must_be_sum ARCHIVE_SHA256_ARM64 "$archive_sum" ;;
	*) archive_sum="" ;;
	esac
	if [ -n "$archive_sum" ]; then
		AGENTBOX_SHA256="$archive_sum"
		export AGENTBOX_SHA256
	fi
	AGENTBOX_RELEASE_URL="$RELEASE"
	export AGENTBOX_RELEASE_URL
fi

# The installer warns, and does not fail, when the service does not come up.
# Here that is not an install to call done, so it is asked to fail.
gpus_seen=0
run_installer() {
	# Counted before the installer looks: a driver that starts answering
	# while it runs was not there for it to set up, and is not written down
	# as if it had been.
	gpus_seen="$(gpus_now)"
	rc=0
	AGENTBOX_REQUIRE_DAEMON=yes sh "$installer" >"$WORK/installer.out" 2>&1 || rc=$?
	cat "$WORK/installer.out" >>"$LOG" 2>/dev/null || true
	return "$rc"
}

# Other things install packages right after a first boot too, and a mirror
# can be briefly out of reach. Some clouds run this script only once, so it
# does not give up at the first failure.
if [ "$existing" = yes ]; then
	note "running the installer over the agentbox that is here"
else
	note "installing from $RELEASE"
fi
tries=1
until run_installer; do
	[ "$tries" -lt 3 ] || stop "the installer failed $tries times; see $LOG"
	tries=$((tries + 1))
	note "the installer failed; trying again in a minute (see $LOG)"
	sleep 60
done

# A service that systemd does not hold up is not an install to call done
# either: no mark is left, so a cloud that runs this script at every boot
# tries again.
if [ -d "$ROOT/run/systemd/system" ] && command -v systemctl >/dev/null 2>&1; then
	systemctl is-active --quiet agentbox.service || stop "agentbox was installed but its service is not running; see \"journalctl -u agentbox\" and $LOG"
fi

mkdir -p "$(dirname "$MARK")"
printf 'gpus=%s\n' "$gpus_seen" >"$MARK"
if [ "$installer" != "$KEPT" ]; then
	# Kept so that a later boot can run it again without the release.
	{ cp "$installer" "$KEPT.new" && chmod 755 "$KEPT.new" && mv -f "$KEPT.new" "$KEPT"; } || note "could not keep a copy of the installer in $KEPT"
fi
if grep -q '^WARNING: ' "$WORK/installer.out" 2>/dev/null; then
	note "installed, with warnings: see $LOG. The API key is in /var/lib/agentbox/api-key"
else
	note "installed; the API key is in /var/lib/agentbox/api-key"
fi
