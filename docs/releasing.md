# Release boxfork

This page is for the maintainers of boxfork.
It tells you how to make a release, what the release workflow does, and how to take a release back.
It also tells you how the site boxfork.dev is deployed.
[Decision 23](decisions.md#23-releases-on-github-releases-and-ghcr-attested-with-the-artifact-attestations-of-github) gives the reasons.

## In short

- A tag `vMAJOR.MINOR.PATCH` on `main` makes a release. Push the tag, and [.github/workflows/release.yml](../.github/workflows/release.yml) does all the work.
- The workflow tests first. Then it pushes four images to GHCR, and two Python packages to PyPI: the SDK `boxfork`, and the provider of OpenEnv `boxfork-openenv`.
  It attests the files and the images with Sigstore, and makes the GitHub Release.
  Then it installs the release as a user does, and it verifies an archive and an image.
- The jobs that publish need the GitHub environments of [Set up the repository](#set-up-the-repository), and the two projects on PyPI of [Set up PyPI](#set-up-pypi).
- A dry run builds and tests the same files and images, and publishes nothing.
- Do not move or delete a tag that made a release. To correct a release, make a new patch release.

## Set up the repository

Do these steps one time, before the first tag, in the settings of the repository on GitHub, under **Environments**.
If a workflow uses an environment that does not exist, GitHub makes the environment with no rules. Thus make the two environments first.

| Environment | Deployment branches and tags | Secrets | Jobs that use it |
|---|---|---|---|
| `release` | Selected branches and tags: the tag rule `v*` only | None. The jobs use the token of the run. | `publish <image>`, `publish to PyPI`, `publish boxfork-openenv to PyPI` and `publish the release` of `release.yml` |
| `site` | Selected branches and tags: the branch `main` only | `CLOUDFLARE_API_TOKEN` | `deploy to boxfork.dev` of `deploy-site.yml` |

- Put `CLOUDFLARE_API_TOKEN` in the environment `site` only. Delete the repository secret of the same name, if it exists. Then only the deploy job can read the token.
- The variable `CLOUDFLARE_ACCOUNT_ID` stays a variable of the repository. It is not a secret.
- The workflows also have their own checks: a job that publishes runs only for a tag, and the deploy runs only on `main`. The environments add a second check that a change to a workflow file on a branch cannot remove.

## The version and the tag

The version has the form `MAJOR.MINOR.PATCH`, as [Semantic Versioning](https://semver.org) gives it.
The tag is the version with a `v` before it, for example `v0.1.0`.

- Increase `PATCH` for a release with fixes only.
- Increase `MINOR` for a release with new features.
- Increase `MAJOR` for a release that changes the API, the CLI or the chart in a way that breaks a client.
  Before version 1.0.0, `MINOR` can also break a client. Say so in the release notes.

The workflow stops for a tag of a different form, for example `v0.1.0-rc.1` or `v0.1`.
It also stops if the commit of the tag is not on `main`.

## Set up PyPI

A release publishes two packages, so PyPI needs a pending publisher for each one.
Do these steps one time for each project, with the PyPI account that owns it.
The workflow has no token for PyPI. PyPI trusts the workflow itself, which PyPI names a trusted publisher.

1. Sign in at [pypi.org](https://pypi.org). Turn on two-factor authentication, which PyPI requires.
2. Open **Your account**, then **Publishing**.
3. Under **Add a new pending publisher**, select **GitHub**, and give these values:

   | Field | Value for the SDK | Value for the provider of OpenEnv |
   |---|---|---|
   | PyPI project name | `boxfork` | `boxfork-openenv` |
   | Owner | `mvplab-ai` | `mvplab-ai` |
   | Repository name | `boxfork` | `boxfork` |
   | Workflow name | `release.yml` | `release.yml` |
   | Environment name | `release` | `release` |

4. Select **Add**.

The first release with this setup makes the projects `boxfork` and `boxfork-openenv` on PyPI.
Only a run of `release.yml` in the environment `release` can publish, and only a tag `v*` can use that environment.

**Before the first release that publishes `boxfork-openenv`, add the pending publisher of that project.**
A publisher for `boxfork` does not cover it: PyPI binds a trusted publisher to one project.
Without it, the job `publish boxfork-openenv to PyPI` fails with `invalid-publisher`, and the workflow makes no GitHub Release: the release job waits for that job.
The name of the project on PyPI is `boxfork-openenv`, and the module that a user imports is `boxfork_openenv`.

## Make a release

1. Make sure that the last runs of `fast`, `e2e` and `k8s-e2e` on `main` passed.
2. Do a dry run on `main`. On 6 December 2026, a dry run took 6 minutes:

   ```sh
   gh workflow run release.yml --ref main -f dry_run=true
   gh run watch
   ```

3. Read the release notes in the summary of the dry run, under the job `version and release notes`.
4. Set the new version in a pull request, and merge it:

   ```sh
   sh scripts/set_version.sh 0.1.1
   ```

   The script writes the version to the Helm chart, the Python SDK, the TypeScript SDK, the provider of OpenEnv and `docs/install.md`.
   In the same pull request, move the items of `Unreleased` in [CHANGELOG.md](../CHANGELOG.md) under a new heading with the version and the date.
   The chart uses the version as the tag of its default images. PyPI gets the two Python packages with this version.
   The workflow stops for a tag with a different version.
5. Make the tag on the last commit of `main`, and push it:

   ```sh
   git fetch origin
   git tag -a v0.1.0 -m "boxfork 0.1.0" origin/main
   git push origin v0.1.0
   ```

6. Watch the run that the tag started: `gh run watch`.
   For the first release only: GHCR makes a new package private.
   When the run passed, open the settings of the four packages on GHCR. Make each package public.
7. Make sure that the job `install and verify the release as a user does` passed.
   It runs the install command of the release notes on a new runner, and it runs one sandbox.
   It also runs `gh attestation verify` of [Verify a release](install.md#verify-a-release) on the archive for amd64 and on the image `boxfork`.

## What the workflow does

The jobs before the publication run for each tag and for each dry run:

| Job | What it does |
|---|---|
| `version and release notes` | It reads the version from the tag and does the checks of the tag. It writes the release notes: the install command, the verify commands, the images and the commits since the last tag. |
| `fast`, `e2e` | The workflows [fast.yml](../.github/workflows/fast.yml) and [e2e.yml](../.github/workflows/e2e.yml), called as they are. [testing.md](testing.md#what-ci-runs) tells what they prove. |
| `archives and checksums` | `make dist` with the version, and with the address of the release in `RELEASE`. Then `SHA256SUMS`, the checksums of the archives, `install.sh` and `cloud-startup.sh`. It runs `make dist` two times, and makes sure that the two builds give the same files. |
| `install on amd64`, `install on arm64` | On a runner of that chip type: it checks the checksums, and it runs `install.sh` from standard input, as `curl ... \| sudo sh` does, with `--isolation gvisor`. Then it runs one sandbox with the CLI and makes sure that the sandbox runs under gVisor. |
| `image boxfork`, `image boxfork-operator`, `image boxfork-helper`, `image boxfork-control` | It builds the image for amd64 and arm64 into a file, with the time of the commit on the files in the image. It records the digest of the image in the file. It pushes the file to a registry on the runner with the same digest, makes sure that the image has the two chip types, and runs the amd64 image. |
| `Python package` | [scripts/python_package.sh](../scripts/python_package.sh) builds the wheel and the source archive of the Python SDK. It installs the wheel alone in a new environment, with no other package, and checks the version, the license and the files. |
| `OpenEnv package` | [scripts/openenv_package.sh](../scripts/openenv_package.sh) builds the wheel and the source archive of `boxfork-openenv`. It checks the version, the license, the links of the README that PyPI shows, and that the wheel holds the package and nothing else. Then it installs the wheel in a new environment, with `boxfork` from the wheel of the job `Python package` and the other dependencies from PyPI, and it imports `BoxforkProvider`. The wheel of this commit is thus the SDK that the check runs against, and the check does not wait for that version to reach PyPI. |
| `image <image> on arm64` | On an arm64 runner: it pushes the same file to a registry on the runner with the same digest, and runs the arm64 image. |

The jobs of the publication run only for a tag, and only when all jobs above passed:

| Job | What it does |
|---|---|
| `publish <image>` | In the environment `release`. It pushes the image file that the job `image <image>` wrote to `ghcr.io/mvplab-ai/<image>:<version>`. It does not build again. The push keeps the digest, and the job stops if GHCR has a different digest from the digest that the job `image <image>` recorded. Then it attests the image and pushes the attestation to GHCR. |
| `publish to PyPI` | In the environment `release`. It uploads the two files of the job `Python package` to PyPI, with an attestation. It has no token: PyPI trusts this workflow. A second run for the same version leaves the files that PyPI has. |
| `publish boxfork-openenv to PyPI` | In the environment `release`, after `publish to PyPI`. It uploads the two files of the job `OpenEnv package` to PyPI, the same way and with an attestation. The order is the order of the dependency: the package asks for `boxfork`, so the SDK reaches PyPI first. |
| `publish the release` | In the environment `release`. It attests each file. Then it makes the GitHub Release of the tag with the files, the attestation bundle `boxfork-<version>.sigstore.json` and the release notes. The release becomes the latest release only if its version is the highest version of all tags. |

After the publication, one more job runs:

| Job | What it does |
|---|---|
| `install and verify the release as a user does` | On a new runner, it runs `curl -fsSL https://github.com/mvplab-ai/boxfork/releases/download/<tag>/install.sh \| sudo sh`, and runs one sandbox under gVisor. It installs the Python SDK with `pip install boxfork==<version>` from PyPI, and runs one sandbox with it. In an environment of its own, it installs `pip install boxfork-openenv==<version>` from PyPI and imports `BoxforkProvider`. Then it runs `gh attestation verify` with `--repo`, `--signer-workflow` and `--source-ref` on the archive for amd64 and on the image `boxfork`. It also makes sure that the archive does not verify with `--source-ref refs/heads/main`. |

Each `pip install` of that job waits for the index: PyPI can need some seconds to list a new version.
The check of `boxfork-openenv` imports the package and starts no environment.
An environment needs an image of OpenEnv, which the job `a provider of OpenEnv` of `e2e.yml` drives before the release.

Only the jobs of the publication have the permissions to write: `contents: write` for the release, `packages: write` for GHCR, and `id-token: write` and `attestations: write` for Sigstore and PyPI.
All other jobs can only read the repository.

The address of the release is `https://github.com/mvplab-ai/boxfork/releases/download/<tag>`.
`make dist` writes it into the copies of `install.sh` and `cloud-startup.sh` in the release.
Thus the installer of a release installs the archive of the same release.

## A dry run

A dry run is a run of the workflow by hand with `dry_run` on, which is the default.
A pull request that changes `release.yml` also starts a dry run.

A dry run does all the jobs before the publication, with the version `0.0.0-dryrun.<commit>`.
It does not push an image to GHCR, it does not sign, and it does not make a release.
Thus a dry run writes nothing to the public transparency log of Sigstore.
A pull request does not run `fast` and `e2e` again in the dry run, because the pull request runs them already.

A run by hand with `dry_run` off on a branch stops at once. Only a tag makes a release.

## If the workflow fails

- If a job before the publication fails, nothing was published.
  Fix the cause on `main`. Then delete the tag and push it again on the new commit:

  ```sh
  git push origin :refs/tags/v0.1.0
  git tag -d v0.1.0
  ```

- If a job of the publication fails, run the failed jobs again: `gh run rerun <run id> --failed`.
  A second push of the same image file gives the same digest. A second attestation of the same file is permitted.
- If `publish to PyPI` or `publish boxfork-openenv to PyPI` fails with `invalid-publisher`, that project on PyPI does not trust the workflow. Do the steps of [Set up PyPI](#set-up-pypi) for the project, and run the job again.
  No GitHub Release exists at this time, because `publish the release` runs after both jobs.
- A second run of either PyPI job, for a version that PyPI holds already, uploads nothing and passes.
  Both jobs run with `skip-existing`, and PyPI never lets a different file take the place of a version it holds.
  Thus a rerun after a failure of one of the two jobs is safe: it publishes only what is missing.
  A version that reached PyPI with a bad file needs a new patch release, and a yank of the bad version.
- If `publish the release` fails after it made the release, delete the release with `gh release delete v0.1.0`, and run the job again.
- If `install and verify the release as a user does` fails, the release is public already. Read the log of the job. If a user cannot install the release or verify its files, take the release back as [Take a release back](#take-a-release-back) tells.
  For the first release, the job can fail because the packages on GHCR are private. Make the packages public, and run the job again.

## Take a release back

**Caution:** Do not move or delete a tag after its release was published. Users, scripts and attestations refer to the tag. A different commit under the same tag breaks the trust in each release.

To take a bad release back:

1. Make the release before it the latest release again:

   ```sh
   gh release edit v0.1.0 --latest
   ```

   The address `releases/latest/download/install.sh` then installs that release.
2. Mark the bad release as a pre-release, and add the reason to its notes: `gh release edit v0.1.1 --prerelease --notes-file <file>`.
3. Fix the cause on `main`, and make a new patch release, for example `v0.1.2`.

If the bad release is dangerous, also delete its files with `gh release delete v0.1.1`, and delete its images in the package settings of GHCR.
On PyPI, yank the version in the settings of each project that holds it, `boxfork` and `boxfork-openenv`. `pip` then does not select the version, and PyPI never lets a different file take its place.

Keep the tag. The attestations stay in the transparency log. An attestation tells where a file came from. It does not tell that the file is good.

A user goes back to an earlier release with the installer of that release.
The installer replaces the binary and keeps the settings of the service:

```sh
curl -fsSL https://github.com/mvplab-ai/boxfork/releases/download/v0.1.0/install.sh | sudo sh
```

On Kubernetes, give the earlier tag of the images to `helm upgrade`, as [install.md](install.md#drain-a-node-and-upgrade-boxfork) tells.

## The site

[.github/workflows/deploy-site.yml](../.github/workflows/deploy-site.yml) deploys boxfork.dev, the Worker `boxfork-site`.
It runs for each push to `main` that changes `docs/`, `site/`, `skills/` or `ROADMAP.md`.

1. The job `build the site` writes the commit into `site/public/version.txt` and runs `npm run build`.
   The build fails on a broken link, a broken anchor or a diagram that shows as code.
   Then `cf deploy --dry-run` reads the settings of the Worker in [site/cloudflare.config.ts](../site/cloudflare.config.ts), without credentials.
2. The job `deploy to boxfork.dev` runs in the environment `site`. First, it makes sure that the site of `main` is the site of this commit, as the list below tells.
   Then it runs `cf deploy ./dist` with the secret `CLOUDFLARE_API_TOKEN` of the environment and the variable `CLOUDFLARE_ACCOUNT_ID`.
3. Then it reads `https://boxfork.dev/version.txt` until it shows the commit, and it makes sure that some pages answer with 200.

`npm ci` runs with `--ignore-scripts`, so no package runs a script when it installs. Only the step `cf deploy` gets the token.

Only a push to `main` of `mvplab-ai/boxfork` deploys, or a run by hand on `main` with `dry_run` off.
A pull request and a fork never deploy. A pull request that changes the workflow runs the job `build the site` only.

The site of an older commit never replaces the site of a newer commit:

- Only one run of the workflow for `main` runs at a time, in the order of the pushes. A run that waits is replaced by a newer run. A run under way is not stopped.
- Just before the deploy, the job reads the last commit of `main`. If a newer commit changed `docs/`, `site/`, `skills/`, `ROADMAP.md` or the workflow, the job deploys nothing: the run of the newer commit deploys the site. If newer commits changed other files only, the job deploys, because the site of this commit is the site of `main`.

To deploy by hand, for example after a change of the token:

```sh
gh workflow run deploy-site.yml --ref main -f dry_run=false
```

To take a deploy of the site back, revert the commit on `main`. The workflow then deploys the site of the commit before it.

## Not proven

The workflow published each tag from `v0.1.0` (6 December 2026) to `v0.4.1` (11 December 2026).
In the run for `v0.3.1` ([run 48483729665](https://github.com/mvplab-ai/boxfork/actions/runs/48483729665)), each job passed. The two jobs of `e2e` that do not run for a release were skipped.
These jobs include the two uploads to PyPI, the job `OpenEnv package` with `scripts/openenv_package.sh`, and `install and verify the release as a user does`.
The workflow `deploy-site` deploys the site from `main`. These items are still not proven:

- The job `install and verify the release as a user does` runs `gh attestation verify` on the archive for x86_64 and on the image `boxfork`.
  It does not run `sha256sum -c SHA256SUMS` of [Verify a release](install.md#verify-a-release), and it does not verify the archive for arm64 or the other three images.
- The same job imports `boxfork-openenv` from PyPI. No job runs an environment with the package from PyPI: the job `a provider of OpenEnv` of `e2e.yml` uses the source tree.
- A deploy that stops because a newer commit of `main` changed the site ran only in a local test, on seven states of `main`.
