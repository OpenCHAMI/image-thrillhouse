// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package builder

import "slices"

const packageCacheTarget = "/run/thrillhouse-package-cache"

// Only backend-generated transactions receive the cache mount. Repository
// refresh, cleanup and user-provided shell commands keep their own settings.
func packageCacheCommand(cmd []string) []string {
	if len(cmd) < 2 {
		return nil
	}
	switch cmd[0] {
	case "apt-get":
		if cmd[1] == "install" {
			return append([]string{"apt-get", "-o", "Dir::Cache::archives=" + packageCacheTarget,
				"-o", "APT::Keep-Downloaded-Packages=true"}, cmd[1:]...)
		}
	case "dnf":
		if slices.Contains(cmd[1:], "install") || slices.Contains(cmd[1:], "groupinstall") || slices.Contains(cmd[1:], "module") {
			// DNF 5 distinguishes its system cache from the user cache.
			// Pass argv positionally so package names are never shell code.
			const script = `case "$(LC_ALL=C dnf --version)" in
  *libdnf5*) set -- "$1" "--setopt=system_cachedir=$1" "${@:2}" ;;
esac
exec dnf "--setopt=cachedir=$1" --setopt=keepcache=True "${@:2}"`
			return append([]string{"bash", "-c", script, "thrillhouse-dnf-cache", packageCacheTarget}, cmd[1:]...)
		}
	case "zypper":
		if slices.Contains(cmd[1:], "install") {
			return append([]string{"zypper", "--pkg-cache-dir", packageCacheTarget}, cmd[1:]...)
		}
	}
	return nil
}
