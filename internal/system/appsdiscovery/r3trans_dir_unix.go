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

package appsdiscovery

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/commandlineexecutor"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"
)

const (
	r3transBaseDirMode     = 0711
	r3transWorkDirMode     = 0750
	r3transOutDirMode      = 0700
	r3transControlFileMode = 0640
	userLookupTimeoutSec   = 10
)

type unixR3transWorkspace struct {
	workDir         string
	dirFD           int
	controlFilePath string
	tmpLogPath      string
	dataFilePath    string
	outputPath      string
	euid            uint32
	sidGID          int
}

func (w *unixR3transWorkspace) ControlFilePath() string { return w.controlFilePath }
func (w *unixR3transWorkspace) TmpLogPath() string      { return w.tmpLogPath }
func (w *unixR3transWorkspace) DataFilePath() string    { return w.dataFilePath }
func (w *unixR3transWorkspace) OutputPath() string      { return w.outputPath }

func (w *unixR3transWorkspace) WriteControlFile(contents string) (retErr error) {
	// Create with 0600 first so the file is not readable by group members until
	// fully written and chowned.
	fd, err := unix.Openat(w.dirFD, r3transControlFile, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return fmt.Errorf("creating control file %q: %w", w.controlFilePath, err)
	}
	f := os.NewFile(uintptr(fd), w.controlFilePath)
	defer func() {
		if closeErr := f.Close(); closeErr != nil && retErr == nil {
			retErr = fmt.Errorf("closing control file %q: %w", w.controlFilePath, closeErr)
		}
	}()

	if _, err := f.WriteString(contents); err != nil {
		return fmt.Errorf("writing control file %q: %w", w.controlFilePath, err)
	}
	if w.euid == 0 {
		if err := f.Chown(0, w.sidGID); err != nil {
			return fmt.Errorf("setting ownership on control file %q: %w", w.controlFilePath, err)
		}
	}
	if err := f.Chmod(r3transControlFileMode); err != nil {
		return fmt.Errorf("setting permissions on control file %q: %w", w.controlFilePath, err)
	}
	return nil
}

func (w *unixR3transWorkspace) ReadOutput() ([]byte, error) {
	return readRegularFileNoFollow(w.outputPath, maxR3transOutputBytes)
}

func (w *unixR3transWorkspace) Cleanup() error {
	if w.dirFD >= 0 {
		_ = unix.Close(w.dirFD)
		w.dirFD = -1
	}
	return os.RemoveAll(w.workDir)
}

// newRealR3transWorkspace creates a per-run directory layout under baseDir:
//   - baseDir: owned by root:root (or current euid), mode 0711 (traversable, not listable/writable)
//   - workDir (baseDir/r3trans-*): owned by root:<sidGID>, mode 0750
//   - outDir (workDir/out): owned by <sidUID>:<sidGID>, mode 0700
//
// All directory traversal and permission updates use openat(O_DIRECTORY|O_NOFOLLOW)
// and FD-based fstat/fchown/fchmod to prevent symlink and TOCTOU races.
func newRealR3transWorkspace(ctx context.Context, baseDir, sidAdm string, execFn commandlineexecutor.Execute) (r3transWorkspace, error) {
	return newUnixR3transWorkspace(ctx, baseDir, sidAdm, nil, execFn, nil)
}

func newUnixR3transWorkspace(ctx context.Context, baseDir, sidAdm string, lookupUser func(string) (*user.User, error), execFn commandlineexecutor.Execute, geteuid func() int) (r3transWorkspace, error) {
	if strings.ContainsAny(baseDir, "'\n\r") {
		return nil, fmt.Errorf("r3trans base directory %q contains disallowed characters", baseDir)
	}
	if geteuid == nil {
		geteuid = os.Geteuid
	}
	euid := uint32(geteuid())

	var sidUID, sidGID int
	if euid == 0 {
		var err error
		sidUID, sidGID, err = resolveUserIDs(ctx, sidAdm, lookupUser, execFn)
		if err != nil {
			return nil, fmt.Errorf("resolving user %q for r3trans workspace: %w", sidAdm, err)
		}
	}

	baseDirFD, cleanBaseDir, err := openOrCreateSecureBaseDir(baseDir, r3transBaseDirMode, euid)
	if err != nil {
		return nil, fmt.Errorf("preparing r3trans base directory %q: %w", baseDir, err)
	}
	defer unix.Close(baseDirFD)

	workDir, err := os.MkdirTemp(cleanBaseDir, "r3trans-*")
	if err != nil {
		return nil, fmt.Errorf("creating per-run r3trans directory in %q: %w", cleanBaseDir, err)
	}
	cleanupOnErr := func() {
		_ = os.RemoveAll(workDir)
	}

	workDirFD, err := unix.Openat(baseDirFD, filepath.Base(workDir), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("opening per-run r3trans directory %q: %w", workDir, err)
	}

	var workSt unix.Stat_t
	if err := unix.Fstat(workDirFD, &workSt); err != nil {
		_ = unix.Close(workDirFD)
		cleanupOnErr()
		return nil, fmt.Errorf("stating per-run r3trans directory %q: %w", workDir, err)
	}
	if workSt.Mode&unix.S_IFMT != unix.S_IFDIR || workSt.Uid != euid {
		_ = unix.Close(workDirFD)
		cleanupOnErr()
		return nil, fmt.Errorf("per-run r3trans directory %q has unexpected type or owner uid %d (want %d)", workDir, workSt.Uid, euid)
	}

	if err := unix.Mkdirat(workDirFD, r3transOutSubdir, r3transOutDirMode); err != nil {
		_ = unix.Close(workDirFD)
		cleanupOnErr()
		return nil, fmt.Errorf("creating r3trans output directory in %q: %w", workDir, err)
	}
	outDirFD, err := unix.Openat(workDirFD, r3transOutSubdir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = unix.Close(workDirFD)
		cleanupOnErr()
		return nil, fmt.Errorf("opening r3trans output directory in %q: %w", workDir, err)
	}
	if euid == 0 {
		if err := unix.Fchown(outDirFD, sidUID, sidGID); err != nil {
			_ = unix.Close(outDirFD)
			_ = unix.Close(workDirFD)
			cleanupOnErr()
			return nil, fmt.Errorf("setting ownership on r3trans output directory: %w", err)
		}
	}
	if err := unix.Fchmod(outDirFD, r3transOutDirMode); err != nil {
		_ = unix.Close(outDirFD)
		_ = unix.Close(workDirFD)
		cleanupOnErr()
		return nil, fmt.Errorf("setting permissions on r3trans output directory: %w", err)
	}
	_ = unix.Close(outDirFD)

	if euid == 0 {
		if err := unix.Fchown(workDirFD, 0, sidGID); err != nil {
			_ = unix.Close(workDirFD)
			cleanupOnErr()
			return nil, fmt.Errorf("setting group ownership on r3trans directory %q: %w", workDir, err)
		}
	}
	if err := unix.Fchmod(workDirFD, r3transWorkDirMode); err != nil {
		_ = unix.Close(workDirFD)
		cleanupOnErr()
		return nil, fmt.Errorf("setting permissions on r3trans directory %q: %w", workDir, err)
	}

	outDir := filepath.Join(workDir, r3transOutSubdir)
	dataFilePath := filepath.Join(outDir, r3transDataFile)

	return &unixR3transWorkspace{
		workDir:         workDir,
		dirFD:           workDirFD,
		controlFilePath: filepath.Join(workDir, r3transControlFile),
		tmpLogPath:      filepath.Join(outDir, r3transTmpLogFile),
		dataFilePath:    dataFilePath,
		outputPath:      filepath.Join(outDir, r3transOutputFile),
		euid:            euid,
		sidGID:          sidGID,
	}, nil
}

// validateAncestorDirFD verifies that an intermediate directory descriptor is
// owned by euid or root and is not world-writable without the sticky bit.
func validateAncestorDirFD(fd int, dirPath string, euid uint32) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("ancestor directory %q is not a directory", dirPath)
	}
	if st.Uid != euid && st.Uid != 0 {
		return fmt.Errorf("ancestor directory %q is owned by uid %d, want %d or 0", dirPath, st.Uid, euid)
	}
	if st.Mode&0002 != 0 && st.Mode&unix.S_ISVTX == 0 {
		return fmt.Errorf("ancestor directory %q is world-writable without sticky bit (mode %04o)", dirPath, uint32(st.Mode)&07777)
	}
	return nil
}

// openOrCreateSecureBaseDir walks dir component by component using
// openat(O_RDONLY|O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC) and mkdirat, refusing
// symlinks at every step, verifying ancestor ownership and non-world-writable
// permissions, and enforcing ownership and mode on the opened leaf FD.
// Caller is responsible for closing the returned file descriptor.
func openOrCreateSecureBaseDir(dir string, mode os.FileMode, euid uint32) (int, string, error) {
	if !filepath.IsAbs(dir) {
		return -1, "", fmt.Errorf("base directory %q must be an absolute path", dir)
	}
	for _, seg := range strings.Split(dir, "/") {
		if seg == ".." {
			return -1, "", fmt.Errorf("base directory %q must not contain parent traversal segments", dir)
		}
	}
	cleanDir := normalizeBaseDirForOS(filepath.Clean(dir), runtime.GOOS)

	rel := strings.TrimPrefix(cleanDir, "/")
	var parts []string
	if rel != "" && rel != "." {
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			if part == "" || part == "." {
				continue
			}
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 {
		return -1, "", fmt.Errorf("refusing to use root directory %q as r3trans base directory", dir)
	}

	dirFD, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, "", err
	}
	closeDirFD := true
	defer func() {
		if closeDirFD && dirFD >= 0 {
			_ = unix.Close(dirFD)
		}
	}()

	currentPath := "/"
	if err := validateAncestorDirFD(dirFD, currentPath, euid); err != nil {
		return -1, "", err
	}

	for i, part := range parts {
		nextFD, err := unix.Openat(dirFD, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) {
			if mkErr := unix.Mkdirat(dirFD, part, uint32(mode)); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
				return -1, "", mkErr
			}
			nextFD, err = unix.Openat(dirFD, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		}
		if err != nil {
			return -1, "", err
		}
		_ = unix.Close(dirFD)
		dirFD = nextFD
		currentPath = filepath.Join(currentPath, part)
		if i < len(parts)-1 {
			if err := validateAncestorDirFD(dirFD, currentPath, euid); err != nil {
				return -1, "", err
			}
		}
	}

	var st unix.Stat_t
	if err := unix.Fstat(dirFD, &st); err != nil {
		return -1, "", err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return -1, "", fmt.Errorf("base directory %q is not a directory", cleanDir)
	}
	if st.Uid != euid {
		return -1, "", fmt.Errorf("base directory %q is owned by uid %d, want %d", cleanDir, st.Uid, euid)
	}
	if euid == 0 {
		if err := unix.Fchown(dirFD, 0, 0); err != nil {
			return -1, "", err
		}
	}
	if err := unix.Fchmod(dirFD, uint32(mode)); err != nil {
		return -1, "", err
	}
	closeDirFD = false
	return dirFD, cleanDir, nil
}

func normalizeBaseDirForOS(cleanDir, goos string) string {
	if goos != "darwin" {
		return cleanDir
	}
	for _, prefix := range []string{"/var", "/tmp"} {
		if cleanDir == prefix || strings.HasPrefix(cleanDir, prefix+"/") {
			return "/private" + cleanDir
		}
	}
	return cleanDir
}

// resolveUserIDs resolves username to numeric (uid, gid) via user.Lookup,
// falling back to `getent passwd -- <username>` so LDAP/SSSD/NSS accounts
// resolve under nocgo builds.
func resolveUserIDs(ctx context.Context, username string, lookupUser func(string) (*user.User, error), execFn commandlineexecutor.Execute) (int, int, error) {
	if username == "" {
		return 0, 0, errors.New("username must not be empty")
	}
	if lookupUser == nil {
		lookupUser = user.Lookup
	}
	u, lookupErr := lookupUser(username)
	if lookupErr == nil && u != nil {
		uid, uidErr := strconv.Atoi(u.Uid)
		gid, gidErr := strconv.Atoi(u.Gid)
		if uidErr == nil && gidErr == nil && uid >= 0 && gid >= 0 {
			return uid, gid, nil
		}
		lookupErr = fmt.Errorf("parsing uid/gid (%q/%q): uidErr=%v, gidErr=%v", u.Uid, u.Gid, uidErr, gidErr)
	}

	log.CtxLogger(ctx).Warnw("user.Lookup failed, falling back to getent passwd", "username", username, "error", lookupErr)
	if execFn == nil {
		execFn = commandlineexecutor.ExecuteCommand
	}
	res := execFn(ctx, commandlineexecutor.Params{
		Executable: "getent",
		Args:       []string{"passwd", "--", username},
		Timeout:    userLookupTimeoutSec,
	})
	if res.Error != nil {
		return 0, 0, fmt.Errorf("looking up user %q: lookupUser err: %v, getent err: %v, stderr: %q", username, lookupErr, res.Error, strings.TrimSpace(res.StdErr))
	}
	for _, line := range strings.Split(res.StdOut, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) >= 4 && fields[0] == username {
			uid, uidErr := strconv.Atoi(fields[2])
			gid, gidErr := strconv.Atoi(fields[3])
			if uidErr == nil && gidErr == nil && uid >= 0 && gid >= 0 {
				return uid, gid, nil
			}
		}
	}
	return 0, 0, fmt.Errorf("looking up user %q: lookupUser err: %v, unexpected getent output: %q", username, lookupErr, strings.TrimSpace(res.StdOut))
}
