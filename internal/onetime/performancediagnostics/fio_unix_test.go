//go:build !windows

/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package performancediagnostics

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestOpenSecureFIODirLifecycle(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("filepath.EvalSymlinks() failed: %v", err)
	}
	dir := filepath.Join(base, "target")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatalf("os.Mkdir(%q) failed: %v", dir, err)
	}

	handle, err := openSecureFIODir(dir, false)
	if err != nil {
		t.Fatalf("openSecureFIODir(%q) failed: %v", dir, err)
	}
	defer handle.Close()

	avail, total, err := handle.DiskSpace()
	if err != nil {
		t.Fatalf("DiskSpace() failed: %v", err)
	}
	if avail == 0 || total == 0 || avail > total {
		t.Errorf("DiskSpace() = (%d, %d), want 0 < avail <= total", avail, total)
	}

	tempDir, cleanup, err := handle.CreateTempDir()
	if err != nil {
		t.Fatalf("CreateTempDir() failed: %v", err)
	}
	fi, err := os.Stat(tempDir)
	if err != nil {
		t.Fatalf("os.Stat(%q) failed: %v", tempDir, err)
	}
	if got := fi.Mode().Perm(); got != 0700 {
		t.Errorf("CreateTempDir() mode = %04o, want 0700", got)
	}

	testFile := filepath.Join(tempDir, "testfile")
	if err := os.WriteFile(testFile, []byte("data"), 0600); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", testFile, err)
	}
	if err := cleanup(); err != nil {
		t.Fatalf("cleanup() failed: %v", err)
	}
	if _, err := os.Stat(tempDir); !os.IsNotExist(err) {
		t.Errorf("os.Stat(%q) after cleanup = %v, want os.ErrNotExist", tempDir, err)
	}
}

func TestOpenSecureFIODirValidation(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("filepath.EvalSymlinks() failed: %v", err)
	}

	worldWritable := filepath.Join(base, "world_writable")
	if err := os.Mkdir(worldWritable, 0755); err != nil {
		t.Fatalf("os.Mkdir(%q) failed: %v", worldWritable, err)
	}
	if err := os.Chmod(worldWritable, 0777); err != nil {
		t.Fatalf("os.Chmod(%q, 0777) failed: %v", worldWritable, err)
	}
	worldWritableChild := filepath.Join(worldWritable, "child")
	if err := os.Mkdir(worldWritableChild, 0700); err != nil {
		t.Fatalf("os.Mkdir(%q) failed: %v", worldWritableChild, err)
	}

	stickyDir := filepath.Join(base, "sticky")
	if err := os.Mkdir(stickyDir, 0755); err != nil {
		t.Fatalf("os.Mkdir(%q) failed: %v", stickyDir, err)
	}
	if err := os.Chmod(stickyDir, os.ModeSticky|0777); err != nil {
		t.Fatalf("os.Chmod(%q, 1777) failed: %v", stickyDir, err)
	}

	realDir := filepath.Join(base, "real")
	if err := os.Mkdir(realDir, 0700); err != nil {
		t.Fatalf("os.Mkdir(%q) failed: %v", realDir, err)
	}
	symlinkDir := filepath.Join(base, "link")
	if err := os.Symlink(realDir, symlinkDir); err != nil {
		t.Fatalf("os.Symlink(%q, %q) failed: %v", realDir, symlinkDir, err)
	}

	otherUID := uint32(os.Geteuid()) + 1
	tests := []struct {
		name             string
		dir              string
		euid             uint32
		allowNonRootLeaf bool
		wantErr          bool
	}{
		{name: "world_writable_rejected", dir: worldWritable, euid: uint32(os.Geteuid()), wantErr: true},
		{name: "world_writable_ancestor_rejected", dir: worldWritableChild, euid: uint32(os.Geteuid()), wantErr: true},
		{name: "sticky_dir_allowed", dir: stickyDir, euid: uint32(os.Geteuid()), wantErr: false},
		{name: "symlink_rejected", dir: symlinkDir, euid: uint32(os.Geteuid()), wantErr: true},
		{name: "root_dir_rejected", dir: "/", euid: uint32(os.Geteuid()), wantErr: true},
		{name: "untrusted_owner_rejected_by_default", dir: realDir, euid: otherUID, allowNonRootLeaf: false, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handle, err := openSecureFIODirWithUID(tc.dir, tc.euid, tc.allowNonRootLeaf)
			if handle != nil {
				defer handle.Close()
			}
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("openSecureFIODirWithUID(%q, %d, %v) error = %v, want error = %v", tc.dir, tc.euid, tc.allowNonRootLeaf, err, tc.wantErr)
			}
		})
	}

	// Verify validateFIODirFD allows a non-root leaf owner only when explicitly
	// permitted (such as <sid>adm-owned /hana/data with -allow-live-hana-io),
	// while still rejecting non-root group-writable dirs without sticky bit.
	fd, err := unix.Open(realDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("unix.Open(%q) failed: %v", realDir, err)
	}
	defer unix.Close(fd)
	if _, err := validateFIODirFD(fd, realDir, otherUID, false); err == nil {
		t.Errorf("validateFIODirFD(%q, otherUID, false) = nil, want owner error", realDir)
	}
	if _, err := validateFIODirFD(fd, realDir, otherUID, true); err != nil {
		t.Errorf("validateFIODirFD(%q, otherUID, true) = %v, want nil", realDir, err)
	}
	if os.Getegid() != 0 {
		groupWritable := filepath.Join(base, "group_writable")
		if err := os.Mkdir(groupWritable, 0755); err != nil {
			t.Fatalf("os.Mkdir(%q) failed: %v", groupWritable, err)
		}
		if err := os.Chmod(groupWritable, 0770); err != nil {
			t.Fatalf("os.Chmod(%q, 0770) failed: %v", groupWritable, err)
		}
		gwFD, err := unix.Open(groupWritable, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("unix.Open(%q) failed: %v", groupWritable, err)
		}
		defer unix.Close(gwFD)
		if _, err := validateFIODirFD(gwFD, groupWritable, otherUID, true); err == nil {
			t.Errorf("validateFIODirFD(%q, otherUID, true) = nil, want group-writable error", groupWritable)
		}
	}
}
