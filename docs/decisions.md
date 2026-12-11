# Design decisions

This page is the record of the decisions that shape boxfork.
Each record gives the context, the decision, the reason and the cost.
Read a record before you change the part that it controls.

Add a record when you make a decision that is hard to change later.
Do not delete an old record. If a decision changes, add a new record and set the old record to "Replaced".

| Number | Decision | Status |
|---|---|---|
| 1 | Sandboxes for agents first, open source, on your own machine | Accepted |
| 2 | gVisor on a container engine first, a microVM backend later | Accepted |
| 3 | One Go binary, no database, no Kubernetes | Accepted for one machine. Decision 17 covers clusters. |
| 4 | The daemon speaks the Docker Engine API directly | Accepted |
| 5 | A helper in each sandbox, and no network connection into a sandbox | Accepted |
| 6 | One whole GPU for one sandbox | Accepted |
| 7 | A snapshot keeps files only | Accepted |
| 8 | One state file in JSON | Accepted |
| 9 | One API key for one daemon | Accepted for version 1 |
| 10 | No model in the daemon | Accepted |
| 11 | Python gets new features first, and TypeScript follows | Accepted. Changed on 5 December 2026. |
| 12 | A pool hands out sandboxes that already run | Accepted |
| 13 | One kept connection for the commands of a sandbox | Accepted |
| 14 | Version 1 and version 2, with a proof between them | Accepted |
| 15 | Documentation in Simplified Technical English, in the repository | Accepted |
| 16 | The name is boxfork | Accepted on 5 December 2026 |
| 17 | Clusters run on Kubernetes, with boxfork resources of their own | Accepted on 5 December 2026. Step 1 is built: the operator, `Sandbox` and the API service. Decision 19 changes the pools. |
| 18 | The control service: connections that the daemons open, and a module of its own | Accepted on 5 December 2026 |
| 19 | Snapshots on Kubernetes: a node agent and a registry. Pools stay in the API service | Accepted on 5 December 2026. Changed on 5 December 2026: a namespace for the agent, two logins of the registry. |
| 20 | A drain moves the sandboxes of a node: a budget refuses the eviction, and the operator moves each sandbox when the node is marked | Accepted on 5 December 2026 |
| 21 | A reset gives a sandbox a new container from the snapshot, under the same ID | Accepted on 6 December 2026. Built on a daemon, not on Kubernetes. |
| 22 | The async Python client has its own HTTP code on asyncio and the standard library. Both clients get their requests and answers from one module | Accepted on 6 December 2026 |
| 23 | Releases on GitHub Releases and GHCR, attested with the artifact attestations of GitHub | Accepted on 6 December 2026. Each release from 0.1.0 of 6 December 2026 uses it. |
| 24 | A terminal session is an exec of the engine on a terminal, over one upgraded connection with frames | Accepted on 7 December 2026. On a daemon only. |
| 25 | One command puts an agent in a sandbox: a CLI feature, a snapshot as its cache, and the key only in the session | Accepted on 8 December 2026 |
| 26 | A port bridge is an exec of the helper on one connection with raw bytes | Accepted on 8 December 2026. On a daemon only. |
| 28 | A third isolation mode: a sandbox is a folder and a Linux user, with no container | Accepted on 10 December 2026. For your own code only. |

## 1. Sandboxes for agents first, open source, on your own machine

**Context.** Hosted sandbox services are closed, or they have no GPU, or you cannot run them on your own machine.
The open-source projects that have a GPU are large platforms with many components.

**Decision.** boxfork is an open-source project with the Apache-2.0 licence.
The first stage is self-hosted: the user runs one binary on a machine that the user owns or rents.
A hosted service can come later. It will run the same open code.
Work for CI/CD is not in the plan now. The design leaves space for it.

**Reason.** The users that hosted services do not serve are these:

- Users who cannot send code or data to a third party.
- Users who already own or rent GPU machines.
- Users with constant, heavy use, for whom a price for each second is too high.

**Cost.** The user must operate one machine. A machine with a GPU costs money while it is on, also when no sandbox uses it.
With the Apache-2.0 licence, a different company can host the same code as a service.

## 2. gVisor on a container engine first, a microVM backend later

**Context.** A sandbox runs code that nobody trusts. The isolation must be stronger than a plain container.
The two common answers are a microVM (Firecracker, Cloud Hypervisor) and gVisor.

**Decision.** Version 1 runs each sandbox as a container under gVisor (`runsc`) when gVisor is installed.
A plain container is a fallback. The daemon marks it clearly as suitable only for code that you trust.
The engine is behind an interface, so that a microVM backend can come later with no change to the API.

**Reason.**

- A microVM needs KVM. Many cloud machines, and many rented GPU machines, do not give KVM. gVisor runs on a usual Linux machine.
- Firecracker has no support for a GPU. gVisor has support for NVIDIA GPUs.
- The same binary then runs on a laptop for development and on a cloud machine.

**Cost.**

- The boundary of gVisor is strong, but the boundary of a microVM is stronger.
- With a GPU, the code in the sandbox talks to the NVIDIA driver. gVisor protects less against a defect in that driver.
- A sandbox cannot run Docker.
- A snapshot cannot keep the memory of a sandbox. See decision 7.

## 3. One Go binary, no database, no Kubernetes

**Context.** The aim is a tool that one person can install with one command and understand in one day.

**Decision.** The daemon, the CLI and the MCP server are one Go binary, `boxfork`.
The helper is a second small Go binary. The build embeds it in the first.
The repository has no Go dependency outside the standard library.

**Reason.** Go gives one static file for each chip type, and the cross-build is one command.
The daemon holds many connections at the same time, and Go does that well with small code.
We measured where the time of a command goes: almost all of it was in the engine, not in the daemon.
A faster language does not change that.

**Cost.** One machine is the limit of version 1. Work for more than one machine is a later stage.
Without dependencies, the project must contain its own small clients for the Docker Engine API and for MCP.

## 4. The daemon speaks the Docker Engine API directly

**Decision.** The daemon sends HTTP requests to the socket of the engine. It does not use the Docker SDK.

**Reason.** The daemon uses a small part of the API. The direct client keeps the binary small and the build simple.
The same client works with Podman, which gives a compatible API.

**Cost.** We must follow changes in the Engine API ourselves.
Podman differs from Docker in some answers. [internals/engine.md](internals/engine.md) lists the differences that we found.

## 5. A helper in each sandbox, and no network connection into a sandbox

**Context.** The daemon must run commands and read and write files in a sandbox.
A common design puts a server in the sandbox, and the daemon connects to it over the network.

**Decision.** The daemon copies a small helper into each sandbox.
For each operation, the daemon asks the engine to run the helper.
The daemon talks to the helper through the input and the output of that process.
The daemon opens no network connection into a sandbox.

**Reason.**

- A sandbox with no network is fully controllable.
- A sandbox has no open port that other code can attack.
- An idle sandbox runs only its first process, so it uses almost no memory and no CPU.

**Cost.** Each new process that the engine starts costs time. Decision 13 removes most of that cost for commands.
The helper runs in the sandbox, so the code in the sandbox can kill it or stop it.
The daemon must not trust anything that the helper sends.

## 6. One whole GPU for one sandbox

**Decision.** A sandbox gets whole GPUs: one or more. Each GPU goes to a maximum of one sandbox. Two sandboxes never share a GPU.

**Reason.** Code that nobody trusts must not read the memory of the GPU of a different sandbox.
A whole device is also simple to count, to check and to release.

**Cost.** The number of GPU sandboxes on a machine is the number of GPUs in the machine.
A mode that shares a GPU between sandboxes that you trust is in the roadmap, as an option that the administrator must permit.

## 7. A snapshot keeps files only

**Decision.** A snapshot is the files of a sandbox. The engine saves them as an image while the sandbox is frozen.
A fork is a snapshot plus one or more new sandboxes from that snapshot.
A process that ran in the sandbox does not continue in the copy.

**Reason.** The engine already has copy-on-write layers, so a snapshot is fast and the copies share the data that did not change.
This covers the common pattern for an agent: prepare an environment one time, then make many copies of it.

**Cost.** The copy must start its processes again. Memory is lost, also the memory of a GPU.
A snapshot that keeps the memory needs the microVM backend.

## 8. One state file in JSON

**Decision.** The daemon keeps its records in one JSON file in its data directory. It writes the file again after each change.

**Reason.** The number of records on one machine is small. A file needs no database server, and a person can read it.
The engine is the second source of truth: each container and each image of boxfork has labels.
When the daemon starts, it compares the file with the engine and corrects the differences.

**Cost.** Each change writes the full file. This does not scale to many thousands of records.
Two daemons cannot share one file or one engine.

## 9. One API key for one daemon

**Decision.** In version 1 the daemon has one API key. It makes the key when it starts for the first time.

**Reason.** One user or one team operates one machine. More keys add work that only a hosted service needs.

**Cost.** Each client that has the key sees and controls all sandboxes.
More than one key, limits for each key and records of use belong to the hosted stage.

## 10. No model in the daemon

**Decision.** The daemon contains no code for a model and calls no model.
A model reaches a sandbox through one of four doors: the MCP server, the tool kit, the Python SDK or the HTTP API.

**Reason.** The same sandbox then works with all models, and also with no model.
The project has no account, no licence key and no telemetry, and it works on a network with no internet.

**Cost.** The project gives no agent of its own. The user brings the model and the loop.

## 11. Python gets new features first, and TypeScript follows

**Decision.** New features go into the Python SDK first.
The TypeScript SDK in `sdk/typescript` gets them after that. Issue [#55](https://github.com/mvplab-ai/boxfork/issues/55) brings it level, in the stage "Version 2: reach".
On 5 December 2026 it had all calls except the pool calls.

The first form of this decision was "Python is the only SDK that gets new work". The owner changed it on 5 December 2026 ([#31](https://github.com/mvplab-ai/boxfork/issues/31)).

**Reason.** The users of version 2 (reinforcement learning, evaluation) work in Python, so Python gets the features first.
TypeScript is the language of many agent applications, so its SDK stays and follows.
The HTTP API and the MCP server serve all other languages.

**Cost.** A user of TypeScript gets a new feature later than a user of Python. The project keeps two SDKs and two sets of tests.

## 12. A pool hands out sandboxes that already run

**Context.** We measured the time to create a sandbox. Almost all of it is the time that the engine needs to start a container.
gVisor adds almost nothing to it.

**Decision.** The daemon can keep a pool of started sandboxes for an image or a snapshot.
A create that matches a pool gets one of them at once. The daemon then fills the pool again.

**Reason.** On the test machine, a create took a median of 139 ms without a pool and 1.5 ms from a pool.

**Cost.** A waiting sandbox holds memory. A pool serves only a create with the same image, CPU count, memory and network setting.
A create with a GPU, with environment variables or with volumes of its own does not come from a pool.

## 13. One kept connection for the commands of a sandbox

**Context.** After decision 5, each command made the engine start a new process in the sandbox.
We first estimated that a kept connection had little to gain. The measurement showed that the estimate was wrong.
On the test machine a command took 13 ms, and the start of the process by the engine was almost 10 ms of that.

**Decision.** The first command in a sandbox starts the helper in its `serve` mode, and the daemon keeps that connection open.
The daemon sends each later command through the same connection. It closes a connection that nobody used for one minute.

**Reason.** On the test machine a command after the first took a median of 4 ms.
An idle sandbox still returns to only its first process, so decision 5 keeps its benefit.

**Cost.** While the connection is open, the helper holds about 15 MB of the memory of the sandbox.
The protocol has more states, and the daemon needs defences against a helper that code in the sandbox kills, stops or replaces.
Commands with streamed output and file operations do not use the kept connection now.

## 14. Version 1 and version 2, with a proof between them

**Decision.** Version 1 is a GPU sandbox that works on one machine. Version 2 makes it faster and complete.
Between them is a proof: version 1 must run on real hardware and on real cloud accounts, with measured times.

**Reason.** The measurements decide the order of the speed work. Decisions 12 and 13 came from them.

**Cost.** The proof needs hardware and accounts that the project does not have now.
The work on version 2 started before the proof was complete. [ROADMAP.md](../ROADMAP.md) lists what is not proven.

## 15. Documentation in Simplified Technical English, in the repository

**Decision.** All documentation follows the rules in [STYLE.md](STYLE.md). It lives in the repository.
The [wiki](https://github.com/mvplab-ai/boxfork/wiki) is only a guide: it has a home page, a FAQ and links into `docs/`.
The wiki has no documentation of its own, so that no page in it can become different from the code.

**Reason.** Many contributors and users do not have English as their first language.
A page in the repository changes in the same pull request as the code, and a reviewer sees both.

**Cost.** A page takes longer to write. The checker finds only the mechanical errors.

## 16. The name is boxfork

**Context.** The first name of the project was `agentbox`, as a temporary name.
On 5 December 2026 we checked 89 names on GitHub, PyPI and npm.
We also checked the monthly Google searches for the names and for the words of this field.

- Three active projects in the same field have the name `agentbox`. The most popular has 591 stars. The names `agentbox` on PyPI and on npm belong to other projects.
- Google gets about 5,400 searches each month for `agentbox`. These searches go to the other projects.
- `agent-sandbox` is the name of a Kubernetes project with 4,833 stars. The words "agent sandbox" get about 3,600 searches each month, and that project holds them.
- The words with the most searches in this field are "ai sandbox" (about 4,400 each month), "agent sandbox" (about 3,600) and "code interpreter" (about 3,600).

**Decision.** The name is `boxfork`: a box, which is the sandbox, and fork, which is its main feature.
The binary, the CLI, the Go module and the packages of the two SDKs use this name.
The variables `BOXFORK_*`, the labels, the paths and the repository also use it.

**Reason.** On 5 December 2026, no repository on GitHub had this name.
The name was free on PyPI and npm, and as a GitHub account.
The domains `boxfork.dev`, `boxfork.ai` and `boxfork.io` were free.

Nobody searched for the word, and the web pages with the word were not about software.
Thus a search for `boxfork` can find this project first.
A name that is also a common phrase cannot do this, because older pages hold that phrase.

The README, the description of the repository and its topics contain the words with the most searches: "AI sandbox", "agent sandbox" and "code interpreter".
That text, not the name, brings the searches for these words.

**Cost.** The change touched 118 files before the first release.
`boxfork.com` belongs to somebody else.
We did not do a trademark search.

## 17. Clusters run on Kubernetes, with boxfork resources of their own

**Context.** Versions 1 and 2 run on one machine. Users need more machines, Kubernetes, and machines in more than one cluster or cloud.
Kubernetes already places work on nodes, counts GPUs, applies quotas and controls access.

**Decision.**

- One machine: the binary of decision 3 does not change.
- Kubernetes: an operator, `boxfork-operator`, is a second binary in its own Go module.
  The core binary thus gets no Kubernetes libraries.
- The operator has its own custom resources in the API group `boxfork.dev`: `Sandbox`, `SandboxSnapshot` and `SandboxPool`.
- Each `Sandbox` is a pod with the `RuntimeClass` for gVisor. Its GPUs come from the resource `nvidia.com/gpu`.
- A network policy blocks traffic between sandboxes and to the metadata service of the cloud.
- A node agent saves the files of a sandbox as an image in a registry of the cluster.
  A fork is a snapshot and the sandboxes made from it.
- An API service in the cluster speaks the HTTP API of boxfork. The SDKs, the CLI, the MCP server and the tool kit thus work with no change.
- A few machines without Kubernetes: install k3s, then the operator.
- More than one cluster or cloud: a control service, `boxfork control`, has one instance and one SQLite file.
  The API service of each cluster connects out to it. The control service puts each sandbox in a cluster by its labels.

**Reason.** A scheduler of our own does again what Kubernetes does.
It also counts GPUs outside Kubernetes, which conflicts with the GPU plugin of Kubernetes.
Custom resources let a team use `kubectl`, its access rules and GitOps for sandboxes.

**Other choices.**

- A control service of our own with a daemon on each node, for machines without Kubernetes. Not selected: it does again what Kubernetes does.
- The `Sandbox` resource of [kubernetes-sigs/agent-sandbox](https://github.com/kubernetes-sigs/agent-sandbox), version 1.0.13 on 5 December 2026. The owner selected resources of our own: full control and no dependency on a different project.

**Cost.**

- A cluster needs Kubernetes, and the operator is a second binary to build, test and release.
- A pod starts slower than a container on Docker. Pools hide this time.
- Snapshots on Kubernetes need a registry.
- boxfork competes with kubernetes-sigs/agent-sandbox, which had 4,833 stars on 5 December 2026.
- The control service has one instance. If it stops, the sandboxes continue to run, but calls through it wait.


## 18. The control service: connections that the daemons open, and a module of its own

**Context.** Decision 17 gives one control service for many clusters. A cluster often has no address that the control service can reach, and an open port on a GPU machine is a risk.
The control service must keep its records in one SQLite file. The core binary has no dependencies outside the standard library of Go.

**Decision.**

- The control service is the binary `boxfork-control` in the Go module `boxfork/control`, in the directory `control/`. Only that module uses the SQLite driver `modernc.org/sqlite`, which is pure Go.
- A daemon joins with `boxfork serve --join <address>`. It opens connections to the control service and keeps 4 of them idle. It has no open port for the control service.
- Each connection carries one request and its answer. The daemon serves the request with its normal API handler. Then the two ends close the connection, and the daemon opens a new one.
- A join token for each cluster authenticates the connections. A request on such a connection needs no API key of the daemon.
- A create can give `placement`, the labels of a cluster. A daemon accepts the field and ignores it.

**Reason.** One request on one connection gives each request a full TCP connection. Thus a streamed command, a large file and an upgraded connection work as on a direct connection, with only the standard library.
A request does not wait for a different request on the same connection.
SQLite in a module of its own keeps the core binary without dependencies and without cgo.

**Other choices.**

- One connection with many requests in it, with HTTP/2 or a multiplexer such as yamux. Not selected: it needs a library or much code of our own, and a slow request can slow the others.
- The control service connects to each daemon. Not selected: each daemon then needs an address and an open port that the control service can reach.
- `boxfork control`, a command of the core binary. Not selected: the SQLite driver then goes into the core binary.

**Cost.**

- Each request needs a new TCP connection, and a TLS handshake with `https`. A burst of more than 4 requests at one time waits for new connections.
- The control service writes the report of a cluster for each new connection: one small write for each request.
- A program with a join token can take the place of its cluster and get the requests for that cluster.
- The control service has one instance and one file.

## 19. Snapshots on Kubernetes: a node agent and a registry. Pools stay in the API service

**Context.** Decision 17 gives a node agent, the resource `SandboxSnapshot` and the resource `SandboxPool`.
The manager already does snapshots, forks, suspensions and pools through the engine interface: `Commit`, `LocalImage`, `RemoveImage` and `Create`.
On Kubernetes, containerd keeps the files of a container on its node only. A pod from a snapshot can start on a different node.

**Decision.**

- A `SandboxSnapshot` object holds the files of one sandbox. The Kubernetes engine implements `Commit`, `LocalImage` and `RemoveImage` with these objects, so the manager does not change.
- The node agent is the mode `agent` of `boxfork-operator`, in a DaemonSet. It watches `SandboxSnapshot` objects and opens no port.
- The agent on the node of the pod saves the files through the socket of containerd. It pauses the container, gets the difference from containerd, and resumes the container.
- The agent puts the difference on the image of the container as one more layer, and pushes the image to a registry. A pod pulls it by digest on any node.
- The chart runs a registry, `registry:3` of the CNCF Distribution project, with two logins. The agent pushes and deletes with the push login, at a registry in the cluster only.
  The nodes pull with the pull login from a second, read-only registry on the same files, at `localhost` and its node port. A user can give a registry of their own.
- The agent and the registry run in a namespace of their own. The API service has no right there.
  The namespace of the release, where the operator makes pods, must have the Pod Security level `baseline`.
- Pools stay in the manager of the API service, on the Kubernetes engine. There is no `SandboxPool` resource.

**Reason.**

- The manager owns the state of each pool: which creates it serves, the limit for all pools, the refill and the record.
  A `SandboxPool` resource puts a second owner of the same state in a different process.
- The API service has one replica (decision 8), so one owner in it is sufficient.
- The agent has the socket of containerd, which is equal to root on the node. A watch needs no open port, so nothing on the network can call the agent.
- containerd pulls from `localhost` without TLS and without a change to the configuration of the node.
- containerd makes the difference itself. The agent needs no tool on the node, such as `nerdctl`, and no shell.

**Other choices.**

- A `SandboxPool` resource with a controller that keeps Sandbox objects ready. Not selected: two owners of the state of the pools, and a create through the HTTP API still goes through the manager.
- An agent with an HTTP port that the API service calls. Not selected: an open port on the part with the most rights.
- A copy of the files from node to node without a registry. Not selected: each agent then needs a port, and the kubelet pulls images only from a registry.
- `nerdctl commit` on the node, as in the spike of phase 2. Not selected: each node then needs `nerdctl`.
- One login of the registry for the agent and the nodes. Not selected: each node, and each person who reads the pull Secret, can then change or delete the image of a snapshot.
- A token server that gives each login its rights, or a proxy that lets only pulls through. Not selected: each is one more part to run and to keep safe.
  Two processes of the same image on the same volume need no new code.
- The agent and the registry in the namespace of the release. Not selected: the API service can run processes in each pod of that namespace, and the agent is root on its node.

**Cost.**

- The cluster needs a registry and storage for it. The registry does not free the space of deleted layers by itself.
- The agent can do all that containerd can do on its node. A fault in the agent is a fault with root rights.
- Some nodes delete the layers of an image after they unpack them (`discard_unpacked_layers`, as on kind).
  The agent then gets these layers again from the registry of the image. That needs an image that the agent can pull without a login.
- The pull from `localhost` needs node ports on `localhost`. The `iptables` mode of kube-proxy gives them by default.
- `kubectl` cannot make a pool.
- The registry pod has two containers. The node port is open on each address of each node: keep it from outside the cluster with a firewall.
- A cluster administrator must label the namespace of the release with the Pod Security level `baseline` before the install.

## 20. A drain moves the sandboxes of a node: a budget refuses the eviction, and the operator moves each sandbox when the node is marked

**Context.** Kubernetes empties a node for an upgrade, a repair, or a smaller node pool.
`kubectl drain`, the cluster autoscaler and Karpenter first mark the node: they cordon it, or they give it a taint.
Then they evict each pod through the eviction API. A sandbox pod that Kubernetes evicts loses the files of the sandbox.
The node agent of decision 19 can save these files, and a pod can start from them on a different node.

**Decision.**

- Each Sandbox object gets a PodDisruptionBudget with `minAvailable: 1` for its pod. The eviction API then refuses the eviction of a pod that runs, with the status 429.
  The budget does not count the next pod of a move until the move ends in it.
  `kubectl drain` tries again each 5 seconds.
- The operator watches the nodes. A marked node is cordoned, or it has the taint of the cluster autoscaler or of Karpenter for a node to remove.
- The operator moves each running sandbox off a marked node:
  1. It makes a SandboxSnapshot. The node agent pauses the sandbox, saves its files, and keeps it paused.
  2. It makes the next pod from the saved files. The next pod has the name `<sandbox>-m<moves>`. The pod that leaves stays, paused.
  3. When the next pod runs under the network policy, the operator deletes the pod that leaves. The drain then finds no pod of the sandbox on the node.
- A move that cannot end goes back: the operator deletes the next pod, and the agent resumes the sandbox in the pod that leaves.
  The move is then `Failed`, and the drain waits. Limits of time end a save or a start that does not end.
  A failed move starts again 3 times while the node stays marked.
- The Sandbox object, and thus the ID of the sandbox, does not change. The API service holds a command until the move ends.
  It stops each command in the pod that a move holds, so the client sees the failure.
- The processes of the sandbox do not move. As with snapshots, forks and suspensions, only the files move. See decision 7.
- With `snapshots.enabled=false` or `snapshots.moveOnDrain=false`, the operator makes no budget and moves nothing.
  It deletes the budgets that it made before, and ends each move under way.

**Reason.**

- The budget uses only what Kubernetes has. Each tool that empties a node uses the eviction API, and each one obeys a budget.
- Each of these tools marks the node before the first eviction. Thus the operator sees the drain in the node object, with a right to read nodes.
- The phase of the Sandbox stays `Running`. The node agent, the engine and `Manager.Adopt` see one sandbox through the move.
- The sandbox is paused from the save to the end of the move, so no write that a client saw end is lost.
- The pod that leaves goes only when the next pod runs. Thus a move never leaves the sandbox without a pod.
- The budget counts only the pod that the sandbox runs in. With two healthy pods in the budget, a drain can evict the pod that leaves before the move ends.
- One operator runs at a time, with the strategy `Recreate` and a lease. Two operators can each delete one of the two pods of a move.
- The next pod gets a new name because `kubectl drain` evicts a pod by its name, with no UID.
  A next pod with the old name on a different node gets the same eviction, and its budget refuses it for ever. We read the eviction loop in `k8s.io/kubectl/pkg/drain` to find this.

**Other choices.**

- A validating admission webhook on `pods/eviction`. It starts a move and refuses the eviction until the move ends.
  Not selected: the webhook needs a TLS certificate, a Service and a port on the operator, and the API server must reach that port.
  If the webhook does not answer, either each eviction of the namespace fails, or the sandboxes lose their files.
- The same name for the next pod. Not selected: see the reasons above.
- The delete of the pod that leaves before the start of the next pod. This order needs no space in a quota for one more pod, and lets a `ReadWriteOnce` volume move.
  Not selected: a next pod that cannot start then leaves the sandbox without a pod, and the move cannot go back.
- A move in the API service, with a suspension and a wake. Not selected: the manager has no record of a Sandbox object that kubectl made, and a wake makes a new Sandbox object.
- One budget for all sandbox pods. Not selected: for the pods of an owner that is not a workload, Kubernetes accepts only an integer `minAvailable`. That integer must then follow the number of sandboxes.

**Cost.**

- A cordon alone also moves the sandboxes of the node, and the sandboxes lose their processes. There is no cordon that keeps them where they are.
- A drain waits for the operator and the node agent. If the operator does not run, or the move fails, the drain waits until a person acts.
  `kubectl drain --disable-eviction` deletes the pods past the budget, and the sandboxes lose their files.
- The operator gets more rights: delete pods and PodDisruptionBudgets, and make PodDisruptionBudgets and SandboxSnapshots in the namespace of the release.
  It also reads nodes, and lists the pods of the node agent.
- The cluster autoscaler does not remove a node with a sandbox: the budget blocks it. Karpenter does not remove such a node for a consolidation or a drift.
  A GPU node with an idle sandbox stays until the sandbox ends or a person drains the node.
- Karpenter marks a node with a sandbox only for a forced disruption, such as the expiry of the node. It waits for the budget only until its `terminationGracePeriod`.
- During a move, the sandbox has two pods. A quota must have space for one more pod.
  A sandbox with a `ReadWriteOnce` volume cannot move: the next pod cannot attach the volume while the pod that leaves uses it.
- The node agent must run on each node where sandboxes run. A move off a node without an agent fails.
- Each move keeps a SandboxSnapshot, and its image in the registry, until the Sandbox is deleted.
- A command waits while the sandbox moves, for a maximum of `--start-timeout`. A command that runs when the move starts fails.
  Its process continues if the move fails, so the client must run it again only if that is safe.

## 21. A reset gives a sandbox a new container from the snapshot, under the same ID

**Context.** In reinforcement learning, each episode starts from the same state.
Before this decision, a client killed the sandbox and created a new one from a snapshot. The ID then changed for each episode.
Issue [#13](https://github.com/mvplab-ai/boxfork/issues/13) asks for a reset that keeps the ID.

**Decision.**

- `POST /v1/sandboxes/{id}/reset` with a `snapshot` gives the sandbox a new container, made from the snapshot. The sandbox keeps its record and its ID.
- Make before break: the sandbox moves into the new container only when it runs. Then the daemon removes the old container, before it answers.
  A reset that fails leaves the sandbox in its old container.
- The reset keeps the ID, the timeout, the settings, the metadata, the volumes, the network setting and the GPUs. It drops the files outside the volumes, the processes and the kept connection.
- A command or a file operation in progress fails with the code `sandbox_reset`. A command that arrives during the reset waits, and then runs in the new container.
  A download whose data started to arrive cannot get a code: its status 200 came first. It ends before `Content-Length` bytes arrive.
- The snapshot can be a snapshot of a different sandbox. The reset uses the settings of the sandbox and only the files of the snapshot.
- A reset of a suspended sandbox makes it run on the snapshot. A paused sandbox is refused: its frozen processes are the state of a client.
- A pool of the snapshot gives its container when the shape is the same and the sandbox has no GPU.
- The point of commit is the write of the state file. A daemon that stops before or after it has one container for the sandbox at its next start.
- On Kubernetes, the reset is not built. The API service refuses it with `unsupported`.

**Reason.**

- A container from the snapshot is the same path as a create from a snapshot and a wake. It has tests and proofs, and it gives the files of the snapshot exactly.
- A copy of the files into the old container does not remove the changes in directories that the snapshot does not have. It also does not stop the processes.
- Make before break keeps the old container until the new one runs. Thus a failed start, a failed GPU check or a full disk does not leave the sandbox without a container.
- The daemon removes the old container before it answers. Thus no process of the old container writes to the volumes or uses the GPUs after the reset.
  If the engine does not remove the old container, the daemon stops its processes and waits until the engine says that it does not run. If the engine does not stop it, the reset gives an error that says so.
- Each operation in progress gets a clear error. Thus a client never gets a success from a container that the sandbox no longer has.
- A snapshot of a different sandbox costs nothing more, and an RL trainer often prepares one sandbox and resets many sandboxes to its snapshot.

**Other choices.**

- Kill and create under the same ID. Not selected: the GPUs go back to the allocator between the two steps, and a different client can take them. A failed create also leaves no sandbox.
- A copy of the snapshot files into the container that runs. Not selected: see the reasons above.
- Removal of the old container after the answer. Not selected: the processes of the old container can then write to a shared volume after the client starts the next episode.

**Cost.**

- A reset without a pool takes the time of a container start from the snapshot, plus the removal of the old container. See [performance.md](performance.md#reset-a-sandbox).
- A reset from a pool removes the start of the container, but not the removal of the old container. The removal is the limit.
- During a reset, the sandbox has two containers. With a GPU, both have the same devices from the start of the new one to the removal of the old one.
  A process of the old container can use the GPU in that time, also during the GPU check of the new container.
- A container of a pool has no GPU and no environment variables. A reset with a GPU or with `env` does not use a pool.
- The leases of commands are more code than the count of uses that they replace.
- An old container that the engine does not remove or stop makes the reset fail with 500. The sandbox is in the new container all the same. The daemon removes the old container later.

## 22. The async Python client has its own HTTP code on asyncio and the standard library

**Context.** A trainer for reinforcement learning drives hundreds of sandboxes from one program.
With the sync client, each sandbox needs a thread. A thread that waits in `urllib` cannot be stopped. Thus its command continues on the daemon.
Issue [#14](https://github.com/mvplab-ai/boxfork/issues/14) asks for an async client with the same calls as the sync client.

The SDK uses only the standard library of Python. It has no dependencies.

**Decision.**

- `boxfork.aio` has `AsyncSandbox`, `AsyncSnapshot`, `AsyncVolume`, `AsyncPool`, `gpus`, `host_info` and `run_steps`. Each has the calls of its sync twin, with the same names and the same arguments.
- The async client has its own HTTP/1.1 client on asyncio streams, in [sdk/python/src/boxfork/_ahttp.py](../sdk/python/src/boxfork/_ahttp.py). It uses only the standard library: `asyncio`, `ssl`, `http.client` for the headers, and `urllib.request` for the proxy settings.
- It does only what the API of the daemon needs:
  - a request with a JSON body or a file body
  - an answer with a length, in chunks, or to the end of the connection
  - TLS, and an HTTP proxy for a daemon on a different machine.
- It keeps the rules of the sync client. It does not follow a redirect. It does not use a proxy for a local daemon. The API key does not go to a proxy.
- The calls of one event loop to one address share connections. At most `BOXFORK_MAX_CONNECTIONS` connections are open at one time, 100 if the variable is not set. A call above the limit waits for a free connection.
  A bridge to a port of a sandbox (decision 26) is outside that set.
  It opens a connection of its own, because it lasts as long as its client needs the port.
  A connection of the set that a bridge held is a connection no other call can have.
- A connection goes back to the shared set only when the client read its answer to the end. When no call is in progress, the client closes all connections.
- A cancelled call closes its connection. The daemon then stops the command of the call.
- [sdk/python/src/boxfork/_api.py](../sdk/python/src/boxfork/_api.py) is the one place for the shapes. It makes each request, reads each answer and changes each error answer into an exception, for the two clients. It does no input or output.
- The data classes are the same classes in the two clients: `SandboxInfo`, `CommandResult`, `Entry`, `Mount` and `GPU`.
- The `Toolkit` stays sync only.

**Reason.**

- A dependency such as `httpx` or `aiohttp` breaks the promise of no dependencies. As an optional extra, it gives a second set of proxy and redirect rules to keep the same as the rules of the sync client.
- The API of the daemon needs a small part of HTTP/1.1. The client is 447 lines, and the tests of both clients cover it.
- `asyncio.to_thread` around the sync client needs one thread for each call in progress. It also does not stop a cancelled call: the thread continues to wait.
- One module for the shapes makes it impossible for the two clients to send different requests or to raise different errors for the same answer.
  A test makes sure that the two clients have the same public calls with the same arguments.
- The limit of connections keeps a program with many sandboxes from opening one socket for each call. 100 is the default limit of `aiohttp` and `httpx`.
- The `Toolkit` does a few tool calls for each turn of a model, and it can be used from many threads. `asyncio.to_thread(kit.run_tool_call, call)` is enough. A second copy of its session rules gives two copies of the code that is most difficult to get correct.

**Other choices.**

- `httpx` as a dependency. Not selected: see the reasons above.
- `aiohttp` or `httpx` as an optional extra, for example `boxfork[async]`. Not selected: see the reasons above.
- An async client that calls the sync client in threads. Not selected: a cancel does not stop the call.
- One client that is async, with a sync wrapper. Not selected: the sync client then needs an event loop in each call. It then cannot run in a program that has a running loop.

**Cost.**

- We keep an HTTP client. It does not do HTTP/2, a redirect or a second try.
- A call on a connection that the daemon closes at the same time fails with `DaemonUnreachable`. The client does not send it again, because a second create or a second command is not safe. The daemon closes a connection after 2 minutes without a request.
- An `AsyncToolkit` is not built. An async program uses `asyncio.to_thread` for the tool kit.
- The tests of the sync client also run against the async client, through a bridge in [sdk/python/tests/clients.py](../sdk/python/tests/clients.py). The bridge is test code that we must keep.

## 23. Releases on GitHub Releases and GHCR, attested with the artifact attestations of GitHub

**Context.** `make dist` builds the archives, the installer and their checksums, but no public address had them.
Thus the install in the guides needed a build first (issue [#27](https://github.com/mvplab-ai/boxfork/issues/27)).
A user must be able to make sure that a file is the file that the project built.
A checksum from the address of the file does not prove this. A person who can change the file can also change the checksum.

**Decision.**

- A tag `vMAJOR.MINOR.PATCH` on `main` starts [.github/workflows/release.yml](../.github/workflows/release.yml). [releasing.md](releasing.md) gives the steps.
- The files go to a GitHub Release of the tag: the two archives and `install.sh`, each with a `.sha256` file. Also `cloud-startup.sh`, `SHA256SUMS` and the attestation bundle.
  `cloud-startup.sh` has no `.sha256` file, because a user often changes it before use. `SHA256SUMS` has its checksum.
- The images go to GHCR as `ghcr.io/mvplab-ai/<name>:<version>`, for amd64 and arm64: `boxfork`, `boxfork-operator`, `boxfork-helper` and `boxfork-control`.
- Each file and each image gets a provenance attestation from [actions/attest-build-provenance](https://github.com/actions/attest-build-provenance).
  The attestation is signed keyless with Sigstore: the certificate names the workflow, the commit and the tag. It goes to the public transparency log.
- The workflow tests before it publishes. It runs `fast` and `e2e`, and it installs each archive on a runner of its chip type. It runs each image on amd64 and on arm64.
  After the publication, it installs the release with the command of the release notes, and it verifies one archive and one image.
- The workflow publishes the files and images that it tested: it pushes the image file that the build wrote, and it does not build again. The push keeps the digest of the file, and the workflow compares it with the digest that the build recorded.
- The jobs that publish run in the GitHub environment `release`, which only tags `v*` can deploy to.
- A dry run builds and tests the same files and publishes nothing.

**Reason.**

- GitHub Releases and GHCR are free for a public repository, and they need no service of our own. The address of a file is fixed by its tag.
- An attestation says more than a signature. It names the repository, the workflow, the commit and the run that built the file. A signature with `cosign sign-blob` says only that the workflow signed it.
- One action attests the files and the images. `cosign` needs a second tool in the workflow and a second set of steps for the images.
- A user verifies with one command, `gh attestation verify` with `--repo`, `--signer-workflow` and `--source-ref`. The command then accepts only an attestation from `release.yml`, in a run for the tag. With `--repo` only, it also accepts an attestation from a different workflow or branch of the repository. The bundle in the release is a Sigstore bundle, so other Sigstore tools such as `cosign` can also verify it.
- The release copy of `install.sh` contains the address of its own release. Thus `curl .../install.sh | sudo sh` installs the archive of the same version, and it gets the checksum over HTTPS from GitHub.

**Other choices.**

- `cosign sign-blob` with a `.sig` and a `.pem` for each file. Not selected: see the reasons above.
- A GPG key of the project. Not selected: a key is a secret that we must keep, turn over and publish. Keyless signing has no key to lose.
- Our own server for the files, behind boxfork.dev. Not selected: it is one more service to run, and it gives no more trust than GitHub.
- A default release address in `scripts/install.sh` itself. Not selected: the installer in the repository has no release of its own. Its tests require that it asks for `--from`. `make dist RELEASE=...` writes the address into the copy in the release.

**Cost.**

- The trust is in GitHub and in Sigstore. A user who does not trust GitHub must build from the source.
- A dry run does not sign, so the steps that push and attest run only for a real release. The dry run pushes each image to a registry on the runner with the same `skopeo copy`, but not to GHCR.
- Only `vMAJOR.MINOR.PATCH` is a release. A tag such as `v1.0.0-rc.1` stops the workflow. A pre-release needs a change to the workflow.
- The workflow also runs `fast` and `e2e` for the tag. Thus a release cannot be faster than `e2e`. A dry run took 6 minutes on 6 December 2026.

## 24. A terminal session is an exec of the engine on a terminal, over one upgraded connection with frames

**Context.** A client ran a command in a sandbox and read its output. Nobody typed to a program in one.
A person who debugs wants a shell prompt. A coding agent that a person talks to needs the same thing.

Decision 5 put a helper in each sandbox, and decision 13 keeps one connection for commands.
The first question was thus whether a session goes that way.

**Decision.**

- The daemon asks the engine for an exec: `Engine.ExecTTY` on a terminal, and `Engine.ExecPipes` without one.
  Both are in [internal/engine/engine.go](../internal/engine/engine.go). The program in the sandbox is the user's own, and the helper is not in the path.
- A session runs with a terminal in the sandbox or without one, as `ssh` does with and without `-t`.
  The field `tty` of the request says which; absent it is a terminal.
  The CLI asks for a terminal exactly when its own input is one, and `--tty` or `--no-tty` says it outright.
- The route is `POST /v1/sandboxes/{id}/shell`. It answers `101 Switching Protocols` with `Upgrade: boxfork-shell`, and the connection becomes a stream of frames in both directions.
  One frame is a type byte, the length of the payload as four bytes with the biggest byte first, and the payload.
  The types are data, resize, exit, error output and end of input.
  The error output is for a session without a terminal. The end of input is for both kinds of session.
- A request without the headers of the upgrade gets 400 with the code `upgrade_required`, and the daemon starts nothing.
- The CLI puts the terminal of the person in raw mode exactly when the program in the sandbox has a terminal.
  With `--no-tty` at a keyboard the line discipline stays, as `ssh -T` leaves it.
  Thus it echoes, `Enter` sends a newline, `Ctrl-D` ends the input and `Ctrl-C` ends the CLI.
  A first build took the line discipline away in both kinds of session.
  It left no key that ended the session at all.
- A session takes a lease on the sandbox, as a command does ([internal/sandbox/suspend.go](../internal/sandbox/suspend.go)).
  Thus it wakes a suspended sandbox, and it keeps the sandbox from a suspension while it is open.
  The idle time starts again when it ends.
  The timeout of the sandbox still ends it, and a kill or a reset ends it.
- A control service and a cluster on Kubernetes refuse a session with the code `unsupported`.
  An engine says beforehand that it holds no session (`engine.NoSessions`), so a suspended sandbox is not woken only to be refused.

**Reason.**

- **Not the helper.** The helper runs a command and frames its two outputs. A terminal has neither: it joins the outputs into one stream, and it turns `Ctrl-C` into a signal for the program.
  A helper in the path must carry a terminal through its own protocol, which is the work the engine already does.
  The cost of the exec, about 10 ms, is nothing for a session that a person keeps open.
- **Frames, not raw bytes.** The connection carries more than the terminal. The size of the terminal goes up it, and the exit code of the program comes down it.
  A terminal gives no exit status of its own, so the daemon reads it from the engine and sends it as the last frame.
- **Two kinds of session, not one.** A terminal joins the two outputs, makes a signal from a key, and has a size.
  A person at a terminal needs all three. None of them fits a client whose own input is a pipe.
  The end of a pipe is the end of an input. A terminal has no input to close: the end of one there is a character.

  A first build pushed that character into the terminal, again and again, for a shell that was still starting.
  A command that ran longer than those tries never saw the end of its input.
  A character that arrived after the end of the session made a reset of the connection.

  So the end of the input is one frame in both kinds of session, and the client sends it once.
  Without a terminal the daemon closes the write half of its connection to the exec, and the program reads a real end of file.
  With a terminal the daemon writes the end-of-file character once.
  That is where the character belongs: the terminal of the sandbox is what reads it as the end of an input.
- **The two outputs apart, without a terminal.** The engine puts them on one stream with a header on each chunk, and the daemon keeps that one stream.
  `ExecStream.Next` gives one chunk at a time with the output it came from, and one reader of the daemon carries both.
  A program has two outputs. `boxfork shell --no-tty sbx -- make 2> errors.txt` must keep them apart, as `ssh` without `-t` does.

  Two streams were the first build, fed by a goroutine of the engine driver. That goroutine had no way out.
  A client that left while the program wrote to its error output stopped that write for good.
  The other stream then stayed open, and the session never ended.
  The program kept running in the sandbox, and the handler and the socket of the client leaked.

  One stream with one reader has no such state.
  A session that closes frees its reader, whichever output the program writes to.
- **The input is a stream with backpressure.** The daemon drops nothing of what a client types.
  One goroutine reads the frames and writes them to the program.
  A program that does not read its input thus stops the reading of the connection.
  The connection fills up and the client waits, as it does with `ssh`.

  A queue of one frame was the first build, and it dropped what did not fit.
  It lost about a third of a paste of one mebibyte.
  A script of 300 KB on a pipe hung, because the frames with `exit` were among those it dropped.

  The cost of the simpler design is accepted and documented.
  While a program reads none of its input, and its input buffer is full, a resize waits behind the unread input.
  A client that goes away is seen when the program next reads, writes or ends, or at the timeout of the sandbox.
- **One connection, not two.** Two connections need an identifier for the session, and rules for the one that breaks first.
  One connection ends in one way: the person goes, and the program in the sandbox goes with the terminal.
- **The lease.** The rules of a command are already in the lease. A session that holds one needs no new rule for suspend, for a kill or for a reset.
- **101, not a WebSocket.** A WebSocket needs its own handshake, its own frames and its own ping.
  The project has no dependency outside the standard library (decision 3), so we write and test that code ourselves.
  An upgrade to our own protocol is 50 lines on each side.

**Cost.**

- Only the standard input of the CLI chooses the kind of session.
  Where its outputs go does not, and neither does a command on its line.
  `ssh` chooses the other way for the second one: a command on its line gives a session without a terminal.
  Thus a person at a keyboard gives `--no-tty` to keep the two outputs of a program apart.
  The same line without the flag has a terminal, which joins the two outputs, and a file for the error output stays empty.
  The examples in [guide.md](guide.md) and [reference/cli.md](reference/cli.md) give the flag, and a check of [../scripts/proof/shell.sh](../scripts/proof/shell.sh) runs the one with the file.
- The route is the one route that is not a request and an answer. `curl` cannot drive it, and a proxy in front of the daemon must pass an upgrade through.
- The SDKs do not have it. A client in a different language must speak the frames.
- A control service cannot carry it. Each other call there is one request and one answer, which the service forwards or reads whole.
- A session does not use the kept connection, so each session costs one exec of the engine.
- A client that goes away does not end the program by itself.
  The engine keeps the terminal of the exec open after the daemon closes its connection to it, so nothing in the sandbox sees a hangup.
  Thus the daemon gives each session a name in the variable `BOXFORK_SESSION` and sends `SIGHUP` to the processes that carry it.
  That command goes through the helper, which is what the helper is for: a command that runs and ends.
  It is best effort: a program that ignores `SIGHUP` stays until the sandbox goes.
- The helper does the hangup itself, with the command `guest hangup <NAME>=<value>`.
  A line of shell needs `tr` and `grep`, which an image does not have to have.
  The first build reported a hangup in such an image that it did not do.
  A sandbox with a helper of an earlier build still gets the line of shell.
- The hangup finds a process by the environment and not by a terminal, so it reaches more than the hangup of a real terminal does.
  A process that the session started under `setsid`, or in a pane of `tmux`, carries the mark and gets the signal.
- Each way out of a session must send the hangup, and not only the one where the client closes.
  These also do: a connection that cannot be handed over, an upgrade that cannot be sent, and the stop of the daemon.
  So does an engine that started the program and gave back no stream for it.
  So does an engine that gives no exit status for a program whose stream ended.
  A paused sandbox takes no command, so the hangup of one named session waits for the resume of that sandbox.
- The daemon hangs up only the sessions that it knows, and a start of the daemon sends none.
  Two limits come with that, and both are accepted.
  After a daemon that was killed, and not stopped, the program of an open session runs on.
  The timeout of the sandbox is what ends it then.
  The daemon also never signals a job that a user left in the background of a session that ended cleanly.

  A search at the start was the first build: it sent one hangup for every process with a `BOXFORK_SESSION` in each running sandbox.
  It killed the background job of a session that ended cleanly, because such a job carries the mark for as long as it runs.
  That contradicts "sandboxes keep running" across a restart.
  A hangup of it that failed was kept for the next resume.
  That resume then ended a live session of the running daemon.

  One sandbox whose exec the engine did not start held the whole start of the daemon.
  The search also ran on Kubernetes, where no session can exist, at one exec for each running pod.
- A client that reads slowly keeps its output and its exit status. The daemon puts no deadline on what it writes to a client.
  TCP keep-alive on the connection is what finds a client that is really gone.
  Go puts it on each connection that it accepts, with 15 seconds of idle time, 15 seconds between the probes, and 9 probes.
  The connection of a session keeps it after the hijack.
  A deadline of 30 seconds on the exit frame was the first build, and `boxfork shell sbx | less` lost the status of its program to it.
- The cost of no deadline is the time that a client which is gone holds a session.
  It is 150 seconds with nothing left to send, and about 15 minutes while output waits for its acknowledgement.
  Linux sends no keep-alive probe in the second case. `net.ipv4.tcp_retries2` bounds the retransmission timer instead.
  `TCP_USER_TIMEOUT` for that case is not selected: it also ends the connection of a slow reader.
  [security.md](security.md) and [reference/http-api.md](reference/http-api.md) give the numbers.
- A daemon that stops ends the sessions it has and opens no new one: the route answers 503 with `daemon_stopping`.
  A client that is connected sees the session cut short, with no exit status, because the program did not end by itself.
  The hangups get five seconds, and the requests that are still running get five seconds after that.
  Thus a sandbox that answers slowly does not take the grace of the ordinary requests.
  `stopServing` in [../cmd/boxfork/main.go](../cmd/boxfork/main.go) has the two steps in that order.
  One context for both was the first build: its five seconds ran while the hangups used theirs, so a slow sandbox cut the requests short.
- The daemon registers a session under the lock that the stop takes for its list of open sessions.
  A session is thus refused or known, and the stop misses none.
  A first build read the state of the stop at the start of the request.
  It registered the session much later, after the engine started the program.
  A stop in that window took a list without that session, and nothing ended the program.
- The daemon ends the connection of a session in an order that is not a reset.
  It closes its write half first, and then reads away what the client still sends.
  A connection that is closed while input on it is unread is a reset on the other side.
  A reset drops the end of the output and the exit frame.
- A session that the sandbox ended gets no exit frame, and the daemon asks the engine for no status.
  A kill, a reset and the timeout of a sandbox end a session that way.
  The exec went with its container, and a status the engine still answers with is the status of the kill.
- The engine must give the terminal its size after the exec starts, not only in the exec.
  Docker with gVisor gave the terminal no size from the exec alone: `stty size` in the sandbox said `0 0`.
  So [internal/engine/docker.go](../internal/engine/docker.go) asks `POST /exec/{id}/resize` once the exec runs, as the engine's own client does.

**Other choices.**

- A session through the helper, as a new command of its protocol. Not selected: the helper then carries a terminal that the engine already carries.
  The protocol of the helper must also stay compatible (see [../CONTRIBUTING.md](../CONTRIBUTING.md#the-protocol-of-the-helper)).
- A WebSocket. Not selected: see the reason above.
- Two routes, one for each direction. Not selected: see the reason above.
- The frames of the helper, [internal/guest/proto.go](../internal/guest/proto.go), for the session as well. Not selected: those types mean standard output, standard error and a signal, which a terminal does not have. One name for one thing (decision 15).

## 25. One command puts an agent in a sandbox: a CLI feature, a snapshot as its cache, and the key only in the session

**Context.** A person who finds boxfork has a project and an agent, and no sandbox.
The parts of the work exist: create, a setup command, a snapshot, a file copy and a session (decision 24).
Nobody put them together, so the first steps of a new user were five commands and a page of documentation.

The question is where that one command belongs, and what it is permitted to keep.

**Decision.**

- `boxfork run` is a command of the CLI and not a route of the daemon.
  It is the calls that exist, in one order.
  These are the calls: create, the setup, the snapshot, the file copy, the session, and the copy back.
  [../cmd/boxfork/run.go](../cmd/boxfork/run.go) is the whole feature. The HTTP API does not change.
- A recipe is a preset of three flags: `--image`, `--setup` and the program on the line.
  The table `recipes` in that file is the whole list, and it has `claude` and `codex`.
  `--image` with `--setup` and a program is the same mechanism with no name.
- The snapshot of the setup is the cache.
  The first run of an image and a setup line installs the program and keeps the sandbox as a snapshot.
  Each run after it creates its sandbox from that snapshot.
  The metadata `boxfork.run.setup` holds a hash of the image and the setup line, and `boxfork.run.recipe` holds the name.
  The command finds the cache by that metadata and never by a name or an identifier.
  `--fresh` ignores the snapshot that is there and keeps a new one.
- A value of `--env` goes into the request that starts the program and into no other request.
  It is not in the create, not in the setup, and not in the snapshot or its metadata.
  It is not in the state file of the daemon, and not in the log of the daemon.
  Nothing of the environment of the person reaches the sandbox unless `--env` names it.
- The sandbox is kept when the program ends.
  The command asks the daemon whether the sandbox is there, and it then writes the identifier of the sandbox.
  It writes the command that gets the work and the command that removes it.
  A sandbox that is gone, or one whose timeout passed, gets two lines instead and no command.
  `--out` copies `/work` to a directory of the machine, and `--rm` removes the sandbox.
- A run that was given no `--timeout` asks for four hours.
  A daemon that permits less gives the most it permits, and the command says so in one line.
- One copy brings a directory of a sandbox to the machine, and `--out` and `boxfork cp` both use it.
  Each answer of the sandbox is the answer of an attacker.
  So the copy writes through `os.Root`, and it refuses each name that is not the name of one file.
  It makes directories and regular files only.
  The modes are boxfork's own, and the bounds are bounds of the whole tree.
  A git repository needs `--with-git`.
  [security.md](security.md#what-comes-back-from-a-sandbox-is-not-trusted) gives each guarantee and each gap.
- The command never destroys work.
  A program that does not end by itself, and a copy back that fails, keep the sandbox whatever `--rm` says.
  A copy that left something behind does the same, because that work is in the sandbox only.
  The end then prints the command that gets it, with `--with-git`.
- A run that fails before the program started leaves nothing.
  A session that the daemon refuses is such a failure: the program never started, so the sandbox goes.
  A run that fails after the setup keeps the snapshot of that setup, because the setup finished and the cache is whole.
- Each signal that ends the command runs the same clean-up.
  These are the signals: `SIGINT`, `SIGTERM`, `SIGHUP` and `SIGQUIT`.
  A signal during the session puts the terminal of the person back and lets the command write where the sandbox is.
  A second signal then ends the command at once, with a terminal and without one.
  The clean-up is the one part that no second signal cuts, because it is what removes the sandbox.
- A closed output does not end the command.
  The command ignores `SIGPIPE`, so a write with no reader fails and each way out of the run still runs.
  The cost is that a run whose output nobody reads goes on to its end, and writes that end to nobody.

**Reason.**

- **A CLI feature, not a route.** Each part of a run is a route that exists, and the daemon needs none of the new knowledge.
  The directory to copy, the variables to pass and the place for the work are all on the machine of the person.
  A route must carry the files of the project up to the daemon before it can do any of this.
  The daemon also stays one small binary with no new state (decision 3), and a control service forwards each call as it is.
  The cost is that each client must write the order for itself; the Python SDK can add it later.
- **A snapshot as the cache, not an image.** The daemon keeps snapshots already, and it starts a sandbox from one in 139 ms.
  An image of the agent needs a build tool, a registry and a name that two people can collide on.
  A snapshot needs none of these, and the person removes it with `boxfork rmsnapshot`.
- **The metadata, not a name.** A name in a shared space is a collision and a trust problem.
  A snapshot of somebody else with the right name becomes the program that runs.
  A hash of the image and the setup line is the identity of the cache.
  The person cannot set it by mistake.
- **The cache before the project.** The command takes the snapshot before it copies the directory.
  Each later run of the recipe starts from that snapshot, so work of one person in it goes to the next run.
  The order makes that impossible.
- **The key in the session only.** The three other places are each a place that outlives the run or that a second person reads.
  A snapshot is shared by every later run of the recipe.
  The state file stays after the sandbox goes, and the log of the daemon goes to the journal of the machine.
  A value of the session exists in the memory of the daemon, while the session runs, and in the environment of the program.
  The sandbox itself does not get the value, so a command that runs in the same sandbox later does not see it.
- **The sandbox is kept.** The work of an agent is in the sandbox, and the person is the one who decides what to do with it.
  A command that removes the sandbox by default loses an hour of work to a wrong flag.
  The cost is a sandbox that waits for its timeout, which the end message names.
- **One session for `shell` and for `run`.** The program of a run is a program that a person talks to.
  Each rule of a session is thus a rule of a run.
  These are the rules: the terminal, the raw mode, the size, the piped input and the exit status.
  `session` in [../cmd/boxfork/shell.go](../cmd/boxfork/shell.go) is that code, and both commands call it.

**Cost.**

- The copy is one request for each file, as `boxfork cp` is.
  A directory of 10000 files or of 1 GiB is thus refused before the first file goes, and the message names `--dir` and `--no-copy`.
  A directory of a million files is a message and not a wait.
- The command makes `/work` itself, and the helper makes the directories of each file that arrives.
  An empty directory below the project is thus not in the sandbox, and a project with no file in it still gets its `/work`.
- A symlink is not copied and not followed, inward and outward.
  The copy in opens each file through one handle on the project, so a link that arrives after the walk is refused as well.
  A project that needs a link does not work in the sandbox.
  The gain is that a link to a key of the person puts no key in the sandbox.
  The directory of the project itself is the one link that the command follows, one time, because the person named it.
- The command that the end prints is `boxfork cp`, and it needs nothing in the image.
  A `tar` of the sandbox through a pipe into the `tar` of the person is not offered.
  `tar` in the sandbox is whatever the program in it made.
  The `tar` of the person then makes the links and the named pipes that the copy leaves behind.
  A run with `--no-copy` and no `--out` has no `/work`, so its end offers `boxfork shell` in the place of that command.
  A run that gave `--out` has one, because the copy out read it.
- The timeout of a run is four hours, which is a second default for one thing (decision 15).
  The first default, 5 minutes, ends the session of an agent in the middle of the work.
  A command that asks a person to give `--timeout` each time is a command that loses work.
  The cost is one more number in the code, and a run that must ask twice where a daemon permits less.
- No entry whose name is `.git` or `HEAD` comes out of a sandbox without `--with-git`.
  A directory needs one of these two names for git to use it as a repository.
  `is_git_directory` in `setup.c` of git reads the `HEAD` of the directory itself, and each way in which git finds a repository calls it.
  A `commondir` file moves `objects` and `refs` to another directory, and nothing moves `HEAD`.
  This is git 2.50.1, and the source of git 2.51.0 holds the same rule.
  The gain is that a git command in a directory of the work finds no repository of the sandbox.
- A person who wants the history of the work must give `--with-git`, and then read `.git/config` and `.git/hooks`.
  The cost is a file of the project that is named `HEAD` or `head`.
  It stays in the sandbox, and the summary names it.
  A directory which holds `HEAD`, `objects` and `refs` stays behind whole, as one thing that the summary counts.
  A bare repository that the person gave as the project is one of those directories.
  [security.md](security.md#what-comes-back-from-a-sandbox-is-not-trusted) gives the two names and their limits.
- The copy out refuses more than it cleans.
  A file that grows while the copy runs stops the copy.
  Two names that differ only in case stop it as well, on a file system that ignores case.
  The message names the file, and what is on the disk stays.
- No field of `GET /v1/info` gives the longest life that a daemon permits.
  The command reads it out of the refusal of the daemon, which names it.
  A daemon whose message changes costs a run its four hours and nothing else.
- A control service, and a cluster on Kubernetes, hold no session (decision 24).
  The command learns this only when it opens the session, which is after the setup.
  It then removes the sandbox and the snapshot that it made and writes the refusal of the daemon.
  The CLI cannot know it beforehand: no field of `GET /v1/info` says it, and a request that asks is a request that starts a session.
- Each `--fresh` keeps one more snapshot. The run after it uses the newest, and the person removes the others.
- The recipes name a floating image tag and the newest version of a package.
  A run of a recipe is thus not the same two weeks later, and a registry that is down stops the first run of it.
  The second run of the same recipe needs no registry at all.

**Other choices.**

- A route `POST /v1/runs` in the daemon. Not selected: see the reason above.
- A tar of the project in one request, which a command in the sandbox then unpacks.
  Not selected: it needs `tar` in the image for the copy in, which is the one step that must work in each image.
  The file copy of the daemon needs nothing in the sandbox.
- A request that asks whether the address holds a session, before the setup.
  Not selected: the route that opens a session is the only answer.
  A request to it with an identifier that nobody has can reach a sandbox of somebody else.
  An answer in `GET /v1/info` is a change of the HTTP API, which this feature does not need (see [../CONTRIBUTING.md](../CONTRIBUTING.md#the-http-api)).
- The setup through a session, for an earlier refusal on a control service.
  Not selected: a session gives no streamed output of two kinds and no timeout of its own.
  `boxfork exec` shows a command and its status to the person already.
- `--out` by default, or `--rm` by default. Not selected: the first writes to the directory of the person without a word, and the second destroys the work.
- An image for each agent, built by the project. Not selected: a build tool, a registry and a release of each image, for what one setup line does.

## 26. A port bridge is an exec of the helper on one connection with raw bytes

**Context.** boxfork is a provider of OpenEnv for reinforcement learning.
An environment of OpenEnv is a container image that serves `reset`, `step` and `state` over HTTP and over a WebSocket on port 8000.
A trainer must reach that port.

Decision 5 says that the daemon opens no network connection into a sandbox.
Thus nothing outside a sandbox reached a port inside one.
Decision 24 made a terminal session, which is the closest relative: one exec of the engine over one upgraded connection.

**Decision.**

- The helper gets the command `guest bridge <port>`.
  It dials the sandbox's own loopback, `127.0.0.1` and then `::1`, and copies bytes both ways between that connection and its own input and output.
  It answers one line first, `OK` or `ERR <reason>`.
  `Version` of the helper is now 4.
- Only a port. The helper refuses an address. A client that names a host reaches whatever the sandbox reaches, with the API key alone.
- The daemon runs that command with `Engine.ExecPipes`, the exec without a terminal, and splices the exec's input and output to the connection of the client.
  A port bridge and a terminal session are the two kinds of session.
  Each is one exec, one lease on the sandbox, and one mark that the hangup ends it by.
  `Manager.openSession` in [../internal/sandbox/shell.go](../internal/sandbox/shell.go) is the part they share.
- The route is `POST /v1/sandboxes/{id}/ports/{port}`.
  It answers `101 Switching Protocols` with `Upgrade: boxfork-port`, and the connection then carries the bytes of the port in both directions.
- Raw bytes, with no frames.
- The daemon reads the answer line of the helper before it answers `101`.
  A port that nothing listens on is thus 502 with the code `port_closed`, before the upgrade.
  A sandbox with a helper of an earlier build is 409 with the code `helper_too_old`, which says to make the sandbox again.
  The daemon knows that build by the words `unknown command` on the error output of the helper.
  A helper that answers nothing for another reason gives 500, with its own failure in the message.
  A sandbox at its limit of processes is such a reason.
- **The way the connection ends says whether the answer is whole.**
  An ordinary end of the stream means that the program in the sandbox closed its side.
  A reset means that the bridge did not end on its own.
  Six ends give it: a kill, a reset, the timeout of the sandbox, a daemon that stopped, a cut stream.
  A helper that did not end with the status 0 is the sixth.
  The daemon sets `SetLinger(0)` on the connection it hands over and closes it for those ends.
- **The exit status of the helper decides between the two ends.**
  The helper ends with 0 only where the program in the sandbox closed its side of the connection to the port.
  A program that reset its connection gives another status, and so do a killed helper and a container that died.
  The record of the sandbox says nothing about those three: the daemon ended none of them.
  So the daemon reads the status, with a bound of 5 seconds, before it ends a bridge in the ordinary way.
  A status that does not arrive is a reset as well.
- **Over HTTPS the goodbye of TLS is the mark of an ordinary end.**
  An ordinary end sends it, with `tls.Conn.CloseWrite`.
  A reset closes the connection under TLS and sends none: a close of the connection of TLS itself sends one first.
  So a TLS stream that ends with no goodbye in it is the reset.
  Both clients of Python read it as that.
- **What the client sends after the program closed its side is read away.**
  The daemon reads it and drops it until the client closes its own side or 10 seconds pass, as a terminal session does (decision 24).
  A close while input is unread is a reset on the other side.
  That reset drops the last of an answer that the client did not read yet.
- **The end of an input goes under TLS, and the async client of Python has none.**
  A client of HTTPS shuts the write side of the socket under TLS down and reads on.
  TLS has no half-close of its own in the standard library of Python or of Go.
  The daemon reads the end of the stream under TLS as the end of an input, at a boundary of a record.
  The CLI, the Go client and the sync client of Python do this.
  `asyncio` gives no way to do it, so the async client of Python refuses the call over HTTPS.
  [reference/python-sdk.md](reference/python-sdk.md#the-end-of-an-input-over-https) gives that limit.
- The bridge follows the rules of a session.
  It wakes a suspended sandbox, and it keeps the sandbox from a suspension while it is open.
  The timeout of the sandbox ends it, and a kill or a reset ends it.
  One sandbox takes many bridges at the same time.
- A control service and a cluster on Kubernetes refuse the route with the code `unsupported`, as they refuse a terminal session.
- The CLI has `boxfork port-forward`. The Python SDK has `Sandbox.forward` and `Sandbox.open_port`, in both clients.

**Reason.**

- **The helper, not a port of the engine.** The engine can publish a port of a container to the host.
  That opens a port of the machine for each sandbox, which decision 5 keeps closed.
  It also needs the number of the port at the moment the container is created.
  The helper needs nothing of the kind: the bridge is one more exec, as every other operation is.
- **Raw bytes, not frames.** A terminal session carries more than the terminal: the size goes up it and the exit status comes down it, so it has frames.
  A bridge carries one thing, and there is no size and no status.
  A client of a port speaks HTTP, a WebSocket or a protocol of its own, so each byte must arrive as it is.
  Frames also make every client of the route write and read them, and a program that speaks HTTP alone cannot.
- **The answer line before the upgrade.** A port with nothing on it is the first mistake that a user makes: the program in the sandbox is not started yet.
  An answer with a code says that. A connection that is handed over and closed says nothing, and the client cannot tell it from a program that answered nothing.
- **One command of the helper, not the existing `dial`.** `guest dial` takes a host and a port, and it has no half-close.
  The network checks of Kubernetes use it, and the protocol of the helper must stay compatible (see [../CONTRIBUTING.md](../CONTRIBUTING.md#the-protocol-of-the-helper)).
- **No path for a helper of an earlier build.** The hangup of decision 24 has one, a line of shell.
  A bridge has nothing of the kind: `nc` and `socat` are not in an image, and a line of shell carries no bytes.
  So the answer says to make the sandbox again, which gives it the helper of this build.
- **A lease, not a rule of its own.** The rules of a command are already in the lease.
- **The local listener in the SDK, not in the daemon.** `Sandbox.forward` listens on 127.0.0.1 of the machine of the client.
  A listener in the daemon is a port of the host for each sandbox, which is what decision 5 refuses.

**Cost.**

- **Half-close in one direction only, in the end.** The end of the input of the client is the end of the input of the program in the sandbox.
  That program can still answer.
  The end of what the program sends ends the whole bridge, and with it the other direction.
  A program that closes its write side and reads on does not get what the client sends after that.
  A client that is gone is the reason: the daemon then has nothing to put the bytes of the port into.
- **A client that goes away is not seen at once.** A close and a half-close of a TCP connection are the same thing to the side that reads: both are the end of the stream.
  So the daemon reads the end of the client's input as the end of an input, and the bridge stays open for the answer.
  The daemon finds a client that is really gone when it next writes to it, which is the first thing the port sends after it.
  Where the port sends nothing, the timeout of the sandbox ends the bridge.
  Decision 24 records the same limit for a terminal session.
- **A connection of a client that breaks reaches the program in the sandbox as the end of its input.**
  The daemon closes its end of the stream of the helper for such a client.
  That close is the end of the helper's own input.
  The helper cannot tell it from a client that said that its input ended, because the hangup of the daemon comes after that close.
  So a program that reads its input to the end and then answers can answer a request that is cut short.
  A protocol with a length or a terminator of its own, as HTTP and a WebSocket have, does not have this limit.
- **A bridge of the async client of Python takes no connection of the set that decision 22 bounds.**
  It opens a connection of its own, so a bridge that lasts for hours starves no other call.
  The number of bridges is bounded by nothing but the limits of the machine.
- **The async client of Python ends no input over HTTPS.**
  `asyncio` holds records of TLS that the transport under its TLS layer did not get yet, and that layer writes no end of a stream.
  An end written on the transport under it cuts those records off, and the program reads an input that is not whole.
  So the call raises over HTTPS, and a forward of the async client does not pass the end of a local client's input on.
  The bridge stays open and loses no byte.
  A program that answers only at the end of its input needs the sync client over HTTPS.
- **A local client of the async forward that closes its connection over HTTPS is the same case.**
  `asyncio` reads a close and a half-close of a local client as one thing, so neither is passed on.
  The bridge, the helper and the lease then stay until the program closes its side or writes to that connection.
  A close of the forward and the timeout of the sandbox end it as well.
  A server of HTTP ends an idle connection after a few seconds, and a WebSocket ends with its handshake.
  So both of those end the bridge in normal use.
  [reference/python-sdk.md](reference/python-sdk.md#sandboxforward) gives the four ends.
- **The helper of a bridge needs the hangup.** The helper waits in its read of the port, so the end of the daemon's stream does not always end it.
  The daemon sends `SIGHUP` to the mark of the bridge, as it does for a terminal session.
- **TCP only.** A port of UDP is not reached. OpenEnv needs none.
- **One exec for each connection.** A trainer that opens one connection for each step pays one exec for each step, about 10 ms.
  A client that keeps its connection open pays it once.
- **The route is not a request and an answer.** `curl` cannot drive it, and a proxy in front of the daemon must pass an upgrade through.
  A control service cannot carry it.
- **A bridge of the Python SDK does not go through an HTTP proxy.** A proxy named for the address of the daemon is refused with a message that says so.
  The other calls of the SDK go through one.
- **Anybody with the API key reaches any loopback port of any sandbox.**
  [security.md](security.md#a-port-bridge) gives what that means.

**Other choices.**

- A port of the container, published by the engine. Not selected: see the reason above.
- Frames, as a terminal session has. Not selected: see the reason above.
- A WebSocket for the route. Not selected: the project has no dependency outside the standard library (decision 3), and the clients of a port speak their own protocol already.
- `guest dial` with a half-close added. Not selected: the protocol of the helper must stay compatible.
- A route for each byte, such as a request that sends and reads. Not selected: a port is a stream, and a request for each piece gives no order and no end of input.
- A listener in the daemon, as `docker run -p` makes one. Not selected: see the reason above.

## 27. A long task in steps is one call of the Python SDK, with the policy in one module

**Context.** A sandbox is made for short work. A task of hours loses its sandbox at a timeout, at a kill, or when its container stops.
Issue [#135](https://github.com/mvplab-ai/boxfork/issues/135) asks for a helper that does such a task in steps.
The helper saves the files after each step, and continues in a new sandbox after an end.
The pattern is in [the guide](guide.md#long-tasks-and-a-sandbox-that-ends-in-the-middle-of-one), and each user of it writes the same code.

The daemon keeps no record of an end and gives no reason for one ([#130](https://github.com/mvplab-ai/boxfork/issues/130)).

**Decision.**

- `boxfork.run_steps(steps, *, max_restarts=3, **options)` runs the steps in one sandbox and gives a `StepsResult`.
  `boxfork.aio.run_steps` is the same call for `asyncio`.
- `**options` goes to `Sandbox.create`, and the helper does not copy its parameters or its checks.
  The helper reads the options one time, because `volumes` takes an iterable that can give its items one time.
- The policy is in [sdk/python/src/boxfork/_api.py](../sdk/python/src/boxfork/_api.py): `StepPlan`, `sandbox_ended`, `probe_ended`, `restart_options`, `task_options` and `steps_mark`.
  It does no input or output, as decision 22 asks, so the two clients cannot drift apart. Each client keeps its own loop.
- A step is done when its files are saved. `StepPlan.step_done` holds the result and `StepPlan.step_saved` makes it final.
- A 404 is an end. No answer is not an end. For each other error the helper asks the sandbox to run `true`.
  A 404, or the code `internal`, for that command is an end. Each other answer is the error of the step for the caller.
  A control service answers 502 or 503 `cluster_unavailable` for a cluster that it cannot reach, and that is not an end.
- The helper kills the sandbox that ended before it starts the next one, so the daemon frees its hold on the snapshot at once.
- There is no snapshot after the last step. A snapshot goes as soon as nothing needs it.
- Each snapshot of one task carries the metadata `boxfork.run_steps` with the identifier of that task.
  The cleanup deletes each snapshot with that mark, and not only the ones whose identifier it read.
- `StepFailed` is a `CommandError`. `TooManyRestarts` and `LeftBehind` are `BoxforkError`.
  After a task that completed, `LeftBehind` is what a cleanup error gives the caller, and it holds the result.
  After a task that failed, the error of the task wins and `LeftBehind` is its context.
- The cleanup runs under `except BaseException`, and not in a `finally`, so `KeyboardInterrupt` and `CancelledError` clean up and then reach the caller.

**Reason.**

- One call takes the work of about 40 lines from each user, and the policy is difficult to get correct one time, not six.
- The daemon says little about an end, so the helper must ask the sandbox. Only the sandbox tells a dead sandbox from a command that failed.
- A step that is counted as done before its files are saved is not safe. The work of the whole task goes when the sandbox ends during the save.
  The daemon gives the engine 15 minutes for a save, so that window is not small.
- The helper learns the identifier of a snapshot from the answer of the save. The daemon finishes a save also when its caller hung up.
  So a mark is the only way for the helper to find a snapshot of an answer that it never read.
- A caller that gets a bare `APIError` in place of its results loses the work of a task of hours. A caller that gets no word of a leak pays for a sandbox and a snapshot that nobody looks for.
- `**options` keeps one set of checks for a sandbox. The daemon reports a mistake such as an image and a snapshot together.

**Other choices.**

- One loop that the two clients share, with a callback for each call. Not selected: the sync and the async call are not the same shape, and a shared loop in `_api.py` then does input and output.
- A record of the end in the daemon, which the helper reads. Not selected for this change: that is #130, and the helper must work with the daemon of today.
- A `temporary` snapshot that the daemon deletes on its own. Not selected: a fork uses that flag, and a snapshot of a long task must stay until the step after it completes.
- A step that takes the arguments of `commands.run`, such as `cwd` and `timeout`. Not selected now: `**options` belongs to `Sandbox.create`, so a step needs an argument of its own. Nothing asked for it.

**Cost.**

- The loop is in each client: 42 lines that are not blank, and 71 more in the four helpers beside it. A change of the sequence must go in two files, and the tests of both clients find a drift.
- One case can leave a snapshot with no error for the caller. That is an interrupt during a save, when the daemon records the snapshot after the cleanup read the list. The mark finds it.
  A second interrupt during the cleanup, and a cluster that does not answer the list, can leave something too. Each of those gives the caller `LeftBehind`.
- The helper reads the list of the snapshots one time for each task. On a host with many snapshots that answer is large.
  Behind a control service that list can leave a cluster out, and then the cleanup reports `LeftBehind` in place of a complete removal.
- A sandbox that runs and gives 500 `internal` two times in sequence costs one new sandbox. This is safe, because a step can run two times.

## 28. A third isolation mode: a sandbox is a folder and a Linux user, with no container

**Context.** Some services rent a container and not a machine.
Such a machine is a container of a cloud, a pod of Kubernetes without privileges, or a runner of a build service.
It cannot make new namespaces, so Docker and gVisor do not run in it, and boxfork had no mode for it.
Issue [#79](https://github.com/mvplab-ai/boxfork/issues/79) asks for a mode for those machines.
Issue [#78](https://github.com/mvplab-ai/boxfork/issues/78) asks for an engine that makes one container of the cloud for each sandbox, which is a different item.

**Decision.**

- `--isolation process` selects a third engine, [internal/engine/process](../internal/engine/process). `--isolation auto` never selects it.
- A sandbox is a folder and a Linux user of its own.
  Its programs are plain processes of the container that the daemon runs in.
- What keeps two sandboxes apart is the Linux user, Landlock, a seccomp filter, no new privileges, and the limits of processes and of open files.
  The launcher `guest confine` applies each one between the fork and the exec, and it execs nothing when one step fails.
- The launcher reads its spec from a pipe, and not from its command line.
- The seccomp filter permits only the sockets that Landlock governs: Unix sockets, `NETLINK_ROUTE`, and plain TCP.
  A sandbox with a network also gets UDP and the sockets of `ping`.
  The filter also refuses `clone` with a flag that makes a namespace, answers `clone3` with `ENOSYS`, and refuses each call of the x32 ABI.
- The engine answers the `Engine` interface of [internal/engine](../internal/engine).
  So the `Manager`, the API, the CLI, the SDKs and the protocol of the helper do not change, with the exceptions below.
  It also answers the new interface `engine.SnapshotCheck`: an engine that makes the copy itself says if a snapshot holds the files of a sandbox.
- A sandbox has no image. The only image is `process:local`, and the daemon refuses another one with `unsupported`.
  It also refuses `--default-image` with the mode.
- The daemon refuses `cpus` and `memory_mb` in a create and in a pool, and a sandbox reports 0 for both, which means no limit.
- Paths are real paths. The home and the working directory of a sandbox are its folder, under the data directory.
  A snapshot is a copy of that folder, and a fork and a reset copy it back.
  A volume is a folder of the machine, which a sandbox reaches at the path of the mount through a link.
- A sandbox writes only in its folder and its writable volumes. Each sandbox, in each mode, reports `workdir`, the directory where a command starts.
  The daemon refuses a file request that writes outside those paths, and the message names the folder.
  `boxfork run` copies a project into `/work`, so the CLI refuses it against a daemon of this mode.
- Each sandbox gets a range of TCP ports of its own, and `BOXFORK_PORT`, `BOXFORK_PORT_MIN` and `BOXFORK_PORT_MAX` give it.
  A sandbox without a network connects to no TCP port at all.
- The daemon needs root in its container, Landlock that the kernel enforces, a seccomp filter and `/proc`.
  Without one of them it refuses the mode and says what is missing.
- The daemon refuses `--docker-host`, `--dns`, `--block-metadata require`, `--gpu-check require` and `--gpu-driver cdi` with the mode.
- Each process of a sandbox is a child of the daemon, in a session of its own.
  So the sandboxes outlive a restart and a crash of the daemon.
  The daemon writes the folder, the user and the first process of each sandbox to disk.
  At its next start it finds each sandbox again, and it drops one whose processes are gone.
- The daemon measures what the Landlock of the kernel really enforces, and reports it in `boxfork info` and `GET /v1/info`.

**Reason.**

- boxfork then runs where it ran on no machine before, and the mode has no code for one cloud.
- A Linux user is a boundary that such a container keeps. The kernel refuses a read of the files, a signal and a read of the environment of another user.
- The command line of a process is not such a boundary: each user reads it. So the spec of the launcher, with the environment of the sandbox, is never on one.
- Landlock governs plain TCP and nothing else. A sandbox that makes a socket of UDP, SCTP or multipath TCP is not held to its ports.
  So the filter reads the arguments of `socket`, and a range of ports then means something.
- A rule of Landlock names a port and no address.
  So a rule that lets a sandbox without a network connect to its own ports is a rule for those ports on each host.
- Landlock and a seccomp filter need no privilege and no new namespace, so they work in a container with the default rights of Docker.
- The `Engine` interface is the smallest seam for a mode of this size. Nothing above it knows that a sandbox is not a container.
- A snapshot of this engine is a copy that the daemon makes, so the daemon knows the answer about snapshots.
  It needs no trial sandboxes at its start.
- A kernel can report a Landlock ABI, take the rules without a word, and hold nothing to them.
  So the answer in `boxfork info` is a measurement, and not a number that was read off the ABI.

**Other choices.**

- One container of the cloud for each sandbox. Not selected here: that needs the API of one cloud, and this mode needs none. It stays as issue [#78](https://github.com/mvplab-ai/boxfork/issues/78).
- The name `trusted`. Not selected: issue [#16](https://github.com/mvplab-ai/boxfork/issues/16) uses that word for a plain container on a host that permits it.
- A user namespace for each sandbox. Not selected: such a container cannot make one, which is the reason for the mode.
- Landlock ABI 6, which scopes abstract Unix sockets. Not selected: with that scope the daemon cannot end what a terminal session left running.
- Limits on memory and on CPU through control groups. Not selected: the control groups of such a container are read-only.
- The spec of the launcher in its own environment. Not selected: a pipe that the launcher closes before the exec leaves nothing of the spec in `/proc`.
- A sandbox without a network that connects to its own ports. Not selected: that rule reaches the same ports on each other host.
- A mode that `auto` selects where gVisor and a container fail. Not selected: a weaker boundary must be a choice of the operator.

**Cost.**

- The mode is for your own code. Each sandbox calls the kernel of the machine directly.
  A defect in that kernel is a way out of the sandbox.
  The page [security.md](security.md#the-process-isolation-mode) gives the full list of what the mode does not protect.
- One sandbox can take the memory and the CPU of all the others, because there is no limit on either.
- All sandboxes share one network and the list of processes, so one sandbox sees that the others exist.
  From release 0.4.1, Landlock lets a sandbox open the device files of its own GPUs and of no other GPU.
  All GPU sandboxes share the control files of the driver.
- An operator puts what a sandbox needs in the container that the daemon runs in, because a sandbox has no image of its own.
- The engine is Linux and `amd64` or `arm64` only. A build for another system gets a stub that refuses the mode.
- A sandbox reads the command line of each process of the machine, also the arguments of the programs of the other sandboxes.
- The UDP ports of a sandbox with a network are not held to a range.
- The programs of a sandbox without a network talk to each other over Unix sockets, and not over TCP on the loopback.
- A program in a sandbox without a network cannot listen on port 0.
  In a sandbox with a network it can, and the kernel picks a port that no sandbox has. The port bridge does not reach that port.
- Where the kernel does not govern TCP ports, two sandboxes are not held to their own ranges.
  The daemon then refuses a sandbox without a network.
  On the kernel of this build the daemon measures that Landlock governs them.
  [security.md](security.md#whether-the-kernel-holds-a-sandbox-to-its-own-ports) gives that measurement.
