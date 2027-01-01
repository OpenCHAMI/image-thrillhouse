// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package fsutil

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ErrNoKernel reports that a root filesystem has no kernel installed
// (/lib/modules is missing or empty). Publishers that can emit a rootfs
// without boot files use it to tell "not a bootable image" apart from a
// kernel that is present but has no matching vmlinuz or initramfs.
var ErrNoKernel = errors.New("no kernel versions found in /lib/modules")

// BootFiles are the host paths of the kernel and initramfs inside a mounted
// root filesystem.
type BootFiles struct {
	KernelVersion string
	Vmlinuz       string
	Initramfs     string
}

// initramfsPatterns are the /boot initramfs naming conventions, as
// prefix/suffix pairs around the kernel version: initramfs-<kver>.img
// (RHEL/Rocky/Fedora), initrd-<kver> and initrd.img-<kver> (Debian/Ubuntu).
var initramfsPatterns = []struct{ prefix, suffix string }{
	{"initramfs-", ".img"},
	{"initrd.img-", ""},
	{"initrd-", ""},
}

// initramfsKernelVersion extracts the kernel version from an initramfs
// filename, reporting false if the name matches no known convention.
func initramfsKernelVersion(name string) (string, bool) {
	for _, p := range initramfsPatterns {
		if strings.HasPrefix(name, p.prefix) && strings.HasSuffix(name, p.suffix) {
			kver := strings.TrimSuffix(strings.TrimPrefix(name, p.prefix), p.suffix)
			if kver != "" {
				return kver, true
			}
		}
	}
	return "", false
}

// kernelPrefixes are the /boot names of a bootable kernel, as prefixes of the
// kernel version, in order of preference: vmlinuz-<kver> on most distros and
// architectures, Image-<kver> on SUSE aarch64, which ships no vmlinuz-<kver>,
// and the uncompressed vmlinux-<kver>. The name must match exactly, so the
// gzipped vmlinux-<kver>.gz, which isn't bootable, never counts as a kernel.
var kernelPrefixes = []string{"vmlinuz-", "Image-", "vmlinux-"}

// findKernel returns the path of the bootable kernel for kver in bootPath,
// reporting false if there is none.
func findKernel(bootPath, kver string) (string, bool) {
	for _, prefix := range kernelPrefixes {
		p := filepath.Join(bootPath, prefix+kver)
		if _, err := os.Stat(p); err == nil {
			return p, true
		}
	}
	return "", false
}

// defaultKernelLinks are the symlinks some distros maintain to the kernel the
// image boots by default (Debian/Ubuntu's linux-base keeps /vmlinuz, or
// /boot/vmlinuz when /boot is a separate filesystem; SUSE keeps /boot/vmlinuz).
// Paths are relative to the image root.
var defaultKernelLinks = []string{"vmlinuz", "boot/vmlinuz"}

// defaultLinkTargetPatterns are the target names, as prefix/suffix pairs around
// the kernel version, a default-kernel symlink may point at. Besides the
// bootable kernel names, SUSE aarch64 points /boot/vmlinuz at the gzipped ELF
// vmlinux-<kver>.gz. That file isn't bootable and is never published, but it
// still names the default kernel version. The .gz pattern must come before
// the bare vmlinux- one, or ".gz" would end up in the version.
var defaultLinkTargetPatterns = []struct{ prefix, suffix string }{
	{"vmlinuz-", ""},
	{"Image-", ""},
	{"vmlinux-", ".gz"},
	{"vmlinux-", ""},
}

// FindBootFiles picks the kernel the image mounted at rootDir boots and returns
// its kernel and initramfs along with the kernel version. /lib/modules can't be used
// for this: images often carry modules for several kernels, and directory
// order says nothing about which one is the default.
//
// Candidates are /boot initramfs images with a matching kernel (see
// kernelPrefixes), which excludes kdump images (initramfs-<kver>kdump.img).
// Rescue images (initramfs-0-rescue-<machine-id>.img) do have a matching
// vmlinuz but are a generic fallback, so they are skipped explicitly.
//
// Among the candidates, the kernel a default-kernel symlink points at wins.
// Otherwise the highest kernel version wins, compared the way RPM compares
// versions (see compareKernelVersions), which is also the kernel a package
// manager install leaves as the default. File modification times are
// deliberately ignored: rebuilding an older kernel's initramfs would otherwise
// make it look like the default.
//
// When there is no candidate, the error wraps ErrNoKernel if no kernel is
// installed at all (/lib/modules is missing or empty). Otherwise a kernel was
// installed without its /boot files, and the error names its versions.
func FindBootFiles(rootDir string) (BootFiles, error) {
	bootPath := filepath.Join(rootDir, "boot")
	entries, err := os.ReadDir(bootPath)
	if err != nil {
		return BootFiles{}, noBootFiles(rootDir, fmt.Errorf("read /boot: %w", err))
	}

	// candidates maps kernel version to initramfs filename. Patterns are
	// tried in initramfsPatterns order, so if one kernel somehow has
	// initramfs files under two conventions, the first convention wins.
	candidates := map[string]string{}
	kernels := map[string]string{}
	for _, entry := range entries {
		name := entry.Name()
		kver, ok := initramfsKernelVersion(name)
		if !ok || strings.Contains(kver, "-rescue-") {
			continue
		}
		info, err := os.Stat(filepath.Join(bootPath, name))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		kernel, ok := findKernel(bootPath, kver)
		if !ok {
			continue
		}
		kernels[kver] = kernel
		if prev, ok := candidates[kver]; !ok || initramfsPatternRank(name) < initramfsPatternRank(prev) {
			candidates[kver] = name
		}
	}
	if len(candidates) == 0 {
		return BootFiles{}, noBootFiles(rootDir, fmt.Errorf("no initramfs with a matching kernel (%s<kver>) found in /boot",
			strings.Join(kernelPrefixes, "<kver> or ")))
	}

	if kver, ok := defaultKernelVersion(rootDir); ok {
		if name, ok := candidates[kver]; ok {
			return BootFiles{KernelVersion: kver, Vmlinuz: kernels[kver], Initramfs: filepath.Join(bootPath, name)}, nil
		}
	}

	var kernelVersion string
	for kver := range candidates {
		if kernelVersion == "" || compareKernelVersions(kver, kernelVersion) > 0 {
			kernelVersion = kver
		}
	}
	return BootFiles{
		KernelVersion: kernelVersion,
		Vmlinuz:       kernels[kernelVersion],
		Initramfs:     filepath.Join(bootPath, candidates[kernelVersion]),
	}, nil
}

// noBootFiles explains a failed search of /boot: it wraps ErrNoKernel when
// /lib/modules shows that no kernel is installed, and otherwise adds the
// installed kernel versions to err.
func noBootFiles(rootDir string, err error) error {
	entries, readErr := os.ReadDir(filepath.Join(rootDir, "lib", "modules"))
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return errors.Join(err, fmt.Errorf("read /lib/modules: %w", readErr))
	}
	var kvers []string
	for _, entry := range entries {
		if entry.IsDir() {
			kvers = append(kvers, entry.Name())
		}
	}
	if len(kvers) == 0 {
		return fmt.Errorf("%w; %w", ErrNoKernel, err)
	}
	return fmt.Errorf("%w; /lib/modules has %s", err, strings.Join(kvers, ", "))
}

// initramfsPatternRank returns the index of the first initramfsPatterns entry
// that name matches, or len(initramfsPatterns) if none does.
func initramfsPatternRank(name string) int {
	for i, p := range initramfsPatterns {
		if strings.HasPrefix(name, p.prefix) && strings.HasSuffix(name, p.suffix) {
			return i
		}
	}
	return len(initramfsPatterns)
}

// defaultKernelVersion reports the kernel version named by the first
// default-kernel symlink (see defaultKernelLinks) whose target matches
// defaultLinkTargetPatterns. Only the link target's name is used, so an absolute
// target inside the image is never resolved against the host filesystem.
func defaultKernelVersion(rootDir string) (string, bool) {
	for _, link := range defaultKernelLinks {
		target, err := os.Readlink(filepath.Join(rootDir, link))
		if err != nil {
			continue
		}
		name := filepath.Base(target)
		for _, p := range defaultLinkTargetPatterns {
			if strings.HasPrefix(name, p.prefix) && strings.HasSuffix(name, p.suffix) {
				if kver := strings.TrimSuffix(strings.TrimPrefix(name, p.prefix), p.suffix); kver != "" {
					return kver, true
				}
			}
		}
	}
	return "", false
}

// compareKernelVersions compares two kernel versions, returning -1, 0 or 1.
// It follows RPM's rpmvercmp: both strings are split into runs of digits and
// runs of letters (everything else separates runs). Digit runs compare
// numerically, so 6.10 > 6.9 and 5.14.0-427 > 5.14.0-362; letter runs compare
// lexically; a digit run beats a letter run; and when one version runs out of
// runs first, the longer one is newer. A tilde sorts before everything,
// including the end of the string, so 6.1~rc1 < 6.1. Versions that compare
// equal but differ textually (6.1-1 vs 6.1.1) fall back to string order so the
// result is deterministic.
func compareKernelVersions(a, b string) int {
	if c := rpmvercmp(a, b); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

func rpmvercmp(a, b string) int {
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	isAlpha := func(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
	isAlnum := func(c byte) bool { return isDigit(c) || isAlpha(c) }

	for {
		// Skip separators, but stop at a tilde.
		for a != "" && !isAlnum(a[0]) && a[0] != '~' {
			a = a[1:]
		}
		for b != "" && !isAlnum(b[0]) && b[0] != '~' {
			b = b[1:]
		}

		aTilde, bTilde := a != "" && a[0] == '~', b != "" && b[0] == '~'
		switch {
		case aTilde && bTilde:
			a, b = a[1:], b[1:]
			continue
		case aTilde:
			return -1
		case bTilde:
			return 1
		}

		if a == "" || b == "" {
			switch {
			case a == b:
				return 0
			case a == "":
				return -1
			default:
				return 1
			}
		}

		// Take the leading run of the same class from each side; the
		// class is decided by a, and a run of the other class in b is
		// empty.
		class := isAlpha
		if isDigit(a[0]) {
			class = isDigit
		}
		run := func(s string) (string, string) {
			i := 0
			for i < len(s) && class(s[i]) {
				i++
			}
			return s[:i], s[i:]
		}
		var aRun, bRun string
		aRun, a = run(a)
		bRun, b = run(b)

		if bRun == "" {
			// Different classes: digits are newer than letters.
			if isDigit(aRun[0]) {
				return 1
			}
			return -1
		}

		if isDigit(aRun[0]) {
			aRun = strings.TrimLeft(aRun, "0")
			bRun = strings.TrimLeft(bRun, "0")
			if len(aRun) != len(bRun) {
				if len(aRun) > len(bRun) {
					return 1
				}
				return -1
			}
		}
		if c := strings.Compare(aRun, bRun); c != 0 {
			return c
		}
	}
}

// CopyFile copies src to dst, replacing dst if it exists. The copy is written
// to a temporary file in dst's directory and renamed into place, so a failed
// or interrupted copy never leaves a truncated dst behind.
func CopyFile(src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer in.Close()

	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", dst, err)
	}
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()

	if _, err = io.Copy(tmp, in); err != nil {
		return fmt.Errorf("copy %s to %s: %w", src, dst, err)
	}
	if err = tmp.Chmod(0644); err != nil {
		return fmt.Errorf("chmod %s: %w", dst, err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", dst, err)
	}
	if err = os.Rename(tmp.Name(), dst); err != nil {
		return fmt.Errorf("rename to %s: %w", dst, err)
	}
	return nil
}
