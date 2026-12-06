# boxfork on Kubernetes

This page describes the first phase of boxfork on Kubernetes: the `Sandbox` resource, the operator, the Kubernetes engine and the API service.
It is for a contributor who changes the code in `operator/`.
After you read this page, you know how a request becomes a pod, what each part must guarantee, and what is not proven.
Decision 17 in [decisions.md](../decisions.md) gives the reason for this design.
The steps to install the chart are in [install.md](../install.md#on-kubernetes).

This page uses more names:

- A **Sandbox object** is one object of the custom resource `Sandbox`, in the API group `boxfork.dev`, version `v1alpha1`.
- The **operator** is the mode `operator` of the binary `boxfork-operator`. It makes one pod for each Sandbox object.
- The **API service** is the mode `api` of the same binary. It is the daemon of one machine, with the Kubernetes engine in place of Docker.
- The **Kubernetes engine** is the package `operator/internal/kubeengine`. It implements the engine interface of [engine.md](engine.md) with Sandbox objects.

## The parts

The code is in a second Go module, `boxfork/operator`, so that the core binary gets no Kubernetes libraries.
The module uses the core packages through `replace boxfork => ../`.

| File | Contents |
|---|---|
| [operator/api/v1alpha1/sandbox_types.go](../../operator/api/v1alpha1/sandbox_types.go) | The types `Sandbox`, `SandboxSpec` and `SandboxStatus`, and the labels. |
| [operator/api/v1alpha1/phase.go](../../operator/api/v1alpha1/phase.go) | The phases of a Sandbox object and the moves between them. |
| [operator/chart/crds/boxfork.dev_sandboxes.yaml](../../operator/chart/crds/boxfork.dev_sandboxes.yaml) | The CRD. `controller-gen` makes it from the types: run `go generate ./...` in `operator/`. |
| [operator/internal/controller/sandbox.go](../../operator/internal/controller/sandbox.go) | `SandboxReconciler`: the operator. |
| [operator/internal/controller/pod.go](../../operator/internal/controller/pod.go) | `podFor`: the pod of a Sandbox object. |
| [operator/internal/controller/status.go](../../operator/internal/controller/status.go) | `observe` and `apply`: the status of a Sandbox object from its pod. |
| [operator/internal/kubeengine/engine.go](../../operator/internal/kubeengine/engine.go) | The Kubernetes engine: create, start, remove, inspect, list. |
| [operator/internal/kubeengine/exec.go](../../operator/internal/kubeengine/exec.go) | `Exec` through the subresource `pods/exec`. |
| [operator/internal/kubeengine/network.go](../../operator/internal/kubeengine/network.go) | The check that the network policy has an effect. |
| [operator/internal/kubeengine/volume.go](../../operator/internal/kubeengine/volume.go) | Volumes as PersistentVolumeClaims. |
| [operator/internal/kubeengine/found.go](../../operator/internal/kubeengine/found.go) | `Found`: the Sandbox objects that kubectl made. |
| [internal/sandbox/adopt.go](../../internal/sandbox/adopt.go) | `Manager.Adopt`: the manager takes in those Sandbox objects. |
| [operator/cmd/boxfork-operator/main.go](../../operator/cmd/boxfork-operator/main.go) | The two modes and their flags. |
| [operator/chart](../../operator/chart) | The Helm chart. |
| [operator/Dockerfile](../../operator/Dockerfile), [operator/helper.Dockerfile](../../operator/helper.Dockerfile) | The image of `boxfork-operator` and the helper image. |
| [scripts/kind-gvisor.sh](../../scripts/kind-gvisor.sh) | A kind cluster with gVisor on each node. |
| [scripts/proof/k8s-phase1.sh](../../scripts/proof/k8s-phase1.sh) | The proof script of this phase. |

## How the parts connect

```mermaid
flowchart LR
  client["Client: SDK, CLI, MCP server"] -->|HTTP API| api["API service: manager and Kubernetes engine"]
  kubectl["kubectl or GitOps"] -->|Sandbox object| server[("Kubernetes API server")]
  api -->|Sandbox objects, pods/exec, claims| server
  operator["operator"] -->|"watch Sandbox objects, create pods, write status"| server
  server --> pod["Pod: the init container copies the helper, then the sandbox container runs under gVisor"]
```

A client calls the API service with the HTTP API of boxfork.
The manager in the API service does the same work as on one machine, and it calls the Kubernetes engine.
The engine creates a Sandbox object and waits until its status says `Running`.
The operator sees the new object and creates its pod.
Then the engine runs the helper in the pod through `pods/exec`, and the manager talks to the helper as on Docker.
Thus the SDKs, the CLI, the MCP server and the tool kit work with no change.

A user can also create a Sandbox object with `kubectl`.
The operator makes its pod in the same way, and the API service takes it in.
Then a client can use it through the HTTP API.

## The `Sandbox` resource

The spec gives what the sandbox needs. The spec cannot change after the create: a CEL rule refuses a change.
The reason is that a pod cannot change its image, its runtime or its resources.

| Field | Meaning | Default |
|---|---|---|
| `image` | The container image. | It is required. |
| `command` | The first process. | The helper in its `init` mode. |
| `env` | The environment of the first process. | None |
| `cpu` | The CPUs, as a Kubernetes quantity. The pod gets the same request and limit. | No limit |
| `memoryMB` | The memory in MiB. The pod gets the same request and limit. | No limit |
| `shmMB` | The size of `/dev/shm` in MiB, in memory. | The default of the runtime |
| `pidsLimit` | The limit of processes. The pod does not apply it. See "Limits". | None |
| `gpus` | The number of whole GPUs, as the resource `nvidia.com/gpu`. | 0 |
| `runtimeClassName` | The RuntimeClass of the pod. An empty value means the default runtime of the node. | `gvisor` |
| `network` | `default` or `none`. `none` puts the pod under the network policy that blocks all traffic. See "A sandbox without network". | `default` |
| `volumes` | PersistentVolumeClaims to mount: `name`, `mountPath`, `readOnly`. | None |
| `labels` | The labels of the sandbox, as the manager gives them. | None |

The name of a Sandbox object has a maximum of 63 characters, because the pod gets the same name.
The status gives `phase`, `podName`, `nodeName`, `podIP`, `runtime` (the RuntimeClass) and `message`.
It also gives the conditions `Scheduled`, `Ready` and `NetworkPolicy`. See "The network" for `NetworkPolicy`.
`kubectl get sandboxes` shows the phase, the node, the address and the runtime.

### Phases

```mermaid
stateDiagram-v2
  [*] --> Pending
  Pending --> Running
  Pending --> Failed
  Pending --> Succeeded
  Running --> Succeeded
  Running --> Failed
  Succeeded --> [*]
  Failed --> [*]
```

A phase moves only forward. `Phase.Next` refuses a move back.
When the pod of a Sandbox object that ran is lost, the operator sets `Failed` and does not make a new pod.
The reason is that a new pod has no files of the old pod. A client that sees `Running` expects its files.

The message tells why a sandbox does not run.
For a pod that the scheduler cannot place, the message starts with `not scheduled:` and gives the text of the scheduler.
For a container that waits, it gives the reason and the text of the kubelet, for example `ErrImagePull`.
The engine stops its wait at once for the reasons that do not end by themselves, in `StuckReasons`.

## The operator

The operator watches Sandbox objects and their pods in one namespace.
For each change, `SandboxReconciler.Reconcile` does these steps:

1. It reads the Sandbox object. It ignores an object that Kubernetes deletes.
   It also ignores an object with the label `boxfork.dev/release` of a different release (`--release`).
2. If the object has no pod and its phase is empty or `Pending`, it reads the object again.
   It reads from the API server, not from its cache. The cache can be late, and a pod that ran must not start again.
   If the phase is still empty or `Pending`, it creates the pod. The pod has an owner reference to the object.
3. If the object has no pod after it ran, it sets `Failed` with the message "the sandbox's pod was deleted".
4. If a pod with the same name has a different owner, it does not touch that pod. The phase stays `Pending`, and the message names the pod.
5. If the pod runs, and `--network-policy-check` is set, it checks that the network policy applies to the pod. See "The network".
6. It writes the status only when the status changed.

A second run with no change writes nothing. The tests in [operator/internal/controller/sandbox_test.go](../../operator/internal/controller/sandbox_test.go) prove this with the fake client of controller-runtime.

The operator deletes nothing.
When a client deletes a Sandbox object, the garbage collector of Kubernetes deletes the pod through the owner reference.
The owner reference has `blockOwnerDeletion`, so a deletion in the foreground waits for the pod.

The pod of a Sandbox object has these properties:

| Property | Value | Reason |
|---|---|---|
| `runtimeClassName` | From the spec, `gvisor` by default | The isolation of decision 2. |
| `restartPolicy` | `Never` | A sandbox that ended does not start again with empty processes. |
| Service account token | Not mounted | Code in a sandbox gets no access to the Kubernetes API. |
| Init container `boxfork-helper` | The helper image copies `/boxfork-guest` to `/.boxfork/guest` | The helper is in each sandbox, whatever its image. |
| Volume at `/.boxfork` | An `emptyDir` | The init container and the sandbox container share it. |
| Resources | The request is equal to the limit, for CPU, memory and `nvidia.com/gpu` | A sandbox gets what it asks for, and no more. |
| Toleration | `nvidia.com/gpu` with the effect `NoSchedule`, only when `gpus` is more than 0 | GPU nodes often have this taint. |
| Capabilities | `NET_RAW`, `MKNOD` and `AUDIT_WRITE` dropped, no privilege escalation | The same as the containers of the daemon. |
| Seccomp profile | `RuntimeDefault`, for the pod | The default filter of system calls, as on Docker. gVisor applies it in the sandbox too (`--oci-seccomp` of `runsc`, on by default). |
| Labels | `boxfork.dev/sandbox`, `boxfork.dev/network`, and `boxfork.dev/release` when the object has it | The network policies select pods by the first two labels. |

## The Kubernetes engine

The engine keeps each guarantee of the engine interface that a sandbox on Kubernetes can keep.
For the others, it gives an error that matches `engine.ErrUnsupported`. The HTTP API gives the status 501 and the code `unsupported` for this error.

| Method | What it does on Kubernetes |
|---|---|
| `Info` | `Product` is `kubernetes`. `Runtimes` contains `runsc` only when the RuntimeClass of gVisor exists. |
| `EnsureImage` | It pulls nothing: the kubelet pulls the image when the pod starts. It gives `linux` and the architecture of the API service. |
| `LocalImage` | It always gives `ErrNotFound`: the API service has no images of its own. |
| `Create` | It creates a Sandbox object with the labels `boxfork.dev/created-by=api` and `boxfork.dev/release=<release>`. A name that Kubernetes does not accept, such as `boxfork-sbx_…`, gets `-` in place of each bad character and a part of its hash. For a sandbox without network, see "A sandbox without network". |
| `CopyIn` | It accepts only the helper, and only checks that the object exists. The init container puts the helper in place. |
| `Start` | It waits until the phase is `Running`. After the network check passed, it also waits for the condition `NetworkPolicy`. It stops at once on a phase that ended or on a reason in `StuckReasons`. After `--start-timeout`, the error gives the cause. |
| `Exec` | It runs the process in the pod with the name of the object, through `pods/exec`. It uses a WebSocket, or SPDY when the server has no WebSocket. |
| `Remove` | It deletes the object in the foreground and waits until the object and its pod are gone. |
| `Inspect`, `List` | They read Sandbox objects. `List` gives only the objects that the API service of this release made. |
| `EnsureNetwork` | It checks that the network policy has an effect. See "The network". |
| `CreateVolume`, `RemoveVolume`, `Volumes` | A volume is a PersistentVolumeClaim with the annotation `boxfork.dev/volume-name` and the labels of `Create`. A claim that a Sandbox object mounts is in use. |
| `Pause`, `Unpause`, `Commit`, `NetworkSubnets` | `ErrUnsupported`. Snapshots and forks on Kubernetes come in a later phase. |
| `RemoveImage` | It does nothing and gives no error. There are no snapshot images yet. An error makes the manager log a warning at each sweep. |

### Exec

The helper gives the environment, the working directory and the user to each command of a client.
Thus the engine refuses an exec with its own environment or working directory, because `pods/exec` cannot set them.
It accepts the users `""`, `0` and `root`. `pods/exec` runs the process as the user of the container.
An exec continues when the context of its caller ends, as the engine interface requires.

The engine runs the process only in the pod with the name of the Sandbox object, and only when the object controls that pod.
The status also gives the name of the pod, but a person who can write the status can change it.

`Close` ends the standard input first. Most processes then stop, and their stream ends without an error.
After 2 seconds (`CloseGrace`), the engine cuts the stream of a process that still runs.
The reason is that client-go logs errors when the engine cuts a stream that is still open.

## The API service

`boxfork-operator api` is the daemon of [manager.md](manager.md) with a different engine.
At the start, it does these steps:

1. `sandbox.Detect` checks gVisor with a test sandbox. With `--isolation=gvisor`, the default of the chart, the API service does not start without gVisor.
2. `Manager.CheckNetwork` checks the network policy.
3. `Manager.CheckSnapshots` finds that the engine cannot save files, and switches off snapshot, fork and suspend.
4. `Manager.Adopt` takes in the Sandbox objects that kubectl made, then again each `--adopt-every`.
5. `Manager.Watch` starts the sweep, and the HTTP server starts on port 7070.

The state file is on a PersistentVolumeClaim, at `/var/lib/boxfork/state.json`.
The Deployment has one replica and the strategy `Recreate`: the old pod stops before the new pod starts.
The reason is decision 8: one state file, and one writer for it.

The API key comes from a Secret, through the variable `BOXFORK_API_KEY`. It must have a minimum of 16 characters.
If you do not give a Secret, the chart makes a new key and keeps it at each upgrade.

The API service has no GPU allocator in this phase.
A request for a GPU through the HTTP API gets the error "this host has no GPUs".
A Sandbox object that kubectl makes can ask for GPUs with `gpus`.

### One binary with two modes

The operator and the API service are two modes of one binary, in one image.
The reason is one build, one image to release, and one copy of the types.
The two Deployments use two service accounts, so the rights of each mode are separate. See "Rights".
The cost is a larger image for the operator, which contains the code of the manager.

## Sandbox objects that kubectl made

The API service takes in a Sandbox object that does not have the label `boxfork.dev/created-by=api`.
Each `--adopt-every`, 5 seconds by default, `Engine.Found` lists such objects in the phase `Running`.
After the network check passed, it lists only the objects with the condition `NetworkPolicy`.
It does not list an object with the label `boxfork.dev/release` of a different release.

With `--isolation=gvisor`, `Manager.Adopt` does not take in an object that does not run under gVisor.
An object runs under gVisor when its spec and its pod both have a RuntimeClass of gVisor.
`Manager.Adopt` checks that the helper answers in each new one, and then makes a record with `Adopted` set.
The ID of the sandbox is the name of the object, so `Sandbox.connect("proof-kubectl")` works.

A sandbox that the API service took in has these rules:

- It has no timeout. The sweep does not kill it.
- It does not count against `--max-sandboxes`.
- The start of the API service never removes it. `List` does not give it, and `New` skips its record.
- `Reconcile` does not remove it when its pod stops.
- A kill through the HTTP API deletes the Sandbox object.
- When kubectl deletes the object, the next pass of `Adopt` removes the record.

The tests are in [internal/sandbox/adopt_test.go](../../internal/sandbox/adopt_test.go) and [operator/internal/kubeengine/found_test.go](../../operator/internal/kubeengine/found_test.go).

## The network

The chart installs four network policies:

| Policy | Pods | Ingress | Egress |
|---|---|---|---|
| `<release>-sandboxes` | Sandbox pods with a network | Only from the pods of the API service | All addresses, but not the metadata services of the clouds and not the address ranges of the cluster. DNS on port 53 stays open to the metadata addresses and to the DNS pods of the cluster. |
| `<release>-sandboxes-offline` | Sandbox pods with `network: none` | None | None |
| `<release>-api` | The pods of the API service | Port 7070, from all pods that are not sandboxes, and from addresses that are not in `podCIDRs` | All |
| `<release>-operator` | The pods of the operator | None from pods. The kubelet probes come from the node. | All |

The blocked addresses are the addresses of `hostfw.Blocked` and `hostfw.Blocked6`, the same as on one machine.
A test in [operator/chart/chart_test.go](../../operator/chart/chart_test.go) keeps the two lists the same.
A sandbox can send to the pod of a different sandbox, but the ingress rule of that pod drops the traffic.

### The address ranges of the cluster

The chart cannot find the address ranges of a cluster. You give them in three values:

| Value | Addresses | What a sandbox cannot reach |
|---|---|---|
| `networkPolicy.podCIDRs` | The pods | The API service, the operator, and the pods of other namespaces |
| `networkPolicy.serviceCIDRs` | The services | Each cluster IP, also the IP of the Kubernetes API server |
| `networkPolicy.nodeCIDRs` | The nodes | Each kubelet, and the address of the Kubernetes API server on the node |

A list can contain IPv4 and IPv6 ranges. The template puts each range in the `except` list of its family.
On kind, the pods use `10.244.0.0/16` and the services `10.96.0.0/16`. The nodes use the IPv4 range of the network `kind` of Docker or Podman.
With empty values, a sandbox can reach all of these addresses. The egress check of `EnsureNetwork` then fails, and the API service tells this.

### The check at the start of the API service

A network policy has an effect only when the network plugin of the cluster enforces it.
Thus `EnsureNetwork` does a test at the start, with two test sandboxes A and B:

1. It waits until the operator sees the policy in effect on the pods of A and B. See "The start of a pod" below.
2. The API service connects to port 1 of A. The answer "connection refused" proves that A is in reach.
3. B connects to port 1 of A with the helper. Only a timeout proves that the policy blocks B.
4. The API service connects to the Kubernetes API server. This proves that the address is in reach.
5. B connects to the Kubernetes API server. Only a timeout proves that the policy blocks the traffic out of B.

Any other answer, such as "no route to host", does not prove the policy. The check then fails.
The result goes to `network_isolated` and `metadata_blocked` in `GET /v1/info`.
If the check fails, the API service starts and logs a warning.
On kind version 0.33, kindnet enforces network policies. The proof script shows this.

### A network plugin that does not enforce network policies

Some network plugins ignore network policies. On such a cluster, these items are true:

- A sandbox with a network can reach the other sandboxes, the metadata service of the cloud and the cluster.
- The check at the start fails. `GET /v1/info` gives `network_isolated` and `metadata_blocked` as `false`.
- The operator does not check each pod, because its probe is off. See "The start of a pod".
- A sandbox without network gets no network only through the RuntimeClass `gvisor-offline`.
  Without that RuntimeClass, the API service refuses such a sandbox. See the next section.

The same is true with `networkPolicy.enabled=false`.

### A sandbox without network

A sandbox without network must have no network, also when the network plugin ignores the policies.
Thus `Create` selects the RuntimeClass of the pod in this order:

1. If the RuntimeClass `gvisor-offline` exists, the pod uses it. Its handler `runsc-offline` has `network = "none"`.
   The sandbox then has only the device `lo`, and the network plugin has no effect on it.
2. If the check at the start passed, the pod uses `gvisor` and the policy `<release>-sandboxes-offline`.
3. If not, `Create` gives an error that matches `engine.ErrUnsupported`. The API service does not make the sandbox.

`Found` reports a Sandbox object with `network: none` as without network only in the first two cases.
The test of gVisor at the start of the API service uses a sandbox with a network, through `kubeengine.Trial`.
That sandbox runs only the helper, and the API service removes it at once.

### The start of a pod

A network plugin can start to apply the policy to a new pod some time after the pod runs.
Until then, the policy does not limit the traffic of the pod. A sandbox without network can then reach the network.
On kindnet, the proof script saw this in each of three tries, when the sandbox started just after a kill.

Thus the operator checks each pod that runs, with `--network-policy-check`:

1. It connects to port 1 of the pod, with a timeout of `--network-probe-timeout` (500 ms).
   The policy lets in only the API service, so the policy blocks the operator.
2. If the pod answers, or the connection fails for a different reason, the condition `NetworkPolicy` is `False`. The operator tries again after 250 ms.
3. If the connection has a timeout, the condition is `True`. The operator does not check that pod again.

A timeout proves the policy only when a pod that no policy covers answers the operator.
Thus at its start, the operator makes a control pod: `<operator pod>-netcheck-<suffix>`.
The control pod has no sandbox labels, and the operator pod owns it.
The operator connects to port 1 of the control pod, and it must get "connection refused".

If not, the operator logs an error and does not check pods. The condition `NetworkPolicy` then does not come.
Thus the check at the start of the API service fails, because it waits for that condition.

After the network check passed, the engine hands out a sandbox only when the condition is `True`.
After 30 seconds without the policy, the operator tries again each 10 seconds.
The cost is one timeout of the probe, 500 ms, at the start of each sandbox.

The check assumes that the policy applies to the traffic out of the pod at the same time as to the traffic in.
The plugin kindnet looks up the pod once for the two directions, and the proof script shows the result.
For other network plugins, this is not proven.

## Rights

| Service account | Rights | Scope |
|---|---|---|
| `<release>-operator` | `get`, `list`, `watch` Sandbox objects. `update` their status and their finalizers. `get`, `list`, `watch`, `create` pods. It also connects to port 1 of sandbox pods and of its control pod. | The namespace of the release |
| `<release>-api` | `get`, `list`, `create`, `delete` Sandbox objects and claims. `get` pods. `get`, `create` on `pods/exec`. `get` the network policy of the sandboxes. | The namespace of the release |
| `<release>-api` | `get` the RuntimeClasses `gvisor` and `gvisor-offline` only | The cluster |

The operator cannot delete or change a pod. The API service cannot change a pod.
It reads a pod only to check that a Sandbox object controls it, before it runs a process in it.

### Two releases in one namespace

Each release has its name in the label `boxfork.dev/release`.
The API service puts the label on each Sandbox object and claim that it makes, and it sees only these.
Thus the start of a second release does not remove the sandboxes of the first release.
The operator copies the label to the pod, and it does not reconcile an object with the label of a different release.
Each operator reconciles a Sandbox object without the label. In a namespace with two releases, give the label to each object that `kubectl` makes.

## gVisor on the nodes

Each node that runs sandboxes needs these items:

- `runsc`, `containerd-shim-runsc-v1` and the folder `gvisor-bin` of a gVisor release
- the containerd runtime `runsc`, with `ConfigPath = "/etc/containerd/runsc.toml"`
- the file `/etc/containerd/runsc.toml` with `overlay2 = "none"` in `[runsc_config]`
- the RuntimeClass `gvisor` with the handler `runsc`
- the containerd runtime `runsc-offline`, with `ConfigPath = "/etc/containerd/runsc-offline.toml"`
- the file `/etc/containerd/runsc-offline.toml` with `overlay2 = "none"` and `network = "none"` in `[runsc_config]`
- the RuntimeClass `gvisor-offline` with the handler `runsc-offline`

With `--set runtimeClass.create=true`, the chart makes the two RuntimeClasses. The nodes still need the runtimes.

With `overlay2 = "none"`, the files that a sandbox writes go to the snapshot of containerd, not to the memory of gVisor.
Snapshots on Kubernetes will need this, as on one machine. See [snapshots-and-forks.md](snapshots-and-forks.md).
[scripts/kind-gvisor.sh](../../scripts/kind-gvisor.sh) does these steps on each node of a kind cluster. You can run it again: it changes only what is not correct.

## Tests

- `cd operator && go test ./...` runs the unit tests. They check these items:
  - the CRD against the types, and the phases
  - the pod, the status, and the idempotency of the operator
  - each method of the engine, the exec and the network check
  - the blocked addresses of the chart
  - each network policy of the chart. The tests render the chart with Go `text/template`, and also with `helm template` when Helm is on the `PATH`.
- The CRD test fails when `go generate` was not run after a change to the types.
- [scripts/proof/k8s-phase1.sh](../../scripts/proof/k8s-phase1.sh) installs the chart again on a kind cluster and does the checks of this phase. It prints `PASS` or `FAIL` for each check.

## Limits

- Nothing ran on a node with an NVIDIA GPU. The tests check only the pod spec: the resource `nvidia.com/gpu` and the toleration. The proof script checks only that a Sandbox object that asks for a GPU stays `Pending` on a cluster with no GPU.
- The proof ran only on one kind cluster: one node, arm64, Kubernetes 1.37.0, containerd 2.3.4, kindnet, on Podman. It did not run on a cloud cluster or on a cluster with more nodes.
- The check of the policy at the start of a pod is proven only with kindnet. See "The start of a pod".
- The check of the traffic out of a sandbox uses one address, the Kubernetes API server. It does not prove the other blocked ranges.
- `pidsLimit` is kept in the spec, but the pod does not apply it. Kubernetes sets the limit of processes for each node, with `podPidsLimit` of the kubelet.
- Snapshot, fork, suspend, pause and resume are not available. The API gives `501 unsupported` or switches them off.
- An exec as root runs as the user of the container. Some images do not run as root.
  For these images, the manager cannot give new volumes to the user of the commands, and it logs a warning.
- The API service has one replica. While it restarts, calls fail, but the sandboxes continue to run.
- A volume is a claim with the access mode `ReadWriteOnce` by default. Two sandboxes on different nodes cannot mount it at the same time.
- There are no published images. Build the two images from this repository.
