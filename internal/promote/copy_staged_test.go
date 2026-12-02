// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package promote

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	s3pub "github.com/openchami/image-thrillhouse/internal/publisher/s3"
)

// fakeS3 serves HEAD and CopyObject over a set of objects, each with the
// source-tag metadata it carries ("" for none).
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string]string // path -> source tag
	copies  int
}

const sourceHeader = "X-Amz-Meta-Source-Tag"

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch req.Method {
	case http.MethodHead:
		src, ok := f.objects[req.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if src != "" {
			w.Header().Set(sourceHeader, src)
		}
		w.Header().Set("Content-Length", "10")
	case http.MethodPut:
		src := "/" + strings.TrimPrefix(req.Header.Get("X-Amz-Copy-Source"), "/")
		if _, ok := f.objects[src]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f.objects[req.URL.Path] = req.Header.Get(sourceHeader)
		f.copies++
		fmt.Fprint(w, `<CopyObjectResult><ETag>"etag"</ETag></CopyObjectResult>`)
	}
}

func artifacts(prefix, tag string) []string {
	base := "/b/" + prefix + tag + "/x86_64/"
	return []string{base + "rootfs.squashfs", base + "vmlinuz", base + "initramfs.img"}
}

// newFake serves objects (path -> source tag) and returns publishers for the
// staging and release prefixes.
func newFake(t *testing.T, objects map[string]string) (*fakeS3, *s3pub.S3Publisher, *s3pub.S3Publisher) {
	f := &fakeS3{objects: objects}
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	staged := s3pub.New(ts.URL, "b", "stage/", "x86_64", "a", "s", true, false).AllowOverwrite()
	dst := s3pub.New(ts.URL, "b", "rel/", "x86_64", "a", "s", true, false)
	return f, staged, dst
}

// withSource maps every path to source.
func withSource(source string, paths ...string) map[string]string {
	out := map[string]string{}
	for _, p := range paths {
		out[p] = source
	}
	return out
}

func TestCopyStagedToS3_NoStagingFallsBack(t *testing.T) {
	_, _, dst := newFake(t, map[string]string{})
	copied, err := CopyStagedToS3(context.Background(), nil, dst, "abc", "r1")
	if err != nil || copied {
		t.Fatalf("nil staged = %v, %v; want false, nil", copied, err)
	}
}

func TestCopyStagedToS3_IncompleteFallsBack(t *testing.T) {
	f, staged, dst := newFake(t, withSource("abc", artifacts("stage/", "abc")[0]))
	copied, err := CopyStagedToS3(context.Background(), staged, dst, "abc", "r1")
	if err != nil || copied || f.copies != 0 {
		t.Fatalf("incomplete staging = %v, %v (%d copies); want false, nil, 0", copied, err, f.copies)
	}
}

func TestCopyStagedToS3_Copies(t *testing.T) {
	f, staged, dst := newFake(t, withSource("abc", artifacts("stage/", "abc")...))
	copied, err := CopyStagedToS3(context.Background(), staged, dst, "abc", "r1")
	if err != nil || !copied {
		t.Fatalf("complete staging = %v, %v; want true, nil", copied, err)
	}
	for _, p := range artifacts("rel/", "r1") {
		if src, ok := f.objects[p]; !ok || src != "abc" {
			t.Errorf("release object %s: present=%v source=%q, want source abc", p, ok, src)
		}
	}
}

// An include-kernel-version destination needs the image's kernel version,
// which staging doesn't record, so promote materializes from the registry.
func TestCopyStagedToS3_IncludeKernelVersionFallsBack(t *testing.T) {
	f, staged, _ := newFake(t, withSource("abc", artifacts("stage/", "abc")...))
	dst := s3pub.New("http://unused.invalid", "b", "rel/", "x86_64", "a", "s", true, true)
	copied, err := CopyStagedToS3(context.Background(), staged, dst, "abc", "r1")
	if err != nil || copied || f.copies != 0 {
		t.Fatalf("include-kernel-version = %v, %v (%d copies); want false, nil, 0", copied, err, f.copies)
	}
}

// Rerunning a finished release is a no-op; a release holding another content
// tag's artifacts is refused. There is no force for s3.
func TestCopyStagedToS3_NeverOverwritesRelease(t *testing.T) {
	objects := withSource("abc", append(artifacts("stage/", "abc"), artifacts("rel/", "r1")...)...)
	f, staged, dst := newFake(t, objects)
	if copied, err := CopyStagedToS3(context.Background(), staged, dst, "abc", "r1"); err != nil || !copied {
		t.Fatalf("rerun of a finished release = %v, %v; want true, nil", copied, err)
	}
	if f.copies != 0 {
		t.Errorf("finished release rewritten (%d copies)", f.copies)
	}

	f.objects[artifacts("rel/", "r1")[0]] = "other"
	if _, err := CopyStagedToS3(context.Background(), staged, dst, "abc", "r1"); !errors.Is(err, s3pub.ErrOverwrite) {
		t.Fatalf("release from another content tag: got %v, want ErrOverwrite", err)
	}
	if f.copies != 0 {
		t.Errorf("refused promote still copied (%d copies)", f.copies)
	}
}

// Destinations already finished from this content tag are done before any
// pull, and one holding another tag's release fails — each with its own result.
// (A pull here would fail: there is no registry.)
func TestMaterializeToS3_SkipsOrRefusesBeforePull(t *testing.T) {
	_, _, done := newFake(t, withSource("abc", artifacts("rel/", "r1")...))
	_, _, taken := newFake(t, withSource("other", artifacts("rel/", "r1")...))

	errs := MaterializeToS3(context.Background(), RegistrySource{URL: "invalid.example", Name: "x", Tag: "abc"},
		[]*s3pub.S3Publisher{done, taken}, "x", "r1")
	if len(errs) != 2 {
		t.Fatalf("got %d results, want one per destination", len(errs))
	}
	if errs[0] != nil {
		t.Errorf("finished destination: got %v, want nil", errs[0])
	}
	if !errors.Is(errs[1], s3pub.ErrOverwrite) {
		t.Errorf("destination holding another release: got %v, want ErrOverwrite", errs[1])
	}
}
