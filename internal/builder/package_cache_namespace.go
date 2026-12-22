// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package builder

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

const packageCacheNamespaceHexLen = 32

// packageCacheNamespace derives a deterministic cache subdirectory name for
// DNF and Zypper from the container's effective OS, architecture, trust/release
// options and repository configuration. Installed-package databases are
// excluded so sibling and child layers sharing the same repositories reuse the
// same namespace.
func packageCacheNamespace(mountPath, manager, arch string, opts map[string]string, extraRepoPaths []string) (string, error) {
	if mountPath == "" {
		return "", fmt.Errorf("container rootfs mount path is empty")
	}
	if arch == "" {
		arch = runtime.GOARCH
	}

	h := sha256.New()
	writeLenString(h, "v1")
	writeLenString(h, manager)
	writeLenString(h, arch)

	for _, key := range namespaceOptionKeys(manager) {
		writeLenString(h, key)
		writeLenString(h, opts[key])
	}

	roots := append(namespaceConfigPaths(manager), extraRepoPaths...)
	entries := make(map[string]nsEntry)
	for _, root := range roots {
		if err := collectNamespaceEntries(mountPath, root, entries); err != nil {
			return "", err
		}
	}

	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, rel := range keys {
		e := entries[rel]
		writeLenString(h, rel)
		switch e.kind {
		case 'd':
			_, _ = h.Write([]byte{'d'})
		case 'l':
			_, _ = h.Write([]byte{'l'})
			writeLenString(h, e.linkTarget)
		case 'f':
			_, _ = h.Write([]byte{'f'})
			if err := hashNamespaceFile(h, e.absPath); err != nil {
				return "", err
			}
		}
	}

	return hex.EncodeToString(h.Sum(nil))[:packageCacheNamespaceHexLen], nil
}

type nsEntry struct {
	kind       byte // 'f', 'd', or 'l'
	absPath    string
	linkTarget string
}

func namespaceOptionKeys(manager string) []string {
	switch manager {
	case "dnf":
		return []string{"releasever"}
	case "zypper":
		return []string{"no-gpg-checks"}
	default:
		return nil
	}
}

func namespaceConfigPaths(manager string) []string {
	// Include both /etc/os-release and /usr/lib/os-release because many distros
	// ship /etc/os-release as a relative symlink into /usr/lib.
	paths := []string{"/etc/os-release", "/usr/lib/os-release"}
	switch manager {
	case "dnf":
		return append(paths, "/etc/dnf", "/etc/yum.conf", "/etc/yum.repos.d", "/etc/pki/rpm-gpg")
	case "zypper":
		return append(paths,
			"/etc/zypp/zypp.conf",
			"/etc/zypp/zypper.conf",
			"/etc/zypp/repos.d",
			"/etc/zypp/services.d",
			"/etc/zypp/vars.d",
		)
	default:
		return paths
	}
}

func collectNamespaceEntries(mountPath, containerPath string, entries map[string]nsEntry) error {
	rel := strings.TrimPrefix(filepath.Clean("/"+containerPath), "/")
	if rel == "" || rel == "." {
		return nil
	}
	abs := filepath.Join(mountPath, rel)
	info, err := os.Lstat(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat %s: %w", containerPath, err)
	}
	if !info.IsDir() {
		return recordNamespaceEntry(mountPath, abs, info.Mode(), entries)
	}

	return filepath.WalkDir(abs, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		return recordNamespaceEntry(mountPath, p, d.Type(), entries)
	})
}

func recordNamespaceEntry(mountPath, absPath string, mode fs.FileMode, entries map[string]nsEntry) error {
	rel, err := filepath.Rel(mountPath, absPath)
	if err != nil {
		return err
	}
	key := filepath.ToSlash(rel)
	if _, exists := entries[key]; exists {
		return nil
	}
	switch {
	case mode&fs.ModeSymlink != 0:
		target, err := os.Readlink(absPath)
		if err != nil {
			return err
		}
		entries[key] = nsEntry{kind: 'l', linkTarget: target}
	case mode.IsDir():
		entries[key] = nsEntry{kind: 'd'}
	case mode.IsRegular():
		entries[key] = nsEntry{kind: 'f', absPath: absPath}
	}
	return nil
}

func hashNamespaceFile(h io.Writer, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return err
	}
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(info.Size()))
	_, _ = h.Write(lenBuf[:])
	_, err = io.Copy(h, f)
	return err
}

func writeLenString(h io.Writer, s string) {
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(s)))
	_, _ = h.Write(lenBuf[:])
	_, _ = io.WriteString(h, s)
}
