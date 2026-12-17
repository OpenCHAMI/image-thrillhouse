# Running in a Container

The pre-built unified container at `ghcr.io/openchami/image-thrillhouse:latest` includes DNF, Zypper, APT, and mmdebstrap. It can build images for any supported distribution.

## Basic invocation

```bash
podman run --rm \
  --device /dev/fuse \
  --cap-add=SYS_ADMIN \
  --cap-add=SETUID \
  --cap-add=SETGID \
  --security-opt seccomp=unconfined \
  --security-opt label=disable \
  -v $(pwd)/my-image.yaml:/config.yaml:Z \
  -v $(pwd)/output:/output:Z \
  ghcr.io/openchami/image-thrillhouse:latest \
  image-thrillhouse build --config /config.yaml --log-level info
```

For S3 publish targets, add credentials:

```bash
  -e S3_ACCESS=<your-access-key> \
  -e S3_SECRET=<your-secret-key> \
```

## Available tags

- `ghcr.io/openchami/image-thrillhouse:latest` — Unified image with all package managers
- `ghcr.io/openchami/image-thrillhouse:v0.1.0` — Specific version

## Flag explanations

| Flag | Why it's needed |
| --- | --- |
| `--device /dev/fuse` | Buildah uses FUSE for container filesystems |
| `--cap-add=SYS_ADMIN` | Mount filesystems |
| `--cap-add=SETUID` / `SETGID` | User namespace mapping in rootless mode |
| `--security-opt seccomp=unconfined` | Relaxes seccomp for buildah operations |
| `--security-opt label=disable` | Disables SELinux confinement |
| `-v ...:/config.yaml:Z` | Mounts the config (`:Z` for SELinux relabeling) |
| `-v ...:/output:Z` | Mounts the output directory for SquashFS images |

## Package cache in CI

For parent builds using APT, DNF or Zypper, pass `--package-cache-dir` with the
absolute path of an existing directory visible to the Thrillhouse process.
For example, add `-v /srv/runner/packages/jammy-amd64:/package-cache` to the builder's
container invocation and pass `--package-cache-dir /package-cache` to
`image-thrillhouse build`. Create the host directory with permissions that
match the builder's user mapping.

Thrillhouse uses a separate subdirectory for each backend and mounts it during
package transactions. Package managers keep their existing repository
verification and metadata refresh policies. APT and Zypper cache downloaded
packages, while DNF can also retain repository metadata. The mounted data
stays outside the image layer. Scratch builds and other backends do not use
the cache.

Zypper uses libzypp's `.keep_packages` support. On older libzypp versions
that predate this feature, set `keeppackages=1` in the applicable repository
configuration to retain downloaded RPMs.

- **Persistent Docker or Podman runner.** Use a runner-managed bind mount
  or named volume. Choose a stable directory for each distribution release,
  architecture, repository configuration and trust boundary. Give busy
  concurrent workers separate cache directories if they regularly overlap.
- **Kubernetes job pods.** A per-pod volume can serve multiple builds within
  one job. Reuse across replacement pods needs a PVC that outlives the pod
  and can be mounted by later jobs, or CI cache restore and save around a
  job-local directory. Per-worker PVCs avoid shared write contention. Use a
  shared volume only if its filesystem reliably supports advisory file
  locks across the runner nodes. With CI cache restore and save, measure
  the transfer and extraction time alongside the build.

Thrillhouse falls back to the ordinary install when the cache lock is busy
or unavailable. Use a directory controlled by the runner and keep separate
caches for jobs with different trust levels. Manage cache size and eviction
outside active builds.

## Storage and cleanup in CI

A build writes more to container storage than the image it produces, and not
all of it is reclaimed on its own. On a long-lived CI runner that shows up as
`/var/lib/containers` growing without bound.

| Left behind | Reclaimed by |
| --- | --- |
| The working container, its rootfs, and its mount | Automatic — released at the end of every build, success or failure |
| The **base image** pulled for `from:` | `--prune-parent` |
| The image committed by the **local publisher** | Nothing yet — remove it with `podman rmi` when no layer parents off it |
| The **job container's** own writable layer on the host | The container runtime — see below |

### `--prune-parent`

Every build that layers on a remote parent (`from: docker://rockylinux:9`)
pulls a full copy of that parent into local storage and leaves it there; the
working container is deleted at the end of the build, but the image it was
created from is not. Across many builds against many parents, that is the
dominant source of growth.

```bash
image-thrillhouse build --config /config.yaml --prune-parent
```

The flag only removes an image **this run pulled**. The build snapshots the
store's image IDs before creating the container and compares against the ID
buildah resolved `from:` to, so a base image that was already present is left
alone — safe on a shared runner, and it never invalidates a warm cache someone
else populated. It runs whether the build succeeded or failed, since a build
that dies halfway has still done the pull. A prune failure is logged, not
fatal: the image already reached every destination the build promised.

Scratch builds (`from: scratch`) pull nothing, so the flag is a no-op for them.

### The part the flag cannot fix

If your runner starts job containers as root, the host's graphroot *is*
`/var/lib/containers/storage`, and everything the build writes inside the job
container lands in that container's writable layer at
`/var/lib/containers/storage/overlay/<id>/diff/…` on the host. When a job
container is not reaped — a cancelled job, a runner restart, a container
started without `--rm` — that whole tree stays behind owned by root, no matter
how carefully the build cleaned up inside it. In-process cleanup also cannot
run when the process is `SIGKILL`ed or OOM-killed, which is a normal way for CI
jobs to end.

So pair the flag with an ephemeral store at the runtime layer:

- give each job an anonymous volume or tmpfs on `/var/lib/containers/storage`
  (note that a path listed in gitlab-runner's `[runners.docker] volumes`
  becomes a *persistent* named cache volume unless `disable_cache = true` —
  check the behaviour of your runner version), and
- run a periodic `podman system prune --external --volumes` on the runner host
  as a backstop.

To see which of the two you are actually hitting:

```bash
podman ps -a --external --format '{{.ID}} {{.Names}} {{.Status}} {{.Size}}'
```

```bash
sudo du -xhd1 /var/lib/containers/storage | sort -h | tail -20
```

Bulk under `overlay/` matching dead job containers is the runtime-layer
problem; bulk under `volumes/` is a mount that persists by design.

## Multi-version DNF builds

The unified image can build any RHEL-family version by setting `releasever` on the manager:

```yaml
meta:
  name: rocky-9-base
  from: scratch

layer:
  manager:
    name: dnf
    options:
      releasever: "9"            # 9 / 10 for RHEL/Rocky/Alma; 40 for Fedora 40
    config: |
      [main]
      gpgcheck=1
      reposdir=/etc/image-thrillhouse/yum.repos.d
  repos:
    - path: /etc/image-thrillhouse/yum.repos.d/rocky-baseos.repo
      content: |
        [rocky-baseos]
        name=rocky-baseos
        baseurl=https://dl.rockylinux.org/pub/rocky/9/BaseOS/x86_64/os
        enabled=1
        gpgcheck=1
        gpgkey=https://dl.rockylinux.org/pub/rocky/RPM-GPG-KEY-Rocky-9
  actions:
    install:
      packages:
        - bash
        - systemd
```

`releasever` is passed to DNF as `--releasever` so a single builder image creates images for any version.

## Why a unified image?

When building from scratch (`from: scratch`), the package manager runs on the **host** with `--installroot` to bootstrap a new filesystem. Bundling every package manager into one image means you can:

- Build images for any distribution without switching base images
- Maintain a single image for CI/CD
- Reduce storage and maintenance overhead

Different distributions have subtle differences in package metadata formats, GPG key handling, dependency resolution, and default configs. Having the **native** package manager available maximises compatibility for scratch builds.

For **parent builds** (layering on top of an existing image) the package manager runs inside the container, so the native tools in the parent image are used.

## Building a local container

For development you can build the image from the repo:

```bash
podman build -t image-thrillhouse:dev -f Dockerfile .
```

Then swap `ghcr.io/openchami/image-thrillhouse:latest` for `image-thrillhouse:dev` in the run command above.

## Rootless uid/gid ranges

The build runs rootless, so container uids/gids are mapped through a subordinate
range. If a target image assigns an id **above** that range, a `chown user:group`
against it fails with `chown: … Invalid argument` — most commonly on
Debian/Ubuntu's `nogroup` (gid **65534**). Understanding the mapping is the key to
fixing it.

### Two nested user namespaces

Inside the container, isolation is `chroot` (the image sets
`BUILDAH_ISOLATION=chroot`). Under chroot there are **two** nested user
namespaces:

1. **Outer** — `podman run` creates it from **your host's** `/etc/subuid` /
   `/etc/subgid` (the ranges assigned to the user running `podman`).
2. **Inner** — the tool re-execs into a second namespace built from the
   **container's** `/etc/subuid` (`builder:2000:50000`). buildah's chroot run then
   identity-maps this inner namespace, so **the inner namespace's range is the
   ceiling** for what a build can `chown` to.

With `builder:2000:50000`, the inner namespace owns container ids `0..49999`.
Anything above that (gid 65534) has no mapping — hence the error. The range is
deliberately narrow by default because a wider one can collide with host uid/gid
allocations, so widening it is opt-in.

Two things must both be true to reach a high id:

- the **container's** `/etc/subuid`/`/etc/subgid` must include it, **and**
- the **host's** `/etc/subuid`/`/etc/subgid` must be large enough that the outer
  namespace can contain the wider inner range.

### Widening the range for the published image

No rebuild is required — bind-mount a wider range over the container's
`/etc/subuid` and `/etc/subgid`, and make sure the host range can hold it.

**1. Enlarge the host range** (once, as the user who runs `podman`). To reach gid
65534 the inner range needs `2000 + 65536 = 67536` ids, so give the host user at
least that many — a generous round allocation is easiest:

```bash
# /etc/subuid and /etc/subgid on the host, e.g.:
#   youruser:100000:1200000
grep "^$USER:" /etc/subuid /etc/subgid

# podman caches the old namespace size, so it must re-read the files:
podman system migrate
podman unshare cat /proc/self/uid_map    # should now show the full range
```

**2. Bind-mount a wider container range** at run time. `builder:2000:65536` covers
container ids `0..65535`, which includes 65534:

```bash
printf 'builder:2000:65536\n' > /tmp/subid

podman run --rm \
  --device /dev/fuse \
  --cap-add=SYS_ADMIN --cap-add=SETUID --cap-add=SETGID \
  --security-opt seccomp=unconfined --security-opt label=disable \
  -v /tmp/subid:/etc/subuid:ro \
  -v /tmp/subid:/etc/subgid:ro \
  -v $(pwd)/my-image.yaml:/config.yaml:Z \
  -v $(pwd)/output:/output:Z \
  ghcr.io/openchami/image-thrillhouse:latest \
  image-thrillhouse build --config /config.yaml
```

If you build your own image instead, bake the wider range into the Dockerfile's
`echo builder:2000:… > /etc/subuid` lines rather than bind-mounting.

> **Note on the ceiling.** Because the inner range starts at 2000, it cannot reach
> gid 65534 unless the outer namespace holds at least ~67536 ids. On a host with
> the stock 65536-id allocation you will hit `newgidmap: … Operation not
> permitted` (the inner range won't fit) — step 1 is what lifts that ceiling.

> **OCI-rootless isolation** maps ids differently (via `newuidmap`/`newgidmap`
> directly, so a sparse single-id override is possible), but it generally does not
> work *inside* a container today, so the bind-mount approach above is the path for
> the published image.
