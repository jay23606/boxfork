# boxfork on Google Cloud

This guide is for you if you have a Google Cloud project and want boxfork on one Compute Engine VM of your own.
At the end, the daemon runs as a service on the VM and its test sandbox passed.
You then use the API from your computer through an SSH tunnel.
It takes about 20 minutes for a CPU VM when you have a release.
A GPU VM takes some minutes more, because the image installs the NVIDIA driver at the first boot.
The machine, its data and its bill are yours: nothing goes through a different person or company.

> **Way 1 with a GPU VM ran on a real project on 6 December 2026.** [What ran on a real project](#what-ran-on-a-real-project) gives the record.
> Way 2, the CPU steps and the firewall steps did not run on a real project. Use the first run as a test, and tell us what is different.

## Before you start

You need these items:

- a Google Cloud project in which you can create Compute Engine VMs, and the `gcloud` CLI on your computer
- a release that you built with `make dist` (see [install.md](install.md)), on a computer with Go 1.26 or later
- the `boxfork` binary on your own computer, to use the API (see [Use it](#use-it))
- for a GPU VM, a GPU quota of 1 or more (see the GPU items below)

Then choose the VM, and install with one of the two ways below.

## Choose the VM

**CPU sandboxes:** Use any x86_64 or arm64 machine type with the Ubuntu 24.04 LTS image.

```sh
gcloud compute instances create boxfork-1 --zone=us-central1-a \
  --machine-type=e2-standard-4 \
  --image-family=ubuntu-2404-lts-amd64 --image-project=ubuntu-os-cloud \
  --boot-disk-size=100GB \
  --no-service-account --no-scopes
```

`--no-service-account --no-scopes` is in each command of this guide for a reason.
Without it, the VM gets the default service account of the project.
Then its metadata service gives tokens for that account to each program that asks from the VM.

boxfork blocks the metadata address for sandboxes in the firewall of the VM, and `boxfork info` shows if the block is active.
See [install.md](install.md#the-clouds-metadata-service).
But a VM that holds no credentials cannot lose credentials.
If something on the VM needs a service account, give it an account of its own with only the necessary roles.

**GPU sandboxes:** Use a VM with NVIDIA GPUs and an image that includes the NVIDIA driver, because the installer does not install the driver.
The Deep Learning VM images of Google install the driver when you set `install-nvidia-driver=True`:

```sh
gcloud compute instances create boxfork-gpu-1 --zone=us-central1-a \
  --machine-type=n1-standard-8 \
  --accelerator=type=nvidia-tesla-t4,count=1 \
  --maintenance-policy=TERMINATE \
  --image-family=<a GPU image family> --image-project=deeplearning-platform-release \
  --metadata=install-nvidia-driver=True \
  --boot-disk-size=200GB \
  --no-service-account --no-scopes
```

- List the image families with
  `gcloud compute images list --project deeplearning-platform-release --no-standard-images`.
  Select a GPU image family that has Ubuntu or Debian as its base.
- The image installs the driver during the first boot, which takes some minutes and ends with a restart.
  Wait until `nvidia-smi` answers on the VM before you install boxfork.
- VMs with GPUs must have `--maintenance-policy=TERMINATE`.
- A new project often can use 0 GPUs. Thus ask for more before you create the VM.
  Open **IAM & Admin > Quotas**. Find **GPUs (all regions)** of the **Compute Engine API**, and set it to 1 or more.
  A quota of the Vertex AI API is a different quota and does not help.
- Google can have no free GPUs of a type in a zone. Then the create fails with `ZONE_RESOURCE_POOL_EXHAUSTED` or `STOCKOUT`. Try a different zone or region, or a Spot VM (`--provisioning-model=SPOT --instance-termination-action=DELETE`).
- This guide cannot promise which version of the driver the image installs.
  The boxfork installer compares it with the versions that gVisor supports, and gives a warning if it is not one of them.

A sandbox with a GPU gets a whole GPU, so a VM with four GPUs runs four GPU sandboxes at the same time.

## Firewall

Do not change the firewall.
The default network of a project lets in SSH, RDP and ping from all addresses, and all traffic between the VMs of that network.
None of this traffic reaches the API, because the API listens only on the VM itself.
You reach it through an SSH tunnel, so you do not need to add a rule.

If you prefer to permit only SSH, use a network of your own with that one rule.

## Way 1: copy and install

This way works at this time, with a release that you built (`make dist`, see [install.md](install.md)).

1. Create the VM with a command from [Choose the VM](#choose-the-vm).
2. On a GPU VM, wait until `nvidia-smi` answers on the VM.
3. Copy the installer and the archive to the VM, and run the installer there:

   ```sh
   gcloud compute scp dist/install.sh dist/boxfork-linux-amd64.tar.gz boxfork-1:~/ --zone=us-central1-a
   gcloud compute ssh boxfork-1 --zone=us-central1-a \
     --command "sudo sh install.sh --from ./boxfork-linux-amd64.tar.gz"
   ```

   On an arm64 VM, use `boxfork-linux-arm64.tar.gz`.

## Way 2: install at first boot

With this way, the VM installs boxfork by itself while it starts.
For this, the release must be at an https address that the VM can read.
An example is a folder in a Cloud Storage bucket of yours.
The files contain nothing secret.

1. Build the release with the address that it will have.
   Then publish the release:

   ```sh
   make dist VERSION=0.1.0 RELEASE=https://storage.googleapis.com/<bucket>/boxfork/0.1.0
   gcloud storage cp dist/* gs://<bucket>/boxfork/0.1.0/
   ```

   The VM must be able to read the objects without a sign-in.
   For this, the bucket needs the role `Storage Object Viewer` for `allUsers`, so use a bucket that contains nothing else.
   If the bucket or the organization enforces "public access prevention", you cannot give that role.
   In that case, use Way 1, or serve the folder from an https address that you already have.

2. If you did not put `RELEASE=` on the `make` line, set `RELEASE` at the top of `dist/cloud-startup.sh` manually.

   `dist/cloud-startup.sh` now contains that address and the checksums of the installer and the archives of this release.
   Thus the VM installs those files or nothing, and it is not important who can write to the bucket.

3. Create the VM with the script:

   ```sh
   gcloud compute instances create boxfork-1 --zone=us-central1-a \
     --machine-type=e2-standard-4 \
     --image-family=ubuntu-2404-lts-amd64 --image-project=ubuntu-os-cloud \
     --boot-disk-size=100GB \
     --no-service-account --no-scopes \
     --metadata-from-file=startup-script=dist/cloud-startup.sh
   ```

   Compute Engine runs a startup script at each boot.
   This script does nothing after boxfork is installed and its service answers.
   If an installation did not get to that point, the script tries it again at the next boot.
   A VM that already has a boxfork with settings of its own keeps those settings and that build.
   A VM from which you removed boxfork with `install.sh --uninstall` stays without boxfork.

4. After some minutes, look at the result:

   ```sh
   gcloud compute ssh boxfork-1 --zone=us-central1-a \
     --command "sudo tail -40 /var/log/boxfork-install.log"
   ```

   If that file does not exist, the script did not start.
   In that case, look at `sudo journalctl -u google-startup-scripts.service`.

On a GPU VM, the installation of the NVIDIA driver is not complete at the first boot.
Thus the startup script finds no GPU at that time and installs boxfork without a GPU.
The installation of the driver ends with a restart, and at that boot the script sees the GPU.
It then runs the installer one more time to set up the GPU, and keeps the settings of the service.
Use `boxfork info` to make sure that it counts the GPUs.

If you use Way 1 after `nvidia-smi` answers, you get the same result in one step.

The first-boot script sets up the service only for the VM itself.
To change this later, for example to change to HTTPS, run the installer that the script kept.
Use `sudo sh /etc/boxfork/install.sh --from /usr/local/bin/boxfork` with the options from [install.md](install.md#serving-the-api-to-other-machines).

## Use it

The `boxfork` command on your own computer is the same binary, built for your computer: `make build` in the source tree puts it in `bin/boxfork`.
The commands below assume that the binary is on your `PATH` (`export PATH="$PWD/bin:$PATH"`).

1. Read the API key on the VM:

   ```sh
   gcloud compute ssh boxfork-1 --zone=us-central1-a --command "sudo cat /var/lib/boxfork/api-key"
   ```

2. Open an SSH tunnel to the API, because the API listens only on the VM:

   ```sh
   gcloud compute ssh boxfork-1 --zone=us-central1-a -- -N -L 7070:127.0.0.1:7070 &
   ```

3. Give the address and the key to the CLI, and look at what the daemon found:

   ```sh
   export BOXFORK_URL=http://127.0.0.1:7070
   export BOXFORK_API_KEY=<the key>
   boxfork info   # isolation should say gvisor; GPUs, how many it found;
                   # "kept from the cloud metadata service" should say yes
   ```

## Serving it to other machines

Other VMs in the same VPC network can use the API over the private network:

1. Install with `--listen <internal address>:7070`.
2. Add a firewall rule that permits that port only from those VMs.

For all use outside a private network, serve the API over HTTPS.
HTTPS also needs port 80 open to the internet, for the issue and the renewal of the certificate.
[install.md](install.md#serving-the-api-to-other-machines) describes the two ways.

## Cost

The VM costs money while it runs, also when no sandbox uses it, so stop it when you do not need it.
For a stopped VM, you pay only for its disk.
Sandboxes do not stay after a stop of the machine, but snapshots stay.
`serve --gpu-idle-suspend` releases a GPU from an idle sandbox for other sandboxes, but it does not decrease the bill.

## What ran on a real project

On 6 December 2026, Way 1 ran on a real project with these settings:

| Setting | Value |
|---|---|
| Zone | `europe-west1-b`. No L4 was free in 18 zones in the United States and Europe. |
| Machine | `g2-standard-4`, one NVIDIA L4, a Spot VM |
| Image | `common-cu129-ubuntu-2404-nvidia-580` (Ubuntu 24.04.5, x86_64) |
| Driver | 580.178.04. `nvidia-smi` answered at the first SSH login. |
| Docker | 29.10.1 |
| boxfork | `main` at `dbba267` |

The installer found the GPU and said that gVisor supports the driver. It then set up `runsc` with `--nvproxy=true`, and its test sandbox passed.
`boxfork info` showed `isolation gvisor`, `GPUs 1`, and sandboxes kept from the metadata service.

Then these checks passed:

| Check | Result |
|---|---|
| A sandbox with `--gpu 1` from `nvidia/cuda:12.9.1-base-ubuntu24.04` | started in 452 ms |
| `nvidia-smi` in the sandbox | shows the L4, driver 580.178.04 |
| The kernel in the sandbox | `4.19.0-gvisor`. The kernel of the VM is `7.0.0-1018-gcp`. |
| A second GPU sandbox while the GPU is taken | refused: `requested 1 GPU(s) but only 0 free` |
| A kill of the sandbox | gives the GPU back. A new GPU sandbox starts. |
| CUDA `vectorAdd` in a sandbox from `nvcr.io/nvidia/k8s/cuda-sample:vectoradd-cuda12.5.0` | `Test PASSED`, in 352 ms |
| A CPU sandbox | works |
| `--suspend-after 10s` on a GPU sandbox | After 40 s idle, the GPU is free. The next command got the files and the GPU again in 516 ms. |
| Sandbox containers after the checks | 0 |

[scripts/proof/gpu-host.sh](../scripts/proof/gpu-host.sh) holds these checks. The checks ran as two parts on the VM. The script joins the two parts and did not run as one file.

Not proven:

- more than one GPU on one VM, and other GPU types
- a VM that is not a Spot VM
- Way 2
- the guide from start to end by a new user
