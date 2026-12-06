# Performance

This page is for a person who wants to know how fast boxfork is, or who wants to make it faster.
It gives the times that we measured, the method, and the procedure to measure them again.
Read it before you start work on speed: measure first, then change the code, then measure again.

## In short

- A pool removes almost all the time of a create. A create from a pool of the image took 1.5 ms, and a create with no pool took 139.2 ms.
- The kept connection makes each command after the first about three times faster: 4.0 ms, against 12.8 ms with no kept connection.
  The engine needs almost 10 ms to start a process in a sandbox. With the kept connection, it does not start one for each command.
- A reset took 167.9 ms with no pool and 63.9 ms from a pool of the snapshot.
- A fork into one copy took about 490 ms, so it is now the slowest common operation.
- On Kubernetes, a create from a pool took 10 ms, and a cold create took 1.558 s.
- The main limit: most numbers come from one slow test machine, a virtual machine in a second virtual machine.
  Use them to compare two paths, not to predict the speed of a real server.

## The test machine

All numbers on this page come from one machine:

- Ubuntu 24.04 on arm64, as a virtual machine in a second virtual machine on a laptop.
- Docker with gVisor (`runsc`) as the isolation.
- The image `ubuntu:24.04`.

This machine is slow and nested. The numbers show the relation between two paths, not the speed of a real server.

**Not proven:** We did not measure on real hardware, on x86_64, on a machine with a GPU, or on Docker without gVisor.
One run on a Google Cloud VM with an NVIDIA L4 gave single numbers, not medians.
A GPU sandbox started in 452 ms. A suspended GPU sandbox ran its next command in 516 ms ([gcp.md](gcp.md#what-ran-on-a-real-project)).

## Results

Each row is the median of the number of rounds in the last column.
The client is `curl` on the same machine, so the time includes one HTTP request to the daemon.

### Create a sandbox

| Operation | Median | 90th percentile | Rounds |
|---|---|---|---|
| Create, no pool | 139.2 ms | 153.1 ms | 20 |
| Create, from a pool of the image | 1.5 ms | 1.7 ms | 20 |
| Create from a snapshot, no pool | 124.4 ms | 158.6 ms | 20 |
| Create from a snapshot, from its pool | 1.6 ms | 2.1 ms | 20 |
| The pool is full again after a hand-out | 142.7 ms | 158.6 ms | 20 |
| First create after a restart of the daemon, from a pool | 1.7 ms | | 1 |

A burst of 8 creates on a pool of 4 took these times, in order: 1, 1, 1, 1, 155, 1, 147, 1 ms.
The first four came from the pool. The others came from the pool when the daemon filled it in time, and from a usual start when it did not.

### Run a command

| Operation | Median | 90th percentile | Rounds |
|---|---|---|---|
| A command, the first in its sandbox | 17.3 ms | 19.1 ms | 10 |
| A command after the first (kept connection) | 4.0 ms | 6.0 ms | 30 |
| A streamed command (a connection of its own) | 15.5 ms | 18.6 ms | 30 |
| A command with `--connection-idle 0` (no kept connection) | 12.8 ms | 14.2 ms | 30 |

Twenty commands at the same time in one sandbox, each with `sleep 0.5`, all gave their answer in 0.6 seconds.

### Where the time of a command goes

We measured the parts of a command that has a connection of its own:

| Part | Time |
|---|---|
| The full command through the HTTP API | 13.3 ms to 14.2 ms |
| The engine starts the process (exec start) | 9.7 ms |
| The engine creates the exec | 0.3 ms |
| The engine inspects the exec | 0.3 ms |
| A ping of the engine | 0.2 ms |
| The same command, started by a process that already runs in the sandbox | 1.0 ms |

The result: the engine needs almost 10 ms to start a process in a sandbox, and the rest is small.
This is the reason for the kept connection. See [decisions.md](decisions.md), decision 13.

### Memory

| Item | Memory |
|---|---|
| A waiting sandbox of `ubuntu:24.04` under gVisor, by the count of Docker | about 11 MiB |
| The increase of the used memory of the machine for each waiting sandbox | about 27 MB |
| The helper in `serve` mode while a kept connection is open | about 15 MB |

### Snapshot and fork

An earlier run on the same machine gave these first numbers. The machine was busy, and we did not repeat the run.

| Operation | Time |
|---|---|
| Fork into one copy | about 490 ms |
| The snapshot part of that fork | about 320 ms |

A fork is now the slowest common operation. The roadmap has an item to measure it again and to decrease it.

### Reset a sandbox

[scripts/proof/reset.sh](../scripts/proof/reset.sh) measured these times on 6 December 2026, with the build `0.1.0-reset2`.
Each sandbox had 1 CPU and 512 MiB. The snapshot had the files of `ubuntu:24.04` and one small file.
All 69 checks of that run passed. The load average of the test machine was below 1.3 during the run.

| Operation | Median | 95th percentile | Maximum | Rounds |
|---|---|---|---|---|
| Reset, no pool | 167.9 ms | 183.9 ms | 193.1 ms | 30 |
| Reset, from a pool of the snapshot | 63.9 ms | 73.1 ms | 76.2 ms | 30 |
| Create from the snapshot, no pool | 107.2 ms | 128.0 ms | 138.8 ms | 30 |
| Kill, which removes one container | 63.0 ms | 74.4 ms | 76.3 ms | 30 |

The earlier runs with the build `0.1.0-reset` measured the four rows at different times on a busy machine. Thus their rows did not add up. Compare the rows of one run only.

[scripts/proof/reset-phases.sh](../scripts/proof/reset-phases.sh) divides each operation into the steps that Docker reports in its events.
It ran directly after the run above, with 30 rounds. The table gives the median time of each event, in milliseconds from the start of the request.

| Operation | Answer | Create of the new container | Start | First command of the helper | Kill of the old container | Removal of the old container |
|---|---|---|---|---|---|---|
| Reset, no pool | 184.3 | 23.2 | 87.9 | 88.4 | 125.5 | 182.6 |
| Reset, from a pool | 66.6 | (refill of the pool) | | | 12.4 | 64.7 |
| Create from the snapshot | 120.3 | 23.3 | 90.2 | 90.8 | | |
| Kill | 67.5 | | | | 10.0 | 65.4 |

What limits the time:

- Two engine steps use most of the time. The start of a gVisor container takes about 65 ms, from the create to the start. The removal of a gVisor container takes about 55 ms, from the kill to the removal.
- A reset with no pool does these steps one after the other: the new container starts, the helper answers, and then the old container goes. Thus it costs one create from the snapshot plus one removal: 107.2 + 63.0 = 170.2 ms, and the reset took 167.9 ms.
- A reset from a pool does not start a container. The removal of the old container is almost all of its time. Its median (63.9 ms) is the median of a kill (63.0 ms).
- The daemon removes the old container before it answers. That is the decision: no process of the old container continues after the reset. See decision 21 in [decisions.md](decisions.md).
- Thus a faster reset needs a faster start and removal of a gVisor container, or a removal after the answer. The second choice gives up the guarantee above.

**Not proven:** We did not measure a reset with a GPU, with a large snapshot, or with many resets at the same time.

### Many sandboxes from one Python program

[sdk/python/examples/async_many.py](../sdk/python/examples/async_many.py) starts 100 sandboxes at the same time. Each sandbox runs `echo`, gets a small file written and read, and is killed.
With `--sync`, the program does the same work with the sync client and 100 threads.

These numbers come from a different machine: Docker with gVisor in a container of a Podman machine, on a laptop with an arm64 chip.
The machine had 9 CPUs and 12 GB of memory. The daemon was the build `0.1.0-main-r13`, with no pool.
The client ran on the same machine, in a container of `python:3.12-slim`.

We measured on 6 December 2026. Each row is one run of 100 sandboxes.

| Client | Wall time | CPU time of the client | Create, median | Create, 95th percentile | Kill, median |
|---|---|---|---|---|---|
| Async, one thread | 10.76 s | 0.14 s | 7.57 s | 9.80 s | 0.64 s |
| Async, one thread | 12.17 s | 0.21 s | 5.51 s | 9.70 s | 1.62 s |
| Async, one thread | 10.22 s | 0.17 s | 5.89 s | 8.91 s | 1.77 s |
| Async, one thread | 9.95 s | 0.18 s | 5.80 s | 9.07 s | 0.78 s |
| Async, one thread | 7.06 s | 0.12 s | 3.95 s | 6.03 s | 0.64 s |
| Sync, 100 threads | 8.90 s | 0.88 s | 4.82 s | 7.88 s | 0.74 s |
| Sync, 100 threads | 10.34 s | 1.15 s | 6.40 s | 9.29 s | 0.78 s |
| Sync, 100 threads | 20.59 s | 3.14 s | 12.49 s | 18.82 s | 1.80 s |
| Sync, 100 threads | 9.68 s | 1.01 s | 5.94 s | 9.06 s | 1.16 s |
| Sync, 100 threads | 7.11 s | 0.76 s | 4.07 s | 6.08 s | 0.59 s |

The command, the write and the read each took a median of 0.12 to 0.34 s in all runs. These calls overlap with the creates of other sandboxes.
One more async run stopped with an error from the daemon: "bad answer from the sandbox helper". We did not find the cause.

What limits the time:

- The start of the containers. One create alone took 0.15 s. With 100 at the same time, the median create took 4 to 8 s, because the engine starts the containers in a queue.
- While the containers started, `top` showed the CPU about 70 % busy and 10 to 20 % idle.
  The long-lived processes with the most CPU time were the processes of gVisor, `dockerd` and `containerd`. The daemon of boxfork had about 4 % of that time.
- The client is not the limit. The async client used 0.12 to 0.21 s of CPU for 100 sandboxes, from one thread. The sync client used 0.76 to 3.14 s of CPU in 100 threads.
- Thus the two clients take the same wall time on this machine. The async client needs one thread, less CPU, and it can cancel a call.
- 100 sandboxes with gVisor used up to 3,636 processes and threads, about 30 for each sandbox.
  The container of the daemon had a limit of 2,048. With that limit, gVisor stopped with "resource temporarily unavailable" when about 50 sandboxes ran. We set the limit to 8,192 for these runs.

**Not proven:** We did not measure more than 100 sandboxes, with a pool, on real hardware, or with a client on a different machine.

## On Kubernetes

These numbers come from a different machine: a kind cluster on Podman, on a laptop with an arm64 chip.
The cluster has a control plane and two worker nodes, Kubernetes 1.37.0, containerd 2.3.4, gVisor, and kindnet.
The client is the Python SDK on the laptop. It reaches the API service through `kubectl port-forward`.
Do not compare these numbers with the numbers of one machine above.

### Create a sandbox

| Operation | Median | 90th percentile | Rounds |
|---|---|---|---|
| Create, no pool (cold) | 1.558 s | 1.564 s | 10 |
| Create, from a pool of the image | 10 ms | 10 ms | 10 |
| Create from a snapshot on the other node, with the pull of its image | 2.307 s | | 1 |

A pool of 2 was full 1.5 s after it was made, and full again 1.9 s after a hand-out.

### Where the time of a cold create goes

We made Sandbox objects with `kubectl` and stamped each watch event of the object and its pod.
These are the times of 3 runs, from the create:

| Step | Time from the create |
|---|---|
| The pod exists, and the scheduler put it on a node | 0.06 s to 0.07 s |
| The init container runs: the kubelet and `runsc` made the pod sandbox | 0.44 s to 0.45 s |
| The init container stopped: it copied the helper | 0.71 s to 0.83 s |
| The sandbox container runs | 0.76 s to 0.88 s |
| The operator saw the network policy in effect: the condition `NetworkPolicy` | 1.26 s to 1.38 s |

What limits a cold create:

- The network check of the operator waits for a timeout of 500 ms (`--network-probe-timeout`). It is the largest single part.
  It is the cost of the guarantee that the policy applies before a client gets the sandbox. See [internals/kubernetes.md](internals/kubernetes.md).
- The pod sandbox of gVisor and the init container take about 0.8 s together.
- The engine reads the Sandbox object each 250 ms, and the manager checks the helper through `pods/exec`. These give the rest, about 0.2 s.

A create from a pool does none of these steps. It takes the time of one HTTP request through `kubectl port-forward`.
The pool then starts a new sandbox in the background, in the time of a cold create.

### Snapshot and fork

| Operation | Time | Rounds |
|---|---|---|
| A snapshot of a sandbox, through the SDK | 0.507 s | 1 |
| The part of the node agent: pause, diff, resume, the filter and the gzip | 101 ms | 1 |
| The part of the node agent: the push of the new layer, the configuration and the manifest | 387 ms | 1 |
| A fork into 3 copies on two nodes, through the SDK | 2.807 s | 1 |

The sandbox wrote one small file and deleted one file, so the new layer had 181 bytes.
A large change makes the diff, the gzip and the push longer. We did not measure a large change.
The registry already had the layer of `ubuntu:24.04` from the check at the start of the API service, so the push did not send it.
The rest of the time of a snapshot is the wait of the engine, which reads the `SandboxSnapshot` object each 250 ms.

What limits the push: the registry of the chart checks the login of each request against a bcrypt hash.
From a node, we sent 6 requests with the login and 6 requests without it.
A request with the login took 46 ms to 50 ms. A request without the login took less than 1 ms.

For one new layer, the code of the push sends 8 requests with the login: 8 times 48 ms is 384 ms.
Thus the check of the login is almost all of the push time.
We think that each request of the pull on the other node has the same cost. We did not measure the parts of the pull.

## How to measure again

The two proof scripts do the checks and print the times.
They need a Linux machine on which the installer put the daemon, and they need root.

**Caution:** Run the scripts only on a test machine. They restart the daemon and they change its settings for a short time.

1. Install the daemon with [`scripts/install.sh`](../scripts/install.sh). See [install.md](install.md).
2. Make sure that no sandbox of boxfork runs: `boxfork ls`.
3. Copy `scripts/proof/pool.sh`, `scripts/proof/conn.sh`, `scripts/proof/reset.sh` and `scripts/proof/reset-phases.sh` to the machine.
4. Run the pool script as root:

   ```sh
   KEY="$(cat /var/lib/boxfork/api-key)" N=20 sh pool.sh
   ```

5. Run the connection script as root:

   ```sh
   KEY="$(cat /var/lib/boxfork/api-key)" N=30 sh conn.sh
   ```

6. Run the reset script as root:

   ```sh
   KEY="$(cat /var/lib/boxfork/api-key)" N=30 sh reset.sh
   KEY="$(cat /var/lib/boxfork/api-key)" N=30 sh reset-phases.sh
   ```

7. Run the example of many sandboxes. Run it as root on the machine of the daemon, with the SDK on `PYTHONPATH`:

   ```sh
   python3 sdk/python/examples/async_many.py -n 100
   python3 sdk/python/examples/async_many.py -n 100 --sync
   ```

8. Read the last lines. Each script prints `== done, 0 failed` when all checks pass. `reset-phases.sh` has no checks: it prints only a table of medians.
9. Record the numbers on this page, with the machine and the build.

Each script prints `PASS` or `FAIL` for each check, and then a table of times.
A check that fails is more important than a time: correct the cause before you compare numbers.

For the numbers on Kubernetes, do these steps:

1. Make a kind cluster with two worker nodes: `WORKERS=2 sh scripts/kind-gvisor.sh`.
2. Run the proof of phase 2 with the number of rounds:

   ```sh
   RUNS=10 CLUSTER=boxfork sh scripts/proof/k8s-phase2.sh
   ```

3. Read the times in the lines of the checks b, c, d and g. The line of the agent in check b gives its parts.

## Rules for work on speed

- Measure before you change the code. Our first estimate for the kept connection was wrong, and only the measurement showed it.
- Change one thing, then measure again on the same machine.
- Give the median and the 90th percentile, and the number of rounds.
- Say on which machine you measured. Do not compare numbers from two machines.
- Keep the behavior the same. A faster path must give the same answer as the slow path. Add a test that compares them.
