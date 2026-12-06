"""A small command line on the Python SDK, for proof scripts in shell.

Each command does one thing through the SDK in sdk/python, as it is, and
prints the result. BOXFORK_URL and BOXFORK_API_KEY name the API.

    python3 -I scripts/proof/sdk_cli.py create [--no-network]   prints the id
    python3 -I scripts/proof/sdk_cli.py run ID ARG...            prints stdout; exits with the command's code
    python3 -I scripts/proof/sdk_cli.py write ID PATH TEXT
    python3 -I scripts/proof/sdk_cli.py read ID PATH             prints the file
    python3 -I scripts/proof/sdk_cli.py kill ID
    python3 -I scripts/proof/sdk_cli.py info                     prints the host's info as JSON
"""

import json
import os
import sys


def main(argv):
    if not argv:
        print(__doc__, file=sys.stderr)
        return 2
    # The SDK of this checkout, not one that is installed.
    sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "sdk", "python", "src"))
    from boxfork import Sandbox, host_info

    cmd, args = argv[0], argv[1:]
    if cmd == "create":
        sbx = Sandbox.create(network="--no-network" not in args, timeout=600)
        print(sbx.id)
        return 0
    if cmd == "run" and len(args) >= 2:
        result = Sandbox.connect(args[0]).run(args[1:], timeout=60)
        sys.stdout.write(result.stdout)
        sys.stderr.write(result.stderr)
        return result.exit_code
    if cmd == "write" and len(args) == 3:
        Sandbox.connect(args[0]).files.write(args[1], args[2])
        return 0
    if cmd == "read" and len(args) == 2:
        sys.stdout.write(Sandbox.connect(args[0]).files.read(args[1]))
        return 0
    if cmd == "kill" and len(args) == 1:
        print("killed" if Sandbox.connect(args[0]).kill() else "not killed")
        return 0
    if cmd == "info" and not args:
        print(json.dumps(host_info(), sort_keys=True))
        return 0
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
