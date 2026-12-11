// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package s3

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// copyS3 stands in for an S3-compatible endpoint holding objects by path
// ("/<bucket>/<key>"). It serves HEAD, DELETE and single-request CopyObject,
// recording the order objects were copied in, plus enough of multipart upload
// to run a multipart copy. Objects carry their source-tag metadata.
type copyS3 struct {
	mu      sync.Mutex
	objects map[string]int64  // path -> size
	sources map[string]string // path -> source-tag metadata, when set
	copies  []string          // destination paths, in copy order
	deleted []string
	parts   map[string]int64 // multipart copy: part number -> size
	ranges  []string         // multipart copy: source ranges requested
	pending string           // multipart copy: metadata given at create
	uploads []string         // plain PutObject paths, in order
}

// sourceHeader is the HTTP header carrying sourceTagMeta.
const sourceHeader = "X-Amz-Meta-Source-Tag"

func (f *copyS3) setSource(path, source string) {
	if f.sources == nil {
		f.sources = map[string]string{}
	}
	if source == "" {
		delete(f.sources, path)
	} else {
		f.sources[path] = source
	}
}

func (f *copyS3) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch req.Method {
	case http.MethodHead:
		size, ok := f.objects[req.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(size))
		if src, ok := f.sources[req.URL.Path]; ok {
			w.Header().Set(sourceHeader, src)
		}
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		delete(f.objects, req.URL.Path)
		f.deleted = append(f.deleted, req.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPost:
		// CreateMultipartUpload (?uploads) or CompleteMultipartUpload (?uploadId).
		if _, ok := req.URL.Query()["uploads"]; ok {
			f.pending = req.Header.Get(sourceHeader)
			fmt.Fprint(w, `<InitiateMultipartUploadResult><UploadId>up1</UploadId></InitiateMultipartUploadResult>`)
			return
		}
		var total int64
		for _, size := range f.parts {
			total += size
		}
		f.objects[req.URL.Path] = total
		f.setSource(req.URL.Path, f.pending)
		f.copies = append(f.copies, req.URL.Path)
		fmt.Fprint(w, `<CompleteMultipartUploadResult><ETag>"etag"</ETag></CompleteMultipartUploadResult>`)
	case http.MethodPut:
		src := req.Header.Get("X-Amz-Copy-Source")
		if src == "" && req.URL.Query().Get("partNumber") == "" {
			// A plain PutObject upload.
			f.objects[req.URL.Path] = req.ContentLength
			f.setSource(req.URL.Path, req.Header.Get(sourceHeader))
			f.uploads = append(f.uploads, req.URL.Path)
			return
		}
		if rng := req.Header.Get("X-Amz-Copy-Source-Range"); rng != "" {
			var start, end int64
			fmt.Sscanf(rng, "bytes=%d-%d", &start, &end)
			if f.parts == nil {
				f.parts = map[string]int64{}
			}
			f.parts[req.URL.Query().Get("partNumber")] = end - start + 1
			f.ranges = append(f.ranges, rng)
			fmt.Fprint(w, `<CopyPartResult><ETag>"part"</ETag></CopyPartResult>`)
			return
		}
		size, ok := f.objects["/"+strings.TrimPrefix(src, "/")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f.objects[req.URL.Path] = size
		if req.Header.Get("X-Amz-Metadata-Directive") == "REPLACE" {
			f.setSource(req.URL.Path, req.Header.Get(sourceHeader))
		} else {
			f.setSource(req.URL.Path, f.sources["/"+strings.TrimPrefix(src, "/")])
		}
		f.copies = append(f.copies, req.URL.Path)
		fmt.Fprint(w, `<CopyObjectResult><ETag>"etag"</ETag></CopyObjectResult>`)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func stagedObjects(bucket, prefix, tag, arch string) map[string]int64 {
	base := "/" + bucket + "/" + prefix + tag + "/" + arch + "/"
	return map[string]int64{
		base + "rootfs.squashfs": 1024,
		base + "vmlinuz":         64,
		base + "initramfs.img":   128,
	}
}

func TestComplete(t *testing.T) {
	srv := &copyS3{objects: stagedObjects("b", "stage/", "abc", "x86_64")}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	p := New(ts.URL, "b", "stage/", "x86_64", "access", "secret", true, false)

	ok, err := p.Complete(context.Background(), "abc")
	if err != nil || !ok {
		t.Fatalf("Complete on a full set = %v, %v; want true, nil", ok, err)
	}

	// A publish that died after the rootfs leaves no kernel: not complete.
	delete(srv.objects, "/b/stage/abc/x86_64/vmlinuz")
	ok, err = p.Complete(context.Background(), "abc")
	if err != nil || ok {
		t.Fatalf("Complete without a kernel = %v, %v; want false, nil", ok, err)
	}
}

// TestCopyFrom pins the release layout a copy produces, and that the rootfs —
// the key Exists treats as "materialized" — is written last.
func TestCopyFrom(t *testing.T) {
	srv := &copyS3{objects: stagedObjects("b", "stage/", "abc", "x86_64")}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	staged := New(ts.URL, "b", "stage/", "x86_64", "access", "secret", true, false)
	dst := New(ts.URL, "b", "rel/", "x86_64", "access", "secret", true, false)

	if err := dst.CopyFrom(context.Background(), staged, "abc", "release-1"); err != nil {
		t.Fatalf("CopyFrom: %v", err)
	}
	want := []string{
		"/b/rel/release-1/x86_64/vmlinuz",
		"/b/rel/release-1/x86_64/initramfs.img",
		"/b/rel/release-1/x86_64/rootfs.squashfs",
	}
	if fmt.Sprint(srv.copies) != fmt.Sprint(want) {
		t.Errorf("copied %v, want %v", srv.copies, want)
	}
}

// With promote-squashfs off, a copy writes only the kernel and initramfs.
func TestCopyFrom_NoSquashfs(t *testing.T) {
	srv := &copyS3{objects: stagedObjects("b", "stage/", "abc", "x86_64")}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	staged := New(ts.URL, "b", "stage/", "x86_64", "access", "secret", true, false)
	dst := New(ts.URL, "b", "rel/", "x86_64", "access", "secret", false, false)

	if err := dst.CopyFrom(context.Background(), staged, "abc", "release-1"); err != nil {
		t.Fatalf("CopyFrom: %v", err)
	}
	want := []string{
		"/b/rel/release-1/x86_64/vmlinuz",
		"/b/rel/release-1/x86_64/initramfs.img",
	}
	if fmt.Sprint(srv.copies) != fmt.Sprint(want) {
		t.Errorf("copied %v, want %v", srv.copies, want)
	}
}

// Staged keys carry no kernel version, so an include-kernel-version
// destination can't be copied to.
func TestCopyFrom_IncludeKernelVersionRefused(t *testing.T) {
	srv := &copyS3{objects: stagedObjects("b", "stage/", "abc", "x86_64")}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	staged := New(ts.URL, "b", "stage/", "x86_64", "access", "secret", true, false)
	dst := New(ts.URL, "b", "rel/", "x86_64", "access", "secret", true, true)

	if err := dst.CopyFrom(context.Background(), staged, "abc", "release-1"); err == nil {
		t.Fatal("CopyFrom to an include-kernel-version destination succeeded")
	}
	if len(srv.copies) != 0 {
		t.Errorf("refused copy still copied %v", srv.copies)
	}
}

func TestDiscard(t *testing.T) {
	srv := &copyS3{objects: stagedObjects("b", "stage/", "abc", "x86_64")}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Only staging may discard; published objects stay put.
	published := New(ts.URL, "b", "stage/", "x86_64", "access", "secret", true, false)
	if err := published.Discard(context.Background(), "abc"); !errors.Is(err, ErrOverwrite) {
		t.Fatalf("Discard without AllowOverwrite = %v, want ErrOverwrite", err)
	}
	if len(srv.deleted) != 0 {
		t.Fatalf("refused Discard still deleted %v", srv.deleted)
	}

	p := New(ts.URL, "b", "stage/", "x86_64", "access", "secret", true, false).AllowOverwrite()
	if err := p.Discard(context.Background(), "abc"); err != nil {
		t.Fatalf("Discard: %v", err)
	}
	if len(srv.objects) != 0 {
		t.Errorf("objects left after Discard: %v", srv.objects)
	}
}

func TestCopySource(t *testing.T) {
	got := copySource("b", "images/a b/rootfs.squashfs")
	if want := "b/images/a%20b/rootfs.squashfs"; got != want {
		t.Errorf("copySource = %q, want %q", got, want)
	}
}

// TestCopyObject_Multipart forces an object over the single-copy limit and
// checks the parts cover it exactly, with a short final part.
func TestCopyObject_Multipart(t *testing.T) {
	oldMax, oldPart := maxCopyObjectSize, copyPartSize
	maxCopyObjectSize, copyPartSize = 100, 40
	defer func() { maxCopyObjectSize, copyPartSize = oldMax, oldPart }()

	srv := &copyS3{objects: map[string]int64{"/b/stage/abc/rootfs.squashfs": 100}}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	p := New(ts.URL, "b", "rel/", "", "access", "secret", true, false)
	client, err := p.createS3Client(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	// 100 bytes is not over a 100-byte limit: one CopyObject.
	if err := p.copyObject(context.Background(), client, "b", "stage/abc/rootfs.squashfs", "rel/x/rootfs.squashfs", "abc"); err != nil {
		t.Fatalf("single copy: %v", err)
	}
	if len(srv.ranges) != 0 {
		t.Fatalf("expected a single CopyObject at the limit, got ranges %v", srv.ranges)
	}

	srv.objects["/b/stage/abc/rootfs.squashfs"] = 101
	if err := p.copyObject(context.Background(), client, "b", "stage/abc/rootfs.squashfs", "rel/y/rootfs.squashfs", "abc"); err != nil {
		t.Fatalf("multipart copy: %v", err)
	}
	if got := srv.objects["/b/rel/y/rootfs.squashfs"]; got != 101 {
		t.Errorf("multipart copy produced %d bytes, want 101", got)
	}
	if len(srv.parts) != 3 || srv.parts["3"] != 21 {
		t.Errorf("parts = %v, want three with a 21-byte last part", srv.parts)
	}
	if got := srv.sources["/b/rel/y/rootfs.squashfs"]; got != "abc" {
		t.Errorf("multipart copy recorded source %q, want abc", got)
	}
}

// releaseFixture is a staged set for content tag abc plus whatever release
// objects a test adds, with a publisher for each side.
func releaseFixture(t *testing.T) (*copyS3, *S3Publisher, *S3Publisher) {
	srv := &copyS3{objects: stagedObjects("b", "stage/", "abc", "x86_64")}
	for path := range srv.objects {
		srv.setSource(path, "abc")
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	staged := New(ts.URL, "b", "stage/", "x86_64", "access", "secret", true, false).AllowOverwrite()
	dst := New(ts.URL, "b", "rel/", "x86_64", "access", "secret", true, false)
	return srv, staged, dst
}

const (
	relRootfs = "/b/rel/r1/x86_64/rootfs.squashfs"
	relKernel = "/b/rel/r1/x86_64/vmlinuz"
	relInitrd = "/b/rel/r1/x86_64/initramfs.img"
)

func TestCopyFrom_RecordsSource(t *testing.T) {
	srv, staged, dst := releaseFixture(t)
	if err := dst.CopyFrom(context.Background(), staged, "abc", "r1"); err != nil {
		t.Fatalf("CopyFrom: %v", err)
	}
	for _, p := range []string{relRootfs, relKernel, relInitrd} {
		if got := srv.sources[p]; got != "abc" {
			t.Errorf("%s recorded source %q, want abc", p, got)
		}
	}
}

// A rerun after an interrupted copy writes only what's missing, and never
// touches what the first run already published.
func TestCopyFrom_ResumesWithoutOverwriting(t *testing.T) {
	srv, staged, dst := releaseFixture(t)
	srv.objects[relKernel] = 64
	srv.setSource(relKernel, "abc")

	if err := dst.CopyFrom(context.Background(), staged, "abc", "r1"); err != nil {
		t.Fatalf("CopyFrom: %v", err)
	}
	if want := []string{relInitrd, relRootfs}; fmt.Sprint(srv.copies) != fmt.Sprint(want) {
		t.Errorf("copied %v, want only the missing %v", srv.copies, want)
	}

	// Run again with everything in place: nothing to do.
	srv.copies = nil
	if err := dst.CopyFrom(context.Background(), staged, "abc", "r1"); err != nil {
		t.Fatalf("CopyFrom on a finished release: %v", err)
	}
	if len(srv.copies) != 0 {
		t.Errorf("finished release was rewritten: %v", srv.copies)
	}
}

// A release object from another source — or with no recorded source at all —
// is never replaced, and the refusal comes before anything is written.
func TestCopyFrom_RefusesOverwrite(t *testing.T) {
	for _, existing := range []string{"other", ""} {
		srv, staged, dst := releaseFixture(t)
		srv.objects[relRootfs] = 1024
		srv.setSource(relRootfs, existing)

		err := dst.CopyFrom(context.Background(), staged, "abc", "r1")
		if !errors.Is(err, ErrOverwrite) {
			t.Errorf("existing source %q: got %v, want ErrOverwrite", existing, err)
		}
		if len(srv.copies) != 0 {
			t.Errorf("existing source %q: refused copy still wrote %v", existing, srv.copies)
		}
	}
}

// Staging is a scratch area: a publisher that allows overwrites replaces.
func TestCopyFrom_OverwriteAllowed(t *testing.T) {
	srv, staged, dst := releaseFixture(t)
	srv.objects[relRootfs] = 1
	srv.setSource(relRootfs, "other")

	if err := dst.AllowOverwrite().CopyFrom(context.Background(), staged, "abc", "r1"); err != nil {
		t.Fatalf("CopyFrom: %v", err)
	}
	if srv.sources[relRootfs] != "abc" {
		t.Errorf("rootfs not replaced: source %q", srv.sources[relRootfs])
	}
}

func TestMaterialized(t *testing.T) {
	srv, _, dst := releaseFixture(t)
	ctx := context.Background()

	if done, err := dst.Materialized(ctx, "r1", "abc", ""); err != nil || done {
		t.Fatalf("empty release = %v, %v; want false, nil", done, err)
	}

	srv.objects[relKernel] = 64
	srv.setSource(relKernel, "abc")
	if done, err := dst.Materialized(ctx, "r1", "abc", ""); err != nil || done {
		t.Fatalf("partial release = %v, %v; want false, nil", done, err)
	}

	for _, p := range []string{relRootfs, relInitrd} {
		srv.objects[p] = 1
		srv.setSource(p, "abc")
	}
	if done, err := dst.Materialized(ctx, "r1", "abc", ""); err != nil || !done {
		t.Fatalf("finished release = %v, %v; want true, nil", done, err)
	}
	if _, err := dst.Materialized(ctx, "r1", "other", ""); !errors.Is(err, ErrOverwrite) {
		t.Fatalf("release from another source: got %v, want ErrOverwrite", err)
	}
}

// Publish follows the same rules as CopyFrom: a rerun writes only what's
// missing, and skips building the SquashFS when the rootfs is already there.
func TestPublish_NeverOverwrites(t *testing.T) {
	builds := fakeSquashFS(t)
	root := newFakeRootfs(t, "6.1.0-18-amd64", "initrd.img-6.1.0-18-amd64")
	c := &fakeContainer{mountPath: root}
	ctx := context.Background()

	srv := &copyS3{objects: map[string]int64{}}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	pub := New(ts.URL, "b", "rel/", "x86_64", "access", "secret", true, false)

	// The rootfs is already published from this tag: only the rest is written,
	// and no SquashFS is built.
	srv.objects[relRootfs] = 1
	srv.setSource(relRootfs, "r1")
	if err := pub.Publish(ctx, c, "img", []string{"r1"}, nil); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if want := []string{relKernel, relInitrd}; fmt.Sprint(srv.uploads) != fmt.Sprint(want) {
		t.Errorf("uploaded %v, want %v", srv.uploads, want)
	}
	if builds.Load() != 0 {
		t.Errorf("built a SquashFS for a rootfs already published")
	}
	for _, p := range []string{relKernel, relInitrd} {
		if srv.sources[p] != "r1" {
			t.Errorf("%s recorded source %q, want r1", p, srv.sources[p])
		}
	}

	// Under a release, the recorded source is the content tag, and a release
	// published from a different one is refused before anything is written.
	srv.uploads = nil
	if err := pub.PublishRelease(ctx, c, "img", "r1", "abc"); !errors.Is(err, ErrOverwrite) {
		t.Fatalf("PublishRelease over another source: got %v, want ErrOverwrite", err)
	}
	if len(srv.uploads) != 0 {
		t.Errorf("refused publish still uploaded %v", srv.uploads)
	}
}
