// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mkroot creates files (relative paths) and directories (trailing "/") under
// a fresh temp root.
func mkroot(t *testing.T, paths ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, p := range paths {
		full := filepath.Join(root, p)
		if p[len(p)-1] == '/' {
			if err := os.MkdirAll(full, 0755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(p), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestFindBootFiles(t *testing.T) {
	tests := []struct {
		name          string
		paths         []string
		wantInitramfs string
		wantNoKernel  bool
		wantErr       bool
	}{
		{
			name:          "RHEL/Rocky style",
			paths:         []string{"lib/modules/5.14.0-362.el9.x86_64/", "boot/vmlinuz-5.14.0-362.el9.x86_64", "boot/initramfs-5.14.0-362.el9.x86_64.img"},
			wantInitramfs: "boot/initramfs-5.14.0-362.el9.x86_64.img",
		},
		{
			name:          "Debian style",
			paths:         []string{"lib/modules/6.1.0-18-amd64/", "boot/vmlinuz-6.1.0-18-amd64", "boot/initrd-6.1.0-18-amd64"},
			wantInitramfs: "boot/initrd-6.1.0-18-amd64",
		},
		{
			name:          "Ubuntu style",
			paths:         []string{"lib/modules/5.15.0-91-generic/", "boot/vmlinuz-5.15.0-91-generic", "boot/initrd.img-5.15.0-91-generic"},
			wantInitramfs: "boot/initrd.img-5.15.0-91-generic",
		},
		{
			// Removing a kernel can leave its modules directory behind, and
			// it may sort before the kernel that is still installed.
			name:          "leftover modules of a removed kernel",
			paths:         []string{"lib/modules/4.18.0-1.old.x86_64/extra/", "lib/modules/5.14.0-362.el9.x86_64/", "boot/vmlinuz-5.14.0-362.el9.x86_64", "boot/initramfs-5.14.0-362.el9.x86_64.img"},
			wantInitramfs: "boot/initramfs-5.14.0-362.el9.x86_64.img",
		},
		{
			name:         "no /lib/modules",
			paths:        []string{"etc/"},
			wantNoKernel: true,
		},
		{
			name:         "empty /lib/modules",
			paths:        []string{"lib/modules/"},
			wantNoKernel: true,
		},
		{
			name:    "kernel without vmlinuz",
			paths:   []string{"lib/modules/6.1.0/", "boot/initrd-6.1.0"},
			wantErr: true,
		},
		{
			name:    "kernel without initramfs",
			paths:   []string{"lib/modules/6.1.0/", "boot/vmlinuz-6.1.0"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := mkroot(t, tt.paths...)
			bf, err := FindBootFiles(root)

			if got := errors.Is(err, ErrNoKernel); got != tt.wantNoKernel {
				t.Fatalf("errors.Is(err, ErrNoKernel) = %v, want %v (err: %v)", got, tt.wantNoKernel, err)
			}
			if tt.wantNoKernel || tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if want := filepath.Join(root, "boot", "vmlinuz-"+bf.KernelVersion); bf.Vmlinuz != want {
				t.Errorf("Vmlinuz = %q, want %q", bf.Vmlinuz, want)
			}
			if want := filepath.Join(root, tt.wantInitramfs); bf.Initramfs != want {
				t.Errorf("Initramfs = %q, want %q", bf.Initramfs, want)
			}
		})
	}
}

func TestCopyFile(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	if err := os.WriteFile(src, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("old contents"), 0600); err != nil {
		t.Fatal(err)
	}

	if err := CopyFile(src, dst); err != nil {
		t.Fatalf("CopyFile: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new" {
		t.Errorf("dst = %q, want %q", got, "new")
	}

	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Errorf("expected only src and dst in dir, got %d entries", len(entries))
	}
}

func TestInitramfsKernelVersion(t *testing.T) {
	tests := []struct {
		name     string
		wantKver string
		wantOK   bool
	}{
		{"initramfs-5.14.0-362.el9.x86_64.img", "5.14.0-362.el9.x86_64", true},
		{"initrd-6.1.0-18-amd64", "6.1.0-18-amd64", true},
		{"initrd.img-5.15.0-91-generic", "5.15.0-91-generic", true},
		{"vmlinuz-5.14.0-362.el9.x86_64", "", false},
		{"initramfs-.img", "", false},
		{"initrd.img", "", false},
		{"config-6.1.0-18-amd64", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kver, ok := initramfsKernelVersion(tt.name)
			if kver != tt.wantKver || ok != tt.wantOK {
				t.Errorf("initramfsKernelVersion(%q) = %q, %v; want %q, %v",
					tt.name, kver, ok, tt.wantKver, tt.wantOK)
			}
		})
	}
}

// writeBootFiles creates each named file under root/boot with the given
// mtime offset from a fixed base, and a /lib/modules directory per kernel so
// the tree resembles a multi-kernel image.
func writeBootFiles(t *testing.T, root string, kvers []string, files map[string]time.Duration) {
	t.Helper()
	for _, kver := range kvers {
		if err := os.MkdirAll(filepath.Join(root, "lib", "modules", kver), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	boot := filepath.Join(root, "boot")
	if err := os.MkdirAll(boot, 0o755); err != nil {
		t.Fatal(err)
	}
	base := time.Now().Add(-time.Hour)
	for name, age := range files {
		p := filepath.Join(boot, name)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		mt := base.Add(age)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
}

func assertBootVmlinuz(t *testing.T, root, wantKver, wantName string) {
	t.Helper()
	assertBootFiles(t, root, wantKver, wantName, "vmlinuz-"+wantKver)
}

func assertBootFiles(t *testing.T, root, wantKver, wantInitramfs, wantKernel string) {
	t.Helper()
	boot, err := FindBootFiles(root)
	if err != nil {
		t.Fatalf("FindBootFiles: %v", err)
	}
	initramfs, kernel, kver := boot.Initramfs, boot.Vmlinuz, boot.KernelVersion
	if kver != wantKver {
		t.Errorf("kernel version = %q, want %q", kver, wantKver)
	}
	if want := filepath.Join(root, "boot", wantInitramfs); initramfs != want {
		t.Errorf("initramfs path = %q, want %q", initramfs, want)
	}
	if want := filepath.Join(root, "boot", wantKernel); kernel != want {
		t.Errorf("kernel path = %q, want %q", kernel, want)
	}
}

// TestFindBootFiles_MultipleKernels covers the case /lib/modules can't disambiguate:
// modules for several kernels are present. The highest kernel version must
// win even when an older kernel's initramfs was rebuilt more recently, and
// kdump and rescue images must be ignored even when they are newest.
func TestFindBootFiles_MultipleKernels(t *testing.T) {
	const (
		oldKver = "5.14.0-362.el9.x86_64"
		newKver = "5.14.0-427.el9.x86_64"
	)
	root := t.TempDir()
	writeBootFiles(t, root, []string{oldKver, newKver}, map[string]time.Duration{
		"vmlinuz-" + oldKver:                 0,
		"vmlinuz-" + newKver:                 0,
		"initramfs-" + newKver + ".img":      10 * time.Minute,
		"initramfs-" + oldKver + ".img":      20 * time.Minute, // rebuilt later
		"initramfs-" + oldKver + "kdump.img": 30 * time.Minute,
		"vmlinuz-0-rescue-abc123":            0,
		"initramfs-0-rescue-abc123.img":      40 * time.Minute,
	})
	assertBootVmlinuz(t, root, newKver, "initramfs-"+newKver+".img")
}

// TestFindBootFiles_EqualMtimes is the regression for selection by
// filename: with identical mtimes (common in image layers), 6.10 must beat
// 6.9 even though "6.9" sorts after "6.10" as a string.
func TestFindBootFiles_EqualMtimes(t *testing.T) {
	const (
		kver9  = "6.9.0-1-amd64"
		kver10 = "6.10.0-1-amd64"
	)
	root := t.TempDir()
	writeBootFiles(t, root, []string{kver9, kver10}, map[string]time.Duration{
		"vmlinuz-" + kver9:     0,
		"vmlinuz-" + kver10:    0,
		"initrd.img-" + kver9:  0,
		"initrd.img-" + kver10: 0,
	})
	assertBootVmlinuz(t, root, kver10, "initrd.img-"+kver10)
}

// TestFindBootFiles_DefaultSymlink checks that a distro's default-kernel
// symlink overrides version ordering, at either supported location.
func TestFindBootFiles_DefaultSymlink(t *testing.T) {
	const (
		oldKver = "6.1.0-17-amd64"
		newKver = "6.1.0-18-amd64"
	)
	for _, link := range defaultKernelLinks {
		t.Run(link, func(t *testing.T) {
			root := t.TempDir()
			writeBootFiles(t, root, []string{oldKver, newKver}, map[string]time.Duration{
				"vmlinuz-" + oldKver:    0,
				"vmlinuz-" + newKver:    0,
				"initrd.img-" + oldKver: 0,
				"initrd.img-" + newKver: 0,
			})
			// Absolute target, as Debian writes it: only the basename may
			// be used, never resolved on the host.
			if err := os.Symlink("/boot/vmlinuz-"+oldKver, filepath.Join(root, link)); err != nil {
				t.Fatal(err)
			}
			assertBootVmlinuz(t, root, oldKver, "initrd.img-"+oldKver)
		})
	}
}

// TestFindBootFiles_DanglingDefault ignores a default symlink naming a
// kernel that has no usable initramfs, falling back to version ordering.
func TestFindBootFiles_DanglingDefault(t *testing.T) {
	const kver = "6.1.0-18-amd64"
	root := t.TempDir()
	writeBootFiles(t, root, []string{kver}, map[string]time.Duration{
		"vmlinuz-" + kver:    0,
		"initrd.img-" + kver: 0,
	})
	if err := os.Symlink("boot/vmlinuz-6.1.0-99-amd64", filepath.Join(root, "vmlinuz")); err != nil {
		t.Fatal(err)
	}
	assertBootVmlinuz(t, root, kver, "initrd.img-"+kver)
}

// TestFindBootFiles_SUSEAarch64 mirrors /boot on SLES aarch64: the
// bootable kernel is Image-<kver> with no vmlinuz-<kver>, and /boot/vmlinuz
// points at the gzipped ELF vmlinux-<kver>.gz. The Image file must be chosen,
// never the vmlinux one, and the /boot/initrd symlink must be ignored.
func TestFindBootFiles_SUSEAarch64(t *testing.T) {
	const (
		kver      = "6.4.0-150700.53.87-64kb"
		otherKver = "6.4.0-150700.53.87-default"
	)
	root := t.TempDir()
	writeBootFiles(t, root, []string{kver, otherKver}, map[string]time.Duration{
		"Image-" + kver:           0,
		"vmlinux-" + kver + ".gz": 0,
		"initrd-" + kver:          0,
		"config-" + kver:          0,
		"System.map-" + kver:      0,
	})
	for link, target := range map[string]string{
		"initrd":  "initrd-" + kver,
		"vmlinuz": "vmlinux-" + kver + ".gz",
	} {
		if err := os.Symlink(target, filepath.Join(root, "boot", link)); err != nil {
			t.Fatal(err)
		}
	}
	assertBootFiles(t, root, kver, "initrd-"+kver, "Image-"+kver)
}

// TestFindBootFiles_SUSEDefaultSymlink checks that SUSE's
// /boot/vmlinuz -> vmlinux-<kver>.gz link still selects the default kernel
// over a higher version.
func TestFindBootFiles_SUSEDefaultSymlink(t *testing.T) {
	const (
		oldKver = "6.4.0-150700.51.1-64kb"
		newKver = "6.4.0-150700.53.87-64kb"
	)
	root := t.TempDir()
	writeBootFiles(t, root, []string{oldKver, newKver}, map[string]time.Duration{
		"Image-" + oldKver:           0,
		"Image-" + newKver:           0,
		"vmlinux-" + oldKver + ".gz": 0,
		"vmlinux-" + newKver + ".gz": 0,
		"initrd-" + oldKver:          0,
		"initrd-" + newKver:          0,
	})
	if err := os.Symlink("vmlinux-"+oldKver+".gz", filepath.Join(root, "boot", "vmlinuz")); err != nil {
		t.Fatal(err)
	}
	assertBootFiles(t, root, oldKver, "initrd-"+oldKver, "Image-"+oldKver)
}

// TestFindBootFiles_PrefersVmlinuz checks that vmlinuz-<kver> wins over
// Image-<kver> when an image somehow carries both.
func TestFindBootFiles_PrefersVmlinuz(t *testing.T) {
	const kver = "6.12.0-55.el10.aarch64"
	root := t.TempDir()
	writeBootFiles(t, root, []string{kver}, map[string]time.Duration{
		"vmlinuz-" + kver:            0,
		"Image-" + kver:              0,
		"initramfs-" + kver + ".img": 0,
	})
	assertBootVmlinuz(t, root, kver, "initramfs-"+kver+".img")
}

// TestFindBootFiles_Vmlinux accepts an uncompressed vmlinux-<kver> kernel,
// and checks that a default symlink pointing at it is honored.
func TestFindBootFiles_Vmlinux(t *testing.T) {
	const (
		oldKver = "6.4.0-150700.51.1-default"
		newKver = "6.4.0-150700.53.87-default"
	)
	root := t.TempDir()
	writeBootFiles(t, root, []string{oldKver, newKver}, map[string]time.Duration{
		"vmlinux-" + oldKver: 0,
		"vmlinux-" + newKver: 0,
		"initrd-" + oldKver:  0,
		"initrd-" + newKver:  0,
	})
	assertBootFiles(t, root, newKver, "initrd-"+newKver, "vmlinux-"+newKver)

	if err := os.Symlink("vmlinux-"+oldKver, filepath.Join(root, "boot", "vmlinuz")); err != nil {
		t.Fatal(err)
	}
	assertBootFiles(t, root, oldKver, "initrd-"+oldKver, "vmlinux-"+oldKver)
}

// TestFindBootFiles_KernelPreference checks the kernelPrefixes order when
// an image carries more than one kernel name for the same version.
func TestFindBootFiles_KernelPreference(t *testing.T) {
	const kver = "6.4.0-150700.53.87-64kb"
	root := t.TempDir()
	writeBootFiles(t, root, []string{kver}, map[string]time.Duration{
		"Image-" + kver:   0,
		"vmlinux-" + kver: 0,
		"initrd-" + kver:  0,
	})
	assertBootFiles(t, root, kver, "initrd-"+kver, "Image-"+kver)
}

func TestFindBootFiles_NoneFound(t *testing.T) {
	root := t.TempDir()
	// An initramfs without its kernel is not bootable and must not be chosen,
	// and a gzipped vmlinux is not a bootable kernel.
	writeBootFiles(t, root, nil, map[string]time.Duration{
		"initramfs-6.1.0.img":   0,
		"initrd-6.4.0-64kb":     0,
		"vmlinux-6.4.0-64kb.gz": 0,
	})
	if _, err := FindBootFiles(root); err == nil {
		t.Error("expected error when no initramfs has a matching vmlinuz")
	}
}

func TestCompareKernelVersions(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"6.10.0", "6.9.0", 1},
		{"6.9.0-1-amd64", "6.10.0-1-amd64", -1},
		{"5.14.0-427.el9.x86_64", "5.14.0-362.24.1.el9_3.x86_64", 1},
		{"5.14.0-362.24.1.el9_3.x86_64", "5.14.0-362.el9.x86_64", 1},
		{"6.12.0-55.94.1.el10_0.x86_64", "6.12.0-55.94.1.el10_0.x86_64", 0},
		{"6.1.0-18-amd64", "6.1.0-9-amd64", 1},
		{"5.15.0-91-generic", "5.15.0-101-generic", -1},
		{"6.1", "6.1.0", -1},
		{"6.1~rc1", "6.1", -1},
		{"6.1.0", "6.1.a", 1},
		{"6.01", "6.1", -1}, // rpm-equal; falls back to string order
	}
	for _, tt := range tests {
		if got := compareKernelVersions(tt.a, tt.b); got != tt.want {
			t.Errorf("compareKernelVersions(%q, %q) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
		if got := compareKernelVersions(tt.b, tt.a); got != -tt.want {
			t.Errorf("compareKernelVersions(%q, %q) = %d, want %d", tt.b, tt.a, got, -tt.want)
		}
	}
}

func TestInitramfsPatterns(t *testing.T) {
	tests := []struct {
		name    string
		kver    string
		pattern string
	}{
		{
			name:    "RHEL/Rocky style",
			kver:    "5.14.0-362.el9.x86_64",
			pattern: "initramfs-5.14.0-362.el9.x86_64.img",
		},
		{
			name:    "Debian style",
			kver:    "6.1.0-18-amd64",
			pattern: "initrd-6.1.0-18-amd64",
		},
		{
			name:    "Ubuntu style",
			kver:    "5.15.0-91-generic",
			pattern: "initrd.img-5.15.0-91-generic",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !strings.Contains(tt.pattern, tt.kver) {
				t.Errorf("Pattern %s should contain kernel version %s", tt.pattern, tt.kver)
			}
		})
	}
}

func TestVmlinuzPattern(t *testing.T) {
	kver := "5.14.0-362.el9.x86_64"
	expected := "vmlinuz-" + kver

	if !strings.HasPrefix(expected, "vmlinuz-") {
		t.Error("vmlinuz pattern should start with 'vmlinuz-'")
	}

	if !strings.Contains(expected, kver) {
		t.Error("vmlinuz pattern should contain kernel version")
	}
}
