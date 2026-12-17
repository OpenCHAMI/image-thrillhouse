// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

// Package dnf provides a backend for DNF package manager.
// DNF (Dandified Yum) is used by Red Hat, Rocky Linux, AlmaLinux, Fedora, and related distributions.
// It supports both scratch builds (--installroot) and parent image builds.
package dnf

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/openchami/image-thrillhouse/internal/backend/cmdutil"
	"github.com/openchami/image-thrillhouse/internal/config"
	"github.com/openchami/image-thrillhouse/internal/container"
)

// DnfBackend implements the Backend interface for DNF package manager.
//
// Supported options:
//   - install-weak-deps: "true" or "false" (default: "true") - Install weak dependencies
//   - best: "true" or "false" (default: "true") - Use best package versions
//   - skip-broken: "true" or "false" (default: "false") - Skip uninstallable packages
//   - allowerasing: "true" or "false" (default: "false") - Allow erasing of installed packages to resolve dependencies
//   - nobest: "true" or "false" (default: "false") - Do not limit packages to best candidates
//   - refresh: "true" or "false" (default: "false") - Force metadata refresh before installs
//   - clean: "true" or "false" (default: "false") - Clean caches after the install step
//   - releasever: string (optional) - Override the RHEL/distro release version (e.g., "9", "10")
//   - macro.*: string (optional) - Custom RPM macros (e.g., macro._dbpath: "/var/lib/rpm")
type DnfBackend struct {
	refresh         bool
	clean           bool
	installWeakDeps bool
	best            bool
	skipBroken      bool
	allowErasing    bool
	noBest          bool
	releaseVer      string
	customMacros    map[string]string
}

// New creates a DNF backend. See DnfBackend for the supported options.
func New(options map[string]string) *DnfBackend {
	backend := &DnfBackend{
		refresh:         options["refresh"] == "true",
		clean:           options["clean"] == "true",
		installWeakDeps: true, // DNF default
		best:            true, // DNF default
		skipBroken:      false,
		allowErasing:    false,
		noBest:          false,
		releaseVer:      "", // Empty = use system default
		customMacros:    cmdutil.ExtractMacroOptions(options),
	}

	// Parse options
	if options["install-weak-deps"] == "false" {
		backend.installWeakDeps = false
	}
	if options["best"] == "false" {
		backend.best = false
	}
	if options["skip-broken"] == "true" {
		backend.skipBroken = true
	}
	if options["allowerasing"] == "true" {
		backend.allowErasing = true
	}
	if options["nobest"] == "true" {
		backend.noBest = true
	}
	if rv, ok := options["releasever"]; ok && rv != "" {
		backend.releaseVer = rv
	}

	return backend
}

// ConfigFilePath returns the path to the DNF configuration file.
func (d *DnfBackend) ConfigFilePath() string {
	return "/etc/dnf/dnf.conf"
}

// InstallCommands generates the parent-build commands, where dnf already exists
// in the image. Module operations run first so any streams they enable are in
// effect for the package and group installs that follow.
func (d *DnfBackend) InstallCommands(install config.Install) [][]string {
	var cmds [][]string

	// Handle pre-install commands like 'subscription-manager refresh'
	for _, p := range install.PreInstall {
		if p.Run == "" {
			continue
		}
		cmd := []string{"bash", "-eo", "pipefail", "-c", p.Run}
		cmds = append(cmds, cmd)
	}

	// Handle module operations (enable, install, disable, reset)
	for _, mod := range install.Modules {
		cmd := make([]string, 0, 12)
		cmd = append(cmd, "dnf", "-q")
		cmd = d.addOptionFlags(cmd)
		cmd = append(cmd, "module", "-y", mod.Action, moduleSpec(mod))
		cmds = append(cmds, cmd)
	}

	// Install individual packages
	if len(install.Packages) > 0 {
		cmd := make([]string, 0, 10+len(install.Packages))
		cmd = append(cmd, "dnf", "-q")
		cmd = d.addOptionFlags(cmd)
		cmd = append(cmd, "install", "-y")
		cmd = append(cmd, install.Packages...)
		cmds = append(cmds, cmd)
	}

	// Install package groups (e.g., "Development Tools")
	if len(install.Groups) > 0 {
		cmd := make([]string, 0, 10+len(install.Groups))
		cmd = append(cmd, "dnf", "-q")
		cmd = d.addOptionFlags(cmd)
		cmd = append(cmd, "group", "install", "-y")
		cmd = append(cmd, install.Groups...)
		cmds = append(cmds, cmd)
	}

	if d.clean && len(cmds) > 0 {
		cmds = append(cmds, d.cleanCommand(""))
	}
	return cmds
}

// moduleSpec renders a module reference for `dnf module`. A stream is
// optional: omitting it lets DNF use the module's default stream. An empty
// stream must not produce a trailing colon (e.g. "nodejs:") because DNF
// treats that differently than the bare module name.
func moduleSpec(mod config.Module) string {
	if mod.Stream == "" {
		return mod.Name
	}
	return fmt.Sprintf("%s:%s", mod.Name, mod.Stream)
}

// InstallRootCommands generates DNF commands for scratch builds using --installroot.
// This runs DNF on the host system, installing into the specified root directory.
// This is how we bootstrap a new filesystem from nothing.
//
// The commands are similar to InstallCommands but include --installroot flag.
// Module operations run first, matching InstallCommands — a module enable/
// disable is usually meant to influence which streams the subsequent package
// and group installs resolve against.
func (d *DnfBackend) InstallRootCommands(install config.Install, rootPath string) [][]string {
	var cmds [][]string

	// Handle module operations for the root path (before installs so enabled
	// streams take effect for the package/group commands below)
	for _, mod := range install.Modules {
		cmd := make([]string, 0, 14)
		cmd = append(cmd, "dnf", "-q")
		cmd = d.addOptionFlags(cmd)
		cmd = append(cmd, "--installroot", rootPath, "module", "-y", mod.Action, moduleSpec(mod))
		cmds = append(cmds, cmd)
	}

	// Install individual packages into the root path
	if len(install.Packages) > 0 {
		cmd := make([]string, 0, 12+len(install.Packages))
		cmd = append(cmd, "dnf", "-q")
		cmd = d.addOptionFlags(cmd)
		// Add RPM options to work around overlay filesystem issues
		cmd = append(cmd, "--setopt=tsflags=nodocs")
		cmd = append(cmd, "--installroot", rootPath, "install", "-y")
		cmd = append(cmd, install.Packages...)
		cmds = append(cmds, cmd)
	}

	// Install package groups into the root path. Same tsflags workaround as
	// the package command — group installs unpack the same RPMs and hit the
	// same overlay-filesystem issues.
	if len(install.Groups) > 0 {
		cmd := make([]string, 0, 12+len(install.Groups))
		cmd = append(cmd, "dnf", "-q")
		cmd = d.addOptionFlags(cmd)
		cmd = append(cmd, "--setopt=tsflags=nodocs")
		cmd = append(cmd, "--installroot", rootPath, "group", "install", "-y")
		cmd = append(cmd, install.Groups...)
		cmds = append(cmds, cmd)
	}

	if d.clean && len(cmds) > 0 {
		cmds = append(cmds, d.cleanCommand(rootPath))
	}
	return cmds
}

// ValidateOptions rejects unknown keys and bad values. The schema below is the
// enforcement point for the option list documented on DnfBackend.
func (d *DnfBackend) ValidateOptions(options map[string]string) error {
	schema := map[string]cmdutil.OptionKind{
		"install-weak-deps": cmdutil.OptionBool,
		"best":              cmdutil.OptionBool,
		"skip-broken":       cmdutil.OptionBool,
		"allowerasing":      cmdutil.OptionBool,
		"nobest":            cmdutil.OptionBool,
		"refresh":           cmdutil.OptionBool,
		"clean":             cmdutil.OptionBool,
		"releasever":        cmdutil.OptionAny,
	}
	if err := cmdutil.ValidateOptionSchema("dnf", options, schema); err != nil {
		return err
	}
	// Cross-option conflict
	if options["best"] == "true" && options["nobest"] == "true" {
		return fmt.Errorf("options 'best' and 'nobest' cannot both be true")
	}
	return nil
}

// addOptionFlags adds DNF option flags to a command based on configured options.
// This is a helper method to avoid duplicating flag logic.
func (d *DnfBackend) addOptionFlags(cmd []string) []string {
	if d.refresh {
		cmd = append(cmd, "--refresh")
	}
	if d.releaseVer != "" {
		cmd = append(cmd, "--releasever", d.releaseVer)
	}
	if !d.installWeakDeps {
		cmd = append(cmd, "--setopt=install_weak_deps=False")
	}
	if !d.best {
		cmd = append(cmd, "--setopt=best=False")
	}
	if d.skipBroken {
		cmd = append(cmd, "--skip-broken")
	}
	if d.allowErasing {
		cmd = append(cmd, "--allowerasing")
	}
	if d.noBest {
		cmd = append(cmd, "--nobest")
	}
	return cmd
}

// cleanCommand targets the same root and release as the install, without
// install-only flags or --refresh (cleaning must not fetch fresh metadata).
func (d *DnfBackend) cleanCommand(rootPath string) []string {
	cmd := []string{"dnf", "-q"}
	if d.releaseVer != "" {
		cmd = append(cmd, "--releasever", d.releaseVer)
	}
	if rootPath != "" {
		cmd = append(cmd, "--installroot", rootPath)
	}
	return append(cmd, "clean", "all")
}

// RemovePackagesCommand delegates to the shared RPM removal helper. See
// cmdutil.RPMRemove for details (also used by the zypper backend).
func (d *DnfBackend) RemovePackagesCommand(packages []string, rootPath string) []string {
	return cmdutil.RPMRemove(rootPath, packages)
}

// ImportGPGKeyCommand delegates to the shared RPM key-import helper. See
// cmdutil.RPMImportKey (also used by the zypper backend).
func (d *DnfBackend) ImportGPGKeyCommand(keyName string, keyPath string, rootPath string) []string {
	// keyName is unused: rpm imports into its own keyring, so there is no
	// per-repo destination filename to disambiguate (see cmdutil.APTImportKey).
	return cmdutil.RPMImportKey(rootPath, keyPath)
}

// Bootstrap prepares a fresh scratch root for DNF. It pre-creates the
// canonical filesystem skeleton (since the `filesystem` rpm needs many of
// these to already exist before unpacking), writes the shared RPM macros
// that disable file capabilities + shebang mangling + ldconfig, and
// initializes the RPM database. Directory-creation failures are logged
// but not fatal — the install step will fail with a clearer error if any
// of these are truly required.
func (d *DnfBackend) Bootstrap(ctx context.Context, c container.Container, rootPath string) error {
	log := slog.With("component", "backend.dnf")

	// Pre-create the base directory skeleton — DNF's filesystem package
	// will otherwise stumble trying to unpack on top of nothing.
	baseDirs := []string{
		"/dev", "/proc", "/sys", "/tmp", "/run", "/var", "/var/lib", "/var/lib/rpm",
		"/etc", "/etc/rpm", "/etc/yum.repos.d", "/usr", "/usr/bin", "/usr/lib", "/usr/lib64",
		"/usr/sbin", "/usr/share", "/boot", "/home", "/root", "/opt", "/srv", "/media", "/mnt",
	}
	for _, dir := range baseDirs {
		if err := os.MkdirAll(filepath.Join(rootPath, dir), 0755); err != nil {
			log.Warn("failed to create base directory", "dir", dir, "error", err)
		}
	}

	// Write the shared RPM macros into the scratch root.
	cmdutil.WriteRPMMacros(ctx, c, log, d.customMacros)

	// Initialize the RPM database.
	log.Debug("initializing rpm database")
	out := d.OutputWriter()
	if err := c.Run(ctx, []string{"rpm", "--root", rootPath, "--initdb"}, container.RunModeHost, out); err != nil {
		log.Warn("failed to initialize rpm database", "error", err)
	}
	return nil
}

// SupportsInstallRoot indicates that DNF supports scratch builds using --installroot.
func (d *DnfBackend) SupportsInstallRoot() bool {
	return true
}

// RequiresEmptyRoot returns false: dnf --installroot happily installs into a
// root that already holds repo files, GPG keys, and the pre-created skeleton.
func (d *DnfBackend) RequiresEmptyRoot() bool {
	return false
}

// SupportsParentInstall indicates that DNF can install into existing containers.
func (d *DnfBackend) SupportsParentInstall() bool {
	return true
}

// OutputWriter returns a custom log writer for DNF output.
// The writer parses DNF's output to extract package information and errors.
func (d *DnfBackend) OutputWriter() container.OutputWriter {
	return newDnfWriter()
}

// IsAcceptableExitCode checks if a DNF exit code should be tolerated.
// DNF generally has reliable exit codes, so we don't tolerate non-zero exits.
func (d *DnfBackend) IsAcceptableExitCode(exitCode int, output string) bool {
	return false
}
