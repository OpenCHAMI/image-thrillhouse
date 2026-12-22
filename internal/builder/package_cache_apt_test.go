// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package builder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openchami/image-thrillhouse/internal/config"
	"github.com/openchami/image-thrillhouse/internal/container"
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestParseAPTPrintURIs(t *testing.T) {
	hash1 := sha256Hex([]byte("pkg-one"))
	hash2 := sha256Hex([]byte("pkg-two"))
	output := strings.Join([]string{
		"Reading package lists...",
		"Building dependency tree...",
		fmt.Sprintf("'http://repo.example/pool/main/v/vim/vim_8.2_amd64.deb' vim_2%%3a8.2_amd64.deb 12345 SHA256:%s", hash1),
		fmt.Sprintf("'http://repo.example/pool/main/v/vim/vim_8.2_amd64.deb' vim_2%%3a8.2_amd64.deb 12345 SHA256:%s", hash1), // duplicate ignored
		fmt.Sprintf("'https://repo.example/pool/b/bar.deb' bar_1.0_all.deb 678 sha256:%s", strings.ToUpper(hash2)),
		"'http://repo.example/pool/weak.deb' weak_1.0_all.deb 100 MD5Sum:0123456789abcdef0123456789abcdef",
		"'http://repo.example/pool/nohash.deb' nohash_1.0_all.deb 100",
		fmt.Sprintf("'http://repo.example/pool/evil.deb' ../evil.deb 100 SHA256:%s", hash1),
		fmt.Sprintf("'http://repo.example/pool/sub.deb' sub/evil.deb 100 SHA256:%s", hash1),
		fmt.Sprintf("'http://repo.example/pool/badlen.deb' badlen.deb 100 SHA256:abcd"),
	}, "\n")

	got := parseAPTPrintURIs(output)
	want := []aptArchive{
		{filename: "vim_2%3a8.2_amd64.deb", size: 12345, sha256: hash1},
		{filename: "bar_1.0_all.deb", size: 678, sha256: hash2},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("parseAPTPrintURIs() = %+v, want %+v", got, want)
	}
}

// TestAPTStageAndCommitSameSizeDifferentContent is the regression test for
// APT's size-only cache lookup: two repositories serving packages with the
// exact same filename, version, architecture and byte size but different
// contents must never cross-contaminate when sharing --package-cache-dir.
func TestAPTStageAndCommitSameSizeDifferentContent(t *testing.T) {
	cacheRoot := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var probeLogs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&probeLogs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	const privateQuery = "token=private"

	payloadA := []byte("same-size-payload-from-repo-AAAA")
	payloadB := []byte("same-size-payload-from-repo-BBBB")
	if len(payloadA) != len(payloadB) {
		t.Fatalf("test setup: payloads must have equal size (%d vs %d)", len(payloadA), len(payloadB))
	}
	hashA := sha256Hex(payloadA)
	hashB := sha256Hex(payloadB)
	const archiveName = "demo_1.0-1_amd64.deb"

	runAPTBuild := func(t *testing.T, repoURI string, payload []byte, digest string) (wasCached bool, mountedSource string) {
		t.Helper()
		cfg := &config.Config{
			Meta:  config.Meta{Name: "test", From: "ubuntu:22.04"},
			Layer: config.Layer{Manager: config.Manager{Name: "apt"}},
		}
		b := New(cfg, "", fakeBackendBase{}, nil)
		if err := b.SetPackageCacheDir(cacheRoot); err != nil {
			t.Fatalf("SetPackageCacheDir: %v", err)
		}

		fc := &fakeContainer{}
		fc.RunFn = func(ctx context.Context, cmd []string, mode container.RunMode, out container.OutputWriter, opts ...container.RunOption) error {
			if slices.Contains(cmd, "--print-uris") {
				_, _ = fmt.Fprintf(out, "'%s/%s?%s' %s %d SHA256:%s\n", repoURI, archiveName, privateQuery, archiveName, len(payload), digest)
				out.Flush(nil)
				return nil
			}
			var runOpts container.RunOptions
			for _, opt := range opts {
				opt(&runOpts)
			}
			if len(runOpts.Mounts) != 1 {
				t.Fatalf("expected 1 staging bind mount, got %d", len(runOpts.Mounts))
			}
			mountedSource = runOpts.Mounts[0].Source
			if mountedSource == b.packageCacheDir || strings.HasPrefix(mountedSource, cacheRoot+string(os.PathSeparator)) {
				t.Fatalf("shared cache root must not be mounted directly into the container: %q", mountedSource)
			}

			stagedFile := filepath.Join(mountedSource, archiveName)
			if got, err := os.ReadFile(stagedFile); err == nil {
				wasCached = true
				if !bytes.Equal(got, payload) {
					t.Fatalf("staged archive bytes mismatch: got %q, want %q", got, payload)
				}
				return nil
			}
			// Simulate APT downloading the archive on a cache miss.
			return os.WriteFile(stagedFile, payload, 0o644)
		}

		err := b.runPackageCommand(context.Background(), fc, []string{"apt-get", "install", "-y", "-q", "demo"}, container.RunModeContainer, &container.NopWriter{}, log)
		if err != nil {
			t.Fatalf("runPackageCommand: %v", err)
		}
		if strings.Contains(probeLogs.String(), privateQuery) {
			t.Fatal("successful APT probe logged a private repository URL")
		}
		return wasCached, mountedSource
	}

	// Build 1 (Repo A): cold miss, populates sha256/<hashA>.deb.
	hit, stage1 := runAPTBuild(t, "http://repo-a.example", payloadA, hashA)
	if hit {
		t.Fatalf("build 1 (Repo A): expected cold cache miss")
	}
	if _, err := os.Stat(stage1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging directory should be cleaned up after install, stat err=%v", err)
	}

	// Build 2 (Repo B, same archive name & byte size): must NOT hit Repo A's bytes.
	hit, _ = runAPTBuild(t, "http://repo-b.example", payloadB, hashB)
	if hit {
		t.Fatalf("build 2 (Repo B): unexpectedly got a cache hit from Repo A's same-size archive")
	}

	// Build 3 (Repo A) and Build 4 (Repo B): both warm and verified with exact bytes.
	if hit, _ = runAPTBuild(t, "http://repo-a.example", payloadA, hashA); !hit {
		t.Fatalf("build 3 (Repo A): expected warm cache hit")
	}
	if hit, _ = runAPTBuild(t, "http://repo-b.example", payloadB, hashB); !hit {
		t.Fatalf("build 4 (Repo B): expected warm cache hit")
	}
}

func TestAPTStageRejectsAndSelfHealsCorruptedCacheEntry(t *testing.T) {
	cacheRoot := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	authentic := []byte("authentic-package-payload-bytes!")
	tampered := []byte("tampered!-package-payload-bytes!")
	if len(authentic) != len(tampered) {
		t.Fatalf("test setup: payloads must match size")
	}
	digest := sha256Hex(authentic)
	const archiveName = "pkg_1.0_amd64.deb"

	storeDir := filepath.Join(cacheRoot, "apt", "sha256")
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cachedPath := filepath.Join(storeDir, digest+".deb")
	if err := os.WriteFile(cachedPath, tampered, 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Meta:  config.Meta{Name: "test", From: "debian:bookworm"},
		Layer: config.Layer{Manager: config.Manager{Name: "apt"}},
	}
	b := New(cfg, "", fakeBackendBase{}, nil)
	if err := b.SetPackageCacheDir(cacheRoot); err != nil {
		t.Fatal(err)
	}

	fc := &fakeContainer{}
	fc.RunFn = func(ctx context.Context, cmd []string, mode container.RunMode, out container.OutputWriter, opts ...container.RunOption) error {
		if slices.Contains(cmd, "--print-uris") {
			_, _ = fmt.Fprintf(out, "'http://repo.example/%s' %s %d SHA256:%s\n", archiveName, archiveName, len(authentic), digest)
			return nil
		}
		var runOpts container.RunOptions
		for _, opt := range opts {
			opt(&runOpts)
		}
		stagedFile := filepath.Join(runOpts.Mounts[0].Source, archiveName)
		if _, err := os.Stat(stagedFile); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("corrupted cache entry must not be staged, stat err=%v", err)
		}
		return os.WriteFile(stagedFile, authentic, 0o644)
	}

	if err := b.runPackageCommand(context.Background(), fc, []string{"apt-get", "install", "-y", "pkg"}, container.RunModeContainer, &container.NopWriter{}, log); err != nil {
		t.Fatalf("runPackageCommand: %v", err)
	}

	healed, err := os.ReadFile(cachedPath)
	if err != nil {
		t.Fatalf("read healed cache file: %v", err)
	}
	if !bytes.Equal(healed, authentic) {
		t.Fatalf("expected corrupted cache entry to be replaced with authentic bytes, got %q", healed)
	}
}

func TestAPTSkipsCacheWhenAllowUnauthenticated(t *testing.T) {
	cacheRoot := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	cfg := &config.Config{
		Meta: config.Meta{Name: "test", From: "debian:bookworm"},
		Layer: config.Layer{
			Manager: config.Manager{
				Name:    "apt",
				Options: map[string]string{"allow-unauthenticated": "true"},
			},
		},
	}
	b := New(cfg, "", fakeBackendBase{}, nil)
	if err := b.SetPackageCacheDir(cacheRoot); err != nil {
		t.Fatal(err)
	}

	fc := &fakeContainer{}
	fc.RunFn = func(ctx context.Context, cmd []string, mode container.RunMode, out container.OutputWriter, opts ...container.RunOption) error {
		var runOpts container.RunOptions
		for _, opt := range opts {
			opt(&runOpts)
		}
		if len(runOpts.Mounts) != 0 {
			t.Fatalf("expected no cache mount for allow-unauthenticated, got %+v", runOpts.Mounts)
		}
		return nil
	}

	wantCmd := []string{"apt-get", "install", "-y", "--allow-unauthenticated", "pkg"}
	if err := b.runPackageCommand(context.Background(), fc, wantCmd, container.RunModeContainer, &container.NopWriter{}, log); err != nil {
		t.Fatalf("runPackageCommand: %v", err)
	}
	if len(fc.RunCalls) != 1 || !slices.Equal(fc.RunCalls[0], wantCmd) {
		t.Fatalf("expected single uncached call %q, got %q", wantCmd, fc.RunCalls)
	}
}

func TestAPTFallsBackWhenPrintURIsFails(t *testing.T) {
	cacheRoot := t.TempDir()
	var probeLogs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&probeLogs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	previousLogger := slog.Default()
	slog.SetDefault(log)
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	const privateURL = "https://repo.example/pool/pkg.deb?token=private"

	cfg := &config.Config{
		Meta:  config.Meta{Name: "test", From: "debian:bookworm"},
		Layer: config.Layer{Manager: config.Manager{Name: "apt"}},
	}
	b := New(cfg, "", fakeBackendBase{}, nil)
	if err := b.SetPackageCacheDir(cacheRoot); err != nil {
		t.Fatal(err)
	}

	fc := &fakeContainer{}
	fc.RunFn = func(ctx context.Context, cmd []string, mode container.RunMode, out container.OutputWriter, opts ...container.RunOption) error {
		if slices.Contains(cmd, "--print-uris") {
			err := fmt.Errorf("print-uris failed: %s", privateURL)
			_, _ = fmt.Fprintln(out, err)
			out.Flush(err)
			return err
		}
		var runOpts container.RunOptions
		for _, opt := range opts {
			opt(&runOpts)
		}
		if len(runOpts.Mounts) != 0 {
			t.Fatalf("fallback install should not mount cache, got %+v", runOpts.Mounts)
		}
		return nil
	}

	orig := []string{"apt-get", "install", "-y", "pkg"}
	if err := b.runPackageCommand(context.Background(), fc, orig, container.RunModeContainer, &container.NopWriter{}, log); err != nil {
		t.Fatalf("runPackageCommand: %v", err)
	}
	if len(fc.RunCalls) != 2 || !slices.Equal(fc.RunCalls[1], orig) {
		t.Fatalf("expected fallback to original cmd %q, got %q", orig, fc.RunCalls)
	}
	if strings.Contains(probeLogs.String(), privateURL) {
		t.Fatal("failed APT probe logged a private repository URL")
	}
	if !strings.Contains(probeLogs.String(), "continuing without the package cache") {
		t.Fatal("expected an APT cache fallback warning")
	}
}
