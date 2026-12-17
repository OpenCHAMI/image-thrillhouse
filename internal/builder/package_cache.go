// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package builder

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"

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

	if err := os.MkdirAll(b.packageCacheDir, 0o755); err != nil {
		log.Warn("package cache directory unavailable; continuing without it", "error", err)
		return c.Run(ctx, cmd, mode, out)
	}
	lock, err := tryPackageCacheLock(b.packageCacheDir)
	if err != nil {
		log.Warn("package cache lock unavailable; continuing without it", "error", err)
		return c.Run(ctx, cmd, mode, out)
	}
	if lock == nil {
		log.Info("package cache is busy; continuing without it")
		return c.Run(ctx, cmd, mode, out)
	}
	defer lock.Close()

	if cmd[0] == "zypper" {
		// libzypp honors this marker without changing repository config.
		marker, err := os.OpenFile(filepath.Join(b.packageCacheDir, ".keep_packages"), os.O_CREATE|os.O_RDONLY, 0o644)
		if err != nil {
			log.Warn("cannot configure Zypper retention; continuing without the package cache", "error", err)
			return c.Run(ctx, cmd, mode, out)
		}
		marker.Close()
	}
	return c.Run(ctx, argv, mode, out, container.WithBindMount(b.packageCacheDir, packageCacheTarget, false))
}
