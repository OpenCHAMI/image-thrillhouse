// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package s3

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// fakeSquashFS replaces buildSquashFS with one that writes an empty file and
// counts builds.
func fakeSquashFS(t *testing.T) *atomic.Int32 {
	var builds atomic.Int32
	dir := t.TempDir()
	old := buildSquashFS
	buildSquashFS = func(ctx context.Context, mountPath, name, tag string) (string, error) {
		n := builds.Add(1)
		path := filepath.Join(dir, filepath.Base(mountPath)+string(rune('0'+n)))
		return path, os.WriteFile(path, nil, 0o644)
	}
	t.Cleanup(func() { buildSquashFS = old })
	return &builds
}

func TestSquashCache_BuildsOncePerRootfs(t *testing.T) {
	builds := fakeSquashFS(t)
	c := NewSquashCache()

	var wg sync.WaitGroup
	paths := make([]string, 8)
	for i := range paths {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			if paths[i], err = c.get(context.Background(), "/mnt/a", "img", "tag"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if builds.Load() != 1 {
		t.Errorf("built %d times for one rootfs, want 1", builds.Load())
	}
	for _, p := range paths {
		if p != paths[0] {
			t.Errorf("callers got different files: %v", paths)
			break
		}
	}

	other, err := c.get(context.Background(), "/mnt/b", "img", "tag")
	if err != nil {
		t.Fatal(err)
	}
	if builds.Load() != 2 || other == paths[0] {
		t.Errorf("a second rootfs must get its own build (builds=%d)", builds.Load())
	}

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, p := range []string{paths[0], other} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s not removed by Close", p)
		}
	}
}
