# boxfork on AWS

This guide is for you if you have an AWS account and want boxfork on one EC2 instance of your own.
At the end, the daemon runs as a service on the instance and its test sandbox passed.
You then use the API from your computer through an SSH tunnel.
It takes about 20 minutes when you have a release, and some minutes more to build the first release.
The machine, its data and its bill are yours: nothing goes through a different person or company.

> **We did not run these steps on a real AWS account.** We wrote these steps from the documentation of AWS and from runs of the same installer on a local Ubuntu 24.04 system.
> Use the first run as a test, and tell us what is different.

## Before you start

You need these items:

- an AWS account in which you can launch EC2 instances
- a release that you built with `make dist` (see [install.md](install.md)), on a computer with Go 1.26 or later
- the `boxfork` binary on your own computer, to use the API (see [Use it](#use-it))

Then choose the instance, keep its credentials away from sandboxes, set the security group, and install with one of the two ways below.

## Choose the instance

| For | Instance type | Machine image (AMI) |
|---|---|---|
| CPU sandboxes | any x86_64 or arm64 (Graviton) type, such as `t3.large` or `t4g.large` | Ubuntu Server 24.04 LTS |
| GPU sandboxes | a type with NVIDIA GPUs, such as `g4dn.xlarge` (T4), `g6.xlarge` (L4) or `g5.xlarge` (A10G) | **Deep Learning Base OSS Nvidia Driver GPU AMI (Ubuntu 24.04)** |

The GPU image is important because the installer does not install the NVIDIA driver.
AWS says that this image includes the driver, Docker and the NVIDIA Container Toolkit.
The version of the driver changes with the build of the image, but gVisor supports a fixed list of versions.
Thus this guide cannot promise that the two agree.
The installer does a check on the machine and gives a warning if gVisor does not know the driver.

A sandbox with a GPU gets a whole GPU, so an instance with four GPUs runs four GPU sandboxes at the same time.

Give the disk sufficient space for images: 100 GB is a good start, and more if the sandboxes pull large images or models.

## Keep the instance's credentials away from sandboxes

Code in a sandbox must not get the permissions that the instance has in your account.
There are three measures, and each one is sufficient for the usual case:

- **Attach no IAM role (instance profile).** Attach a role only if something on the machine needs one.
  Without a role, the metadata service has no credentials to give.
- **Require IMDSv2 with a hop limit of 1.** In the console: Advanced details → Metadata version "V2 only", Metadata response hop limit 1.
  With the CLI: `--metadata-options "HttpTokens=required,HttpPutResponseHopLimit=1"`.
  A container is one hop farther away than the instance, so it cannot get the token that IMDSv2 asks for.
- **boxfork blocks the metadata address for sandboxes.** It does this in the firewall of the machine when you install it as shown below.
  `boxfork info` shows if the block is active.
  See [install.md](install.md#the-clouds-metadata-service).

## Security group

Permit SSH (port 22) from your own address, and permit nothing else.
The API stays on the machine itself and you reach it through an SSH tunnel, so you do not need to open a different port.

## Way 1: copy and install

This way works at this time, with a release that you built (`make dist`, see [install.md](install.md)).

1. Launch the instance with the image and the security group above.
2. Copy the installer and the archive for the chip type of the instance to the instance.
3. Run the installer on the instance.
   These commands do steps 2 and 3:

   ```sh
   scp dist/install.sh dist/boxfork-linux-amd64.tar.gz ubuntu@<address>:
   ssh ubuntu@<address> sudo sh install.sh --from ./boxfork-linux-amd64.tar.gz
   ```

   On a Graviton instance, use `boxfork-linux-arm64.tar.gz`.

## Way 2: install at first boot

With this way, the instance installs boxfork by itself while it starts.
For this, the release must be at an https address that the instance can read, for example a folder in an S3 bucket of yours.
The files contain nothing secret.

1. Build the release with the address that it will have.
   Then publish the release:

   ```sh
   make dist VERSION=0.1.0 RELEASE=https://<bucket>.s3.<region>.amazonaws.com/boxfork/0.1.0
   aws s3 cp dist/ s3://<bucket>/boxfork/0.1.0/ --recursive
   ```

   The instance must be able to read the folder without a sign-in.
   For this, you need a bucket policy that permits `s3:GetObject` on `boxfork/*` for everyone.
   S3 rejects such a policy while "Block public access" is on, and this setting is in two places:

   - for the bucket (the two settings about bucket policies)
   - for the whole account (S3 → Block Public Access settings for this account)

   The two places must permit the policy, so use a bucket that contains nothing else.
   If you cannot change the setting of the account, use Way 1, or serve the folder from an https address that you already have.

2. If you did not put `RELEASE=` on the `make` line, set `RELEASE` at the top of `dist/cloud-startup.sh` manually.

   `dist/cloud-startup.sh` now contains that address and the checksums of the installer and the archives of this release.
   Thus the instance installs those files or nothing, and it is not important who can write to the bucket.

3. Launch the instance, and paste the script into **Advanced details → User data**.
   The script runs one time, as root, at the first boot.

4. After some minutes, look at the result:

   ```sh
   ssh ubuntu@<address> sudo tail -40 /var/log/boxfork-install.log
   ```

   If that file does not exist, the script did not start.
   In that case, look at `/var/log/cloud-init-output.log`.

The first-boot script sets up the service only for the machine itself.
To change this later, for example to change to HTTPS, run the installer that the script kept.
Use `sudo sh /etc/boxfork/install.sh --from /usr/local/bin/boxfork` with the options from [install.md](install.md#serving-the-api-to-other-machines).

## Use it

The `boxfork` command on your own computer is the same binary, built for your computer: `make build` in the source tree puts it in `bin/boxfork`.
The commands below assume that the binary is on your `PATH` (`export PATH="$PWD/bin:$PATH"`).

1. Read the API key on the instance:

   ```sh
   ssh ubuntu@<address> sudo cat /var/lib/boxfork/api-key
   ```

2. Open an SSH tunnel to the API, because the API listens only on the instance:

   ```sh
   ssh -N -L 7070:127.0.0.1:7070 ubuntu@<address> &
   ```

3. Give the address and the key to the CLI, and look at what the daemon found:

   ```sh
   export BOXFORK_URL=http://127.0.0.1:7070
   export BOXFORK_API_KEY=<the key>
   boxfork info   # isolation should say gvisor; GPUs, how many it found;
                   # "kept from the cloud metadata service" should say yes
   ```

4. On a GPU instance, make sure that a sandbox gets a GPU:

   ```sh
   id=$(boxfork create --gpu 1)
   boxfork exec $id nvidia-smi
   boxfork kill $id
   ```

On a GPU instance, `boxfork info` must count the GPUs of the instance.
If it shows 0, read the warnings at the end of the install log: they tell you what is missing.

## Serving it to other machines

Other instances in the same VPC can use the API over the private network:

1. Install with `--listen <private address>:7070`.
2. Add a security group rule that permits that port only from those instances.

For all use outside a private network, serve the API over HTTPS.
HTTPS also needs port 80 open to the internet, for the issue and the renewal of the certificate.
[install.md](install.md#serving-the-api-to-other-machines) describes the two ways.

## Cost

The instance costs money while it runs, also when no sandbox uses it, so stop it when you do not need it.
For a stopped instance, you pay only for its disk.
Sandboxes do not stay after a stop of the machine, but snapshots stay.
`serve --gpu-idle-suspend` releases a GPU from an idle sandbox for other sandboxes, but it does not decrease the bill.
