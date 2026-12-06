# Install boxfork on a Linux machine

This page tells you how to install boxfork on a Linux machine, and how to change, serve and remove it.

boxfork runs on one Linux machine (x86_64 or arm64) that has Docker.
The installer installs all other parts:

- gVisor
- the NVIDIA Container Toolkit, on a GPU machine
- the `boxfork` binary
- a service that starts at boot

**What we tried.** We ran these items on a new Ubuntu 24.04 system (arm64) with Docker 29 and gVisor:

- the installer
- an upgrade
- the first-boot script
- HTTPS
- the container image

On 6 December 2026, the installer ran on a Google Cloud VM: x86_64, Ubuntu 24.04, an NVIDIA L4 with driver 580.178.04, Docker 29.10.1.
It found the GPU, set up gVisor with `--nvproxy`, and its test sandbox passed.
[gcp.md](gcp.md#what-ran-on-a-real-project) gives the record.
The other parts of this page did not run on x86_64 or on a real cloud account.
On a system without `apt` (Fedora, RHEL and related systems), the steps of the installer ran only against stand-ins.
We wrote the cloud guides ([AWS](aws.md), [Google Cloud](gcp.md)) from the documentation of the providers, and the guides say this.

To run boxfork on a Kubernetes cluster, read [On Kubernetes](#on-kubernetes).

## 1. Get a release

There is no published release at this time, so you must build one.
Run this command on a computer that has Go 1.26 or later:

```sh
make dist VERSION=0.1.0
```

Then `dist/` contains all that a machine needs:

| File | What it is |
|---|---|
| `boxfork-linux-amd64.tar.gz`, `boxfork-linux-arm64.tar.gz` | the daemon, for each chip type |
| `install.sh` | the installer |
| `cloud-startup.sh` | a script for a cloud's "run at first boot" field, with this release's checksums written into it |
| `*.sha256` | the checksum of the installer and of each archive |

If you plan to serve the release from an address (for the first-boot script), give the address.
Then the build also writes the address into that script:
`make dist VERSION=0.1.0 RELEASE=https://example.com/boxfork/0.1.0`.

## 2. Install

1. Copy the installer and the archive for the chip type of the machine to the machine.
2. Run the installer on the machine:

   ```sh
   sudo sh install.sh --from ./boxfork-linux-amd64.tar.gz
   ```

The installer does these steps:

1. If Docker is missing, it installs Docker with the script from Docker.
2. On a machine with an NVIDIA GPU and driver, it installs the NVIDIA Container Toolkit and tells Docker about it.
3. It installs gVisor and registers gVisor with Docker.
   It also does a check that gVisor supports the version of the GPU driver.
4. It installs the binary and a systemd service.
5. It starts a test sandbox, runs a command in the sandbox and removes the sandbox.

At the end, the installer prints what the daemon found: the isolation, the GPUs, and if snapshots work.
It also prints each warning from the run.
Run `sh install.sh --help` to see the options.

The installer does not install the NVIDIA *driver* itself.
Start from a machine image that includes the driver.

When you run the installer again, it upgrades boxfork in place.
The sandboxes continue to run, and the service keeps its settings.

If the service that the installer set up does not answer, the installer gives a warning and still ends with success.
If a script must know about this condition, add `--require-daemon`.
With this option, a service that does not answer is a failure.

## 3. Use it

The API listens only on the machine itself (`127.0.0.1:7070`).
The API needs an API key.
The daemon wrote the API key to `/var/lib/boxfork/api-key`.

To use the API from your own computer, open a tunnel.
Then set the CLI or an SDK to use the tunnel:

```sh
ssh -N -L 7070:127.0.0.1:7070 <user>@<machine> &
export BOXFORK_URL=http://127.0.0.1:7070
export BOXFORK_API_KEY=<the key>
boxfork info
```

## Serving the API to other machines

The safe default is the tunnel above.
There are two other ways.

### Over a private network

Make the daemon listen on the private address of the machine.
Let the firewall of the cloud control who can reach the port.

**Caution:** Use this way only where you trust the network between the machines.
This way is plain HTTP, and the API key goes through the network without encryption.

```sh
sudo sh install.sh --from ./boxfork-linux-amd64.tar.gz --listen 10.0.0.5:7070
```

### Over HTTPS

Give the daemon a certificate and the key of the certificate.
The commands below need these two things:

- a domain name that points to the machine
- [certbot](https://certbot.eff.org) on the machine (`sudo apt-get install certbot` on Ubuntu)

```sh
sudo certbot certonly --standalone -d box.example.com \
  --deploy-hook "systemctl restart boxfork || true"
sudo sh install.sh --from ./boxfork-linux-amd64.tar.gz --listen 0.0.0.0:443 \
  --tls-cert /etc/letsencrypt/live/box.example.com/fullchain.pem \
  --tls-key /etc/letsencrypt/live/box.example.com/privkey.pem
```

- `certbot --standalone` answers the certificate authority on port 80.
  Thus port 80 must be open to the internet during the issue of the certificate and during each renewal.
  Port 443 must be open to each client of the API.
- The installer does a check of the result.
  It sends a request to the daemon over HTTPS from the machine itself, and it trusts only the certificate that you gave.
  It starts a test sandbox in the same way.
- HTTPS stays on when you run the installer again with other settings.
  Only `--no-tls` sets HTTPS to off.

The first-boot script keeps the installer that it used at `/etc/boxfork/install.sh`.
On a machine that the first-boot script installed, use this command to set HTTPS to on:
`sudo sh /etc/boxfork/install.sh --from /usr/local/bin/boxfork --listen 0.0.0.0:443 --tls-cert ... --tls-key ...`.
The first-boot script cannot do this, because a new machine does not have a certificate.

Then set `BOXFORK_URL=https://box.example.com`.
The daemon reads the certificate when it starts, so the daemon must restart after a renewal.
The hook in the command above does the restart.
The first time, before the service exists, the hook does nothing.
The sandboxes continue to run during a restart.

**Caution:** Also with HTTPS, open the port only to the addresses that need it.
One API key gives full control of all sandboxes.

## Other settings

Put more flags for the daemon in `--extra-args`, for example:

```sh
sudo sh install.sh --from ./boxfork-linux-amd64.tar.gz \
  --extra-args "--max-sandboxes 50 --gpu-idle-suspend 15m"
```

`boxfork serve --help` lists the flags.
`--extra-args` replaces the extra flags that you gave before.
The address, the isolation and HTTPS are separate settings, and the installer keeps them.
To read the log of the service, use `journalctl -u boxfork`.

The settings are in `/etc/boxfork/boxfork.env`, and systemd reads this file.
You can edit the file.
After an edit, run `systemctl restart boxfork`.
The installer uses the values that it finds in the file:

- The installer keeps your own lines as they are, for example a proxy for the pull of images.
- The installer reads its five settings in the same way as systemd.
  If a setting is in the file two times, the last line applies.
  The next installation writes each setting one time, with that value.
- A value can be in quotation marks.
  The installer refuses a backslash, and it refuses a setting that continues on the next line.
  Put each setting on one line.

## The cloud's metadata service

A cloud machine can ask a fixed address, `169.254.169.254`, about itself.
The answer includes the start-up script of the machine.
If the machine has a role (AWS) or a service account (Google Cloud), the answer also includes credentials for it.
The traffic of a sandbox goes out through the machine, so code in a sandbox can also ask.

The service that the installer sets up prevents this.
The daemon adds a rule to the firewall of the machine.
The rule is a chain with the name `BOXFORK-METADATA`, and the `DOCKER-USER` chain of Docker goes to it.
The rule refuses the traffic of sandboxes to that address and to the addresses near it.
The daemon sets the rule again each half minute, in case something removed it.

Name lookups (port 53) stay permitted, because on some clouds the name server is at the same address.
`boxfork info` shows the result:

```
sandboxes kept from the cloud metadata service  yes
```

- The installer gives a warning when the answer is `no`, and the log of the daemon gives the cause.
  These are the usual causes:
  - The daemon does not run as root.
  - The configuration of Docker uses nftables and not iptables.
  - The daemon runs as a container.
- With `--extra-args "--block-metadata require"`, the daemon does not start where it cannot set the rule.
  With this setting, the daemon also sets the rule again before each sandbox that goes on the network.
  The daemon refuses the sandbox where it cannot set the rule.
  The cost is a small number of firewall commands for each sandbox.
  Without this setting, the daemon repairs a firewall that something reset in less than half a minute.
  Sandboxes that a client creates in that interval can reach the service.
- `--extra-args "--block-metadata off"` removes the rule.
  It also removes the rule that an earlier run of the daemon set.
- The daemon keeps the rule first in the `DOCKER-USER` chain of Docker.
  If a rule of yours must come before it, the daemon moves your rule behind it at the next half minute.
  To let sandboxes reach these addresses, use `off`.
- The rule is one layer of protection.
  Do not give the machine a role or a service account that it does not need.
  The [AWS](aws.md) and [Google Cloud](gcp.md) guides show how to do this.

## Name servers

Under gVisor, a sandbox cannot reach the name server that Docker runs for its networks.
Thus the daemon makes each new sandbox ask the name servers to which Docker itself forwards.
If the log of the daemon says that names will not resolve, Docker gave no name server that the daemon can use.
An example is a machine whose only name server is on `127.0.0.x`.
In that case, give the name servers yourself with `--extra-args "--dns 10.0.0.2 --dns 1.1.1.1"`.

## One shared directory for all sandboxes

To give each sandbox one shared, read-only directory, for example for model weights, add `--volume`:

```sh
sudo sh install.sh --from ./boxfork-linux-amd64.tar.gz \
  --extra-args "--volume models:/models:ro"
```

The daemon creates the volume on the first start and keeps it during upgrades.
The section about volumes in the README shows how to fill the volume.
The volume is in the storage of Docker, so the disk of that storage needs the space.
`docker volume inspect boxfork-vol-models` shows the location.

## As a container

For machines on which all software runs in containers, the daemon is also a container image.
The daemon controls the Docker of the machine through the socket of Docker.
Because gVisor is a part of the machine and not of the image, set up gVisor first.
`--engine-only` does this and does not install the daemon or a service:

```sh
sudo sh install.sh --engine-only
sudo docker build -t boxfork .        # in the source tree
sudo docker run -d --name boxfork --restart unless-stopped \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /var/lib/boxfork:/var/lib/boxfork \
  -p 127.0.0.1:7070:7070 boxfork
sudo cat /var/lib/boxfork/api-key
```

There is no published image at this time.
Thus `docker build` needs the source of this repository on the machine.
As an alternative, build the image on a different computer and move it with `docker save boxfork | ssh <machine> sudo docker load`.

- A program that can reach the Docker socket controls the machine.
  Thus this container has the same trust as root on the machine.
- If the machine does not have gVisor, the daemon tells you that the sandboxes are plain containers.
- From a container, the daemon cannot set the firewall of the machine.
  Thus sandboxes can reach the metadata service of the cloud, and `boxfork info` shows this.
  On a cloud machine, add the rule yourself after the daemon starts, and give the machine no role or service account.
  The rule stays until the machine restarts.

  ```sh
  subnet=$(docker network inspect boxfork --format '{{(index .IPAM.Config 0).Subnet}}')
  for dst in 169.254.0.0/16 168.63.129.16 100.100.100.200 192.0.0.192; do
    sudo iptables -I DOCKER-USER -s "$subnet" -d "$dst" -p tcp ! --dport 53 -j REJECT
    sudo iptables -I DOCKER-USER -s "$subnet" -d "$dst" -p udp ! --dport 53 -j REJECT
  done
  ```

  These are the addresses to which the rule of the daemon applies, for TCP and UDP.
  The rule of the daemon also refuses all other kinds of traffic to these addresses.
  If something makes the `boxfork` network again, the network can get a different range.
  Then you must set the rule again for the new range.
- The image has no NVIDIA tools and gives no GPUs.
  On a GPU machine, use the installer.
- The log of the daemon gives a warning that the API is on plain HTTP outside the machine.
  The cause is that the daemon sees the address of the container, not the `-p 127.0.0.1:` in front of it.
- **Caution:** Run only one daemon for each Docker.
  A second daemon removes the sandboxes of the first daemon when it starts.

## On Kubernetes

On a Kubernetes cluster, boxfork is a Helm chart with these parts:

- the operator, which makes one pod for each `Sandbox` object
- the API service, which speaks the HTTP API of boxfork
- the node agent on each node, which saves the files of a sandbox for snapshots, forks and suspensions
- a registry for the images of the snapshots, or a registry of your own

Thus the SDKs, the CLI and the MCP server work with no change.
A team can also create sandboxes with `kubectl` and GitOps.
For a few Linux machines without Kubernetes, see [k3s.md](k3s.md). It makes a cluster with k3s and installs boxfork on it.
[internals/kubernetes.md](internals/kubernetes.md) describes how the parts work, and what is not proven.

**What we tried.** We ran each step of this section on kind clusters with gVisor: arm64, Kubernetes 1.37.0, on Podman.
One cluster had one node. One cluster had a control plane and two workers, for the snapshots across nodes and for a drain of a node with 4 sandboxes.
The two clusters also joined one control service on the same computer.
Nothing ran on a cloud cluster or on a node with a GPU.

### What the cluster needs

- gVisor on each node that runs sandboxes, with two containerd runtimes and two RuntimeClasses:

  | RuntimeClass | Handler | Settings of `runsc` | Use |
  |---|---|---|---|
  | `gvisor` | `runsc` | `overlay2 = "none"` | All sandboxes with a network |
  | `gvisor-offline` | `runsc-offline` | `overlay2 = "none"`, `network = "none"` | Sandboxes without network. They have only the device `lo`. |

  [scripts/kind-gvisor.sh](../scripts/kind-gvisor.sh) shows the files and the settings.
  With `--set runtimeClass.create=true`, the chart makes the two RuntimeClasses. The nodes still need the runtimes.
- A network plugin that enforces network policies. See "If the network plugin ignores network policies".
- The address ranges of the pods, the services and the nodes of the cluster. See "Give the address ranges of the cluster".
- A default storage class, for the state of the API service, for volumes and for the registry.
- containerd on each node, for snapshots. The node agent uses its socket, `/run/containerd/containerd.sock` by default.
- For the registry of the chart: kube-proxy in the mode `iptables`, the default. See "Snapshots and the registry".
- Helm and `kubectl`. We used Helm 4.3 and `kubectl` 1.37.

### Try it on kind

1. Make a kind cluster with gVisor on each node:

   ```sh
   KUBECONFIG_OUT=$HOME/.kube/kind-boxfork sh scripts/kind-gvisor.sh
   export KUBECONFIG=$HOME/.kube/kind-boxfork
   ```

   With Podman, set `KIND_EXPERIMENTAL_PROVIDER=podman` first.
   For two worker nodes, set `WORKERS=2`. A snapshot can then start again on the other node.
2. Do the procedure in "Install the chart". In step 1, load the images into the nodes and do not push them:

   ```sh
   docker save -o boxfork-operator.tar boxfork-operator:dev
   docker save -o boxfork-helper.tar boxfork-helper:dev
   kind load image-archive --name boxfork boxfork-operator.tar
   kind load image-archive --name boxfork boxfork-helper.tar
   ```

   With Podman, use `podman` in place of `docker`.
   Podman gives the images the names `localhost/boxfork-operator` and `localhost/boxfork-helper`. Give these names to the chart in step 2.

[scripts/proof/k8s-phase1.sh](../scripts/proof/k8s-phase1.sh) does all of these steps and checks the result.
[scripts/proof/k8s-phase2.sh](../scripts/proof/k8s-phase2.sh) does them too, and checks snapshots, forks and pools on two worker nodes.

### Install the chart

There are no published images at this time.

1. Build the two images in the source tree, and push them to a registry that the cluster can use:

   ```sh
   docker build -f operator/Dockerfile -t boxfork-operator:dev .
   docker build -f operator/helper.Dockerfile -t boxfork-helper:dev .
   ```

2. Make the namespace, and let it admit only pods of the Pod Security level `baseline`.
   The operator makes pods there, and a pod with a `hostPath` is root on its node. Sandboxes run as root, so do not use `restricted`:

   ```sh
   kubectl create namespace boxfork
   kubectl label namespace boxfork pod-security.kubernetes.io/enforce=baseline
   ```

   `helm install` refuses a namespace without this label. The operator also checks the namespace at its start, and stops if it admits a `hostPath`.
3. Install the chart.
   Give the names of your images with `--set image.repository=...` and `--set helperImage.repository=...`.
   Give the address ranges of the cluster. These are the values for kind on Podman:

   ```sh
   helm install bf operator/chart -n boxfork \
     --set 'networkPolicy.podCIDRs={10.244.0.0/16}' \
     --set 'networkPolicy.serviceCIDRs={10.96.0.0/16}' \
     --set 'networkPolicy.nodeCIDRs={10.89.0.0/24}'
   ```

4. Wait until the API service is ready.
   It starts test sandboxes to check gVisor and the network. On a new node, this can take some minutes.

   ```sh
   kubectl -n boxfork rollout status deploy/bf-api --timeout=5m
   ```

5. Make sure that the API service saw the network keep sandboxes apart.
   Find the line "boxfork API service is serving" in the log of the API service:

   ```sh
   kubectl -n boxfork logs deploy/bf-api | grep 'is serving'
   ```

   It must give `"network_isolated":true`, and `"snapshots":true` for snapshots, forks and suspensions.

The chart makes an API key in the Secret `bf-api-key`, and it keeps the key at each upgrade.
To use a key of your own, put it in a Secret and give `--set api.apiKey.existingSecret=<name>`.
With `helm template`, as GitOps tools use it, the chart makes a new key and new logins of the registry each time.
For GitOps, make these Secrets yourself. See "Snapshots and the registry".

The node agent and the registry run in the namespace `boxfork-bf-system`, which the chart makes.
The API service has no rights there.

These values limit the disk:

| Value | Default | Meaning |
|---|---|---|
| `operator.sandboxEphemeralStorage` | `10Gi` | The most that each sandbox writes to the disk of its node, with its logs. The kubelet evicts a sandbox that writes more. |
| `snapshots.maxSize` | `4Gi` | The largest new layer of a snapshot, compressed. A larger snapshot fails with the reason. |
| `snapshots.agent.tempSize` | `10Gi` | The temporary space of the agent. Give at least two times `snapshots.maxSize`, because the agent saves two snapshots at the same time. |
The file [operator/chart/values.yaml](../operator/chart/values.yaml) gives all settings, for example the default image and the timeout.

### Give the address ranges of the cluster

A sandbox must not reach the cluster itself: the API service, the operator, the Kubernetes API server, the kubelets and the pods of other namespaces.
The network policy of the sandboxes blocks the address ranges that you give in three values:

| Value | Addresses | On kind |
|---|---|---|
| `networkPolicy.podCIDRs` | The pods | `10.244.0.0/16` |
| `networkPolicy.serviceCIDRs` | The services | `10.96.0.0/16` |
| `networkPolicy.nodeCIDRs` | The nodes | The IPv4 range of the network `kind`, for example `10.89.0.0/24` on Podman or `172.18.0.0/16` on Docker |

On kind, get the ranges with these commands:

```sh
kubectl -n kube-system get configmap kubeadm-config -o jsonpath='{.data.ClusterConfiguration}' | grep -E 'podSubnet|serviceSubnet'
docker network inspect kind | grep Subnet
```

On a cloud cluster, get the ranges from the settings of the cluster and of its network.
A list can contain IPv4 and IPv6 ranges.

Some network plugins send pod traffic between nodes through a tunnel, for example flannel with VXLAN in k3s.
Then a node reaches the registry on a different node from the address of its tunnel, which is in the range of the pods.
Add the tunnel address of each node to `networkPolicy.nodeCIDRs`. If not, a fork or a move to a different node fails with `ErrImagePull`.
[k3s.md](k3s.md#4-install-the-chart) shows how to find these addresses with flannel.
With empty values, a sandbox can reach the cluster. The API service then reports the network as not isolated.

### If the network plugin ignores network policies

Some network plugins ignore network policies. Then these items are true:

- A sandbox with a network can reach the other sandboxes, the metadata service of the cloud and the cluster.
- The API service starts. It logs a warning and gives `network_isolated` and `metadata_blocked` as `false` in `GET /v1/info`.
- A sandbox without network still has no network, because it uses the RuntimeClass `gvisor-offline`.
- Without the RuntimeClass `gvisor-offline`, the API service refuses a sandbox without network with the error `unsupported`.

The same is true when you install the chart with `--set networkPolicy.enabled=false`.
Use such a cluster only for code that you trust.

### Connect a client

1. Make the API service available on your computer:

   ```sh
   kubectl -n boxfork port-forward svc/bf-api 7070:7070
   ```

2. In a different terminal, give the address and the key to the client:

   ```sh
   export BOXFORK_URL=http://127.0.0.1:7070
   export BOXFORK_API_KEY=$(kubectl -n boxfork get secret bf-api-key -o jsonpath='{.data.api-key}' | base64 -d)
   ```

3. Use the SDK as on one machine:

   ```python
   from boxfork import Sandbox

   with Sandbox.create("ubuntu:24.04") as sbx:
       print(sbx.run("uname -r").stdout)   # 4.19.0-gvisor
   ```

Each sandbox is a `Sandbox` object and a pod in the namespace `boxfork`:

```sh
kubectl -n boxfork get sandboxes
```

### Create a sandbox with kubectl

1. Write the object to a file, for example `sandbox.yaml`:

   ```yaml
   apiVersion: boxfork.dev/v1alpha1
   kind: Sandbox
   metadata:
     name: my-sandbox
     namespace: boxfork
   spec:
     image: ubuntu:24.04
     cpu: "1"
     memoryMB: 1024
   ```

2. Apply the file, and wait until the phase is `Running`:

   ```sh
   kubectl apply -f sandbox.yaml
   kubectl -n boxfork wait sandbox/my-sandbox --for=jsonpath='{.status.phase}'=Running --timeout=3m
   ```

3. Use the sandbox from a client. Its ID is the name of the object:

   ```python
   sbx = Sandbox.connect("my-sandbox")
   print(sbx.run("hostname").stdout)   # my-sandbox
   ```

The API service finds the object some seconds after its phase is `Running`.
It waits until the operator sees the network policy in effect on the pod: the condition `NetworkPolicy` is `True`.
A sandbox that `kubectl` made has no timeout. Delete it with `kubectl delete`, or kill it from a client.
If the sandbox does not start, `kubectl -n boxfork get sandbox my-sandbox -o wide` shows the cause in the column `Message`.

### Snapshots and the registry

Snapshots, forks, pools and suspensions work as on one machine. The SDK does not change:

```python
sbx = Sandbox.create("ubuntu:24.04")
snap = sbx.snapshot()
copies = sbx.fork(3)                       # on different nodes, when the scheduler can
other = Sandbox.create(snapshot=snap.id)   # on any node
```

The node agent saves the files of a sandbox as an image in a registry. A sandbox from a snapshot pulls that image on its node.
Each snapshot is also a `SandboxSnapshot` object: `kubectl -n boxfork get sandboxsnapshots`.

By default, the chart runs a registry in the namespace of the agent, with a volume of 10 GiB and two logins.
The agent pushes and deletes with one login, in the cluster only. The nodes pull with the other login, which only reads.

The nodes pull at `localhost:30500`. This needs kube-proxy in the mode `iptables`, which sends a node port on `localhost` to the registry.
The node port is open on each address of each node. Keep it from outside the cluster with a firewall.
Give `networkPolicy.nodeCIDRs`, so that only the nodes reach the registry at that port.

For GitOps, make the Secrets of the two logins yourself, and give their names:

| Value | Secret |
|---|---|
| `snapshots.registry.loginSecret` | The push login: the keys `username`, `password` and `htpasswd`, in the namespace of the agent |
| `snapshots.registry.pullLoginSecret` | The pull login: the key `htpasswd`, in the namespace of the agent |
| `snapshots.registry.pullSecret` | The pull login for `localhost:30500`, of the type `kubernetes.io/dockerconfigjson`, in the namespace `boxfork` |

The agent fetches the layers of an image that its node deleted, as on kind, from the registry of that image.
It connects only to public addresses for this. For a registry in your network, give its name in `snapshots.agent.originAllow`.

If the cluster does not have kube-proxy in the mode `iptables`, or you want a registry of your own, do these steps:

1. Make a Secret with the keys `username` and `password` in the namespace of the agent. The agent pushes with it.
2. Make a Secret of the type `kubernetes.io/dockerconfigjson`, for the nodes to pull with, in the namespace `boxfork`.
3. Install the chart with these values:

   ```sh
   --set snapshots.registry.create=false \
   --set snapshots.registry.pull=registry.example.com/boxfork \
   --set snapshots.registry.loginSecret=<first Secret> \
   --set snapshots.registry.pullSecret=<second Secret>
   ```

The agent pushes to `https://` and the host of `pull`, unless you give `snapshots.registry.endpoint`.
Some nodes delete the layers of an image after they unpack them, as kind does.
The agent then gets the layers of the image of the sandbox again from its registry, without a login. A private image there makes a snapshot fail.
The registry does not free the space of a deleted snapshot by itself. Run the garbage collection of the registry from time to time.

To install without snapshots, give `--set snapshots.enabled=false`. The chart then has no node agent, no registry and no namespace for them.

### Join a control service

The API service can join a control service, `boxfork-control`, as one cluster. Then one address serves the sandboxes of this cluster, of other clusters and of daemons.
The API service opens the connections to the control service. Thus the cluster needs no open port, no Ingress and no change to its network policies.
Give the address, the name and the labels of the cluster in the values `join.*`. Give the join token in a Secret, never as a value:

```sh
kubectl -n boxfork create secret generic bf-join --from-file=token=k8s-eu.token
helm upgrade bf operator/chart -n boxfork --reuse-values \
  --set join.control=https://control.example.com:7443 \
  --set join.clusterName=k8s-eu --set join.labels.cloud=gcp \
  --set join.tokenSecret.name=bf-join
```

The page [clusters.md](clusters.md#join-a-kubernetes-cluster) gives all the steps, also for a certificate authority of your own.
The script [scripts/proof/control-k8s.sh](../scripts/proof/control-k8s.sh) joins two kind clusters to one control service and checks the result.

### Drain a node, and upgrade boxfork

When a node goes out of use, the operator moves each running sandbox on it to a different node.
The node agent saves the files of the sandbox, and the next pod starts from them. The ID of the sandbox does not change.
The processes of the sandbox stop: a move keeps the files only, as a snapshot does.

The sandbox is paused from the save to the end of the move. A command that runs at that time fails, and a new command waits for the move.
A write that the client saw end is not lost.
The process of a command that failed because of a move continues if the move fails. Thus the client must run such a command again only if that is safe.

The operator starts a move when the node is cordoned, or when the cluster autoscaler or Karpenter marks the node to remove it.
The budget of a sandbox stops the cluster autoscaler and Karpenter. They do not mark its node for a scale-down, a consolidation or a drift.
Each sandbox has a PodDisruptionBudget, so an eviction waits until the sandbox moved.
To drain a node, do these steps:

1. Drain the node. The pods of sandboxes use `emptyDir` volumes, and the node agent is a DaemonSet:

   ```sh
   kubectl drain <node> --ignore-daemonsets --delete-emptydir-data --timeout=10m
   ```

2. If the drain does not end, read the move of each sandbox on the node:

   ```sh
   kubectl -n boxfork get sandboxes -o wide
   kubectl -n boxfork get sandbox <name> -o jsonpath='{.status.move}'
   ```

3. If a move has the step `Failed`, read its message. A move fails for one of these reasons:
   - The save fails 3 times, or takes more than `snapshots.saveTimeout`.
   - No node agent runs on the node.
   - The next pod does not run in `snapshots.moveStartTimeout`, 5 minutes by default.

   The sandbox then continues on its node. While the node stays cordoned, the move starts again after 30 seconds, 1 minute and 2 minutes.
4. If the move is still `Failed` after 3 tries, delete the sandbox, or uncordon the node to keep it there.
5. When the work on the node is done, uncordon it:

   ```sh
   kubectl uncordon <node>
   ```

**Caution:** Do not use `kubectl drain --disable-eviction` or `kubectl delete pod` on a sandbox pod. The sandbox loses its files.

A cordon alone also moves the sandboxes of the node.
To turn the moves off, give `--set snapshots.moveOnDrain=false`. The operator then deletes the PodDisruptionBudgets that it made, and ends each move under way.
A drain then evicts the sandbox pods, and the sandboxes lose their files.

During a move, the next pod starts before the operator deletes the old pod. Thus these limits apply:

- A ResourceQuota of the namespace must have space for one more sandbox pod.
- A sandbox with a `ReadWriteOnce` volume cannot move: the next pod on a different node cannot attach the volume. The move fails, and the drain waits.
- A sandbox with a volume on storage that only its node reaches, such as `local-path`, cannot move. The move fails, and the drain waits.

The node agent must run on each node where sandboxes run. It tolerates the taint `nvidia.com/gpu`.
If your nodes have other taints, add them to `snapshots.agent.tolerations`.

**Caution:** Do not turn the snapshots off while a sandbox moves. The node agent then stops, and the sandbox that it holds paused stays paused.
If this occurs, turn the snapshots on again. The node agent resumes the sandbox at its start.

A `helm upgrade` replaces the node agent on one node at a time.
A stopped agent ends the save that it is in, for a maximum of `snapshots.agent.stopGracePeriodSeconds`, 330 seconds by default.
Give it at least the time of your largest save.

The cluster autoscaler adds a GPU node for the pod of a sandbox that waits for a GPU. It does not remove a node with a sandbox, and Karpenter removes one only for a forced disruption.
To remove a GPU node, drain it. [internals/kubernetes.md](internals/kubernetes.md#gpu-node-pools) gives the details.

### What does not work on Kubernetes yet

- Pause and resume. The API gives the error `unsupported`.
- Snapshots on nodes without containerd, for example with CRI-O.
- GPUs through the HTTP API. A `Sandbox` object can ask for GPUs with `gpus: 1`, but nothing ran on a node with a GPU.
  For the same reason, the API service reports no GPUs to a control service.
- More than one replica of the API service.

## Remove it

```sh
sudo sh install.sh --uninstall
```

This command removes the service and the binary.
It keeps these items:

- the sandboxes that run
- the data in `/var/lib/boxfork`
- the settings
- Docker
- gVisor

A machine that the first-boot script installed stays without boxfork at later boots.

## What it assumes about the machine

- **No other person has an account on the machine.** A person who can use Docker on the machine has the same power as root and can read the API key.
  With plain HTTP, there is one more risk.
  A local user can take the port of the API while the daemon does not run.
  Then the next `boxfork` command that runs on the machine sends the API key to that user.
  With HTTPS, that command examines the certificate first.
- **A machine image that you make from the machine is a copy of the machine.** The copy includes the API key.
  Each machine that starts from the image answers to the same API key.
  Before you make an image, do these steps:

  1. Stop the service.
  2. Delete `/var/lib/boxfork/api-key`.

  Then each new machine writes its own API key when the service starts for the first time.

## What cannot host it

A service that rents a container, and not a machine, cannot run boxfork.
Docker and gVisor do not run in such a container.
For boxfork, you need a virtual machine or a physical machine.

The installer also needs Docker as the systemd service `docker.service`.
The packages from Docker set up this service.
If Docker comes from a snap package, or a different engine answers to the `docker` command, the installer tells you and changes nothing.
In that case, install Docker Engine from docker.com first.
