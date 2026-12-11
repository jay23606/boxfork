# Architecture of boxfork

This page is for a new contributor who does not know the code yet.
It describes the full system, so that you know where to look before you change something.
When you finish it, you will know:

- the processes and the clients, and what talks to what
- the packages of the repository
- the path of each type of request through the code, with the function names
- the states of a sandbox
- the data that the daemon keeps, and the locks that protect it
- the limits in the code
- the design decisions, with their reasons and their costs

Each statement about behavior comes from the code in the repository, and a link gives the source file for each mechanism.
For more detail on one part, go to the pages in [Where to go next](#where-to-go-next).

## In short

- One binary, `boxfork`, contains the daemon, the CLI, the MCP server and the helper.
- The daemon serves the HTTP API and controls a container engine. The helper does the work inside each sandbox.
- The daemon never opens a network connection into a sandbox. Each exchange is an `Engine.Exec` of the helper.
- The daemon keeps its records in memory and in one JSON file. The engine keeps the containers, the images and the volumes.
- Pools of waiting sandboxes make a create fast, and a kept connection makes each next command fast.
- The daemon makes no engine call while it holds its main lock, `Manager.mu`.

## What boxfork is

boxfork runs sandboxes for AI agents on one Linux machine.
A sandbox is an isolated Linux environment in which a client runs commands, and one sandbox is one container.
With `--isolation process` a sandbox is no container; it is a folder and a Linux user of its own.
A client can do these operations on a sandbox:

- create it, from an image or from a snapshot
- run commands in it
- read and write its files
- snapshot it and fork it
- pause it and resume it
- kill it

The design has these aims, and each one explains a part of the code that you will see below:

- **One binary.** The file `boxfork` contains the daemon, the CLI and the MCP server, and also the helper for `amd64` and for `arm64` ([internal/guestbin/guestbin.go](../internal/guestbin/guestbin.go)). The Go module uses only the standard library ([go.mod](../go.mod)).
- **One machine.** One daemon owns all sandboxes of one engine. At its start, a daemon removes each boxfork container that its state file does not know, so two daemons cannot use one engine.
- **No database.** The daemon keeps its records in memory and in one JSON file. The engine keeps the containers, the images and the volumes, with labels that identify them.
- **CPU and GPU sandboxes.** A sandbox gets zero or more full GPUs, and the GPU allocator gives each GPU to a maximum of one sandbox.
- **Snapshot and fork of files only.** A snapshot is an image that the engine makes from the files of a container. It does not contain processes or memory.
- **Any Linux machine with Docker.** The daemon speaks the Docker Engine API through a Unix socket or through TCP ([internal/engine/docker.go](../internal/engine/docker.go)). Thus an engine that serves the same API, such as Podman, also works.
- **gVisor when it is installed.** At its start, the daemon makes sure that the `runsc` runtime works. If it does not, the sandboxes are plain containers and the daemon says so in each sandbox record.
- **A machine where no container can be made.** With `--isolation process` the daemon makes no container and talks to no engine.
  A sandbox is then a folder and a Linux user of its own ([internal/engine/process](../internal/engine/process)). That mode is for your own code.

## Map of the system

This section shows the parts that run and how they connect.
Read it first, because the rest of the page uses these names.

### The processes

Four kinds of process do the work: the daemon, the engine with its containers, the helper in each container and the MCP server.

| Process | What starts it | What it does |
|---|---|---|
| daemon | The command `boxfork serve` (`serve` in [cmd/boxfork/main.go](../cmd/boxfork/main.go)) | Serves the HTTP API, keeps the records, controls the engine and runs the background loops. |
| engine | Not a part of boxfork | Runs the containers. Keeps the images, the snapshots, the volumes and the network of the sandboxes. |
| container | `Engine.Create` and `Engine.Start`, called from `Manager.boot` | One container for each sandbox. Its name is `boxfork-` and the ID of the sandbox. |
| first process | The entrypoint of the container: `/.boxfork/guest init` | `runInit` collects the exit status of each child process that lost its parent, and stops on `SIGTERM` or `SIGINT`. It does nothing else. |
| helper for one operation | `Engine.Exec`, one call for each operation | Does one operation and stops. See the table of modes below. |
| helper in `serve` mode | `Engine.Exec`, called from `openKept` | Serves the kept connection: it starts each command that the daemon sends as a frame, and stops when the daemon closes the connection. |
| helper in `bridge` mode | `Engine.ExecPipes`, called from `Manager.Bridge` | Carries one connection to a port of the sandbox. It stops when the program on that port closes its side, or when the hangup of the daemon reaches it. |
| MCP server | The command `boxfork mcp`, which the agent starts | Speaks the Model Context Protocol on its standard input and output. It is a client of the daemon. |

The daemon never opens a network connection to a sandbox.
Instead, each exchange goes through `Engine.Exec`: the engine starts the helper in the container and connects its standard input and output to the daemon.
The package comment in [internal/guest/proto.go](../internal/guest/proto.go) gives this rule.

With `--isolation process` the table above has no engine and no container.
The engine of that mode is a part of the daemon, and each process of a sandbox is a child of the daemon.
Each such process starts in a session of its own, and nothing ties it to the life of the daemon.
So it outlives a restart and a crash of the daemon.

`Engine.Exec` then starts the helper as the Linux user of the sandbox, through the launcher `guest confine`, and the rule above holds as it is.
The mode has one more mode of the helper, `confine -- <command>`, which the daemon puts in front of each program of a sandbox.
The launcher reads its spec from a pipe on descriptor 3, and not from its command line.
The reason is that each sandbox reads the command lines of the machine.

The helper is one program, `/.boxfork/guest`, and its first argument selects its mode ([internal/guest/main.go](../internal/guest/main.go)):

| Mode | Caller in the daemon | Purpose |
|---|---|---|
| `init` | Entrypoint of each container | First process of the sandbox. |
| `confine -- <command>` | The engine of `--isolation process`, in front of each program of a sandbox | The launcher: it reads its spec from descriptor 3 and closes it. Then it applies the user, the limits, no new privileges, Landlock and the seccomp filter to its own thread, and execs the command. A step that fails execs nothing. |
| `run` | `Manager.Exec` | One command, with frames in the two directions. Used for a streamed command. |
| `serve` | `openKept` | Many commands on the kept connection. |
| `fs <spec>` | `Manager.fsOp`, `helperFS` | One file operation: `read`, `write`, `stat`, `list`, `mkdir`, `remove` or `rename`. |
| `version` | `Manager.probe` | One line. Shows that the helper answers in a new container. |
| `gpus` | `Manager.checkGPUs` | One line: the GPUs that the sandbox sees. |
| `dns [server...]` | `Manager.setDNS`, as user 0 | Writes name servers in `/etc/resolv.conf` of the sandbox. |
| `own [path...]` | `Manager.giveVolumes`, as user 0 | Gives an empty new volume to the user of the sandbox. |
| `procs` | `Manager.suspend` | One line: the number of processes that run in the sandbox. |
| `bridge <port>` | `Manager.Bridge` | One connection to a port of the sandbox's own loopback. It answers one line, and then it carries bytes in the two directions. |
| `dial <port>` | No caller | Connects standard input and output to a TCP port in the sandbox. The daemon does not use this mode at this time. |

### The clients

All clients use the same HTTP API ([internal/api/server.go](../internal/api/server.go)), so a feature in the daemon is available to each client that sends the request.

| Client | Source | How it calls the daemon |
|---|---|---|
| CLI | [cmd/boxfork/cli.go](../cmd/boxfork/cli.go), [internal/client/client.go](../internal/client/client.go) | Each command, such as `boxfork create`, is one or more HTTP requests through `client.Client`. The command `boxfork exec` always asks for a streamed command (`Client.ExecStream`). |
| Python SDK | [sdk/python/src/boxfork](../sdk/python/src/boxfork) | HTTP with the standard library of Python. A sync client and an async client for `asyncio`, with the same calls. [_api.py](../sdk/python/src/boxfork/_api.py) makes the requests and reads the answers for the two. `Sandbox.run` asks for a streamed command only when the caller gives a callback for the output. |
| TypeScript SDK | [sdk/typescript/src](../sdk/typescript/src) | HTTP. It does not have the pool calls. |
| MCP server | [internal/mcp/server.go](../internal/mcp/server.go), [internal/mcp/session.go](../internal/mcp/session.go) | `Session.Call` sends each tool call to `POST /v1/tools/{name}` through `Client.CallTool`. |
| tool kit | [sdk/python/src/boxfork/toolkit.py](../sdk/python/src/boxfork/toolkit.py), [sdk/typescript/src/toolkit.ts](../sdk/typescript/src/toolkit.ts) | Gets the tool definitions from `GET /v1/tools` and sends each tool call to `POST /v1/tools/{name}`. |
| plain HTTP | Your code | Each program that has the API key can call the API. |

The ten tools have one definition, in [internal/tools/tools.go](../internal/tools/tools.go), and the daemon does each tool call in its own process: `Server.callTool` calls `Kit.Call`, which calls the `Manager`.
Thus the MCP server and the tool kit contain no sandbox logic, only the rules of a session:

- one sandbox for the agent
- a limit on the number of sandboxes
- the removal of the sandboxes at the end

### What talks to what

The diagram and the table show each connection in the system and its transport.
All clients go through the HTTP API, and only the daemon talks to the engine.

```mermaid
flowchart LR
    AGENT["Agent or model"]
    subgraph CLIENTS["Clients"]
        CLI["CLI"]
        PY["Python SDK"]
        TS["TypeScript SDK"]
        MCP["MCP server: boxfork mcp"]
        KIT["Tool kit of an SDK"]
        CODE["Your code"]
    end
    subgraph DAEMON["Daemon: boxfork serve"]
        API["api.Server"]
        TOOLS["tools.Kit"]
        MGR["sandbox.Manager"]
        ALLOC["gpu.Allocator"]
        GUARD["metadataGuard and hostfw"]
        STATE[("state.json")]
    end
    subgraph ENGINE["Engine: Docker or Podman"]
        ENG["Docker Engine API"]
        IMG[("Images and snapshots")]
        VOL[("Volumes")]
        subgraph BOX["Container of one sandbox"]
            INIT["First process: guest init"]
            SERVE["guest serve: kept connection"]
            ONE["guest run or guest fs: one operation"]
            CMD["Commands of the client"]
        end
    end
    AGENT -->|"MCP on stdin and stdout"| MCP
    AGENT -->|"tool calls"| KIT
    CLI -->|"HTTP and API key"| API
    PY -->|"HTTP and API key"| API
    TS -->|"HTTP and API key"| API
    MCP -->|"HTTP and API key"| API
    KIT -->|"HTTP and API key"| API
    CODE -->|"HTTP and API key"| API
    API --> MGR
    API --> TOOLS
    TOOLS --> MGR
    MGR --> ALLOC
    MGR --> STATE
    MGR -->|"HTTP on a Unix socket or TCP"| ENG
    ALLOC -->|"nvidia-smi"| GPUS["GPUs of the machine"]
    GUARD -->|"iptables"| FW["Firewall of the machine"]
    ENG --> IMG
    ENG --> VOL
    ENG -->|"exec with stdin and stdout"| SERVE
    ENG -->|"exec with stdin and stdout"| ONE
    SERVE --> CMD
    ONE --> CMD
```

| From | To | Transport | Source |
|---|---|---|---|
| client | daemon | HTTP or HTTPS. The API key is in `Authorization: Bearer` or in `X-API-Key`. | `Server.auth` in [internal/api/server.go](../internal/api/server.go) |
| agent | MCP server | One JSON-RPC message for each line, on standard input and output. | `Server.Serve` in [internal/mcp/server.go](../internal/mcp/server.go) |
| daemon | engine | HTTP of the Docker Engine API. The default address is `unix:///var/run/docker.sock`. | `NewDocker` in [internal/engine/docker.go](../internal/engine/docker.go) |
| daemon | helper | The connection of one `Engine.Exec`: frames or lines on standard input and output. | [internal/guest/proto.go](../internal/guest/proto.go) |
| daemon | GPUs | The command `nvidia-smi` on the machine of the daemon. | `NvidiaSMI` in [internal/gpu/gpu.go](../internal/gpu/gpu.go) |
| daemon | firewall | The commands `iptables` and `ip6tables` on the machine of the daemon. | [internal/hostfw/hostfw.go](../internal/hostfw/hostfw.go) |
| sandbox | internet | The bridge network `boxfork` of the engine, if the sandbox has networking. | `Docker.EnsureNetwork` |

## Map of the repository

The repository has two Go modules, the SDKs and some scripts. Use the tables below to find the package for a change.

The main Go module is `boxfork`, with its packages below `cmd/` and `internal/`, and it uses only the standard library of Go.
The control service is a second module, `boxfork/control`, in [control/](../control). It has a module of its own because its SQLite driver is not in the standard library.

| Path | What it does | What it uses |
|---|---|---|
| [cmd/boxfork](../cmd/boxfork) | The binary. `main.go` has `serve`, which starts the daemon. `cli.go` has the CLI commands and `runMCP`. `metadata.go` has `metadataGuard`, which sets the firewall rules again and again. | `api`, `apikey`, `client`, `engine`, `gpu`, `guestbin`, `hostfw`, `join`, `mcp`, `sandbox` |
| [cmd/boxfork-guest](../cmd/boxfork-guest) | The `main` function of the helper. It calls `guest.Main`. | `guest` |
| [cmd/boxfork-testserver](../cmd/boxfork-testserver) | Serves the real API on the test engine, for the tests of the SDKs. Its sandboxes are not isolated. With `--join`, it also joins a control service. | `apitest`, `join` |
| [internal/api](../internal/api) | The HTTP API: routes, API key, JSON bodies, error codes. It changes each request to a call of the `Manager`. | `gpu`, `guest`, `sandbox`, `tools` |
| [internal/apikey](../internal/apikey) | `Load` reads the API key from its file, or makes the key and the file. The daemon and the control service use it. | Standard library only |
| [internal/apitest](../internal/apitest) | Builds a daemon on the test engine, with a clock that a test can move and GPUs that are not real. | `api`, `engine`, `enginetest`, `gpu`, `sandbox`, `tools` |
| [internal/client](../internal/client) | The Go client of the HTTP API. The CLI and the MCP server use it. It finds the address and the API key. | `api`, `gpu`, `sandbox`, `tools` |
| [internal/engine](../internal/engine) | `engine.go` has the `Engine` interface: all that the daemon needs from an engine. It also has the interfaces that one engine answers and another does not: `Killer`, `NoSessions` and `SnapshotCheck`. `docker.go` has `Docker`, which speaks the Docker Engine API. | Standard library only |
| [internal/engine/process](../internal/engine/process) | The engine of `--isolation process`: it makes no container. A sandbox is a folder and a Linux user of its own, and its programs are processes of the container that the daemon runs in. `box.go` has the record on disk and `Facts`, what the kernel of the machine enforces. `alloc.go` has the users and the ports, `confine.go` what each process gets, and `engine_linux.go` the `Engine` interface. | `engine`, `guest` |
| [internal/engine/enginetest](../internal/engine/enginetest) | The test engine `Fake`: an engine in memory. An exec runs the real helper code in the test process. | `engine`, `guest` |
| [internal/gpu](../internal/gpu) | `NvidiaSMI` reads the GPUs. `Allocator` is the GPU allocator. | Standard library only |
| [internal/guest](../internal/guest) | The helper: all its modes and the frame protocol. The daemon imports this package for the frame types. `confine.go` and `confine_linux.go` are the launcher of the process isolation mode, and `Enforces` there measures what the Landlock of the kernel really holds a process to. `confine_filter.go` builds the seccomp filter, and `confine_calls.go` has the numbers of the calls for amd64 and arm64. | Standard library only |
| [internal/guestbin](../internal/guestbin) | Embeds the two helper binaries in the daemon binary. `For` returns the binary for an architecture. | Standard library only |
| [internal/join](../internal/join) | The connections between a daemon and a control service. `Serve` is the half of the daemon. `Hub` is the half of the control service. See [internals/control.md](internals/control.md). | `gpu` |
| [internal/hostfw](../internal/hostfw) | `Block` writes the firewall rules that keep sandboxes away from the metadata service of a cloud. `Unblock` removes them. | Standard library only |
| [internal/mcp](../internal/mcp) | `Server` speaks MCP. `Session` has the rules for one agent. | `sandbox`, `tools` |
| [internal/sandbox](../internal/sandbox) | The core. `Manager` owns the records, the pools, the snapshots and the kept connections. See the table of files below. | `engine`, `gpu`, `guest` |
| [internal/tools](../internal/tools) | The ten tools for a model: names, JSON Schema and the code that does each call (`Kit`). | `gpu`, `guest`, `sandbox` |
| [control/cmd/boxfork-control](../control/cmd/boxfork-control) | The binary of the control service: `serve`, `token`, `forget`. | `router`, `store`, `apikey`, `join` |
| [control/internal/router](../control/internal/router) | The HTTP API of the control service. It puts each new object in a cluster and sends each request to its cluster. | `store`, `api`, `join`, `sandbox`, `tools` |
| [control/internal/store](../control/internal/store) | The SQLite file of the control service: the clusters and the cluster of each object. | `modernc.org/sqlite`, `join` |
| [sdk/python](../sdk/python) | The Python SDK: `Sandbox`, `Snapshot`, `Volume`, `Pool`, `Toolkit`, and the async client `AsyncSandbox`, `AsyncSnapshot`, `AsyncVolume`, `AsyncPool`. It has no dependencies. New features come here first. | The HTTP API |
| [sdk/typescript](../sdk/typescript) | The TypeScript SDK. It does not have the pool calls. | The HTTP API |
| [scripts/install.sh](../scripts/install.sh) | The installer for a Linux machine. [scripts/install_test.sh](../scripts/install_test.sh) does tests on it with stand-ins. | A POSIX shell |
| [scripts/cloud-startup.sh](../scripts/cloud-startup.sh) | Installs boxfork at the first start of a new cloud machine. | `install.sh` |
| [scripts/proof](../scripts/proof) | The proof scripts `pool.sh` and `conn.sh`. They do checks and time measurements through the HTTP API on a real engine. `control-phase3.sh` does checks of the control service with two test servers. `process.sh` does the checks of the process isolation mode, with the program `confined` for the answers of the kernel. | `curl`, a daemon that runs; Python for `control-phase3.sh`; Go for `confined` |
| [scripts/ste_check.py](../scripts/ste_check.py) | The checker for the rules of [STYLE.md](STYLE.md). | Python |
| [Makefile](../Makefile) | `make guest` builds the two helper binaries. `make build` builds the daemon. `make control` builds the control service. `make test` runs all tests. `make dist` makes a release. | Go 1.26 |
| [Dockerfile](../Dockerfile) | Builds the daemon as a container image. | Go 1.26 |

The core of the daemon, `internal/sandbox`, has one file for each part:

| File | Contents |
|---|---|
| [manager.go](../internal/sandbox/manager.go) | `Config`, `Manager`, `record`, `Detect`, `New`, `Create`, `boot`, `Kill`, `remove`, `forget`, `setPaused`, `Sweep`, `Reconcile`, `Watch` |
| [run.go](../internal/sandbox/run.go) | `Exec`, `Process`, `Run`: commands on a connection of their own |
| [kept.go](../internal/sandbox/kept.go) | `cmdConn`, `openKept`, `keptFor`, `runKept`: the kept connection |
| [files.go](../internal/sandbox/files.go) | `fsOp`, `ReadFile`, `WriteFile` and the other file operations |
| [snapshot.go](../internal/sandbox/snapshot.go) | `snapshot`, `Fork`, `DeleteSnapshot`, `emptyTrash`, `CheckSnapshots` |
| [suspend.go](../internal/sandbox/suspend.go) | `use`, `wake`, `Reclaim`, `suspend` |
| [pool.go](../internal/sandbox/pool.go) | `SetPool`, `take`, `fromPool`, `drainPools`, `FillPools` |
| [volume.go](../internal/sandbox/volume.go) | `Mount`, `checkMounts`, `CreateVolume`, `DeleteVolume` |
| [state.go](../internal/sandbox/state.go) | `stateFile`, `loadState`, `save` |

## Life of a request

This section follows each type of request from the HTTP API to the engine and back, with the function names.
Read the subsection for the operation that you want to change, and keep its source file open next to it.

### Steps that all requests have

Each request passes the same checks before it gets to the `Manager`. Thus the `Manager` never sees a caller without the key or an unknown field.
All routes are in `Server.Handler` in [internal/api/server.go](../internal/api/server.go).

1. `Server.auth` reads the API key from the request. It compares the SHA-256 of the two keys in constant time.
2. A wrong key gets status 401. Only `GET /v1/health` needs no key.
3. `decode` reads a JSON body of a maximum of `maxJSONBody`. It refuses a field that the API does not know.
4. The handler calls one function of the `Manager`.
5. If the function returns an error, `Server.writeErr` selects the HTTP status and the error code from the error type.

Each function of the `Manager` that needs a container starts with `Manager.use` ([internal/sandbox/suspend.go](../internal/sandbox/suspend.go)), which makes the sandbox ready and marks it as in use.
`use` finds the record and refuses a paused sandbox with `ErrPaused`.
It waits while a reset is in progress, wakes a suspended sandbox, and then adds a lease to `record.leases` and returns it.
At the end of the operation, the caller calls `lease.done`, which sets `record.lastUsed`.
A sandbox with a lease is not idle.

A reset cuts the leases on the old container. See [internals/reset.md](internals/reset.md).

### Create a sandbox without a pool

When no waiting sandbox agrees with the request, the daemon makes a new container and starts the helper in it. This is the slow path of a create.

Source: `Manager.Create` and `Manager.boot` in [internal/sandbox/manager.go](../internal/sandbox/manager.go).

1. The client sends `POST /v1/sandboxes`. `Server.create` calls `Manager.Create`.
2. `Create` does the checks on the request: timeout, names of environment variables, image name, mounts, idle time.
3. `Create` makes a record with a new ID from `newID`. The record is not in `Manager.boxes` at this time.
4. With `Manager.mu` locked, `Create` compares the number of sandboxes with `Config.MaxSandboxes`.
5. `fromPool` finds no waiting sandbox for this request.
6. `Create` adds 1 to `Manager.pending`, counts the volumes with `holdVolumes` and releases the lock.
7. `boot` gets the image with `Engine.EnsureImage`. The engine pulls the image if it is not local.
8. `boot` makes sure with `engineMounts` that each volume exists. It gets the helper binary for the architecture of the image.
9. For a sandbox with networking, `boot` calls `Engine.EnsureNetwork` and then `Config.NetworkReady`.
10. `boot` calls `Engine.Create`. The entrypoint is `/.boxfork/guest init`. The labels carry the ID of the sandbox.
11. `boot` copies the helper into the container with `Engine.CopyIn`. Then it calls `Engine.Start`.
12. If the daemon uses a runtime such as `runsc`, `boot` gets the runtime of the container from `Engine.Inspect`. A different runtime is an error.
13. `Manager.probe` runs `guest version` in the container. An answer shows that the helper works.
14. `setDNS` runs `guest dns` if the sandbox has networking and the isolation is gVisor or `--dns` is set.
15. `giveVolumes` runs `guest own` for the volumes that are not read-only.
16. `Create` sets `CreatedAt` and `ExpiresAt`. It puts the record in `Manager.boxes` and writes the state file.
17. `Server.create` calls `Server.unheard`. If the client is gone, the daemon kills the new sandbox.
18. The daemon sends status 201 and the sandbox as JSON.

A failed create leaves nothing.
If a step of `boot` fails, `Manager.discard` removes the container and releases the GPUs.
If the write of the state file fails, `Create` also removes the record from `Manager.boxes` and calls `discard`.

The container of a sandbox always has these properties (`Docker.Create` in [internal/engine/docker.go](../internal/engine/docker.go)):

- The network is `none`, or the bridge network `boxfork` for a sandbox with networking.
- The entrypoint is the helper and the command list is empty. The entrypoint and the command of the image do not run.
- The environment variable `NVIDIA_VISIBLE_DEVICES` is `void` for a sandbox without a GPU.
- The memory limit and the swap limit are the same value, and the size of `/dev/shm` is half of the memory.
- The container has the security option `no-new-privileges`, and it does not have the capabilities `NET_RAW`, `MKNOD` and `AUDIT_WRITE`.

```mermaid
sequenceDiagram
    participant C as Client
    participant A as api.Server
    participant M as sandbox.Manager
    participant S as State file
    participant E as Engine
    participant H as Helper
    C->>A: POST /v1/sandboxes
    A->>M: Create
    M->>M: checks, lock, limit, fromPool
    alt a waiting sandbox agrees
        M->>E: Inspect the container
        E-->>M: it runs
        M->>S: handOut and save
    else no pool, or the pool is empty
        M->>E: EnsureImage, EnsureNetwork
        M->>E: Create, CopyIn helper, Start
        E->>H: start guest init as first process
        M->>E: Exec guest version
        E->>H: start helper
        H-->>M: version line
        M->>S: save the new record
    end
    M-->>A: Sandbox
    A-->>C: 201 and the sandbox as JSON
```

### Create a sandbox with a pool

When a waiting sandbox agrees with the request, the daemon hands it out and the engine starts nothing, so the create is fast.

Source: `take`, `fromPool` in [internal/sandbox/pool.go](../internal/sandbox/pool.go) and `handOut` in [internal/sandbox/manager.go](../internal/sandbox/manager.go).

Steps 1 to 4 are the same as without a pool. Then:

1. `take` returns nothing if the request has a GPU, environment variables or volumes of its own.
2. `poolLike` looks for a pool with the same image or snapshot, CPUs, memory and network value.
3. `waiting` gives the waiting sandboxes of that pool, oldest first. A waiting sandbox must have the `Setup` mark of this daemon.
4. `fromPool` sets `claimed` on the record, adds 1 to `pending` and releases `Manager.mu`.
5. `fromPool` calls `Engine.Inspect`. Then it locks `Manager.mu` again.
6. If the container does not run, `fromPool` sets `draining`, calls `kickPools` and tries the next waiting sandbox.
7. If the container runs, `handOut` clears `Pool` and sets the metadata, `CreatedAt`, `ExpiresAt` and the idle time.
8. `handOut` writes the state file. If the write fails, `handOut` puts the old values back and the request fails.
9. `fromPool` calls `kickPools`. The request continues at step 17 of the list above.

The engine starts nothing in these steps.
A waiting sandbox has no timeout, so the time of the sandbox starts when the daemon hands it out.

After a hand-out, the pool loop fills the pool again:

1. `kickPools` puts a signal in the channel `Manager.poolKick`. `WatchPools` wakes and calls `FillPools`.
2. `fillPass` calls `drainPools`. `drainPools` removes each waiting sandbox that no pool keeps.
3. `fillPass` counts the sandboxes that each pool needs. It selects a maximum of `poolBatch` jobs, one pool after the other.
4. `fillOne` calls `Manager.Create` with the internal field `pool` set. A maximum of `poolParallel` creates run at one time.
5. This `Create` is the create without a pool, but the record gets the `Pool` mark and no timeout.
6. If the create fails, `fillOne` writes the error in `LastError` and sets `retryAt` to `poolRetry` later.

These times are from the test machine (Docker with gVisor, 20 rounds each).
A create took a median of 139 ms without a pool and 1.5 ms from a pool.
The pool was full again 143 ms after a client took a sandbox.

### Create a sandbox with a GPU

A GPU create adds two steps to the slow path: the GPU allocator selects free GPUs, and the sandbox must see them.

Source: `boot` and `checkGPUs` in [internal/sandbox/manager.go](../internal/sandbox/manager.go), `Allocator` in [internal/gpu/gpu.go](../internal/gpu/gpu.go).

A request with a GPU never gets a waiting sandbox, so the steps are those of a create without a pool, with these additions:

1. `Create` refuses the request with `gpu_unavailable` if the daemon has no GPU allocator.
2. If the request gives no memory, the sandbox gets a minimum of 8192 MB.
3. In `boot`, `Allocator.Allocate` reads the load of the GPUs with `nvidia-smi`. Then it locks and selects the GPUs.
4. `Allocate` does not select a GPU that a sandbox holds, that `nvidia-smi` does not list or that another program uses.
5. `Allocate` selects a GPU with the `suspect` mark only when no other GPU is free.
6. With the `nvidia` driver, `boot` gives the UUIDs to the engine and sets `NVIDIA_VISIBLE_DEVICES` to the UUIDs.
7. With the `cdi` driver, `boot` gives the device names `nvidia.com/gpu=<index>` to the engine.
8. `boot` writes the UUIDs in the label `boxfork.gpus` of the container.
9. After the helper answers, `checkGPUs` runs `guest gpus`. The helper runs `nvidia-smi` in the sandbox.
10. If the sandbox sees exactly its GPUs, the sandbox gets `gpu_verified` and `Allocator.Trust` clears the `suspect` mark.
11. If the answer is wrong, `Allocator.Distrust` sets the `suspect` mark, `discard` removes the container and the create fails.
12. If the sandbox has no `nvidia-smi`, the helper counts the device files `/dev/nvidia<number>`. A wrong count fails the create.
13. A correct count gives a sandbox without `gpu_verified`. With `--gpu-check require`, the create fails also in this case.

The daemon releases a GPU only after the engine removed the container.
If the engine cannot remove a container, the daemon puts it in `Manager.orphans`, and the GPUs stay with the owner until `retryOrphans` removes it.

### Run a command: the first command

The first command in a sandbox opens the kept connection, so that the next commands do not need a new process from the engine.

Source: [internal/sandbox/kept.go](../internal/sandbox/kept.go), `runServe` in [internal/guest/run.go](../internal/guest/run.go).

This path is for a command that the daemon answers in one piece: the request is `POST /v1/sandboxes/{id}/exec` without `"stream": true`.

1. `Server.exec` calls `Manager.Run` with the limit `Server.MaxOutput` for each output.
2. `Run` calls `runKept`. `runKept` does not use the kept connection if `Config.ConnectionIdle` is negative.
3. `runKept` also does not use the kept connection if the input for the command is larger than `keptStdin`.
4. `runKept` calls `Manager.use`.
5. `keptFor` takes the place in `record.connGate`. The record has no connection, thus `keptFor` calls `openKept`.
6. `openKept` calls `Engine.Exec` with `/.boxfork/guest serve`. The engine starts the helper in the container.
7. The helper sends a `FrameHello` frame. `openKept` waits a maximum of `keptHello` for it.
8. `openKept` makes a `cmdConn` and starts the goroutine `cmdConn.read`. `keptFor` puts the connection in `record.conn`.
9. `cmdConn.run` gives the command a number and sends one `FrameSpec` frame with the `RunSpec` as JSON.
10. In the helper, `runServe` reads the frame. `start` starts the command in a new session.
11. The helper sends `FrameStarted`, then `FrameStdout` and `FrameStderr` frames, then `FrameExit`. Each frame carries the number of the command.
12. `cmdConn.read` adds the output to the `keptRun` of that number, up to the limit. At `FrameExit` it closes the channel `done`.
13. `cmdConn.run` returns the `Result`. `runKept` calls the `done` function of `use`.
14. The daemon sends status 200 and the result as JSON.

### Run a command: the next commands

A next command uses the connection that is already open, so the daemon sends one frame and the engine starts no process.

The steps are the same, but steps 6 to 8 do not occur: `keptFor` finds a connection in `record.conn` that `cmdConn.usable` accepts, and returns it.
The daemon sends one frame, and the helper starts the command.
Many commands can run at the same time on one kept connection, because each frame carries the number of its command.

These times are from the test machine (Docker with gVisor, 30 rounds each).
The first command in a sandbox took a median of 17 ms, and the next commands took a median of 4 ms.
A command on a connection of its own took a median of 13 ms.

```mermaid
sequenceDiagram
    participant C as Client
    participant M as sandbox.Manager
    participant K as cmdConn
    participant E as Engine
    participant H as Helper in serve mode
    C->>M: exec, not streamed (Run, runKept)
    M->>M: use, then keptFor
    opt the record has no usable connection
        M->>E: Exec guest serve
        E->>H: start helper
        H-->>K: FrameHello
    end
    M->>K: run
    K->>H: FrameSpec with number n
    H->>H: start the command
    H-->>K: FrameStarted n
    H-->>K: FrameStdout n, FrameStderr n
    H-->>K: FrameExit n
    K-->>M: Result
    M-->>C: 200 and the result as JSON
    Note over K,H: The connection stays open for the next command
    Note over M,K: Sweep closes it after ConnectionIdle without a command
```

The kept connection ends in these cases:

- `Sweep` calls `closeIdleConns` each second. `cmdConn.closeIfIdle` closes a connection that ran no command for `Config.ConnectionIdle`.
- `forget` calls `dropConn` when the sandbox goes.
- `keptFor` closes a connection that belongs to an old container, after a suspend and a wake.
- The helper does not take a frame in `keptStall`. `cmdConn.send` ends the connection.
- The helper sends a frame that is not correct. `cmdConn.read` ends the connection.
- On Kubernetes, `Engine.Exec` ends the stream of the connection when the sandbox moves to a different node. See "The API service during a move" in [internals/kubernetes.md](internals/kubernetes.md#the-api-service-during-a-move).

A program in the sandbox can stop the helper, and then the helper sends nothing for a new command.
After `keptStall`, `cmdConn.run` returns an error, retires the connection and sends `FrameClose` for the command.
A retired connection gets no new command, so the next command opens a new connection.
Time in which the engine freezes the sandbox, for a snapshot or a pause, does not count. See [internals/kept-connection.md](internals/kept-connection.md#freezes).

In these cases, the daemon does not use the kept connection and runs the command on a connection of its own:

- `keptFor` returns no connection. One cause is a helper from an older build that has no `serve` mode, and `keptFor` then sets `record.noConnIn`.
- The last open of a connection failed less than `keptRetry` ago, or the engine freezes the sandbox now.
- The connection ended two times before the helper got the command.
- The kept connection is off, or the input is too large.

`Manager.Run` then calls `Manager.Exec`, the same function that a streamed command uses, and collects the output.

### Run a streamed command

A streamed command sends its output to the client while it runs. It uses a connection of its own and has no limit on its output.

Source: `Manager.Exec` in [internal/sandbox/run.go](../internal/sandbox/run.go), `runCmd` in [internal/guest/run.go](../internal/guest/run.go), `Server.exec` in [internal/api/server.go](../internal/api/server.go).

1. The client sends the exec request with `"stream": true`. `Server.exec` calls `Manager.Exec`.
2. `Exec` calls `use`. Then it calls `Engine.Exec` with `/.boxfork/guest run`.
3. `released` connects the close of the stream to the `done` function of `use`.
4. `Exec` sends one `FrameSpec` frame. In the helper, `runCmd` calls `start`.
5. `Server.exec` sends status 200 with the content type `application/x-ndjson`.
6. `Server.exec` reads each event with `Process.Next` and writes it as one line of JSON. It flushes each line.
7. The events are `started`, `stdout`, `stderr` and `exit`. The output data is base64 text in the JSON.
8. If the stream breaks after the status line, the daemon sends an event of type `error`.
9. If the client goes away, `context.AfterFunc` closes the stream. The helper then kills the process group with `SIGKILL`.

The daemon does not limit the output of a streamed command.
The command stops at its end, at its own timeout (`RunSpec.TimeoutMS`) or when the client closes the connection.

### Open a terminal in a sandbox

A terminal session is the one path that does not use the helper for the program. The engine starts the program, and the daemon carries bytes both ways.
A session runs with a terminal in the sandbox or without one; the field `tty` of the request says which.

Source: [internal/sandbox/shell.go](../internal/sandbox/shell.go), [internal/api/shell.go](../internal/api/shell.go), `Docker.ExecTTY` and `Docker.ExecPipes` in [internal/engine/docker.go](../internal/engine/docker.go).
[decisions.md](decisions.md) record 24 gives the reasons.

1. The client sends `POST /v1/sandboxes/{id}/shell` with the headers `Connection: Upgrade` and `Upgrade: boxfork-shell`.
2. `Server.shell` reads the headers. Without them it answers 400 with `upgrade_required` and starts nothing.
3. `Server.shell` reads the body and refuses a size that is not a size of a terminal.
4. `Server.shell` calls `Manager.Shell`. That asks the engine whether it holds sessions at all (`engine.NoSessions`) and then calls `use`.
   A suspended sandbox wakes here. An engine without sessions refuses before that.
5. `Shell` calls `Engine.ExecTTY` with the size, or `Engine.ExecPipes` for a session without a terminal.
   Without a program it uses `shellArgv`, which hands the terminal to `bash` where the image has it.
6. `Docker.ExecTTY` creates the exec with `Tty` and `ConsoleSize`, starts it on a hijacked connection, and then calls `POST /exec/{id}/resize`.
   The resize is necessary: Docker with gVisor gave the terminal no size from the exec alone.
   A resize that fails after the process started gives `engine.ErrSessionStarted`, and `Manager.Shell` then sends the hangup.
7. `Docker.ExecPipes` creates the exec without `Tty`. The engine then puts the two outputs on one stream, with a header on each chunk.
   `ExecStream.Next` gives one chunk at a time with the output it came from, in the order the engine sent them.
8. `lease.attach` ties the stream to the lease. A reset then cuts the session, and the close of the stream ends the lease.
   `Shell` then records the session under the lock that `EndSessions` takes for its list.
   It reads the state of the stop again under that lock, so a session is refused or known.
   A stop that comes while the engine starts the program thus misses none.
9. `Server.shell` takes the connection with `http.Hijacker` and writes `101 Switching Protocols`.
   A failure of either sends the hangup: the client cannot learn that the session started.
10. One goroutine reads the frames of the client and writes them to the program, in the order they came.
    A resize frame calls `Shell.Resize` in that same goroutine.
    Thus nothing of the input is dropped.
    A program that does not read its input stops the reading of the connection.
11. The handler reads what the program writes in one loop.
    It sends each piece as a data frame or an error frame.
    One reader carries both outputs, so neither can hold the other up.
    A session that closes frees that reader.
12. `Shell.Ended` says whether the sandbox or the daemon is what ended the session. If it is, the client gets no exit frame.
    A stream of the engine that was cut gets no exit frame either: `chunks.next` says `io.ErrUnexpectedEOF` when the stream ends with bytes of a chunk still owed.
    The daemon then does not know how the program ended, and it sends the hangup.
13. Else `Shell.Wait` asks the engine for the exit code, for a maximum of five seconds.
    The handler then sends the exit frame.
    A status that does not come is no end. The handler sends the hangup.
    A program that closed its outputs can still run.
14. `endStream` closes the write half of the connection and then the session, which frees the reader.
    It then reads away what the client still sends, so that the close is not a reset.

A terminal has one stream in each direction, so the engine sends the bytes with no header: `Docker.ExecTTY` does not use `demux`.
If the client goes away, the handler calls `Shell.HangUp`.
The engine keeps the terminal of the exec open after the daemon closes its connection to it, so nothing in the sandbox sees a hangup.
`HangUp` thus runs one command in the sandbox, through the helper, that sends `SIGHUP` to each process with the session's `BOXFORK_SESSION`.
The helper does that work itself (`guest hangup`), so the image needs no program for it.


`Manager.EndSessions` does the same for each open session when the daemon stops, and the daemon opens no session from then on.

The daemon hangs up only the sessions that it knows. A start of the daemon sends no hangup.
Two limits come with that. After a daemon that was killed, and not stopped, the program of an open session runs on.
The timeout of the sandbox is what ends it then.

A job that a session left in the background keeps the mark of that session.
The daemon never signals such a job. It is work that a user meant to leave running.

### Read a file

To read a file, the daemon starts the helper in `fs` mode. The helper sends a header line and then the bytes, and the daemon copies the bytes to the client.

Source: [internal/sandbox/files.go](../internal/sandbox/files.go), [internal/guest/fs.go](../internal/guest/fs.go).

1. The client sends `GET /v1/sandboxes/{id}/files?path=<path>`. `Server.readFile` calls `Manager.ReadFile`.
2. `fsOp` calls `use`. Then it calls `Engine.Exec` with `guest fs <spec>`.
3. The spec is one argument: the `FSSpec` as JSON in base64 (`guest.EncodeFSSpec`).
4. In the helper, `fsRead` makes sure that the path is a regular file.
5. The helper writes one header line, an `FSHeader` as JSON with the size and the mode. Then it writes exactly that number of bytes.
6. In the daemon, `answer` reads the header line. It reads a maximum of `maxAnswer` bytes for this line.
7. An error header becomes an `FSError`. `Server.writeErr` changes its code to an HTTP status with the table `fsStatus`.
8. `Server.readFile` sets `Content-Length` and `X-Boxfork-Mode`. It copies the bytes to the client.
9. `FileReader.Close` closes the stream, and that calls the `done` function of `use`.

If the copy stops early, the client gets fewer bytes than `Content-Length`, and that is how it knows that the file is not complete.

### Write a file

The helper writes the bytes to a temporary file and renames it at the end, so that a file appears complete or not at all.

1. The client sends `PUT /v1/sandboxes/{id}/files?path=<path>` with the bytes as the body. The parameter `mode` is optional.
2. `Server.writeFile` puts the limit `Server.MaxUpload` on the body and calls `Manager.WriteFile`.
3. `fsOp` starts `guest fs` with the operation `write`.
4. `WriteFile` reads the body in pieces of 256 KiB. It sends each piece as a `FrameStdin` frame.
5. At the end of the body, `WriteFile` sends `FrameStdinEOF`.
6. In the helper, `fsWrite` writes the pieces to a temporary file `.boxfork-write-*` in the directory of the target.
7. After `FrameStdinEOF`, the helper sets the mode and renames the temporary file to the target.
8. The helper answers with a header line that has the size. The daemon returns the path and the size as JSON.

If the body stops before `FrameStdinEOF`, the helper removes the temporary file.

The other file operations (`Stat`, `ListDir`, `Mkdir`, `Remove`, `Rename`) use `Manager.simple`, which starts `guest fs`, reads the header line and closes the stream.
All file operations use a connection of their own, not the kept connection.

### Snapshot

A snapshot saves the files of a sandbox as an image of the engine. The daemon records the ID before the commit, so that a crash cannot leave an image that nobody deletes.

Source: `Manager.snapshot` in [internal/sandbox/snapshot.go](../internal/sandbox/snapshot.go).

1. The client sends `POST /v1/sandboxes/{id}/snapshot`. `Server.snapshot` calls `Manager.Snapshot`.
2. With `Manager.mu` locked, `snapshot` refuses if `Manager.noSnapshots` is set or if the limit `Config.MaxSnapshots` is full.
3. `snapshot` makes an ID with the prefix `snap_`. It puts the ID in `Manager.trash` with the zero time and in `Manager.committing`.
4. `snapshot` writes the state file. This write is before the engine call.
5. `snapshot` locks `record.opMu`. `wakeLocked` wakes the sandbox if it is suspended.
6. `Engine.Commit` saves the files of the container as the image `boxfork-snapshot:<ID>`. The engine pauses the container during the commit.
7. `snapshot` unlocks `record.opMu`.
8. On success, `snapshot` removes the ID from `trash`, adds the record to `Manager.snaps` and writes the state file.
9. On failure, `snapshot` sets the time of the `trash` entry to the current time. `emptyTrash` then deletes the image.

Step 3 is a defence against lost files. If the daemon stops during the commit, the next start finds the ID in `discarded` and deletes the image.
The engine can complete a commit after the daemon stopped to wait, so `emptyTrash` deletes the image again on each pass for `trashGrace` (one hour).

The context of the commit is not the context of the request (`context.WithoutCancel`), and it has a timeout of 15 minutes.
The snapshot record lists the paths that are not in the snapshot (`excluded`):

- the directories that the image keeps in volumes of its own
- the paths where the sandbox has volumes mounted

### Fork

A fork makes a temporary snapshot and creates each copy from it. The copies stay hidden until all of them exist, so the client gets all copies or none.

Source: `Manager.Fork` in [internal/sandbox/snapshot.go](../internal/sandbox/snapshot.go).

1. The client sends `POST /v1/sandboxes/{id}/fork` with a count. `Server.fork` calls `Manager.Fork`.
2. `Fork` refuses a count that is not from 1 to `MaxFork`.
3. `Fork` builds one `CreateRequest` from the record: CPUs, memory, network, metadata and the same volumes.
4. If the request has no `gpu` field, each copy gets the original's `record.Want`: count, model and memory ([snapshot.go](../internal/sandbox/snapshot.go)).
5. A record from an earlier build has no request. Its copies get the same number of GPUs only.
6. `Fork` calls `snapshot` with `temporary` set. The new snapshot record starts with one user in `refs`: the fork.
7. `Fork` puts the snapshot ID in `Manager.forks`.
8. `Fork` calls `Manager.Create` for each copy, with a maximum of `forkParallel` at one time.
9. Each copy gets the `Fork` mark in its record. `Get` and `List` do not show a record with this mark.
10. After all creates, `Fork` removes the ID from `Manager.forks`.
11. If all creates were good, `Fork` clears the `Fork` mark of all copies and writes the state file one time.
12. If one create or the write fails, `Fork` kills all copies and returns the error.
13. `unrefSnapshot` removes the user that the fork held. The daemon deletes a temporary snapshot that has no user.

The result is all copies or no copy, also after a crash.
If the daemon stops during a fork, the copies have the `Fork` mark in the state file.
After the start, `Manager.forks` is empty, so `Sweep` removes each record that has a `Fork` mark with no fork in progress.

The copies have the files of the original, but not its processes.
They mount the same volumes as the original, not copies of the volumes.
The temporary snapshot stays until the last copy goes.

### Pause and resume

A pause freezes all processes of a sandbox and stops its timeout clock, and a resume continues them. The memory stays.

Source: `Manager.setPaused` in [internal/sandbox/manager.go](../internal/sandbox/manager.go).

1. The client sends `POST /v1/sandboxes/{id}/pause` or `.../resume`. The handler calls `Manager.Pause` or `Manager.Resume`.
2. `setPaused` makes a context that is not the context of the request, with a timeout of one minute.
3. `setPaused` locks `record.opMu`. `wakeLocked` wakes the sandbox if it is suspended.
4. If the record already has the state that the client wants, `setPaused` returns the sandbox.
6. `setPaused` calls `Engine.Pause` or `Engine.Unpause` without `Manager.mu`.
7. If the engine returns an error, `setPaused` calls `Engine.Inspect`. If the container has the wanted state, the operation is good.
8. `markPaused` sets the state `paused`, moves the time that is left to `RemainingNS` and clears `ExpiresAt`.
9. `markResumed` sets the state `running` and makes a new `ExpiresAt` from `RemainingNS`.
10. `setPaused` writes the state file.

The timeout clock stops while a sandbox is paused, and a paused sandbox refuses commands and file operations with the error code `sandbox_paused`.
A resume of a suspended sandbox wakes it, so a client can use a resume to make a suspended sandbox ready before its next command.

### Idle suspend and wake

A suspend gives back the container and the GPUs of an idle sandbox. The daemon saves the files, removes the container, and starts a new one at the next use.

Source: [internal/sandbox/suspend.go](../internal/sandbox/suspend.go).

A sandbox has an idle time in `SuspendAfterSeconds`, and zero means that the daemon never suspends it.
The value comes from the create request, or from `--gpu-idle-suspend` for a sandbox with a GPU.
`Manager.idle` says that a sandbox is idle when all of these are true:

- the idle time is above zero and the state is `running`
- the image keeps no directory in a volume of its own (`UnsavedPaths` is empty)
- `leases` is empty
- the time after `lastUsed` is not less than the idle time

The suspend saves the files and writes the state file before it removes the container:

1. The loop in `Manager.Watch` calls `Reclaim` each 2 seconds. `Reclaim` collects the idle sandboxes and calls `suspend` for each.
2. `suspend` tries to lock `record.opMu` with `TryLock`. If it cannot, it stops for this pass.
3. `suspend` stops if the image of the container has `MaxLayers` layers or more.
4. `suspend` runs `guest procs`. The helper counts the processes, but not process 1, itself and a helper in `serve` mode.
6. If the count is not zero, `suspend` sets `lastUsed` to the current time and stops.
7. `suspend` sets the state `suspended`. A new command now waits in `wake` for `record.opMu`.
8. `suspend` calls `snapshot` with `temporary` and `held` set. The engine commits the files.
9. `suspend` sets `Disk` to the snapshot ID, clears `ContainerID` and writes the state file.
10. `suspend` calls `Engine.Remove` for the container.
11. `suspend` calls `Allocator.Release`, clears the GPUs of the record and writes the state file again.
12. `suspend` removes one user from the snapshot that was the `Disk` before.

The write in step 8 is before the removal in step 9.
If the daemon stops between the two steps, the next start finds a suspended record and removes the container as a leftover.
If a step before step 9 fails, the sandbox continues to run in its container.
If the removal in step 9 fails, the sandbox stays suspended and the container goes to `Manager.orphans`.

The wake starts a new container from the saved files when a client uses the sandbox again:

1. A command, a file operation, a snapshot, a fork, a pause or a resume arrives for the suspended sandbox.
2. `use` calls `wake`. `wake` locks `record.opMu`, and thus waits for a suspend that is in progress.
3. `wakeLocked` returns an error if an old container of the sandbox is in `Manager.orphans`.
4. `wakeLocked` calls `boot` with the image of the `Disk` snapshot and with the GPU request in `record.Want`.
6. `boot` does the same steps as for a create. It uses `Engine.LocalImage`, thus the engine pulls nothing.
7. `wakeLocked` sets the state `running`, the new `ContainerID` and the new GPUs. It writes the state file.
8. If the write fails, `wakeLocked` puts the record back to `suspended` and calls `discard` for the new container.
9. `use` goes around its loop again and now finds a sandbox that runs.

A wake keeps the ID, the files and the volumes of the sandbox, but not the processes.
The sandbox can get different GPUs, or no wake at all if no GPU is free (`gpu_unavailable`).
If a volume of the sandbox is gone, the wake fails with `sandbox_stuck` and the sandbox stays suspended.

```mermaid
sequenceDiagram
    participant C as Client
    participant M as sandbox.Manager
    participant S as State file
    participant E as Engine
    participant G as gpu.Allocator
    Note over M: Reclaim, each 2 seconds
    M->>M: idle and TryLock opMu
    M->>E: Exec guest procs
    E-->>M: 0
    M->>M: state = suspended
    M->>E: Commit to a temporary snapshot
    M->>S: save Disk, no ContainerID
    M->>E: Remove the container
    M->>G: Release the GPUs
    M->>S: save
    Note over C,M: Later
    C->>M: exec
    M->>M: use, wake, lock opMu
    M->>G: Allocate
    M->>E: Create from the snapshot image, CopyIn, Start
    M->>E: Exec guest version
    M->>S: save state = running, new ContainerID
    M->>E: Exec for the command
    M-->>C: result
```

### Kill

A kill removes the container first and the record after, so if the engine cannot remove the container, the sandbox stays.

Source: `Manager.Kill`, `remove`, `forget` in [internal/sandbox/manager.go](../internal/sandbox/manager.go).

1. The client sends `DELETE /v1/sandboxes/{id}`. `Server.kill` makes a context that is not the context of the request.
2. `Manager.Kill` returns `ErrNotFound` for a waiting sandbox or a fork copy. A client cannot see these.
3. `remove` sets `record.dying` with `Manager.mu` locked. For a suspended sandbox, it first locks `record.opMu`.
4. `remove` calls `Engine.Remove`. The engine kills the container and deletes it.
6. If the engine returns an error, `remove` clears `dying` and returns the error. The sandbox stays.
7. `forget` deletes the record from `Manager.boxes`, calls `dropConn` and writes the state file.
8. `forget` calls `Allocator.Release`, unless a container of the sandbox is in `Manager.orphans`.
9. `forget` calls `unrefSnapshot` for the `Snapshot` and the `Disk` of the record.
10. The daemon sends status 204.

A command that runs in the sandbox loses its connection when the container goes.
`Manager.cutOff` changes this error to `ErrNotFound`, because the record is gone or has `dying` set.

### Timeout

A timeout is a kill that `Sweep` does when the time in `ExpiresAt` is over. Thus a sandbox that a client forgets does not stay.

Source: `Manager.Sweep` and `remove` in [internal/sandbox/manager.go](../internal/sandbox/manager.go).

1. `Create` or `handOut` sets `ExpiresAt` from the timeout of the request or from `Config.DefaultTimeout`.
2. The client can set a new timeout with `POST /v1/sandboxes/{id}/timeout` (`Manager.SetTimeout`). Zero means no timeout.
3. The loop in `Manager.Watch` calls `Sweep` each second.
4. `Sweep` collects the IDs with an `ExpiresAt` that is not in the future.
6. `Sweep` calls `remove` with `onlyExpired` set for each ID, in the sequence of the IDs.
7. `remove` reads `ExpiresAt` again with `Manager.mu` locked. A timeout that the client extended a moment before stays valid.
8. The other steps are those of a kill.

A paused sandbox has no `ExpiresAt`, so it does not time out, but a suspended sandbox keeps its `ExpiresAt` and can time out.
A waiting sandbox has no timeout.

### A container that stops by itself

The engine can kill a container, for example when it uses too much memory. Thus the daemon compares its records with the engine and removes each record that lost its container.

Source: `Manager.Reconcile`, `reap` and `syncPaused` in [internal/sandbox/manager.go](../internal/sandbox/manager.go).

`Reconcile` runs each 20 seconds and compares the records with `Engine.List`.
For a record with no container that runs, `reap` asks `Engine.Inspect` again, removes the container and calls `forget`.
For a record that disagrees with its container about pause, `syncPaused` corrects the record.
A command or a pause can also find the loss earlier: `engineErr` calls `forget` when the engine says that the container does not exist.

## States of a sandbox

A sandbox has three states and three marks. Use the diagram and the table to find the function that causes each change.

The field `State` of a record has three values: `running`, `paused` and `suspended` ([internal/sandbox/manager.go](../internal/sandbox/manager.go)).
A record can also have marks that hide it from the clients:

- `Pool`: the sandbox is a waiting sandbox. Its state is `running`.
- `Fork`: the sandbox is a copy of a fork that is not complete. Its state is `running`.
- `dying`: the daemon removes the container at this moment. This mark is only in memory.

```mermaid
stateDiagram-v2
    [*] --> running: Create
    [*] --> waiting: fillOne
    [*] --> copy: Fork starts
    waiting --> running: handOut
    waiting --> [*]: drainPools
    copy --> running: Fork completes
    copy --> [*]: Fork fails or Sweep
    running --> paused: Pause
    paused --> running: Resume
    running --> suspended: suspend
    suspended --> running: wakeLocked
    running --> [*]: Kill, timeout, reap
    paused --> [*]: Kill, reap
    suspended --> [*]: Kill, timeout
```

In the diagram, `waiting` is `running` with the `Pool` mark and `copy` is `running` with the `Fork` mark.

| From | To | Who causes it | Function |
|---|---|---|---|
| none | `running` | A client creates a sandbox and no waiting sandbox agrees. | `Manager.Create`, `boot` |
| none | `running` with `Pool` | The pool loop fills a pool. | `fillOne`, `Manager.Create` |
| `running` with `Pool` | `running` | A client creates a sandbox that agrees with the pool. | `fromPool`, `handOut` |
| `running` with `Pool` | removed | The pool is gone or too large, the `Setup` mark is old, or the container does not run. | `drainPools`, `remove` |
| none | `running` with `Fork` | A client forks a sandbox. | `Manager.Fork`, `Manager.Create` |
| `running` with `Fork` | `running` | All copies of the fork exist. | `Manager.Fork` |
| `running` with `Fork` | removed | One copy failed, or the daemon stopped during the fork. | `Manager.Fork`, `Sweep`, `remove` |
| `running` | `paused` | A client pauses the sandbox. | `Manager.Pause`, `setPaused`, `markPaused` |
| `paused` | `running` | A client resumes the sandbox. | `Manager.Resume`, `setPaused`, `markResumed` |
| `running` or `paused` | the state of the container | The record and the engine disagree about pause. The engine wins. | `syncPaused`, and `New` at the start |
| `running` | `suspended` | The reclaim loop finds the sandbox idle with no processes. | `Reclaim`, `suspend` |
| `suspended` | `running` | A client uses the sandbox: command, file operation, snapshot, fork, pause or resume. | `use`, `wake`, `wakeLocked` |
| `suspended` | `paused` | A client pauses a suspended sandbox. The daemon wakes it and then pauses it. | `setPaused` |
| `suspended` with a container | `running` | The daemon stopped during a suspend, before the record lost its container. | `New` |
| `running`, `paused` or `suspended` | removed | A client kills the sandbox. | `Manager.Kill`, `remove`, `forget` |
| `running` or `suspended` | removed | The timeout is over. | `Sweep`, `remove` |
| `running` or `paused` | removed | The container stopped or is gone. | `Reconcile`, `reap`, `engineErr`, `forget` |
| `running` | removed | The client went away before it got the ID of its new sandbox. | `Server.unheard` |
| all | removed | At the start, the container of the record is gone, or its GPUs belong to another sandbox. | `New` |

## Data that the daemon keeps

The daemon keeps its records in memory and copies them to one JSON file, and the engine keeps the containers, the images and the volumes. This section tells you which data is where, and what a restart keeps.

### The records

The `Manager` keeps three maps of records in memory ([internal/sandbox/manager.go](../internal/sandbox/manager.go)), and the state file has a copy of the fields that have a JSON name.

| Record | Map | Fields in the state file | Fields only in memory |
|---|---|---|---|
| sandbox (`record`) | `Manager.boxes` | The public `Sandbox` fields: `id`, `image`, `state`, `isolation`, `cpus`, `memory_mb`, `gpus`, `network`, `metadata`, `created_at`, `gpu_verified`, `suspend_after_seconds`, `unsaved_paths`, `volumes`, `snapshot`, `expires_at`, `workdir`. The internal fields: `container_id`, `fork`, `pool`, `setup`, `remaining_ns`, `disk`, `gpu_request`, `layers`. | `dying`, `draining`, `claimed`, `suspendAsked`, `tooDeep`, `leases`, `resetDone`, `lastUsed`, `conn`, `noConnIn`, `openFailed`, `frozen`, `thawedAt`, and the locks `opMu` and `connGate` |
| snapshot (`snapRecord`) | `Manager.snaps` | `id`, `sandbox_id`, `image`, `metadata`, `created_at`, `temporary`, `excluded_paths` | `refs`, `dying` |
| pool (`poolRecord`) | `Manager.pools` | `id`, `image`, `snapshot`, `size`, `cpus`, `memory_mb`, `network`, `created_at`, `ready`, `last_error` | `filling`, `retryAt`, `dying` |

The daemon keeps no record for a volume: the engine keeps the volumes, and the daemon finds them by their labels ([internal/sandbox/volume.go](../internal/sandbox/volume.go)).
Thus a lost state file loses no volume.

A record does not contain the environment variables of a sandbox, because they can be secrets.
The daemon gives them to the engine at the create and does not keep them.

### The state file

The state file lets a restarted daemon find its sandboxes, snapshots and pools again. The daemon writes the full file after each change.

Source: [internal/sandbox/state.go](../internal/sandbox/state.go).

The state file is `state.json` in the data directory of the daemon, which is the value of `--data-dir`.
`client.DefaultDataDir` gives the default:

- the value of `BOXFORK_DATA_DIR`, if it is set
- `/var/lib/boxfork` for the user root
- `.boxfork` in the home directory for other users

The file is one JSON object (`stateFile`) with these fields:

| Field | Contents |
|---|---|
| `version` | The number 1. `loadState` does not read this number at this time. |
| `sandboxes` | All sandbox records, in the sequence of their IDs. Waiting sandboxes and fork copies are in this list. |
| `snapshots` | All snapshot records, temporary snapshots also. |
| `pools` | All pool records. |
| `discarded` | The map `Manager.trash`: snapshot IDs with images that the daemon must delete, each with a time. The zero time means that a commit was in progress. |

`Manager.save` writes the full file each time, and the caller holds `Manager.mu`, so the file always shows one consistent set of records.
`save` writes a temporary file `.state-*` in the same directory, calls `Sync`, and renames it to `state.json`.
After a crash, the file is the old version or the new version, never a part of one.
`save` makes the directory with mode 0700.

The daemon writes the state file after each change of a field that is in the file.
The table shows each caller of `save` and what occurs if the write fails.

| Caller | When | If the write fails |
|---|---|---|
| `New` | At the end of the start | The daemon does not start. |
| `Create` | After `boot`, when the record goes into `Manager.boxes` | The record is removed, `discard` removes the container and the create fails. |
| `handOut` | A waiting sandbox goes to a client | The record gets its old values and the create fails. |
| `wakeLocked` | After the new container runs | The record goes back to `suspended`, `discard` removes the new container and the wake fails. |
| `suspend`, first write | Before the removal of the container | The sandbox continues to run. The new snapshot loses its user. |
| `suspend`, second write | After the release of the GPUs | The daemon writes an error in its log. Memory is correct. |
| `snapshot`, first write | Before the commit | The snapshot fails. The engine saved nothing. |
| `snapshot`, second write | After the commit | The snapshot fails. The ID goes to `trash` and `emptyTrash` deletes the image. |
| `Fork` | When all copies lose their `Fork` mark | The copies get the mark back, the daemon kills them and the fork fails. |
| `SetPool`, `resize`, `DeletePool` | A pool changes | The change is undone in memory and the request fails. |
| `forget`, `setPaused`, `SetTimeout`, `syncPaused`, `dropSnapshot`, `forgetLostSnapshot`, `emptyTrash`, `checkSnapshots` | The change is already real in the engine or has no undo | The daemon writes an error in its log and continues. Memory is correct, and the next good write puts the file in line. |

### Data that is only in memory

Some data is not in the state file, because the daemon builds it again after a start or does not need it after a start.

| Data | Where | After a start |
|---|---|---|
| `Manager.pending`, `snapsPending`, `volPending`, `volDeleting` | Counts and marks for operations in progress | Empty. No operation is in progress. |
| `Manager.forks` | Forks in progress | Empty. `Sweep` removes the copies that have a `Fork` mark. |
| `Manager.committing` | Commits in progress | Empty. The IDs are in `discarded` with the zero time, and `New` gives them the current time. |
| `Manager.orphans` | Containers that the engine did not remove, with the owner of their GPUs | Empty. `New` finds these containers again by their labels. |
| `Manager.noSnapshots` | The reason why snapshots do not work, or empty | `CheckSnapshots` does the check again. |
| `Manager.setup` | The mark from `setupOf` | `New` calculates it again. |
| `record.leases`, `record.lastUsed` | Use of a sandbox | Each sandbox counts as used at the moment of the start. |
| `record.conn` | The kept connection | No connection. The next command opens one. |
| `snapRecord.refs` | The number of users of a snapshot | `New` counts the sandboxes that use each snapshot. |
| `Allocator.owner` | Which sandbox holds which GPU | `New` calls `Allocator.Restore` for each GPU record. |
| `Allocator.suspect` | GPUs that a sandbox did not see | Empty. |
| `metadataGuard.blocked`, `tried` | The result of the last firewall pass | `metadataGuard.start` sets the rules again. |

### What the engine holds

The daemon marks all that it makes in the engine with a name and labels, so that it can find them after a start.

| Object | Name | Labels and options | Source |
|---|---|---|---|
| container of a sandbox | `boxfork-<sandbox ID>` | `boxfork.managed=true`, `boxfork.id=<sandbox ID>`, `boxfork.gpus=<UUIDs with commas>` (empty without GPUs) | `boot` |
| trial container for the runtime | `boxfork-probe-<ID>` | `boxfork.managed=true`, `boxfork.id=probe` | `tryRuntime` |
| trial containers for the snapshot check | `boxfork-check-<ID>` | `boxfork.managed=true`, `boxfork.id=check`, `boxfork.gpus=` | `checkSnapshots` |
| snapshot image | `boxfork-snapshot:<snapshot ID without snap_>` | The daemon sets no label on an image. The code comments in `New` and `boot` say that an image from a commit carries the labels of its container. | `snapshotRef`, `Engine.Commit` |
| volume | `boxfork-vol-<name>` | `boxfork.managed=true`, `boxfork.volume=<name>` | `createVolume` |
| network | `boxfork` | `boxfork.managed=true`, driver `bridge`, option `com.docker.network.bridge.enable_icc=false` | `Docker.EnsureNetwork` |

`boot` sets all three labels on each container because of the snapshot image: a copy must not get the GPU label of the original.

The daemon does not trust the label filter of the engine, so `Docker.List` and `Docker.Volumes` examine the labels again.
`New` removes only a container that carries the label and a name that starts with `boxfork-`.
`engineVolume` accepts only a volume with the two labels and the correct name.

With `--isolation process` there is no engine, so the engine of that mode holds the same things itself.
The directory `process` of the data directory holds each of them.
These are a record for each sandbox, the folder of each sandbox, the snapshots and the volumes.
A snapshot there is a copy of a folder, and a volume is a folder of the machine.
The daemon reads those records at its next start and keeps each sandbox whose first process still runs.

At that start the daemon sends `SIGCONT` to each sandbox that it keeps and that the user did not pause.
So a daemon killed in the middle of a snapshot leaves no sandbox stopped, and a paused sandbox stays paused.
A snapshot whose copy is gone is not found, so step 8 below drops its record.
A snapshot copies the folder beside its place, and moves it there when the copy is complete.
The daemon deletes a copy that a killed daemon left incomplete.
Section 10b of [scripts/proof/process.sh](../scripts/proof/process.sh) kills the daemon in these moments.

### What the daemon does at its start

At its start, the daemon compares the state file with the engine. It keeps the records that agree with the engine and removes the leftover containers. Thus the sandboxes continue to run across a restart of the daemon.

Source: `serve` in [cmd/boxfork/main.go](../cmd/boxfork/main.go), `New` in [internal/sandbox/manager.go](../internal/sandbox/manager.go).

1. `serve` reads the flags and the TLS files. `engine.NewDocker` makes the engine client, and `Engine.Info` makes sure that the engine answers.
2. `sandbox.Detect` selects the isolation. If the engine lists `runsc`, `tryRuntime` starts one trial container with it.
3. `gpu.NewAllocator` reads the GPUs one time with `nvidia-smi`. With zero GPUs, the daemon has no GPU allocator.
4. `loadKey` reads the API key from the file `api-key`, or makes a new key.
6. `sandbox.New` starts. `ensureDefaultVolumes` makes each default volume that does not exist.
7. `loadState` reads the state file. A file that is not correct JSON stops the start.
8. `New` copies the `discarded` IDs to `Manager.trash`. An ID with the zero time gets the current time.
9. `New` keeps each snapshot record, unless `Engine.LocalImage` says that its image is gone.
10. `New` keeps each pool record, unless its snapshot is gone.
11. `New` gets the containers with the label `boxfork.managed=true` from `Engine.List`.
12. `New` keeps a suspended record with no container only if its `Disk` snapshot exists. It clears the GPUs of the record.
13. A record with the state `suspended` and a container becomes `running`.
14. `New` drops a record if its container is gone or does not run.
15. For a record with GPUs, `Allocator.Restore` gives the GPUs to the sandbox again.
16. `New` drops a GPU record if the machine has no GPUs now. It also drops the record if another sandbox holds one of its GPUs.
17. If the record and the container disagree about pause, `markPaused` or `markResumed` corrects the record.
18. `New` adds each kept sandbox as a user of its `Snapshot` and its `Disk` snapshot.
19. `New` removes each boxfork container that no kept record owns.
20. If a removal fails, the container goes to `Manager.orphans`. `Restore` holds the GPUs from its label `boxfork.gpus`.
21. `New` writes the state file. Then `sweepSnapshots` deletes the temporary snapshots with no user and the images in `trash`.
22. `Manager.CheckNetwork` makes the network `boxfork` and reads if the engine blocks traffic between sandboxes.
23. `metadataGuard.start` sets the firewall rules. `Manager.CheckSnapshots` does a snapshot of a trial container.
24. `serve` starts `Manager.Watch` and then the HTTP server.

To drop a record is to remove it from the list that the daemon keeps. A dropped record is not in the state file that step 20 writes.

When the daemon gets `SIGINT` or `SIGTERM`, `serve` stops the HTTP server with a limit of 5 seconds.
The daemon does not stop the sandboxes, and the next start finds them again with the steps above.

The daemon does not list the images of the engine at its start.
If you delete the state file, the containers go at the next start, but the volumes and the snapshot images stay in the engine.
The daemon then does not know those images.

## Concurrency model

Many requests and background loops change the records at the same time. Read this section before you add a lock or an engine call, because a wrong order can block all requests.

### The locks

`Manager.mu` protects all records, and a small number of other locks protect one sandbox, one connection or one other part.

| Lock | Where | What it protects |
|---|---|---|
| `Manager.mu` | [manager.go](../internal/sandbox/manager.go) | The maps `boxes`, `snaps`, `pools`, `orphans`, `trash`, `committing`, `forks`, `volPending`, `volDeleting`. The counts `pending` and `snapsPending`. The field `noSnapshots`. All fields of each record. The write of the state file. |
| `record.opMu` | [manager.go](../internal/sandbox/manager.go) | One operation at a time on the container of one sandbox: pause, resume, commit, suspend, wake, and the kill of a suspended sandbox. |
| `record.connGate` | [kept.go](../internal/sandbox/kept.go) | The open of the kept connection of one sandbox. One request opens the connection and the others wait, each until its context ends. It is a channel with one place. |
| `Manager.volMu` | [volume.go](../internal/sandbox/volume.go) | One create or delete of a volume at a time. |
| `cmdConn.mu` | [kept.go](../internal/sandbox/kept.go) | The commands on one kept connection (`runs`, `next`), `idleAt`, `retired`, and the close of the channel `ended`. |
| `MuxWriter.mu`, `FrameWriter.mu` | [proto.go](../internal/guest/proto.go) | One frame at a time on one stream. |
| `Allocator.mu` | [gpu.go](../internal/gpu/gpu.go) | The maps `owner` and `suspect`. |
| `metadataGuard.mu` | [metadata.go](../cmd/boxfork/metadata.go) | One pass over the firewall rules at a time. |
| `demux.mu` | [docker.go](../internal/engine/docker.go) | The buffer for the error output of one exec. |
| `Session.mu`, `Session.ownMu` | [session.go](../internal/mcp/session.go) | The sandboxes of one MCP session, and the start of the own sandbox of the session. These locks are in the MCP server process. |

`Manager.dnsWarned` is a `sync.Once`: the daemon writes the warning about name servers one time.

### The order of the locks

The code always takes the locks in the same order, so two operations cannot each wait for a lock that the other holds:

1. `record.opMu`, `record.connGate` or `Manager.volMu`
2. `Manager.mu`
3. `cmdConn.mu`

These rules follow from the code:

- A function never waits for `record.opMu`, `record.connGate` or `Manager.volMu` while it holds `Manager.mu`. It first releases `Manager.mu`.
- A function does not hold two of the locks of step 1 at the same time.
- A method of `cmdConn` never takes `Manager.mu`.
- The daemon does not hold `Manager.mu` when it calls the GPU allocator.
- A background loop uses `TryLock` on `record.opMu`. If an operation holds the lock, the loop tries again on its next pass.

The functions `suspend`, `reap`, `syncPaused` and `remove` with `onlyExpired` use `TryLock`.
Thus a long commit on one sandbox cannot stop the timeouts of the other sandboxes.

### What the daemon does outside the lock

The daemon makes no engine call and no helper exchange while it holds `Manager.mu`.
A pull or a commit can take minutes, and if the daemon held the lock for that time, all other requests waited.

Each operation uses the same pattern:

1. Lock `Manager.mu`. Read the record and do the checks.
2. Set a mark or a count that tells the other operations about this one. Unlock.
3. Call the engine.
4. Lock `Manager.mu` again. Make sure that `Manager.boxes[id]` is the same record and that it is not `dying`.
6. Write the result in the record, call `save` and unlock.

The marks and counts of step 2 are:

| Mark or count | Set by | Effect on other operations |
|---|---|---|
| `Manager.pending` | `Create`, `fromPool` | Counts against `MaxSandboxes` before the record exists. |
| `record.dying` | `remove` | The record is hidden. No operation starts on it. |
| `record.claimed` | `fromPool` | No other request gets this waiting sandbox, and `drainPools` does not remove it. |
| `record.draining` | `drainPools`, `fromPool`, `fillOne` | `waiting` does not return this sandbox. |
| `record.leases` | `use` | `idle` returns false. A reset cuts each lease on the old container. |
| `record.resetDone` | `Reset` | `use` waits. `forget` keeps the GPUs for the reset. `retryOrphans` does not release them. |
| `record.Fork` and `Manager.forks` | `Fork` | The copies are hidden, and `Sweep` does not remove them during the fork. |
| `snapRecord.refs` | `refSnapshot`, `snapshot` | `DeleteSnapshot` refuses with `in_use`. |
| `snapRecord.dying`, `poolRecord.dying` | `DeleteSnapshot`, `unrefSnapshot`, `DeletePool` | The object is hidden during its deletion. |
| `Manager.snapsPending` | `snapshot` | Counts against `MaxSnapshots` during the commit. |
| `Manager.committing` | `snapshot`, `checkSnapshots` | `emptyTrash` does not delete an image that the engine writes at this moment. |
| `Manager.volPending` | `holdVolumes` | `DeleteVolume` refuses a volume that a new sandbox mounts. |
| `Manager.volDeleting` | `DeleteVolume` | `holdVolumes` refuses a volume that the daemon deletes. |
| `poolRecord.filling` | `fillPass` | The pool loop does not start too many sandboxes. `DeletePool` of a snapshot pool waits for zero. |

The one input or output operation with `Manager.mu` held is the write of the state file.
The reason is that the file must show the same set of records that memory shows.
The cost is in [One JSON state file](#one-json-state-file).

Some operations must complete after the client goes away, so they use `context.WithoutCancel` and a timeout of their own:

- kill, in `Server.kill`
- pause and resume, in `setPaused`
- wake, in `wakeLocked`
- commit, in `snapshot`
- the removal of a container after a failed create, in `discard`
- the deletion of a pool, in `Server.deletePool`
- the open of the kept connection, in `openKept`

### The background loops

The background loops do the work that no request asks for: timeouts, idle connections, idle sandboxes, pools and the firewall.
`serve` starts `Manager.Watch` in one goroutine ([internal/sandbox/manager.go](../internal/sandbox/manager.go)), and `Watch` starts two more goroutines and then runs the sweep in its own loop.

| Loop | Period | Function | Work |
|---|---|---|---|
| sweep | 1 second | `Manager.Sweep` | `closeIdleConns` closes idle kept connections. Removes fork copies with no fork in progress. Kills the sandboxes with a timeout that is over. |
| reconcile | 20 seconds | `Manager.Reconcile` | `retryOrphans` tries the failed removals again. `sweepSnapshots` deletes temporary snapshots with no user and calls `emptyTrash`. `reap` and `syncPaused` put the records in line with the engine. |
| reclaim | 2 seconds | `Manager.Reclaim` | Suspends the idle sandboxes. |
| pools | A signal from `kickPools`, or 10 seconds | `Manager.WatchPools`, `FillPools` | `drainPools` removes waiting sandboxes that no pool keeps. `fillOne` starts the sandboxes that a pool needs. |
| metadata | 30 seconds | `metadataGuard.watch`, `again` | Sets the firewall rules again. Other software can clear them, and the network can get a new address range. |
| kept connection | No period: one goroutine for each connection | `cmdConn.read` | Reads the frames of the helper and gives them to their commands. |

The sweep and the reconcile run in the same goroutine, so they never run at the same time.
The reclaim has a goroutine of its own, because a suspend saves files and can take a long time.
The pool loop also has one, because the start of a sandbox takes time.
The comments in `Manager.Watch` give these reasons.

The HTTP server of Go starts one goroutine for each request.
`Fork` runs a maximum of `forkParallel` creates at one time, and `fillPass` runs a maximum of `poolParallel`.

## Limits and defences

Each row below gives a limit, the name in the code that sets it, and its value. Use the tables to find the name before you change a value.

### Limits in the manager

These limits control the sandboxes, the pools, the snapshots and the kept connection.

Source: [internal/sandbox](../internal/sandbox).

| Limit | Name | Value |
|---|---|---|
| Default image | `Config.DefaultImage`, `--default-image` | `ubuntu:24.04` |
| Default timeout of a sandbox | `Config.DefaultTimeout`, `--default-timeout` | 5 minutes |
| Maximum timeout of a sandbox | `Config.MaxTimeout`, `--max-timeout` | 0: no limit |
| Default CPUs | `Config.DefaultCPUs` | 2 |
| Default memory | `Config.DefaultMemoryMB` | 1024 MB, and 8192 MB for a sandbox with a GPU |
| Processes in one sandbox | `Config.PidsLimit` | 4096 |
| Size of `/dev/shm` | `ShmMB` in `boot` | Half of the memory |
| Maximum number of sandboxes | `Config.MaxSandboxes`, `--max-sandboxes` | 0: no limit. Waiting sandboxes and adopted sandboxes do not count. |
| Maximum number of kept snapshots | `Config.MaxSnapshots`, `--max-snapshots` | 0: no limit. Temporary snapshots do not count. |
| Maximum number of volumes | `Config.MaxVolumes`, `--max-volumes` | 0: no limit |
| Waiting sandboxes in all pools | `DefaultMaxPooled`, `--max-pooled` | 64. The flag value 0 means that the daemon keeps none. |
| Minimum idle time before a suspend | `MinSuspendAfter` | 10 seconds |
| Layers of an image that the daemon still suspends | `MaxLayers` | 100 |
| Copies in one fork | `MaxFork` | 64 |
| Creates at one time in one fork | `forkParallel` | 8 |
| Time that the daemon continues to delete a failed snapshot image | `trashGrace` | 1 hour |
| Creates at one time for the pools | `poolParallel` | 4 |
| Creates in one pass of the pool loop | `poolBatch` | 8 |
| Wait after a failed create for a pool | `poolRetry` | 30 seconds |
| Volumes that one sandbox mounts | `MaxMounts` | 16 |
| Length of a volume name | `volumeName` | 63 characters: lower-case letters, digits, `.`, `_`, `-` |
| Idle time of the kept connection | `DefaultConnectionIdle`, `--connection-idle` | 1 minute. The flag value 0 means no kept connection. |
| Input of a command on the kept connection | `keptStdin` | 1 MiB. A larger input uses a connection of its own. |
| Wait for the first frame of the helper in `serve` mode | `keptHello` | 15 seconds |
| Wait for the helper to take a frame or to answer a command | `keptStall` | 10 seconds |
| Answer line of a file operation | `maxAnswer` | 32 MiB |
| Answer line of `version`, `gpus`, `dns`, `own`, `procs` | `askAs` | 16 KiB |
| Wait for `version`, `dns`, `own`, `procs` | `probe`, `setDNS`, `giveVolumes`, `suspend` | 30 seconds |
| Wait for `gpus` | `checkGPUs` | 45 seconds |
| One piece of input or of an upload | `Process.Write`, `WriteFile`, `cmdConn.run` | 256 KiB |
| Time for a pause or a resume | `setPaused` | 1 minute |
| Time for a wake | `wakeLocked` | 5 minutes |
| Time for a commit | `snapshot` | 15 minutes |
| Time for the removal of a container after a failed create | `discard` | 30 seconds |
| Time for the removal of the container in a suspend | `suspend` | 1 minute |
| Time for the deletion of a snapshot image | `DeleteSnapshot`, `sweepSnapshots` | 2 minutes |
| Time for the deletion of a temporary snapshot after a kill | `unrefSnapshot` | 30 seconds |
| Time for the removal of the copies of a failed fork | `Fork` | 2 minutes |
| Trial containers | `tryRuntime`, `checkSnapshots` | 1 CPU, 256 MB, 64 processes, no network |

### Limits in the API, the daemon command and the clients

These limits control the requests, the API key, the HTTP server and the MCP session.

Source: [internal/api/server.go](../internal/api/server.go), [cmd/boxfork/main.go](../cmd/boxfork/main.go), [cmd/boxfork/cli.go](../cmd/boxfork/cli.go), [internal/client/client.go](../internal/client/client.go).

| Limit | Name | Value |
|---|---|---|
| JSON body of a request | `maxJSONBody` | 8 MiB |
| Each output of a command that is not streamed | `Server.MaxOutput` | 4 MiB. The result then has `truncated` set. |
| One file upload | `Server.MaxUpload` | 4 GiB |
| A duration in a request | `seconds` | A maximum of 100 years. A positive value is a minimum of 1 millisecond. |
| File mode of an upload | `Server.writeFile` | Octal, from 1 to 7777 |
| Time for a kill after the client goes away | `Server.kill`, `Server.unheard` | 1 minute |
| Time for the deletion of a pool | `Server.deletePool` | 2 minutes |
| Length of the API key | `loadKey` | A new key is `abx_` and 48 hexadecimal characters. A key of fewer than 16 characters is an error. |
| Mode of the API key file | `loadKey` | 0600. A file that other users can read is an error. |
| Time to read the headers of a request | `ReadHeaderTimeout` in `serve` | 10 seconds |
| Idle time of an HTTP connection | `IdleTimeout` in `serve` | 2 minutes |
| Time for the stop of the HTTP server | `serve` | 5 seconds |
| Minimum TLS version | `tlsConfig`, `pinned` | TLS 1.2 |
| Memory in use above which a free GPU counts as busy | `--gpu-busy-mb` | 512 MB |
| Period of the firewall pass | `guard.watch` in `serve` | 30 seconds |
| Idle time of a sandbox of an MCP session | `--idle-timeout` of `boxfork mcp` | 30 minutes |
| Sandboxes of one MCP session | `--max-sandboxes` of `boxfork mcp` | 16 |
| Time to remove the sandboxes at the end of an MCP session | `runMCP` | 30 seconds |
| Error body that the Go client reads | `Client.request` | 1 MiB |

### Limits in the engine client, the helper, the tools and the MCP server

These limits control the exchanges with the engine and the helper, and the output that a tool gives to a model.

Source: [internal/engine/docker.go](../internal/engine/docker.go), [internal/guest](../internal/guest), [internal/tools/tools.go](../internal/tools/tools.go), [internal/mcp/server.go](../internal/mcp/server.go), [internal/hostfw/hostfw.go](../internal/hostfw/hostfw.go).

| Limit | Name | Value |
|---|---|---|
| Error output that the daemon keeps from one exec | `maxStderr` | 16 KiB |
| Error body that the daemon reads from the engine | `apiError` | 64 KiB |
| Time for the start of an exec, when the context has no deadline | `Docker.Exec` | 30 seconds |
| Idle connections to the engine | `MaxIdleConnsPerHost`, `IdleConnTimeout` | 16 connections, 60 seconds |
| Payload of one frame | `guest.MaxFrame` | 4 MiB |
| Time that the helper collects output after the exit of a command | `drainGrace` | 300 milliseconds |
| Queue of input pieces for one command in the helper | `stdinQ` in `start` | 1024 pieces. In `serve` mode, the helper kills a command with a full queue. |
| File with no size, for example in `/proc` | `maxSizeless` | 16 MiB |
| Time for `nvidia-smi` in the sandbox | `gpuQuery` | 20 seconds |
| Name servers in `/etc/resolv.conf` | `maxNameServers` | 3 |
| Size of `/etc/resolv.conf` that the helper reads | `maxResolv` | 64 KiB |
| Length of a one-line reason from the helper | `oneLine` | 300 characters |
| Signal number | `ParseSignal` | From 1 to 64 |
| Output of one stream that a tool gives to a model | `modelChars` | 12000 characters. The function `middle` cuts the middle of a longer output. |
| Output of one stream that a tool keeps | `captureBytes` | 2 MiB |
| Timeout of the tool `sandbox_exec` | `defaultExec`, `maxExec` | 2 minutes by default, 30 minutes maximum |
| File size that the tool `sandbox_read_file` returns | `readBytes`, `maxReadBytes` | 256 KiB by default, 4 MiB maximum |
| One MCP message | `maxLine` | 9 MiB |
| Time for calls in progress after the agent closes its input | `grace` | 5 seconds |
| Wait for the lock of `iptables` | `-w 5` in `hostfw` | 5 seconds |

### Defences

The helper runs in the sandbox, where a program can replace it or stop it, so the daemon does not trust what the helper sends:

- Each answer line has a maximum size (`maxAnswer`, 16 KiB in `askAs`).
- Each frame has a maximum size (`MaxFrame`). `ReadFrame` and `ReadMux` refuse a larger frame.
- `cmdConn.read` drops a frame for a command number that does not exist. A frame that is not correct ends the connection.
- `capped` keeps only the first bytes of an output, up to the limit.
- Timers (`keptHello`, `keptStall`, the waits in `askAs`) stop a wait for a helper that does not answer.

The other defences protect the machine, the API and the records:

- **Runtime.** `boot` reads the runtime of each new container from the engine, and removes a container that has a different runtime ([manager.go](../internal/sandbox/manager.go)).
- **GPUs.** The daemon always sets `NVIDIA_VISIBLE_DEVICES`, and a client cannot set this variable. `checkGPUs` asks the sandbox which GPUs it sees.
- **Images.** `imageRef` limits the characters of an image name, because the name goes into a URL of the engine API. `Create` refuses the name of a snapshot image.
- **Mounts.** A mount is always a volume of the engine with the boxfork labels, never a directory of the machine. `checkMounts` refuses `/`, `/.boxfork`, `/proc`, `/sys` and `/dev`.
- **Container.** `Docker.Create` sets `no-new-privileges`, removes three capabilities and sets the limits for memory, swap and processes.
- **Network.** The network `boxfork` has traffic between containers off. `Docker.EnsureNetwork` reads the option back from the engine, and `boxfork info` shows the result.
- **Metadata service.** `hostfw.Block` puts rules in the `DOCKER-USER` chain. The rules reject traffic from the sandbox network to the metadata addresses, but port 53 stays open ([hostfw.go](../internal/hostfw/hostfw.go)).
- **API key.** `Server.auth` compares in constant time. `loadKey` refuses a key file that other users can read. The Go client follows no redirect, thus the key goes to no other address.
- **Requests.** `decode` refuses unknown fields and large bodies.
- **Clients that go away.** `Server.unheard` kills a sandbox when its client is gone before the answer.
- **State file.** `save` writes a temporary file, calls `Sync` and renames.
- **Plain HTTP.** `serve` writes a warning when the API listens on an address that is not loopback without TLS.

## Design decisions

These are the decisions that shape the code on this page. Each one has three parts: the choice, the reason and the cost.
Read the cost before you change a decision, and see [docs/decisions.md](decisions.md) for the full list.

### A helper through the exec of the engine, and no network connection into the sandbox

- **Choice.** The daemon puts one static binary at `/.boxfork/guest` in each container. Each exchange is an `Engine.Exec` of this binary, with frames or lines on standard input and output.
- **Reason.** A sandbox with the network off works the same as one with the network on, and it has no open port for the daemon. An idle sandbox runs only its first process, and the helper needs nothing from the image.
- **Cost.** Each exec is a new process that the engine starts. On the test machine, a command on a connection of its own took a median of 13 ms.
- **Cost.** The helper runs where the client code runs, so the daemon cannot trust its answers. All the size limits and timers in [Defences](#defences) come from this.
- **Cost.** The entrypoint of the image does not run, because the helper is the entrypoint. The directory `/.boxfork` is in each sandbox and in each snapshot.

Source: [internal/guest/proto.go](../internal/guest/proto.go), `boot` in [internal/sandbox/manager.go](../internal/sandbox/manager.go).

### A port of a sandbox through the helper, and no port of the host

- **Choice.** A client reaches a TCP port of a sandbox with `POST /v1/sandboxes/{id}/ports/{port}`. The daemon runs `guest bridge <port>` with `Engine.ExecPipes` and splices that exec to the connection of the client.
- **Reason.** Decision 5 still holds: the daemon opens no network connection into a sandbox, and the engine publishes no port of a container. The bridge is one more exec of the helper, as every other operation is. A sandbox with no network is reached in the same way, because the loopback of a sandbox is there without a network.
- **Reason.** The helper dials the loopback only. A client that names a host reaches whatever the sandbox reaches, with the API key alone.
- **Cost.** One exec for each connection, about 10 ms. A client that keeps its connection open pays it once.
- **Cost.** A client that goes away without a word keeps the connection open, as a client of a terminal session does. The daemon finds it at its next write, and otherwise the timeout of the sandbox ends the connection.
- **Cost.** TCP only. A port of UDP is not reached.

Source: [internal/sandbox/bridge.go](../internal/sandbox/bridge.go), [internal/api/ports.go](../internal/api/ports.go), [internal/guest/bridge.go](../internal/guest/bridge.go). [decisions.md](decisions.md#26-a-port-bridge-is-an-exec-of-the-helper-on-one-connection-with-raw-bytes) has the record.

### One JSON state file

- **Choice.** The daemon keeps all records in memory and writes them to one file, `state.json`, on each change. The engine is the second source: at the start, `New` compares the file with the containers.
- **Reason.** The system is one daemon on one machine, and a file needs no install and no service. A rename makes each write atomic, and a person can read the file.
- **Cost.** `save` writes the full file and calls `Sync` while its caller holds `Manager.mu`, so all requests that need the lock wait for the disk. The cost grows with the number of records.
- **Cost.** Two daemons cannot share the file or the engine.
- **Cost.** The file has no history. If the file is lost, the sandboxes and the knowledge of the snapshots are lost.

Source: [internal/sandbox/state.go](../internal/sandbox/state.go).

### One full GPU for one sandbox

- **Choice.** `Allocator.Allocate` gives a GPU to one sandbox only, and it gives all the GPUs of the request or none.
- **Reason.** Two programs that share a GPU have no isolation of memory or of faults between them. The package comment in [internal/gpu/gpu.go](../internal/gpu/gpu.go) gives this reason.
- **Cost.** The machine runs a maximum of one GPU sandbox for each GPU. A request fails with `gpu_unavailable` when no GPU is free.
- **Cost.** An idle sandbox holds its GPU. The idle suspend exists to release such a GPU, and it is off by default.

### Snapshots as images of the engine, files only

- **Choice.** A snapshot is the result of `Engine.Commit`: a local image with the name `boxfork-snapshot:<ID>`. A fork and a suspend use the same mechanism with a temporary snapshot.
- **Reason.** Each engine with the Docker API has the commit, and the engine shares the layers that did not change between the copies. The daemon needs no storage system of its own.
- **Cost.** A snapshot has no processes and no memory, so a wake or a fork starts with the files only.
- **Cost.** The directories that an image keeps in volumes of its own are not in a snapshot. The daemon never suspends a sandbox that has such a directory with no volume mounted on it.
- **Cost.** Each suspend adds one layer, and a code comment in `suspend.go` says that the engine refuses at approximately 125 layers. The daemon stops to suspend a sandbox at `MaxLayers`.
- **Cost.** A runtime can keep the file changes away from the commit. `CheckSnapshots` finds this at the start, and the daemon then refuses snapshot, fork and suspend with `unsupported`.
- **Cost.** The engine pauses the container during the commit.

Source: [internal/sandbox/snapshot.go](../internal/sandbox/snapshot.go), [internal/sandbox/suspend.go](../internal/sandbox/suspend.go).

### gVisor first, and a plain container as a marked fallback

- **Choice.** With `--isolation auto`, `Detect` uses `runsc` if a trial container really runs with it, and if not, the sandboxes are plain containers. With `--isolation gvisor`, the daemon does not start without gVisor.
- **Reason.** The daemon must work on each Linux machine with Docker, but gVisor is not installed on each machine.
- **Reason for the trial.** An engine can list a runtime that is not installed, or can run the container with a different runtime. Thus `tryRuntime` and `boot` read the runtime back from `Engine.Inspect`.
- **Cost.** A plain container shares the kernel of the machine, so it is safe only for code that you trust.
- **Mark of the fallback.** Each sandbox has the field `isolation` with `gvisor` or `container`, and `GET /v1/info` has the same field. The daemon writes a warning at its start.
- **Cost under gVisor.** The sandbox cannot get to the name server of the engine at `127.0.0.11`, so `setDNS` writes other name servers. The runtime also needs the correct overlay option for snapshots.

Source: `Detect` and `tryRuntime` in [internal/sandbox/manager.go](../internal/sandbox/manager.go), [internal/guest/resolv.go](../internal/guest/resolv.go).

### A third engine, for a machine where no container can be made

- **Choice.** `--isolation process` selects a third engine, [internal/engine/process](../internal/engine/process).
  It makes no container. A sandbox is a folder and a Linux user of its own.
  Its programs are processes of the container that the daemon runs in.
- **Reason.** On a machine that rents a container, boxfork cannot make new namespaces, so Docker and gVisor do not run there.
  A user, a folder and a process need no namespace.
- **The seam.** The mode is a second answer to the `Engine` interface of [internal/engine/engine.go](../internal/engine/engine.go), and nothing above that interface knows of it.
  The `Manager`, the API, the clients and the helper protocol are the same code.
  `serve` in [cmd/boxfork/main.go](../cmd/boxfork/main.go) builds that engine in place of `Docker`, and `Detect` refuses the mode.
- **One new seam.** The engine answers the new interface `engine.SnapshotCheck`, which asks an engine if a snapshot holds the files that a sandbox wrote.
  `Manager.checkSnapshots` asks an engine that answers it, and tries a pair of trial sandboxes for one that does not.
  The snapshot of this engine is a copy that the engine makes itself, so it knows the answer.
  The daemon saves two sandboxes at each start.
- **Cost.** Each sandbox calls the kernel of the machine directly, so the mode is for your own code.
  The page [security.md](security.md#the-process-isolation-mode) gives what keeps two sandboxes apart and what the mode does not protect.
- **Cost.** The mode has no limit on memory and no limit on CPU, because the control groups of such a container are read-only.
  The daemon refuses a request for `cpus` or `memory_mb`, and a sandbox reports 0 for both, so the API reports no limit that nothing holds.
- **Cost.** A sandbox has no image. It runs the programs of the container that the daemon runs in, so an operator puts what a sandbox needs in that container.
  Each sandbox reports the image `process:local`, and the daemon refuses `--default-image` with the mode.
- **Cost.** A sandbox writes only in its folder and its writable volumes, and the folder is not `/work`.
  So `boxfork run` does not work with the mode. Each sandbox reports its folder as `workdir`.
- **Cost.** The mode keeps one copy of the helper for the whole machine, at `/.boxfork/guest`.
  The daemon puts its own copy there at its start, before it starts a process in a sandbox. That copy has the version 6, in which the launcher reads its spec from a pipe.
- **Cost.** The code of the engine is Linux and `amd64` or `arm64` only. A build for another system gets a stub that refuses the mode.

Source: [internal/engine/process](../internal/engine/process), the launcher in [internal/guest/confine_linux.go](../internal/guest/confine_linux.go), `processFlags` in [cmd/boxfork/process.go](../cmd/boxfork/process.go).

### One API key

- **Choice.** The daemon has one API key in the file `api-key`. `Server.auth` asks for it on each route but `GET /v1/health`.
- **Reason.** The daemon serves one owner on one machine, and one key needs no user store.
- **Cost.** Each client with the key sees and controls all sandboxes, and the API has no limits or records for each client.
- **Cost.** The limits of an MCP session are in the client process (`Session.room`), so they are not a defence against a client that has the key.

Source: `loadKey` in [cmd/boxfork/main.go](../cmd/boxfork/main.go), `Server.auth` in [internal/api/server.go](../internal/api/server.go).

### A pool hands out sandboxes that already run

- **Choice.** A pool keeps a number of started sandboxes for one image or snapshot and one size. `Create` hands out a waiting sandbox when the request agrees exactly.
- **Reason.** The time of a create is the time that the engine needs to start a container. On the test machine, a create took a median of 139 ms without a pool and 1.5 ms from a pool.
- **Cost.** A waiting sandbox uses memory. On the test machine under gVisor, eight waiting `ubuntu:24.04` sandboxes took approximately 11 MiB each by the count of Docker.
- **Cost.** A request with a GPU, with environment variables or with volumes of its own never gets a waiting sandbox. The image name must be the same text as in the pool.
- **Cost.** A waiting sandbox comes from the image as it was at its start, and it carries the `Setup` mark from `setupOf`. After a restart with a different build or different options, `drainPools` replaces all waiting sandboxes.
- **Cost.** `fromPool` asks the engine with `Engine.Inspect` before each hand-out, because a waiting sandbox can die.

Source: [internal/sandbox/pool.go](../internal/sandbox/pool.go).

### A kept connection for commands

- **Choice.** The first command of a sandbox starts the helper in `serve` mode. The daemon keeps that connection and sends each next command as one frame.
- **Reason.** Most of the time of a command was the exec of the engine. On the test machine, the next commands took a median of 4 ms, and 13 ms on a connection of their own.
- **Cost.** While the connection is open, the helper holds approximately 15 MB of the memory of the sandbox on the test machine. Thus the daemon closes the connection after `ConnectionIdle`.
- **Cost.** One connection carries many commands, so a helper that stops can block all of them. The timers `keptStall` and `keptHello` and the retire behavior exist for this.
- **Cost.** The user and the groups of each command come from the helper when the connection opens. A change to `/etc/group` after that is not seen until a new connection opens.
- **Cost.** The maximum input of a command is `keptStdin`, because the helper holds it in memory and must not wait.
- **Cost.** Only commands that the daemon answers in one piece use the kept connection. Streamed commands and file operations do not.

Source: [internal/sandbox/kept.go](../internal/sandbox/kept.go), `runServe` in [internal/guest/run.go](../internal/guest/run.go).

## Where to go next

Each part of this page has a page of its own with more detail.

Internals, one page for each part:

- [internals/manager.md](internals/manager.md): the `Manager`, the records and the life of a sandbox
- [internals/commands-and-files.md](internals/commands-and-files.md): commands and file operations
- [internals/kept-connection.md](internals/kept-connection.md): the kept connection
- [internals/snapshots-and-forks.md](internals/snapshots-and-forks.md): snapshots and forks
- [internals/pools.md](internals/pools.md): pools
- [internals/suspend.md](internals/suspend.md): suspend and wake
- [internals/reset.md](internals/reset.md): the reset of a sandbox to a snapshot
- [internals/volumes.md](internals/volumes.md): volumes and the model cache
- [internals/helper.md](internals/helper.md): the helper and its protocol
- [internals/engine.md](internals/engine.md): the `Engine` interface and the Docker client
- [internals/network.md](internals/network.md): the network, the name servers and the metadata service
- [internals/gpu.md](internals/gpu.md): the GPU allocator and the GPU check

Reference:

- [reference/http-api.md](reference/http-api.md): the HTTP API
- [reference/cli.md](reference/cli.md): the CLI
- [reference/configuration.md](reference/configuration.md): the flags of `boxfork serve` and the environment variables
- [reference/python-sdk.md](reference/python-sdk.md): the Python SDK
- [reference/mcp-and-tools.md](reference/mcp-and-tools.md): the MCP server and the tools

Work on the code:

- [development.md](development.md): how to build and change the code
- [testing.md](testing.md): the tests, the test engine and the proof scripts
- [security.md](security.md): what a sandbox can and cannot get to
- [decisions.md](decisions.md): all design decisions
- [performance.md](performance.md): the measurements

## Not proven

These statements tell you what nobody ran, so you know which parts of this page come only from the code and the test engine.

- **NVIDIA hardware.** The daemon ran on one Google Cloud VM with one NVIDIA L4 ([gcp.md](gcp.md#what-ran-on-a-real-project)).
  There, the GPU allocator gave the GPU, refused a second GPU sandbox, and took the GPU back at a kill and at a suspension.
  The `nvidia` driver ran, and the check at creation ran in its default mode without a failure.
  The `cdi` driver and a machine with more than one GPU ran only with stand-ins, except two GPUs in the process isolation mode. These are the test engine and the GPUs that are not real in [internal/apitest/apitest.go](../internal/apitest/apitest.go).
- **x86_64.** The daemon and the `amd64` helper run in CI on GitHub-hosted x86_64 runners, and they ran on the Google Cloud VM.
- **Cloud accounts.** The installer and the metadata rules ran on one Google Cloud VM in a real project, and `boxfork info` showed the rules in position. No sandbox asked the real metadata service.
  Nothing ran on a real AWS account. The first-start script did not run on a real cloud.
- **Real engines.** By hand, the daemon ran on Docker with gVisor on arm64 in a nested virtual machine, on Podman, and on the Google Cloud VM. CI runs Docker with gVisor on x86_64.
- **The process isolation mode.** It ran in a container with the default rights of Docker, on one kernel.
  Release 0.4.0 also ran in a GPU container of Runpod, on kernel 6.8. That run found two defects, and 0.4.1 corrects them.
  [security.md](security.md#not-proven) gives what those runs showed and what is open.
  The build of 0.4.1 then passed its proof in a Pod of Runpod with two NVIDIA A40.
- **Unit tests.** The unit tests use the test engine. The test engine does not isolate anything: a command runs as a process of the test.
- **Measurements.** All times and sizes on this page are from one test machine. They are not a promise for a different machine.

[ROADMAP.md](../ROADMAP.md) lists more items that are not proven.
