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

package onetime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

var dirGeteuid = os.Geteuid

// validateAncestorDirFD verifies that an intermediate directory descriptor is
// owned by euid or root and is not world-writable without the sticky bit.
func validateAncestorDirFD(fd int, dirPath string, euid uint32) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("log ancestor directory %q is not a directory", dirPath)
	}
	if st.Uid != euid && st.Uid != 0 {
		return fmt.Errorf("log ancestor directory %q is owned by uid %d, want %d or 0", dirPath, st.Uid, euid)
	}
	if st.Mode&0002 != 0 && st.Mode&unix.S_ISVTX == 0 {
		return fmt.Errorf("log ancestor directory %q is world-writable without sticky bit (mode %04o)", dirPath, uint32(st.Mode)&07777)
	}
	return nil
}

// ensureOwnedDir walks dir component by component using
// openat(O_RDONLY|O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC) and mkdirat, creating
// missing directories with mode while refusing both absolute and relative
// symlinks, avoiding blocking on FIFOs, and verifying ancestor ownership and
// non-world-writable permissions at every step. It then verifies via fstat on
// the opened leaf directory descriptor that dir is owned by the current
// effective UID, enforcing root:root ownership when euid is 0 and mode on that
// descriptor.
func ensureOwnedDir(dir string, mode os.FileMode) error {
	cleanDir := filepath.Clean(dir)
	if !filepath.IsAbs(cleanDir) {
		return fmt.Errorf("log directory %q must be an absolute path", dir)
	}
	if runtime.GOOS == "darwin" {
		for _, prefix := range []string{"/var", "/tmp"} {
			if cleanDir == prefix || strings.HasPrefix(cleanDir, prefix+"/") {
				cleanDir = "/private" + cleanDir
				break
			}
		}
	}

	euid := uint32(dirGeteuid())
	dirFD, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() {
		if dirFD >= 0 {
			_ = unix.Close(dirFD)
		}
	}()

	rel := strings.TrimPrefix(cleanDir, "/")
	var parts []string
	if rel != "" && rel != "." {
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			if part == "" || part == "." {
				continue
			}
			if part == ".." {
				return fmt.Errorf("log directory %q contains invalid path component %q", dir, part)
			}
			parts = append(parts, part)
		}
	}

	if len(parts) == 0 {
		return fmt.Errorf("refusing to modify root directory %q", dir)
	}
	if err := validateAncestorDirFD(dirFD, cleanDir, euid); err != nil {
		return err
	}

	for i, part := range parts {
		nextFD, err := unix.Openat(dirFD, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) {
			if mkErr := unix.Mkdirat(dirFD, part, uint32(mode)); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
				return mkErr
			}
			nextFD, err = unix.Openat(dirFD, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		}
		if err != nil {
			return err
		}
		_ = unix.Close(dirFD)
		dirFD = nextFD
		if i < len(parts)-1 {
			if err := validateAncestorDirFD(dirFD, cleanDir, euid); err != nil {
				return err
			}
		}
	}

	var st unix.Stat_t
	if err := unix.Fstat(dirFD, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("log directory %q is not a directory", cleanDir)
	}
	if st.Uid != euid {
		return fmt.Errorf("log directory %q is owned by uid %d, want %d", cleanDir, st.Uid, euid)
	}
	if euid == 0 {
		if err := unix.Fchown(dirFD, 0, 0); err != nil {
			return err
		}
	}
	return unix.Fchmod(dirFD, uint32(mode))
}
