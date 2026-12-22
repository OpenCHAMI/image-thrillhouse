// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package builder

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/openchami/image-thrillhouse/internal/container"
)

type aptArchive struct {
	filename string
	size     int64
	sha256   string
}

// runAPTCachedCommand isolates APT archives behind a content-addressed SHA-256
// store (<cache>/apt/sha256/<hex>.deb) and a private per-transaction staging
// directory. APT's own Dir::Cache::archives lookup accepts an existing .deb by
// filename and byte size alone without re-verifying its hash, so sharing a flat
// archives directory across repositories or mutable snapshots can install the
// wrong package bytes. Staging only archives whose SHA-256 matches the current
// build's freshly-refreshed repository metadata closes that gap and eliminates
// cross-pod lock contention on shared volumes.
func (b *Builder) runAPTCachedCommand(
	ctx context.Context,
	c container.Container,
	cmd []string,
	argv []string,
	mode container.RunMode,
	out container.OutputWriter,
	log *slog.Logger,
) error {
	if b.cfg.Layer.Manager.Options["allow-unauthenticated"] == "true" {
		log.Info("skipping package cache for unauthenticated APT build")
		return c.Run(ctx, cmd, mode, out)
	}

	// Repository URLs can contain credentials or signed query parameters.
	printOut := container.NewCapturingWriter(&container.NopWriter{})
	if err := c.Run(ctx, aptPrintURIsCommand(cmd), mode, printOut); err != nil {
		log.Warn("cannot resolve APT archive hashes; continuing without the package cache")
		return c.Run(ctx, cmd, mode, out)
	}

	archives := parseAPTPrintURIs(printOut.String())
	if len(archives) == 0 {
		return c.Run(ctx, cmd, mode, out)
	}

	stageDir, err := os.MkdirTemp("", "thrillhouse-apt-cache-*")
	if err != nil {
		log.Warn("package cache staging directory unavailable; continuing without it", "error", err)
		return c.Run(ctx, cmd, mode, out)
	}
	defer os.RemoveAll(stageDir)

	if err := os.Chmod(stageDir, 0o755); err != nil {
		log.Warn("cannot configure APT cache staging directory; continuing without it", "error", err)
		return c.Run(ctx, cmd, mode, out)
	}
	partialDir := filepath.Join(stageDir, "partial")
	if err := os.Mkdir(partialDir, 0o777); err != nil {
		log.Warn("cannot create APT partial staging directory; continuing without it", "error", err)
		return c.Run(ctx, cmd, mode, out)
	}
	// Private to this build; 0777 lets APT's _apt sandbox user write downloads cleanly.
	_ = os.Chmod(partialDir, 0o777)

	storeDir := filepath.Join(b.packageCacheDir, "sha256")
	staged := stageVerifiedAPTArchives(storeDir, stageDir, archives, log)
	log.Debug("staged verified APT archives", "hits", len(staged), "total", len(archives))

	if err := c.Run(ctx, argv, mode, out, container.WithBindMount(stageDir, packageCacheTarget, false)); err != nil {
		return err
	}

	commitVerifiedAPTArchives(storeDir, stageDir, archives, staged, log)
	return nil
}

// aptPrintURIsCommand asks APT for the exact archive filenames, sizes and
// SHA-256 hashes it will install. Passing an unmounted Dir::Cache::archives
// forces APT to print every archive even if a previous run cached it, and
// Acquire::ForceHash=sha256 overrides --print-uris's default md5sum selection.
func aptPrintURIsCommand(cmd []string) []string {
	return append([]string{
		"apt-get",
		"-o", "Dir::Cache::archives=" + packageCacheTarget,
		"-o", "Acquire::ForceHash=sha256",
		"-qq", "--print-uris",
	}, cmd[1:]...)
}

// parseAPTPrintURIs extracts archive entries from `apt-get --print-uris`
// output. Entries without a valid 64-hex SHA-256 digest or safe basename are
// skipped so APT falls back to downloading them uncached.
func parseAPTPrintURIs(output string) []aptArchive {
	var archives []aptArchive
	seen := make(map[string]bool)

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		rest, ok := strings.CutPrefix(line, "'")
		if !ok {
			continue
		}
		_, after, ok := strings.Cut(rest, "' ")
		if !ok {
			continue
		}
		fields := strings.Fields(after)
		if len(fields) != 3 {
			continue
		}
		filename, sizeStr, hashStr := fields[0], fields[1], fields[2]
		if !isSafeArchiveName(filename) || seen[filename] {
			continue
		}
		size, err := strconv.ParseInt(sizeStr, 10, 64)
		if err != nil || size <= 0 {
			continue
		}
		alg, digest, ok := strings.Cut(hashStr, ":")
		if !ok || !strings.EqualFold(alg, "sha256") {
			continue
		}
		digest = strings.ToLower(digest)
		if !isHexSHA256(digest) {
			continue
		}
		seen[filename] = true
		archives = append(archives, aptArchive{
			filename: filename,
			size:     size,
			sha256:   digest,
		})
	}
	return archives
}

func isSafeArchiveName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	return filepath.Base(name) == name
}

func isHexSHA256(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// stageVerifiedAPTArchives copies matching content-addressed archives into the
// pod-local staging directory while verifying size and SHA-256 in a single read
// pass. Copying into local storage avoids TOCTOU races on shared PVCs and keeps
// the shared cache volume unmounted inside the build container.
func stageVerifiedAPTArchives(storeDir, stageDir string, archives []aptArchive, log *slog.Logger) map[string]bool {
	staged := make(map[string]bool)
	now := time.Now()

	for _, a := range archives {
		cachedPath := filepath.Join(storeDir, a.sha256+".deb")
		dstPath := filepath.Join(stageDir, a.filename)

		ok, err := copyVerifiedFile(cachedPath, dstPath, a.size, a.sha256)
		if err != nil {
			log.Warn("ignoring invalid cached APT archive; APT will re-download it",
				"archive", a.filename, "sha256", a.sha256, "error", err)
			continue
		}
		if !ok {
			continue
		}
		staged[a.filename] = true
		// Best-effort LRU touch so a cleanup job can evict cold entries by mtime.
		_ = os.Chtimes(cachedPath, now, now)
	}
	return staged
}

// commitVerifiedAPTArchives persists newly downloaded archives into the
// content-addressed store via temp-file + atomic rename, self-healing any
// previously rejected or corrupt entry.
func commitVerifiedAPTArchives(storeDir, stageDir string, archives []aptArchive, staged map[string]bool, log *slog.Logger) {
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		log.Warn("cannot create APT package cache store; skipping cache save", "error", err)
		return
	}
	for _, a := range archives {
		if staged[a.filename] {
			continue
		}
		srcPath := filepath.Join(stageDir, a.filename)
		dstPath := filepath.Join(storeDir, a.sha256+".deb")
		if err := atomicStoreVerifiedFile(srcPath, storeDir, dstPath, a.size, a.sha256); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				log.Warn("skipping APT cache save for archive", "archive", a.filename, "error", err)
			}
		}
	}
}

func copyVerifiedFile(srcPath, dstPath string, wantSize int64, wantSHA256 string) (bool, error) {
	src, err := os.Open(srcPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer src.Close()

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return false, err
	}

	verifyErr := streamVerifySHA256(dst, src, wantSize, wantSHA256)
	closeErr := dst.Close()
	if verifyErr != nil {
		_ = os.Remove(dstPath)
		return false, verifyErr
	}
	if closeErr != nil {
		_ = os.Remove(dstPath)
		return false, closeErr
	}
	return true, nil
}

func atomicStoreVerifiedFile(srcPath, storeDir, dstPath string, wantSize int64, wantSHA256 string) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	tmp, err := os.CreateTemp(storeDir, ".tmp-*.deb")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }

	if err := streamVerifySHA256(tmp, src, wantSize, wantSHA256); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		cleanup()
		return err
	}
	return nil
}

func streamVerifySHA256(dst io.Writer, src io.Reader, wantSize int64, wantSHA256 string) error {
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), src)
	if err != nil {
		return err
	}
	if n != wantSize {
		return fmt.Errorf("size mismatch: got %d, want %d", n, wantSize)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != wantSHA256 {
		return fmt.Errorf("sha256 mismatch: got %s, want %s", got, wantSHA256)
	}
	return nil
}
