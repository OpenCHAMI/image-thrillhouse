<!--
SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC

SPDX-License-Identifier: MIT
-->

# Promoting a release tag

`image-thrillhouse promote` gives an already-built, already-tested image a
human-readable release tag — e.g. `release-0.0.1` — **without rebuilding it**.

Manifest builds publish images to an OCI registry under a content-addressed tag
(the layer's deterministic hash; see [Manifests](configuration.md#manifests)).
That tag is perfect for caching and reproducibility but not for humans. `promote`
takes the tested content-tagged image and gives it a release tag. It has three
targets:

- **`--to registry`** (default) — retag within the registry: copy the
  content-tagged image to the release tag. Blobs already exist, so only a new tag
  is written; it points at the *exact bytes* that were tested.
- **`--to s3`** — project the image into S3 boot artifacts (rootfs / kernel /
  initramfs) under the release tag, for network boot. Pulls the content-tagged
  image and re-extracts it — a re-package of tested bytes, never a rebuild. If
  the build [staged](#copying-staged-artifacts) the artifacts, they are copied
  instead.
- **`--to squashfs`** — write a local SquashFS image at `<path>/<name>-<release>.squashfs`.
  Pulls the content-tagged image and runs `mksquashfs` on the rootfs — a re-package
  of tested bytes, never a rebuild. Requires `path` on the publish block.

The OCI registry is the source of truth in both cases. `promote` recomputes the
layer's content tag from the manifest, so it must run from the **same checkout**
that built the image (the hash covers the rendered config and referenced files).

## Usage

```
image-thrillhouse promote \
  --manifest <path> \
  [--layer <logical-name>] \
  [--arch <arch>] \
  --release <tag> \
  [--to registry|s3|squashfs]... \
  [--force] [--dry-run]
```

The source is always the layer's own `registry` [publish block](configuration.md#publish)
(URL + `meta.name`) — the layer must have one, or promote fails. For `--to s3`
the layer must also have an `s3` publish block (bucket + prefix). For `--to squashfs`
the layer must also have a `squashfs` publish block (path).

### Multiple targets and multiple destinations

`--to` is repeatable, and each requested type promotes to **every** matching
publish block on the layer. One invocation can therefore fan a release out across
target types and across destinations of the same type:

```yaml
publish:
  - type: registry
    url: registry-a.example.com/images
  - type: registry
    url: registry-b.example.com/images
  - type: s3
    url: https://s3-a.example.com
    bucket: boot-images-a
    promote-only: true
  - type: s3
    url: https://s3-b.example.com
    bucket: boot-images-b
    promote-only: true
  - type: squashfs
    path: /local/artifacts
    promote-only: true
```

```
image-thrillhouse promote --manifest manifest.yaml --layer compute \
  --release v1.2.3 --arch x86_64 --to registry --to s3 --to squashfs
```

writes all five destinations. Omitting `--to` keeps the historical default of
`registry` only. Repeating the same target (`--to s3 --to s3`) promotes once;
so do two publish blocks that are field-for-field identical.

A requested type the layer declares no block for is **skipped**, not failed:

```
# layer publishes only to a registry
image-thrillhouse promote ... --to registry --to s3 --to squashfs
# registry   → promote
# s3         → skip (no matching publisher)
# squashfs   → skip (no matching publisher)
```

A *missing* publisher is a skip; a publisher that is configured but invalid,
unauthenticated, or failing is an error.

### Partial failures

Destinations are attempted independently. A failure is recorded and the
remaining destinations still run, so one unavailable endpoint cannot hold up an
otherwise healthy release — but any failure makes the command exit non-zero, so
partial success stays visible to automation:

```
registry-a   success
registry-b   success
s3-a         success
s3-b         FAILED
overall result: failure (exit 1)
```

Each failure is logged as it happens (`promote failed`, with layer, arch, and
destination) and all of them are returned together at the end.

Note that each registry destination retags **within itself** — the retag is a
copy inside one repository, sourcing from the content tag the build pushed there.
Promoting to a registry the build never wrote to would need a cross-registry
copy, which is not supported.

### Which layers get promoted

**Omitting `--layer` promotes the whole manifest** — every layer that declares a
publish block of a requested target type. So which layers reach S3 is a *config*
decision, not something the pipeline enumerates: put a
[`promote-only`](configuration.md#promote-only) `s3` block on your release
targets, and `promote --to s3` or `promote --to squashfs` picks exactly those up.

```
# one command releases every bootable image in the manifest, all arches:
image-thrillhouse promote --manifest manifests/rocky.yaml \
  --release test-release-1.2.3 --to s3
```

Layers with no matching block are skipped silently (visible at `--log-level debug`).
Naming `--layer` explicitly promotes just that one — and *errors* if it has no
block for any requested target, so a typo fails loud rather than doing nothing:

```
Error: layer "base" declares no s3 publish block
```

(With several `--to` types, this fires only when *none* of them matched; a type
that matched nothing alongside one that did is a skip.)

Note `--to registry` matches every layer that has a registry block — which is
usually all of them — so a bare `promote --release X` tags the entire build set
in OCI. Use `--layer` if you only want specific images tagged.

## `--to registry` (retag)

Copies the content-tagged image to the release tag in the same repository.

```
image-thrillhouse promote \
  --manifest manifests/rocky.yaml \
  --layer rocky-base \
  --release release-0.0.1
# registry.example/rocky-base:<contentTag>  →  :release-0.0.1
```

### Multi-arch

Each arch of a multi-arch manifest builds into its **own repository** (the arch
is in `meta.name`, e.g. `rocky-base-x86_64` / `rocky-base-aarch64`) under its own
content tag. Promoting applies the same release-tag *string* to each arch's image
in its own repo — it does **not** build a combined manifest list.

```
# omit --arch to retag every arch:
image-thrillhouse promote --manifest manifests/rocky-multiarch.yaml \
  --layer rocky-base --release release-0.0.1
# rocky-base-x86_64:<tag>   →  :release-0.0.1
# rocky-base-aarch64:<tag>  →  :release-0.0.1

# or --arch to retag just one:
image-thrillhouse promote --manifest manifests/rocky-multiarch.yaml \
  --layer rocky-base --arch aarch64 --release release-0.0.1
```

All arches are resolved before anything is written, so a config error fails
before any tag is applied. If two arches would resolve to the **same** destination
reference — meaning the arch isn't part of `meta.name` — promote refuses rather
than silently overwriting one with the other.

## `--to s3` (materialize boot artifacts)

Projects the OCI image into S3 as the three files a node needs to network-boot,
laid out as a self-contained directory per tag:

```
<prefix><release>/<arch>/rootfs.squashfs
<prefix><release>/<arch>/vmlinuz
<prefix><release>/<arch>/initramfs.img
```

The kernel and initramfs get these generic names whatever their kernel version
or distro naming in `/boot`; the directory already identifies the image. See
[configuration.md](configuration.md#publish) for details.

`promote` pulls the content-tagged image, mounts its rootfs, creates the SquashFS,
and extracts the kernel and initramfs — the same extraction the build-time S3
publisher uses, so build-time and promote produce identical layouts. Because
everything for a tag lives under one directory, a materialized release is
self-contained and immutable: a different tag is a different directory, so no
object is shared across tags for a later build to overwrite. The `<arch>`
segment is omitted for single-arch (non-manifest) builds.

```
image-thrillhouse promote \
  --manifest manifests/rocky-multiarch.yaml \
  --layer rocky-base \
  --release release-0.0.1 \
  --to s3
# → compute/release-0.0.1/x86_64/{rootfs.squashfs,vmlinuz,initramfs.img}
# → compute/release-0.0.1/aarch64/{rootfs.squashfs,vmlinuz,initramfs.img}
```

A layer promoted to several S3 destinations is pulled and squashed once, then
uploaded to each.

Multi-arch materializes each arch into its own `<arch>` segment, so there is no
collision — arches run sequentially. Pass `--arch` to materialize just one.

### S3 releases are never overwritten

Hosts mount released images directly, often over NFS, where replacing a file in
use isn't reliably safe. So `promote` **never overwrites an S3 release object**,
and `--force` does not apply to `--to s3`.

Every object `promote` (or a build-time S3 publish) writes records the content
tag it came from, as `source-tag` object metadata. Before writing, each of the
release's keys (all three, or just the kernel and initramfs with
[`promote-squashfs: false`](#skipping-squashfs-materialization-for-s3)) is
checked:

- **Absent:** written.
- **Holds an artifact from the same content tag:** left in place. Rerunning a
  release, or resuming one that was interrupted, writes only what's missing — and
  a release already complete is detected before any image is pulled.
- **Holds anything else** (another content tag, or no recorded source): the
  promote fails for that destination, before writing any of its keys.

```
Error: refusing to overwrite published s3 object ochimg/images/compute/release-0.0.1/x86_64/rootfs.squashfs: it holds 9f2c…, not 41ab…
```

To publish a changed image, use a new release tag. The check is made before each
write rather than atomically, so don't run two promotes of the same release at
once.

Staged artifacts (below) are a scratch area nothing mounts, and are the one
exception: a rebuild may replace them.

### Skipping SquashFS materialization for S3

By default `--to s3` uploads all three boot artifacts (rootfs/kernel/initramfs).
To upload only the kernel and initramfs — skipping the SquashFS image — set
`promote-squashfs: false` on the S3 publish block:

```yaml
publish:
  - type: s3
    url: https://s3.amazonaws.com
    bucket: boot-images
    prefix: compute/
    promote-only: true
    promote-squashfs: false
```

This is useful when S3 is only for network boot (PXE) and a separate
`promote --to squashfs` handles local image creation. The S3 destination will
receive only `vmlinuz` and `initramfs.img`; the `rootfs.squashfs` upload is
skipped.

### Copying staged artifacts

If the s3 block has a [`stage-prefix`](configuration.md#stage-prefix), the build
already uploaded the boot artifacts under the content tag. `promote` then
server-side copies them to the release keys instead of pulling and
re-extracting the image — no data passes through the host running `promote`:

```
# staging/compute/<content-tag>/x86_64/*  →  compute/release-0.0.1/x86_64/*
```

All three artifacts must be staged; if any is missing, `promote` falls back to
the pull-and-extract path above. Objects over 5 GiB are copied with a multipart
copy. The rootfs is copied last, so an interrupted copy never passes for a
finished release; with `promote-squashfs: false` it isn't copied at all.

Staged artifacts don't record their kernel version, so a block with
`include-kernel-version: true` always uses the pull-and-extract path, even
when the build staged its artifacts.

> Cross-arch note: materializing every arch in one invocation pulls and mounts
> each arch's image on the host running `promote`. If your environment can't pull
> a foreign-arch image, run `promote --to s3 --arch <arch>` on a host of that arch
> (each arch's build machine is a natural fit).

## `--to squashfs` (materialize local image)

Writes a local SquashFS image at `<path>/<name>-<release>[-<arch>].squashfs`, where
`<path>` comes from the `squashfs` publish block, `<name>` is `meta.name`, and
`<arch>` is included for multi-architecture manifests to prevent architectures
from overwriting each other.

`promote` pulls the content-tagged image, mounts its rootfs, and runs `mksquashfs`
to create the filesystem image — the same extraction the build-time SquashFS
publisher uses, so build-time and promote produce identical output. Because each
tag gets its own filename, a materialized release is self-contained and immutable:
a different tag is a different file, so no object is shared across tags for a
later build to overwrite.

```
image-thrillhouse promote \
  --manifest manifests/rocky.yaml \
  --layer rocky-base \
  --release release-0.0.1 \
  --to squashfs
# → /output/images/rocky-base-release-0.0.1.squashfs (single-arch)
# → /output/images/rocky-base-release-0.0.1-x86_64.squashfs (multi-arch)
# → /output/images/rocky-base-release-0.0.1-aarch64.squashfs (multi-arch)
```

By default promote **fails if the release is already materialized** (checked via
`stat` on the output file before the pull, so it's cheap):

```
Error: release "release-0.0.1" already materialized as squashfs (use --force to overwrite)
```

Pass `--force` to re-materialize and overwrite the file.

## Flags

| Flag | Description |
|------|-------------|
| `--manifest` | Manifest file (required). |
| `--layer` | Logical layer to promote. Omit to promote every layer declaring a block for a `--to` type. |
| `--arch` | Target arch for a multi-arch manifest. Omit to promote every arch. |
| `--release` | The release tag to write (required), e.g. `release-0.0.1`. |
| `--to` | `registry` (retag), `s3` (materialize boot artifacts), or `squashfs` (materialize local image). Repeatable; each type promotes to every matching publish block. Defaults to `registry`. |
| `--force` | Overwrite an existing registry release tag or squashfs image instead of failing. Has no effect on s3, whose releases are [never overwritten](#s3-releases-are-never-overwritten). |
| `--dry-run` | Resolve and print what would happen, without contacting the target. |
| `--var-file`, `--var` | Same var inputs as `build`, so the recomputed content tag matches what was built. |

## Authentication

- **Registry** (source pull, and `--to registry` push): set `REGISTRY_AUTH_FILE`
  to a containers-auth file (e.g. `podman login` output), or rely on the default
  containers/image credential search. TLS verification follows `tls-verify` on the
  layer's `registry` publish block.
- **S3** (`--to s3`): credentials come from the environment variables named by
  each s3 block's `access-env` and `secret-env` (default `S3_ACCESS` and
  `S3_SECRET`), same as the build-time S3 publisher.
- **SquashFS** (`--to squashfs`): no authentication required; writes to local filesystem.

## Notes and limitations

- **OCI is the source of truth.** All targets read the content-tagged image from
  the registry. The one S3→S3 path is copying artifacts the build itself staged
  alongside its registry push; there is no S3→registry or squashfs→registry path.
- **`--to registry` is a same-repo retag**, not a copy between repositories, and
  not a manifest list — multi-arch tags each arch's separate image. With several
  registry publish blocks, each is retagged within itself; there is no
  cross-registry copy.
- **Same checkout.** The content tag is recomputed from the manifest, so promote
  must see the same manifest, var files, and referenced content that produced the
  build.
- **`mksquashfs` required.** `--to squashfs` requires the `mksquashfs` command
  (from `squashfs-tools`) to be available on PATH.
