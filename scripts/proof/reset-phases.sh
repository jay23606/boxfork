#!/bin/sh
# Splits the time of a reset, a create from a snapshot and a kill into the
# steps that the engine reports, from Docker's own events: the create and
# the start of a container, the helper's first answer, and the kill and the
# removal of the old container. Resets with no pool and from a pool of the
# snapshot. Prints the median of each step.
#
#   URL=http://127.0.0.1:7070 KEY=abx_... N=30 sh reset-phases.sh
set -u
URL="${URL:-http://127.0.0.1:7070}"
KEY="${KEY:?give the API key as KEY}"
N="${N:-30}"
IMAGE="${IMAGE:-ubuntu:24.04}"
T="$(mktemp -d)"
call() {
	curl -sS -o "$T/body" -X "$1" -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' ${3:+-d "$3"} "$URL$2"
	cat "$T/body"
}
field() { sed -n "s/.*\"$1\":\"\\([^\"]*\\)\".*/\\1/p" | head -n 1; }
now() { date +%s.%N; }
# events <from> <to>: the engine's events in that time, as "<ns> <action> <id>".
events() { docker events --since "$1" --until "$2" --filter type=container --format '{{.TimeNano}} {{.Action}} {{.Actor.ID}}'; }
# phases <name> <from> <to>: one line of the steps of one operation, in ms
# from the start of the request. An absent step is "-".
phases() {
	events "$2" "$3" | awk -v name="$1" -v t0="$2" -v t1="$3" '
		{ t = ($1 / 1e6) - (t0 * 1000); a = $2; sub(/:.*/, "", a) }
		a == "create" && !c { c = t }
		a == "start" && !s { s = t }
		a == "exec_create" && s && !e { e = t }
		a == "kill" && !k { k = t }
		a == "destroy" { d = t }
		END {
			total = (t1 - t0) * 1000
			printf "%s %.1f %s %s %s %s %s\n", name, total, (c ? sprintf("%.1f", c) : "-"), (s ? sprintf("%.1f", s) : "-"), (e ? sprintf("%.1f", e) : "-"), (k ? sprintf("%.1f", k) : "-"), (d ? sprintf("%.1f", d) : "-")
		}'
}

src="$(call POST /v1/sandboxes "{\"image\":\"$IMAGE\",\"timeout_seconds\":1800,\"cpus\":1,\"memory_mb\":512}" | field id)"
call POST "/v1/sandboxes/$src/exec" '{"cmd":"mkdir -p /work && echo start > /work/state"}' >/dev/null
snap="$(call POST "/v1/sandboxes/$src/snapshot" '{}' | field id)"
timed="$(call POST /v1/sandboxes "{\"snapshot\":\"$snap\",\"timeout_seconds\":1800,\"cpus\":1,\"memory_mb\":512}" | field id)"
: >"$T/lines"
i=0
while [ "$i" -lt "$N" ]; do
	i=$((i + 1))
	# The engine's clock is this machine's; a second of margin each side
	# for the events, which carry their own times.
	t0="$(now)"; call POST "/v1/sandboxes/$timed/reset" "{\"snapshot\":\"$snap\"}" >/dev/null; t1="$(now)"
	sleep 0.3
	phases reset "$t0" "$t1" >>"$T/lines"
	t0="$(now)"; id="$(call POST /v1/sandboxes "{\"snapshot\":\"$snap\",\"timeout_seconds\":300,\"cpus\":1,\"memory_mb\":512}" | field id)"; t1="$(now)"
	sleep 0.3
	phases create "$t0" "$t1" >>"$T/lines"
	t0="$(now)"; call DELETE "/v1/sandboxes/$id" >/dev/null; t1="$(now)"
	sleep 0.3
	phases kill "$t0" "$t1" >>"$T/lines"
done
# The same resets, with a pool of the snapshot that gives the container.
pool="$(call POST /v1/pools "{\"snapshot\":\"$snap\",\"size\":4,\"cpus\":1,\"memory_mb\":512}" | field id)"
ready() { k=0; while [ "$k" -lt 600 ] && ! call GET "/v1/pools/$pool" | grep -q '"ready":4'; do sleep 0.1; k=$((k + 1)); done; }
i=0
while [ "$i" -lt "$N" ]; do
	i=$((i + 1))
	ready
	t0="$(now)"; call POST "/v1/sandboxes/$timed/reset" "{\"snapshot\":\"$snap\"}" >/dev/null; t1="$(now)"
	sleep 0.3
	phases pool "$t0" "$t1" >>"$T/lines"
done
call DELETE "/v1/pools/$pool" >/dev/null
call DELETE "/v1/sandboxes/$timed" >/dev/null
call DELETE "/v1/sandboxes/$src" >/dev/null
call DELETE "/v1/snapshots/$snap" >/dev/null

echo "median ms from the request: total, then the engine's events (create, start, first exec, kill of the old container, its removal)"
for op in reset pool create kill; do
	printf '%-7s' "$op"
	for col in 2 3 4 5 6 7; do
		grep "^$op " "$T/lines" | cut -d' ' -f"$col" | grep -v '^-$' | sort -n | awk '{ v[NR] = $1 } END { if (NR == 0) printf "%9s", "-"; else printf "%9.1f", v[int((NR + 1) / 2)] }'
	done
	echo
done
