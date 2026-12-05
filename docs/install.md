# Install agentbox on a Linux machine

agentbox runs on one Linux machine (x86_64 or arm64) with Docker. The
installer sets up everything else: gVisor, the NVIDIA Container Toolkit on a
GPU machine, the `agentbox` binary, and a service that starts on boot.

**What has been tried.** The installer, an upgrade, the first-boot script,
HTTPS and the container image have been run on a fresh Ubuntu 24.04 system
(arm64) with Docker 29 and gVisor. Nothing here has run on a machine with an
NVIDIA GPU, on x86_64, or on a real cloud account yet, and on a system
without `apt` (Fedora, RHEL and their relatives) the installer's steps have
only met stand-ins. The cloud guides ([AWS](aws.md), [Google Cloud](gcp.md))
are written from the providers' documentation and say so.

## 1. Get a release

There is no published release yet, so build one. On a computer with Go 1.26
or later:

```sh
make dist VERSION=0.1.0
```

`dist/` then holds everything a machine needs:

| File | What it is |
|---|---|
| `agentbox-linux-amd64.tar.gz`, `agentbox-linux-arm64.tar.gz` | the daemon, for each chip type |
| `install.sh` | the installer |
| `cloud-startup.sh` | a script for a cloud's "run at first boot" field, with this release's checksums written into it |
| `*.sha256` | the checksum of the installer and of each archive |

When the release will be served from an address (for the first-boot script),
give it and it is written into that script too:
`make dist VERSION=0.1.0 RELEASE=https://example.com/agentbox/0.1.0`.

## 2. Install

Copy the archive for the machine's chip type and the installer to it, then:

```sh
sudo sh install.sh --from ./agentbox-linux-amd64.tar.gz
```

The installer:

1. installs Docker with Docker's own script if it is missing;
2. on a machine with an NVIDIA GPU and driver, installs the NVIDIA Container
   Toolkit and tells Docker about it;
3. installs gVisor, registers it with Docker, and checks that the GPU driver
   is a version gVisor supports;
4. installs the binary and a systemd service;
5. starts a test sandbox, runs a command in it and removes it.

It ends by printing what the daemon found (isolation, GPUs, whether snapshots
work) and any warning from the run. Run `sh install.sh --help` for the
options. The NVIDIA *driver* itself is not installed: start from a machine
image that includes it.

Run again, the installer upgrades in place. Sandboxes keep running and the
service keeps its settings.

The installer warns and still ends well when the service it set up does not
answer. A script that has to know adds `--require-daemon`, which makes that a
failure.

## 3. Use it

The API listens on the machine itself only (`127.0.0.1:7070`) and needs a
key, which the daemon wrote to `/var/lib/agentbox/api-key`.

From your own computer, open a tunnel and point the CLI or an SDK at it:

```sh
ssh -N -L 7070:127.0.0.1:7070 <user>@<machine> &
export AGENTBOX_URL=http://127.0.0.1:7070
export AGENTBOX_API_KEY=<the key>
agentbox info
```

## Serving the API to other machines

The safe default is the tunnel above. There are two other ways.

**Over a private network.** Listen on the machine's private address and let
the cloud's firewall decide who reaches the port:

```sh
sudo sh install.sh --from ./agentbox-linux-amd64.tar.gz --listen 10.0.0.5:7070
```

This is plain HTTP: the key travels unencrypted, so use it only where you
trust the network between the machines.

**Over HTTPS.** Give the daemon a certificate and its key. With a domain name
pointing at the machine and [certbot](https://certbot.eff.org) installed on
it (`sudo apt-get install certbot` on Ubuntu):

```sh
sudo certbot certonly --standalone -d box.example.com \
  --deploy-hook "systemctl restart agentbox || true"
sudo sh install.sh --from ./agentbox-linux-amd64.tar.gz --listen 0.0.0.0:443 \
  --tls-cert /etc/letsencrypt/live/box.example.com/fullchain.pem \
  --tls-key /etc/letsencrypt/live/box.example.com/privkey.pem
```

- `certbot --standalone` answers the certificate authority on port 80, so
  that port has to be open to the internet while the certificate is issued
  and each time it is renewed. Port 443 has to be open to whoever uses the
  API.
- The installer checks the result: it asks the daemon over HTTPS from the
  machine itself, trusting exactly the certificate it was given, and starts
  a test sandbox that way.
- HTTPS stays on when the installer is run again with other settings. Only
  `--no-tls` turns it off.

On a machine that was installed by the first-boot script, the installer it
used is kept at `/etc/agentbox/install.sh`, so HTTPS is turned on there with
`sudo sh /etc/agentbox/install.sh --from /usr/local/bin/agentbox --listen
0.0.0.0:443 --tls-cert ... --tls-key ...`. The first-boot script cannot do
it: a new machine has no certificate yet.

Then `AGENTBOX_URL=https://box.example.com`. The daemon reads the certificate
when it starts, so it is restarted after a renewal (the hook above does
that, and does nothing the first time, before the service exists);
sandboxes keep running across a restart. Even over HTTPS, open the port only
to the addresses that need it: one key gives full control of every sandbox.

## Other settings

More flags for the daemon go in `--extra-args`, for example:

```sh
sudo sh install.sh --from ./agentbox-linux-amd64.tar.gz \
  --extra-args "--max-sandboxes 50 --gpu-idle-suspend 15m"
```

`agentbox serve --help` lists them. `--extra-args` replaces the extra flags
given before; the address, the isolation and HTTPS are settings of their own
and are kept. The service's log is `journalctl -u agentbox`.

The settings are in `/etc/agentbox/agentbox.env`, which systemd reads. You
can edit it (then `systemctl restart agentbox`), and the installer goes by
what it finds there:

- Lines of your own, such as a proxy for pulling images, are kept as they
  are.
- The installer's five settings are read the way systemd reads them: if one
  is set twice, the last line counts. The next install writes each once,
  with that value.
- A value may be in quotes. A backslash, or a setting that goes on in the
  next line, is refused: put the setting on one line.

## The cloud's metadata service

A cloud machine can ask a fixed address, `169.254.169.254`, about itself. The
answer includes its start-up script and, where the machine has a role (AWS)
or a service account (Google Cloud), credentials for it. A sandbox's traffic
leaves through the machine, so code in a sandbox could ask too.

The service the installer sets up blocks this: the daemon adds a rule to the
machine's firewall (a chain named `AGENTBOX-METADATA`, reached from Docker's
`DOCKER-USER` chain) that refuses sandbox traffic to that address and its
neighbours, and sets it again every half minute in case something cleared
it. Name lookups (port 53) stay allowed, because on some clouds the name
server is at the same address. `agentbox info` shows the result:

```
sandboxes kept from the cloud metadata service  yes
```

- The installer warns when the answer is `no`, and the daemon's log says
  why. The usual reasons: the daemon does not run as root, Docker was set to
  use nftables instead of iptables, or the daemon runs as a container.
- `--extra-args "--block-metadata require"` makes the daemon refuse to start
  where it cannot set the rule. It then sets the rule again before each
  sandbox that goes on the network, and refuses the sandbox where it
  cannot, at the price of a few firewall commands for each sandbox. Without
  it, a firewall that something else reset is put right within half a
  minute, and sandboxes made in between can reach the service.
- `--extra-args "--block-metadata off"` takes the rule away again, and with
  it the one an earlier run of the daemon set.
- The rule is kept first in Docker's `DOCKER-USER` chain. A rule of yours
  that has to come before it will be moved behind it at the next half
  minute; to let sandboxes reach these addresses, use `off`.
- It is one layer. Give the machine no role or service account it does not
  need; the [AWS](aws.md) and [Google Cloud](gcp.md) guides show how.

## Name servers

Under gVisor a sandbox cannot reach the name server Docker runs for its
networks, so the daemon has each new sandbox ask the name servers Docker
itself forwards to. If the daemon's log says names will not resolve, Docker
named none it could use (a machine whose only name server is on `127.0.0.x`,
for example): give them yourself with
`--extra-args "--dns 10.0.0.2 --dns 1.1.1.1"`.

To give every sandbox one shared, read-only directory, for model weights for
example, add `--volume`:

```sh
sudo sh install.sh --from ./agentbox-linux-amd64.tar.gz \
  --extra-args "--volume models:/models:ro"
```

The volume is made on the first start and kept across upgrades. The README's
section on volumes shows how to fill it. It lives in Docker's storage
(`docker volume inspect agentbox-vol-models` shows where), so that is the disk
that needs the room.

## As a container

For machines where everything runs in containers, the daemon is also a
container image. It drives the machine's Docker through its socket. gVisor
belongs to the machine, not the image, so set that up first; `--engine-only`
does it without installing the daemon or a service:

```sh
sudo sh install.sh --engine-only
sudo docker build -t agentbox .        # in the source tree
sudo docker run -d --name agentbox --restart unless-stopped \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /var/lib/agentbox:/var/lib/agentbox \
  -p 127.0.0.1:7070:7070 agentbox
sudo cat /var/lib/agentbox/api-key
```

There is no published image yet: `docker build` needs this repository's
source on the machine. Or build it elsewhere and carry it over with
`docker save agentbox | ssh <machine> sudo docker load`.

- Whoever can reach the Docker socket controls the machine, so this
  container is as trusted as root on it.
- Without gVisor on the machine the daemon says sandboxes are plain
  containers.
- From inside a container the daemon cannot set the machine's firewall, so
  sandboxes can reach the cloud's metadata service, and `agentbox info` says
  so. On a cloud machine, add the rule yourself once the daemon has started
  (it lasts until the machine restarts), and give the machine no role or
  service account:

  ```sh
  subnet=$(docker network inspect agentbox --format '{{(index .IPAM.Config 0).Subnet}}')
  for dst in 169.254.0.0/16 168.63.129.16 100.100.100.200 192.0.0.192; do
    sudo iptables -I DOCKER-USER -s "$subnet" -d "$dst" -p tcp ! --dport 53 -j REJECT
    sudo iptables -I DOCKER-USER -s "$subnet" -d "$dst" -p udp ! --dport 53 -j REJECT
  done
  ```

  These are the addresses the daemon's own rule covers, for TCP and UDP;
  the daemon's rule refuses every other kind of traffic to them as well.
  If the `agentbox` network is ever made again it may get another range,
  and the rule has to be set again for it.
- The image has no NVIDIA tools and offers no GPUs. On a GPU machine, use the
  installer.
- The daemon's log warns that the API is on plain HTTP beyond the machine: it
  sees the container's address, not the `-p 127.0.0.1:` in front of it.
- Run one daemon per Docker. A second one would remove the first one's
  sandboxes when it starts.

## Remove it

```sh
sudo sh install.sh --uninstall
```

This removes the service and the binary. It keeps running sandboxes, the data
in `/var/lib/agentbox`, the settings, Docker and gVisor. A machine that was
installed by the first-boot script stays without agentbox at later boots.

## What it assumes about the machine

- **No one else has an account on it.** Anyone who can use Docker there is
  root in all but name, and can read the API key. Over plain HTTP there is
  one more way in: a local user who takes the API's port while the daemon is
  not running is sent the key by the next `agentbox` command run on the
  machine. With HTTPS that command checks the certificate first.
- **A machine image made from it is a copy of it,** API key included: every
  machine started from the image would answer to the same key. Before making
  an image, stop the service and delete `/var/lib/agentbox/api-key`; each
  new machine then writes its own when the service first starts.

## What cannot host it

A service that rents out a container, not a machine, cannot run agentbox:
Docker and gVisor do not run inside one. It needs a virtual machine or a
physical one.

The installer also needs Docker to be the systemd service `docker.service`,
which is what Docker's own packages set up. Where Docker comes from a snap
package, or another engine answers to the `docker` command, the installer
says so and changes nothing: install Docker Engine from docker.com first.
