/*
Copyright 2023 Google LLC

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
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"flag"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/testing/protocmp"
	"github.com/google/subcommands"
	"go.uber.org/zap/zapcore"
	iipb "github.com/GoogleCloudPlatform/sapagent/protos/instanceinfo"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"
)

func TestMain(t *testing.M) {
	log.SetupLoggingForTest()
	os.Exit(t.Run())
}

var (
	defaultCloudProperties = &iipb.CloudProperties{
		ProjectId:        "default-project",
		InstanceId:       "default-instance-id",
		InstanceName:     "default-instance",
		Zone:             "default-zone",
		NumericProjectId: "13102003",
	}
)

func createTestDirectory(t *testing.T, dir string) string {
	t.Helper()
	path := t.TempDir() + "/" + dir
	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatalf("Failed to create directory %s: %v", path, err)
	}
	return path
}

func createTestFile(t *testing.T) string {
	filePath := t.TempDir() + "/test.log"
	_, err := os.Create(filePath)
	if err != nil {
		t.Fatalf("os.Create(%v) failed: %v", filePath, err)
	}
	return filePath
}

func TestInit(t *testing.T) {
	tests := []struct {
		name             string
		opt              InitOptions
		args             []any
		wantCloudProps   *iipb.CloudProperties
		wantExitStatus   subcommands.ExitStatus
		wantInitComplete bool
	}{
		{
			name: "FailLogPathIsDirectory",
			opt: InitOptions{
				LogPath: createTestDirectory(t, "test"),
			},
			args:             []any{},
			wantCloudProps:   nil,
			wantExitStatus:   subcommands.ExitUsageError,
			wantInitComplete: false,
		},
		{
			name: "FailLogPathIsCurrentDirectory",
			opt: InitOptions{
				LogPath: ".",
			},
			args:             []any{},
			wantCloudProps:   nil,
			wantExitStatus:   subcommands.ExitUsageError,
			wantInitComplete: false,
		},
		{
			name: "FailCurrentDirectoryParentProvided",
			opt: InitOptions{
				LogPath: "..",
			},
			args:             []any{},
			wantCloudProps:   nil,
			wantExitStatus:   subcommands.ExitUsageError,
			wantInitComplete: false,
		},
		{
			name: "SuccessLogPathIsFilePath",
			opt: InitOptions{
				LogPath: createTestFile(t),
			},
			args: []any{
				"anything",
				log.Parameters{},
				defaultCloudProperties,
			},
			wantCloudProps:   defaultCloudProperties,
			wantExitStatus:   subcommands.ExitSuccess,
			wantInitComplete: true,
		},
		{
			name: "SuccessLogPathIsEmpty",
			opt: InitOptions{
				LogPath: "",
			},
			args: []any{
				"anything",
				log.Parameters{},
				defaultCloudProperties,
			},
			wantCloudProps:   defaultCloudProperties,
			wantExitStatus:   subcommands.ExitSuccess,
			wantInitComplete: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, gotCloudProps, gotExitStatus, gotInitComplete := Init(context.Background(), test.opt, test.args...)
			if diff := cmp.Diff(test.wantCloudProps, gotCloudProps, protocmp.Transform()); diff != "" {
				t.Errorf("Init() returned an unexpected diff (-want +got):\n%s", diff)
			}
			if gotExitStatus != test.wantExitStatus {
				t.Errorf("Init() returned an unexpected exit status, got: %v, want: %v", gotExitStatus, test.wantExitStatus)
			}
			if gotInitComplete != test.wantInitComplete {
				t.Errorf("Init() = %v, want: %v", gotInitComplete, test.wantInitComplete)
			}
		})
	}
}

func TestSetupOneTimeLogging(t *testing.T) {
	t.Cleanup(log.SetupLoggingForTest)
	origGeteuid := geteuid
	origLookupUserID := lookupUserID
	origGetentPasswd := getentPasswd
	origEnsureOwnedDir := ensureOwnedDirFn
	origSetupLoggingNoFollow := setupLoggingNoFollowFn
	defer func() {
		geteuid = origGeteuid
		lookupUserID = origLookupUserID
		getentPasswd = origGetentPasswd
		ensureOwnedDirFn = origEnsureOwnedDir
		setupLoggingNoFollowFn = origSetupLoggingNoFollow
	}()

	fakeHome := t.TempDir()
	lookupUserID = func(uid string) (*user.User, error) {
		if uid == "1001" {
			return &user.User{Uid: uid, HomeDir: fakeHome}, nil
		}
		return nil, fmt.Errorf("unknown uid %s", uid)
	}
	getentPasswd = func(_ context.Context, key string) (string, error) {
		return "", fmt.Errorf("unknown key %s", key)
	}

	tests := []struct {
		name             string
		euid             int
		os               string
		logFileOverride  string
		subCommandName   string
		stubRootPerms    bool
		wantDirMode      os.FileMode
		want             string
		wantCloudLogName string
	}{
		{
			name:             "Windows",
			euid:             0,
			os:               "windows",
			subCommandName:   "logusage",
			want:             `C:\Program Files\Google\google-cloud-sap-agent\logs\logusage.log`,
			wantCloudLogName: "google-cloud-sap-agent-logusage",
		},
		{
			name:             "LinuxRoot",
			euid:             0,
			os:               "linux",
			subCommandName:   "snapshot",
			stubRootPerms:    true,
			wantDirMode:      0750,
			want:             `/var/log/google-cloud-sap-agent/snapshot.log`,
			wantCloudLogName: "google-cloud-sap-agent-snapshot",
		},
		{
			name:             "LinuxNonRootUsesHomeStateDir",
			euid:             1001,
			os:               "linux",
			subCommandName:   "backint",
			wantDirMode:      0700,
			want:             strings.TrimRight(fakeHome, "/") + "/.local/state/google-cloud-sap-agent/backint.log",
			wantCloudLogName: "google-cloud-sap-agent-backint",
		},
		{
			name:             "LinuxNonRootUnknownUIDFallsBackToConsole",
			euid:             2002,
			os:               "linux",
			subCommandName:   "backint",
			want:             "",
			wantCloudLogName: "google-cloud-sap-agent-backint",
		},
		{
			name:             "LinuxWithLogFileOverride",
			euid:             0,
			os:               "linux",
			subCommandName:   "snapshot",
			logFileOverride:  filepath.Join(t.TempDir(), "snapshot.log"),
			wantCloudLogName: "google-cloud-sap-agent-snapshot",
		},
		{
			name:             "WindowsWithLogFileOverride",
			euid:             0,
			os:               "windows",
			subCommandName:   "logusage",
			logFileOverride:  "/tmp/logusage.log",
			want:             "/tmp/logusage.log",
			wantCloudLogName: "google-cloud-sap-agent-logusage",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			geteuid = func() int { return test.euid }
			var gotDirMode os.FileMode
			if test.stubRootPerms {
				ensureOwnedDirFn = func(dir string, mode os.FileMode) error {
					gotDirMode = mode
					return nil
				}
				setupLoggingNoFollowFn = func(p log.Parameters) log.Parameters {
					log.SetupLogging(p)
					return p
				}
			} else {
				ensureOwnedDirFn = func(dir string, mode os.FileMode) error {
					gotDirMode = mode
					return origEnsureOwnedDir(dir, mode)
				}
				setupLoggingNoFollowFn = origSetupLoggingNoFollow
			}
			want := test.want
			if want == "" && test.logFileOverride != "" {
				want = test.logFileOverride
			}
			lp := log.Parameters{
				LogToCloud:  false,
				OSType:      test.os,
				Level:       2,
				LogFileName: test.logFileOverride,
			}
			gotparams := SetupOneTimeLogging(lp, test.subCommandName, zapcore.ErrorLevel)
			if gotparams.CloudLogName != test.wantCloudLogName {
				t.Errorf("SetupOneTimeLogging(%s,%s) cloudlogname is incorrect, got: %s, want: %s", test.os, test.subCommandName, gotparams.CloudLogName, test.wantCloudLogName)
			}
			if test.wantDirMode != 0 && gotDirMode != test.wantDirMode {
				t.Errorf("SetupOneTimeLogging(%s,%s) dirMode = %04o, want %04o", test.os, test.subCommandName, gotDirMode, test.wantDirMode)
			}

			got := log.GetLogFile()
			if got != want {
				t.Errorf("SetupOneTimeLogging(%s,%s)=%s, want: %s", test.os, test.subCommandName, got, want)
			}
		})
	}
}

func TestHelpCommand(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.Usage = func() { log.Print("test usage message") }
	want := subcommands.ExitSuccess
	got := HelpCommand(fs)

	if got != want {
		t.Errorf("HelpCommand()=%v, want: %v", got, want)
	}
}

func TestLogFilesPath(t *testing.T) {
	origGeteuid := geteuid
	origLookupUserID := lookupUserID
	origGetentPasswd := getentPasswd
	defer func() {
		geteuid = origGeteuid
		lookupUserID = origLookupUserID
		getentPasswd = origGetentPasswd
	}()

	fakeHome := t.TempDir()
	lookupUserID = func(uid string) (*user.User, error) {
		return &user.User{Uid: uid, HomeDir: fakeHome}, nil
	}
	getentPasswd = func(_ context.Context, key string) (string, error) {
		return "", fmt.Errorf("unknown key %s", key)
	}

	// Verify DefaultOTELogDir is pure and does not create directories on disk.
	geteuid = func() int { return 1001 }
	gotDir := DefaultOTELogDir("linux")
	if _, err := os.Stat(gotDir); !os.IsNotExist(err) {
		t.Errorf("DefaultOTELogDir() created %q as a side effect, want pure path lookup", gotDir)
	}

	// Verify getent passwd fallback resolves NSS/LDAP accounts when os/user fails.
	lookupUserID = func(uid string) (*user.User, error) {
		return nil, fmt.Errorf("unknown uid %s", uid)
	}
	getentPasswd = func(_ context.Context, key string) (string, error) {
		if key == "1001" {
			return "qasadm:x:1001:1001:SAP System Administrator:/home/qasadm:/bin/csh\n", nil
		}
		return "", fmt.Errorf("unknown key %s", key)
	}
	if got := DefaultOTELogDir("linux"); got != "/home/qasadm/.local/state/google-cloud-sap-agent/" {
		t.Errorf("DefaultOTELogDir(getent fallback) = %q, want %q", got, "/home/qasadm/.local/state/google-cloud-sap-agent/")
	}
	getentPasswd = func(_ context.Context, key string) (string, error) {
		return "", fmt.Errorf("unknown key %s", key)
	}

	// Reject "/" and relative home directories cleanly.
	for _, badHome := range []string{"/", "///", "/a/..", "relative/home", "."} {
		lookupUserID = func(uid string) (*user.User, error) {
			return &user.User{Uid: uid, HomeDir: badHome}, nil
		}
		if got := DefaultOTELogDir("linux"); got != "" {
			t.Errorf("DefaultOTELogDir(HomeDir=%q) = %q, want empty", badHome, got)
		}
	}
	lookupUserID = func(uid string) (*user.User, error) {
		return &user.User{Uid: uid, HomeDir: fakeHome}, nil
	}

	tests := []struct {
		name  string
		euid  int
		s     string
		iiote *InternallyInvokedOTE
		want  string
	}{
		{
			name: "IIOTEParamsNilRoot",
			euid: 0,
			s:    "snapshot",
			want: `/var/log/google-cloud-sap-agent/snapshot.log`,
		},
		{
			name: "IIOTEParamsNotNilRoot",
			euid: 0,
			s:    "snapshot",
			iiote: &InternallyInvokedOTE{
				InvokedBy: "changedisktype",
			},
			want: `/var/log/google-cloud-sap-agent/changedisktype.log`,
		},
		{
			name: "IIOTEParamsNilNonRoot",
			euid: 1001,
			s:    "backint",
			want: strings.TrimRight(fakeHome, "/") + "/.local/state/google-cloud-sap-agent/backint.log",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			geteuid = func() int { return test.euid }
			got := LogFilePath(test.s, test.iiote)
			if got != test.want {
				t.Errorf("LogFilesPath(%v, %v)=%s, want: %s", test.s, test.iiote, got, test.want)
			}
		})
	}
}
