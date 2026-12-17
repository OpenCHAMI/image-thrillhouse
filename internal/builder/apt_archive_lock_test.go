// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package builder

import "testing"

func TestAPTArchiveLockIsNonblockingAndReusable(t *testing.T) {
	dir := t.TempDir()
	first, err := tryAPTArchiveLock(dir)
	if err != nil || first == nil {
		t.Fatalf("acquire cache lock: lock=%v err=%v", first, err)
	}
	t.Cleanup(func() { _ = first.Close() })

	contender, err := tryAPTArchiveLock(dir)
	if err != nil || contender != nil {
		t.Fatalf("expected a cache miss while locked: lock=%v err=%v", contender, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	next, err := tryAPTArchiveLock(dir)
	if err != nil || next == nil {
		t.Fatalf("reacquire cache lock: lock=%v err=%v", next, err)
	}
	t.Cleanup(func() { _ = next.Close() })
}
