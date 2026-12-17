// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package builder

import (
	"context"
	"log/slog"

	"github.com/openchami/image-thrillhouse/internal/container"
)

func (b *Builder) runPackageCommand(ctx context.Context, c container.Container, cmd []string, mode container.RunMode, out container.OutputWriter, log *slog.Logger) error {
	if b.aptArchiveCache == "" || mode != container.RunModeContainer ||
		len(cmd) < 2 || cmd[0] != "apt-get" || cmd[1] != "install" {
		return c.Run(ctx, cmd, mode, out)
	}

	lock, err := tryAPTArchiveLock(b.aptArchiveCache)
	if err != nil {
		log.Warn("APT archive cache unavailable; continuing without it", "error", err)
		return c.Run(ctx, cmd, mode, out)
	}
	if lock == nil {
		log.Info("APT archive cache is busy; continuing without it")
		return c.Run(ctx, cmd, mode, out)
	}
	defer lock.Close()

	// Keep archives away from hooks and cleanup for /var/cache/apt.
	const target = "/run/thrillhouse-apt-archives"
	argv := append([]string{"apt-get", "-o", "Dir::Cache::archives=" + target,
		"-o", "APT::Keep-Downloaded-Packages=true"}, cmd[1:]...)
	return c.Run(ctx, argv, mode, out, container.WithBindMount(b.aptArchiveCache, target, false))
}
