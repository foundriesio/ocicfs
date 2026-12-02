<!-- SPDX-License-Identifier: Apache-2.0 -->

# Integration example

One path through the [integration guide](../../docs/integration.md), as scripts to read and copy from. A sealed `zstd:chunked` image is preloaded from an archive and updated with a delta pull. The update is then either rolled back or finalized. The host runs cfs-snapshotter in preloaded mode with fs-verity.

| Script | Guide section | What it does |
|---|---|---|
| [`0-prerequisites.sh`](0-prerequisites.sh) | | Installs Docker 29, containerd 2.1 or newer, `mkcomposefs`, a recent skopeo, and ocicfs |
| [`1-publish.sh`](1-publish.sh) | [Publishing](../../docs/integration.md#publishing) | Builds and pushes two versions of the [example image](Dockerfile), converts them to `zstd:chunked`, seals them, and saves version 1 to an archive |
| [`2-host-setup.sh`](2-host-setup.sh) | [Host/Device Setup](../../docs/integration.md#hostdevice-setup) | Installs cfs-snapshotter, connects containerd and Docker, enables preloaded mode and fs-verity |
| [`3-preload.sh`](3-preload.sh) | [Preloading](../../docs/integration.md#preloading) | Imports version 1 from the archive with no network, checks that a file present in two layers is stored once, registers the image with Docker, and runs it |
| [`4-update.sh`](4-update.sh) | [Updating](../../docs/integration.md#updating), steps 1 to 4 | Pulls version 2 as a delta, registers it with Docker, stops version 1 and starts version 2 |
| [`5-rollback.sh`](5-rollback.sh) | [Updating](../../docs/integration.md#updating), step 5 | If the new version is not good: stops it, starts version 1 again, then removes version 2 and reclaims its space |
| [`5-finalize.sh`](5-finalize.sh) | [Updating](../../docs/integration.md#updating), step 5 | If the new version is good: removes the stopped version 1 and reclaims its space |

Numbered comments refer to the steps of the linked guide section. Comments that start with "Check" mark what the example verifies. [`check.sh`](check.sh) checks the running container after each switch: it runs the pinned digest, its root filesystem requires fs-verity, the publisher's seal matches the image in the store, and containerd holds no copy of its layers.

Each script stops at the first command that fails, a check included, and prints every command as it runs.

The [Integration example workflow](../../.github/workflows/integration-example.yml) runs the scripts on a GitHub-hosted Ubuntu 24.04 runner, against a private image on ghcr.io. To cover both outcomes, it updates, rolls back, updates again, and finalizes.

## Running it yourself

Use a disposable Ubuntu 24.04 machine. The scripts replace Docker and containerd, switch Docker's storage to the snapshotter, and mount a loopback filesystem at `/var/lib/ocicfs`.

1. Set the versions that the [workflow](../../.github/workflows/integration-example.yml) sets in `env`.
2. Set `IMAGE` to a private repository you can push to, and log in to its registry with `docker login`.
3. Run the scripts in order from the repository root. After `4-update.sh`, run either `5-rollback.sh` or `5-finalize.sh`.

## On Qualcomm Linux

The `qcom-container-orchestration-image` of [meta-qcom-distro](https://github.com/qualcomm-linux/meta-qcom-distro) ships ocicfs and cfs-snapshotter, so the device needs neither `0-prerequisites.sh` nor `2-host-setup.sh`. Verified on an RB3 Gen 2.

1. Enable the snapshotter's preloaded mode and make it Docker's storage driver. On a pre-built image, run as root on the device:

   ```
   sed -i 's|^CFS_OPTS=.*|CFS_OPTS="-admit=preloaded"|' /etc/default/cfs-snapshotter
   mkdir -p /etc/systemd/system/docker.service.d
   printf '[Service]\nEnvironment=DOCKER_DRIVER=cfs\n' >/etc/systemd/system/docker.service.d/cfs-snapshotter.conf
   systemctl daemon-reload
   systemctl restart cfs-snapshotter docker
   ```

   That is enough for the preloaded pulls below. For `docker load`, containerd also needs the snapshotter's differ, so build the image that way instead, with this line in `local.conf`:

   ```
   PACKAGECONFIG:append:pn-cfs-snapshotter = " preloaded docker-default"
   ```

   Either way, Docker runs only images already in the ocicfs store: import an archive with `ocicfs pull --from-tar` before `docker load`, and build images off the device.

2. On an Ubuntu machine, publish the example for arm64 as in [Running it yourself](#running-it-yourself). It writes the two image references and the archive of version 1 to `work/`; copy that directory to the device. Make the repository public, or log in to its registry with `docker login` as root on the device.

   ```
   docker run --privileged --rm tonistiigi/binfmt@sha256:400a4873b838d1b89194d982c45e5fb3cda4593fbfd7e08a02e76b03b21166f0 --install arm64
   DOCKER_DEFAULT_PLATFORM=linux/arm64 examples/integration/1-publish.sh
   ```

3. On the device, as root, preload version 1 and run it, then update to version 2:

   ```
   # The two published versions, each pinned to its digest.
   v1=$(cat work/v1.ref) v2=$(cat work/v2.ref)

   # Import version 1 from the archive into the store; no registry needed.
   ocicfs pull --from-tar work/v1.tar "$v1"
   # Register it with Docker: this downloads the manifest and config, not
   # the layers, which are already in the store.
   docker pull "$v1"
   docker run --detach --name app-v1 "$v1"

   # Download only the files of version 2 that the store lacks.
   ocicfs pull --delta "$v2"
   docker pull "$v2"
   # Switch the workload. Version 1 is stopped, not removed, so a rollback
   # only has to start it again.
   docker stop app-v1
   docker run --detach --name app-v2 "$v2"
   ```

4. Keep version 2 by removing version 1, as [`5-finalize.sh`](5-finalize.sh) does:

   ```
   docker rm app-v1
   docker image rm "$v1"
   # The snapshotter lets go of the image a moment after docker image rm
   # returns, so retry until the store can remove it.
   until ocicfs remove "$v1"; do sleep 2; done
   until ocicfs gc; do sleep 2; done
   ```

   Or roll back, as [`5-rollback.sh`](5-rollback.sh) does: switch back to version 1, then remove version 2:

   ```
   docker stop app-v2
   docker start app-v1
   docker rm app-v2
   docker image rm "$v2"
   until ocicfs remove "$v2"; do sleep 2; done
   until ocicfs gc; do sleep 2; done
   ```
