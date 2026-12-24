// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package squashfs

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/openchami/image-thrillhouse/internal/container"
)

// fakeContainer only knows where its rootfs is mounted, which is all Publish
// reads. Any other call panics on the nil interface.
type fakeContainer struct {
	container.Container
	mountPath string
}

func (f *fakeContainer) MountPath() string { return f.mountPath }

// newRootfs creates the given files (relative paths, contents = path) under a
// fresh root.
func newRootfs(t *testing.T, paths ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, p := range paths {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(p), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestPublish(t *testing.T) {
	if _, err := exec.LookPath("mksquashfs"); err != nil {
		t.Skip("mksquashfs not installed; skipping end-to-end publish test")
	}

	const kver = "5.14.0-362.el9.x86_64"
	kernel := []string{
		"lib/modules/" + kver + "/modules.dep",
		"boot/vmlinuz-" + kver,
		"boot/initramfs-" + kver + ".img",
	}
	tests := []struct {
		name    string
		arch    string
		paths   []string
		want    []string // files in the output directory
		wantErr bool
	}{
		{
			name:  "single-arch",
			paths: kernel,
			want:  []string{"compute-1.0.initramfs.img", "compute-1.0.squashfs", "compute-1.0.vmlinuz"},
		},
		{
			name:  "multi-arch",
			arch:  "x86_64",
			paths: kernel,
			want:  []string{"compute-1.0-x86_64.initramfs.img", "compute-1.0-x86_64.squashfs", "compute-1.0-x86_64.vmlinuz"},
		},
		{
			name:  "leftover modules of a removed kernel",
			paths: append([]string{"lib/modules/4.18.0-1.old.x86_64/extra/old.ko"}, kernel...),
			want:  []string{"compute-1.0.initramfs.img", "compute-1.0.squashfs", "compute-1.0.vmlinuz"},
		},
		{
			name:  "no kernel",
			paths: []string{"etc/os-release"},
			want:  []string{"compute-1.0.squashfs"},
		},
		{
			// Must fail before mksquashfs, or Exists would report the
			// leftover .squashfs as published.
			name:    "kernel without initramfs",
			paths:   kernel[:2],
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := t.TempDir()
			pub := New(out, tt.arch)
			c := &fakeContainer{mountPath: newRootfs(t, tt.paths...)}
			err := pub.Publish(context.Background(), c, "compute", []string{"1.0"}, nil)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Publish error = %v, wantErr %v", err, tt.wantErr)
			}

			entries, err := os.ReadDir(out)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, e := range entries {
				got = append(got, e.Name())
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("output files = %q, want %q", got, tt.want)
			}

			exists, err := pub.Exists(context.Background(), "compute", []string{"1.0"}, "")
			if err != nil {
				t.Fatal(err)
			}
			if exists == tt.wantErr {
				t.Errorf("Exists = %v after Publish with wantErr %v", exists, tt.wantErr)
			}

			if len(tt.want) == 3 {
				_, vmlinuz, initramfs := pub.outputPaths("compute", "1.0")
				for path, want := range map[string]string{vmlinuz: kernel[1], initramfs: kernel[2]} {
					content, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if string(content) != want {
						t.Errorf("%s was copied from %q, want %q", filepath.Base(path), content, want)
					}
				}
			}
		})
	}
}

func TestNew(t *testing.T) {
	tests := []struct {
		name string
		path string
		arch string
	}{
		{
			name: "absolute path no arch",
			path: "/output/images",
			arch: "",
		},
		{
			name: "relative path no arch",
			path: "./output",
			arch: "",
		},
		{
			name: "home directory no arch",
			path: "~/images",
			arch: "",
		},
		{
			name: "with arch x86_64",
			path: "/output/images",
			arch: "x86_64",
		},
		{
			name: "with arch aarch64",
			path: "/output/images",
			arch: "aarch64",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pub := New(tt.path, tt.arch)
			if pub == nil {
				t.Fatal("New() returned nil")
			}
			if pub.path != tt.path {
				t.Errorf("New() path = %v, want %v", pub.path, tt.path)
			}
			if pub.arch != tt.arch {
				t.Errorf("New() arch = %v, want %v", pub.arch, tt.arch)
			}
		})
	}
}

func TestSquashfsPublisher_Type(t *testing.T) {
	pub := New("/output", "")

	if _, ok := interface{}(pub).(*SquashfsPublisher); !ok {
		t.Error("New() did not return *SquashfsPublisher")
	}
}

func TestRemoveArtifacts(t *testing.T) {
	dir := t.TempDir()
	paths := []string{
		filepath.Join(dir, "image.squashfs"),
		filepath.Join(dir, "image.vmlinuz"),
		filepath.Join(dir, "image.initramfs.img"),
	}
	for _, path := range paths {
		if err := os.WriteFile(path, []byte("artifact"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	removeArtifacts(slog.Default(), paths...)
	for _, path := range paths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("artifact %s still exists; err = %v", path, err)
		}
	}
}
