# boxfork on Kubernetes

This page describes boxfork on Kubernetes: the `Sandbox` resource, the operator, the Kubernetes engine and the API service.
It also describes phase 2: snapshots, forks and pools, with the `SandboxSnapshot` resource, the node agent and the registry.
It is for a contributor who changes the code in `operator/`.
After you read this page, you know how a request becomes a pod, what each part must guarantee, and what is not proven.
Decisions 17 and 19 in [decisions.md](../decisions.md) give the reasons for this design.
The steps to install the chart are in [install.md](../install.md#on-kubernetes).

This page uses more names:

- A **Sandbox object** is one object of the custom resource `Sandbox`, in the API group `boxfork.dev`, version `v1alpha1`.
- The **operator** is the mode `operator` of the binary `boxfork-operator`. It makes one pod for each Sandbox object.
- The **API service** is the mode `api` of the same binary. It is the daemon of one machine, with the Kubernetes engine in place of Docker.
- The **Kubernetes engine** is the package `operator/internal/kubeengine`. It implements the engine interface of [engine.md](engine.md) with Sandbox objects.
- A **SandboxSnapshot object** is one object of the custom resource `SandboxSnapshot`. It holds the files of one sandbox, as an image in the registry.
- The **node agent** is the mode `agent` of the same binary, in a DaemonSet. On each node, it saves the files of the sandboxes of that node.
- The **registry** is the OCI registry that keeps the images of the snapshots. The chart can run one.

## The parts

The code is in a second Go module, `boxfork/operator`, so that the core binary gets no Kubernetes libraries.
The module uses the core packages through `replace boxfork => ../`.

| File | Contents |
|---|---|
| [operator/api/v1alpha1/sandbox_types.go](../../operator/api/v1alpha1/sandbox_types.go) | The types `Sandbox`, `SandboxSpec` and `SandboxStatus`, and the labels. |
| [operator/api/v1alpha1/phase.go](../../operator/api/v1alpha1/phase.go) | The phases of a Sandbox object and the moves between them. |
| [operator/api/v1alpha1/snapshot_types.go](../../operator/api/v1alpha1/snapshot_types.go) | The type `SandboxSnapshot`, its phases and the finalizer `boxfork.dev/image`. |
| [operator/chart/crds](../../operator/chart/crds) | The two CRDs. `controller-gen` makes them from the types: run `go generate ./...` in `operator/`. |
| [operator/internal/controller/sandbox.go](../../operator/internal/controller/sandbox.go) | `SandboxReconciler`: the operator. |
| [operator/internal/controller/pod.go](../../operator/internal/controller/pod.go) | `podFor`: the pod of a Sandbox object. |
| [operator/internal/controller/status.go](../../operator/internal/controller/status.go) | `observe` and `apply`: the status of a Sandbox object from its pod. |
| [operator/internal/kubeengine/engine.go](../../operator/internal/kubeengine/engine.go) | The Kubernetes engine: create, start, remove, inspect, list. |
| [operator/internal/kubeengine/exec.go](../../operator/internal/kubeengine/exec.go) | `Exec` through the subresource `pods/exec`. |
| [operator/internal/kubeengine/network.go](../../operator/internal/kubeengine/network.go) | The check that the network policy has an effect. |
| [operator/internal/kubeengine/volume.go](../../operator/internal/kubeengine/volume.go) | Volumes as PersistentVolumeClaims. |
| [operator/internal/kubeengine/found.go](../../operator/internal/kubeengine/found.go) | `Found`: the Sandbox objects that kubectl made. |
| [operator/internal/kubeengine/snapshot.go](../../operator/internal/kubeengine/snapshot.go) | `Commit`, `LocalImage` and `RemoveImage` with SandboxSnapshot objects. |
| [operator/internal/agent/agent.go](../../operator/internal/agent/agent.go) | The node agent: the reconciler of SandboxSnapshot objects on one node. |
| [operator/internal/agent/containerd.go](../../operator/internal/agent/containerd.go) | `Containerd.Save`: the files of a container, through the socket of containerd. |
| [operator/internal/agent/image.go](../../operator/internal/agent/image.go) | The new layer, the image with that layer, and the push. |
| [operator/internal/registry/registry.go](../../operator/internal/registry/registry.go) | A small client of the OCI distribution API, with basic and bearer logins. |
| [internal/sandbox/adopt.go](../../internal/sandbox/adopt.go) | `Manager.Adopt`: the manager takes in those Sandbox objects. |
| [operator/cmd/boxfork-operator](../../operator/cmd/boxfork-operator) | The three modes and their flags. |
| [operator/chart](../../operator/chart) | The Helm chart. |
| [operator/Dockerfile](../../operator/Dockerfile), [operator/helper.Dockerfile](../../operator/helper.Dockerfile) | The image of `boxfork-operator` and the helper image. |
| [scripts/kind-gvisor.sh](../../scripts/kind-gvisor.sh) | A kind cluster with gVisor on each node. `WORKERS=2` gives two worker nodes. |
| [scripts/proof/k8s-phase1.sh](../../scripts/proof/k8s-phase1.sh), [scripts/proof/k8s-phase2.sh](../../scripts/proof/k8s-phase2.sh) | The proof scripts of the two phases. |

## How the parts connect

```mermaid
flowchart LR
  client["Client: SDK, CLI, MCP server"] -->|HTTP API| api["API service: manager and Kubernetes engine"]
  kubectl["kubectl or GitOps"] -->|Sandbox object| server[("Kubernetes API server")]
  api -->|Sandbox objects, pods/exec, claims| server
  operator["operator"] -->|"watch Sandbox objects, create pods, write status"| server
  server --> pod["Pod: the init container copies the helper, then the sandbox container runs under gVisor"]
  agent["node agent, on each node"] -->|"watch SandboxSnapshot objects, write status"| server
  agent -->|"containerd socket: pause, diff, resume"| pod
  agent -->|"push, delete"| registry[("registry")]
  pod -.->|"the kubelet pulls a snapshot by digest"| registry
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
| Labels | `boxfork.dev/sandbox`, `boxfork.dev/network`, `boxfork.dev/image-hash`, and `boxfork.dev/release` when the object has it | The network policies select pods by the first two labels. |
| Topology spread | `maxSkew: 1` on `kubernetes.io/hostname` among the pods with the same `boxfork.dev/image-hash`, `ScheduleAnyway` | The copies of a fork go to different nodes when the scheduler can put them there. |
| `imagePullSecrets` | The secret of `--image-pull-secret`, when the operator has one | The kubelet logs in to the registry of the snapshots. |

## The Kubernetes engine

The engine keeps each guarantee of the engine interface that a sandbox on Kubernetes can keep.
For the others, it gives an error that matches `engine.ErrUnsupported`. The HTTP API gives the status 501 and the code `unsupported` for this error.

| Method | What it does on Kubernetes |
|---|---|
| `Info` | `Product` is `kubernetes`. `Runtimes` contains `runsc` only when the RuntimeClass of gVisor exists. |
| `EnsureImage` | It pulls nothing: the kubelet pulls the image when the pod starts. It gives `linux` and the architecture of the API service. |
| `Create` | For the image of a snapshot, the pod gets the image of its SandboxSnapshot object, by digest. It creates a Sandbox object with the labels `boxfork.dev/created-by=api` and `boxfork.dev/release=<release>`. A name that Kubernetes does not accept, such as `boxfork-sbx_…`, gets `-` in place of each bad character and a part of its hash. For a sandbox without network, see "A sandbox without network". |
| `CopyIn` | It accepts only the helper, and only checks that the object exists. The init container puts the helper in place. |
| `Start` | It waits until the phase is `Running`. After the network check passed, it also waits for the condition `NetworkPolicy`. It stops at once on a phase that ended or on a reason in `StuckReasons`. After `--start-timeout`, the error gives the cause. |
| `Exec` | It runs the process in the pod with the name of the object, through `pods/exec`. It uses a WebSocket, or SPDY when the server has no WebSocket. |
| `Remove` | It deletes the object in the foreground and waits until the object and its pod are gone. |
| `Inspect`, `List` | They read Sandbox objects. `List` gives only the objects that the API service of this release made. |
| `EnsureNetwork` | It checks that the network policy has an effect. See "The network". |
| `CreateVolume`, `RemoveVolume`, `Volumes` | A volume is a PersistentVolumeClaim with the annotation `boxfork.dev/volume-name` and the labels of `Create`. A claim that a Sandbox object mounts is in use. |
| `Commit` | With `--snapshots`, it makes a SandboxSnapshot object and waits until the node agent saved the files. See "Snapshots and forks". Without `--snapshots`, it gives `ErrUnsupported`. |
| `LocalImage` | For the image of a snapshot, it gives the image of its SandboxSnapshot object in the phase `Ready`. For all other images, it gives `ErrNotFound`. |
| `RemoveImage` | It deletes the SandboxSnapshot object and waits until it is gone, after the agent deleted the image from the registry. A missing object is not an error. |
| `Pause`, `Unpause`, `NetworkSubnets` | `ErrUnsupported`. |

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
3. `Manager.CheckSnapshots` writes a file in a test sandbox, saves its files, and starts a second sandbox from them.
   If the file is not there, or the agent fails, it switches off snapshot, fork and suspend. Without `--snapshots`, it always switches them off.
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

### One binary with three modes

The operator, the API service and the node agent are three modes of one binary, in one image.
The reason is one build, one image to release, and one copy of the types.
Each mode has its own service account, so the rights of each mode are separate. See "Rights".
The cost is a larger image for the operator and the agent, which contain the code of the manager.

## Snapshots and forks

The manager of the API service does snapshots, restores, forks and pools as on one machine.
It calls `Commit`, `LocalImage`, `RemoveImage` and `Create` of the engine, and the Kubernetes engine implements them with SandboxSnapshot objects.
The API service needs `--snapshots` for this. The chart sets it with `snapshots.enabled`, which is `true` by default.

```mermaid
sequenceDiagram
  participant M as API service
  participant K as Kubernetes API server
  participant A as node agent of the pod's node
  participant C as containerd
  participant R as registry
  M->>K: create SandboxSnapshot snap-ID (spec.sandbox)
  K-->>A: watch event
  A->>K: get the Sandbox object and its pod
  A->>K: finalizer, phase Pending, nodeName
  A->>C: pause, diff, resume
  A->>R: push the layers that it does not have, then the manifest
  A->>K: phase Ready, image by digest
  M->>K: read the phase until Ready
```

### The `SandboxSnapshot` resource

| Field | Meaning |
|---|---|
| `spec.sandbox` | The name of the Sandbox object to save, in the same namespace. It cannot change. |
| `status.phase` | `Pending`, then `Ready` or `Failed`. A phase moves only forward, and `Ready` and `Failed` are ends. |
| `status.image` | The image in the registry, by digest: `<registry>/<namespace>/boxfork-snapshot:<name>@sha256:…`. |
| `status.nodeName` | The node whose agent saved the files. That agent also deletes the image. |
| `status.sourceImage`, `status.layers`, `status.size` | The image of the sandbox, the number of layers of the new image, and the bytes of the new layer. |
| `status.message` | Why the save failed, or why the image is not deleted yet. |

The name has a maximum of 63 characters, because it is also the tag of the image.
The engine names the object `snap-` and the ID of the snapshot without `snap_`.
The object gets the labels `boxfork.dev/created-by=api` and `boxfork.dev/release`, as a Sandbox object does.
`kubectl get sandboxsnapshots` (short name `sbxsnap`) shows the phase, the sandbox and the node.

### The node agent

`Agent.Reconcile` does these steps for each SandboxSnapshot object:

1. It ignores these objects:
   - an object with the label of a different release
   - an object at an end
   - an object that the agent of a different node took
2. It reads the Sandbox object and its pod from the API server, not from a cache.
   The pod must have the name of the Sandbox object, and the Sandbox object must control it.
3. If the files can never be saved, it sets `Failed` with the reason. Examples: no Sandbox object, a sandbox that ended, a pod with a different owner.
   If the pod does not run yet, it looks again after 2 seconds.
   If the pod is on a different node, it does nothing.
4. It adds the finalizer `boxfork.dev/image`, and it writes `Pending` with its node. It does this before it saves anything.
5. It saves the files of the container `sandbox`. See "The save".
6. It pushes the image, and it writes `Ready` and the image. If a step fails, it writes `Failed` and the reason.

A step can stop at any point, for example when the agent restarts.
The next run starts again from step 1, and an object in `Pending` on its own node gets a new save.
The push of the same image again is not an error: the registry keeps one copy of each layer.

### The save

`Containerd.Save` uses the socket of containerd, in the namespace `k8s.io`. The agent itself mounts nothing.

1. It takes a lease of containerd. All that the save writes in containerd lives only as long as the lease.
2. It reads the container, its image, the manifest and the configuration of that image.
3. It pauses the task of the container. It asks the diff service of containerd for the difference between the files of the container and its image.
   Then it resumes the task, also when the diff failed. A task that was paused before stays paused.
4. It reads the difference, a tar archive. It removes each entry at or below a mount point of the container.
   Examples are `/etc/hosts`, `/etc/resolv.conf`, `/dev/shm`, `/.boxfork` and the volumes. The kubelet gives these, and they are not files of the sandbox.
5. It compresses the rest with gzip into a file in `/tmp`, and it calculates the two digests of the layer.
6. It puts the new layer on top of the layers of the image. The new image has a new configuration and a new manifest.
   It keeps the media types of the image, Docker or OCI.

With `overlay2 = "none"`, gVisor writes the files of a sandbox to the snapshot of containerd, so the difference has them. See "gVisor on the nodes".

The push sends only the layers that the registry does not have. It reads a layer of the image from containerd.
If containerd deleted that layer after the unpack (`discard_unpacked_layers`, as on kind), it gets the layer again from the registry of the image.
That registry must give the image without a login. If it does not, the save fails and the message tells why.

### The deletion of a snapshot

`RemoveImage` deletes the SandboxSnapshot object and waits until it is gone.
The finalizer keeps the object until the agent deleted the manifest from the registry, by its digest and by its tag.
The agent of the node in `status.nodeName` does this at once.
If that agent does not do it, the agent of a different node does it after `--grace`, 2 minutes by default. This is for a node that is gone.
An object that failed before it had the finalizer goes at once.

The registry deletes the manifest. The layers stay on its disk until you run its garbage collection.

### The registry

With `snapshots.registry.create`, the chart runs a registry in the namespace:

- the image `registry:3` of the CNCF Distribution project, as user 65532, with a PersistentVolumeClaim of 10 GiB
- a login of its own: a random password, made once and kept at each upgrade, in the Secret `<release>-registry-login`
- the same login for the kubelet, in the Secret `<release>-registry-pull` of the type `kubernetes.io/dockerconfigjson`
- a Service with the node port 30500

The agent pushes to the address of the Service. The nodes pull from `localhost:30500`.
containerd uses HTTP for `localhost` and needs no change to its configuration.
The pull needs kube-proxy to send the traffic of a node port on `localhost` to the registry.
The `iptables` mode of kube-proxy does this by default. With a different mode, or a network plugin that replaces kube-proxy, use a registry of your own.

For a registry of your own, set `snapshots.registry.create=false` and these values:

| Value | Meaning |
|---|---|
| `snapshots.registry.pull` | The registry and a path in it, as the nodes pull from it. Example: `registry.example.com/boxfork`. |
| `snapshots.registry.endpoint` | The address that the agent pushes to. It is `https://` and the host of `pull` by default. |
| `snapshots.registry.loginSecret` | A Secret with the keys `username` and `password`, for the agent. |
| `snapshots.registry.pullSecret` | A Secret of the type `kubernetes.io/dockerconfigjson`, for the kubelet. |

The operator gives the pull Secret to each sandbox pod as `imagePullSecrets`. The Secret is not mounted in the pod.

### Forks, pools and suspensions

A fork is a snapshot and the sandboxes that start from it, as on one machine.
The copies of a fork have the same image, so the topology spread of their pods puts them on different nodes when the scheduler can.
The spread is `ScheduleAnyway`: a cluster with one node still gets all copies.

Pools are the pools of the manager, on the Kubernetes engine. There is no `SandboxPool` resource. Decision 19 gives the reason.
A pool of a snapshot works, because `LocalImage` finds the snapshot.

A suspension also saves the files through `Commit`, so `--snapshots` turns it on.
The suspension deletes the Sandbox object. The next call makes a new Sandbox object from the saved files, on any node.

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

The chart installs six network policies:

| Policy | Pods | Ingress | Egress |
|---|---|---|---|
| `<release>-sandboxes` | Sandbox pods with a network | Only from the pods of the API service | All addresses, but not the metadata services of the clouds and not the address ranges of the cluster. DNS on port 53 stays open to the metadata addresses and to the DNS pods of the cluster. |
| `<release>-sandboxes-offline` | Sandbox pods with `network: none` | None | None |
| `<release>-api` | The pods of the API service | Port 7070, from all pods that are not sandboxes, and from addresses that are not in `podCIDRs` | All |
| `<release>-operator` | The pods of the operator | None from pods. The kubelet probes come from the node. | All |
| `<release>-agent` | The pods of the node agent | None | All |
| `<release>-registry` | The pod of the registry | Port 5000, from the pods of the agent, and from addresses that are not in `podCIDRs`: the nodes | All |

The last two policies come only with `snapshots.enabled`, and the last one only with `snapshots.registry.create`.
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
| `<release>-api` | `get`, `list`, `create`, `delete` Sandbox objects and claims. `get`, `create`, `delete` SandboxSnapshot objects. `get` pods. `get`, `create` on `pods/exec`. `get` the network policy of the sandboxes. | The namespace of the release |
| `<release>-agent` | `get`, `list`, `watch`, `update` SandboxSnapshot objects. `update` their status. `get` Sandbox objects and pods. | The namespace of the release |
| `<release>-api` | `get` the RuntimeClasses `gvisor` and `gvisor-offline` only | The cluster |

The operator cannot delete or change a pod. The API service cannot change a pod.
It reads a pod only to check that a Sandbox object controls it, before it runs a process in it.

### The node agent

The node agent has the socket of containerd. With that socket, a program can start any container as root on the node.
Thus the agent is the part of boxfork with the most power, and this section gives its threat model.

What the agent has:

| Item | Value | Reason |
|---|---|---|
| From the node | The socket of containerd only, as a `hostPath` of the type `Socket` | The save needs containerd. The agent mounts nothing more. |
| User | 65532, group 65532, and the group 0 | The socket lets the group 0 in. The agent is not root. |
| Process | No capabilities, no privilege escalation, a root file system that it cannot write, seccomp `RuntimeDefault` | The same as the other parts. |
| Network | No `hostNetwork`, no port, no Service. The health and metrics servers are off. The policy `<release>-agent` lets nothing in. | Nothing on the network can call the agent. |
| Kubernetes | The rights in the table above | It reads; it writes only SandboxSnapshot objects. |
| Secrets | The login of the registry, through the environment | It pushes and deletes images. |

What the agent takes in, and the protection for each item:

| Input | Threat | Protection |
|---|---|---|
| A SandboxSnapshot object | A person who can create one tries to save a different container, such as a pod of `kube-system`. | The agent saves only the container `sandbox` of the pod with the name of the Sandbox object, in the same namespace. The Sandbox object must control the pod. |
| The files of the sandbox | Code in the sandbox writes files to attack the agent. | containerd makes the difference. The agent reads the names in the archive and copies the data to one compressed file. It never runs or unpacks a file of the sandbox. A bad archive makes the save fail. |
| The mount points | The files that the kubelet puts in the pod, or the volumes, go to the registry. | The agent removes each entry at or below a mount point of the container. |
| The pause | A save stops with the sandbox paused. | The agent resumes the task after the diff in all cases, with a context of its own. A test proves this. |
| The registry | A different pod reads the files of a snapshot, or puts an image there. | The registry needs the login. The policy lets in only the agent and the nodes. A sandbox cannot reach the node port when the values give `nodeCIDRs`. |

What the protections do not cover:

- A person who controls the agent process controls containerd, and thus the node. The protections only make the agent hard to reach.
- Each agent has the same login. One agent can change or delete the image of any snapshot in the registry.
- The group 0 gives the agent the rights of that group on the files that it can see. It sees only the socket and its own image.
- A person who can create SandboxSnapshot objects can save each sandbox of the namespace. The API service has this right, and a cluster administrator can give it to others.
- The agent can send traffic to all addresses. It needs the API server, the registry, and the registries of the images.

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
Snapshots on Kubernetes need this, as on one machine. See [snapshots-and-forks.md](snapshots-and-forks.md).
[scripts/kind-gvisor.sh](../../scripts/kind-gvisor.sh) does these steps on each node of a kind cluster. You can run it again: it changes only what is not correct.

## Tests

- `cd operator && go test ./...` runs the unit tests. They check these items:
  - the CRD against the types, and the phases
  - the pod, the status, and the idempotency of the operator
  - each method of the engine, the exec and the network check
  - the blocked addresses of the chart
  - each network policy of the chart. The tests render the chart with Go `text/template`, and also with `helm template` when Helm is on the `PATH`.
  - the rights and the security settings of the node agent, and the login of the registry
  - the agent: which node saves, the finalizer, the deletion, the failures, and the resume after a pause
  - the new layer: the mount points left out, the digests, the image with one more layer, and the push of the missing layers only
  - the registry client against a fake registry, with no login, a basic login and a bearer token
  - `Commit`, `LocalImage`, `RemoveImage` and the create from a snapshot, with a fake agent
- The CRD test fails when `go generate` was not run after a change to the types.
- [scripts/proof/k8s-phase1.sh](../../scripts/proof/k8s-phase1.sh) installs the chart again on a kind cluster and does the checks of phase 1. It prints `PASS` or `FAIL` for each check.
- [scripts/proof/k8s-phase2.sh](../../scripts/proof/k8s-phase2.sh) does the same for phase 2, on a cluster with two worker nodes.
  It checks a snapshot, a restore on the other node, a fork into 3 copies and the deletion of the image.
  It also checks a pool, the registry and a suspension.

## Limits

- Nothing ran on a node with an NVIDIA GPU. The tests check only the pod spec: the resource `nvidia.com/gpu` and the toleration. The proof script checks only that a Sandbox object that asks for a GPU stays `Pending` on a cluster with no GPU.
- The proofs ran only on kind clusters on Podman: arm64, Kubernetes 1.37.0, containerd 2.3.4, kindnet.
  Phase 1 ran on one node and on three nodes. Phase 2 ran on three nodes, two of them workers. Nothing ran on a cloud cluster.
- The check of the policy at the start of a pod is proven only with kindnet. See "The start of a pod".
- The check of the traffic out of a sandbox uses one address, the Kubernetes API server. It does not prove the other blocked ranges.
- `pidsLimit` is kept in the spec, but the pod does not apply it. Kubernetes sets the limit of processes for each node, with `podPidsLimit` of the kubelet.
- Pause and resume are not available. The API gives `501 unsupported`.
- The proof of phase 2 checks one suspension and its wake on the same cluster. It does not check a suspension with volumes or with a pool.
- The proof saved only small changes: one file written and one file deleted. A large change was not measured.
- The agent saves only with containerd. A node with CRI-O gets `Failed`.
- The registry does not free the space of deleted layers. Run its garbage collection.
- On a node that deletes the layers of an image after the unpack, the agent gets them from the registry of the image. A private image there makes the save fail.
- The chart's registry needs the node port on `localhost`. See "The registry".
- The paths that an image keeps in volumes of its own are not known to the Kubernetes engine. The manager thus does not list them as `excluded_paths`.
- An exec as root runs as the user of the container. Some images do not run as root.
  For these images, the manager cannot give new volumes to the user of the commands, and it logs a warning.
- The API service has one replica. While it restarts, calls fail, but the sandboxes continue to run.
- A volume is a claim with the access mode `ReadWriteOnce` by default. Two sandboxes on different nodes cannot mount it at the same time.
- There are no published images. Build the two images from this repository.
  The chart's registry uses the public image `registry:3`.
