# Host boxfork yourself

This page is for you if you want boxfork on machines that you control, and you did not use boxfork before.
It helps you choose a way to host boxfork, and then it takes you step by step through the way for one Linux machine.
At the end, the daemon runs as a service, and you reach it safely from your own computer.
You also know how to operate the service, how to upgrade it and how to remove it.

This page is the map and the path. It does not repeat the pages that hold the details, and each section links to them.
On one machine, the installation takes about 10 minutes.

## One machine in one block

These four steps take a new Linux machine to a service that you use from your own computer.
[Host it on one machine, step by step](#host-it-on-one-machine-step-by-step) explains each step.

```sh
# 1. On the machine: install Docker if it is missing, gVisor, boxfork and its service.
#    At the end of the output, the line "isolation" must show "gvisor", and the test sandbox must pass.
curl -fsSL https://github.com/mvplab-ai/boxfork/releases/latest/download/install.sh | sudo sh

# 2. On the machine: get the API key. Only root can read the file.
export BOXFORK_API_KEY="$(sudo cat /var/lib/boxfork/api-key)"

# 3. A first sandbox: run Python in it, and then kill it.
id=$(boxfork create --image python:3.12)
boxfork exec $id -- python3 -c 'print(6 * 7)'    # prints 42
boxfork kill $id

# 4. On your own computer: a tunnel to the API, and the Python SDK.
ssh -N -L 7070:127.0.0.1:7070 <user>@<machine> &
export BOXFORK_URL=http://127.0.0.1:7070
export BOXFORK_API_KEY=<the key from step 2>
pip install boxfork
```

## In short

- boxfork is one program, the daemon, on a Linux machine with Docker and gVisor. Your code and your data stay on that machine.
- One command installs it: `curl -fsSL https://github.com/mvplab-ai/boxfork/releases/latest/download/install.sh | sudo sh`.
- The API listens only on the machine itself. Reach it through an SSH tunnel, a private network or HTTPS.
- One API key gives full control of all sandboxes. Keep it secret.
- Run the install command again to upgrade. The sandboxes continue to run.
- A restart of the machine ends the sandboxes. Snapshots and volumes stay.

## What self-hosted means here

There is no hosted boxfork service. You run all of boxfork on your own machines:

- One program, the daemon (`boxfork serve`), owns all sandboxes on one machine. It runs as a systemd service.
- The daemon is the only process that runs all the time. On one machine, there is no database, no Kubernetes and no account.
- The daemon controls Docker on the same machine. Each sandbox is a container that runs under gVisor.
- Your code, your files and your data stay on the machine. The daemon never calls a model.
- There is no licence key and no telemetry. The licence is Apache-2.0.
- One API key, which the daemon makes at its first start, opens the API. The CLI, the SDKs and the MCP server send it.

[architecture.md](architecture.md) gives the full design.

## Choose how to host it

Start with one machine. Add machines only when one machine is not sufficient.
The CLI, the SDKs and the MCP server work in the same way with each way below.

| Way | Use it when | What you need | What you get | Page | What ran |
|---|---|---|---|---|---|
| One Linux machine with the installer | You want the simple start, on a VM or on a server of your own | A Linux machine, x86_64 or arm64, with `sudo` | The daemon as a systemd service, gVisor, and an API on the machine itself | [The path on one machine](#host-it-on-one-machine-step-by-step), [install.md](install.md) | Ubuntu 24.04 on arm64, and one x86_64 VM on Google Cloud |
| A cloud VM on AWS or Google Cloud | You want the machine in your own cloud account | A cloud account | The same service. The guide adds the machine type, the firewall and the credentials of the machine. `cloud-startup.sh` installs boxfork at the first boot. | [aws.md](aws.md), [gcp.md](gcp.md) | Google Cloud: Way 1 with a GPU VM. AWS: not run on a real account. |
| A GPU machine | Sandboxes need NVIDIA GPUs | A machine image with the NVIDIA driver | A whole GPU for each GPU sandbox, with a check | [A GPU machine](#a-gpu-machine), [gcp.md](gcp.md) | One NVIDIA L4 on Google Cloud |
| The daemon as a container | All software on the machine runs in containers | Docker, and gVisor from `install.sh --engine-only` | The daemon from the image `ghcr.io/mvplab-ai/boxfork`. No GPUs, and no block of the metadata service. | [install.md](install.md#as-a-container) | Ubuntu 24.04 on arm64 |
| A few machines with k3s | You have a few Linux machines and no Kubernetes | Three machines with 4 CPUs, 16 GB of memory and 50 GB of disk each | One cluster. A drain moves sandboxes with their files. CPU sandboxes only. | [k3s.md](k3s.md) | Three Google Cloud VMs |
| A Kubernetes cluster with the Helm chart | You run Kubernetes already | gVisor on each node, a network plugin that enforces network policies, and Helm | Each sandbox is a pod. Snapshots go to a registry. No GPUs through the API, and no pause. | [install.md](install.md#on-kubernetes) | kind clusters only |
| Many machines or clusters behind one address | You have more than one daemon or cluster | `boxfork-control` on one machine, with HTTPS | One address and one API key for all of them. A label selects where a sandbox runs. | [clusters.md](clusters.md) | One computer only |
| A container that you rent, with `--isolation process` | A cloud rents you a container and not a machine, for example a GPU container, a pod without privileges or a runner of CI, and you run only your own code | Release 0.4.1 or later, root in the container, Linux on x86_64 or arm64, and a kernel with Landlock and seccomp | Each sandbox is a folder and a Linux user of its own, kept apart by Landlock and a seccomp filter. No image, no limit of memory or CPU, and one network for all sandboxes. | [install.md](install.md#in-a-container-that-you-rent), [security.md](security.md#the-process-isolation-mode) | A container with the default rights of Docker, on one arm64 machine. Release 0.4.0 in a GPU container of Runpod: 232 of 233 checks, and two defects that 0.4.1 corrects ([#156](https://github.com/mvplab-ai/boxfork/issues/156)). The build of 0.4.1 in a Pod with two NVIDIA A40: 251 of 251 checks, and each GPU sandbox used its own GPU. |

### What cannot host it

- **A service that rents a container, and not a machine, for code that you do not trust.** Docker and gVisor do not run in such a container, so the default isolation needs a virtual machine or a physical machine.
  In such a container, start the daemon with `--isolation process`. Run only your own code there: the kernel of the machine is open to each sandbox.
  [In a container that you rent](install.md#in-a-container-that-you-rent) gives the steps.
- **Docker from a snap package, or a different engine that answers to `docker`.** The installer tells you and changes nothing. Install Docker Engine from docker.com first.
- **macOS, for sandboxes that run code that you do not trust.** gVisor does not run on macOS.
  A daemon that you build from the source runs there, but each sandbox is a plain container. Use it for development and for code that you trust.

[install.md](install.md#what-cannot-host-it) gives the details.

## What the machine needs

| Item | What you need | Command to check | Source |
|---|---|---|---|
| System | Linux on a virtual machine or a physical machine. We tested Ubuntu 24.04. On a system without `apt`, the steps of the installer ran only against stand-ins. | | [install.md](install.md#what-we-tested) |
| Chip type | x86_64 or arm64. The installer stops on a different chip type. | `uname -m` | [scripts/install.sh](../scripts/install.sh) |
| Root | `sudo` for the installer. The service runs the daemon as root, which the block of the metadata service needs. | | [reference/configuration.md](reference/configuration.md#systemd-unit) |
| Docker | Docker Engine from docker.com as the systemd service `docker.service`, or no Docker. The installer installs Docker when it is missing. | `docker info` | [install.md](install.md#before-you-start) |
| gVisor | Nothing. The installer installs the newest release of gVisor and registers it with Docker. | After the installation: `runsc --version` | [install.md](install.md#2-install) |
| NVIDIA GPU | The NVIDIA driver, from the machine image. The installer installs the NVIDIA Container Toolkit, and it checks that gVisor supports the version of the driver. | `nvidia-smi` | [install.md](install.md#2-install), [gcp.md](gcp.md#way-1-copy-and-install) |
| Open ports | None by default: the API listens on `127.0.0.1:7070`. SSH for the tunnel. For HTTPS, port 443 for the clients and port 80 for certbot. | After the installation: the line `boxfork is serving` in `journalctl -u boxfork` | [install.md](install.md#serving-the-api-to-other-machines) |
| Access to the internet | The installer downloads the release, Docker, gVisor and the NVIDIA tools. Docker pulls the images of the sandboxes. | | [install.md](install.md#2-install) |

### Size of the machine

The documentation gives no table of sizes for one machine. These items use the memory, the CPUs and the disk:

- **Each sandbox.** A sandbox gets a limit of 2 CPU cores and 1024 MiB of memory by default, and 8192 MiB with a GPU. A client can ask for more.
  [reference/configuration.md](reference/configuration.md#values-without-a-flag) gives the defaults.
- **Each waiting sandbox of a pool.** One waiting `ubuntu:24.04` sandbox used about 27 MB of the memory of the test machine.
  The daemon keeps a maximum of 64 waiting sandboxes by default. See [performance.md](performance.md#memory).
- **Images, snapshots and volumes.** They are in the storage of Docker. A snapshot is an image.
  A volume has no size limit, and the daemon sets no disk limit for a sandbox.
  `docker volume inspect boxfork-vol-<name>` shows where Docker keeps a volume.
- **Examples from the guides.** The AWS guide starts with a disk of 100 GB. The Google Cloud guide uses 100 GB for a CPU VM and 200 GB for a GPU VM.
  The k3s guide uses 4 CPUs, 16 GB of memory and 50 GB of disk for each machine.

How many sandboxes one machine holds is not measured yet ([#58](https://github.com/mvplab-ai/boxfork/issues/58)).

## Which machine needs what

The daemon needs a Linux machine. Your own computer needs only a client.
A release has the program `boxfork` for Linux only, on x86_64 and arm64. No release has it for macOS.

| Part | On the Linux host | On your own computer |
|---|---|---|
| The daemon, `boxfork serve` | Necessary. The installer puts it in `/usr/local/bin/boxfork`, with Docker and gVisor. | Not necessary. On macOS, a daemon from the source runs each sandbox as a plain container, for development only. |
| The CLI, `boxfork` | The same program as the daemon. The installer puts it on the `PATH`. | On Linux, the program in the archive of a release. On macOS, build it from the source with `make build`, which needs Go 1.26 or later. |
| The MCP server, `boxfork mcp` | A command of the same program. | The same as the CLI. |
| The Python SDK | `pip install boxfork`, with Python 3.9 or later. | The same. |
| The TypeScript SDK | The source in [sdk/typescript](../sdk/typescript), for Node 20 or later or Bun. A release does not publish it to a package registry. | The same. |
| The way to the API | Nothing more. The clients use `http://127.0.0.1:7070`. | An SSH tunnel, a private network or HTTPS. |

Each client takes the API key from `BOXFORK_API_KEY`. The documentation does not cover Windows.

## What runs on your machine

This section tells you what the installer and the daemon put on the machine, so that you know it before you install.

### The path of one request

```text
client (CLI, SDK, MCP server) -> HTTP API of the daemon -> manager -> Docker with gVisor -> helper in the sandbox
```

A client sends each request with the API key to the daemon.
The manager in the daemon keeps the records and asks Docker for each container.
The daemon reaches the helper in a sandbox only through the exec of Docker, and never over the network.
[The processes](architecture.md#the-processes) and [What talks to what](architecture.md#what-talks-to-what) give each part.

### The parts and where they are

| Part | What it does | Where it is | Command to see it |
|---|---|---|---|
| The program `boxfork` | The daemon (`boxfork serve`), the CLI and the MCP server. It also contains the helper for x86_64 and arm64. | `/usr/local/bin/boxfork` | `boxfork version` |
| The service | Starts the daemon at boot, after Docker and the network, and again 2 seconds after an error | `/etc/systemd/system/boxfork.service` | `systemctl status boxfork` |
| The settings | The five settings of the service | `/etc/boxfork/boxfork.env` | `sudo systemctl restart boxfork` applies a change |
| The data directory | The API key and the state file, mode `0700` | `/var/lib/boxfork` | `sudo cat /var/lib/boxfork/api-key` |
| Docker with gVisor | Runs one container for each sandbox under the runtime `runsc`, and keeps the images, the snapshots and the volumes | The storage of Docker | `docker ps -a --filter label=boxfork.managed=true` |
| The helper | Runs the commands and moves the files in a sandbox | `/.boxfork/guest` in each sandbox | |
| The log | The lines of the daemon | The journal of systemd | `journalctl -u boxfork` |

### What changes on the machine

| Change | Made by | Command to see it |
|---|---|---|
| Docker Engine, with the script from get.docker.com, when Docker is missing | The installer | `docker info` |
| The package `runsc` of gVisor, and its package repository in `/etc/apt/sources.list.d/gvisor.list` on a system with `apt` | The installer | `runsc --version` |
| The runtime `runsc` in the settings of Docker, with `--overlay2=none`, and also `--nvproxy=true` on a GPU machine | The installer, with `runsc install` | `docker info \| grep runsc` |
| A reload of Docker, so that Docker reads the new runtime. The installer restarts Docker only when no container runs. | The installer | |
| The NVIDIA Container Toolkit and its package repository, on a GPU machine only. Docker gets the NVIDIA runtime. | The installer, with `nvidia-ctk runtime configure` | `docker info` |
| The program, the service and the settings file | The installer | `systemctl status boxfork` |
| The data directory, with the API key | The daemon, at its first start | `sudo cat /var/lib/boxfork/api-key` |
| The Docker network `boxfork`. A sandbox on it cannot reach a different sandbox. | The daemon | `docker network inspect boxfork` |
| The firewall chain `BOXFORK-METADATA`, which the chain `DOCKER-USER` of Docker goes to. It keeps sandboxes from the metadata service of the cloud. The daemon sets it again each 30 seconds. | The daemon | `sudo iptables -S BOXFORK-METADATA` |
| The containers `boxfork-<sandbox ID>`, the images `boxfork-snapshot:<ID>` and the volumes `boxfork-vol-<name>` | The daemon | `docker images boxfork-snapshot`, `docker volume ls --filter label=boxfork.managed=true` |

The functions `install_docker`, `install_gvisor`, `reload_docker`, `install_nvidia_toolkit` and `install_service` in [scripts/install.sh](../scripts/install.sh) make the changes of the installer.
[What the engine holds](architecture.md#what-the-engine-holds) and [The cloud's metadata service](install.md#the-clouds-metadata-service) give the objects of the daemon.

## Host it on one machine, step by step

These steps take a new Linux machine to a service that you reach from your own computer.
The steps have the numbers of [One machine in one block](#one-machine-in-one-block).
Do steps 1 to 3 on the machine, and step 4 on your own computer. Step 5 is for other clients.

### 1. Install boxfork, and read the result

Run this command on the machine:

```sh
curl -fsSL https://github.com/mvplab-ai/boxfork/releases/latest/download/install.sh | sudo sh
```

The installer installs Docker if it is missing, gVisor, the binary and a systemd service.
On a GPU machine, it also installs the NVIDIA Container Toolkit.
Then it starts a test sandbox, runs a command in it and removes it.
[2. Install](install.md#2-install) gives each step of the installer.

- The command runs the installer before you can read it.
  To read and verify the files first, do the steps of [Verify a release](install.md#verify-a-release). The last step installs from the files that you verified.
- To install a specific release, replace `latest/download` with `download/<tag>`, for example `download/v0.1.0`.
- To give options to the installer, put them after `sh -s --`, for example `| sudo sh -s -- --isolation gvisor`.
- With `--isolation gvisor`, the daemon does not start without gVisor. Use it on a machine that runs code that you do not trust.

The last two parts of the output of the installer are `Test sandbox` and `Done`. Read these items in them:

- In `Test sandbox`, the line `A sandbox was created, ran a command and was removed.` This line tells you that the test sandbox passed.
- In `Done`, the lines of `boxfork info`. The line `isolation` must show `gvisor`.
  On a cloud machine, the line `sandboxes kept from the cloud metadata service` must show `yes`.
- In `Done`, the address of the API, the path of the API key, the settings file and the command for the log.
- At the end, the list `Warnings from this run:`, when the run had warnings. Each warning tells you what is missing or not safe.

If the service does not answer, the installer gives a warning and still ends with success.
Then read the log with `journalctl -u boxfork`, and see [troubleshooting.md](troubleshooting.md#the-daemon-does-not-start).
The functions `self_test` and `summary` in [scripts/install.sh](../scripts/install.sh) print the two parts.

### 2. Get the API key

At its first start, the daemon wrote the API key to `/var/lib/boxfork/api-key`. Only root can read the file.
Give the key to your terminal on the machine:

```sh
export BOXFORK_API_KEY="$(sudo cat /var/lib/boxfork/api-key)"
```

The key gives full control of all sandboxes, so keep it secret.
The page [reference/configuration.md](reference/configuration.md#api-key) tells you how the daemon makes the key and how to make a new one.

### 3. Create the first sandbox on the machine

```sh
boxfork info
id=$(boxfork create --image python:3.12)
boxfork exec $id -- python3 -c 'print(6 * 7)'
boxfork kill $id
```

The `exec` command prints `42`.
The first create of an image pulls the image, so it takes more time than the next creates.

### 4. Use the API from your own computer

The API listens only on the machine. An SSH tunnel brings the port of the API to your own computer, and SSH encrypts the traffic.
Run these commands on your own computer:

```sh
ssh -N -L 7070:127.0.0.1:7070 <user>@<machine> &
export BOXFORK_URL=http://127.0.0.1:7070
export BOXFORK_API_KEY=<the key>
```

The machine needs no open port other than SSH.

Then install a client on your own computer. Each client reads `BOXFORK_URL` and `BOXFORK_API_KEY`.
[Which machine needs what](#which-machine-needs-what) tells you how to get each client. On macOS, the CLI and `boxfork mcp` need a build from the source with Go.
In Claude Code, add the MCP server with `claude mcp add boxfork -- boxfork mcp`.

Then run a first command from your own computer:

```sh
boxfork info
```

```python
from boxfork import Sandbox

with Sandbox.create("python:3.12") as sbx:
    print(sbx.run("python3 -c 'print(6 * 7)'").stdout)
```

### 5. Choose how other clients reach the API

The tunnel of step 4 is the safe default. Other machines and programs can reach the API in two more ways:

| Way | Use it when | What to do |
|---|---|---|
| SSH tunnel | A few computers have SSH access to the machine. | Step 5. |
| A private network | The clients are in a network that you trust, for example the same VPC. | Install with `--listen <private address>:7070`, and open that port in the firewall only to those clients. |
| HTTPS | The clients are outside a private network. | Give the daemon a certificate, as the commands below show. |

**Caution:** Use a private network only where you trust the network between the machines. It is plain HTTP, so the API key goes through the network without encryption.

For HTTPS, you need a domain name that points to the machine, and [certbot](https://certbot.eff.org) on the machine (`sudo apt-get install certbot` on Ubuntu).
These commands get a certificate and set HTTPS to on. They also upgrade boxfork to the latest release:

```sh
sudo certbot certonly --standalone -d box.example.com \
  --deploy-hook "systemctl restart boxfork || true"
curl -fsSL https://github.com/mvplab-ai/boxfork/releases/latest/download/install.sh | sudo sh -s -- \
  --listen 0.0.0.0:443 \
  --tls-cert /etc/letsencrypt/live/box.example.com/fullchain.pem \
  --tls-key /etc/letsencrypt/live/box.example.com/privkey.pem
```

Then set `BOXFORK_URL=https://box.example.com` on each client.

- Port 80 must be open to the internet when certbot gets the certificate and at each renewal. Port 443 must be open to each client.
- The hook restarts the daemon after each renewal, because the daemon reads the certificate only at its start. The sandboxes continue to run.
- With a certificate of your own that no authority signed, give the certificate file to each client in `BOXFORK_PIN_CERT`. See [reference/cli.md](reference/cli.md#environment-variables).

**Caution:** Also with HTTPS, open the port only to the addresses that need it. One API key gives full control of all sandboxes.

[Over HTTPS](install.md#over-https) gives the details, also for a machine that the first-boot script installed.

## Operate the service

### The service and its log

The installer makes the systemd service `boxfork`. systemd starts it at boot, after Docker and the network.
If the daemon stops with an error, systemd starts it again after 2 seconds.

| Task | Command |
|---|---|
| See the state of the service | `systemctl status boxfork` |
| Read the log | `journalctl -u boxfork` |
| Restart the daemon | `sudo systemctl restart boxfork` |

Each line of the log has a level: `level=INFO`, `level=WARN` or `level=ERROR`.
At each start, the daemon writes the line `boxfork is serving`, with the address, the isolation, the GPUs, the number of sandboxes and the data directory.
The daemon writes text lines only, and no flag changes the format.
See [troubleshooting.md](troubleshooting.md#where-to-find-the-log-and-the-data).

### Change a setting

The daemon has no configuration file of its own: all its settings are flags of `boxfork serve`.
The service reads them from `/etc/boxfork/boxfork.env`:

| Setting | Installer option | Default |
|---|---|---|
| `BOXFORK_LISTEN` | `--listen` | `127.0.0.1:7070` |
| `BOXFORK_ISOLATION` | `--isolation` | `auto` |
| `BOXFORK_TLS_CERT` | `--tls-cert` | empty: plain HTTP |
| `BOXFORK_TLS_KEY` | `--tls-key` | empty: plain HTTP |
| `BOXFORK_EXTRA_ARGS` | `--extra-args` | empty |

To change a setting, use one of these two ways:

- Edit the file, and then run `sudo systemctl restart boxfork`.
- Run the install command again, with the new option after `sh -s --`. The command also upgrades boxfork to the latest release.
  The installer keeps each setting that you do not give again. `--extra-args` replaces all the extra flags that you gave before.

Put all other flags of `boxfork serve` in `BOXFORK_EXTRA_ARGS`, as on a command line. This line of the file is an example:

```sh
BOXFORK_EXTRA_ARGS=--max-sandboxes 50 --gpu-idle-suspend 15m
```

The sandboxes continue to run while the service restarts.
[Environment file](reference/configuration.md#environment-file) gives the rules of the file.

### Settings for hosting

Each setting has a default that works on a new machine. Change a setting only when you need a different behavior.
Without limits, each holder of the API key can use all of the machine.
This table has the flags of `boxfork serve` that matter most for a host.
The first four rows are options of the installer. Give each other flag in `--extra-args`, or in `BOXFORK_EXTRA_ARGS`.

| Setting | Default | What it does |
|---|---|---|
| `--listen <host:port>` | `127.0.0.1:7070` | The address of the API. The default address is open only to the machine itself. |
| `--isolation <mode>` | `auto` | With `gvisor`, the daemon does not start without gVisor. With `auto`, it uses plain containers and writes a warning where gVisor does not work. `container` is for code that you trust only. `process` is for a container that you rent, for your own code only, and `auto` never selects it. |
| `--pass-env <name>` | none | With `--isolation process`: a variable of the environment of the daemon that each sandbox gets as well, beside `PATH`, `LD_LIBRARY_PATH` and the `NVIDIA_*` and `CUDA_*` variables. You can give it more than one time. |
| `--tls-cert <file>`, `--tls-key <file>` | none: plain HTTP | The certificate with its chain and its private key, in PEM format, to serve the API over HTTPS. |
| `--extra-args "<flags>"` | empty | The other flags of `boxfork serve`, as on a command line. A new value replaces the old one. |
| `--max-sandboxes <n>` | `0`: no limit | The maximum number of sandboxes at one time. Paused and suspended sandboxes count. |
| `--max-snapshots <n>` | `0`: no limit | The maximum number of snapshots at one time. |
| `--max-volumes <n>` | `0`: no limit | The maximum number of volumes at one time. |
| `--max-pooled <n>` | `64` | The maximum number of waiting sandboxes in all pools together. `0` keeps none. |
| `--default-timeout <duration>` | `5m` | The life of a sandbox that sets none. |
| `--max-timeout <duration>` | `0`: no limit | The longest life that a sandbox can ask for. With this flag, the daemon refuses a sandbox without a timeout. |
| `--default-image <image>` | `ubuntu:24.04` | The image of a sandbox that names none. |
| `--gpu-idle-suspend <duration>` | `0`: never | Suspend a GPU sandbox after this idle time, so that its GPU is free for other sandboxes. A value other than `0` must be `10s` or more. |
| `--gpu-check <mode>` | `auto` | Ask each new GPU sandbox which GPUs it sees. With `require`, the daemon also removes a sandbox that cannot look. With `off`, it asks nothing. |
| `--volume name:/path[:ro]` | none | Mount a volume in each new sandbox, for example `models:/models:ro` for model weights. You can give it more than one time. |
| `--block-metadata <mode>` | `auto` | Keep sandboxes from the metadata service of the cloud. With `require`, the daemon does not start without that block. `off` removes the block. |
| `--dns <ip>` | the name servers of Docker | A name server for the sandboxes. You can give it more than one time. |

For example, to limit the sandboxes and to free idle GPUs, run the install command with these options:

```sh
curl -fsSL https://github.com/mvplab-ai/boxfork/releases/latest/download/install.sh | sudo sh -s -- \
  --extra-args "--max-sandboxes 50 --gpu-idle-suspend 15m"
```

No flag limits the CPU cores or the memory that one sandbox asks for.
No flag limits the disk of a sandbox or the size of a volume.

The complete list stays in the reference, which follows the code: [Flags of `boxfork serve`](reference/configuration.md#flags-of-boxfork-serve).
It also has the flags that a host changes seldom: `--data-dir`, `--docker-host`, `--connection-idle`, `--gpu-driver`, `--gpu-busy-mb` and the flags to join a control service.
`boxfork serve --help` prints the same list.

### Where the data is

| Data | Where | Restart of the daemon, or an upgrade | Restart of the machine or of Docker | Command to see it |
|---|---|---|---|---|
| The API key | `/var/lib/boxfork/api-key`, mode `0600` | Kept | Kept | `sudo cat /var/lib/boxfork/api-key` |
| The state file: the records of the sandboxes, the snapshots and the pools | `/var/lib/boxfork/state.json` | Kept | Kept | Do not edit it. The commands below show its records. |
| The settings | `/etc/boxfork/boxfork.env` | Kept | Kept | |
| Sandboxes, with their files and processes | Containers in Docker, with the name `boxfork-<sandbox ID>` | Kept. They continue to run. | Lost. Each sandbox ends. | `boxfork ls` |
| Snapshots | Images in Docker, with the name `boxfork-snapshot:<ID without snap_>` | Kept | Kept | `boxfork snapshots`, `docker images boxfork-snapshot` |
| Volumes | Volumes in Docker, with the name `boxfork-vol-<name>` | Kept | Kept | `boxfork volumes`, `docker volume inspect boxfork-vol-<name>` |
| Pools | Records in the state file | Kept | The record stays, and the daemon fills the pool again. | `boxfork pools` |

[What a restart keeps](reference/configuration.md#what-a-restart-keeps) and [What the daemon does at its start](architecture.md#what-the-daemon-does-at-its-start) give the rules.

**Caution:** Do not delete or edit the state file. Without its records, the daemon removes all sandbox containers at its next start.

> **Caution:** Before you move, rebuild or replace a machine, keep the items in the table below. Without them, the new machine loses what the table says.
> No command of boxfork backs up a machine or moves it, and nobody tested a move.
> A sandbox that runs cannot move. Copy its files out with `boxfork cp <sandbox>:<path> <local path>`, or make a snapshot first.

| Item | Where it is | What is lost without it |
|---|---|---|
| The API key | `/var/lib/boxfork/api-key` | The key. The daemon makes a new key at its first start, and each client must get the new key. |
| The state file | `/var/lib/boxfork/state.json` | The records of the snapshots and the pools. The images of the snapshots stay in Docker, but the daemon does not know them. |
| The settings | `/etc/boxfork/boxfork.env` | The settings. A new installation writes the defaults: the API on `127.0.0.1:7070`, the isolation `auto`, no HTTPS and no extra flags. |
| The images of the snapshots | `docker images boxfork-snapshot` | The snapshots. At its start, the daemon drops each snapshot record whose image is gone, and each pool of such a snapshot. |
| The volumes | `docker volume ls --filter label=boxfork.managed=true` | The data on the volumes. A suspended sandbox that mounts a lost volume cannot wake, and its calls fail with `sandbox_stuck`. |

The sources are [State file](reference/configuration.md#state-file), [API key](reference/configuration.md#api-key) and [What the daemon does at its start](architecture.md#what-the-daemon-does-at-its-start).
The tools of Docker can save images and volumes, but this page does not describe a move with them, because nobody tested one.

### Restarts and upgrades

| Event | What happens to the sandboxes |
|---|---|
| The daemon restarts, stops with an error or gets an upgrade | They continue to run, and the daemon finds them again at its start. A command that a client ran through the API at that time ends. |
| Docker restarts, or the machine restarts | Each sandbox ends. Snapshots, volumes, the API key and the settings stay. |
| The timeout of a sandbox passes | The sandbox ends. The default timeout is 5 minutes. |
| A sandbox uses all its memory | The sandbox ends. |

Before a planned restart of the machine, take a snapshot of each sandbox whose files you need.
A new sandbox can then start from the snapshot: `boxfork snapshot <sandbox>`, and later `boxfork create --snapshot <snapshot>`.
[What ends a sandbox](guide.md#what-ends-a-sandbox) gives each event.

### Upgrade

Run the install command again on the machine:

```sh
curl -fsSL https://github.com/mvplab-ai/boxfork/releases/latest/download/install.sh | sudo sh
```

- The installer upgrades boxfork in place. The sandboxes continue to run, and the service keeps its settings.
- For a specific release, use `download/<tag>` in place of `latest/download`.
- After the upgrade, the line `daemon` of `boxfork info` shows the new version.
- The daemon replaces the waiting sandboxes of the pools, because the build changed.
- The installer does not update gVisor. See [Keep gVisor current](security.md#keep-gvisor-current).

[GitHub Releases](https://github.com/mvplab-ai/boxfork/releases) lists each release.

### See that it is healthy

`GET /v1/health` needs no API key, so a check on the machine can call it:

```sh
curl http://127.0.0.1:7070/v1/health
```

The answer of a daemon that works is `{"status":"ok"}`.
`boxfork info`, or `GET /v1/info` with the key, gives more. These are the values of a healthy machine:

| Line of `boxfork info` | Healthy value |
|---|---|
| `isolation` | `gvisor` |
| `sandboxes kept apart on the network` | `yes`, on Docker |
| `sandboxes kept from the cloud metadata service` | `yes`, on a cloud machine |
| `snapshot and fork` | `yes` |
| `GPUs` | The number of GPUs of the machine |

Also use these commands:

- `boxfork ls` lists the sandboxes, and its column `EXPIRES` shows the time that is left.
- `boxfork pools` shows if each pool is full. Its last column gives the cause of a problem.
- `boxfork gpus` shows which sandbox holds each GPU.
- `journalctl -u boxfork` shows the lines with `level=WARN` and `level=ERROR`.

If a value is not healthy, [troubleshooting.md](troubleshooting.md) gives the cause and the correction for each symptom.
The daemon has no route for metrics and no dashboard.
[reference/http-api.md](reference/http-api.md#info) gives the two routes, and [reference/cli.md](reference/cli.md#boxfork-info) gives each line of `boxfork info`.

### Pools and volumes

- **Pools.** A pool keeps sandboxes started, so a create from a pool took 1.5 ms and not 139 ms.
  Each waiting sandbox uses memory, and `--max-pooled` limits them.
  `boxfork pool --image python:3.12 --size 8` makes a pool, and `boxfork pools` shows if it is full.
  See [Sandboxes kept ready](guide.md#sandboxes-kept-ready).
- **Volumes.** A volume keeps data after a sandbox goes.
  `--volume models:/models:ro` gives each sandbox one shared, read-only directory, for example for model weights.
  `boxfork volumes` lists the volumes. See [Volumes](guide.md#volumes) and [One shared directory for all sandboxes](install.md#one-shared-directory-for-all-sandboxes).

A volume has no size limit. `docker volume inspect boxfork-vol-<name>` shows where Docker keeps it, so you know which disk to examine.

### A GPU machine

- Start from a machine image that includes the NVIDIA driver. The installer does not install the driver.
  Before you install boxfork, make sure that `nvidia-smi` answers on the machine.
- The installer installs the NVIDIA Container Toolkit. It gives a warning if gVisor does not support the version of the driver.
- `boxfork info` must count the GPUs of the machine. If it shows 0, read the warnings at the end of the output of the installer.
- `boxfork gpus` shows which sandbox holds each GPU.
  To test a GPU sandbox, run `id=$(boxfork create --gpu 1)`, then `boxfork exec $id nvidia-smi`, then `boxfork kill $id`.
- A GPU sandbox gets whole GPUs. A machine with four GPUs runs four GPU sandboxes at the same time.
- `--gpu-idle-suspend 15m` frees the GPU of an idle sandbox for other sandboxes. It does not decrease the bill of a cloud machine.
- The daemon reads the GPUs one time, at its start. After a change of the hardware, run `sudo systemctl restart boxfork`.
- The container image of the daemon gives no GPUs, so use the installer on a GPU machine.
- The daemon does not clear the memory of a GPU between two sandboxes ([#121](https://github.com/mvplab-ai/boxfork/issues/121)).

The GPU path ran on one NVIDIA L4 on Google Cloud ([gcp.md](gcp.md#what-ran-on-a-real-project)).
With a container, machines with more than one GPU and other GPU types are not proven.
The process isolation mode ran on two NVIDIA A40 in a rented container.
[GPUs](guide.md#gpus) in the guide tells you how a client uses a GPU.

## Keep it safe

Read [security.md](security.md) before you run code from an unknown source.
These items come from that page and from [install.md](install.md). Each item gives the command that does the check or the change.

- **The API key is full control.** One key opens each operation on each sandbox, snapshot, volume and pool. It has no users, no scopes and no expiry.
  Give it only to clients that you trust.
  To make a new key, stop the service, delete the key file, and start the service. Then give the new key to each client:

  ```sh
  sudo systemctl stop boxfork
  sudo rm /var/lib/boxfork/api-key
  sudo systemctl start boxfork
  sudo cat /var/lib/boxfork/api-key
  ```

  The sandboxes continue to run while the service is stopped. See [The API key](security.md#the-api-key) and [API key](reference/configuration.md#api-key).
- **Keep the API on the machine, or behind HTTPS and a firewall.** The default address is `127.0.0.1:7070`.
  On a network address, plain HTTP sends the key without encryption, and the daemon only writes a warning.
  At each start, the daemon writes its address in the line `boxfork is serving`, which `journalctl -u boxfork` shows.
  See [Serving the API to other machines](install.md#serving-the-api-to-other-machines).
- **Give no other person an account on the machine.** A person who can use Docker has the same power as root and can read the API key.
  See [What it assumes about the machine](install.md#what-it-assumes-about-the-machine).
- **Keep the credentials of the cloud from the sandboxes.** Give the machine no role or service account that it does not need.
  Run `boxfork info`, and make sure that the line `sandboxes kept from the cloud metadata service` shows `yes`.
  `sudo iptables -S BOXFORK-METADATA` shows the rules. With `--block-metadata require`, the daemon does not start without them.
  See [The cloud's metadata service](install.md#the-clouds-metadata-service), and the guides for [AWS](aws.md) and [Google Cloud](gcp.md).
- **Keep gVisor current.** The installer does not update gVisor, and the daemon does not warn about an old version.
  `runsc --version` shows the version. On a system with `apt`, update it with these commands:

  ```sh
  sudo apt-get update
  sudo apt-get install --only-upgrade runsc
  ```

  Then replace the sandboxes that run and the waiting sandboxes of the pools: kill the sandboxes, and delete and make the pools again.
  See [Keep gVisor current](security.md#keep-gvisor-current).
- **Know what a plain container means.** Without gVisor, a sandbox uses the kernel of the machine, and a defect in that kernel is a way out.
  Run `boxfork info`, and make sure that the line `isolation` shows `gvisor`.
  With `--isolation auto`, the daemon only writes a warning. Use `--isolation gvisor` for code that you do not trust.
  See [The isolation](security.md#the-isolation).
- **Make a machine image only after you delete the key.** An image of the machine contains the API key.
  Before you make the image, run `sudo systemctl stop boxfork` and `sudo rm /var/lib/boxfork/api-key`.
  Each new machine then writes its own key. See [What it assumes about the machine](install.md#what-it-assumes-about-the-machine).
- **Run one daemon for each Docker.** A second daemon removes the sandboxes of the first one at its start.
  `docker ps -a --filter label=boxfork.managed=true` shows each container that a daemon made.
- **Keep the other services of the machine on `127.0.0.1`.** A sandbox with a network can reach a service that listens on a different address of the machine.
  See [What a sandbox can reach](guide.md#what-a-sandbox-can-reach).
- **Know what `--isolation process` means.** A sandbox is then a folder and a Linux user, and not a container. The kernel of the machine is open to it.
  Run only your own code in that mode. One sandbox can take the memory of all the others, and all sandboxes share one network.
- **Name no variable with a secret in `--pass-env`.** Each sandbox of the process mode gets each variable that it names.
  See [The process isolation mode](security.md#the-process-isolation-mode).

[What is not protected](security.md#what-is-not-protected) lists each gap.

## Remove it

The removal keeps the sandboxes that run. Thus, first delete the objects that you do not need, in this sequence:

```sh
boxfork pools
boxfork rmpool <pool>...
boxfork ls
boxfork kill <sandbox>...
boxfork snapshots
boxfork rmsnapshot <snapshot>...
boxfork volumes
boxfork rmvolume <volume>...
```

The daemon refuses to delete a snapshot that a pool or a sandbox uses, and a volume that a sandbox mounts.

Then remove the service and the binary:

```sh
curl -fsSL https://github.com/mvplab-ai/boxfork/releases/latest/download/install.sh | sudo sh -s -- --uninstall
```

With an installer file on the machine, `sudo sh install.sh --uninstall` does the same.
These items stay after the removal:

- the sandboxes that run
- the data in `/var/lib/boxfork`: the API key and the state file
- the settings in `/etc/boxfork`
- Docker
- gVisor

A machine that the first-boot script installed stays without boxfork at later boots.
See [Remove it](install.md#remove-it).

## What is not there yet

These items are not built. Each item with a number has an issue, and [ROADMAP.md](../ROADMAP.md) gives its state.

- **One API key, and no users.** All clients share the key, and each client sees all sandboxes.
  More than one key is a part of the plan for a hosted service ([#39](https://github.com/mvplab-ai/boxfork/issues/39)).
  A change of the key without a stop of the daemon is [#116](https://github.com/mvplab-ai/boxfork/issues/116).
- **No limit on the disk of a sandbox** ([#114](https://github.com/mvplab-ai/boxfork/issues/114)), and no size limit for a volume ([#34](https://github.com/mvplab-ai/boxfork/issues/34)).
- **No limit on the CPU cores or the memory that one sandbox asks for.** The roadmap has no item for it.
- **No record of why a sandbox ended** ([#130](https://github.com/mvplab-ai/boxfork/issues/130)). The reason is only in the log of the daemon.
- **No allowlist for the network of a sandbox** ([#106](https://github.com/mvplab-ai/boxfork/issues/106)). A sandbox with a network can reach each address on the internet.
- **No audit log** ([#107](https://github.com/mvplab-ai/boxfork/issues/107)). The log has one line for a create and one for a removal.
- **A container that you rent hosts only code that you trust.** `--isolation process` runs there ([#79](https://github.com/mvplab-ai/boxfork/issues/79)), but a sandbox of that mode uses the kernel of the machine, and nothing limits its memory or its CPU.
- **No refusal of a second daemon on the same Docker** ([#32](https://github.com/mvplab-ai/boxfork/issues/32)).
- **Sandboxes can reach the services of the machine** ([#33](https://github.com/mvplab-ai/boxfork/issues/33)).
- **No certificate that the daemon gets by itself** ([#63](https://github.com/mvplab-ai/boxfork/issues/63)). Use certbot as step 5 shows.
- **No check of the version of gVisor** ([#113](https://github.com/mvplab-ai/boxfork/issues/113)).
- **The daemon runs as root** ([#117](https://github.com/mvplab-ai/boxfork/issues/117) is the item for the least rights).
- **No dashboard** ([#21](https://github.com/mvplab-ai/boxfork/issues/21)), and no route for metrics. The roadmap has no item for the route for metrics.
- **No command to back up a machine or to move it to a different machine.** The roadmap has no item for it.
- **No package of the TypeScript SDK in a registry.** The roadmap has no item for it.
- **No machine images and no Terraform templates for the clouds** ([#69](https://github.com/mvplab-ai/boxfork/issues/69), [#25](https://github.com/mvplab-ai/boxfork/issues/25)).
- **No hosted version.** It comes after the self-hosted version is proven ([#39](https://github.com/mvplab-ai/boxfork/issues/39)).

## Where to go next

- [tutorial.md](tutorial.md): the first sandbox, snapshot and fork, Python, and a sandbox for an LLM, step by step.
- [guide.md](guide.md): pools, volumes, GPUs, agents and the network of a sandbox.
- [install.md](install.md): each step of the installer, the container image and Kubernetes.
- [reference/configuration.md](reference/configuration.md): each flag of `boxfork serve` and each file of the service.
- [reference/cli.md](reference/cli.md), [reference/python-sdk.md](reference/python-sdk.md) and [reference/http-api.md](reference/http-api.md): each command, call and route.
- [security.md](security.md): what boxfork protects and what it does not protect.
- [troubleshooting.md](troubleshooting.md): problems and their solutions.
- [clusters.md](clusters.md): many daemons and clusters behind one address.

## Not proven

- Nobody ran this page from the start to the end as one procedure. Each step comes from a page that says what ran.
- This page uses the install command with the options for HTTPS, with `--extra-args` and with `--uninstall`. Nobody ran these three combinations.
- The commands that stop the service and delete the key file come from the steps in [reference/configuration.md](reference/configuration.md#api-key). Nobody ran them for this page.
- The installer ran on Ubuntu 24.04 on arm64, and on one x86_64 VM with an NVIDIA L4 on Google Cloud.
  The upgrade, HTTPS, the first-boot script and the container image ran on arm64 only. See [What we tested](install.md#what-we-tested).
- Nobody ran the AWS guide on a real account.
- Nobody tested a move of a machine, with its snapshots and volumes, to a different machine.
- `--isolation process` ran in a container with the default rights of Docker, on one arm64 machine with kernel 7.1.8.
- On 11 December 2026, release 0.4.0 ran in a GPU container that Runpod rents, on x86_64 with kernel 6.8 and Landlock ABI 4 ([#156](https://github.com/mvplab-ai/boxfork/issues/156)).
  Its proof passed 232 of 233 checks.
  The run found two defects. A sandbox did not get the use of its GPU, and the first sandbox got the user of the account `ubuntu` of the image.
  Release 0.4.1 corrects both.
- The build of 0.4.1 ran its proof in a Pod of Runpod with two NVIDIA A40: 251 checks passed and none failed.
  A GPU sandbox used its own GPU and was refused the other, and the sandboxes ran as users from 40000 up.
- Nobody ran `--isolation process` in a pod of Kubernetes without privileges or on a runner of a build service.
  Nobody ran it on a kernel with a Landlock ABI below 4, or on arm64 with a GPU.
  The provider of OpenEnv and MIG did not run in a rented container.
