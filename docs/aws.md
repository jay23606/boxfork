# agentbox on AWS

Runs agentbox on one EC2 instance in your own AWS account. The machine, its
data and its bill are yours; nothing passes through anyone else.

> **Not yet run on a real AWS account.** These steps are written from AWS's
> documentation and from runs of the same installer on a local Ubuntu 24.04
> system. Treat the first run as a test and report what differs.

## Choose the instance

| For | Instance type | Machine image (AMI) |
|---|---|---|
| CPU sandboxes | any x86_64 or arm64 (Graviton) type, such as `t3.large` or `t4g.large` | Ubuntu Server 24.04 LTS |
| GPU sandboxes | a type with NVIDIA GPUs, such as `g4dn.xlarge` (T4), `g6.xlarge` (L4) or `g5.xlarge` (A10G) | **Deep Learning Base OSS Nvidia Driver GPU AMI (Ubuntu 24.04)** |

The GPU image matters: the installer does not install the NVIDIA driver, and
that image is described by AWS as shipping with it, with Docker and with the
NVIDIA Container Toolkit. Which driver version a given build of the image
carries changes, and gVisor supports a fixed list of versions: this guide
cannot promise the two match. The installer checks it on the machine and
warns if the driver is one gVisor does not know.

A sandbox with a GPU gets a whole one, so an instance with four GPUs runs
four GPU sandboxes at a time.

Give the disk room for container images: 100 GB is a reasonable start, more
if sandboxes pull large images or models.

## Keep the instance's credentials away from sandboxes

Code in a sandbox must not get at what the instance is allowed to do in your
account. Three things, each enough for the usual case:

- **Attach no IAM role (instance profile)** unless something on the machine
  needs one. Without a role the metadata service has no credentials to hand
  out.
- **Require IMDSv2 with a hop limit of 1.** In the console: Advanced details
  → Metadata version "V2 only", Metadata response hop limit 1. With the CLI:
  `--metadata-options "HttpTokens=required,HttpPutResponseHopLimit=1"`. A
  container is one hop further away than the instance, so it cannot get the
  token IMDSv2 asks for.
- **agentbox blocks the metadata address for sandboxes** in the machine's
  firewall when installed as below. `agentbox info` says whether it does;
  see [install.md](install.md#the-clouds-metadata-service).

## Security group

Allow SSH (port 22) from your own address and nothing else. The API stays on
the machine itself and is reached through an SSH tunnel, so no other port
needs to be open.

## Way 1: copy and install

Works today, with a release you built (`make dist`, see
[install.md](install.md)).

1. Launch the instance with the image and security group above.
2. Copy the installer and the archive for its chip type, and run it:

   ```sh
   scp dist/install.sh dist/agentbox-linux-amd64.tar.gz ubuntu@<address>:
   ssh ubuntu@<address> sudo sh install.sh --from ./agentbox-linux-amd64.tar.gz
   ```

   On a Graviton instance use `agentbox-linux-arm64.tar.gz`.

## Way 2: install at first boot

The instance installs agentbox by itself while it starts. It needs the
release at an https address the instance can read, for example a folder in an
S3 bucket of yours. The files hold nothing secret.

1. Build the release with the address it will have, and publish it:

   ```sh
   make dist VERSION=0.1.0 RELEASE=https://<bucket>.s3.<region>.amazonaws.com/agentbox/0.1.0
   aws s3 cp dist/ s3://<bucket>/agentbox/0.1.0/ --recursive
   ```

   The folder has to be readable without signing in, which means a bucket
   policy that allows `s3:GetObject` on `agentbox/*` for everyone. S3 rejects
   such a policy while "Block public access" is on, and that is set in two
   places: for the bucket (the two settings about bucket policies) and for
   the whole account (S3 → Block Public Access settings for this account).
   Both have to allow it, so use a bucket that holds nothing else. If the
   account's setting is not yours to change, use Way 1, or serve the folder
   from any https address you already have.

2. `dist/cloud-startup.sh` now carries that address and the checksums of
   this release's installer and archives, so the instance installs those
   files or nothing, whoever can write to the bucket. (Without `RELEASE=`
   on the `make` line, set `RELEASE` at the top of that file by hand.)

3. Launch the instance and paste the script into **Advanced details → User
   data**. It runs once, as root, at the first boot.

4. After a few minutes, see how it went:

   ```sh
   ssh ubuntu@<address> sudo tail -40 /var/log/agentbox-install.log
   ```

   If that file is not there, the script did not start: look at
   `/var/log/cloud-init-output.log`.

The first-boot script sets the service up for the machine itself only. To
change that afterwards, HTTPS included, run the installer it kept:
`sudo sh /etc/agentbox/install.sh --from /usr/local/bin/agentbox` with the
options from [install.md](install.md#serving-the-api-to-other-machines).

## Use it

The `agentbox` command on your own computer is the same binary, built for
it: `make build` in the source tree puts it in `bin/agentbox`. The commands
below take it to be on your `PATH` (`export PATH="$PWD/bin:$PATH"`).

```sh
ssh ubuntu@<address> sudo cat /var/lib/agentbox/api-key
ssh -N -L 7070:127.0.0.1:7070 ubuntu@<address> &
export AGENTBOX_URL=http://127.0.0.1:7070
export AGENTBOX_API_KEY=<the key>
agentbox info   # isolation should say gvisor; GPUs, how many it found;
                # "kept from the cloud metadata service" should say yes
```

On a GPU instance, check that a sandbox really gets one:

```sh
id=$(agentbox create --gpu 1)
agentbox exec $id nvidia-smi
agentbox kill $id
```

`agentbox info` on a GPU instance should count its GPUs. If it says 0, read
the warnings at the end of the install log: they say what is missing.

## Serving it to other machines

Other instances in the same VPC can use the API over the private network:
install with `--listen <private address>:7070` and add a security group rule
that allows that port from those instances only. For anything beyond a
private network, serve it over HTTPS, which also needs port 80 open to the
internet for the certificate to be issued and renewed. Both are in
[install.md](install.md#serving-the-api-to-other-machines).

## Cost

The instance costs money for as long as it runs, whether or not a sandbox is
using it. Stop it when it is not needed: stopped, only its disk is charged.
Sandboxes do not survive a stop of the machine, but snapshots do.
`serve --gpu-idle-suspend` frees a GPU from an idle sandbox for other
sandboxes; it does not lower the bill.
