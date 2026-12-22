# Configuration Reference

Configuration is a single YAML file with three top-level sections — `meta`, `layer`, and `publish` — plus an optional `layer.openscap` block for security scanning.

A minimal example lives in the [main README](../README.md#quick-start). Complete examples per backend live under [`tests/`](../tests/); see [examples.md](examples.md) for an annotated index.

## `meta`

Image metadata and base image.

```yaml
meta:
  name: my-image           # Image name (required)
  tags:                    # Image tags (required, one or more)
    - "1.0"
    - "latest"
  from: scratch            # Base: 'scratch' or 'registry.io/image:tag'
  from-tls-verify: true    # Optional: verify TLS when pulling base (default: true)
  labels:                  # Optional: custom OCI image labels
    org.example.team: hpc
```

### Image labels

Every build automatically stamps `org.openchami.image.*` labels into the image (name, package manager, parent image, tags, build date, repo/package/group lists). Custom `meta.labels` entries are merged on top and **override** an auto-generated label with the same key.

Labels are applied to the container once, before publishing, so every publish destination that produces an OCI image (local storage, registry) carries them — including registry-only publishes. SquashFS and S3 outputs are filesystem images and have no label metadata.

## `layer`

Defines how the image layer is built.

### `layer.manager`

```yaml
layer:
  manager:
    name: dnf              # dnf | zypper | apt | mmdebstrap
    config: |              # Optional: package manager config file content
      [main]
      gpgcheck=1
    options:               # Optional: backend-specific options (see below)
      install-weak-deps: "false"
      best: "true"
```

#### Backend options

All option values are strings (`"true"` / `"false"` / etc.).

**APT (Debian/Ubuntu, parent builds only)**
| Option | Default | Description |
| --- | --- | --- |
| `install-recommends` | `"false"` | Install recommended packages |
| `install-suggests` | `"false"` | Install suggested packages |
| `allow-unauthenticated` | `"false"` | Allow unsigned packages |
| `clean` | `"false"` | Run `apt-get clean` and remove package lists after the install step |

**DNF (RHEL/Rocky/AlmaLinux/Fedora)**
| Option | Default | Description |
| --- | --- | --- |
| `install-weak-deps` | `"true"` | Install weak dependencies |
| `best` | `"true"` | Use best package versions |
| `skip-broken` | `"false"` | Skip broken packages |
| `allowerasing` | `"false"` | Allow erasing packages for dependencies |
| `nobest` | `"false"` | Don't limit to best candidates |
| `refresh` | `"false"` | Force metadata refresh (`--refresh`) for module, package, and group operations |
| `clean` | `"false"` | Run `dnf clean all` after the install step, targeting the installroot for scratch builds |
| `releasever` | — | Override RHEL/distro release version (e.g. `"9"`, `"10"`, `"40"`). **Required for scratch builds.** |

**Zypper (openSUSE/SLES)**
| Option | Default | Description |
| --- | --- | --- |
| `no-recommends` | `"false"` | Don't install recommended packages |
| `no-gpg-checks` | `"false"` | Skip GPG verification |
| `force-resolution` | `"false"` | Auto-resolve conflicts |
| `auto-agree-with-licenses` | `"false"` | Auto-accept package licenses (`--auto-agree-with-licenses`) |
| `allow-vendor-change` | `"false"` | Allow packages to change vendor (`--allow-vendor-change`) |
| `refresh` | `"false"` | Run `zypper refresh --force` before installs (also forces the existing scratch refresh) |
| `clean` | `"false"` | Run `zypper clean --all` after the install step, targeting the scratch root when applicable |

**mmdebstrap (Debian/Ubuntu, scratch builds only)**
| Option | Default | Description |
| --- | --- | --- |
| `suite` | — | Debian/Ubuntu release (e.g. `"bookworm"`). **Required.** |
| `mirror` | — | Package mirror URL (e.g. `"http://deb.debian.org/debian"`). **Required.** |
| `variant` | `"minbase"` | Bootstrap variant |
| `mode` | `"fakechroot"` | Execution mode |

#### Metadata freshness and cache cleanup

For DNF and Zypper, set `refresh: "true"` under `layer.manager.options` to force
fresh metadata in the layer that needs it. APT already runs `apt-get update`
before every install step. mmdebstrap fetches fresh lists while bootstrapping
and [removes package lists and APT caches by default](https://manpages.debian.org/bookworm/mmdebstrap/mmdebstrap.1.en.html#cleanup),
so it needs neither option.

Enable `clean: "true"` for DNF, Zypper, or APT in **each layer** whose install
caches should be discarded:

```yaml
layer:
  manager:
    name: dnf
    options:
      releasever: "9"
      refresh: "true"
      clean: "true"
  actions:
    install:
      packages: [bash, coreutils]
```

Cleanup runs once after the layer's generated install commands succeed and
before custom commands and image publication. This prevents caches created by
that install step from entering its OCI layer. It cannot reclaim bytes already
stored in parent layers, and custom commands that install more packages must
clean their own caches. Cleanup does not remove installed packages or their
package database. These options default to `"false"`; enabling cleanup trades
cache reuse for smaller layers. A cleanup failure fails the build.

### `layer.repos`

```yaml
  repos:
    - path: /etc/yum.repos.d/my-repo.repo
      content: |                                  # Inline content (preferred)
        [my-repo]
        name=My Repository
        baseurl=https://...
        gpgcheck=1
        gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-myrepo
      gpg: https://example.com/RPM-GPG-KEY-myrepo  # Automatic GPG key import
    - path: /etc/yum.repos.d/other.repo
      src: ./local-file.repo                       # Copy from local file
    - path: /etc/yum.repos.d/remote.repo
      url: https://example.com/repo.repo           # Download from URL
```

Use exactly one of `content`, `src`, or `url` per entry.

#### GPG key import

The optional `gpg` field fetches a key over HTTP (60-second timeout, cancellable) and installs it in the backend's trust store:

- **RPM-based (dnf, zypper):** imported via `rpm --import`
- **APT-based (apt, mmdebstrap):** dearmored if ASCII-armored and placed in `/etc/apt/trusted.gpg.d/<name>.gpg`, where `<name>` is derived from the repo file's basename (e.g. `/etc/apt/sources.list.d/toolchain.sources` → `/etc/apt/trusted.gpg.d/toolchain.gpg`). Each repo gets its own keyring file, so multiple apt repos with separate `gpg:` keys no longer overwrite one another. Because the key lands in `trusted.gpg.d` it is trusted globally, so a plain deb822 stanza needs no `Signed-By:` line — supplying `gpg:` is enough.
- **Scratch builds:** the trust store under the new root filesystem is targeted on the host
- **Parent builds:** the key is placed inside the container

The user-supplied URL is **never** interpolated into a shell command — the fetch happens in Go and the backend only sees a local file path. Per-repo key import failures are logged as warnings; the build continues so a repo that works without GPG (or whose key the user has installed by other means) is not blocked.

If `gpg` is omitted you must either set `gpgcheck=0` in the repo config or install the key out-of-band.

### `layer.files`

```yaml
  files:
    - path: /etc/custom-config
      content: |                  # Inline content
        key=value
    - path: /usr/local/bin/script.sh
      src: ./scripts/script.sh    # Copy from local file
      mode: "0755"                # Optional: octal permissions
    - path: /etc/downloaded-config
      url: https://example.com/config
      mode: "0644"
```

- `path` (required): destination path in the image
- `content` | `src` | `url` (required, pick one): file source
- `mode` (optional): file permissions in octal (e.g. `"0755"`, `"0644"`)

### `layer.directories`

Recursively copy a host directory tree into the image in a single buildah operation. Use this instead of declaring every file under `layer.files` when you have a stage directory, a roles tree, or any payload with more than a handful of files.

```yaml
  directories:
    - path: /opt/myapp                # destination dir in the image (required)
      src: ./build/myapp              # host directory (required)
      mode: "0755"                    # optional, uniform mode (see notes)
      owner: "1000:1000"              # optional, "uid:gid" or "user:group"
      preserve_ownership: false       # optional, mutually exclusive with owner
      contents_only: true             # optional, default true (see notes)
      excludes:                       # optional, .containerignore-style patterns
        - "*.tmp"
        - cache
```

Fields:

- `path` (required): destination directory in the image
- `src` (required): host directory; relative paths resolve against the current working directory (same as `ansible.playbook`), not the config file's location
- `mode` (optional): octal permission string. **Applied uniformly to files and directories** — buildah doesn't expose separate file/dir modes through its public `Add` API. Omit `mode` to preserve host permissions as-is; if you need different modes for files vs directories, set them on the host before referencing the tree
- `owner` (optional): `"uid:gid"` or `"user:group"`. Applied to every copied entry
- `preserve_ownership` (optional, default `false`): when `true`, keep the host's UID/GID instead of buildah's default of resetting to `0:0`. Has no effect when `owner` is set, and validation rejects setting both
- `contents_only` (optional, default `true`): true copies `src/.` into `path` (matches `cp -a src/. dest/`); false copies `src` itself as a subdirectory under `path` (matches Dockerfile `COPY src dest/` semantics)
- `excludes` (optional): list of `.containerignore`-style patterns. Evaluated by the same matcher buildah uses internally, so the cache hash and the actual copy see the same file set. Common patterns: `"*.tmp"`, `cache`, `build/`
**Caching:** the layer tag hash includes the contents and structure of `src` (filtered by `excludes`), plus host modes when `mode` is unset and host ownership when `preserve_ownership` is true and `owner` is empty. Editing a file under `src` invalidates the cache and triggers a rebuild; editing an excluded file does not. Mtimes are deliberately ignored so a fresh `git clone` doesn't invalidate every cache.
- `exclude_from_tag` (optional, default `false`): Exclude the directory from the tag hash calculation while still copying the directory to the image.

**`.git` is always excluded**, from both the copy and the tag, as if `"**/.git"` were the first entry in `excludes`. Git bookkeeping is per-checkout state rather than source: the index and reflogs are rewritten by every clone, fetch, and checkout, so hashing them would hand you a new tag and a rebuild with no source change behind it. Everything alongside it — `.gitignore`, `.gitkeep`, `.gitmodules`, `.gitattributes` — is content and is copied and hashed normally.

The default matters most when `src` is **vendored as a submodule**. `.git` takes a different shape depending on how the tree was obtained — a pointer file naming the submodule's path inside the superproject, a real directory for a standalone clone, nothing at all for a release tarball — so hashing it splits one tree into three tags, and a developer's checkout, CI's recursive clone, and a downstream consumer each rebuild the same bytes under a different name. Excluding it collapses those to one tag. Relocating the submodule within its superproject rewrites the pointer, and that no longer moves the tag either.

Two side benefits: the image doesn't carry a `.git` pointer dangling at a path that doesn't exist inside the container, and a CI clone's `.git/config` — which on GitHub Actions holds a credential in `http.<url>.extraheader` — can't end up in a published image.

There is no opt-out, on the same terms as ansible's roles and inventory trees (see [Ansible content and the tag](#ansible-content-and-the-tag)). `excludes` cannot serve as one — it only subtracts — and a `"!.git"` negation is worse than no escape hatch: buildah would re-include the tree while the tag hasher still skips it, leaving the tag covering less than the image, the one direction that ships stale content. If you have a build that genuinely needs git metadata inside the image, open an issue; that is a config field worth adding on a real use case rather than on speculation.

**URL/tarball sources are not supported** — use `layer.files` with a `url:` if you need to drop a downloaded archive, then extract it via a `command:` step.

### `layer.actions`

```yaml
  actions:
    install:
      pre_install:                # Commands to run before packages are installed
        - run: 'subscription-manager refresh'
      packages:                   # Individual packages
        - vim
        - wget
      groups:                     # Package groups (DNF only)
        - Development Tools
      modules:                    # DNF modules (DNF only)
        - name: nodejs
          stream: "18"
          action: install         # enable | install | disable
      remove_packages:            # Packages to remove
        - kernel-debug
        - man-pages
        - linux-firmware
    commands:
      - run: systemctl enable myservice    # Single command, runs inside 'bash -c'
      - script: |                          # Multi-line script
          #!/bin/bash
          echo "Setting up..."
          dnf clean all
      - run: '/usr/local/bin/mycmd.sh'     # Command with mount
        mounts:
          - source: /var/lib/sss
            destination: /var/lib/sss
            readonly: false
            options:
              - z
```

#### Package removal

`remove_packages` runs after the install step and is useful for trimming debug packages, docs, unused firmware, and build tools.

- RPM-based systems (dnf, zypper) use `rpm -e --nodeps`
- Debian-based systems (apt, mmdebstrap) use `dpkg --remove --force-depends`
- For **scratch builds** the command runs on the host targeting the mounted root (e.g. `rpm --root <mount> -e --nodeps …`), because a freshly-bootstrapped scratch root may not yet be able to exec the package manager
- For **parent builds** it runs inside the container
- **Failures fail the build.** A common mistake is listing a package that isn't installed — the package manager returns non-zero and the build stops. List only packages you know are present after the install step.

Minimal-image example:

```yaml
layer:
  manager:
    name: dnf
    options:
      install-weak-deps: "false"
  actions:
    install:
      groups:
        - Minimal Install
      packages:
        - kernel
        - systemd
      remove_packages:
        - kernel-debug
        - kernel-debug-core
        - man-db
        - man-pages
        - linux-firmware
        - dracut-config-rescue
```

### `layer.openscap` (optional)

Security compliance scanning and vulnerability assessment.

```yaml
layer:
  openscap:
    install_scap: true          # Install the oscap scanner + SCAP Security Guide content + bzip2.
                                # RPM distros: openscap-utils, scap-security-guide, bzip2.
                                # Debian/Ubuntu: openscap-utils, bzip2, ssg-base, ssg-debian, ssg-debderived
                                # (Debian splits the SSG content into ssg-* packages).

    scap_benchmark: true        # Run XCCDF security benchmark scan
    profile: "xccdf_org.ssgproject.content_profile_stig"
    benchmark_path: "/usr/share/xml/scap/ssg/content/ssg-rl9-ds.xml"

    oval_eval: true             # Run OVAL vulnerability evaluation
    oval_url: "https://www.redhat.com/security/data/oval/v2/RHEL9/rhel-9.oval.xml.bz2"

    # Optional: custom result paths (defaults shown)
    results_path: "/root/scan.xml"
    remediate_path: "/root/remediate.sh"
    oval_result_path: "/root/vulnerabilities.xml"
```

Features:
- **XCCDF benchmarks** — test against profiles like DISA STIG, CIS, PCI-DSS
- **OVAL evaluations** — check for known CVEs in installed packages
- **Remediation scripts** — generate scripts to fix findings
- **Compliance reports** — detailed XML saved in the container

Common SCAP profiles:
- `xccdf_org.ssgproject.content_profile_stig` — DISA STIG (DoD requirements)
- `xccdf_org.ssgproject.content_profile_cis` — CIS Benchmarks
- `xccdf_org.ssgproject.content_profile_pci-dss` — PCI-DSS compliance
- `xccdf_org.ssgproject.content_profile_ospp` — OSPP / Common Criteria

List available profiles inside the build: `oscap info /usr/share/xml/scap/ssg/content/ssg-rl9-ds.xml`.

## `publish`

One or more publish targets. Each runs after a successful build.

```yaml
publish:
  - type: local                # Commit to local container storage

  - type: squashfs             # Create SquashFS image
    path: /output/images       # Output directory; file is written as
                               # <meta.name>-<meta.tags[0]>.squashfs (single-arch)
                               # <meta.name>-<meta.tags[0]>-<arch>.squashfs (multi-arch)
    promote-only: true         # Optional: destination only; build never writes here

  - type: registry             # Push to container registry
    url: registry.example.com/myorg
    tls-verify: false          # Optional: disable TLS verification

  - type: s3                   # Upload boot artifacts to S3-compatible storage
    url: https://s3.example.com
    bucket: boot-images
    prefix: compute/
    promote-only: true         # Optional: destination only; build never writes here
    promote-squashfs: false    # Optional: skip SquashFS during `promote --to s3` (default: true)
    include-kernel-version: false  # Optional: include kernel version in boot artifact names (default: false)
    stage-prefix: staging/compute/  # Optional (promote-only only): build stages artifacts here for promote to copy
    access-env: S3_ACCESS      # Optional: env var holding the access key (default S3_ACCESS)
    secret-env: S3_SECRET      # Optional: env var holding the secret key (default S3_SECRET)
```

S3 publishing reads credentials from the environment variables named by `access-env` and `secret-env`, which default to `S3_ACCESS` and `S3_SECRET`. Give each block for a different S3 service its own pair:

```yaml
publish:
  - type: s3
    url: https://s3-a.example.com
    bucket: boot-images
    prefix: compute/
  - type: s3
    url: https://s3-b.example.com
    bucket: boot-images
    prefix: compute/
    access-env: S3_B_ACCESS
    secret-env: S3_B_SECRET
```

When a layer publishes to several S3 services, the SquashFS is built once and uploaded to each.

Published S3 objects are never overwritten: hosts mount them directly. Each object records the tag it was built from (`source-tag` metadata); a publish leaves objects already holding the same tag in place and fails, before writing anything, if any holds something else. Only [staged](#stage-prefix) artifacts may be replaced. See [promote](promote.md#s3-releases-are-never-overwritten).

### `promote-only`

`promote-only: true` marks a block as a destination *descriptor* rather than a build-time action: `build` skips it entirely, but [`promote`](promote.md) uses it as a target.

Use it when OCI is your build medium and S3 is only how nodes boot: every rebuild pushes to the registry, but S3 artifacts are wanted only for an actual release. Marking the s3 block `promote-only` records the bucket/prefix `promote` needs to compute object keys, without uploading a rootfs on every build:

```yaml
publish:
  - type: registry             # build pushes here on every rebuild
    url: registry.example/openchami
  - type: s3                   # only `promote --to s3` writes here
    url: https://s3.example.com
    bucket: boot-images
    prefix: compute/
    promote-only: true
  - type: squashfs             # only `promote --to squashfs` writes here
    path: /output/images
    promote-only: true
```

Defaults to `false`, so existing configs keep publishing at build time. If filtering leaves a layer with no build-time targets, it falls back to `local` (same as declaring none) so child layers still have a parent image to build on.

### `stage-prefix`

Without staging, `promote --to s3` has to pull the image, mount it, and rebuild the SquashFS for every layer it releases — slow for large images, and repeated on every release. `stage-prefix` moves that work into the build, which already has the rootfs mounted:

```yaml
publish:
  - type: registry
    url: registry.example/openchami
  - type: s3
    url: https://s3.example.com
    bucket: boot-images
    prefix: compute/               # release artifacts: compute/<release>/<arch>/...
    promote-only: true
    stage-prefix: staging/compute/ # build writes staging/compute/<content-tag>/<arch>/...
```

`build` uploads the boot artifacts under `<stage-prefix><tag>/<arch>/`, in the same layout and bucket, after the regular publishers succeed. `promote --to s3` then server-side copies them to the release keys: nothing is pulled, re-packaged, or sent through the host running `promote`, and the release holds exactly the artifacts the build produced. When the staged set is missing or incomplete, `promote` falls back to materializing from the registry.

Staging is best-effort:

- A failed stage warns rather than failing the build, and deletes what it left so `promote` can't copy an older build's artifacts instead.
- Staging isn't part of `--skip-if-exists`: an image already in the registry is skipped even if it was never staged, and `promote` falls back for it.
- If a block's credentials (see `access-env`/`secret-env`) aren't set, `build` warns and doesn't stage to it. That keeps builds working in CI pipelines that withhold S3 credentials (e.g. unprotected merge request pipelines).

`stage-prefix` requires `promote-only: true` (a block `build` already writes to holds the content-tagged artifacts itself), and must differ from `prefix`. Staged artifacts accumulate one set per built content tag, so put the staging prefix under a bucket lifecycle rule that expires old objects.

The S3 publisher extracts the rootfs (SquashFS), kernel, and initramfs and uploads them as a self-contained directory per tag:

```
<prefix><tag>/<arch>/rootfs.squashfs
<prefix><tag>/<arch>/vmlinuz
<prefix><tag>/<arch>/initramfs.img
```

`<tag>` is `meta.tags[0]` (the content tag in a manifest build). The `<arch>` segment is present for multi-arch manifest builds and omitted otherwise. The same layout is produced whether an image reaches S3 via a build-time `s3` publish block or via [`promote --to s3`](promote.md).

All three objects have fixed, generic names. The publisher picks the image's kernel from `/boot` (`vmlinuz-<kver>`, `Image-<kver>` on SUSE aarch64, or an uncompressed `vmlinux-<kver>`) and uploads it as `vmlinuz`, and uploads its initramfs as `initramfs.img` whatever the distro calls it (`initramfs-<kver>.img` on RHEL / Rocky / Fedora, `initrd-<kver>` or `initrd.img-<kver>` on Debian / Ubuntu). Each tag gets its own directory, so the path identifies the image and consumers don't need to know the kernel version to find its boot files. The fixed `rootfs.squashfs` name also matters for `--skip-if-exists` and `promote`, which probe it before any image is pulled or mounted, so its key has to be derivable from `prefix`/`tag`/`arch` alone.

### `promote-squashfs` (S3 only)

`promote-squashfs: false` on an S3 publish block skips the SquashFS materialization
during `promote --to s3`. Only the kernel and initramfs are uploaded; the
`rootfs.squashfs` file is omitted.

Use this when S3 is only for network boot (PXE) and you handle SquashFS
distribution separately — for example, via a distinct `promote --to squashfs`
step that writes a local filesystem image. This avoids storing duplicate rootfs
data in S3 and speeds up the S3 promotion.

```yaml
publish:
  - type: s3
    url: https://s3.amazonaws.com
    bucket: boot-images
    prefix: compute/
    promote-only: true
    promote-squashfs: false
```

Defaults to `true`, so existing configs that promote to S3 continue to upload
all three artifacts (rootfs/kernel/initramfs).

### `include-kernel-version` (S3 only, promote-time only)

`include-kernel-version: true` on an S3 publish block includes the kernel version
in the boot artifact file names during **promotion**. When enabled, the kernel
and initramfs are uploaded as:

```
<prefix><tag>/<arch>/vmlinuz-<kernel-version>
<prefix><tag>/<arch>/initramfs-<kernel-version>.img
```

Instead of the generic names (`vmlinuz`, `initramfs.img`), the files carry the
actual kernel version (e.g., `vmlinuz-5.14.0-427.el9.x86_64`,
`initramfs-5.14.0-427.el9.x86_64.img`).

Use this when you need to distinguish multiple images with the same release tag
but different kernels, or when external tooling requires the kernel version in
the artifact names.

```yaml
publish:
  - type: s3
    url: https://s3.amazonaws.com
    bucket: boot-images
    prefix: compute/
    include-kernel-version: true
    promote-only: true
```

**Promote-only:** This option only affects `promote --to s3`. During build-time
S3 publishing, the kernel version is not yet known when existence checks run, so
`--skip-if-exists` cannot work with this option enabled. If you combine
`include-kernel-version: true` with `promote-squashfs: false`, build-time
existence checks will always report "not found" and force a rebuild on every run.
For this reason, `include-kernel-version` is typically used with `promote-only:
true` to limit its impact to the promotion step.

Defaults to `false`, so existing configs keep using the generic names where the
tag's directory already identifies the image.

## Manifests

A **manifest** is a YAML file that describes a DAG of layers. Each layer references a config file (of the shape above) and declares which other layers it depends on. `image-thrillhouse` computes a deterministic hash tag for each layer, so a child layer's `from:` can pin the exact parent it was built against via `{{ .parent_tag }}` — no manual tag bookkeeping.

The tag is a truncated (128-bit) sha256 over the layer's **rendered** config — the template after applying var files, CLI `--var` overrides, and computed vars — plus the contents of any `src:` files/repos and `directories` trees the rendered config references, referenced URLs, the ansible content any `ansible:` command references, and the tags of the layer's direct parents (which chain the full ancestry, so any change in an ancestor produces a new tag for every descendant).

Because the hash covers the render's *output*, a variable participates in a layer's tag exactly when the layer's rendered config consumes it:

- Editing a var file key (or comment) that no template references does **not** change any tag — no spurious rebuilds when a shared var file changes for someone else's layer.
- Two builds differing in a `--var` the template consumes get distinct tags (important with `--skip-if-exists`); a `--var` nothing references leaves tags unchanged, which is correct — the images are identical.
- Templated `src:` paths (e.g. `src: "{{ .payload_dir }}/foo"`) resolve before hashing, so edits to the referenced file's contents change the tag like any literal `src:`.
- `src:` entries inside an active `{{ if }}`/`{{ range }}` block are resolved and content-hashed like any other. A branch that renders to nothing contributes nothing to the hash — flipping the condition changes the rendered output, and therefore the tag.

### Ansible content and the tag

An `ansible:` command's playbook, roles tree, and inventory are bind-mounted at run time rather than committed into the layer, but they decide what the build does — so they feed the tag like any `src:` file. Editing a role, a playbook task, or an inventory host produces a new tag and a rebuild.

Granularity is coarse on purpose: the **entire** roles tree is hashed, not just the roles a playbook reaches. Narrowing it would mean reimplementing ansible's own resolution (`include_role`, roles depending on roles, dynamic includes), and guessing wrong there would reuse a stale image. So an unrelated role edit can trigger a rebuild — the cost of never shipping a stale one. If a roles tree is large enough for that to hurt, split it so unrelated layers point at different roles directories.

Two details worth knowing:

- **Version-control metadata is excluded.** `.git` is skipped anywhere in a hashed roles or inventory tree, the same default [`layer.directories`](#layerdirectories) applies, and for the same reason: it is per-checkout state, not content. Roles vendored as **submodules** are hashed normally — the working tree is what counts, and the submodule's `.git` pointer file is the only thing dropped. Unlike `layer.directories` there is no opt-out here, and there are no user-facing `excludes` either: ansible demonstrably ignores `.git`, but nothing says it ignores an arbitrary pattern, and an exclude that drops a role the playbook does run would under-hash the layer.
- **The paths must exist where tags are computed.** Playbook and inventory paths resolve against the working directory, same as during a build, and a missing one fails tag computation — including for commands like `promote` that compute tags without building. A missing roles directory is not an error: the build skips the mount in that case, so the tag skips it too.

Since `{{ .tag }}` is the layer's own hash, it can't feed its own computation: the hash-input render binds it to a fixed sentinel, and the real value is substituted for the actual build render. It's the only variable the two renders differ on.

Manifests replace the pattern of hand-writing one config per (distro × arch) with a single template plus per-arch var files.

Once a layer's content-tagged image has been built and tested, give it a human-readable release tag with [`promote`](promote.md) — it retags the tested image in place, no rebuild.

### Minimal example

```yaml
# tests/manifests/rocky.yaml
layers:
  - name: rocky-base
    config: ../rocky/templates/rocky-base.yaml
    var_files:
      - ../rocky/templates/x86_64.yaml
  - name: rocky-compute
    config: ../rocky/templates/rocky-compute.yaml
    var_files:
      - ../rocky/templates/x86_64.yaml
    depends_on:
      - rocky-base
```

Fields:

- `name` (required): unique identifier for the layer within the manifest.
- `config` (required): path to the layer's config file. Relative paths resolve against the manifest's directory.
- `var_files` (optional): var files applied when rendering `config`.
- `depends_on` (optional): logical layer names this layer builds on top of.

Build a specific layer:

```bash
image-thrillhouse build --manifest tests/manifests/rocky.yaml --layer rocky-compute
```

### Multi-arch manifests

Declare an `architectures:` block at the top of the manifest and each `layers[]` entry expands into one concrete build per arch it targets. The same template is reused across arches; per-arch differences (repo URLs, arch-only packages, etc.) live in the arch var files.

```yaml
# tests/manifests/rocky-multiarch.yaml
architectures:
  - name: x86_64
    var_files: [../rocky/templates/x86_64.yaml]
  - name: aarch64
    var_files: [../rocky/templates/aarch64.yaml]

layers:
  - name: rocky-base
    config: ../rocky/templates/rocky-base.yaml
  - name: rocky-compute
    config: ../rocky/templates/rocky-compute.yaml
    depends_on:
      - rocky-base
```

This expands to four concrete build targets — `rocky-base-x86_64`, `rocky-base-aarch64`, `rocky-compute-x86_64`, `rocky-compute-aarch64` — with `depends_on` rewired so each child pins its same-arch parent.

Build a specific expansion by naming the **logical** layer and passing `--arch`:

```bash
image-thrillhouse build --manifest tests/manifests/rocky-multiarch.yaml \
  --layer rocky-compute --arch aarch64
```

`--arch` defaults to the host arch when omitted (`amd64` → `x86_64`, `arm64` → `aarch64`, `386` → `i386`, other values pass through).

### Restricting a layer to a subset of arches

Some packages only exist for one arch, or a whole layer might not make sense on every target. Add `arches:` to opt a layer into a subset of the manifest's declared architectures:

```yaml
layers:
  - name: base
    config: base.yaml
  - name: hpc-tuning
    config: hpc-tuning.yaml
    arches: [x86_64]       # skip aarch64 entirely
    depends_on: [base]
```

Rules:

- `arches:` values must be a subset of the manifest's `architectures[]` names.
- A layer that builds for arch `A` cannot depend on a layer that doesn't. If `hpc-tuning` above tried to depend on an `aarch64`-only parent, `image-thrillhouse` would refuse to load the manifest and tell you which arches to reconcile.
- `arches:` outside a manifest that has an `architectures:` block is an error — the field only makes sense with expansion.

For **per-package** arch differences (as opposed to whole layers), keep one shared template and let the arch var files supply an arch-specific package list — the template references e.g. `{{ .extra_packages }}` and each arch var file defines its own list.

### Template variables injected by manifests

When rendering a manifest layer's config, `image-thrillhouse` injects the following into the template's variable scope. These take precedence over CLI vars and var files.

| Variable | Value |
| --- | --- |
| `tag` | This layer's computed hash. Use in `meta.tags`. |
| `arch` | This layer's arch name (multi-arch manifests only). |
| `<parent>_tag` | Each direct parent's hash, keyed by the parent's **logical** name (hyphens → underscores). |
| `parent_tag` | Alias for the one parent's hash when the layer has exactly one direct parent. |

A multi-arch template can stay arch-agnostic by using `parent_tag` (or `{{ .rocky_base_tag }}`) — both resolve to the same-arch parent for whichever arch is being built.

```yaml
# rocky-compute.yaml — used unchanged across arches
meta:
  name: rocky-compute
  tags: ["{{ .arch }}-{{ .tag }}"]
  from: localhost/rocky-base:{{ .parent_tag }}
```

### CLI

```
image-thrillhouse build|validate|render \
  --manifest <path> \
  --layer <logical-name> \
  [--arch <arch>]           # required for multi-arch, defaults to host
  [--var-file <path>] [--var key=value]
  [--skip-if-exists]        # build only; skip when publishers report the image exists
  [--prune-parent]          # build only; drop the base image afterwards if this run pulled it
```

- `--layer` names a **logical** layer. In a multi-arch manifest, passing a concrete arch-suffixed name is rejected — the error message will point at the correct `--layer + --arch` pair.
- `--config` and `--manifest` are mutually exclusive.
- `--arch` requires `--manifest`.

### Var precedence

When rendering a manifest layer, values from multiple sources are merged — highest wins:

1. Manifest-computed vars (`tag`, `arch`, `parent_tag`, `<parent>_tag`).
2. CLI `--var key=value`.
3. CLI `--var-file`.
4. Layer `var_files`.
5. Architecture `var_files`.

This lets a shared template default arch values in `architectures[].var_files`, override for a specific layer in `layers[].var_files`, and pin ad-hoc values at the CLI without editing the manifest.

**Undefined variables are a hard error.** Rendering fails loudly if a template references a key that none of the sources above provides — a missing variable silently rendering to nothing (e.g. an empty repo `baseurl`) would ship a broken image. Every `{{ .foo }}` a template uses must be defined somewhere. For a genuinely optional list, declare it as an empty list (`foo: []`) and guard it with `{{ range .foo }}…{{ else }}…{{ end }}`; to branch on optional presence without a hard field access, use `{{ if index . "foo" }}`.

### Example manifests

- [`tests/manifests/rocky.yaml`](../tests/manifests/rocky.yaml) — minimal single-arch DAG (dnf).
- [`tests/manifests/bookworm.yaml`](../tests/manifests/bookworm.yaml) — Debian single-arch (mmdebstrap + apt).
- [`tests/manifests/rocky-multiarch.yaml`](../tests/manifests/rocky-multiarch.yaml) — Rocky with `architectures:` expansion.
- [`tests/manifests/suse-multiarch.yaml`](../tests/manifests/suse-multiarch.yaml) — openSUSE Leap multi-arch (zypper).
- [`tests/manifests/cross-backend.yaml`](../tests/manifests/cross-backend.yaml) — three roots (apt/dnf/zypper) in one manifest.
