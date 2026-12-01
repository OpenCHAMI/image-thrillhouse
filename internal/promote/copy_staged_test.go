// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package promote

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/openchami/image-thrillhouse/internal/publisher"
	s3pub "github.com/openchami/image-thrillhouse/internal/publisher/s3"
)

// fakeS3 serves HEAD and CopyObject over a set of object paths.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string]bool
	copies  int
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch req.Method {
	case http.MethodHead:
		if !f.objects[req.URL.Path] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", "10")
	case http.MethodPut:
		src := "/" + strings.TrimPrefix(req.Header.Get("X-Amz-Copy-Source"), "/")
		if !f.objects[src] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f.objects[req.URL.Path] = true
		f.copies++
		fmt.Fprint(w, `<CopyObjectResult><ETag>"etag"</ETag></CopyObjectResult>`)
	}
}

func artifacts(prefix, tag string) []string {
	base := "/b/" + prefix + tag + "/x86_64/"
	return []string{base + "rootfs.squashfs", base + "vmlinuz", base + "initramfs.img"}
}

func newFake(t *testing.T, paths ...string) (*fakeS3, *s3pub.S3Publisher, *s3pub.S3Publisher) {
	f := &fakeS3{objects: map[string]bool{}}
	for _, p := range paths {
		f.objects[p] = true
	}
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	staged := s3pub.New(ts.URL, "b", "stage/", "x86_64", "a", "s", true, false)
	dst := s3pub.New(ts.URL, "b", "rel/", "x86_64", "a", "s", true, false)
	return f, staged, dst
}

func TestCopyStagedToS3_NoStagingFallsBack(t *testing.T) {
	_, _, dst := newFake(t)
	copied, err := CopyStagedToS3(context.Background(), nil, dst, "abc", "r1", false)
	if err != nil || copied {
		t.Fatalf("nil staged = %v, %v; want false, nil", copied, err)
	}
}

func TestCopyStagedToS3_IncompleteFallsBack(t *testing.T) {
	f, staged, dst := newFake(t, artifacts("stage/", "abc")[0])
	copied, err := CopyStagedToS3(context.Background(), staged, dst, "abc", "r1", false)
	if err != nil || copied || f.copies != 0 {
		t.Fatalf("incomplete staging = %v, %v (%d copies); want false, nil, 0", copied, err, f.copies)
	}
}

func TestCopyStagedToS3_Copies(t *testing.T) {
	f, staged, dst := newFake(t, artifacts("stage/", "abc")...)
	copied, err := CopyStagedToS3(context.Background(), staged, dst, "abc", "r1", false)
	if err != nil || !copied {
		t.Fatalf("complete staging = %v, %v; want true, nil", copied, err)
	}
	for _, p := range artifacts("rel/", "r1") {
		if !f.objects[p] {
			t.Errorf("release object %s not written", p)
		}
	}
}

func TestCopyStagedToS3_ExistingReleaseNeedsForce(t *testing.T) {
	paths := append(artifacts("stage/", "abc"), artifacts("rel/", "r1")...)
	_, staged, dst := newFake(t, paths...)
	if _, err := CopyStagedToS3(context.Background(), staged, dst, "abc", "r1", false); err == nil ||
		!strings.Contains(err.Error(), "already materialized") {
		t.Fatalf("expected an already-materialized error, got %v", err)
	}
	if copied, err := CopyStagedToS3(context.Background(), staged, dst, "abc", "r1", true); err != nil || !copied {
		t.Fatalf("with force = %v, %v; want true, nil", copied, err)
	}
}

// existingPublisher reports every release as already materialized.
type existingPublisher struct{ s3pub.S3Publisher }

func (*existingPublisher) Exists(ctx context.Context, name string, tags []string, kernelVersion string) (bool, error) {
	return true, nil
}

// Without --force, destinations that already hold the release each get their
// own error, and with nothing left to write the image is never pulled (a pull
// here would fail: there is no registry).
func TestMaterializeToS3_ExistingReleasesSkipPull(t *testing.T) {
	dsts := []publisher.Publisher{&existingPublisher{}, &existingPublisher{}}
	errs := MaterializeToS3(context.Background(), RegistrySource{URL: "invalid.example", Name: "x", Tag: "t"},
		dsts, "x", "r1", false)
	if len(errs) != 2 {
		t.Fatalf("got %d errors, want one per destination", len(errs))
	}
	for i, err := range errs {
		if err == nil || !strings.Contains(err.Error(), "already materialized") {
			t.Errorf("destination %d: got %v, want already-materialized", i, err)
		}
	}
}
