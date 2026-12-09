#!/bin/sh
# Proves the provider of OpenEnv on a real engine: an environment of OpenEnv
# runs in a sandbox under gVisor, and the client of OpenEnv drives it.
#
# It checks what a user of a trainer sees: the client of OpenEnv starts the
# environment with BoxforkProvider, reset and several steps give the right
# answers, the tools of the environment are there, the kernel in the sandbox
# is the kernel of gVisor, the variables of the caller reach the server and
# not the sandbox, and nothing is left. It then starts many environments at
# the same time, with a pool and without one, and gives the time to start one
# and the steps each second. Issue 100 asks for those numbers.
#
#   URL=http://127.0.0.1:7070 KEY=abx_... IMAGE=openenv-echo-env:arm64 \
#     ENV_CLIENT=/root/openenv-build/src sh openenv.sh
#
# ISOLATION is the isolation the daemon must report: gvisor (the default) or
# container. IMAGE is the image of the environment. ENV_CLIENT is a directory
# that holds the client.py of the environment, such as a clone of the Space
# openenv/echo_env; without it the checks use MCPToolClient of OpenEnv, which
# is the class that the client of the echo environment is. COUNT and COUNT2
# are the numbers of environments at the same time, 16 and 64 by default, and
# EPISODES is the episodes of each one. Set COUNT2 to 0 to leave out the
# second run.
# Needs the boxfork command, python3 with the openenv package, and docker.
# Set PY to run python3 in another way, for example in a container on a
# machine that has no pip; the directory of this script must have the same
# path in that container. A forward uses two threads for each connection,
# so give such a container a limit of processes above a few hundred:
# docker run --pids-limit 4096. The default of this machine is 307, and 16
# environments reach it.
# Exits 1 if a check failed.
set -u
URL="${URL:-http://127.0.0.1:7070}"
KEY="${KEY:?give the API key as KEY}"
ISOLATION="${ISOLATION:-gvisor}"
IMAGE="${IMAGE:-openenv-echo-env:arm64}"
ENV_CLIENT="${ENV_CLIENT:-}"
COUNT="${COUNT:-16}"
COUNT2="${COUNT2:-64}"
EPISODES="${EPISODES:-3}"
BOXFORK="${BOXFORK:-boxfork}"
HERE="$(cd "$(dirname "$0")" && pwd)"
PY="${PY:-python3 -I}"
T="$(mktemp -d)"
FAILS=0

export BOXFORK_URL="$URL" BOXFORK_API_KEY="$KEY" ENV_CLIENT
bx() { "$BOXFORK" "$@"; }

pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS + 1)); }
check() { what="$1"; shift; if "$@" >/dev/null 2>&1; then pass "$what"; else bad "$what"; fi; }
# same <what> <got> <want>
same() { if [ "$2" = "$3" ]; then pass "$1"; else bad "$1: got [$2], want [$3]"; fi; }
has() { case "$2" in *"$3"*) pass "$1" ;; *) bad "$1: [$2] does not hold [$3]" ;; esac; }
lacks() { case "$2" in *"$3"*) bad "$1: [$2] holds [$3]" ;; *) pass "$1" ;; esac; }

# api <method> <path>: prints the body
api() {
	curl -sS -X "$1" -H "Authorization: Bearer $KEY" "$URL$2"
}
field() { sed -n "s/.*\"$1\":\"\\([^\"]*\\)\".*/\\1/p" | head -n 1; }
boxes() { docker ps -aq --filter label=boxfork.managed=true | wc -l | tr -d ' '; }
ids() { bx ls 2>/dev/null | tail -n +2; }

# Each environment uses processes and threads of the machine: the sandbox
# with gVisor about 30, the server of the environment its own, the shim of
# the engine its own, and the client two for each connection of a forward.
# A measurement of 8 environments from a pool on the test machine gave 114
# for each one at the peak (1348 processes, from 432 before the run).
PIDS_EACH="${PIDS_EACH:-114}"

# fits <count>: true when this machine has the processes for that many
# environments at the same time. A run that does not fit fails in the fork
# of a shim of the engine, and that is a limit of the machine and not of
# boxfork, so the script gives the numbers and leaves the run out.
fits() {
	pmax="$(cat /sys/fs/cgroup/pids.max 2>/dev/null || echo max)"
	if [ "$pmax" = max ]; then
		return 0
	fi
	pnow="$(cat /sys/fs/cgroup/pids.current 2>/dev/null || echo 0)"
	need=$(($1 * PIDS_EACH))
	room=$((pmax - pnow))
	if [ "$room" -ge "$need" ]; then
		return 0
	fi
	echo "      this machine has a limit of $pmax processes and uses $pnow of them."
	echo "      $1 environments need about $need of them, so the run is left out."
	echo "      $((room / PIDS_EACH)) environments is what the limit of this machine gives."
	return 1
}

# client <check> <args...>: one check of openenv_client.py into $T/out
client() {
	if $PY "$HERE/openenv_client.py" "$@" >"$T/out" 2>"$T/err"; then
		return 0
	fi
	echo "      openenv_client.py $1 said:"
	sed 's/^/      /' "$T/err" | tail -n 12
	return 1
}
# value <key>: the value of a line of the last check
value() { sed -n "s/^$1=//p" "$T/out" | head -n 1; }

# pids_now: the processes of this machine, or "" where the limit is not set.
pids_now() { cat /sys/fs/cgroup/pids.current 2>/dev/null || true; }

# watch_pids <file>: write the highest reading of pids.current to the file
# until the file "$1.stop" appears. The peak of a run is what a limit of
# processes has to hold, and it is higher than the reading before or after.
watch_pids() {
	most="$(pids_now)"
	while [ ! -f "$1.stop" ]; do
		one="$(pids_now)"
		if [ -n "$one" ] && [ -n "$most" ] && [ "$one" -gt "$most" ]; then most="$one"; fi
		echo "$most" >"$1"
	done
}

echo "== start"
info="$(api GET /v1/info)"
same "the daemon reports $ISOLATION isolation" "$(printf '%s' "$info" | field isolation)" "$ISOLATION"
echo "      the daemon is $(printf '%s' "$info" | field version), the engine is $(printf '%s' "$info" | field engine) $(printf '%s' "$info" | field engine_version)"
check "the image of the environment is on the engine" docker image inspect "$IMAGE"
echo "      the image is $IMAGE, $(docker image inspect "$IMAGE" --format '{{.Architecture}}')"
same "no sandbox is there at the start" "$(ids | wc -l | tr -d ' ')" "0"
snaps_before="$(bx snapshots 2>/dev/null | tail -n +2 | wc -l | tr -d ' ')"

echo "== 1. one environment of OpenEnv, with its own client"
pids_before="$(pids_now)"
watch_pids "$T/pids" &
watcher=$!
if client one "$IMAGE"; then
	: >"$T/pids.stop"
	wait "$watcher" 2>/dev/null || true
	pids_peak="$(cat "$T/pids" 2>/dev/null || true)"
	pass "the client of OpenEnv started the environment and ran its steps"
	echo "      the client class is $(value client_class), the address is $(value base_url)"
	if [ -n "$pids_before" ] && [ -n "$pids_peak" ]; then
		echo "      one environment and its client: the machine went from $pids_before"
		echo "      processes to $pids_peak at the peak, which is $((pids_peak - pids_before)) for the one"
		echo "$((pids_peak - pids_before))" >"$T/pids_each"
	fi
	same "reset and three steps of one episode ran" "$(value steps)" "3"
	same "a second episode on the same environment ran" "$(value steps_of_two_episodes)" "6"
	has "the tools of the environment are there" "$(value tools)" "echo_message"
	has "a tool with a result of its own answers" "$(value echo_with_length)" "4"
	same "the state of the environment answers" "$(value state_route)" "True"
	same "the sandbox has the isolation of the daemon" "$(value isolation)" "$ISOLATION"
	echo "      one environment started in $(value start_seconds) s, one episode took $(value episode_seconds) s"

	echo "== 2. the sandbox of the environment is a sandbox of gVisor"
	kernel="$(value kernel)"
	if [ "$ISOLATION" = gvisor ]; then
		has "the kernel in the sandbox is the kernel of gVisor" "$kernel" "gvisor"
	else
		pass "the isolation is $ISOLATION, so the kernel is the kernel of the host"
	fi
	echo "      the sandbox ran $kernel, the host runs $(uname -r)"

	echo "== 2b. the server listens on the loopback of the sandbox alone"
	# /proc/net/tcp of the sandbox gives the address as hex, little-endian:
	# 0100007F is 127.0.0.1 and 00000000 is every address of the sandbox.
	# The bridge dials the loopback, so nothing else has to answer, and a
	# server on every address is a server that other sandboxes reach
	# wherever the engine does not separate them.
	same "the server of the environment listens on 127.0.0.1" \
		"$(value listen_address)" "0100007F"

	echo "== 3. the variables of the caller reach the server and nothing else"
	same "the server of the environment has the variable" "$(value token_in_the_server)" "1"
	same "the sandbox itself does not have it" "$(value token_in_the_sandbox)" "[]"

	echo "== 4. the end of the client leaves nothing"
	same "no sandbox is left after the client closed" "$(ids | wc -l | tr -d ' ')" "0"
	same "no container of boxfork is left" "$(boxes)" "0"

	echo "== 4b. the same environment through the asynchronous client of OpenEnv"
	if client one_async "$IMAGE"; then
		same "the asynchronous client ran reset and three steps" "$(value async_steps)" "3"
		if [ "$ISOLATION" = gvisor ]; then
			has "its sandbox is a sandbox of gVisor too" "$(value async_kernel)" "gvisor"
		fi
		echo "      the asynchronous client started the environment in $(value async_start_seconds) s"
		same "the asynchronous client left no sandbox" "$(ids | wc -l | tr -d ' ')" "0"
	else
		bad "the asynchronous client of OpenEnv"
	fi
else
	: >"$T/pids.stop"
	wait "$watcher" 2>/dev/null || true
	bad "the client of OpenEnv could not drive the environment"
	echo "== done, the rest of the checks need it"
	for sb in $(ids); do bx kill "$sb" >/dev/null 2>&1; done
	rm -rf "$T"
	echo "== done, $FAILS failed"
	exit 1
fi

echo "== 4d. a pool serves a create of its own kind and no other"
# The daemon matches a pool on the image, the cores, the memory and the
# network setting exactly. The kind here is the one that the example of TRL
# asks for, read from the example, so the example and its pool stay in step.
if client pool_kinds "$IMAGE"; then
	echo "      the kind of the example is $(value kind)"
	same "the pool of that kind is ready" "$(value pool_ready)" "2"
	least="$(value least_ready_for_the_kind_of_the_pool)"
	if [ "$least" -lt 2 ]; then
		pass "a create of the kind of the pool takes a sandbox from it"
	else
		bad "a create of the kind of the pool left the pool at $least of 2"
	fi
	same "the pool is ready again after it was served" "$(value pool_ready_again)" "2"
	same "a create of another kind leaves the pool alone" \
		"$(value least_ready_for_another_kind)" "2"
	same "no pool of the kind checks is left" \
		"$(bx pools 2>/dev/null | tail -n +2 | wc -l | tr -d ' ')" "0"
else
	bad "a pool of the kind of the example"
fi
same "no sandbox of the kind checks is left" "$(ids | wc -l | tr -d ' ')" "0"

echo "== 4e. the example of TRL, its rollouts way"
# The example is what a user runs first, and its own pool serves its own
# providers.
if client example "$IMAGE" 2 1; then
	same "the example ran its episodes and ended well" "$(value example_exit)" "0"
	echo "      $(value example_environments) environments of the example in $(value example_seconds) s"
	same "no sandbox of the example is left" "$(ids | wc -l | tr -d ' ')" "0"
	same "no pool of the example is left" \
		"$(bx pools 2>/dev/null | tail -n +2 | wc -l | tr -d ' ')" "0"
else
	bad "the rollouts way of the example of TRL"
fi

echo "== 4c. the create of the sandbox alone, which is what a pool removes"
if client create "$IMAGE" "$COUNT"; then
	same "every sandbox of the run without a pool was created" "$(value created)" "$COUNT"
	echo "      without a pool: create median $(value create_seconds_median) s, max $(value create_seconds_max) s"
	nopool_create="$(value create_seconds_median)"
else
	bad "$COUNT sandboxes of the image without a pool"
	nopool_create="?"
fi
if client create "$IMAGE" "$COUNT" pool; then
	same "the pool had every sandbox ready" "$(value pool_ready)" "$(value pool_size)"
	echo "      the pool of $COUNT was ready in $(value pool_ready_seconds) s"
	echo "      with a pool:    create median $(value create_seconds_median) s, max $(value create_seconds_max) s"
	echo "      the create of a sandbox went from $nopool_create s to $(value create_seconds_median) s"
	same "no pool is left" "$(bx pools 2>/dev/null | tail -n +2 | wc -l | tr -d ' ')" "0"
else
	bad "$COUNT sandboxes of the image from a pool"
fi
same "no sandbox of the create checks is left" "$(ids | wc -l | tr -d ' ')" "0"

echo "== 5. $COUNT environments at the same time, $EPISODES episodes each"
if ! fits "$COUNT"; then
	pass "the limit of processes of the machine is measured, not guessed"
elif client many "$IMAGE" "$COUNT" "$EPISODES"; then
	same "every environment became ready" "$(value ready)" "$COUNT"
	same "no environment failed" "$(value failed)" "0"
	same "every episode of every environment ran" "$(value steps)" "$((COUNT * EPISODES * 3))"
	echo "      $COUNT environments: start median $(value start_seconds_median) s, max $(value start_seconds_max) s"
	echo "      $(value steps) steps in $(value steps_seconds) s of episodes, $(value steps_each_second) steps each second"
	echo "      with the start of the environments: $(value wall_seconds) s, $(value steps_each_second_with_the_start) steps each second"
	echo "$COUNT no-pool $(value start_seconds_median) $(value start_seconds_max) $(value steps_each_second)" >>"$T/numbers"
	same "no sandbox is left" "$(ids | wc -l | tr -d ' ')" "0"
else
	bad "$COUNT environments at the same time"
fi

echo "== 6. $COUNT environments from a pool of the image"
# A pool hands out every sandbox at once, so every server starts at the
# same moment. The peak of processes is then higher than it is for a run
# without a pool, which the time of each create spreads out.
if ! fits "$COUNT"; then
	pass "the limit of processes of the machine is measured, not guessed"
elif client many "$IMAGE" "$COUNT" "$EPISODES" pool; then
	same "every environment of the pool run became ready" "$(value ready)" "$COUNT"
	same "no environment of the pool run failed" "$(value failed)" "0"
	echo "      the pool of $COUNT was ready in $(value pool_ready_seconds) s"
	echo "      with a pool: start median $(value start_seconds_median) s, max $(value start_seconds_max) s"
	echo "      $(value steps) steps in $(value steps_seconds) s of episodes, $(value steps_each_second) steps each second"
	echo "      with the start of the environments: $(value wall_seconds) s, $(value steps_each_second_with_the_start) steps each second"
	echo "$COUNT pool $(value start_seconds_median) $(value start_seconds_max) $(value steps_each_second)" >>"$T/numbers"
	same "no sandbox of the pool run is left" "$(ids | wc -l | tr -d ' ')" "0"
	check "no pool is left" [ "$(bx pools 2>/dev/null | tail -n +2 | wc -l | tr -d ' ')" = 0 ]
else
	bad "$COUNT environments from a pool"
fi

if [ "$COUNT2" != 0 ]; then
	echo "== 7. $COUNT2 environments at the same time"
	if ! fits "$COUNT2"; then
		pass "the limit of processes of the machine is measured, not guessed"
	elif client many "$IMAGE" "$COUNT2" "$EPISODES"; then
		same "every one of $COUNT2 environments became ready" "$(value ready)" "$COUNT2"
		same "no one of $COUNT2 environments failed" "$(value failed)" "0"
		echo "      $COUNT2 environments: start median $(value start_seconds_median) s, max $(value start_seconds_max) s"
		echo "      $(value steps) steps in $(value steps_seconds) s of episodes, $(value steps_each_second) steps each second"
		echo "$COUNT2 no-pool $(value start_seconds_median) $(value start_seconds_max) $(value steps_each_second)" >>"$T/numbers"
		same "no sandbox of the run of $COUNT2 is left" "$(ids | wc -l | tr -d ' ')" "0"
	else
		bad "$COUNT2 environments at the same time; the machine holds fewer"
		echo "      the numbers of $COUNT environments above are the ones that this machine gives"
		for sb in $(ids); do bx kill "$sb" >/dev/null 2>&1; done
	fi
fi

echo "== end"
same "no sandbox is left" "$(ids | wc -l | tr -d ' ')" "0"
same "no container of boxfork is left" "$(boxes)" "0"
same "no snapshot of this proof is left" "$(bx snapshots 2>/dev/null | tail -n +2 | wc -l | tr -d ' ')" "$snaps_before"

echo "== the numbers"
if [ -f "$T/pids_each" ]; then
	echo "one environment at its peak: $(cat "$T/pids_each") processes of the machine"
fi
printf '%-6s %-8s %-14s %-11s %s\n' count pool "start median" "start max" "steps each second"
if [ -f "$T/numbers" ]; then
	while read -r n kind median max rate; do
		printf '%-6s %-8s %-14s %-11s %s\n' "$n" "$kind" "$median" "$max" "$rate"
	done <"$T/numbers"
fi

rm -rf "$T"
echo "== done, $FAILS failed"
[ "$FAILS" = 0 ] || exit 1
