# agentbox on Google Cloud

Runs agentbox on one Compute Engine VM in your own Google Cloud project. The
machine, its data and its bill are yours; nothing passes through anyone else.

> **Not yet run on a real Google Cloud project.** These steps are written
> from Google's documentation and from runs of the same installer on a local
> Ubuntu 24.04 system. Treat the first run as a test and report what differs.

## Choose the VM

**CPU sandboxes:** any x86_64 or arm64 machine type with the Ubuntu 24.04 LTS
image.

```sh
gcloud compute instances create agentbox-1 --zone=us-central1-a \
  --machine-type=e2-standard-4 \
  --image-family=ubuntu-2404-lts-amd64 --image-project=ubuntu-os-cloud \
  --boot-disk-size=100GB \
  --no-service-account --no-scopes
```

`--no-service-account --no-scopes` is there on purpose, in every command of
this guide. Without it the VM gets the project's default service account,
and its metadata service hands tokens for that account to whatever asks from
the VM. agentbox blocks the metadata address for sandboxes in the VM's
firewall (`agentbox info` says whether it does; see
[install.md](install.md#the-clouds-metadata-service)), but a VM that holds
no credentials has none to lose. If something on the VM does need a service
account, give it one of its own with only the roles it needs.

**GPU sandboxes:** a VM with NVIDIA GPUs and an image that brings the NVIDIA
driver, because the installer does not install the driver. Google's Deep
Learning VM images do, when asked to with `install-nvidia-driver=True`:

```sh
gcloud compute instances create agentbox-gpu-1 --zone=us-central1-a \
  --machine-type=n1-standard-8 \
  --accelerator=type=nvidia-tesla-t4,count=1 \
  --maintenance-policy=TERMINATE \
  --image-family=<a GPU image family> --image-project=deeplearning-platform-release \
  --metadata=install-nvidia-driver=True \
  --boot-disk-size=200GB \
  --no-service-account --no-scopes
```

- List the image families with
  `gcloud compute images list --project deeplearning-platform-release --no-standard-images`
  and pick a GPU one built on Ubuntu or Debian.
- The driver is installed during the first boot, which takes a few minutes
  and ends in a restart. Wait until `nvidia-smi` answers on the VM before
  installing agentbox.
- `--maintenance-policy=TERMINATE` is required for VMs with GPUs.
- Which driver version the image installs is not something this guide can
  promise. The agentbox installer checks it against the versions gVisor
  supports and warns if it is not one of them.

A sandbox with a GPU gets a whole one, so a VM with four GPUs runs four GPU
sandboxes at a time.

## Firewall

Leave the firewall as it is. A project's default network lets in SSH, and
also RDP and ping from anywhere and all traffic between the VMs of that
network. None of that reaches the API, which listens on the VM itself only
and is reached through an SSH tunnel, so no rule needs adding. If you would
rather have SSH alone, use a network of your own with that one rule.

## Way 1: copy and install

Works today, with a release you built (`make dist`, see
[install.md](install.md)).

```sh
gcloud compute scp dist/install.sh dist/agentbox-linux-amd64.tar.gz agentbox-1:~/ --zone=us-central1-a
gcloud compute ssh agentbox-1 --zone=us-central1-a \
  --command "sudo sh install.sh --from ./agentbox-linux-amd64.tar.gz"
```

On an arm64 VM use `agentbox-linux-arm64.tar.gz`.

## Way 2: install at first boot

The VM installs agentbox by itself while it starts. It needs the release at
an https address the VM can read, for example a folder in a Cloud Storage
bucket of yours. The files hold nothing secret.

1. Build the release with the address it will have, and publish it:

   ```sh
   make dist VERSION=0.1.0 RELEASE=https://storage.googleapis.com/<bucket>/agentbox/0.1.0
   gcloud storage cp dist/* gs://<bucket>/agentbox/0.1.0/
   ```

   The objects have to be readable without signing in (the role
   `Storage Object Viewer` for `allUsers` on the bucket), so use a bucket
   that holds nothing else. Where the bucket or the organization enforces
   "public access prevention", that role cannot be given: use Way 1, or
   serve the folder from any https address you already have.

2. `dist/cloud-startup.sh` now carries that address and the checksums of
   this release's installer and archives, so the VM installs those files or
   nothing, whoever can write to the bucket. (Without `RELEASE=` on the
   `make` line, set `RELEASE` at the top of that file by hand.)

3. Create the VM with the script:

   ```sh
   gcloud compute instances create agentbox-1 --zone=us-central1-a \
     --machine-type=e2-standard-4 \
     --image-family=ubuntu-2404-lts-amd64 --image-project=ubuntu-os-cloud \
     --boot-disk-size=100GB \
     --no-service-account --no-scopes \
     --metadata-from-file=startup-script=dist/cloud-startup.sh
   ```

   Compute Engine runs a startup script at every boot. This one does nothing
   once agentbox is installed and its service answers; an install that did
   not get that far is tried again at the next boot. A VM that already has
   an agentbox with settings of its own keeps those settings and that build,
   and one where agentbox was removed with `install.sh --uninstall` stays
   without it.

4. After a few minutes, see how it went:

   ```sh
   gcloud compute ssh agentbox-1 --zone=us-central1-a \
     --command "sudo tail -40 /var/log/agentbox-install.log"
   ```

   If that file is not there, the script did not start: look at
   `sudo journalctl -u google-startup-scripts.service`.

On a GPU VM the NVIDIA driver is still being installed at the first boot, so
the startup script finds no GPU then and installs agentbox without one. The
driver's installation ends in a restart; at that boot the script sees the GPU
and runs the installer once more to set it up, keeping the service's
settings. Check with `agentbox info` that the GPUs are counted. Way 1, after
`nvidia-smi` answers, gets there in one step.

The first-boot script sets the service up for the VM itself only. To change
that afterwards, HTTPS included, run the installer it kept:
`sudo sh /etc/agentbox/install.sh --from /usr/local/bin/agentbox` with the
options from [install.md](install.md#serving-the-api-to-other-machines).

## Use it

The `agentbox` command on your own computer is the same binary, built for
it: `make build` in the source tree puts it in `bin/agentbox`. The commands
below take it to be on your `PATH` (`export PATH="$PWD/bin:$PATH"`).

```sh
gcloud compute ssh agentbox-1 --zone=us-central1-a --command "sudo cat /var/lib/agentbox/api-key"
gcloud compute ssh agentbox-1 --zone=us-central1-a -- -N -L 7070:127.0.0.1:7070 &
export AGENTBOX_URL=http://127.0.0.1:7070
export AGENTBOX_API_KEY=<the key>
agentbox info   # isolation should say gvisor; GPUs, how many it found;
                # "kept from the cloud metadata service" should say yes
```

## Serving it to other machines

Other VMs in the same VPC network can use the API over the private network:
install with `--listen <internal address>:7070` and add a firewall rule that
allows that port from those VMs only. For anything beyond a private network,
serve it over HTTPS, which also needs port 80 open to the internet for the
certificate to be issued and renewed. Both are in
[install.md](install.md#serving-the-api-to-other-machines).

## Cost

The VM costs money for as long as it runs, whether or not a sandbox is using
it. Stop it when it is not needed: stopped, only its disk is charged.
Sandboxes do not survive a stop of the machine, but snapshots do.
`serve --gpu-idle-suspend` frees a GPU from an idle sandbox for other
sandboxes; it does not lower the bill.
