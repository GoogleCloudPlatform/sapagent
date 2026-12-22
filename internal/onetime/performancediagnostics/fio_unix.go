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
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

type unixFIOTargetDir struct {
	dir     string
	fd      int
	euid    uint32
	leafUID uint32
	leafGID uint32
}

// validateFIODirFD verifies that a directory descriptor is a directory, is not
// world-writable or non-root group-writable without the sticky bit, and
// (unless allowNonRootOwner is set for an explicitly opted-in live HANA mount)
// is owned by euid or root.
func validateFIODirFD(fd int, dirPath string, euid uint32, allowNonRootOwner bool) (unix.Stat_t, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return st, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return st, fmt.Errorf("FIO directory %q is not a directory", dirPath)
	}
	if st.Mode&0002 != 0 && st.Mode&unix.S_ISVTX == 0 {
		return st, fmt.Errorf("FIO directory %q is world-writable without sticky bit (mode %04o)", dirPath, uint32(st.Mode)&07777)
	}
	if st.Mode&0020 != 0 && st.Gid != 0 && st.Mode&unix.S_ISVTX == 0 {
		return st, fmt.Errorf("FIO directory %q is group-writable by gid %d without sticky bit (mode %04o)", dirPath, st.Gid, uint32(st.Mode)&07777)
	}
	if allowNonRootOwner {
		return st, nil
	}
	if st.Uid != euid && st.Uid != 0 {
		return st, fmt.Errorf("FIO directory %q is owned by uid %d, want %d or 0", dirPath, st.Uid, euid)
	}
	return st, nil
}

// openSecureFIODir walks dir component by component using O_DIRECTORY and
// O_NOFOLLOW, rejecting symlinks and validating ancestor/leaf permissions.
func openSecureFIODir(dir string, allowNonRootLeaf bool) (fioTargetDir, error) {
	return openSecureFIODirWithUID(dir, uint32(os.Geteuid()), allowNonRootLeaf)
}

func openSecureFIODirWithUID(dir string, euid uint32, allowNonRootLeaf bool) (fioTargetDir, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("FIO target directory %q must be an absolute path", dir)
	}
	cleanDir := filepath.Clean(dir)
	if cleanDir == "/" {
		return nil, fmt.Errorf("refusing to use root directory %q as FIO target directory", dir)
	}
	parts := strings.Split(strings.TrimPrefix(cleanDir, "/"), string(filepath.Separator))

	dirFD, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("opening root directory: %v", err)
	}
	closeFD := true
	defer func() {
		if closeFD && dirFD >= 0 {
			_ = unix.Close(dirFD)
		}
	}()

	currentPath := "/"
	if _, err := validateFIODirFD(dirFD, currentPath, euid, false); err != nil {
		return nil, err
	}
	var leafStat unix.Stat_t
	for i, part := range parts {
		nextFD, err := unix.Openat(dirFD, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, fmt.Errorf("opening FIO path component %q under %q: %v", part, currentPath, err)
		}
		_ = unix.Close(dirFD)
		dirFD = nextFD
		currentPath = filepath.Join(currentPath, part)
		isLeaf := i == len(parts)-1
		st, err := validateFIODirFD(dirFD, currentPath, euid, isLeaf && allowNonRootLeaf)
		if err != nil {
			return nil, err
		}
		if isLeaf {
			leafStat = st
		}
	}

	closeFD = false
	return &unixFIOTargetDir{
		dir:     cleanDir,
		fd:      dirFD,
		euid:    euid,
		leafUID: leafStat.Uid,
		leafGID: leafStat.Gid,
	}, nil
}

func (u *unixFIOTargetDir) Owner() (uint32, uint32) {
	return u.leafUID, u.leafGID
}

func (u *unixFIOTargetDir) DiskSpace() (uint64, uint64, error) {
	var stat unix.Statfs_t
	if err := unix.Fstatfs(u.fd, &stat); err != nil {
		return 0, 0, fmt.Errorf("fstatfs %q: %v", u.dir, err)
	}
	if stat.Bsize <= 0 {
		return 0, 0, fmt.Errorf("invalid filesystem block size %d for %q", stat.Bsize, u.dir)
	}
	blockSize := uint64(stat.Bsize)
	return stat.Bavail * blockSize, stat.Blocks * blockSize, nil
}

func (u *unixFIOTargetDir) CreateTempDir() (string, func() error, error) {
	var randBytes [16]byte
	if _, err := rand.Read(randBytes[:]); err != nil {
		return "", nil, fmt.Errorf("generating random FIO directory name: %v", err)
	}
	name := ".google-cloud-sap-agent-fio-" + hex.EncodeToString(randBytes[:])
	tempPath := filepath.Join(u.dir, name)

	if err := unix.Mkdirat(u.fd, name, 0700); err != nil {
		return "", nil, fmt.Errorf("creating temporary FIO directory %q: %v", tempPath, err)
	}
	tempFD, err := unix.Openat(u.fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = unix.Unlinkat(u.fd, name, unix.AT_REMOVEDIR)
		return "", nil, fmt.Errorf("opening temporary FIO directory %q: %v", tempPath, err)
	}

	var st unix.Stat_t
	if err := unix.Fstat(tempFD, &st); err != nil || st.Uid != u.euid {
		_ = unix.Close(tempFD)
		_ = unix.Unlinkat(u.fd, name, unix.AT_REMOVEDIR)
		if err != nil {
			return "", nil, fmt.Errorf("stating temporary FIO directory %q: %v", tempPath, err)
		}
		return "", nil, fmt.Errorf("temporary FIO directory %q is owned by uid %d, want %d", tempPath, st.Uid, u.euid)
	}
	if err := unix.Fchmod(tempFD, 0700); err != nil {
		_ = unix.Close(tempFD)
		_ = unix.Unlinkat(u.fd, name, unix.AT_REMOVEDIR)
		return "", nil, fmt.Errorf("chmod temporary FIO directory %q: %v", tempPath, err)
	}
	// When root targets a non-root-owned directory (e.g. <sid>adm-owned
	// /hana/data), hand ownership of the 0700 staging dir to that user so fio
	// can run unprivileged as the directory owner.
	if u.euid == 0 && u.leafUID != 0 {
		if err := unix.Fchown(tempFD, int(u.leafUID), int(u.leafGID)); err != nil {
			_ = unix.Close(tempFD)
			_ = unix.Unlinkat(u.fd, name, unix.AT_REMOVEDIR)
			return "", nil, fmt.Errorf("chown temporary FIO directory %q to %d:%d: %v", tempPath, u.leafUID, u.leafGID, err)
		}
	}

	cleanup := func() error {
		var rmErrs []error
		if err := unix.Unlinkat(tempFD, "testfile", 0); err != nil && !errors.Is(err, unix.ENOENT) {
			rmErrs = append(rmErrs, fmt.Errorf("unlinking FIO testfile in %q: %v", tempPath, err))
		}
		if err := unix.Close(tempFD); err != nil {
			rmErrs = append(rmErrs, fmt.Errorf("closing temporary FIO directory %q: %v", tempPath, err))
		}
		if err := unix.Unlinkat(u.fd, name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
			rmErrs = append(rmErrs, fmt.Errorf("removing temporary FIO directory %q: %v", tempPath, err))
		}
		return errors.Join(rmErrs...)
	}
	return tempPath, cleanup, nil
}

func (u *unixFIOTargetDir) Close() error {
	if u.fd < 0 {
		return nil
	}
	err := unix.Close(u.fd)
	u.fd = -1
	return err
}

func notifyFIOContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
}
