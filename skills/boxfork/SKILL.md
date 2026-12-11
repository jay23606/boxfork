---
name: boxfork
description: Run code in an isolated boxfork sandbox on a machine that the person controls. Use it for code that you wrote, code from the internet, and installs.
---

# boxfork sandboxes for an agent

This skill tells you, the agent, how to run code in a boxfork sandbox, and when to stop and ask the person.
A sandbox is an isolated Linux environment on a machine of the person. A daemon on that machine makes it, and one API key opens it.
The documentation is at <https://boxfork.dev/>. The file <https://boxfork.dev/llms.txt> gives the setups in short.

## When to use a sandbox

Use a sandbox for these jobs:

- Run code that you wrote, before the person reads it.
- Run a script, a package or a repository from the internet.
- Install packages without a change to the computer of the person.
- Try more than one solution from the same state. Fork the sandbox for each try.
- Run a job that needs an NVIDIA GPU, on a host that has a free GPU.

A sandbox has its own files. It does not change the files of the person. Copy each result out, and let the person use it.

## Check that boxfork is there

Do these checks in this sequence, and stop at the first one that applies:

1. If your tools include `sandbox_exec` and `sandbox_create`, the MCP server `boxfork mcp` is connected. Use the tools.
2. If you have a shell, run `boxfork info`. It shows the address of the daemon, the isolation and the GPUs.
3. If `boxfork info` says `could not be reached`, no daemon answers at that address. Tell the person. Do not install or start a daemon yourself.
4. If it says `no API key`, the person must give the key in `BOXFORK_API_KEY`. Ask the person to set it. Do not read the key file yourself.
5. If the command `boxfork` is missing, run `python3 -c "import boxfork"`. If that works, use the Python SDK.
6. If you have no shell and no boxfork tools, stop. Tell the person that boxfork needs a machine that they control. Give the link <https://boxfork.dev/self-hosting/>.

## Ask the person first

**Ask the person before each of these actions, and wait for a yes:**

- a command that needs `sudo`
- a command that installs software on a machine of the person, and not in a sandbox
- a command that opens a port, changes a firewall, or makes the API of the daemon open to a network
- the installation of boxfork itself

**Never print, log or write the API key.** Never put the API key or a different secret into a sandbox.
The environment variables of a sandbox are in the configuration of its container, where users of the host can read them.
A snapshot contains all files of the sandbox, also a secret that a command wrote to a file.

## Read the isolation

The line `isolation` of `boxfork info` tells you what stands between a sandbox and the machine:

| Value | Meaning | What to do |
|---|---|---|
| `gvisor` | Each sandbox runs under gVisor, which gives it a kernel of its own in user space. | Run code from an unknown source in a sandbox. |
| `container` | Each sandbox is a plain container. It uses the kernel of the machine, and a defect in that kernel is a way out. | Do not run code from an unknown source. Tell the person. |
| `process` | Each sandbox is a folder and a Linux user of its own, and not a container. It uses the kernel of the machine. | Do not run code from an unknown source. Tell the person. Write files under the `workdir` of the sandbox, which `boxfork ls` shows as `WORKDIR`, and not under `/work`. `boxfork run` does not work there. |

A sandbox with a network can reach the internet.
On Docker, it cannot reach a different sandbox.
On a cloud machine, the line `sandboxes kept from the cloud metadata service` must show `yes`. If it shows `no`, tell the person.

## The loop

Do the work in these steps:

1. Create a sandbox, or use the sandbox of the MCP session.
2. Write the files, and run the commands.
3. Read the output and the files.
4. Kill each sandbox that you created.

With the MCP tools, the first call without a `sandbox_id` creates the sandbox of the session.

```json
{"command": "python3 -c 'print(6 * 7)'"}
```

Send these arguments to `sandbox_exec`. The result starts with `exit code: 0` and has `42` in `stdout`.
Call `sandbox_create` only for a specific image, a GPU, more memory or a second sandbox. Then give its `sandbox_id` in each call.

With the CLI:

```sh
id=$(boxfork create --image python:3.12 --timeout 30m)
boxfork cp ./main.py $id:/work/main.py
boxfork exec $id -- python3 /work/main.py
boxfork cp $id:/work/out.txt ./out.txt
boxfork kill $id
```

With the Python SDK:

```python
from boxfork import Sandbox

with Sandbox.create("python:3.12", timeout=1800) as sbx:
    sbx.files.write("/work/main.py", "print(6 * 7)")
    print(sbx.run("python3 /work/main.py").stdout)
```

At the end of the `with` block, the SDK kills the sandbox.

## The tools of the MCP server

| Tool | What it does | Fields that you must give |
|---|---|---|
| `sandbox_create` | Creates a sandbox and gives its `sandbox_id`. | None. Optional: `image`, `snapshot`, `gpu`, `cpus`, `memory_mb`, `timeout_seconds`, `network`. |
| `sandbox_exec` | Runs a command with `sh -c`, and gives the exit code and the output. | `command`. Optional: `cwd`, `timeout_seconds` (default 120, maximum 1800), `background`. |
| `sandbox_read_file` | Reads a file. | `path`, an absolute path. Optional: `max_bytes`. |
| `sandbox_write_file` | Writes a file. | `path` and `content`. Optional: `executable`. |
| `sandbox_snapshot` | Saves the files of a sandbox, and gives a `snapshot_id`. | None in a session. |
| `sandbox_fork` | Makes copies of a sandbox, with its files. | None in a session. Optional: `count` (1 to 64), `gpu`, `timeout_seconds`. |
| `sandbox_reset` | Puts the files of a snapshot back into a sandbox, under the same ID. | `snapshot_id`. |
| `sandbox_list` | Lists the sandboxes. | None. |
| `sandbox_kill` | Removes a sandbox and its files. | `sandbox_id`. |
| `gpu_list` | Lists the GPUs, and who holds each one. | None. |

Without a session, each tool other than `sandbox_create`, `sandbox_list` and `gpu_list` needs `sandbox_id`.
Each call is a new shell, so a `cd` or an `export` does not stay. Use `cwd`, or put the steps in one command.

## Rules

- **Kill what you create.** Do not kill a sandbox that you did not create.
  One API key opens all sandboxes of the daemon, also the sandboxes of other agents and of persons.
- **Give a timeout.** A sandbox without its own timeout lives 5 minutes on a daemon with the defaults.
  In an MCP session, a sandbox lives while the session uses it.
- **Long work goes to the background.** A command lives as long as its request.
  For work of more than two minutes, use `background` of `sandbox_exec`, or `nohup` in the CLI. Then read its log file.
- **Keep the results.** The files of a sandbox go with the sandbox. Copy them out, or make a snapshot first.
- **A fork copies files, not processes.** Start the servers of a copy again.
- **No Docker in a sandbox.** A sandbox cannot run Docker.

## Errors and what to do

The tool kit and the HTTP API give the code. Over MCP, the result gives only the text, and the text tells the cause.

| Code | Meaning | What to do |
|---|---|---|
| `sandbox_not_found` | No sandbox has that ID. Its timeout ended, or a client killed it. | Create a new sandbox. Its files are gone, unless you made a snapshot. |
| `snapshot_not_found` | No snapshot has that ID. | Use a `snapshot_id` that a tool gave you in this session. |
| `sandbox_paused` | A client paused the sandbox. | Tell the person. The MCP tools cannot resume a sandbox. |
| `sandbox_reset` | A reset stopped the command. The sandbox now has the files of the snapshot. | Run the command again if that is safe. |
| `limit_reached` | The daemon or the session is at a limit. | Kill the sandboxes that you created and do not need. Then try again once. |
| `gpu_unavailable` | No GPU of the kind that you asked for is free. | Call `gpu_list`. Kill a GPU sandbox of your own, or tell the person. |
| `in_use` | A different object uses the object. | Read the text. It names the object. |
| `unsupported` | This host cannot do the operation. | Do not try again. Tell the person. |
| `timed_out` | The time limit of `sandbox_exec` killed the command. | Run it again with `background` set to `true`, and read its log. |
| `not_found`, `permission_denied`, `is_directory`, `not_directory`, `invalid_argument`, `io_error` | A file operation failed in the sandbox. | Correct the path or the mode. |
| `invalid_request` | An argument is wrong. The text names it. | Correct the argument. |
| `failed` | A different failure, for example a command that cannot start. | Read the text. |
| `unreachable` | The daemon does not answer. | Tell the person. Do not start a daemon. |
| `unauthorized` | The API key is not correct. | Tell the person. Do not search for a key. |

## More

- The MCP server and the tools: <https://boxfork.dev/reference/mcp-and-tools/>
- The CLI: <https://boxfork.dev/reference/cli/>
- The Python SDK: <https://boxfork.dev/reference/python-sdk/>
- What a sandbox can reach, and what boxfork does not protect: <https://boxfork.dev/security/>
- Which machine needs what: <https://boxfork.dev/self-hosting/#which-machine-needs-what>
