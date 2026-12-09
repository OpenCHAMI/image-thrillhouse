// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package s3

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// recordingS3 stands in for an S3-compatible endpoint and records the object
// paths that were HEAD'd, so a test can assert which keys Exists probed.
type recordingS3 struct {
	mu      sync.Mutex
	probed  []string
	present map[string]bool
}

func (r *recordingS3) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.probed = append(r.probed, req.URL.Path)
	found := r.present[req.URL.Path]
	r.mu.Unlock()
	if !found {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// TestExists_ProbesOnlyPrimaryTag pins the contract that Exists probes exactly
// the key Publish writes. Probing every tag made --skip-if-exists unsatisfiable
// for any config with more than one tag: only tags[0] is ever uploaded, so the
// probe for tags[1] reported "missing" on every run and the build never skipped.
func TestExists_ProbesOnlyPrimaryTag(t *testing.T) {
	srv := &recordingS3{present: map[string]bool{
		"/test-bucket/img/1.0/x86_64/rootfs.squashfs": true,
	}}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	p := New(ts.URL, "test-bucket", "img/", "x86_64", "access", "secret", true, false)

	ok, err := p.Exists(context.Background(), "test-image", []string{"1.0", "latest"}, "")
	if err != nil {
		t.Fatalf("Exists returned error: %v", err)
	}
	if !ok {
		t.Error("Expected Exists to report true when the primary tag is materialized")
	}
	if len(srv.probed) != 1 {
		t.Errorf("Expected exactly one probe (the primary tag), got %d: %v", len(srv.probed), srv.probed)
	}
}

// TestExists_MissingPrimaryTag confirms a genuine 404 is (false, nil) rather
// than an error, so the first build of a new image isn't blocked by the probe.
func TestExists_MissingPrimaryTag(t *testing.T) {
	srv := &recordingS3{present: map[string]bool{}}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	p := New(ts.URL, "test-bucket", "img/", "x86_64", "access", "secret", true, false)

	ok, err := p.Exists(context.Background(), "test-image", []string{"1.0"}, "")
	if err != nil {
		t.Fatalf("Exists returned error on a missing object: %v", err)
	}
	if ok {
		t.Error("Expected Exists to report false when the rootfs key is absent")
	}
}

func TestNew(t *testing.T) {
	tests := []struct {
		name                 string
		endpoint             string
		bucket               string
		prefix               string
		arch                 string
		accessKey            string
		secretKey            string
		promoteSquashfs      bool
		includeKernelVersion bool
	}{
		{
			name:                 "AWS S3",
			endpoint:             "https://s3.amazonaws.com",
			bucket:               "boot-images",
			prefix:               "compute/",
			arch:                 "x86_64",
			accessKey:            "AKIAIOSFODNN7EXAMPLE",
			secretKey:            "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
			promoteSquashfs:      true,
			includeKernelVersion: false,
		},
		{
			name:                 "MinIO",
			endpoint:             "http://localhost:9000",
			bucket:               "images",
			prefix:               "test/",
			arch:                 "aarch64",
			accessKey:            "minioadmin",
			secretKey:            "minioadmin",
			promoteSquashfs:      true,
			includeKernelVersion: false,
		},
		{
			name:                 "custom S3, no arch",
			endpoint:             "https://s3.example.com",
			bucket:               "boot",
			prefix:               "",
			arch:                 "",
			accessKey:            "access",
			secretKey:            "secret",
			promoteSquashfs:      true,
			includeKernelVersion: false,
		},
		{
			name:                 "kernel version enabled",
			endpoint:             "https://s3.example.com",
			bucket:               "boot",
			prefix:               "img/",
			arch:                 "x86_64",
			accessKey:            "access",
			secretKey:            "secret",
			promoteSquashfs:      true,
			includeKernelVersion: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pub := New(tt.endpoint, tt.bucket, tt.prefix, tt.arch, tt.accessKey, tt.secretKey, tt.promoteSquashfs, tt.includeKernelVersion)
			if pub == nil {
				t.Fatal("New() returned nil")
			}
			if pub.endpoint != tt.endpoint {
				t.Errorf("endpoint = %v, want %v", pub.endpoint, tt.endpoint)
			}
			if pub.bucket != tt.bucket {
				t.Errorf("bucket = %v, want %v", pub.bucket, tt.bucket)
			}
			if pub.prefix != tt.prefix {
				t.Errorf("prefix = %v, want %v", pub.prefix, tt.prefix)
			}
			if pub.arch != tt.arch {
				t.Errorf("arch = %v, want %v", pub.arch, tt.arch)
			}
			if pub.accessKey != tt.accessKey {
				t.Errorf("accessKey = %v, want %v", pub.accessKey, tt.accessKey)
			}
			if pub.secretKey != tt.secretKey {
				t.Errorf("secretKey = %v, want %v", pub.secretKey, tt.secretKey)
			}
			if pub.promoteSquashfs != tt.promoteSquashfs {
				t.Errorf("promoteSquashfs = %v, want %v", pub.promoteSquashfs, tt.promoteSquashfs)
			}
			if pub.includeKernelVersion != tt.includeKernelVersion {
				t.Errorf("includeKernelVersion = %v, want %v", pub.includeKernelVersion, tt.includeKernelVersion)
			}
		})
	}
}

func TestS3Publisher_Type(t *testing.T) {
	pub := New("https://s3.amazonaws.com", "bucket", "prefix/", "x86_64", "key", "secret", true, false)

	if _, ok := interface{}(pub).(*S3Publisher); !ok {
		t.Error("New() did not return *S3Publisher")
	}
}

// TestObjectKeys pins the published layout: all three artifacts have fixed,
// generic names under the tag's directory.
func TestObjectKeys(t *testing.T) {
	tests := []struct {
		name             string
		prefix           string
		arch             string
		tag              string
		kernelVersion    string
		includeKernelVer bool
		wantRootfs       string
		wantKernel       string
		wantInitramfs    string
	}{
		{
			name:   "prefix and arch, no kernel version",
			prefix: "compute/", arch: "x86_64", tag: "release-0.0.1",
			kernelVersion: "5.14.0-427", includeKernelVer: false,
			wantRootfs:    "compute/release-0.0.1/x86_64/rootfs.squashfs",
			wantKernel:    "compute/release-0.0.1/x86_64/vmlinuz",
			wantInitramfs: "compute/release-0.0.1/x86_64/initramfs.img",
		},
		{
			name:   "no arch segment when arch empty",
			prefix: "compute/", arch: "", tag: "abc123",
			kernelVersion: "5.14.0-427", includeKernelVer: false,
			wantRootfs:    "compute/abc123/rootfs.squashfs",
			wantKernel:    "compute/abc123/vmlinuz",
			wantInitramfs: "compute/abc123/initramfs.img",
		},
		{
			name:   "no prefix",
			prefix: "", arch: "aarch64", tag: "release-1.0",
			kernelVersion: "6.1.0-18", includeKernelVer: false,
			wantRootfs:    "release-1.0/aarch64/rootfs.squashfs",
			wantKernel:    "release-1.0/aarch64/vmlinuz",
			wantInitramfs: "release-1.0/aarch64/initramfs.img",
		},
		{
			name:   "omnia release-tag layout",
			prefix: "slurm_control_node_rhel_10_0_x86_64/rhel-slurm-imgth/", arch: "", tag: "10.0",
			kernelVersion: "5.14.0-427", includeKernelVer: false,
			wantRootfs:    "slurm_control_node_rhel_10_0_x86_64/rhel-slurm-imgth/10.0/rootfs.squashfs",
			wantKernel:    "slurm_control_node_rhel_10_0_x86_64/rhel-slurm-imgth/10.0/vmlinuz",
			wantInitramfs: "slurm_control_node_rhel_10_0_x86_64/rhel-slurm-imgth/10.0/initramfs.img",
		},
		{
			name:   "kernel version included",
			prefix: "compute/", arch: "x86_64", tag: "release-0.0.1",
			kernelVersion: "5.14.0-427.el9.x86_64", includeKernelVer: true,
			wantRootfs:    "compute/release-0.0.1/x86_64/rootfs.squashfs",
			wantKernel:    "compute/release-0.0.1/x86_64/vmlinuz-5.14.0-427.el9.x86_64",
			wantInitramfs: "compute/release-0.0.1/x86_64/initramfs-5.14.0-427.el9.x86_64.img",
		},
		{
			name:   "kernel version included with short version",
			prefix: "compute/", arch: "aarch64", tag: "v1.2.3",
			kernelVersion: "6.1.0-18-amd64", includeKernelVer: true,
			wantRootfs:    "compute/v1.2.3/aarch64/rootfs.squashfs",
			wantKernel:    "compute/v1.2.3/aarch64/vmlinuz-6.1.0-18-amd64",
			wantInitramfs: "compute/v1.2.3/aarch64/initramfs-6.1.0-18-amd64.img",
		},
		{
			name:   "kernel version enabled but empty kernel version string",
			prefix: "compute/", arch: "x86_64", tag: "release-0.0.1",
			kernelVersion: "", includeKernelVer: true,
			wantRootfs:    "compute/release-0.0.1/x86_64/rootfs.squashfs",
			wantKernel:    "compute/release-0.0.1/x86_64/vmlinuz",
			wantInitramfs: "compute/release-0.0.1/x86_64/initramfs.img",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pub := New("", "", tt.prefix, tt.arch, "", "", true, tt.includeKernelVer)
			rootfs, kernel, initramfs := pub.objectKeys(tt.tag, tt.kernelVersion)
			if rootfs != tt.wantRootfs {
				t.Errorf("rootfs = %q, want %q", rootfs, tt.wantRootfs)
			}
			if kernel != tt.wantKernel {
				t.Errorf("kernel = %q, want %q", kernel, tt.wantKernel)
			}
			if initramfs != tt.wantInitramfs {
				t.Errorf("initramfs = %q, want %q", initramfs, tt.wantInitramfs)
			}
		})
	}
}

// TestRootfsKey pins the invariant that makes Exists work: the rootfs key must
// be derivable from prefix/tag/arch alone, because Exists is called before any
// image is pulled or mounted, and must match what Publish writes.
func TestRootfsKey(t *testing.T) {
	pub := New("", "", "compute/", "x86_64", "", "", true, false)

	want := "compute/10.0/x86_64/rootfs.squashfs"
	if got := pub.rootfsKey("10.0"); got != want {
		t.Errorf("rootfsKey = %q, want %q", got, want)
	}
	if rootfs, _, _ := pub.objectKeys("10.0", "5.14.0-427"); rootfs != want {
		t.Errorf("objectKeys rootfs = %q, want %q", rootfs, want)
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

func assertBootInitramfs(t *testing.T, root, wantKver, wantName string) {
	t.Helper()
	assertBootFiles(t, root, wantKver, wantName, "vmlinuz-"+wantKver)
}

func assertBootFiles(t *testing.T, root, wantKver, wantInitramfs, wantKernel string) {
	t.Helper()
	initramfs, kernel, kver, err := (&S3Publisher{}).findBootInitramfs(root)
	if err != nil {
		t.Fatalf("findBootInitramfs: %v", err)
	}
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

// TestFindBootInitramfs covers the case /lib/modules can't disambiguate:
// modules for several kernels are present. The highest kernel version must
// win even when an older kernel's initramfs was rebuilt more recently, and
// kdump and rescue images must be ignored even when they are newest.
func TestFindBootInitramfs(t *testing.T) {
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
	assertBootInitramfs(t, root, newKver, "initramfs-"+newKver+".img")
}

// TestFindBootInitramfs_EqualMtimes is the regression for selection by
// filename: with identical mtimes (common in image layers), 6.10 must beat
// 6.9 even though "6.9" sorts after "6.10" as a string.
func TestFindBootInitramfs_EqualMtimes(t *testing.T) {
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
	assertBootInitramfs(t, root, kver10, "initrd.img-"+kver10)
}

// TestFindBootInitramfs_DefaultSymlink checks that a distro's default-kernel
// symlink overrides version ordering, at either supported location.
func TestFindBootInitramfs_DefaultSymlink(t *testing.T) {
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
			assertBootInitramfs(t, root, oldKver, "initrd.img-"+oldKver)
		})
	}
}

// TestFindBootInitramfs_DanglingDefault ignores a default symlink naming a
// kernel that has no usable initramfs, falling back to version ordering.
func TestFindBootInitramfs_DanglingDefault(t *testing.T) {
	const kver = "6.1.0-18-amd64"
	root := t.TempDir()
	writeBootFiles(t, root, []string{kver}, map[string]time.Duration{
		"vmlinuz-" + kver:    0,
		"initrd.img-" + kver: 0,
	})
	if err := os.Symlink("boot/vmlinuz-6.1.0-99-amd64", filepath.Join(root, "vmlinuz")); err != nil {
		t.Fatal(err)
	}
	assertBootInitramfs(t, root, kver, "initrd.img-"+kver)
}

// TestFindBootInitramfs_SUSEAarch64 mirrors /boot on SLES aarch64: the
// bootable kernel is Image-<kver> with no vmlinuz-<kver>, and /boot/vmlinuz
// points at the gzipped ELF vmlinux-<kver>.gz. The Image file must be chosen,
// never the vmlinux one, and the /boot/initrd symlink must be ignored.
func TestFindBootInitramfs_SUSEAarch64(t *testing.T) {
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

// TestFindBootInitramfs_SUSEDefaultSymlink checks that SUSE's
// /boot/vmlinuz -> vmlinux-<kver>.gz link still selects the default kernel
// over a higher version.
func TestFindBootInitramfs_SUSEDefaultSymlink(t *testing.T) {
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

// TestFindBootInitramfs_PrefersVmlinuz checks that vmlinuz-<kver> wins over
// Image-<kver> when an image somehow carries both.
func TestFindBootInitramfs_PrefersVmlinuz(t *testing.T) {
	const kver = "6.12.0-55.el10.aarch64"
	root := t.TempDir()
	writeBootFiles(t, root, []string{kver}, map[string]time.Duration{
		"vmlinuz-" + kver:            0,
		"Image-" + kver:              0,
		"initramfs-" + kver + ".img": 0,
	})
	assertBootInitramfs(t, root, kver, "initramfs-"+kver+".img")
}

// TestFindBootInitramfs_Vmlinux accepts an uncompressed vmlinux-<kver> kernel,
// and checks that a default symlink pointing at it is honored.
func TestFindBootInitramfs_Vmlinux(t *testing.T) {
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

// TestFindBootInitramfs_KernelPreference checks the kernelPrefixes order when
// an image carries more than one kernel name for the same version.
func TestFindBootInitramfs_KernelPreference(t *testing.T) {
	const kver = "6.4.0-150700.53.87-64kb"
	root := t.TempDir()
	writeBootFiles(t, root, []string{kver}, map[string]time.Duration{
		"Image-" + kver:   0,
		"vmlinux-" + kver: 0,
		"initrd-" + kver:  0,
	})
	assertBootFiles(t, root, kver, "initrd-"+kver, "Image-"+kver)
}

func TestFindBootInitramfs_NoneFound(t *testing.T) {
	root := t.TempDir()
	// An initramfs without its kernel is not bootable and must not be chosen,
	// and a gzipped vmlinux is not a bootable kernel.
	writeBootFiles(t, root, nil, map[string]time.Duration{
		"initramfs-6.1.0.img":   0,
		"initrd-6.4.0-64kb":     0,
		"vmlinux-6.4.0-64kb.gz": 0,
	})
	if _, _, _, err := (&S3Publisher{}).findBootInitramfs(root); err == nil {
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
