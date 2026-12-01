// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package main

import (
	"strings"
	"testing"

	"github.com/openchami/image-thrillhouse/internal/config"
)

func TestNewS3Publisher_BlockCredentialEnv(t *testing.T) {
	t.Setenv("S3_ACCESS", "")
	t.Setenv("S3_SECRET", "")
	t.Setenv("ALT_ACCESS", "a")
	t.Setenv("ALT_SECRET", "s")

	block := config.Publish{Type: "s3", URL: "http://alt", Bucket: "b", AccessEnv: "ALT_ACCESS", SecretEnv: "ALT_SECRET"}
	if _, err := newS3Publisher(block, "x86_64", true); err != nil {
		t.Fatalf("block naming set variables: %v", err)
	}

	// The default variables are unset, so a block relying on them must fail,
	// naming what it looked for.
	block.AccessEnv, block.SecretEnv = "", ""
	_, err := newS3Publisher(block, "x86_64", true)
	if err == nil || !strings.Contains(err.Error(), "S3_ACCESS and S3_SECRET") {
		t.Fatalf("default credentials unset: got %v", err)
	}
}

// Staging is decided per block: one service's missing credentials don't stop
// staging to another.
func TestNewStagers_SkipsBlocksWithoutCredentials(t *testing.T) {
	t.Setenv("S3_ACCESS", "")
	t.Setenv("S3_SECRET", "")
	t.Setenv("ALT_ACCESS", "a")
	t.Setenv("ALT_SECRET", "s")

	publishes := []config.Publish{
		{Type: "s3", URL: "http://main", Bucket: "b", Prefix: "rel/", PromoteOnly: true, StagePrefix: "stage/"},
		{Type: "s3", URL: "http://alt", Bucket: "b", Prefix: "rel/", PromoteOnly: true, StagePrefix: "stage/",
			AccessEnv: "ALT_ACCESS", SecretEnv: "ALT_SECRET"},
	}
	stagers, err := newStagers(publishes, "x86_64")
	if err != nil {
		t.Fatalf("newStagers: %v", err)
	}
	if len(stagers) != 1 {
		t.Fatalf("got %d stagers, want 1 (only the block with credentials)", len(stagers))
	}
}
