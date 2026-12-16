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
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/testing/protocmp"
	"github.com/GoogleCloudPlatform/sapagent/internal/utils/filesystem"
	sappb "github.com/GoogleCloudPlatform/sapagent/protos/sapapp"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/commandlineexecutor"
)

func TestDiscoverNetweaverABAP_SecureWorkspace(t *testing.T) {
	baseDir := filepath.Join(t.TempDir(), "r3trans-base")
	var (
		callCount   int
		seenWorkDir string
		seenOutDir  string
		seenCtlPath string
		seenDatPath string
		seenOutPath string
	)

	d := &SapDiscovery{
		FileSystem:     filesystem.Helper{},
		r3transBaseDir: baseDir,
		Execute: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
			callCount++
			if params.Executable != "sudo" {
				t.Errorf("R3trans call #%d executable = %q, want %q", callCount, params.Executable, "sudo")
			}
			switch callCount {
			case 1:
				// R3trans -d -w <outDir>/tmp.log
				tmpLogPath := params.Args[len(params.Args)-1]
				seenOutDir = filepath.Dir(tmpLogPath)
				seenWorkDir = filepath.Dir(seenOutDir)
				if strings.HasPrefix(seenWorkDir, "/tmp/r3trans") {
					t.Errorf("R3trans call #1 workDir = %q, must not use fixed /tmp/r3trans", seenWorkDir)
				}
				if filepath.Dir(seenWorkDir) != baseDir {
					t.Errorf("R3trans call #1 workDir parent = %q, want %q", filepath.Dir(seenWorkDir), baseDir)
				}
				if !strings.HasPrefix(filepath.Base(seenWorkDir), "r3trans-") {
					t.Errorf("R3trans call #1 workDir base = %q, want prefix %q", filepath.Base(seenWorkDir), "r3trans-")
				}

				for _, check := range []struct {
					name string
					path string
					want os.FileMode
				}{
					{name: "baseDir", path: baseDir, want: r3transBaseDirMode},
					{name: "workDir", path: seenWorkDir, want: r3transWorkDirMode},
					{name: "outDir", path: seenOutDir, want: r3transOutDirMode},
				} {
					fi, err := os.Lstat(check.path)
					if err != nil {
						t.Errorf("os.Lstat(%s=%q) failed: %v", check.name, check.path, err)
						continue
					}
					if got := fi.Mode().Perm(); got != check.want {
						t.Errorf("%s (%q) perm = %04o, want %04o", check.name, check.path, got, check.want)
					}
				}
			case 2:
				// R3trans -w <outDir>/output.txt <workDir>/export_products.ctl
				seenOutPath = params.Args[len(params.Args)-2]
				seenCtlPath = params.Args[len(params.Args)-1]
				if filepath.Dir(seenCtlPath) != seenWorkDir {
					t.Errorf("R3trans call #2 controlFilePath = %q, want under %q", seenCtlPath, seenWorkDir)
				}
				fi, err := os.Lstat(seenCtlPath)
				if err != nil {
					t.Errorf("os.Lstat(controlFile=%q) failed: %v", seenCtlPath, err)
				} else if got := fi.Mode().Perm(); got != r3transControlFileMode {
					t.Errorf("controlFile (%q) perm = %04o, want %04o", seenCtlPath, got, r3transControlFileMode)
				}
				ctlBytes, err := os.ReadFile(seenCtlPath)
				if err != nil {
					t.Errorf("os.ReadFile(controlFile=%q) failed: %v", seenCtlPath, err)
				} else {
					wantLine := fmt.Sprintf("file='%s'", filepath.Join(seenOutDir, r3transDataFile))
					if !strings.Contains(string(ctlBytes), wantLine) {
						t.Errorf("controlFile contents = %q, want substring %q", string(ctlBytes), wantLine)
					}
					if strings.Contains(string(ctlBytes), "/tmp/r3trans") {
						t.Errorf("controlFile contents = %q, must not reference /tmp/r3trans", string(ctlBytes))
					}
				}
			case 3:
				// R3trans -w <outDir>/output.txt -v -l <outDir>/export_products.dat
				seenDatPath = params.Args[len(params.Args)-1]
				if seenDatPath != filepath.Join(seenOutDir, r3transDataFile) {
					t.Errorf("R3trans call #3 dataFilePath = %q, want %q", seenDatPath, filepath.Join(seenOutDir, r3transDataFile))
				}
				if err := os.WriteFile(seenOutPath, []byte(r3transDataExample), 0600); err != nil {
					t.Errorf("os.WriteFile(outputPath=%q) failed: %v", seenOutPath, err)
				}
			default:
				t.Errorf("unexpected extra Execute call #%d: %+v", callCount, params)
			}
			return defaultR3transResult
		},
	}

	app := &sappb.SAPInstance{Sapsid: defaultSID, InstanceNumber: defaultInstanceNumber}
	gotABAP, gotProps, err := d.discoverNetweaverABAP(t.Context(), app)
	if err != nil {
		t.Fatalf("discoverNetweaverABAP(%v) returned unexpected error: %v", app, err)
	}
	if !gotABAP {
		t.Errorf("discoverNetweaverABAP(%v) isABAP = false, want true", app)
	}
	if diff := cmp.Diff(exampleWorkloadProperties, gotProps, protocmp.Transform()); diff != "" {
		t.Errorf("discoverNetweaverABAP(%v) diff (-want +got):\n%s", app, diff)
	}
	if callCount != 3 {
		t.Errorf("discoverNetweaverABAP(%v) R3trans calls = %d, want 3", app, callCount)
	}

	// Verify per-run working directory was cleaned up while baseDir remains intact.
	if _, err := os.Lstat(seenWorkDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("post-discovery os.Lstat(workDir=%q) err = %v, want os.ErrNotExist", seenWorkDir, err)
	}
	baseFI, err := os.Lstat(baseDir)
	if err != nil {
		t.Fatalf("post-discovery os.Lstat(baseDir=%q) failed: %v", baseDir, err)
	}
	if got := baseFI.Mode().Perm(); got != r3transBaseDirMode {
		t.Errorf("post-discovery baseDir perm = %04o, want %04o", got, r3transBaseDirMode)
	}
}

func TestDiscoverNetweaverABAP_CleanupOnError(t *testing.T) {
	baseDir := filepath.Join(t.TempDir(), "r3trans-base")
	var seenWorkDir string

	d := &SapDiscovery{
		FileSystem:     filesystem.Helper{},
		r3transBaseDir: baseDir,
		Execute: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
			tmpLogPath := params.Args[len(params.Args)-1]
			seenWorkDir = filepath.Dir(filepath.Dir(tmpLogPath))
			return commandlineexecutor.Result{Error: errors.New("r3trans failed")}
		},
	}

	app := &sappb.SAPInstance{Sapsid: defaultSID, InstanceNumber: defaultInstanceNumber}
	if _, _, err := d.discoverNetweaverABAP(t.Context(), app); err == nil {
		t.Fatalf("discoverNetweaverABAP(%v) = nil, want error", app)
	}
	if seenWorkDir == "" {
		t.Fatalf("discoverNetweaverABAP(%v) did not invoke Execute", app)
	}
	if _, err := os.Lstat(seenWorkDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("post-error os.Lstat(workDir=%q) err = %v, want os.ErrNotExist", seenWorkDir, err)
	}
}

func TestDiscoverNetweaverABAP_RejectsSymlinkOutput(t *testing.T) {
	baseDir := filepath.Join(t.TempDir(), "r3trans-base")
	targetFile := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(targetFile, []byte(r3transDataExample), 0600); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", targetFile, err)
	}

	callCount := 0
	d := &SapDiscovery{
		FileSystem:     filesystem.Helper{},
		r3transBaseDir: baseDir,
		Execute: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
			callCount++
			if callCount == 3 {
				outPath := params.Args[len(params.Args)-4]
				if err := os.Symlink(targetFile, outPath); err != nil {
					t.Errorf("os.Symlink(%q, %q) failed: %v", targetFile, outPath, err)
				}
			}
			return defaultR3transResult
		},
	}

	app := &sappb.SAPInstance{Sapsid: defaultSID, InstanceNumber: defaultInstanceNumber}
	if _, _, err := d.discoverNetweaverABAP(t.Context(), app); err == nil {
		t.Errorf("discoverNetweaverABAP(%v) with symlink output.txt succeeded, want error", app)
	}
	if callCount != 3 {
		t.Errorf("discoverNetweaverABAP(%v) R3trans calls = %d, want 3", app, callCount)
	}
}

func TestDiscoverNetweaverABAP_RejectsFIFOOutput(t *testing.T) {
	baseDir := filepath.Join(t.TempDir(), "r3trans-base")

	callCount := 0
	d := &SapDiscovery{
		FileSystem:     filesystem.Helper{},
		r3transBaseDir: baseDir,
		Execute: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
			callCount++
			if callCount == 3 {
				outPath := params.Args[len(params.Args)-4]
				if err := unix.Mkfifo(outPath, 0600); err != nil {
					t.Errorf("unix.Mkfifo(%q) failed: %v", outPath, err)
				}
			}
			return defaultR3transResult
		},
	}

	app := &sappb.SAPInstance{Sapsid: defaultSID, InstanceNumber: defaultInstanceNumber}
	if _, _, err := d.discoverNetweaverABAP(t.Context(), app); err == nil {
		t.Errorf("discoverNetweaverABAP(%v) with FIFO output.txt succeeded, want error", app)
	}
	if callCount != 3 {
		t.Errorf("discoverNetweaverABAP(%v) R3trans calls = %d, want 3", app, callCount)
	}
}

func TestNewRealR3transWorkspace_RejectsUnsafeBaseDir(t *testing.T) {
	rootTmp := t.TempDir()

	realDir := filepath.Join(rootTmp, "real-dir")
	if err := os.Mkdir(realDir, 0700); err != nil {
		t.Fatalf("os.Mkdir(%q) failed: %v", realDir, err)
	}
	symlinkBase := filepath.Join(rootTmp, "symlink-base")
	if err := os.Symlink(realDir, symlinkBase); err != nil {
		t.Fatalf("os.Symlink(%q, %q) failed: %v", realDir, symlinkBase, err)
	}

	worldWritableAncestor := filepath.Join(rootTmp, "world-writable")
	if err := os.Mkdir(worldWritableAncestor, 0777); err != nil {
		t.Fatalf("os.Mkdir(%q) failed: %v", worldWritableAncestor, err)
	}
	if err := os.Chmod(worldWritableAncestor, 0777); err != nil {
		t.Fatalf("os.Chmod(%q, 0777) failed: %v", worldWritableAncestor, err)
	}

	regularFile := filepath.Join(rootTmp, "not-a-dir")
	if err := os.WriteFile(regularFile, []byte("x"), 0600); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", regularFile, err)
	}

	tests := []struct {
		name    string
		baseDir string
	}{
		{name: "symlink_leaf", baseDir: symlinkBase},
		{name: "symlink_ancestor", baseDir: filepath.Join(symlinkBase, "nested")},
		{name: "world_writable_ancestor_without_sticky_bit", baseDir: filepath.Join(worldWritableAncestor, "nested")},
		{name: "regular_file_leaf", baseDir: regularFile},
		{name: "relative_path", baseDir: "relative/r3trans"},
		{name: "parent_traversal", baseDir: filepath.Join(rootTmp, "real-dir") + "/../other"},
		{name: "root_directory", baseDir: "/"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ws, err := newRealR3transWorkspace(t.Context(), tc.baseDir, "abcadm", nil)
			if err == nil {
				_ = ws.Cleanup()
				t.Errorf("newRealR3transWorkspace(%q) succeeded, want error", tc.baseDir)
			}
		})
	}
}

func TestNewRealR3transWorkspace_ReportsOffendingAncestorPath(t *testing.T) {
	rootTmp := t.TempDir()
	worldWritableAncestor := filepath.Join(rootTmp, "world-writable")
	if err := os.Mkdir(worldWritableAncestor, 0777); err != nil {
		t.Fatalf("os.Mkdir(%q) failed: %v", worldWritableAncestor, err)
	}
	if err := os.Chmod(worldWritableAncestor, 0777); err != nil {
		t.Fatalf("os.Chmod(%q, 0777) failed: %v", worldWritableAncestor, err)
	}

	nestedLeaf := filepath.Join(worldWritableAncestor, "nested")
	ws, err := newRealR3transWorkspace(t.Context(), nestedLeaf, "abcadm", nil)
	if err == nil {
		_ = ws.Cleanup()
		t.Fatalf("newRealR3transWorkspace(%q) succeeded, want error", nestedLeaf)
	}
	wantAncestor := fmt.Sprintf("ancestor directory %q", worldWritableAncestor)
	if !strings.Contains(err.Error(), wantAncestor) {
		t.Errorf("newRealR3transWorkspace(%q) err = %q, want substring %q", nestedLeaf, err.Error(), wantAncestor)
	}
}

func TestUnixR3transWorkspace_WriteControlFileRejectsSymlinkAndOverwrite(t *testing.T) {
	baseDir := filepath.Join(t.TempDir(), "r3trans-base")
	ws, err := newRealR3transWorkspace(t.Context(), baseDir, "abcadm", nil)
	if err != nil {
		t.Fatalf("newRealR3transWorkspace(%q) failed: %v", baseDir, err)
	}
	defer ws.Cleanup()

	// Plant a symlink at export_products.ctl pointing to a victim file.
	victimPath := filepath.Join(t.TempDir(), "victim.txt")
	wantVictim := "do-not-overwrite"
	if err := os.WriteFile(victimPath, []byte(wantVictim), 0600); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", victimPath, err)
	}
	if err := os.Symlink(victimPath, ws.ControlFilePath()); err != nil {
		t.Fatalf("os.Symlink(%q, %q) failed: %v", victimPath, ws.ControlFilePath(), err)
	}

	if err := ws.WriteControlFile("EXPORT\n"); err == nil {
		t.Errorf("WriteControlFile() with pre-existing symlink succeeded, want error")
	}
	gotVictim, err := os.ReadFile(victimPath)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) failed: %v", victimPath, err)
	}
	if string(gotVictim) != wantVictim {
		t.Errorf("victim file contents = %q, want %q", string(gotVictim), wantVictim)
	}

	// Remove symlink, write once (succeeds), and confirm second write fails (O_EXCL).
	if err := os.Remove(ws.ControlFilePath()); err != nil {
		t.Fatalf("os.Remove(%q) failed: %v", ws.ControlFilePath(), err)
	}
	if err := ws.WriteControlFile("EXPORT\n"); err != nil {
		t.Fatalf("initial WriteControlFile() failed: %v", err)
	}
	if err := ws.WriteControlFile("OVERWRITE\n"); err == nil {
		t.Errorf("second WriteControlFile() succeeded, want O_EXCL error")
	}
}

func TestResolveUserIDs(t *testing.T) {
	tests := []struct {
		name       string
		username   string
		lookupUser func(string) (*user.User, error)
		execFn     commandlineexecutor.Execute
		wantUID    int
		wantGID    int
		wantErr    bool
	}{
		{
			name:     "local_user_lookup_succeeds",
			username: "abcadm",
			lookupUser: func(name string) (*user.User, error) {
				return &user.User{Username: name, Uid: "1001", Gid: "79"}, nil
			},
			execFn: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				t.Errorf("unexpected getent fallback call: %+v", params)
				return commandlineexecutor.Result{Error: errors.New("should not run")}
			},
			wantUID: 1001,
			wantGID: 79,
		},
		{
			name:     "getent_fallback_succeeds",
			username: "abcadm",
			lookupUser: func(string) (*user.User, error) {
				return nil, user.UnknownUserError("abcadm")
			},
			execFn: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				wantArgs := []string{"passwd", "--", "abcadm"}
				if params.Executable != "getent" || !cmp.Equal(params.Args, wantArgs) {
					t.Errorf("getent params = (%q, %v), want (%q, %v)", params.Executable, params.Args, "getent", wantArgs)
				}
				return commandlineexecutor.Result{
					StdOut: "abcadm:x:2002:79:SAP System Administrator:/home/abcadm:/bin/csh\n",
				}
			},
			wantUID: 2002,
			wantGID: 79,
		},
		{
			name:     "both_lookups_fail",
			username: "missingadm",
			lookupUser: func(string) (*user.User, error) {
				return nil, user.UnknownUserError("missingadm")
			},
			execFn: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{Error: errors.New("exit status 2")}
			},
			wantErr: true,
		},
		{
			name:     "malformed_getent_output",
			username: "abcadm",
			lookupUser: func(string) (*user.User, error) {
				return nil, user.UnknownUserError("abcadm")
			},
			execFn: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{StdOut: "abcadm:x:notanint:79\n"}
			},
			wantErr: true,
		},
		{
			name:     "negative_uid_rejected",
			username: "abcadm",
			lookupUser: func(string) (*user.User, error) {
				return &user.User{Username: "abcadm", Uid: "-1", Gid: "79"}, nil
			},
			execFn: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{StdOut: "abcadm:x:-1:79:SAP:/home/abcadm:/bin/csh\n"}
			},
			wantErr: true,
		},
		{
			name:     "empty_username",
			username: "",
			wantErr:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotUID, gotGID, err := resolveUserIDs(t.Context(), tc.username, tc.lookupUser, tc.execFn)
			if (err != nil) != tc.wantErr {
				t.Fatalf("resolveUserIDs(%q) err = %v, wantErr = %v", tc.username, err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if gotUID != tc.wantUID || gotGID != tc.wantGID {
				t.Errorf("resolveUserIDs(%q) = (%d, %d), want (%d, %d)", tc.username, gotUID, gotGID, tc.wantUID, tc.wantGID)
			}
		})
	}
}

func TestNewRealR3transWorkspace_RootUserLookupFailure(t *testing.T) {
	baseDir := filepath.Join(t.TempDir(), "r3trans-base")
	ws, err := newUnixR3transWorkspace(
		t.Context(),
		baseDir,
		"missingadm",
		func(string) (*user.User, error) { return nil, user.UnknownUserError("missingadm") },
		func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
			return commandlineexecutor.Result{Error: errors.New("not found")}
		},
		func() int { return 0 },
	)
	if err == nil {
		_ = ws.Cleanup()
		t.Fatalf("newUnixR3transWorkspace() as root with unresolvable user succeeded, want error")
	}
}

func TestUnixR3transWorkspace_CleanupClosesFD(t *testing.T) {
	baseDir := filepath.Join(t.TempDir(), "r3trans-base")
	ws, err := newRealR3transWorkspace(t.Context(), baseDir, "abcadm", nil)
	if err != nil {
		t.Fatalf("newRealR3transWorkspace(%q) failed: %v", baseDir, err)
	}
	unixWS, ok := ws.(*unixR3transWorkspace)
	if !ok {
		t.Fatalf("newRealR3transWorkspace(%q) returned %T, want *unixR3transWorkspace", baseDir, ws)
	}
	origFD := unixWS.dirFD
	if origFD < 0 {
		t.Fatalf("unixWS.dirFD = %d, want >= 0 before Cleanup", origFD)
	}

	if err := unixWS.Cleanup(); err != nil {
		t.Fatalf("first Cleanup() failed: %v", err)
	}
	if unixWS.dirFD != -1 {
		t.Errorf("post-Cleanup unixWS.dirFD = %d, want -1", unixWS.dirFD)
	}
	var st unix.Stat_t
	if err := unix.Fstat(origFD, &st); !errors.Is(err, unix.EBADF) {
		t.Errorf("unix.Fstat(origFD=%d) after Cleanup() err = %v, want unix.EBADF", origFD, err)
	}
	if _, err := os.Lstat(unixWS.workDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("os.Lstat(workDir=%q) after Cleanup() err = %v, want os.ErrNotExist", unixWS.workDir, err)
	}

	// Second Cleanup call should remain a safe no-op with dirFD == -1.
	if err := unixWS.Cleanup(); err != nil {
		t.Errorf("second Cleanup() failed: %v", err)
	}
	if unixWS.dirFD != -1 {
		t.Errorf("post-second-Cleanup unixWS.dirFD = %d, want -1", unixWS.dirFD)
	}
}

func TestNewRealR3transWorkspace_RejectsDisallowedPathChars(t *testing.T) {
	baseDir := filepath.Join(t.TempDir(), "bad'base")
	ws, err := newRealR3transWorkspace(t.Context(), baseDir, "abcadm", nil)
	if err == nil {
		_ = ws.Cleanup()
		t.Fatalf("newRealR3transWorkspace(%q) succeeded, want error", baseDir)
	}
	if _, err := os.Lstat(baseDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("os.Lstat(%q) err = %v, want os.ErrNotExist (invalid baseDir must not be created)", baseDir, err)
	}
}

func TestNormalizeBaseDirForOS(t *testing.T) {
	tests := []struct {
		name     string
		cleanDir string
		goos     string
		want     string
	}{
		{name: "linux_tmp_unchanged", cleanDir: "/tmp/r3trans", goos: "linux", want: "/tmp/r3trans"},
		{name: "linux_run_unchanged", cleanDir: "/run/google-cloud-sap-agent", goos: "linux", want: "/run/google-cloud-sap-agent"},
		{name: "darwin_tmp_exact", cleanDir: "/tmp", goos: "darwin", want: "/private/tmp"},
		{name: "darwin_tmp_nested", cleanDir: "/tmp/r3trans", goos: "darwin", want: "/private/tmp/r3trans"},
		{name: "darwin_var_nested", cleanDir: "/var/folders/test", goos: "darwin", want: "/private/var/folders/test"},
		{name: "darwin_other_unchanged", cleanDir: "/run/google-cloud-sap-agent", goos: "darwin", want: "/run/google-cloud-sap-agent"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeBaseDirForOS(tc.cleanDir, tc.goos); got != tc.want {
				t.Errorf("normalizeBaseDirForOS(%q, %q) = %q, want %q", tc.cleanDir, tc.goos, got, tc.want)
			}
		})
	}
}
