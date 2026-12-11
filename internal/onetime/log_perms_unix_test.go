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
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"go.uber.org/zap/zapcore"
	ipb "github.com/GoogleCloudPlatform/sapagent/protos/instanceinfo"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"
)

func TestSetupOneTimeLogging_RejectsSymlinkFIFOAndSetsMode0640(t *testing.T) {
	t.Cleanup(log.SetupLoggingForTest)
	tmpDir := t.TempDir()

	// Regular file gets 0640 permissions.
	regularLog := filepath.Join(tmpDir, "regular.log")
	lp := log.Parameters{
		LogToCloud:  false,
		OSType:      "linux",
		Level:       zapcore.InfoLevel,
		LogFileName: regularLog,
	}
	SetupOneTimeLogging(lp, "status", zapcore.InfoLevel)
	fi, err := os.Stat(regularLog)
	if err != nil {
		t.Fatalf("os.Stat(%q) failed: %v", regularLog, err)
	}
	if got := fi.Mode().Perm(); got != 0640 {
		t.Errorf("os.Stat(%q).Mode().Perm() = %04o, want 0640", regularLog, got)
	}

	// Both absolute and relative file symlinks must not be written to or have
	// their permissions changed, and rejecting them must not fall back to
	// lumberjack's /tmp/<binary>-lumberjack.log.
	targetFile := filepath.Join(tmpDir, "target")
	if err := os.WriteFile(targetFile, []byte("original"), 0600); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", targetFile, err)
	}
	absSymlinkLog := filepath.Join(tmpDir, "abs-status.log")
	if err := os.Symlink(targetFile, absSymlinkLog); err != nil {
		t.Fatalf("os.Symlink(%q, %q) failed: %v", targetFile, absSymlinkLog, err)
	}
	relSymlinkLog := filepath.Join(tmpDir, "rel-status.log")
	if err := os.Symlink("target", relSymlinkLog); err != nil {
		t.Fatalf("os.Symlink(%q, %q) failed: %v", "target", relSymlinkLog, err)
	}
	lumberjackFallback := filepath.Join(os.TempDir(), filepath.Base(os.Args[0])+"-lumberjack.log")
	_ = os.Remove(lumberjackFallback)

	for _, symlinkLog := range []string{absSymlinkLog, relSymlinkLog} {
		gotParams := SetupOneTimeLogging(log.Parameters{
			LogToCloud:  false,
			OSType:      "linux",
			Level:       zapcore.InfoLevel,
			LogFileName: symlinkLog,
		}, "status", zapcore.InfoLevel)
		if gotParams.LogFileName != "" || log.GetLogFile() != "" {
			t.Errorf("SetupOneTimeLogging(%q) = (%q, %q), want empty console fallback", symlinkLog, gotParams.LogFileName, log.GetLogFile())
		}
		log.Logger.Info("symlink rejection console fallback test")
	}
	if _, err := os.Stat(lumberjackFallback); !os.IsNotExist(err) {
		t.Errorf("lumberjack fallback log %q was created on symlink rejection, want console fallback", lumberjackFallback)
	}
	targetInfo, err := os.Stat(targetFile)
	if err != nil {
		t.Fatalf("os.Stat(%q) failed: %v", targetFile, err)
	}
	if got := targetInfo.Mode().Perm(); got != 0600 {
		t.Errorf("os.Stat(%q).Mode().Perm() = %04o, want 0600", targetFile, got)
	}

	// Pre-created FIFO at file or directory component must be rejected without blocking.
	fifoLog := filepath.Join(tmpDir, "fifo.log")
	if err := syscall.Mkfifo(fifoLog, 0600); err != nil {
		t.Fatalf("syscall.Mkfifo(%q) failed: %v", fifoLog, err)
	}
	gotParams := SetupOneTimeLogging(log.Parameters{
		LogToCloud:  false,
		OSType:      "linux",
		Level:       zapcore.InfoLevel,
		LogFileName: fifoLog,
	}, "status", zapcore.InfoLevel)
	if gotParams.LogFileName != "" || log.GetLogFile() != "" {
		t.Errorf("SetupOneTimeLogging(%q) for FIFO = (%q, %q), want empty console fallback", fifoLog, gotParams.LogFileName, log.GetLogFile())
	}

	// onetime.Init must not block when -log-path points to a FIFO.
	initLP, _, _, initOK := Init(context.Background(), InitOptions{
		Name:     "status",
		LogLevel: "info",
		LogPath:  fifoLog,
	}, "ignored", log.Parameters{OSType: "linux"}, &ipb.CloudProperties{})
	if !initOK || initLP.LogFileName != "" {
		t.Errorf("Init(FIFO %q) = (LogFileName=%q, ok=%v), want (empty, true)", fifoLog, initLP.LogFileName, initOK)
	}

	fifoDir := filepath.Join(tmpDir, "fifo-dir")
	if err := syscall.Mkfifo(fifoDir, 0600); err != nil {
		t.Fatalf("syscall.Mkfifo(%q) failed: %v", fifoDir, err)
	}
	if err := ensureOwnedDir(fifoDir, 0700); err == nil {
		t.Errorf("ensureOwnedDir(%q) = nil, want error for FIFO", fifoDir)
	}
	if err := ensureOwnedDir(filepath.Join(fifoDir, "nested"), 0700); err == nil {
		t.Errorf("ensureOwnedDir(%q) = nil, want error for FIFO ancestor", filepath.Join(fifoDir, "nested"))
	}

	// Both absolute and relative symlinked parent and ancestor directories must be rejected.
	realDir := filepath.Join(tmpDir, "realdir")
	if err := os.MkdirAll(realDir, 0755); err != nil {
		t.Fatalf("os.MkdirAll(%q) failed: %v", realDir, err)
	}
	if err := os.Chmod(realDir, 0755); err != nil {
		t.Fatalf("os.Chmod(%q, 0755) failed: %v", realDir, err)
	}
	absSymlinkDir := filepath.Join(tmpDir, "abs-symlinkdir")
	if err := os.Symlink(realDir, absSymlinkDir); err != nil {
		t.Fatalf("os.Symlink(%q, %q) failed: %v", realDir, absSymlinkDir, err)
	}
	relSymlinkDir := filepath.Join(tmpDir, "rel-symlinkdir")
	if err := os.Symlink("realdir", relSymlinkDir); err != nil {
		t.Fatalf("os.Symlink(%q, %q) failed: %v", "realdir", relSymlinkDir, err)
	}
	for _, symlinkDir := range []string{absSymlinkDir, relSymlinkDir} {
		gotParams = SetupOneTimeLogging(log.Parameters{
			LogToCloud:  false,
			OSType:      "linux",
			Level:       zapcore.InfoLevel,
			LogFileName: filepath.Join(symlinkDir, "status.log"),
		}, "status", zapcore.InfoLevel)
		if gotParams.LogFileName != "" {
			t.Errorf("SetupOneTimeLogging(%q) LogFileName = %q, want empty", filepath.Join(symlinkDir, "status.log"), gotParams.LogFileName)
		}
		if err := ensureOwnedDir(symlinkDir, 0700); err == nil {
			t.Errorf("ensureOwnedDir(%q) = nil, want error", symlinkDir)
		}
		if err := ensureOwnedDir(symlinkDir+"/", 0700); err == nil {
			t.Errorf("ensureOwnedDir(%q) = nil, want error", symlinkDir+"/")
		}
		if err := ensureOwnedDir(filepath.Join(symlinkDir, "nested"), 0700); err == nil {
			t.Errorf("ensureOwnedDir(%q) = nil, want error", filepath.Join(symlinkDir, "nested"))
		}
	}
	if _, err := os.Stat(filepath.Join(realDir, "nested")); !os.IsNotExist(err) {
		t.Errorf("ensureOwnedDir() created directory through symlinked ancestor")
	}
	realInfo, err := os.Stat(realDir)
	if err != nil {
		t.Fatalf("os.Stat(%q) failed: %v", realDir, err)
	}
	if got := realInfo.Mode().Perm(); got == 0700 {
		t.Errorf("os.Stat(%q).Mode().Perm() = %04o, want unchanged (not 0700)", realDir, got)
	}
}

func TestEnsureOwnedDir_AncestorPermissionsAndOwnership(t *testing.T) {
	for _, badDir := range []string{"", ".", "..", "../escape", "relative/dir", "/", "///."} {
		if err := ensureOwnedDir(badDir, 0700); err == nil {
			t.Errorf("ensureOwnedDir(%q) = nil, want error", badDir)
		}
	}

	tmpDir := t.TempDir()

	// World-writable non-sticky ancestor must be rejected.
	worldAnc := filepath.Join(tmpDir, "world-anc")
	if err := os.Mkdir(worldAnc, 0700); err != nil {
		t.Fatalf("os.Mkdir(%q) failed: %v", worldAnc, err)
	}
	if err := os.Chmod(worldAnc, 0777); err != nil {
		t.Fatalf("os.Chmod(%q, 0777) failed: %v", worldAnc, err)
	}
	leafDir := filepath.Join(worldAnc, "google-cloud-sap-agent")
	if err := ensureOwnedDir(leafDir, 0700); err == nil {
		t.Errorf("ensureOwnedDir(%q) with world-writable non-sticky ancestor succeeded, want error", leafDir)
	}

	// Sticky world-writable ancestor (like /tmp) allows creating an owned 0700 leaf dir.
	if err := os.Chmod(worldAnc, os.ModeSticky|0777); err != nil {
		t.Fatalf("os.Chmod(%q, sticky|0777) failed: %v", worldAnc, err)
	}
	if err := ensureOwnedDir(leafDir, 0700); err != nil {
		t.Fatalf("ensureOwnedDir(%q) under sticky ancestor failed: %v", leafDir, err)
	}
	fi, err := os.Stat(leafDir)
	if err != nil {
		t.Fatalf("os.Stat(%q) failed: %v", leafDir, err)
	}
	if got := fi.Mode().Perm(); got != 0700 {
		t.Errorf("os.Stat(%q).Mode().Perm() = %04o, want 0700", leafDir, got)
	}

	// Ancestor or leaf directory owned by another UID must be rejected.
	origGeteuid := dirGeteuid
	t.Cleanup(func() { dirGeteuid = origGeteuid })
	fakeUID := os.Geteuid() + 1
	if os.Geteuid() != 0 {
		fakeUID = 0
	}
	dirGeteuid = func() int { return fakeUID }
	if err := ensureOwnedDir(leafDir, 0700); err == nil {
		t.Errorf("ensureOwnedDir(%q) with mismatched UID succeeded, want error", leafDir)
	}
}
