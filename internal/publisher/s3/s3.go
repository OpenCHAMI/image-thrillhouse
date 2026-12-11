// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

// Package s3 provides a publisher for uploading boot images to S3-compatible storage.
// This publisher creates SquashFS images and extracts kernel/initramfs for network booting.
package s3

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"golang.org/x/sync/errgroup"

	"github.com/openchami/image-thrillhouse/internal/container"
	"github.com/openchami/image-thrillhouse/internal/fsutil"
)

// S3Publisher uploads boot images to S3-compatible storage.
// It creates a SquashFS rootfs and uploads it along with the kernel and initramfs.
type S3Publisher struct {
	endpoint             string // S3 endpoint URL
	bucket               string // S3 bucket name
	prefix               string // S3 key prefix
	arch                 string // target arch for the key layout ("" omits the arch segment)
	accessKey            string // AWS access key ID
	secretKey            string // AWS secret access key
	promoteSquashfs      bool   // whether to include SquashFS during promote (default: true)
	includeKernelVersion bool   // whether to include kernel version in file names (default: false)

	squash    *SquashCache // shared SquashFS builds; nil builds a private one per Publish
	overwrite bool         // scratch area (staging): existing objects may be replaced
}

// sourceTagMeta is the object metadata key recording the content tag an
// artifact was produced from. It is how a write tells an object it would merely
// rewrite (same source: skip it) from one it would replace (refuse).
const sourceTagMeta = "source-tag"

// ErrOverwrite is returned rather than replacing a published object. Hosts
// mount published images directly, often over NFS, where replacing a file in
// use is not reliably safe; a published object is never overwritten.
var ErrOverwrite = errors.New("refusing to overwrite published s3 object")

// AllowOverwrite marks this publisher as writing a scratch area — the staging
// prefix — whose objects nothing mounts, so they may be replaced and discarded.
// Every other publisher refuses to overwrite. It returns s for chaining.
func (s *S3Publisher) AllowOverwrite() *S3Publisher {
	s.overwrite = true
	return s
}

// New creates a new S3Publisher with the specified configuration.
// Credentials are typically provided via environment variables S3_ACCESS and S3_SECRET.
//
// Parameters:
//   - endpoint: S3 endpoint URL (e.g., "https://s3.amazonaws.com" or custom S3 service)
//   - bucket: S3 bucket name
//   - prefix: Key prefix for uploaded objects (e.g., "compute/")
//   - arch: target architecture for the key layout (e.g. "x86_64"); "" omits the
//     arch path segment (single-arch / non-manifest builds)
//   - accessKey: AWS access key ID or S3-compatible access key
//   - secretKey: AWS secret access key or S3-compatible secret
//   - promoteSquashfs: whether to include SquashFS during promote (default: true)
//   - includeKernelVersion: whether to include kernel version in file names (default: false)
func New(endpoint, bucket, prefix, arch, accessKey, secretKey string, promoteSquashfs bool, includeKernelVersion bool) *S3Publisher {
	return &S3Publisher{
		endpoint:             endpoint,
		bucket:               bucket,
		prefix:               prefix,
		arch:                 arch,
		accessKey:            accessKey,
		secretKey:            secretKey,
		promoteSquashfs:      promoteSquashfs,
		includeKernelVersion: includeKernelVersion,
	}
}

// IncludeKernelVersion reports whether this publisher uses versioned kernel
// file names (vmlinuz-<kver>, initramfs-<kver>.img).
func (s *S3Publisher) IncludeKernelVersion() bool {
	return s.includeKernelVersion
}

// FindBootKernelVersion extracts the kernel version from a mounted image rootfs.
// It returns the kernel version of the default kernel (via /vmlinuz or /boot/vmlinuz
// symlinks) or the highest kernel version if no default link exists.
func FindBootKernelVersion(mountPath string) (string, error) {
	// Create a temporary S3Publisher to reuse its findBootInitramfs logic
	pub := &S3Publisher{}
	_, _, kver, err := pub.findBootInitramfs(mountPath)
	return kver, err
}

// WithSquashCache has Publish take its SquashFS from c, so several publishers
// writing the same container (several S3 services, or a publisher plus a
// stager) build it once. It returns s for chaining.
func (s *S3Publisher) WithSquashCache(c *SquashCache) *S3Publisher {
	s.squash = c
	return s
}

// SquashCache builds each mounted rootfs's SquashFS once and hands the same
// file to every publisher that asks for it. A rootfs doesn't change while it
// is being published, so the image is the same for all of them; building it
// is the expensive part of an S3 publish. Close removes the files.
type SquashCache struct {
	mu      sync.Mutex
	entries map[string]*squashEntry // mount path -> build
}

// squashEntry is one SquashFS build. once makes concurrent requests for the
// same rootfs wait on a single build rather than racing to make two.
type squashEntry struct {
	once sync.Once
	path string
	err  error
}

// NewSquashCache returns an empty SquashCache.
func NewSquashCache() *SquashCache {
	return &SquashCache{entries: map[string]*squashEntry{}}
}

// get returns the SquashFS for mountPath, building it on first use. A failed
// build is cached too: retrying the same rootfs would fail the same way.
func (c *SquashCache) get(ctx context.Context, mountPath, name, tag string) (string, error) {
	c.mu.Lock()
	e, ok := c.entries[mountPath]
	if !ok {
		e = &squashEntry{}
		c.entries[mountPath] = e
	}
	c.mu.Unlock()

	e.once.Do(func() {
		e.path, e.err = buildSquashFS(ctx, mountPath, name, tag)
	})
	return e.path, e.err
}

// Close removes every SquashFS the cache built.
func (c *SquashCache) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var errs []error
	for mountPath, e := range c.entries {
		if e.path != "" {
			if err := os.Remove(e.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
		delete(c.entries, mountPath)
	}
	return errors.Join(errs...)
}

// baseKey returns the directory all of a tag's boot artifacts live under:
//
//	<prefix><tag>/<arch>/
//
// Everything for a tag lives under one directory, so a materialized image is
// self-contained and immutable — a different tag is a different directory, and
// there is no shared object a later build of a different tag can overwrite.
// The arch segment is omitted when arch is empty (single-arch / non-manifest).
func (s *S3Publisher) baseKey(tag string) string {
	base := s.prefix + tag + "/"
	if s.arch != "" {
		base += s.arch + "/"
	}
	return base
}

// rootfsKey returns the S3 key for a tag's rootfs, which is the
// tag-identifying artifact. It is deliberately independent of the kernel
// version so Exists can probe it without mounting a container.
func (s *S3Publisher) rootfsKey(tag string) string {
	return s.baseKey(tag) + "rootfs.squashfs"
}

// objectKeys returns the S3 keys for a tag's three boot artifacts, laid out as
//
//	<prefix><tag>/<arch>/rootfs.squashfs
//	<prefix><tag>/<arch>/vmlinuz[-<kver>]
//	<prefix><tag>/<arch>/initramfs[-<kver>].img
//
// When includeKernelVersion is false (default), the kernel and initramfs get
// fixed, generic names regardless of the kernel version or the distro's /boot
// naming convention (initramfs-<kver>.img, initrd-<kver>, initrd.img-<kver>).
// Each tag already has its own directory, so the path identifies the image and
// consumers can find its boot artifacts without knowing which kernel it carries.
// When includeKernelVersion is true, the kernel version is appended to the file
// names to distinguish multiple images with the same release tag but different
// kernels.
func (s *S3Publisher) objectKeys(tag, kernelVersion string) (rootfs, kernel, initramfs string) {
	base := s.baseKey(tag)
	rootfsKey := base + "rootfs.squashfs"
	if s.includeKernelVersion && kernelVersion != "" {
		return rootfsKey, base + "vmlinuz-" + kernelVersion, base + "initramfs-" + kernelVersion + ".img"
	}
	return rootfsKey, base + "vmlinuz", base + "initramfs.img"
}

// writeKeys returns the keys a publish of tag writes, in upload order: the
// kernel and initramfs, then the rootfs unless promoteSquashfs is off.
func (s *S3Publisher) writeKeys(tag, kernelVersion string) []string {
	rootfs, kernel, initramfs := s.objectKeys(tag, kernelVersion)
	if !s.promoteSquashfs {
		return []string{kernel, initramfs}
	}
	return []string{kernel, initramfs, rootfs}
}

// Publish creates a SquashFS image and uploads it to S3 along with kernel and initramfs.
//
// The upload structure is a self-contained directory per tag (see objectKeys):
//   - s3://<bucket>/<prefix><tag>/<arch>/rootfs.squashfs
//   - s3://<bucket>/<prefix><tag>/<arch>/vmlinuz
//   - s3://<bucket>/<prefix><tag>/<arch>/initramfs.img
//
// The <arch> segment is omitted when the publisher has no arch configured.
//
// Whether to create/upload the SquashFS image is controlled by the
// promoteSquashfs field set at construction time. This field only impacts
// promotion: build-time S3 publishing always includes the rootfs, while
// promote --to s3 respects the promote-squashfs setting.
//
// Note: Labels are not uploaded to S3 as they are only relevant for OCI images.
//
// Published objects are never overwritten (see ErrOverwrite) unless the
// publisher allows it (AllowOverwrite). An object already holding this tag's
// artifact is left alone, so a publish that was interrupted can simply be run
// again; one holding anything else fails the publish before anything is written.
func (s *S3Publisher) Publish(ctx context.Context, c container.Container, name string, tags []string, labels map[string]string) error {
	if len(tags) == 0 {
		return fmt.Errorf("s3 publisher requires at least one tag")
	}
	// Use the first tag for the image name
	tag := tags[0]

	// Say so out loud rather than dropping them silently: one build writes one
	// self-contained directory keyed by the primary tag, and Exists probes that
	// same key. Matches the squashfs publisher's behaviour and message.
	if len(tags) > 1 {
		slog.With("component", "publisher.s3").Info("multiple tags configured; using the first for the s3 key layout",
			"primary", tag, "ignored_tags", tags[1:])
	}
	return s.publish(ctx, c, name, tag, tag)
}

// PublishRelease writes c's boot artifacts under the release tag, recording
// source — the content tag they were built from — as their provenance. It is
// Publish for promote, where the key tag and the source differ, and follows the
// same never-overwrite rules.
func (s *S3Publisher) PublishRelease(ctx context.Context, c container.Container, name, release, source string) error {
	return s.publish(ctx, c, name, release, source)
}

// publish writes c's boot artifacts under tag, recording source as their
// provenance.
func (s *S3Publisher) publish(ctx context.Context, c container.Container, name, tag, source string) error {
	log := slog.With("component", "publisher.s3")
	log.Info("publishing to s3", "bucket", s.bucket, "prefix", s.prefix, "tag", tag, "source", source)

	mountPath := c.MountPath()

	// Step 1: Pick the kernel the image boots and find its initramfs.
	initramfsPath, vmlinuzPath, kernelVersion, err := s.findBootInitramfs(mountPath)
	if err != nil {
		return fmt.Errorf("find initramfs: %w", err)
	}
	log.Info("found initramfs", "path", initramfsPath, "kernel_version", kernelVersion)
	log.Info("found vmlinuz", "path", vmlinuzPath)

	// Step 2: Create S3 client
	client, err := s.createS3Client(ctx)
	if err != nil {
		return fmt.Errorf("create S3 client: %w", err)
	}

	// Step 3: Decide what to write, refusing before anything is written if
	// that would replace a published object.
	rootfsKey, vmlinuzKey, initramfsKey := s.objectKeys(tag, kernelVersion)
	if !s.promoteSquashfs {
		log.Info("skipping squashfs materialization (promote-squashfs=false)")
	}
	writes, err := s.planWrites(ctx, client, source, s.writeKeys(tag, kernelVersion)...)
	if err != nil {
		return err
	}
	if len(writes) == 0 {
		log.Info("already published to s3; nothing to write", "tag", tag)
		return nil
	}

	// Step 4: Create the SquashFS image, or reuse the one a shared cache built.
	// Only needed when the rootfs itself is still to be written.
	var squashfsPath string
	if writes[rootfsKey] {
		if s.squash != nil {
			squashfsPath, err = s.squash.get(ctx, mountPath, name, tag)
		} else {
			squashfsPath, err = buildSquashFS(ctx, mountPath, name, tag)
			defer os.Remove(squashfsPath)
		}
		if err != nil {
			return fmt.Errorf("create squashfs: %w", err)
		}
		log.Info("using squashfs", "path", squashfsPath)
	}

	// Step 5: Upload. The rootfs goes last: Exists treats it as the marker that
	// a tag is materialized, so an interrupted publish never looks finished.
	uploader := manager.NewUploader(client)
	for _, up := range []struct{ what, path, key string }{
		{"vmlinuz", vmlinuzPath, vmlinuzKey},
		{"initramfs", initramfsPath, initramfsKey},
		{"rootfs", squashfsPath, rootfsKey},
	} {
		if !writes[up.key] {
			continue
		}
		if err := s.uploadFile(ctx, uploader, up.path, up.key, source); err != nil {
			return fmt.Errorf("upload %s: %w", up.what, err)
		}
		log.Info("uploaded "+up.what, "key", up.key, "source", filepath.Base(up.path))
	}

	log.Info("published to s3")
	return nil
}

// objectSource reports whether key exists and, if so, the source tag recorded
// on it ("" when it carries none, as objects from before provenance was
// recorded do).
func (s *S3Publisher) objectSource(ctx context.Context, client *s3.Client, key string) (exists bool, source string, err error) {
	head, err := client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if isNotFound(err) {
		return false, "", nil
	}
	if err != nil {
		return false, "", fmt.Errorf("head object %s: %w", key, err)
	}
	return true, head.Metadata[sourceTagMeta], nil
}

// planWrites decides which of keys to write for artifacts from source. A key is
// written when it is absent, or always when the publisher allows overwrites. A
// key already holding an artifact from source is skipped. Any other existing
// object is an ErrOverwrite — checked for every key before returning, so a
// refused publish writes nothing at all.
func (s *S3Publisher) planWrites(ctx context.Context, client *s3.Client, source string, keys ...string) (map[string]bool, error) {
	writes := make(map[string]bool, len(keys))
	for _, key := range keys {
		if s.overwrite {
			writes[key] = true
			continue
		}
		exists, got, err := s.objectSource(ctx, client, key)
		switch {
		case err != nil:
			return nil, err
		case !exists:
			writes[key] = true
		case got == source:
			slog.With("component", "publisher.s3").Info("already published; leaving it in place",
				"key", key, "source", source)
		case got == "":
			return nil, fmt.Errorf("%w %s/%s: it records no source tag, so it can't be shown to be %s",
				ErrOverwrite, s.bucket, key, source)
		default:
			return nil, fmt.Errorf("%w %s/%s: it holds %s, not %s", ErrOverwrite, s.bucket, key, got, source)
		}
	}
	return writes, nil
}

// Materialized reports whether all of tag's boot artifacts are already
// published from source, meaning there is nothing left to write. It returns an
// ErrOverwrite when any of them holds something else: writing there is refused
// anyway, and saying so up front spares the caller pulling an image for it.
func (s *S3Publisher) Materialized(ctx context.Context, tag, source, kernelVersion string) (bool, error) {
	client, err := s.createS3Client(ctx)
	if err != nil {
		return false, fmt.Errorf("create S3 client: %w", err)
	}
	writes, err := s.planWrites(ctx, client, source, s.writeKeys(tag, kernelVersion)...)
	if err != nil {
		return false, err
	}
	return len(writes) == 0, nil
}

// initramfsPatterns are the /boot initramfs naming conventions, as
// prefix/suffix pairs around the kernel version: initramfs-<kver>.img
// (RHEL/Rocky/Fedora), initrd-<kver> and initrd.img-<kver> (Debian/Ubuntu).
var initramfsPatterns = []struct{ prefix, suffix string }{
	{"initramfs-", ".img"},
	{"initrd.img-", ""},
	{"initrd-", ""},
}

// initramfsKernelVersion extracts the kernel version from an initramfs
// filename, reporting false if the name matches no known convention.
func initramfsKernelVersion(name string) (string, bool) {
	for _, p := range initramfsPatterns {
		if strings.HasPrefix(name, p.prefix) && strings.HasSuffix(name, p.suffix) {
			kver := strings.TrimSuffix(strings.TrimPrefix(name, p.prefix), p.suffix)
			if kver != "" {
				return kver, true
			}
		}
	}
	return "", false
}

// kernelPrefixes are the /boot names of a bootable kernel, as prefixes of the
// kernel version, in order of preference: vmlinuz-<kver> on most distros and
// architectures, Image-<kver> on SUSE aarch64, which ships no vmlinuz-<kver>,
// and the uncompressed vmlinux-<kver>. The name must match exactly, so the
// gzipped vmlinux-<kver>.gz, which isn't bootable, never counts as a kernel.
var kernelPrefixes = []string{"vmlinuz-", "Image-", "vmlinux-"}

// findKernel returns the path of the bootable kernel for kver in bootPath,
// reporting false if there is none.
func findKernel(bootPath, kver string) (string, bool) {
	for _, prefix := range kernelPrefixes {
		p := filepath.Join(bootPath, prefix+kver)
		if _, err := os.Stat(p); err == nil {
			return p, true
		}
	}
	return "", false
}

// defaultKernelLinks are the symlinks some distros maintain to the kernel the
// image boots by default (Debian/Ubuntu's linux-base keeps /vmlinuz, or
// /boot/vmlinuz when /boot is a separate filesystem; SUSE keeps /boot/vmlinuz).
// Paths are relative to the image root.
var defaultKernelLinks = []string{"vmlinuz", "boot/vmlinuz"}

// defaultLinkTargetPatterns are the target names, as prefix/suffix pairs around
// the kernel version, a default-kernel symlink may point at. Besides the
// bootable kernel names, SUSE aarch64 points /boot/vmlinuz at the gzipped ELF
// vmlinux-<kver>.gz. That file isn't bootable and is never uploaded, but it
// still names the default kernel version. The .gz pattern must come before
// the bare vmlinux- one, or ".gz" would end up in the version.
var defaultLinkTargetPatterns = []struct{ prefix, suffix string }{
	{"vmlinuz-", ""},
	{"Image-", ""},
	{"vmlinux-", ".gz"},
	{"vmlinux-", ""},
}

// findBootInitramfs picks the kernel the image boots and returns its initramfs
// and kernel paths along with the kernel version. /lib/modules can't be used
// for this: images often carry modules for several kernels, and directory
// order says nothing about which one is the default.
//
// Candidates are /boot initramfs images with a matching kernel (see
// kernelPrefixes), which excludes kdump images (initramfs-<kver>kdump.img).
// Rescue images (initramfs-0-rescue-<machine-id>.img) do have a matching
// vmlinuz but are a generic fallback, so they are skipped explicitly.
//
// Among the candidates, the kernel a default-kernel symlink points at wins.
// Otherwise the highest kernel version wins, compared the way RPM compares
// versions (see compareKernelVersions), which is also the kernel a package
// manager install leaves as the default. File modification times are
// deliberately ignored: rebuilding an older kernel's initramfs would otherwise
// make it look like the default.
func (s *S3Publisher) findBootInitramfs(mountPath string) (initramfsPath, kernelPath, kernelVersion string, err error) {
	bootPath := filepath.Join(mountPath, "boot")
	entries, err := os.ReadDir(bootPath)
	if err != nil {
		return "", "", "", fmt.Errorf("read /boot: %w", err)
	}

	// candidates maps kernel version to initramfs filename. Patterns are
	// tried in initramfsPatterns order, so if one kernel somehow has
	// initramfs files under two conventions, the first convention wins.
	candidates := map[string]string{}
	kernels := map[string]string{}
	for _, entry := range entries {
		name := entry.Name()
		kver, ok := initramfsKernelVersion(name)
		if !ok || strings.Contains(kver, "-rescue-") {
			continue
		}
		info, err := os.Stat(filepath.Join(bootPath, name))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		kernel, ok := findKernel(bootPath, kver)
		if !ok {
			continue
		}
		kernels[kver] = kernel
		if prev, ok := candidates[kver]; !ok || initramfsPatternRank(name) < initramfsPatternRank(prev) {
			candidates[kver] = name
		}
	}
	if len(candidates) == 0 {
		return "", "", "", fmt.Errorf("no initramfs with a matching kernel (%s<kver>) found in /boot",
			strings.Join(kernelPrefixes, "<kver> or "))
	}

	if kver, ok := defaultKernelVersion(mountPath); ok {
		if name, ok := candidates[kver]; ok {
			return filepath.Join(bootPath, name), kernels[kver], kver, nil
		}
	}

	for kver := range candidates {
		if kernelVersion == "" || compareKernelVersions(kver, kernelVersion) > 0 {
			kernelVersion = kver
		}
	}
	return filepath.Join(bootPath, candidates[kernelVersion]), kernels[kernelVersion], kernelVersion, nil
}

// initramfsPatternRank returns the index of the first initramfsPatterns entry
// that name matches, or len(initramfsPatterns) if none does.
func initramfsPatternRank(name string) int {
	for i, p := range initramfsPatterns {
		if strings.HasPrefix(name, p.prefix) && strings.HasSuffix(name, p.suffix) {
			return i
		}
	}
	return len(initramfsPatterns)
}

// defaultKernelVersion reports the kernel version named by the first
// default-kernel symlink (see defaultKernelLinks) whose target matches
// defaultLinkTargetPatterns. Only the link target's name is used, so an absolute
// target inside the image is never resolved against the host filesystem.
func defaultKernelVersion(mountPath string) (string, bool) {
	for _, link := range defaultKernelLinks {
		target, err := os.Readlink(filepath.Join(mountPath, link))
		if err != nil {
			continue
		}
		name := filepath.Base(target)
		for _, p := range defaultLinkTargetPatterns {
			if strings.HasPrefix(name, p.prefix) && strings.HasSuffix(name, p.suffix) {
				if kver := strings.TrimSuffix(strings.TrimPrefix(name, p.prefix), p.suffix); kver != "" {
					return kver, true
				}
			}
		}
	}
	return "", false
}

// compareKernelVersions compares two kernel versions, returning -1, 0 or 1.
// It follows RPM's rpmvercmp: both strings are split into runs of digits and
// runs of letters (everything else separates runs). Digit runs compare
// numerically, so 6.10 > 6.9 and 5.14.0-427 > 5.14.0-362; letter runs compare
// lexically; a digit run beats a letter run; and when one version runs out of
// runs first, the longer one is newer. A tilde sorts before everything,
// including the end of the string, so 6.1~rc1 < 6.1. Versions that compare
// equal but differ textually (6.1-1 vs 6.1.1) fall back to string order so the
// result is deterministic.
func compareKernelVersions(a, b string) int {
	if c := rpmvercmp(a, b); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

func rpmvercmp(a, b string) int {
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	isAlpha := func(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
	isAlnum := func(c byte) bool { return isDigit(c) || isAlpha(c) }

	for {
		// Skip separators, but stop at a tilde.
		for a != "" && !isAlnum(a[0]) && a[0] != '~' {
			a = a[1:]
		}
		for b != "" && !isAlnum(b[0]) && b[0] != '~' {
			b = b[1:]
		}

		aTilde, bTilde := a != "" && a[0] == '~', b != "" && b[0] == '~'
		switch {
		case aTilde && bTilde:
			a, b = a[1:], b[1:]
			continue
		case aTilde:
			return -1
		case bTilde:
			return 1
		}

		if a == "" || b == "" {
			switch {
			case a == b:
				return 0
			case a == "":
				return -1
			default:
				return 1
			}
		}

		// Take the leading run of the same class from each side; the
		// class is decided by a, and a run of the other class in b is
		// empty.
		class := isAlpha
		if isDigit(a[0]) {
			class = isDigit
		}
		run := func(s string) (string, string) {
			i := 0
			for i < len(s) && class(s[i]) {
				i++
			}
			return s[:i], s[i:]
		}
		var aRun, bRun string
		aRun, a = run(a)
		bRun, b = run(b)

		if bRun == "" {
			// Different classes: digits are newer than letters.
			if isDigit(aRun[0]) {
				return 1
			}
			return -1
		}

		if isDigit(aRun[0]) {
			aRun = strings.TrimLeft(aRun, "0")
			bRun = strings.TrimLeft(bRun, "0")
			if len(aRun) != len(bRun) {
				if len(aRun) > len(bRun) {
					return 1
				}
				return -1
			}
		}
		if c := strings.Compare(aRun, bRun); c != 0 {
			return c
		}
	}
}

// buildSquashFS is createSquashFS, as a seam for tests.
var buildSquashFS = createSquashFS

// createSquashFS creates a SquashFS image in a temporary location
func createSquashFS(ctx context.Context, mountPath, name, tag string) (string, error) {
	tmpFile, err := os.CreateTemp("", fmt.Sprintf("image-thrillhouse-%s-%s-*.squashfs", name, tag))
	if err != nil {
		return "", fmt.Errorf("create temp file: %w", err)
	}
	tmpFile.Close()

	squashfsPath := tmpFile.Name()
	if err := fsutil.MakeSquashFS(ctx, mountPath, squashfsPath); err != nil {
		os.Remove(squashfsPath)
		return "", err
	}
	return squashfsPath, nil
}

// createS3Client creates an AWS SDK v2 S3 client with custom endpoint support
func (s *S3Publisher) createS3Client(ctx context.Context) (*s3.Client, error) {
	// Load default config with custom credentials
	cfg, err := config.LoadDefaultConfig(ctx,
		config.WithRegion("us-east-1"), // Default region, not critical for custom endpoints
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
			s.accessKey,
			s.secretKey,
			"",
		)),
	)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}

	// Point the client at the configured (possibly non-AWS) endpoint and use
	// path-style addressing for S3-compatible services. BaseEndpoint replaces
	// the deprecated aws.EndpointResolverWithOptions mechanism.
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(s.endpoint)
		o.UsePathStyle = true
	})

	return client, nil
}

// uploadFile uploads a file to S3, recording source as its provenance.
func (s *S3Publisher) uploadFile(ctx context.Context, uploader *manager.Uploader, filePath, key, source string) error {
	file, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("open file: %w", err)
	}
	defer file.Close()

	_, err = uploader.Upload(ctx, &s3.PutObjectInput{
		Bucket:   aws.String(s.bucket),
		Key:      aws.String(key),
		Body:     file,
		Metadata: map[string]string{sourceTagMeta: source},
	})
	if err != nil {
		return fmt.Errorf("upload: %w", err)
	}

	return nil
}

// Exists reports whether this image is already materialized in S3. When
// promoteSquashfs is true, it probes the rootfs key for the primary (first)
// tag — the tag-identifying artifact — which is fully determined by prefix +
// tag + arch, so no container is needed.
//
// When promoteSquashfs is false, rootfs.squashfs is never uploaded, so Exists
// probes the kernel and initramfs instead. Those are the only artifacts that
// will be present in that mode, and their presence confirms the image was
// previously published.
//
// This is also why the rootfs key deliberately carries no kernel version:
// Exists runs before any image is pulled or mounted, so a version-bearing key
// would be unknowable here and the --skip-if-exists guard could never fire.
//
// Only tags[0] is probed because only tags[0] is ever written: Publish
// materializes one self-contained directory per build (see objectKeys) rather
// than duplicating a multi-gigabyte rootfs under every tag. Probing every tag
// here meant --skip-if-exists could never succeed for a config with more than
// one tag — the second tag's key was asked for but never uploaded, so the guard
// reported "missing" forever and every run rebuilt and re-uploaded. This
// mirrors the squashfs publisher, which keys off tags[0] the same way.
//
// A missing object surfaces as (false, nil); any other error (auth, DNS, TLS,
// 5xx) surfaces as (false, err) so callers fail loud rather than silently
// rebuilding or overwriting on an infra outage. name is unused — the S3 key
// layout is keyed by tag and arch, not by image name.
func (s *S3Publisher) Exists(ctx context.Context, name string, tags []string, kernelVersion string) (bool, error) {
	if len(tags) == 0 {
		return false, nil
	}
	client, err := s.createS3Client(ctx)
	if err != nil {
		return false, fmt.Errorf("create S3 client: %w", err)
	}

	// When squashfs is disabled, probe kernel/initramfs instead of rootfs.
	if !s.promoteSquashfs {
		_, kernelKey, initramfsKey := s.objectKeys(tags[0], kernelVersion)
		kernelExists, err := s.objectExists(ctx, client, kernelKey)
		if err != nil {
			return false, err
		}
		initramfsExists, err := s.objectExists(ctx, client, initramfsKey)
		if err != nil {
			return false, err
		}
		return kernelExists && initramfsExists, nil
	}

	return s.objectExists(ctx, client, s.rootfsKey(tags[0]))
}

// objectExists reports whether key is present in the bucket via HeadObject. A
// 404 (typed NotFound, or a bare HTTP 404 from S3-compatible services whose HEAD
// response carries no error body) is (false, nil); anything else is a real error.
func (s *S3Publisher) objectExists(ctx context.Context, client *s3.Client, key string) (bool, error) {
	_, err := client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err == nil {
		return true, nil
	}
	if isNotFound(err) {
		return false, nil
	}
	return false, fmt.Errorf("head object %s: %w", key, err)
}

// isNotFound reports whether err is a 404: typed NotFound, or a bare HTTP 404
// from S3-compatible services whose HEAD response carries no error body.
func isNotFound(err error) bool {
	var notFound *s3types.NotFound
	if errors.As(err, &notFound) {
		return true
	}
	var respErr *smithyhttp.ResponseError
	return errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusNotFound
}

// Complete reports whether all three of a tag's boot artifacts are present.
// Exists probes only the rootfs, which is enough to guard against overwriting a
// release; a copy source must be whole, since a publish that died after the
// rootfs upload leaves a rootfs with no kernel beside it.
func (s *S3Publisher) Complete(ctx context.Context, tag string) (bool, error) {
	client, err := s.createS3Client(ctx)
	if err != nil {
		return false, fmt.Errorf("create S3 client: %w", err)
	}
	rootfs, kernel, initramfs := s.objectKeys(tag, "")
	for _, key := range []string{rootfs, kernel, initramfs} {
		exists, err := s.objectExists(ctx, client, key)
		if err != nil || !exists {
			return false, err
		}
	}
	return true, nil
}

// Discard deletes a tag's boot artifacts. Deleting a key that isn't there is
// not an error, so it is safe on a partial or absent publish. Only a publisher
// that allows overwrites (staging) may discard: published objects stay put.
func (s *S3Publisher) Discard(ctx context.Context, tag string) error {
	if !s.overwrite {
		return fmt.Errorf("%w: discard of %s is only allowed for staging", ErrOverwrite, s.baseKey(tag))
	}
	client, err := s.createS3Client(ctx)
	if err != nil {
		return fmt.Errorf("create S3 client: %w", err)
	}
	rootfs, kernel, initramfs := s.objectKeys(tag, "")
	var errs []error
	for _, key := range []string{rootfs, kernel, initramfs} {
		if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(s.bucket),
			Key:    aws.String(key),
		}); err != nil {
			errs = append(errs, fmt.Errorf("delete %s: %w", key, err))
		}
	}
	return errors.Join(errs...)
}

// CopyFrom server-side copies srcTag's boot artifacts from src into this
// publisher's layout under dstTag. The bytes never leave the S3 service, which
// is the point: no pull, no SquashFS, no upload. src must be reachable with this
// publisher's endpoint and credentials (in practice, the same publish block).
//
// The copies record srcTag as their source, and follow Publish's rules: nothing
// published is overwritten, an object already copied from srcTag is skipped
// (so an interrupted copy can be rerun), and a refusal writes nothing.
//
// The rootfs is copied last, as Exists treats it as the marker that a tag is
// materialized: an interrupted copy never looks like a finished one. It is not
// copied at all when this publisher has promoteSquashfs off.
//
// Staged keys carry no kernel version, so a publisher with includeKernelVersion
// can't name its kernel and initramfs from them and refuses to copy.
func (s *S3Publisher) CopyFrom(ctx context.Context, src *S3Publisher, srcTag, dstTag string) error {
	if s.includeKernelVersion {
		return errors.New("copy to an include-kernel-version destination is not supported")
	}
	client, err := s.createS3Client(ctx)
	if err != nil {
		return fmt.Errorf("create S3 client: %w", err)
	}
	srcRootfs, srcKernel, srcInitramfs := src.objectKeys(srcTag, "")
	dstRootfs, dstKernel, dstInitramfs := s.objectKeys(dstTag, "")
	writes, err := s.planWrites(ctx, client, srcTag, s.writeKeys(dstTag, "")...)
	if err != nil {
		return err
	}
	for _, pair := range [][2]string{
		{srcKernel, dstKernel},
		{srcInitramfs, dstInitramfs},
		{srcRootfs, dstRootfs},
	} {
		if !writes[pair[1]] {
			continue
		}
		if err := s.copyObject(ctx, client, src.bucket, pair[0], pair[1], srcTag); err != nil {
			return err
		}
		slog.With("component", "publisher.s3").Info("copied object",
			"source", src.bucket+"/"+pair[0], "dest", s.bucket+"/"+pair[1])
	}
	return nil
}

// Variables rather than constants so tests can exercise a multipart copy
// without multi-gigabyte objects.
var (
	// maxCopyObjectSize is the largest object a single CopyObject may copy;
	// anything bigger needs a multipart copy.
	maxCopyObjectSize int64 = 5 << 30
	// copyPartSize and copyConcurrency size a multipart copy. Parts are copied
	// within the service, so large parts with several in flight are cheap.
	copyPartSize    int64 = 512 << 20
	copyConcurrency       = 8
)

// copyObject copies srcBucket/srcKey to dstKey in this publisher's bucket, with
// a single CopyObject when it can and a multipart UploadPartCopy otherwise. The
// copy records source as its provenance.
func (s *S3Publisher) copyObject(ctx context.Context, client *s3.Client, srcBucket, srcKey, dstKey, source string) error {
	head, err := client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(srcBucket),
		Key:    aws.String(srcKey),
	})
	if err != nil {
		return fmt.Errorf("head object %s: %w", srcKey, err)
	}
	size := aws.ToInt64(head.ContentLength)
	copySrc := copySource(srcBucket, srcKey)

	if size <= maxCopyObjectSize {
		if _, err := client.CopyObject(ctx, &s3.CopyObjectInput{
			Bucket:            aws.String(s.bucket),
			Key:               aws.String(dstKey),
			CopySource:        aws.String(copySrc),
			MetadataDirective: s3types.MetadataDirectiveReplace,
			Metadata:          map[string]string{sourceTagMeta: source},
		}); err != nil {
			return fmt.Errorf("copy %s to %s: %w", srcKey, dstKey, err)
		}
		return nil
	}

	upload, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket:   aws.String(s.bucket),
		Key:      aws.String(dstKey),
		Metadata: map[string]string{sourceTagMeta: source},
	})
	if err != nil {
		return fmt.Errorf("start multipart copy to %s: %w", dstKey, err)
	}

	parts := make([]s3types.CompletedPart, (size+copyPartSize-1)/copyPartSize)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(copyConcurrency)
	for i := range parts {
		start := int64(i) * copyPartSize
		end := min(start+copyPartSize, size) - 1
		partNum := int32(i + 1)
		g.Go(func() error {
			out, err := client.UploadPartCopy(gctx, &s3.UploadPartCopyInput{
				Bucket:          aws.String(s.bucket),
				Key:             aws.String(dstKey),
				UploadId:        upload.UploadId,
				PartNumber:      aws.Int32(partNum),
				CopySource:      aws.String(copySrc),
				CopySourceRange: aws.String(fmt.Sprintf("bytes=%d-%d", start, end)),
			})
			if err != nil {
				return fmt.Errorf("copy part %d: %w", partNum, err)
			}
			parts[i] = s3types.CompletedPart{ETag: out.CopyPartResult.ETag, PartNumber: aws.Int32(partNum)}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		s.abortUpload(client, dstKey, upload.UploadId)
		return fmt.Errorf("multipart copy %s to %s: %w", srcKey, dstKey, err)
	}
	if _, err := client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:          aws.String(s.bucket),
		Key:             aws.String(dstKey),
		UploadId:        upload.UploadId,
		MultipartUpload: &s3types.CompletedMultipartUpload{Parts: parts},
	}); err != nil {
		s.abortUpload(client, dstKey, upload.UploadId)
		return fmt.Errorf("complete multipart copy to %s: %w", dstKey, err)
	}
	return nil
}

// abortUpload releases a failed multipart upload's parts. It uses a fresh
// context since the copy's may be the reason it failed.
func (s *S3Publisher) abortUpload(client *s3.Client, key string, uploadID *string) {
	if _, err := client.AbortMultipartUpload(context.Background(), &s3.AbortMultipartUploadInput{
		Bucket:   aws.String(s.bucket),
		Key:      aws.String(key),
		UploadId: uploadID,
	}); err != nil {
		slog.With("component", "publisher.s3").Warn("abort multipart copy", "key", key, "error", err)
	}
}

// copySource renders a CopySource value: "<bucket>/<key>", URL-encoded with the
// key's '/' separators left intact.
func copySource(bucket, key string) string {
	segs := strings.Split(key, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return bucket + "/" + strings.Join(segs, "/")
}
