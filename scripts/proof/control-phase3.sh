#!/bin/sh
# Proves the control service with two backends and the Python SDK: two
# boxfork-testserver daemons (one without GPUs in "aws", one with two
# pretend GPUs in "gcp") dial out to one boxfork-control, and the SDK, given
# only the control service's address, places sandboxes in each, runs
# commands, lists, forks, kills, and lives through a crash and restart of
# the control service. A third cluster that lies about which sandboxes it
# has does not get their calls, and a backend refuses to send its join
# token over http to another machine. Prints PASS or FAIL for each check;
# exits 1 if any check failed.
#
#   sh scripts/proof/control-phase3.sh
#
# The test servers run their sandboxes as ordinary processes of this
# machine: no container engine, no isolation, no real GPU.
set -eu
cd "$(dirname "$0")/../.."
make -s testserver control >/dev/null
exec python3 -I scripts/proof/control-phase3.py "$PWD"
