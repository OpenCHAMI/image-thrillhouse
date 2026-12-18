// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package builder

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/openchami/image-thrillhouse/internal/config"
	"github.com/openchami/image-thrillhouse/internal/container"
)

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPackageCacheNamespaceIsolation(t *testing.T) {
	makeRoot := func(t *testing.T, osRelease, repoContent string) string {
		t.Helper()
		root := t.TempDir()
		writeTestFile(t, root, "usr/lib/os-release", osRelease)
		if err := os.MkdirAll(filepath.Join(root, "etc"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../usr/lib/os-release", filepath.Join(root, "etc/os-release")); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, root, "etc/yum.repos.d/base.repo", repoContent)
		return root
	}

	rootA := makeRoot(t, "ID=rocky\nVERSION_ID=9.4\n", "[baseos]\nbaseurl=https://mirror-a.example/9\n")
	rootAWithNoise := makeRoot(t, "ID=rocky\nVERSION_ID=9.4\n", "[baseos]\nbaseurl=https://mirror-a.example/9\n")
	writeTestFile(t, rootAWithNoise, "var/lib/rpm/rpmdb.sqlite", "different-installed-packages")
	writeTestFile(t, rootAWithNoise, "etc/hosts", "127.0.0.1 compute-node\n")

	nsA, err := packageCacheNamespace(rootA, "dnf", "amd64", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(nsA) != packageCacheNamespaceHexLen {
		t.Fatalf("expected %d-char namespace, got %q", packageCacheNamespaceHexLen, nsA)
	}

	// Unrelated rootfs state (rpmdb, /etc/hosts) must not fragment the cache.
	nsANoise, err := packageCacheNamespace(rootAWithNoise, "dnf", "amd64", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if nsA != nsANoise {
		t.Fatalf("unrelated files changed namespace: %q vs %q", nsA, nsANoise)
	}

	// Passing an already-covered repo path in extraRepoPaths must stay deterministic.
	nsADedup, err := packageCacheNamespace(rootA, "dnf", "amd64", nil, []string{"/etc/yum.repos.d/base.repo"})
	if err != nil {
		t.Fatal(err)
	}
	if nsA != nsADedup {
		t.Fatalf("duplicate repo path changed namespace: %q vs %q", nsA, nsADedup)
	}

	// Different repo URL -> different namespace.
	rootB := makeRoot(t, "ID=rocky\nVERSION_ID=9.4\n", "[baseos]\nbaseurl=https://mirror-b.example/9\n")
	nsB, err := packageCacheNamespace(rootB, "dnf", "amd64", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if nsA == nsB {
		t.Fatalf("different repo URL produced identical namespace %q", nsA)
	}

	// Different OS release (via symlink target /usr/lib/os-release) -> different namespace.
	rootOS := makeRoot(t, "ID=fedora\nVERSION_ID=44\n", "[baseos]\nbaseurl=https://mirror-a.example/9\n")
	nsOS, err := packageCacheNamespace(rootOS, "dnf", "amd64", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if nsA == nsOS {
		t.Fatalf("different os-release produced identical namespace %q", nsA)
	}

	// Different arch -> different namespace.
	nsArm, err := packageCacheNamespace(rootA, "dnf", "arm64", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if nsA == nsArm {
		t.Fatalf("different arch produced identical namespace %q", nsA)
	}

	// Different releasever -> different namespace.
	nsRel, err := packageCacheNamespace(rootA, "dnf", "amd64", map[string]string{"releasever": "10"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if nsA == nsRel {
		t.Fatalf("different releasever produced identical namespace %q", nsA)
	}

	// Custom reposdir path passed via extraRepoPaths -> different namespace.
	writeTestFile(t, rootA, "etc/custom/repos.d/internal.repo", "[internal]\nbaseurl=https://internal.example\n")
	nsCustom, err := packageCacheNamespace(rootA, "dnf", "amd64", nil, []string{"/etc/custom/repos.d/internal.repo"})
	if err != nil {
		t.Fatal(err)
	}
	if nsA == nsCustom {
		t.Fatalf("custom repo path did not change namespace %q", nsA)
	}

	// Zypper no-gpg-checks option -> different namespace.
	zypperRoot := t.TempDir()
	writeTestFile(t, zypperRoot, "etc/os-release", "ID=opensuse-leap\n")
	writeTestFile(t, zypperRoot, "etc/zypp/repos.d/oss.repo", "[oss]\nbaseurl=https://download.opensuse.org/oss\n")
	nsZypStrict, err := packageCacheNamespace(zypperRoot, "zypper", "amd64", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	nsZypNoGPG, err := packageCacheNamespace(zypperRoot, "zypper", "amd64", map[string]string{"no-gpg-checks": "true"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if nsZypStrict == nsZypNoGPG {
		t.Fatalf("zypper no-gpg-checks did not change namespace %q", nsZypStrict)
	}
}

func TestRunNamespacedPackageCommandIsolatesLocksAndTouchesMarker(t *testing.T) {
	cacheRoot := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	rootA := t.TempDir()
	writeTestFile(t, rootA, "etc/yum.repos.d/a.repo", "[a]\nbaseurl=https://a.example\n")
	rootB := t.TempDir()
	writeTestFile(t, rootB, "etc/yum.repos.d/b.repo", "[b]\nbaseurl=https://b.example\n")

	runDNF := func(t *testing.T, root string) string {
		t.Helper()
		cfg := &config.Config{
			Meta:  config.Meta{Name: "test", From: "rockylinux:9"},
			Layer: config.Layer{Manager: config.Manager{Name: "dnf"}},
		}
		b := New(cfg, "", fakeBackendBase{}, nil)
		if err := b.SetPackageCacheDir(cacheRoot); err != nil {
			t.Fatal(err)
		}
		var mounted string
		fc := &fakeContainer{MountPathReturn: root, ArchReturn: "amd64"}
		fc.RunFn = func(ctx context.Context, cmd []string, mode container.RunMode, out container.OutputWriter, opts ...container.RunOption) error {
			var runOpts container.RunOptions
			for _, opt := range opts {
				opt(&runOpts)
			}
			if len(runOpts.Mounts) == 1 {
				mounted = runOpts.Mounts[0].Source
			}
			return nil
		}
		if err := b.runPackageCommand(context.Background(), fc, []string{"dnf", "-q", "install", "-y", "vim"}, container.RunModeContainer, &container.NopWriter{}, log); err != nil {
			t.Fatalf("runPackageCommand: %v", err)
		}
		return mounted
	}

	dirA := runDNF(t, rootA)
	dirB := runDNF(t, rootB)
	if dirA == "" || dirB == "" || dirA == dirB {
		t.Fatalf("expected distinct non-empty namespace dirs, got dirA=%q dirB=%q", dirA, dirB)
	}
	if _, err := os.Stat(filepath.Join(dirA, ".last-used")); err != nil {
		t.Fatalf("expected .last-used marker in %s: %v", dirA, err)
	}

	// Holding dirA's lock must block another dirA build (fallback to uncached)
	// while still allowing dirB to acquire its own cache.
	lockA, err := tryPackageCacheLock(dirA)
	if err != nil || lockA == nil {
		t.Fatalf("lock dirA: lock=%v err=%v", lockA, err)
	}
	t.Cleanup(func() { _ = lockA.Close() })

	if got := runDNF(t, rootA); got != "" {
		t.Fatalf("expected uncached fallback while dirA locked, got mount %q", got)
	}
	if got := runDNF(t, rootB); got != dirB {
		t.Fatalf("expected dirB to remain cacheable while dirA locked, got mount %q", got)
	}
}
