// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package builder

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/openchami/image-thrillhouse/internal/container"
)

func (b *Builder) runPackageCommand(ctx context.Context, c container.Container, cmd []string, mode container.RunMode, out container.OutputWriter, log *slog.Logger) error {
	if b.packageCacheDir == "" || mode != container.RunModeContainer {
		return c.Run(ctx, cmd, mode, out)
	}
	argv := packageCacheCommand(cmd)
	if argv == nil {
		return c.Run(ctx, cmd, mode, out)
	}
	if cmd[0] == "apt-get" {
		return b.runAPTCachedCommand(ctx, c, cmd, argv, mode, out, log)
	}
	return b.runNamespacedPackageCommand(ctx, c, cmd, argv, mode, out, log)
}

func (b *Builder) runNamespacedPackageCommand(ctx context.Context, c container.Container, cmd, argv []string, mode container.RunMode, out container.OutputWriter, log *slog.Logger) error {
	extraRepoPaths := make([]string, 0, len(b.cfg.Layer.Repos))
	for _, repo := range b.cfg.Layer.Repos {
		if repo.Path != "" {
			extraRepoPaths = append(extraRepoPaths, repo.Path)
		}
	}

	ns, err := packageCacheNamespace(c.MountPath(), b.cfg.Layer.Manager.Name, c.Arch(), b.cfg.Layer.Manager.Options, extraRepoPaths)
	if err != nil {
		log.Warn("cannot determine package cache namespace; continuing without it", "error", err)
		return c.Run(ctx, cmd, mode, out)
	}

	cacheDir := filepath.Join(b.packageCacheDir, ns)
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		log.Warn("package cache directory unavailable; continuing without it", "error", err)
		return c.Run(ctx, cmd, mode, out)
	}
	lock, err := tryPackageCacheLock(cacheDir)
	if err != nil {
		log.Warn("package cache lock unavailable; continuing without it", "error", err)
		return c.Run(ctx, cmd, mode, out)
	}
	if lock == nil {
		log.Info("package cache is busy; continuing without it", "namespace", ns)
		return c.Run(ctx, cmd, mode, out)
	}
	defer lock.Close()

	touchCacheMarker(filepath.Join(cacheDir, ".last-used"))

	if cmd[0] == "zypper" {
		// libzypp honors this marker without changing repository config.
		marker, err := os.OpenFile(filepath.Join(cacheDir, ".keep_packages"), os.O_CREATE|os.O_RDONLY, 0o644)
		if err != nil {
			log.Warn("cannot configure Zypper retention; continuing without the package cache", "error", err)
			return c.Run(ctx, cmd, mode, out)
		}
		marker.Close()
	}
	return c.Run(ctx, argv, mode, out, container.WithBindMount(cacheDir, packageCacheTarget, false))
}

// touchCacheMarker updates or creates a zero-byte timestamp file so external
// cleanup jobs can prune abandoned cache namespaces by age. Best-effort only.
func touchCacheMarker(path string) {
	now := time.Now()
	if err := os.Chtimes(path, now, now); err == nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		_ = f.Close()
	}
}
