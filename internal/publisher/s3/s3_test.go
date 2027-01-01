// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package s3

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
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
