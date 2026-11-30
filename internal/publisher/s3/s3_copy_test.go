// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package s3

import (
	"context"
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
// to run a multipart copy.
type copyS3 struct {
	mu      sync.Mutex
	objects map[string]int64 // path -> size
	copies  []string         // destination paths, in copy order
	deleted []string
	parts   map[string]int64 // multipart copy: part number -> size
	ranges  []string         // multipart copy: source ranges requested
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
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		delete(f.objects, req.URL.Path)
		f.deleted = append(f.deleted, req.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPost:
		// CreateMultipartUpload (?uploads) or CompleteMultipartUpload (?uploadId).
		if _, ok := req.URL.Query()["uploads"]; ok {
			fmt.Fprint(w, `<InitiateMultipartUploadResult><UploadId>up1</UploadId></InitiateMultipartUploadResult>`)
			return
		}
		var total int64
		for _, size := range f.parts {
			total += size
		}
		f.objects[req.URL.Path] = total
		f.copies = append(f.copies, req.URL.Path)
		fmt.Fprint(w, `<CompleteMultipartUploadResult><ETag>"etag"</ETag></CompleteMultipartUploadResult>`)
	case http.MethodPut:
		src := req.Header.Get("X-Amz-Copy-Source")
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

func TestDiscard(t *testing.T) {
	srv := &copyS3{objects: stagedObjects("b", "stage/", "abc", "x86_64")}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	p := New(ts.URL, "b", "stage/", "x86_64", "access", "secret", true, false)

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
	if err := p.copyObject(context.Background(), client, "b", "stage/abc/rootfs.squashfs", "rel/x/rootfs.squashfs"); err != nil {
		t.Fatalf("single copy: %v", err)
	}
	if len(srv.ranges) != 0 {
		t.Fatalf("expected a single CopyObject at the limit, got ranges %v", srv.ranges)
	}

	srv.objects["/b/stage/abc/rootfs.squashfs"] = 101
	if err := p.copyObject(context.Background(), client, "b", "stage/abc/rootfs.squashfs", "rel/y/rootfs.squashfs"); err != nil {
		t.Fatalf("multipart copy: %v", err)
	}
	if got := srv.objects["/b/rel/y/rootfs.squashfs"]; got != 101 {
		t.Errorf("multipart copy produced %d bytes, want 101", got)
	}
	if len(srv.parts) != 3 || srv.parts["3"] != 21 {
		t.Errorf("parts = %v, want three with a 21-byte last part", srv.parts)
	}
}
