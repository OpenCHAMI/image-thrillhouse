// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package registry

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/docker/distribution/registry/api/errcode"
	v2 "github.com/docker/distribution/registry/api/v2"
	"go.podman.io/image/v5/manifest"
	"go.podman.io/image/v5/types"

	"github.com/openchami/image-thrillhouse/internal/config"
	"github.com/openchami/image-thrillhouse/internal/container"
)

// pushRecorder is a container.Container that only implements
// CommitToRegistry. It records the compression of every attempt (with a "!"
// suffix when forced) and returns the scripted results in order. Publish touches nothing else on the
// container, so the embedded nil interface panics if that ever changes.
type pushRecorder struct {
	container.Container
	results  []error
	attempts []string
}

func (p *pushRecorder) CommitToRegistry(_ context.Context, _ string, _ bool, opts container.RegistryCommitOptions) error {
	name := "default"
	if opts.Compression != nil {
		name = opts.Compression.String()
	}
	if opts.ForceCompression {
		name += "!"
	}
	p.attempts = append(p.attempts, name)
	if len(p.results) == 0 {
		return nil
	}
	err := p.results[0]
	p.results = p.results[1:]
	return err
}

func intPtr(i int) *int { return &i }

// manifestRejected mirrors what docker_image_dest returns when the registry
// answers the manifest PUT with MANIFEST_INVALID.
func manifestRejected() error {
	raw := errcode.Error{Code: v2.ErrorCodeManifestInvalid, Message: "manifest invalid"}
	return fmt.Errorf("commit to registry: %w", types.ManifestTypeRejectedError{
		Err: fmt.Errorf("uploading manifest t to reg/name: %w", raw),
	})
}

func TestPublishCompressionPreferences(t *testing.T) {
	zstd1 := config.Compression{Format: config.CompressionZstd, Level: intPtr(1)}
	gzip := config.Compression{Format: config.CompressionGzip}
	authErr := fmt.Errorf("commit to registry: %w",
		errcode.Error{Code: errcode.ErrorCodeUnauthorized, Message: "authentication required"})

	tests := []struct {
		name         string
		compression  []config.Compression
		results      []error
		wantAttempts []string
		wantErr      string
	}{
		{
			name:         "no preferences keeps the library default",
			wantAttempts: []string{"default"},
		},
		{
			name:         "first preference accepted",
			compression:  []config.Compression{zstd1, gzip},
			wantAttempts: []string{"zstd:1"},
		},
		{
			// The fallback is forced so it can't reuse the zstd blob the
			// rejected attempt uploaded.
			name:         "rejected manifest falls back to the next preference, forced",
			compression:  []config.Compression{zstd1, gzip},
			results:      []error{manifestRejected(), nil},
			wantAttempts: []string{"zstd:1", "gzip!"},
		},
		{
			name:         "non-rejection errors are not retried",
			compression:  []config.Compression{zstd1, gzip},
			results:      []error{authErr},
			wantAttempts: []string{"zstd:1"},
			wantErr:      "authentication required",
		},
		{
			name:         "every preference rejected",
			compression:  []config.Compression{zstd1, gzip},
			results:      []error{manifestRejected(), manifestRejected()},
			wantAttempts: []string{"zstd:1", "gzip!"},
			wantErr:      "rejected every configured compression",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &pushRecorder{results: tt.results}
			err := New("reg.example/org", true, tt.compression...).
				Publish(context.Background(), c, "img", []string{"t1"}, nil)

			if strings.Join(c.attempts, ",") != strings.Join(tt.wantAttempts, ",") {
				t.Errorf("attempts = %v, want %v", c.attempts, tt.wantAttempts)
			}
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Publish() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Publish() error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestIsCompressionRejected(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"manifest type rejected", manifestRejected(), true},
		{
			"manifest type cannot carry the compression",
			fmt.Errorf("creating an updated image manifest: %w",
				manifest.ManifestLayerCompressionIncompatibilityError{}),
			true,
		},
		{
			// copy/single.go flattens the per-format errors with %s after
			// retrying other manifest types, so only the text survives.
			"flattened manifest-format retry",
			fmt.Errorf("commit to registry: copying layers and metadata for container \"x\": %w",
				errors.New("Uploading manifest failed, attempted the following formats: "+
					"application/vnd.oci.image.manifest.v1+json(manifest invalid), "+
					"application/vnd.docker.distribution.manifest.v2+json(cannot use zstd)")),
			true,
		},
		{"unauthorized", errcode.Error{Code: errcode.ErrorCodeUnauthorized}, false},
		{"network", errors.New("dial tcp 10.0.0.1:443: connect: connection refused"), false},
		{"blob upload", errors.New("writing blob: uploading layer chunked: StatusCode: 500"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isCompressionRejected(tt.err); got != tt.want {
				t.Errorf("isCompressionRejected(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
