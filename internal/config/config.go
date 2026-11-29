// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

// Package config provides structures and functions for parsing and validating
// image-thrillhouse YAML configuration files.
package config

import (
	"bytes"
	"fmt"
	"os"
	"text/template"

	"gopkg.in/yaml.v3"
)

// Config is the top-level structure for an image-thrillhouse configuration file.
// It contains three main sections:
//   - Meta: Image metadata (name, tag, base image)
//   - Layer: Build instructions (package manager, repos, files, actions)
//   - Publish: Publishing destinations (local, squashfs, registry, s3)
type Config struct {
	Meta    Meta      `yaml:"meta"`    // Image metadata and base configuration
	Layer   Layer     `yaml:"layer"`   // Layer build instructions
	Publish []Publish `yaml:"publish"` // Publishing destinations (optional)
}

// Meta contains metadata about the image being built.
// This includes the image name, tag, and the base image to build from.
//
// Labels is an optional map of OCI image labels merged on top of the labels
// the labels package generates automatically. Keys provided here override the
// auto-generated values for the same key, which is the documented contract in
// labels.Generate — useful for stamping ownership, version, or git-sha into
// images without changing the build pipeline.
type Meta struct {
	Name          string            `yaml:"name"`
	From          string            `yaml:"from"`
	FromTLSVerify *bool             `yaml:"from-tls-verify"`
	Tags          []string          `yaml:"tags"`
	Labels        map[string]string `yaml:"labels"`
}

// EnvConfig defines environment variables to pass from host or set explicitly.
// Variables in Pass are read from the host environment and must exist.
// Variables in Set are defined with explicit values in the configuration.
type EnvConfig struct {
	Pass []string          `yaml:"pass"` // Environment variable names to pass from host
	Set  map[string]string `yaml:"set"`  // Environment variables to set with explicit values
}

// BindMount describes a host→container bind mount that can be configured in
// the YAML config. Used by Command.Mounts to expose host paths to commands
// without committing them into the image layer.
type BindMount struct {
	Source      string   `yaml:"source"`      // absolute host path (file or directory)
	Destination string   `yaml:"destination"` // absolute container path
	Readonly    bool     `yaml:"readonly"`    // if true, mount with the "ro" flag
	Options     []string `yaml:"options"`     // additional mount options (e.g., "z", "Z")
}

// Layer defines how to build the image layer.
// It specifies the package manager, repositories, files, and actions to perform.
type Layer struct {
	Manager         Manager          `yaml:"manager"`                    // Package manager configuration
	Env             *EnvConfig       `yaml:"env"`                        // Optional: Layer-level environment variables
	Repos           []Repo           `yaml:"repos"`                      // Repository configurations
	Files           []File           `yaml:"files"`                      // Files to add to the image
	Directories     []Directory      `yaml:"directories"`                // Host directories to recursively copy into the image
	ContainerImages []ContainerImage `yaml:"container_images,omitempty"` // Container images to bake into the OS image
	OtherFiles      []OtherFile      `yaml:"other_files,omitempty"`      // Tar artifacts using tar_file/path field names, with versioned destinations
	Actions         Actions          `yaml:"actions"`                    // Installation and command actions
	OpenSCAP        *OpenSCAP        `yaml:"openscap"`                   // Optional: OpenSCAP security scanning configuration
}

// Manager specifies the package manager to use and its configuration.
type Manager struct {
	Name    string            `yaml:"name"`    // Package manager: dnf, zypper, apt, mmdebstrap
	Config  string            `yaml:"config"`  // Optional: package manager config file content (e.g., dnf.conf)
	Options map[string]string `yaml:"options"` // Optional: backend-specific options
}

// File represents a file to add to the image.
// Exactly one of Content, Src, or URL must be specified.
type File struct {
	Path    string `yaml:"path"`    // Destination path in the image (required)
	Content string `yaml:"content"` // Inline file content
	Src     string `yaml:"src"`     // Source file path on host
	URL     string `yaml:"url"`     // URL to download file from
	Mode    string `yaml:"mode"`    // Optional: File permissions mode (e.g., "0755", "0644")
	Owner   string `yaml:"owner"`   // Optional: "uid:gid" or "user:group"
}

// Directory represents a host directory to recursively copy into the image
// in a single buildah operation. Only host sources are supported; URL/tarball
// extraction may be added later.
//
// Mode and Owner are applied uniformly to every copied entry (they map onto
// buildah's Chmod and Chown). PreserveOwnership keeps the host ownership
// instead of resetting to 0:0 — it is mutually exclusive with Owner. Excludes
// uses .containerignore-style patterns, evaluated by the same matcher buildah
// uses, so the tag hasher and the copy step see the same file set.
//
// ContentsOnly is a pointer so an unset value can default to true at the
// builder boundary (matching cp -a src/. dest/). Setting it to false copies
// Src as a subdirectory under Path, matching Dockerfile COPY-of-directory
// semantics.
type Directory struct {
	Path              string   `yaml:"path"`               // Destination path in the image (required)
	Src               string   `yaml:"src"`                // Source directory on host (required)
	Mode              string   `yaml:"mode"`               // Optional: file mode (e.g., "0755") applied to all copied content
	Owner             string   `yaml:"owner"`              // Optional: "uid:gid" or "user:group"
	PreserveOwnership bool     `yaml:"preserve_ownership"` // Optional: keep host ownership; mutually exclusive with Owner
	Excludes          []string `yaml:"excludes"`           // Optional: .containerignore-style exclude patterns
	ContentsOnly      *bool    `yaml:"contents_only"`      // Optional: default true. Copy src/. into path; false copies src as a subdir
	ExcludeFromTag    bool     `yaml:"exclude_from_tag"`   // Optional: Exclude the directory from the tag hash
}

// gitExcludes drops git bookkeeping from both the copy and the tag hash.
//
// The pattern is "**/.git" rather than ".git" because the two consumers match
// against different roots: the hasher makes paths relative to Directory.Src,
// while buildah matches relative to its ContextDir — which is Src for
// ContentsOnly copies but Src's *parent* otherwise, putting .git one segment
// deeper. "**/.git" matches at depth 0 and at any depth, so it means the same
// thing on both sides of that split; ".git" alone would silently miss the copy
// for a ContentsOnly=false directory, hashing less than actually shipped.
var gitExcludes = []string{"**/.git"}

// EffectiveExcludes returns the patterns to apply to d: the user's Excludes
// with git bookkeeping prepended.
//
// Both the tag hasher and the copy step call this, which is the point: the
// tag only describes the image if the two see the same file set, so the list
// is built once here rather than assembled separately at each call site.
//
// .git is dropped because it is per-checkout state, not source. Its index and
// reflogs are rewritten by every clone, fetch, and checkout, so hashing it
// moves the tag with no build-relevant change behind it. Worse for content
// vendored as a submodule: .git is a pointer file naming the submodule's path
// inside the superproject, so the same content hashes one way as a submodule,
// another as a standalone clone (a real .git directory), and a third from a
// release tarball (no .git at all) — three tags, three rebuilds, one tree.
// Dropping it collapses those to one tag, and keeps a CI clone's credentialed
// .git/config out of a published image.
//
// User patterns come last so they can layer on top (dockerignore semantics are
// last-match-wins), but note they can only subtract further: a "!.git"
// negation does not work as an opt-out, because it re-includes the tree for
// the copy while the hasher's fs.SkipDir still skips it, leaving the tag
// covering less than the image — the failure mode that ships stale content.
//
// There is deliberately no config field for keeping .git, matching the ansible
// trees hashed through the same path. If a genuine need for git metadata
// inside an image turns up, adding the field then is additive; carrying one
// now on speculation could only be removed by breaking configs.
func (d *Directory) EffectiveExcludes() []string {
	out := make([]string, 0, len(gitExcludes)+len(d.Excludes))
	out = append(out, gitExcludes...)
	return append(out, d.Excludes...)
}

// Repo represents a package repository configuration.
// Exactly one of Content, Src, or URL must be specified.
type Repo struct {
	Path    string `yaml:"path"`    // Destination path in the image (required)
	Content string `yaml:"content"` // Inline repo file content
	URL     string `yaml:"url"`     // URL to download repo file from
	Src     string `yaml:"src"`     // Source repo file path on host
	GPGKey  string `yaml:"gpg"`     // Optional: URL to GPG key for repository signing verification
}

// Actions defines what to install and what commands to run during the build.
type Actions struct {
	Install  Install   `yaml:"install"`  // Package installation configuration
	Commands []Command `yaml:"commands"` // Commands to run in the container
}

// Install specifies packages, groups, and modules to install.
// Not all package managers support all options (e.g., zypper doesn't support groups).
type Install struct {
	PreInstall     []PreInstall `yaml:"pre_install"`     // Commands to run befoer the install operations
	Packages       []string     `yaml:"packages"`        // Individual packages to install
	Groups         []string     `yaml:"groups"`          // Package groups to install (DNF only)
	Modules        []Module     `yaml:"modules"`         // DNF modules to enable/install (DNF only)
	RemovePackages []string     `yaml:"remove_packages"` // Packages to remove after installation
}

// PreInstall represents the pre-install operations
type PreInstall struct {
	Run string `yaml:"run"` // Command to run as part of pre-install
}

// Module represents a DNF module operation.
// DNF modules allow installing specific versions of software stacks.
type Module struct {
	Name   string `yaml:"name"`   // Module name (e.g., "nodejs")
	Stream string `yaml:"stream"` // Module stream/version (e.g., "18")
	Action string `yaml:"action"` // Action: "enable", "install", "disable"
}

// Command represents a command to run in the container.
// Exactly one of Run, Script, or Ansible must be specified.
type Command struct {
	Run     string          `yaml:"run"`     // Simple command to run (e.g., "systemctl enable service")
	Script  string          `yaml:"script"`  // Multi-line shell script to run
	Ansible *AnsibleCommand `yaml:"ansible"` // Ansible playbook execution
	Env     *EnvConfig      `yaml:"env"`     // Optional: Command-level environment variables
	Mounts  []BindMount     `yaml:"mounts"`  // Optional: bind mounts for this command
}

// AnsibleCommand configures Ansible playbook execution inside the container.
// It copies playbooks, inventory, and roles to the container, generates a
// dynamic inventory for localhost, and executes ansible-playbook.
type AnsibleCommand struct {
	Playbook  string            `yaml:"playbook"`   // Path to playbook file (required, relative to config)
	Inventory string            `yaml:"inventory"`  // Path to inventory directory or file (optional)
	Roles     string            `yaml:"roles"`      // Path to roles directory (optional, defaults to "roles")
	Groups    []string          `yaml:"groups"`     // Groups to assign localhost to (required)
	ExtraVars map[string]string `yaml:"extra_vars"` // Extra variables to pass with -e flag
	Tags      string            `yaml:"tags"`       // Tags to run (--tags)
	SkipTags  string            `yaml:"skip_tags"`  // Tags to skip (--skip-tags)
	Verbose   int               `yaml:"verbose"`    // Verbosity level (0-4)
	CheckMode bool              `yaml:"check_mode"` // Run in check mode (--check)
}

// Publish defines where to publish the built image.
// Multiple publishers can be specified to publish to multiple destinations.
//
// Only fields consumed by at least one publisher (see internal/publisher/*)
// are listed here. Adding a field that no publisher reads creates the same
// silent-no-op trap the previously-dropped "endpoint" and "format" keys had:
// users would set them in YAML and watch nothing happen.
type Publish struct {
	Type      string `yaml:"type"`
	URL       string `yaml:"url"`
	Bucket    string `yaml:"bucket"`
	Prefix    string `yaml:"prefix"`
	Path      string `yaml:"path"`
	TLSVerify *bool  `yaml:"tls-verify"`

	// PromoteOnly marks this block as a destination *descriptor* rather than a
	// build-time action: `build` never writes to it, but `promote` uses it as a
	// target. This is what lets a layer declare where its S3 boot artifacts
	// live (url/bucket/prefix, needed to compute the object keys) without every
	// rebuild uploading a rootfs nobody boots. Defaults to false, so existing
	// configs keep publishing at build time.
	PromoteOnly bool `yaml:"promote-only"`
}

// Used for switch-case so I can make things easier add in the future
type CommandType int

const (
	CommandRun     CommandType = iota // Simple command (Run field)
	CommandScript                     // Multi-line script (Script field)
	CommandAnsible                    // Ansible playbook execution (Ansible field)
)

// Type returns the CommandType for this command.
// It determines whether to execute the Run field, Script field, or Ansible field.
func (c *Command) Type() CommandType {
	if c.Ansible != nil {
		return CommandAnsible
	}
	if c.Script != "" {
		return CommandScript
	}
	return CommandRun
}

// LoadConfigWithVars reads a YAML config file, renders it as a Go template
// against the provided variables (arbitrary YAML/JSON-shaped data), then
// unmarshals and validates the result.
func LoadConfigWithVars(path string, vars map[string]interface{}) (*Config, error) {
	rendered, err := RenderConfig(path, vars)
	if err != nil {
		return nil, err
	}
	return ParseAndValidate(rendered, path)
}

// ParseAndValidate unmarshals rendered config YAML and validates it. name is
// used in error messages (typically the source file path).
func ParseAndValidate(rendered, name string) (*Config, error) {
	var cfg Config
	if err := yaml.Unmarshal([]byte(rendered), &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}

	// meta.from is optional and its absence means scratch. Normalise it here,
	// at the one place every config passes through, because the rest of the
	// codebase decides "is this a scratch build?" by comparing against the
	// literal string "scratch" (builder.Build, builder.importGPGKeys,
	// builder.removePackages, buildah.NewContainer). Leaving it empty made
	// buildah create an empty container while the builder took the parent-image
	// path, so installs ran against a rootfs with no package manager in it.
	if cfg.Meta.From == "" {
		cfg.Meta.From = "scratch"
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}

	return &cfg, nil
}

// RenderConfig reads the file at path and renders it as a Go text/template
// using the provided vars (arbitrary YAML/JSON-shaped data). Referencing a
// key that isn't present in vars is a hard error (missingkey=error): a missing
// variable silently rendering to nothing produces broken configs (e.g. an
// empty repo baseurl), so we fail loudly instead. A template that wants an
// optional value must define it (a var file default, or `{{ if index . "x" }}`
// to test presence without a direct field access).
func RenderConfig(path string, vars map[string]interface{}) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}

	t, err := template.New("config").Option("missingkey=error").Parse(string(raw))
	if err != nil {
		return "", fmt.Errorf("parse template: %w", err)
	}

	var buf bytes.Buffer
	if err := t.Execute(&buf, vars); err != nil {
		return "", fmt.Errorf("execute template: %w", err)
	}

	return buf.String(), nil
}

// OpenSCAP defines security scanning configuration using OpenSCAP tools.
// OpenSCAP provides security compliance checking and vulnerability assessment.
type OpenSCAP struct {
	InstallSCAP    bool   `yaml:"install_scap"`     // Install openscap-utils, scap-security-guide, bzip2
	SCAPBenchmark  bool   `yaml:"scap_benchmark"`   // Run XCCDF security benchmark scan
	OVALEval       bool   `yaml:"oval_eval"`        // Run OVAL vulnerability evaluation
	Profile        string `yaml:"profile"`          // SCAP profile (e.g., xccdf_org.ssgproject.content_profile_stig)
	BenchmarkPath  string `yaml:"benchmark_path"`   // Path to XCCDF XML file (e.g., /usr/share/xml/scap/ssg/content/ssg-rl9-ds.xml)
	OVALUrl        string `yaml:"oval_url"`         // URL to download OVAL definitions (usually .bz2 compressed)
	ResultsPath    string `yaml:"results_path"`     // Path to save scan results (default: /root/scan.xml)
	RemediatePath  string `yaml:"remediate_path"`   // Path to save remediation script (default: /root/remediate.sh)
	OVALResultPath string `yaml:"oval_result_path"` // Path to save OVAL results (default: /root/vulnerabilities.xml)
}

// ContainerImage configures a container image to pull, save as a docker-archive
// tar, copy into the OS image, and optionally load into the OS image's own
// podman/containers storage so it appears in `podman images` on boot.
type ContainerImage struct {
	Image     string `yaml:"image"`                // Container image reference to pull (e.g. docker.io/library/hello-world:latest)
	Dest      string `yaml:"dest,omitempty"`       // Directory in the OS image to store the docker-archive tar (default: /var/lib/containers/images)
	Load      *bool  `yaml:"load,omitempty"`       // Also load the image into the OS image's containers storage (default: true)
	TLSVerify *bool  `yaml:"tls_verify,omitempty"` // Verify TLS when pulling from a registry (default: true)
}

// TarFile configures a tar/gzip/zip artifact to copy into the OS image.
// When no dest is given, the destination is derived from the artifact's path
// as /opt/artifacts/<component>/<version> using the version-like directory
// segment immediately preceding the file name.
type TarFile struct {
	Src       string `yaml:"src"`                  // Source path on the build host or HTTP(S) URL to download
	Dest      string `yaml:"dest,omitempty"`       // Destination directory in the OS image (default: /opt/artifacts/<component>/<version>)
	Extract   *bool  `yaml:"extract,omitempty"`    // Whether to auto-extract the archive in place (default: true)
	TLSVerify *bool  `yaml:"tls_verify,omitempty"` // Verify TLS certificates when downloading from an HTTPS URL (default: true)
}

// OtherFile is an alias for TarFile that uses the field names tar_file/path.
// It exists for config compatibility: tar_file is the source archive and path
// is the destination directory in the OS image. When path is omitted, the
// default destination is derived from the source path using artifact versioning.
type OtherFile struct {
	TarFile   string `yaml:"tar_file"`             // Source path on the build host or HTTP(S) URL to download
	Path      string `yaml:"path,omitempty"`       // Destination directory in the OS image (default: /opt/artifacts/<component>/<version>)
	Extract   *bool  `yaml:"extract,omitempty"`    // Whether to auto-extract the archive in place (default: true)
	TLSVerify *bool  `yaml:"tls_verify,omitempty"` // Verify TLS certificates when downloading from an HTTPS URL (default: true)
}

// ToTarFile converts an OtherFile to the canonical TarFile representation.
func (of OtherFile) ToTarFile() TarFile {
	return TarFile{
		Src:       of.TarFile,
		Dest:      of.Path,
		Extract:   of.Extract,
		TLSVerify: of.TLSVerify,
	}
}

// TLSVerify returns whether to verify TLS certificates when pulling base images.
// Defaults to true (verify) if not explicitly set.
func (m *Meta) TLSVerify() bool {
	if m.FromTLSVerify != nil {
		return *m.FromTLSVerify
	}
	return true // default to verify
}
