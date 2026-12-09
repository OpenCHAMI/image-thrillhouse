// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package squashfs

import (
	"testing"
)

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
