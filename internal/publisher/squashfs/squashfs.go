// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

// Package squashfs provides a publisher that creates SquashFS filesystem images.
// SquashFS is a compressed read-only filesystem commonly used for bootable images,
// live CDs, and network boot scenarios.
package squashfs

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/openchami/image-thrillhouse/internal/container"
	"github.com/openchami/image-thrillhouse/internal/fsutil"
)

// SquashfsPublisher creates SquashFS images from container filesystems.
// The resulting .squashfs files can be used for network booting, diskless nodes,
// or as read-only root filesystems.
type SquashfsPublisher struct {
	path string // Output directory for SquashFS images
	arch string // target architecture ("" omits arch from filename)
}

// New creates a new SquashfsPublisher with the specified output directory.
// The directory will be created if it doesn't exist.
// When arch is non-empty, the output filename becomes <name>-<tag>-<arch>.squashfs
// to prevent multi-arch manifests from overwriting each other.
func New(path, arch string) *SquashfsPublisher {
	return &SquashfsPublisher{path: path, arch: arch}
}

// Publish writes one SquashFS image to <path>/<name>-<tags[0]>.squashfs.
//
// The bytes derive purely from the container mount, so one file per tag would be
// N identical files differing only in filename. tags[0] is the identifier, same
// convention as the S3 publisher.
//
// labels is ignored: a SquashFS image is a filesystem, not an OCI image.
// Requires mksquashfs (squashfs-tools) on PATH.
func (s *SquashfsPublisher) Publish(ctx context.Context, c container.Container, name string, tags []string, labels map[string]string) error {
	log := slog.With("component", "publisher.squashfs")

	// Create output directory if it doesn't exist
	if err := os.MkdirAll(s.path, 0755); err != nil {
		return fmt.Errorf("create output directory %s: %w", s.path, err)
	}

	// Check if mksquashfs is installed
	if _, err := exec.LookPath("mksquashfs"); err != nil {
		return fmt.Errorf("mksquashfs not found: install squashfs-tools")
	}

	// Config validation requires at least one tag, but be defensive in case
	// this publisher is invoked directly.
	if len(tags) == 0 {
		return fmt.Errorf("squashfs publisher requires at least one tag")
	}

	primary := tags[0]
	baseName := fmt.Sprintf("%s-%s", name, primary)
	if s.arch != "" {
		baseName = fmt.Sprintf("%s-%s", baseName, s.arch)
	}
	output := filepath.Join(s.path, fmt.Sprintf("%s.squashfs", baseName))
	if len(tags) > 1 {
		log.Info("multiple tags configured; using the first for the filename",
			"primary", primary, "ignored_tags", tags[1:])
	}

	log.Info("creating squashfs", "squashfs", output, "source", c.MountPath())
	if err := fsutil.MakeSquashFS(ctx, c.MountPath(), output); err != nil {
		return err
	}

	log.Info("published squashfs", "squashfs", output)
	return nil
}

// Exists reports whether the squashfs output file for this (name, tags) pair
// is already present on disk. Mirrors Publish's naming: the file is named
// after the primary (first) tag, with an optional architecture suffix.
func (s *SquashfsPublisher) Exists(ctx context.Context, name string, tags []string, _ string) (bool, error) {
	if len(tags) == 0 {
		return false, fmt.Errorf("squashfs publisher requires at least one tag")
	}
	baseName := fmt.Sprintf("%s-%s", name, tags[0])
	if s.arch != "" {
		baseName = fmt.Sprintf("%s-%s", baseName, s.arch)
	}
	output := filepath.Join(s.path, fmt.Sprintf("%s.squashfs", baseName))
	_, err := os.Stat(output)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, fmt.Errorf("stat %s: %w", output, err)
}
