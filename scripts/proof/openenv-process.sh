#!/bin/sh
# Proves the provider of OpenEnv against a daemon of the process isolation
# mode: the daemon runs inside a container of the environment's own image,
# with the default rights of Docker, and every environment is a sandbox of
# that daemon, a folder and a Linux user of that container, with a range of
# ports of its own. That is the shape the mode is for: reinforcement
# learning in a container rented from a cloud, which can make no container
# of its own.
#
# The daemon takes the search paths of the image from its own environment
# (PATH by default, PYTHONPATH by --pass-env) and gives them to every
# sandbox, so the provider is given none of them.
#
# It checks what a trainer sees: several environments start at the same
# time, each on a port of its own sandbox's range; reset and steps answer;
# the daemon is killed and started again in the middle of the work, and the
# environments still step. It gives the time to start one and the steps
# each second.
#
#   BOXFORK=/fix/boxfork SRC=/fix/src IMAGE=openenv-echo-env:arm64 \
#     sh openenv-process.sh
#
# BOXFORK is the daemon built for the chip of the machine, and SRC a checkout
# of this repository; both are paths of the machine docker runs on. CLIENT
# is an image with python3 and the openenv package, in which the provider of
# this checkout runs: the image of the environment by default, which has
# both. COUNT is the number of environments at the same time,
# 8 by default, and EPISODES the episodes of each. NAME begins the names of
# the two containers this makes, and RUNTIME, where it is set, is the
# --runtime of both.
#
# Needs docker. Exits 1 if a check failed.
set -u
BOXFORK="${BOXFORK:?give the path of the boxfork daemon for linux as BOXFORK}"
SRC="${SRC:?give the path of a checkout of boxfork as SRC}"
IMAGE="${IMAGE:-openenv-echo-env:arm64}"
CLIENT="${CLIENT:-$IMAGE}"
COUNT="${COUNT:-8}"
EPISODES="${EPISODES:-3}"
NAME="${NAME:-openenv-process}"
PORT="${PORT:-7290}"
RUNTIME="${RUNTIME:-}"
SHARED="$(mktemp -d)"
chmod 777 "$SHARED"
FAILS=0
pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS + 1)); }
check() { what="$1"; shift; if "$@" >/dev/null 2>&1; then pass "$what"; else bad "$what"; fi; }
same() { if [ "$2" = "$3" ]; then pass "$1"; else bad "$1: got [$2], want [$3]"; fi; }
runtime() { if [ -n "$RUNTIME" ]; then echo "--runtime $RUNTIME"; fi; }
gone() { docker rm -f "$NAME-client" "$NAME-daemon" >/dev/null 2>&1; rm -rf "$SHARED"; }
trap gone EXIT HUP INT TERM
# until_true <tenths of a second> <command...>
until_true() { n="$1"; shift; k=0; while [ "$k" -lt "$n" ]; do "$@" >/dev/null 2>&1 && return 0; sleep 0.1; k=$((k + 1)); done; return 1; }
# serve starts the daemon in the container and writes its pid, so that the
# kill below is of the daemon and of nothing else.
serve() {
	docker exec -d "$NAME-daemon" sh -c "echo \$\$ >/daemon.pid; exec /boxfork serve --isolation process --listen 127.0.0.1:$PORT --data-dir /data --block-metadata off --pass-env PYTHONPATH >>/daemon.log 2>&1"
	until_true 600 docker exec "$NAME-daemon" sh -c "test -f /data/api-key && /boxfork info >/dev/null"
}
value() { sed -n "s/^$1=//p" "$SHARED/out" | head -n 1; }

echo "== start"
# shellcheck disable=SC2046
docker run -d --init $(runtime) --pids-limit 4096 --name "$NAME-daemon" \
	-v "$BOXFORK:/boxfork:ro" -e BOXFORK_URL="http://127.0.0.1:$PORT" -e BOXFORK_DATA_DIR=/data \
	"$IMAGE" sleep infinity >/dev/null
caps="$(docker exec "$NAME-daemon" sed -n 's/^CapEff:[[:space:]]*//p' /proc/self/status)"
check "the container of the environment has no CAP_SYS_ADMIN (capabilities $caps)" [ "$((0x$caps >> 21 & 1))" = 0 ]
if serve; then pass "the daemon came up in the process isolation mode, in the container of the environment"; else
	bad "the daemon did not come up: $(docker exec "$NAME-daemon" tail -n 5 /daemon.log)"
	exit 1
fi
KEY="$(docker exec "$NAME-daemon" cat /data/api-key)"

echo "== 1. $COUNT environments at the same time, and a restart of the daemon in the middle"
# shellcheck disable=SC2046
docker run -d $(runtime) --pids-limit 4096 --name "$NAME-client" --network "container:$NAME-daemon" \
	-v "$SRC:/w:ro" -v "$SHARED:/shared" -e SHARED=/shared \
	-e BOXFORK_URL="http://127.0.0.1:$PORT" -e BOXFORK_API_KEY="$KEY" \
	-e PYTHONPATH=/w/integrations/openenv/src:/w/sdk/python/src \
	"$CLIENT" python3 -u /w/scripts/proof/openenv_process.py "$COUNT" "$EPISODES" >/dev/null
client_runs() { [ "$(docker inspect -f '{{.State.Running}}' "$NAME-client" 2>/dev/null)" = true ]; }
until [ -f "$SHARED/restart-now" ] || ! client_runs; do sleep 0.2; done
if [ -f "$SHARED/restart-now" ]; then
	docker exec "$NAME-daemon" sh -c 'kill -9 "$(cat /daemon.pid)"'
	check "the daemon was killed in the middle of the work" until_true 300 docker exec "$NAME-daemon" sh -c '! kill -0 "$(cat /daemon.pid)" 2>/dev/null'
	if serve; then pass "and came up again on the same data directory"; else bad "the daemon did not come up again"; fi
	touch "$SHARED/restarted"
fi
docker wait "$NAME-client" >"$SHARED/status"
docker logs "$NAME-client" >"$SHARED/out" 2>"$SHARED/err"
same "the environments ran to their end" "$(cat "$SHARED/status")" "0"
if [ "$(cat "$SHARED/status")" != 0 ]; then sed 's/^/      /' "$SHARED/err" | tail -n 20; fi
same "$COUNT environments started" "$(value environments)" "$COUNT"
same "each on a range of ports of its own sandbox" "$(value ranges_of_their_own)" "$COUNT"
check "their episodes stepped before the restart ($(value steps_before) steps)" [ "$(value steps_before)" -gt 0 ]
same "and every one stepped as much after it" "$(value steps_after)" "$(value steps_before)"
echo "      the time to start one: median $(value start_seconds_median) s, at most $(value start_seconds_max) s; all of them $(value start_seconds_all) s"
echo "      steps each second, all environments together: $(value steps_each_second)"
echo "      after the restart: $(value same_client_after) went on with their client, $(value new_client_after) needed a new client on the same address"
echo "      the daemon was back $(value restart_seconds) s after the environments asked for the restart"
same "no sandbox is left" "$(docker exec -e BOXFORK_API_KEY="$KEY" "$NAME-daemon" /boxfork ls | tail -n +2 | wc -l | tr -d ' ')" "0"

echo "== done, $FAILS failed"
[ "$FAILS" = 0 ] || exit 1
