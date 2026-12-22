// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package builder

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestPackageCacheCommand(t *testing.T) {
	for _, cmd := range [][]string{
		{"apt-get", "update"}, {"apt-get", "clean"}, {"dnf", "clean", "all"},
		{"zypper", "refresh"}, {"zypper", "clean", "--all"}, {"bash", "-c", "dnf install vim"},
	} {
		if got := packageCacheCommand(cmd); got != nil {
			t.Errorf("unexpected cache command for %q: %q", cmd, got)
		}
	}
	cases := []struct {
		cmd  []string
		want []string
	}{
		{[]string{"apt-get", "install", "-y", "vim"}, []string{"apt-get", "-o", "Dir::Cache::archives=" + packageCacheTarget, "-o", "APT::Keep-Downloaded-Packages=true", "install", "-y", "vim"}},
		{[]string{"zypper", "-q", "install", "-y", "-t", "pattern", "base"}, []string{"zypper", "--pkg-cache-dir", packageCacheTarget, "-q", "install", "-y", "-t", "pattern", "base"}},
	}
	for _, tc := range cases {
		if got := packageCacheCommand(tc.cmd); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q: got %q, want %q", tc.cmd, got, tc.want)
		}
	}
}

func TestDNFPackageCacheSupportsBothCacheOptions(t *testing.T) {
	bin := t.TempDir()
	fake := filepath.Join(bin, "dnf")
	if err := os.WriteFile(fake, []byte(`#!/bin/sh
if [ "$1" = "--version" ]; then
    printf '%s\n' "$DNF_TEST_VERSION"
    exit
fi
printf '%s\n' "$@"
`), 0o755); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		version     string
		transaction []string
		extra       []string
	}{
		{"4.22.0", []string{"install", "-y", "vim"}, nil},
		{"libdnf5 version 5.2.0", []string{"group", "install", "-y", "Development Tools"}, []string{"--setopt=system_cachedir=" + packageCacheTarget}},
		{"4.22.0", []string{"module", "-y", "enable", "nodejs:18"}, nil},
	}
	for _, tc := range cases {
		argv := packageCacheCommand(append([]string{"dnf", "-q"}, tc.transaction...))
		if len(argv) == 0 {
			t.Fatalf("%s %q: missing cache command", tc.version, tc.transaction)
		}
		command := exec.Command(argv[0], argv[1:]...)
		command.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "DNF_TEST_VERSION="+tc.version)
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %q: %v: %s", tc.version, tc.transaction, err, output)
		}
		want := append([]string{"--setopt=cachedir=" + packageCacheTarget, "--setopt=keepcache=True"}, tc.extra...)
		want = append(want, "-q")
		want = append(want, tc.transaction...)
		if got := strings.Split(strings.TrimSuffix(string(output), "\n"), "\n"); !reflect.DeepEqual(got, want) {
			t.Errorf("%s %q: got %q, want %q", tc.version, tc.transaction, got, want)
		}
	}
}
