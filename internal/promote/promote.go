// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

// Package promote re-tags already-built, already-tested artifacts under
// human-readable release tags without rebuilding them.
//
// A release tag must point at the exact bytes that were tested, so promotion
// is always a copy or re-projection of published content — never a build.
//
//   - RetagRegistry (OCI -> OCI): a manifest copy of one content-tagged image to
//     a release tag in the same repository. The blobs already exist, so it writes
//     only a new tag. Multi-arch is this applied once per arch (each arch has its
//     own repo, e.g. <image>-x86_64 / <image>-aarch64), driven by the caller.
//
//   - MaterializeToS3 (OCI -> S3): pull the content-tagged image, mount it, and
//     project it into S3 boot artifacts (rootfs/kernel/initramfs) under the
//     release tag via the S3 publisher. A re-package of tested bytes, not a build.
//
//   - CopyStagedToS3 (S3 -> S3): when the build staged the image's boot artifacts
//     (see config.Publish.StagePrefix), server-side copy them to the release keys.
//     These are the artifacts the build itself produced, so nothing is pulled,
//     re-packaged or sent through the host running promote.
package promote

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/openchami/image-thrillhouse/internal/buildah"
	"github.com/openchami/image-thrillhouse/internal/config"
	"github.com/openchami/image-thrillhouse/internal/container"
	"github.com/openchami/image-thrillhouse/internal/publisher"
	"github.com/openchami/image-thrillhouse/internal/publisher/registry"
	s3pub "github.com/openchami/image-thrillhouse/internal/publisher/s3"
)

// RegistrySource identifies a tested artifact already published to an OCI
// registry under its content-addressed tag — the thing a promotion copies FROM.
type RegistrySource struct {
	URL       string // registry URL prefix (e.g. "registry.io/openchami")
	Name      string // image name (meta.name)
	Tag       string // content-addressed tag to promote from
	TLSVerify bool
}

// RefWithTag returns the fully-qualified reference for this source's registry
// and name under an arbitrary tag, matching the format the registry publisher
// pushes to: <url>/<name>:<tag>. Keeping this construction in one place is what
// stops the promote path and the publish path from drifting on how a reference
// is spelled.
func (s RegistrySource) RefWithTag(tag string) string {
	return fmt.Sprintf("%s/%s:%s", s.URL, s.Name, tag)
}

// Ref returns the source reference under its content tag.
func (s RegistrySource) Ref() string {
	return s.RefWithTag(s.Tag)
}

// FindPublish returns the first publish block of the given type, or an error if
// none is present. Used where promotion needs the layer's canonical artifact
// store rather than a fan-out set: an OCI->S3 materialization has to pull from
// exactly one registry, and a layer selected for promotion that lacks one is a
// hard failure, not a silent skip — a mis-tagged manifest should fail loud.
func FindPublish(publishes []config.Publish, typ string) (config.Publish, error) {
	if blocks := FindPublishAll(publishes, typ); len(blocks) > 0 {
		return blocks[0], nil
	}
	return config.Publish{}, fmt.Errorf("layer config has no %q publish block", typ)
}

// FindPublishAll returns every publish block of the given type, in manifest
// order — the destinations a single promotion fans out to. An empty result
// means the type is not configured for this layer, which callers treat as a
// skip rather than an error; that is what keeps `--to registry --to s3` working
// against a layer that only publishes to a registry.
//
// Blocks that are field-for-field identical are collapsed to one. Duplicates
// name the same destination, so promoting to both would write the same bytes
// twice and, for a registry, trip the release-tag collision check on what is
// really just redundant config.
func FindPublishAll(publishes []config.Publish, typ string) []config.Publish {
	var out []config.Publish
	seen := make(map[publishKey]struct{}, len(publishes))
	for _, p := range publishes {
		if p.Type != typ {
			continue
		}
		key := keyFor(p)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, p)
	}
	return out
}

// publishKey is a comparable identity for a publish block. It exists because
// config.Publish carries a *bool, whose pointer identity would make two blocks
// spelling the same destination look distinct.
type publishKey struct {
	typ, url, bucket, prefix, path string
	stagePrefix                    string
	accessEnv, secretEnv           string
	tlsVerify                      string // "", "true", "false" — unset is its own value
	promoteOnly                    bool
}

func keyFor(p config.Publish) publishKey {
	k := publishKey{
		typ:         p.Type,
		url:         p.URL,
		bucket:      p.Bucket,
		prefix:      p.Prefix,
		path:        p.Path,
		stagePrefix: p.StagePrefix,
		accessEnv:   p.AccessEnv,
		secretEnv:   p.SecretEnv,
		promoteOnly: p.PromoteOnly,
	}
	if p.TLSVerify != nil {
		k.tlsVerify = fmt.Sprintf("%t", *p.TLSVerify)
	}
	return k
}

// RetagRegistry promotes a registry artifact to a release tag in the same
// repository (OCI -> OCI). It is a manifest copy from the content tag to the
// release tag: the blobs already exist at the destination, so only a new tag is
// written — the exact tested bytes under a human-readable name, never a rebuild.
//
// When force is false and the release tag already exists, it fails rather than
// overwriting.
func RetagRegistry(ctx context.Context, src RegistrySource, release string, force bool) error {
	srcRef := src.Ref()
	dstRef := src.RefWithTag(release)
	log := slog.With("component", "promote", "source", srcRef, "dest", dstRef)

	if !force {
		exists, err := registry.RefExists(ctx, dstRef, src.TLSVerify)
		if err != nil {
			return fmt.Errorf("check destination %s: %w", dstRef, err)
		}
		if exists {
			return fmt.Errorf("release tag %s already exists (use --force to overwrite)", dstRef)
		}
	}

	log.Info("retagging registry image")
	if err := registry.Copy(ctx, srcRef, dstRef, src.TLSVerify); err != nil {
		return err
	}
	log.Info("retagged registry image")
	return nil
}

// MaterializeToS3 projects a registry image into S3 boot artifacts under a
// release tag, at every destination in dsts. It pulls the content-tagged image
// once, mounts its rootfs, and runs each S3 publisher's extraction (SquashFS +
// kernel + initramfs) unchanged — a re-package of already-tested bytes, never a
// rebuild. Give the publishers a shared s3.SquashCache to build the SquashFS
// once for all of them.
//
// Each dst is a constructed S3 publisher carrying the target bucket/prefix/arch
// and credentials; name is passed through to Publish; release is the tag the S3
// object layout is keyed under. Labels are nil — the S3 publisher does not apply
// OCI labels. Whether each includes the SquashFS image is controlled by its
// promoteSquashfs field set at construction time.
//
// When force is false, a destination where the release is already materialized
// fails rather than being overwritten — probed via the publisher's Exists
// before the (expensive) squashfs. A destination with includeKernelVersion=true
// needs the kernel version to probe the correct keys, so when any does, the
// image is pulled first to extract it.
//
// Destinations succeed or fail independently: the result holds one error per
// destination, aligned with dsts, nil for each that succeeded.
func MaterializeToS3(ctx context.Context, src RegistrySource, dsts []publisher.Publisher, name, release string, force bool) []error {
	log := slog.With("component", "promote", "source", src.Ref(), "release", release)
	errs := make([]error, len(dsts))

	// Pull + mount the tested image, at most once. NewContainer returns a
	// generic container.Container whose MountPath() is all the S3 publisher
	// needs, so it cannot tell (and does not care) that this rootfs came from a
	// registry pull rather than a fresh build.
	var c container.Container
	defer func() {
		if c != nil {
			c.Delete()
		}
	}()
	pull := func() error {
		if c != nil {
			return nil
		}
		var err error
		if c, err = buildah.NewContainer(ctx, src.Ref(), src.TLSVerify); err != nil {
			return fmt.Errorf("pull source image %s: %w", src.Ref(), err)
		}
		return nil
	}

	var kver string
	var kverErr error
	if !force && slices.ContainsFunc(dsts, includesKernelVersion) {
		if kverErr = pull(); kverErr == nil {
			if kver, kverErr = extractKernelVersion(c.MountPath()); kverErr != nil {
				kverErr = fmt.Errorf("extract kernel version: %w", kverErr)
			}
		}
	}

	pending := make([]int, 0, len(dsts))
	for i, dst := range dsts {
		if !force {
			if includesKernelVersion(dst) && kverErr != nil {
				errs[i] = kverErr
				continue
			}
			exists, err := dst.Exists(ctx, name, []string{release}, kver)
			if err != nil {
				errs[i] = fmt.Errorf("check destination: %w", err)
				continue
			}
			if exists {
				errs[i] = fmt.Errorf("release %q already materialized in s3 (use --force to overwrite)", release)
				continue
			}
		}
		pending = append(pending, i)
	}
	if len(pending) == 0 {
		return errs
	}

	log.Info("materializing registry image to s3", "destinations", len(pending))

	if err := pull(); err != nil {
		for _, i := range pending {
			errs[i] = err
		}
		return errs
	}

	for _, i := range pending {
		if err := dsts[i].Publish(ctx, c, name, []string{release}, nil); err != nil {
			errs[i] = fmt.Errorf("publish %q to s3: %w", release, err)
		}
	}

	log.Info("materialized to s3")
	return errs
}

// includesKernelVersion reports whether p is an S3 publisher with
// includeKernelVersion=true, whose keys depend on the image's kernel version.
func includesKernelVersion(p publisher.Publisher) bool {
	k, ok := p.(interface{ IncludeKernelVersion() bool })
	return ok && k.IncludeKernelVersion()
}

// extractKernelVersion reads /boot from the mounted image and returns the
// kernel version of the default kernel (or highest if no default link exists).
func extractKernelVersion(mountPath string) (string, error) {
	return s3pub.FindBootKernelVersion(mountPath)
}

// MaterializeToSquashfs projects a registry image into a local SquashFS file
// under a release tag. It pulls the content-tagged image, mounts it, and runs
// the SquashFS publisher's extraction — a re-package of already-tested bytes,
// never a rebuild.
//
// dst is a constructed SquashFS publisher carrying the target output directory;
// name is passed through to Publish; release is the tag used in the filename
// (<name>-<release>.squashfs). Labels are nil — the SquashFS publisher does not
// apply OCI labels.
//
// When force is false and the release is already materialized, it fails rather
// than overwriting — probed via the publisher's Exists before the (expensive)
// pull and squashfs.
func MaterializeToSquashfs(ctx context.Context, src RegistrySource, dst publisher.Publisher, name, release string, force bool) error {
	log := slog.With("component", "promote", "source", src.Ref(), "release", release)

	if !force {
		exists, err := dst.Exists(ctx, name, []string{release}, "")
		if err != nil {
			return fmt.Errorf("check destination: %w", err)
		}
		if exists {
			return fmt.Errorf("release %q already materialized as squashfs (use --force to overwrite)", release)
		}
	}

	log.Info("materializing registry image to squashfs")

	// Pull + mount the tested image. NewContainer returns a generic
	// container.Container whose MountPath() is all the SquashFS publisher needs,
	// so it cannot tell (and does not care) that this rootfs came from a registry
	// pull rather than a fresh build.
	c, err := buildah.NewContainer(ctx, src.Ref(), src.TLSVerify)
	if err != nil {
		return fmt.Errorf("pull source image %s: %w", src.Ref(), err)
	}
	defer c.Delete()

	if err := dst.Publish(ctx, c, name, []string{release}, nil); err != nil {
		return fmt.Errorf("publish %q to squashfs: %w", release, err)
	}

	log.Info("materialized to squashfs")
	return nil
}

// CopyStagedToS3 promotes a release from build-time staged boot artifacts:
// staged holds them under the content tag, and they are server-side copied to
// dst under the release tag. It reports false (and no error) when there is
// nothing complete to copy — staged is nil, or any of the three artifacts is
// missing under contentTag — so the caller can fall back to MaterializeToS3.
//
// staged and dst come from the same publish block, so they share an endpoint
// and credentials; a copy within one S3 service needs nothing else.
//
// When force is false and the release is already materialized, it fails rather
// than overwriting, exactly as MaterializeToS3 does.
func CopyStagedToS3(ctx context.Context, staged, dst *s3pub.S3Publisher, contentTag, release string, force bool) (bool, error) {
	if staged == nil {
		return false, nil
	}
	log := slog.With("component", "promote", "content_tag", contentTag, "release", release)

	complete, err := staged.Complete(ctx, contentTag)
	if err != nil {
		return false, fmt.Errorf("check staged artifacts: %w", err)
	}
	if !complete {
		log.Info("no complete staged artifacts; materializing from the registry")
		return false, nil
	}

	if !force {
		exists, err := dst.Exists(ctx, "", []string{release}, "")
		if err != nil {
			return false, fmt.Errorf("check destination: %w", err)
		}
		if exists {
			return false, fmt.Errorf("release %q already materialized in s3 (use --force to overwrite)", release)
		}
	}

	log.Info("copying staged artifacts to s3 release")
	if err := dst.CopyFrom(ctx, staged, contentTag, release); err != nil {
		return false, fmt.Errorf("copy staged %q to %q: %w", contentTag, release, err)
	}
	log.Info("copied staged artifacts to s3 release")
	return true, nil
}
