#!/bin/bash
# APT Test #2: Parent Image Build
# Tests parent image functionality for Debian/Ubuntu using APT (not mmdebstrap)

set -e

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
OUTPUT_DIR="${SCRIPT_DIR}/test-output/apt-parent"
mkdir -p "$OUTPUT_DIR"

echo "════════════════════════════════════════════════════════════════"
echo "APT Test #2: Parent Image Build"
echo "Tests: APT parent image builds (builds on scratch image from test #1)"
echo "════════════════════════════════════════════════════════════════"
echo ""

# Test counter
TOTAL_TESTS=0
PASSED_TESTS=0
FAILED_TESTS=0

# Function to run a test
run_test() {
    local test_name="$1"
    local config_file="$2"
    shift 2

    if [ "$#" -eq 0 ]; then
        set -- image-thrillhouse build --config "/tests/$config_file" --log-level info
    fi

    TOTAL_TESTS=$((TOTAL_TESTS + 1))
    echo "[$TOTAL_TESTS] Testing: $test_name"
    if [ -n "$config_file" ]; then
        echo "  Config: $config_file"
    fi

    if podman run --rm \
        --device /dev/fuse \
        --cap-add=SYS_ADMIN \
        --cap-add=SETUID \
        --cap-add=SETGID \
        --security-opt seccomp=unconfined \
        --security-opt label=disable \
        -v "${SCRIPT_DIR}/tests:/tests:Z" \
        -v "${OUTPUT_DIR}:/output:Z" \
        -e BUILDAH_ISOLATION=chroot \
        image-thrillhouse:test \
        "$@" > "${OUTPUT_DIR}/${test_name}.log" 2>&1; then
        echo "  ✓ PASSED"
        PASSED_TESTS=$((PASSED_TESTS + 1))
        return 0
    else
        echo "  ✗ FAILED (see ${OUTPUT_DIR}/${test_name}.log)"
        FAILED_TESTS=$((FAILED_TESTS + 1))
        return 1
    fi
}

# Regression test: two APT repositories serving packages with identical name,
# version, architecture and byte size but different contents must not poison
# each other when sharing --package-cache-dir.
run_apt_cache_collision_test() {
    # shellcheck disable=SC2016  # Expand variables inside the builder's shell.
    run_test "apt-cache-same-size-collision" "" sh -ec '
        work=$(mktemp -d)
        cache_dir="$work/cache"
        mkdir -p "$cache_dir"

        make_repo() {
            repo_dir="$1"
            marker="$2"
            pkg_root="$work/pkg-$marker"
            mkdir -p "$repo_dir" "$pkg_root/DEBIAN" "$pkg_root/etc"
            cat > "$pkg_root/DEBIAN/control" <<EOF
Package: thrillhouse-cache-test
Version: 1.0-1
Architecture: all
Maintainer: OpenCHAMI <dev@openchami.org>
Description: Same-size APT cache collision regression fixture
EOF
            printf "%s\n" "$marker" > "$pkg_root/etc/thrillhouse-repo-marker"
            deb="$repo_dir/thrillhouse-cache-test_1.0-1_all.deb"
            dpkg-deb -Znone --build "$pkg_root" "$deb" >/dev/null
            size=$(stat -c%s "$deb")
            md5=$(md5sum "$deb" | awk "{print \$1}")
            sha256=$(sha256sum "$deb" | awk "{print \$1}")
            cat > "$repo_dir/Packages" <<EOF
Package: thrillhouse-cache-test
Version: 1.0-1
Architecture: all
Maintainer: OpenCHAMI <dev@openchami.org>
Filename: ./thrillhouse-cache-test_1.0-1_all.deb
Size: $size
MD5sum: $md5
SHA256: $sha256
Description: Same-size APT cache collision regression fixture

EOF
            pkg_size=$(stat -c%s "$repo_dir/Packages")
            pkg_md5=$(md5sum "$repo_dir/Packages" | awk "{print \$1}")
            pkg_sha256=$(sha256sum "$repo_dir/Packages" | awk "{print \$1}")
            cat > "$repo_dir/Release" <<EOF
Origin: local
Suite: local
MD5Sum:
 $pkg_md5 $pkg_size Packages
SHA256:
 $pkg_sha256 $pkg_size Packages
EOF
        }

        make_repo "$work/repo-a" "repo-a-payload"
        make_repo "$work/repo-b" "repo-b-payload"

        size_a=$(stat -c%s "$work/repo-a/thrillhouse-cache-test_1.0-1_all.deb")
        size_b=$(stat -c%s "$work/repo-b/thrillhouse-cache-test_1.0-1_all.deb")
        sha_a=$(sha256sum "$work/repo-a/thrillhouse-cache-test_1.0-1_all.deb" | awk "{print \$1}")
        sha_b=$(sha256sum "$work/repo-b/thrillhouse-cache-test_1.0-1_all.deb" | awk "{print \$1}")
        if [ "$size_a" -ne "$size_b" ]; then
            echo "expected identical .deb sizes, got $size_a vs $size_b" >&2
            exit 1
        fi
        if [ "$sha_a" = "$sha_b" ]; then
            echo "expected distinct .deb digests" >&2
            exit 1
        fi

        write_cfg() {
            cfg_path="$1"
            tag="$2"
            repo_src="$3"
            expected="$4"
            cat > "$cfg_path" <<EOF
meta:
  name: apt-cache-collision
  tags:
    - "$tag"
  from: docker://debian:bookworm-slim

layer:
  manager:
    name: apt
  directories:
    - src: "$repo_src"
      path: /tmp/local-repo
  files:
    - path: /etc/apt/sources.list.d/debian.sources
      content: |
        # disabled for local collision test
  repos:
    - path: /etc/apt/sources.list.d/local-collision.list
      content: |
        deb [trusted=yes] copy:/tmp/local-repo ./
  actions:
    install:
      packages:
        - thrillhouse-cache-test
    commands:
      - run: |
          actual=\$(cat /etc/thrillhouse-repo-marker)
          if [ "\$actual" != "$expected" ]; then
            echo "expected marker $expected, got \$actual" >&2
            exit 1
          fi

publish:
  - type: local
EOF
        }

        write_cfg "$work/build-a.yaml" "repo-a" "$work/repo-a" "repo-a-payload"
        write_cfg "$work/build-b.yaml" "repo-b" "$work/repo-b" "repo-b-payload"

        image-thrillhouse build --package-cache-dir "$cache_dir" --config "$work/build-a.yaml" --log-level info
        test -f "$cache_dir/apt/sha256/$sha_a.deb"

        image-thrillhouse build --package-cache-dir "$cache_dir" --config "$work/build-b.yaml" --log-level info
        test -f "$cache_dir/apt/sha256/$sha_b.deb"
        test -f "$cache_dir/apt/sha256/$sha_a.deb"
    ' sh
}

# Validate config
validate_config() {
    local test_name="$1"
    local config_file="$2"

    TOTAL_TESTS=$((TOTAL_TESTS + 1))
    echo "[$TOTAL_TESTS] Validating: $test_name"

    if podman run --rm \
        -v "${SCRIPT_DIR}/tests:/tests:Z" \
        image-thrillhouse:test \
        image-thrillhouse validate --config "/tests/$config_file" > "${OUTPUT_DIR}/${test_name}-validate.log" 2>&1; then
        echo "  ✓ PASSED"
        PASSED_TESTS=$((PASSED_TESTS + 1))
        return 0
    else
        echo "  ✗ FAILED (see ${OUTPUT_DIR}/${test_name}-validate.log)"
        FAILED_TESTS=$((FAILED_TESTS + 1))
        return 1
    fi
}

echo "Parent tests use public open-source base images (Ubuntu, Debian)"
echo ""

echo "Preparing image-thrillhouse container (if needed)..."
NEEDS_BUILD=0
if [ "${REBUILD_IMAGE:-0}" = "1" ]; then
    echo "REBUILD_IMAGE=1 set, forcing rebuild"
    NEEDS_BUILD=1
elif ! podman image exists image-thrillhouse:test && ! podman image exists localhost/image-thrillhouse:test; then
    NEEDS_BUILD=1
fi
if [ "$NEEDS_BUILD" = "1" ]; then
    cd "${SCRIPT_DIR}" && podman build -t image-thrillhouse:test -f Dockerfile . > "${OUTPUT_DIR}/container-build.log" 2>&1
    echo "✓ Container built"
else
    echo "✓ Container already exists (set REBUILD_IMAGE=1 to force rebuild)"
fi
echo ""

if [ "${1:-}" = "--cache-collision-only" ]; then
    run_apt_cache_collision_test
    exit 0
fi

echo "════════════════════════════════════════════════════════════════"
echo "Phase 1: Configuration Validation"
echo "════════════════════════════════════════════════════════════════"
echo ""

# Validate the parent build configs
validate_config "debian-parent-validation" "apt/debian-parent.yaml"

echo ""
echo "════════════════════════════════════════════════════════════════"
echo "Phase 2: APT Parent Image Build Tests"
echo "════════════════════════════════════════════════════════════════"
echo ""

# Test 1: Basic parent build with APT
run_test "ubuntu-parent-basic" "apt/debian-parent.yaml"

# Test 2: Parent build with Debian tasks
run_test "debian-parent-tasks" "apt/debian-parent-tasks.yaml"

# Test 3: Parent build with files
run_test "ubuntu-parent-files" "apt/debian-parent-files.yaml"

# Test 4: Parent build with commands only
run_test "debian-parent-commands" "apt/debian-parent-commands.yaml"

# Test 5: APT cache same-version, same-size collision regression
run_apt_cache_collision_test

echo ""
echo "════════════════════════════════════════════════════════════════"
echo "Test Results Summary"
echo "════════════════════════════════════════════════════════════════"
echo ""
echo "Total Tests:  $TOTAL_TESTS"
echo "Passed:       $PASSED_TESTS"
echo "Failed:       $FAILED_TESTS"
echo ""
echo "Output directory: $OUTPUT_DIR"
echo "Logs: ${OUTPUT_DIR}/*.log"
echo ""

if [ $FAILED_TESTS -eq 0 ]; then
    echo "✓ All tests passed!"
    exit 0
else
    echo "✗ Some tests failed"
    exit 1
fi
