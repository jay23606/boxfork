#!/bin/sh
# Proves the recipes of "boxfork run" on a real engine: each recipe installs
# its program in a sandbox, the program then prints its version, and the
# image holds git and the certificates of the authorities, which an agent
# needs.
#
# No key of a model is needed: a version needs no login.
#
#   URL=http://127.0.0.1:7070 KEY=abx_... sh recipes.sh
#
# This script reaches a package registry, so it fails when that registry is
# down or slow. It is thus a check of its own, and not one of the checks
# that a pull request must pass. scripts/proof/run.sh proves the command
# itself with a stand-in for an agent, and needs no registry.
# TIMEOUT is the lifetime of each sandbox, 15m by default.
# Needs the boxfork command. Exits 1 if a check failed.
set -u
URL="${URL:-http://127.0.0.1:7070}"
KEY="${KEY:?give the API key as KEY}"
TIMEOUT="${TIMEOUT:-15m}"
BOXFORK="${BOXFORK:-boxfork}"
T="$(mktemp -d)"
FAILS=0
pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS + 1)); }
has() { case "$2" in *"$3"*) pass "$1" ;; *) bad "$1: [$2] does not hold [$3]" ;; esac; }
same() { if [ "$2" = "$3" ]; then pass "$1"; else bad "$1: got [$2], want [$3]"; fi; }

export BOXFORK_URL="$URL" BOXFORK_API_KEY="$KEY"
bx() { "$BOXFORK" "$@"; }
ids() { bx ls --json | sed -n 's/^  *"id": "\(sbx_[^"]*\)",*$/\1/p'; }

echo "== start"
same "no sandbox is there at the start" "$(ids | wc -l | tr -d ' ')" "0"

# The recipes reach the package registry by its name. This check comes
# first, so that a machine on which a sandbox cannot resolve a name says so
# with the facts, and not as an error of a package manager.
echo "== a name resolves in a sandbox"
probe="$(bx create --image ubuntu:24.04 --timeout "$TIMEOUT")"
looked="$(bx exec "$probe" -- getent hosts registry.npmjs.org 2>&1)"
case "$looked" in
*[0-9a-f][.:][0-9a-f]*" registry.npmjs.org"*) pass "a sandbox resolves the name of the package registry" ;;
*)
	bad "a sandbox does not resolve the name of the package registry: [$looked]"
	echo "      the name servers of the sandbox:"
	bx exec "$probe" -- cat /etc/resolv.conf 2>&1 | sed 's/^/        /'
	echo "      a connection by address, with no name (TCP 1.1.1.1:53):"
	bx exec "$probe" -- bash -c 'if exec 3<>/dev/tcp/1.1.1.1/53; then echo "        open"; else echo "        not open"; fi' 2>&1 | tail -n 1
	echo "      the name servers of the machine:"
	sed 's/^/        /' /etc/resolv.conf 2>&1 | grep -v '^        #'
	if [ -r /run/systemd/resolve/resolv.conf ]; then
		echo "      the name servers that systemd-resolved forwards to:"
		grep -v '^#' /run/systemd/resolve/resolv.conf | sed 's/^/        /'
	fi
	echo "      what the daemon said about names:"
	journalctl -u boxfork --no-pager 2>/dev/null | grep -i 'name server\|names \|resolve\|dns' | tail -n 5 | cut -c1-300 | sed 's/^/        /'
	;;
esac
bx kill "$probe" >/dev/null 2>&1

# recipe <name> <what the version holds>
recipe() {
	name="$1"
	echo "== the recipe $name"
	start=$(($(date +%s)))
	out="$(printf '' | bx run --no-copy --timeout "$TIMEOUT" "$name" -- --version 2>"$T/err-$name")"
	status=$?
	took=$(($(date +%s) - start))
	same "the run of $name ends well" "$status" "0"
	if [ "$status" != 0 ]; then
		echo "      the error output was:"
		sed 's/^/      /' "$T/err-$name"
	fi
	has "the setup of $name ran" "$(cat "$T/err-$name")" "setting"
	echo "      $name --version said: $(printf '%s' "$out" | tr '\n' ' ')"
	echo "      the first run of $name took ${took} s, with the install"
	case "$out" in
	*[0-9].[0-9]*) pass "$name printed a version" ;;
	*) bad "$name printed no version: [$out]" ;;
	esac
	id="$(ids | head -n 1)"
	if [ -z "$id" ]; then
		bad "the run of $name kept no sandbox to look in"
		return
	fi
	git="$(bx exec "$id" 'git --version' 2>&1)"
	has "the image of $name holds git" "$git" "git version"
	certs="$(bx exec "$id" 'ls /etc/ssl/certs/ca-certificates.crt' 2>&1)"
	has "the image of $name holds the certificates of the authorities" "$certs" "ca-certificates.crt"
	where="$(bx exec "$id" "command -v $name" 2>&1)"
	echo "      $name is installed at: $where"
	bx kill "$id" >/dev/null
	# The snapshot of the setup stays for the next run; this script removes
	# it, so that a later run of the script proves the install again.
	for snap in $(bx snapshots --json | awk -v n="$name" '
		/^  \{/ { s = "" }
		/"id":/ && s == "" { gsub(/[",]/, ""); s = $2 }
		$0 ~ "\"boxfork.run.recipe\": \"" n "\"" { print s }
	'); do
		bx rmsnapshot "$snap" >/dev/null
	done
}

recipe claude
recipe codex

echo "== nothing is left"
same "no sandbox is left" "$(ids | wc -l | tr -d ' ')" "0"
same "no cache of a recipe is left" "$(bx snapshots --json | grep -c '"boxfork.run.recipe"')" "0"

echo "== done, $FAILS failed"
[ "$FAILS" -eq 0 ] || exit 1
