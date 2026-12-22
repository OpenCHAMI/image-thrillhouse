// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package s3

import (
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// multipartRecorder is a minimal S3 endpoint that supports multipart uploads
// and records the request headers that decide the checksum format.
type multipartRecorder struct {
	mu       sync.Mutex
	create   http.Header   // CreateMultipartUpload request headers
	parts    []http.Header // UploadPart request headers
	complete bool
}

func (m *multipartRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	_, _ = io.Copy(io.Discard, req.Body)
	q := req.URL.Query()

	m.mu.Lock()
	defer m.mu.Unlock()

	switch {
	case req.Method == http.MethodPost && q.Has("uploads"):
		m.create = req.Header.Clone()
		fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>`+
			`<InitiateMultipartUploadResult><Bucket>b</Bucket><Key>k</Key><UploadId>test-upload</UploadId></InitiateMultipartUploadResult>`)
	case req.Method == http.MethodPut && q.Has("partNumber"):
		m.parts = append(m.parts, req.Header.Clone())
		w.Header().Set("ETag", `"etag-`+q.Get("partNumber")+`"`)
	case req.Method == http.MethodPost && q.Has("uploadId"):
		m.complete = true
		fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>`+
			`<CompleteMultipartUploadResult><Bucket>b</Bucket><Key>k</Key><ETag>"final"</ETag></CompleteMultipartUploadResult>`)
	default:
		w.WriteHeader(http.StatusOK)
	}
}

// unsetenv removes key for the duration of the test (t.Setenv restores it).
func unsetenv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset %s: %v", key, err)
	}
}

// isolateAWSConfig keeps the developer's AWS profile and credential files out
// of the test: config.LoadDefaultConfig would otherwise read
// request_checksum_calculation from ~/.aws/config or $AWS_PROFILE and change the
// outcome. sharedConfig is the content of the only shared config file the SDK
// can see ("" for an empty one).
func isolateAWSConfig(t *testing.T, sharedConfig string) {
	t.Helper()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	creds := filepath.Join(dir, "credentials")
	if err := os.WriteFile(cfg, []byte(sharedConfig), 0o600); err != nil {
		t.Fatalf("write AWS config: %v", err)
	}
	if err := os.WriteFile(creds, nil, 0o600); err != nil {
		t.Fatalf("write AWS credentials: %v", err)
	}
	t.Setenv("AWS_CONFIG_FILE", cfg)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", creds)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	unsetenv(t, "AWS_PROFILE")
	unsetenv(t, "AWS_DEFAULT_PROFILE")
}

// uploadMultipart uploads a file larger than one part through the real
// uploadFile path against a TLS recorder, and returns what was recorded.
// The SDK only uses trailing checksums over HTTPS, so TLS is required to
// exercise the behaviour this guards.
func uploadMultipart(t *testing.T, sharedConfig string) *multipartRecorder {
	t.Helper()

	isolateAWSConfig(t, sharedConfig)

	rec := &multipartRecorder{}
	srv := httptest.NewTLSServer(rec)
	t.Cleanup(srv.Close)

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatalf("write CA bundle: %v", err)
	}
	t.Setenv("AWS_CA_BUNDLE", caFile)

	// Larger than the 5 MiB default part size, so the uploader goes multipart.
	payload := filepath.Join(t.TempDir(), "rootfs.squashfs")
	if err := os.WriteFile(payload, make([]byte, 11<<20), 0o644); err != nil {
		t.Fatalf("write payload: %v", err)
	}

	pub := New(srv.URL, "boot-images", "p/", "", "access", "secret", true, false)
	ctx := context.Background()
	client, err := pub.createS3Client(ctx)
	if err != nil {
		t.Fatalf("createS3Client: %v", err)
	}
	if err := pub.uploadFile(ctx, newUploader(client), payload, "p/rootfs.squashfs"); err != nil {
		t.Fatalf("uploadFile: %v", err)
	}
	return rec
}

func hasTrailingChecksum(h http.Header) bool {
	return h.Get("X-Amz-Trailer") != "" ||
		strings.Contains(strings.ToLower(h.Get("Content-Encoding")), "aws-chunked")
}

// With nothing configured, or with the default set explicitly, the uploader
// must keep its existing behaviour: CRC32 is requested for the multipart upload
// and every part carries it as a trailing checksum over HTTPS.
func TestUploader_DefaultChecksumBehaviourUnchanged(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"unset", ""},
		{"explicit when_supported", "when_supported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.value == "" {
				unsetenv(t, "AWS_REQUEST_CHECKSUM_CALCULATION")
			} else {
				t.Setenv("AWS_REQUEST_CHECKSUM_CALCULATION", tc.value)
			}

			rec := uploadMultipart(t, "")

			if got := rec.create.Get("X-Amz-Checksum-Algorithm"); got != "CRC32" {
				t.Errorf("CreateMultipartUpload checksum algorithm = %q, want CRC32", got)
			}
			if len(rec.parts) < 2 {
				t.Fatalf("got %d parts, want a multipart upload", len(rec.parts))
			}
			for i, h := range rec.parts {
				if !hasTrailingChecksum(h) {
					t.Errorf("part %d: default behaviour changed, expected a trailing checksum", i+1)
				}
			}
			if !rec.complete {
				t.Error("CompleteMultipartUpload was not called")
			}
		})
	}
}

// when_required, set through the environment variable or the shared AWS config
// (request_checksum_calculation), must reach the uploader: no checksum
// algorithm is requested and no part uses a trailing checksum, which is what
// S3-compatible stores such as PowerScale OneFS can accept over HTTPS.
func TestUploader_HonorsWhenRequiredChecksumSetting(t *testing.T) {
	for _, tc := range []struct{ name, env, sharedConfig string }{
		{"environment variable", "when_required", ""},
		{"shared config", "", "[default]\nrequest_checksum_calculation = when_required\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.env == "" {
				unsetenv(t, "AWS_REQUEST_CHECKSUM_CALCULATION")
			} else {
				t.Setenv("AWS_REQUEST_CHECKSUM_CALCULATION", tc.env)
			}

			rec := uploadMultipart(t, tc.sharedConfig)

			if got := rec.create.Get("X-Amz-Checksum-Algorithm"); got != "" {
				t.Errorf("CreateMultipartUpload checksum algorithm = %q, want none", got)
			}
			if len(rec.parts) < 2 {
				t.Fatalf("got %d parts, want a multipart upload", len(rec.parts))
			}
			for i, h := range rec.parts {
				if hasTrailingChecksum(h) {
					t.Errorf("part %d: unexpected trailing checksum (x-amz-trailer=%q, content-encoding=%q)",
						i+1, h.Get("X-Amz-Trailer"), h.Get("Content-Encoding"))
				}
				if v := h.Get("X-Amz-Sdk-Checksum-Algorithm"); v != "" {
					t.Errorf("part %d: unexpected checksum algorithm %q", i+1, v)
				}
			}
			if !rec.complete {
				t.Error("CompleteMultipartUpload was not called")
			}
		})
	}
}
