/*
Copyright 2024 Google LLC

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

package configurebackint

import (
	"context"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flag"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"golang.org/x/sys/unix"
	"github.com/google/subcommands"
	ipb "github.com/GoogleCloudPlatform/sapagent/protos/instanceinfo"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/commandlineexecutor"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"
)

func TestMain(t *testing.M) {
	log.SetupLoggingForTest()
	os.Exit(t.Run())
}

const (
	fileContents = `{
	"bucket": "test-bucket",
	"recovery_bucket": "backup-bucket",
	"log_to_cloud": true,
	"log_level": "INFO",
	"compress": true,
	"encryption_key": "/my/path",
	"kms_key": "/another/path",
	"retries": 5,
	"parallel_streams": 10,
	"rate_limit_mb": 100,
	"service_account_key": "another/path/here",
	"threads": 100,
	"file_read_timeout_ms": 10000000,
	"buffer_size_mb": 200,
	"retry_backoff_initial": 15,
	"retry_backoff_max": 250,
	"retry_backoff_multiplier": 2.5,
	"log_delay_sec": 5,
	"client_endpoint": "my.endpoint",
	"folder_prefix": "my/prefix",
	"recovery_folder_prefix": "recover/prefix"
}`
)

type fakeFileInfo struct{}

func (f fakeFileInfo) Name() string       { return "" }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() os.FileMode  { return os.ModePerm }
func (f fakeFileInfo) ModTime() time.Time { return time.Now() }
func (f fakeFileInfo) IsDir() bool        { return false }
func (f fakeFileInfo) Sys() any {
	return &unix.Stat_t{
		Uid: 123,
		Gid: 123,
	}
}

// The following default functions return nil error up to numNil,
// after which they will return an error.
func defaultWriteAndChown(numNil int) writeAndChownFunc {
	return func(string, []byte, os.FileMode, int, int, bool, bool) error {
		if numNil > 0 {
			numNil--
			return nil
		}
		return cmpopts.AnyError
	}
}

func defaultStat(numNil int) func(string, *unix.Stat_t) error {
	return func(string, *unix.Stat_t) error {
		if numNil > 0 {
			numNil--
			return nil
		}
		return cmpopts.AnyError
	}
}

func defaultReadFile(numNil int) func(string) ([]byte, error) {
	return func(string) ([]byte, error) {
		if numNil > 0 {
			numNil--
			return []byte(fileContents), nil
		}
		return nil, cmpopts.AnyError
	}
}

// defaultStatNotExist returns os.ErrNotExist after numNil is exhausted.
func defaultStatNotExist(numNil int) func(string, *unix.Stat_t) error {
	return func(string, *unix.Stat_t) error {
		if numNil > 0 {
			numNil--
			return nil
		}
		return os.ErrNotExist
	}
}

func TestExecuteConfigureBackint(t *testing.T) {
	tests := []struct {
		name string
		b    ConfigureBackint
		want subcommands.ExitStatus
		args []any
	}{
		{
			name: "FailLengthArgs",
			want: subcommands.ExitUsageError,
			args: []any{},
		},
		{
			name: "FailAssertFirstArgs",
			want: subcommands.ExitUsageError,
			args: []any{
				"test",
				"test2",
				"test3",
			},
		},
		{
			name: "SuccessForHelp",
			b: ConfigureBackint{
				help: true,
			},
			want: subcommands.ExitSuccess,
			args: []any{
				"test",
				log.Parameters{},
				&ipb.CloudProperties{},
			},
		},
		{
			name: "NoFileSpecified",
			want: subcommands.ExitUsageError,
			b:    ConfigureBackint{},
			args: []any{
				"test",
				log.Parameters{},
			},
		},
		{
			name: "NoFileFound",
			want: subcommands.ExitFailure,
			b: ConfigureBackint{
				fileName: "file-does-not-exist",
			},
			args: []any{
				"test",
				log.Parameters{},
				&ipb.CloudProperties{},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := test.b.Execute(context.Background(), &flag.FlagSet{Usage: func() { return }}, test.args...)
			if got != test.want {
				t.Errorf("Execute(%v, %v)=%v, want %v", test.b, test.args, got, test.want)
			}
		})
	}
}

func TestSynopsisForConfigureBackint(t *testing.T) {
	want := "edit Backint JSON configuration files and migrate from legacy agent's TXT configuration files"
	b := ConfigureBackint{}
	got := b.Synopsis()
	if got != want {
		t.Errorf("Synopsis()=%v, want=%v", got, want)
	}
}

func TestSetFlagsForConfigureBackint(t *testing.T) {
	b := ConfigureBackint{}
	fs := flag.NewFlagSet("flags", flag.ExitOnError)
	flags := []string{"f", "h", "bucket", "recovery_bucket", "log_to_cloud", "log_level", "compress", "encryption_key", "kms_key", "retries", "parallel_streams", "rate_limit_mb", "service_account_key", "threads", "file_read_timeout_ms", "buffer_size_mb", "retry_backoff_initial", "retry_backoff_max", "retry_backoff_multiplier", "log_delay_sec", "client_endpoint", "folder_prefix", "recovery_folder_prefix", "log-path"}
	b.SetFlags(fs)
	for _, flag := range flags {
		got := fs.Lookup(flag)
		if got == nil {
			t.Errorf("SetFlags(%#v) flag not found: %s", fs, flag)
		}
	}
}

func TestConfigureBackintHandler(t *testing.T) {
	tests := []struct {
		name  string
		b     ConfigureBackint
		flags map[string]string
		want  error
	}{
		{
			name: "FailStat",
			b: ConfigureBackint{
				stat: defaultStat(0),
			},
			want: cmpopts.AnyError,
		},
		{
			name: "FileNotFound",
			b: ConfigureBackint{
				stat: defaultStatNotExist(0),
			},
			want: cmpopts.AnyError,
		},
		{
			name: "FailToReadFile",
			b: ConfigureBackint{
				stat:     defaultStat(1),
				readFile: defaultReadFile(0),
			},
			want: cmpopts.AnyError,
		},
		{
			name: "EmptyFile",
			b: ConfigureBackint{
				stat: defaultStat(1),
				readFile: func(string) ([]byte, error) {
					return nil, nil
				},
			},
			want: cmpopts.AnyError,
		},
		{
			name: "FailToUnmarshal",
			b: ConfigureBackint{
				stat: defaultStat(1),
				readFile: func(string) ([]byte, error) {
					return []byte("{"), nil
				},
			},
			flags: map[string]string{"f": "test.json"},
			want:  cmpopts.AnyError,
		},
		{
			name: "FailToWriteAndChown",
			b: ConfigureBackint{
				stat:          defaultStat(1),
				readFile:      defaultReadFile(1),
				writeAndChown: defaultWriteAndChown(0),
			},
			flags: map[string]string{"f": "test.json"},
			want:  cmpopts.AnyError,
		},
		{
			name: "SuccessNoUpdates",
			b: ConfigureBackint{
				stat:          defaultStat(1),
				readFile:      defaultReadFile(1),
				writeAndChown: defaultWriteAndChown(1),
			},
			flags: map[string]string{"f": "test.json"},
			want:  nil,
		},
		{
			name: "SuccessUpdateEverything",
			b: ConfigureBackint{
				stat:          defaultStat(1),
				readFile:      defaultReadFile(1),
				writeAndChown: defaultWriteAndChown(1),
			},
			flags: map[string]string{
				"f":                        "test.json",
				"bucket":                   "test-bucket",
				"recovery_bucket":          "backup-bucket",
				"log_to_cloud":             "true",
				"log_level":                "INFO",
				"compress":                 "true",
				"encryption_key":           "/my/path",
				"kms_key":                  "/another/path",
				"retries":                  "5",
				"parallel_streams":         "10",
				"rate_limit_mb":            "100",
				"service_account_key":      "another/path/here",
				"threads":                  "1",
				"file_read_timeout_ms":     "1000",
				"buffer_size_mb":           "200",
				"retry_backoff_initial":    "15",
				"retry_backoff_max":        "250",
				"retry_backoff_multiplier": "2.5",
				"log_delay_sec":            "5",
				"client_endpoint":          "my.endpoint",
				"folder_prefix":            "my/prefix",
				"recovery_folder_prefix":   "recover/prefix",
			},
			want: nil,
		},
		{
			name: "SuccessMigrateFromLegacyTxt",
			b: ConfigureBackint{
				stat: defaultStat(1),
				readFile: func(string) ([]byte, error) {
					return []byte("#BUCKET test-bucket"), nil
				},
				writeAndChown: defaultWriteAndChown(1),
			},
			flags: map[string]string{
				"f":      "test.txt",
				"bucket": "test-bucket",
			},
			want: nil,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fs := flag.NewFlagSet("flags", flag.ExitOnError)
			test.b.SetFlags(fs)
			for k, v := range test.flags {
				if err := fs.Set(k, v); err != nil {
					t.Errorf("SetFlags(%#v) failed: %v", fs, err)
				}
			}
			got := test.b.configureBackintHandler(context.Background(), fs)
			if !cmp.Equal(got, test.want, cmpopts.EquateErrors()) {
				t.Errorf("configureBackintHandler()=%v want %v", got, test.want)
			}
		})
	}
}

func TestFindNonRootOwner(t *testing.T) {
	tests := []struct {
		name          string
		path          string
		wd            string
		lstatMap      map[string]unix.Stat_t
		statMap       map[string]unix.Stat_t
		lstatErr      map[string]error
		statErr       map[string]error
		evalSymlinks  map[string]string
		evalErr       map[string]error
		wantUID       uint32
		wantCanonical string
		wantErr       error
	}{
		{
			name: "FileOwnedByNonRoot",
			path: "/usr/sap/DEH/SYS/global/hdb/opt/backint/backint-gcs/parameters.txt",
			lstatMap: map[string]unix.Stat_t{
				"/usr/sap/DEH/SYS/global/hdb/opt/backint/backint-gcs/parameters.txt": {Uid: 1001},
			},
			wantUID: 1001,
		},
		{
			name: "TopDownReturnsShallowestNonRootOwner",
			path: "/usr/sap/DEV/SYS/global/hdb/opt/hdbconfig/parameters.json",
			lstatMap: map[string]unix.Stat_t{
				"/usr/sap/DEV": {Uid: 1001},
				"/usr/sap/DEV/SYS/global/hdb/opt/hdbconfig/parameters.json": {Uid: 1002},
			},
			wantUID: 1001,
		},
		{
			name: "RootSymlinkToNonRootTargetFile",
			path: "/root/link/parameters.json",
			statMap: map[string]unix.Stat_t{
				"/root/link/parameters.json": {Uid: 1004},
			},
			wantUID: 1004,
		},
		{
			name: "RootSymlinkDirToNonRootDir",
			path: "/root/link/parameters.txt",
			statMap: map[string]unix.Stat_t{
				"/root/link": {Uid: 1005},
			},
			wantUID: 1005,
		},
		{
			name: "RootSymlinkDirHidingNonRootAncestorOnResolvedPath",
			path: "/opt/link/parameters.txt",
			evalSymlinks: map[string]string{
				"/opt/link/parameters.txt": "/home/sapuser/sub/parameters.txt",
			},
			lstatMap: map[string]unix.Stat_t{
				"/opt/link":     {Uid: 0, Mode: unix.S_IFLNK | 0o777},
				"/home/sapuser": {Uid: 1006, Mode: unix.S_IFDIR | 0o755},
			},
			statMap: map[string]unix.Stat_t{
				"/opt/link":     {Uid: 0, Mode: unix.S_IFDIR | 0o755},
				"/home/sapuser": {Uid: 1006, Mode: unix.S_IFDIR | 0o755},
			},
			wantUID: 1006,
		},
		{
			name: "RelativeParentTraversalPreservesSymlinkContext",
			path: "../parameters.txt",
			wd:   "/opt/link",
			lstatMap: map[string]unix.Stat_t{
				"/opt/link":    {Uid: 0, Mode: unix.S_IFLNK | 0o777},
				"/opt/link/..": {Uid: 1007, Mode: unix.S_IFDIR | 0o755},
			},
			statMap: map[string]unix.Stat_t{
				"/opt/link":    {Uid: 0, Mode: unix.S_IFDIR | 0o755},
				"/opt/link/..": {Uid: 1007, Mode: unix.S_IFDIR | 0o755},
			},
			wantUID: 1007,
		},
		{
			name: "RootFileInNonRootParentDir",
			path: "/home/sapuser/parameters.txt",
			lstatMap: map[string]unix.Stat_t{
				"/home/sapuser": {Uid: 1002},
			},
			wantUID: 1002,
		},
		{
			name: "RootFileInRootSubdirUnderNonRootAncestor",
			path: "/home/sapuser/sub/parameters.txt",
			lstatMap: map[string]unix.Stat_t{
				"/home/sapuser": {Uid: 1003},
			},
			wantUID: 1003,
		},
		{
			name: "FileAndAllAncestorsRootOwnedAndSafe",
			path: "/etc/backint/parameters.json",
			lstatMap: map[string]unix.Stat_t{
				"/":                            {Uid: 0, Mode: unix.S_IFDIR | 0o755},
				"/etc":                         {Uid: 0, Mode: unix.S_IFDIR | 0o755},
				"/etc/backint":                 {Uid: 0, Gid: 79, Mode: unix.S_IFDIR | 0o755},
				"/etc/backint/parameters.json": {Uid: 0, Gid: 79, Mode: 0o640},
			},
			wantUID:       0,
			wantCanonical: "/etc/backint/parameters.json",
		},
		{
			name: "RootSymlinkDirCanonicalizesParentWhileIgnoringSymlinkMode",
			path: "/var/run/backint/parameters.json",
			lstatMap: map[string]unix.Stat_t{
				"/var/run": {Uid: 0, Mode: unix.S_IFLNK | 0o777},
			},
			statMap: map[string]unix.Stat_t{
				"/var/run": {Uid: 0, Mode: unix.S_IFDIR | 0o755},
			},
			evalSymlinks: map[string]string{
				"/var/run/backint/parameters.json": "/run/backint/parameters.json",
				"/var/run/backint":                 "/run/backint",
			},
			wantUID:       0,
			wantCanonical: "/run/backint/parameters.json",
		},
		{
			name: "RejectsRootPathInGroupWritableNonRootGroupDir",
			path: "/var/log/google-cloud-sap-agent/sub/parameters.txt",
			lstatMap: map[string]unix.Stat_t{
				"/var/log/google-cloud-sap-agent": {Uid: 0, Gid: 79, Mode: unix.S_IFDIR | 0o770},
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "RejectsRootPathInWorldWritableDir",
			path: "/tmp/sub/parameters.txt",
			lstatMap: map[string]unix.Stat_t{
				"/tmp": {Uid: 0, Gid: 0, Mode: unix.S_IFDIR | 0o1777},
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "DivergingParentAndTargetSymlinksCatchesParentNonRootOwner",
			path: "/opt/link/parameters.txt",
			lstatMap: map[string]unix.Stat_t{
				"/opt/link":     {Uid: 0, Mode: unix.S_IFLNK | 0o777},
				"/home/sapuser": {Uid: 1008, Mode: unix.S_IFDIR | 0o755},
			},
			statMap: map[string]unix.Stat_t{
				"/opt/link":     {Uid: 0, Mode: unix.S_IFDIR | 0o755},
				"/home/sapuser": {Uid: 1008, Mode: unix.S_IFDIR | 0o755},
			},
			evalSymlinks: map[string]string{
				"/opt/link":                "/home/sapuser/sub",
				"/opt/link/parameters.txt": "/etc/safe/parameters.txt",
			},
			wantUID: 1008,
		},
		{
			name: "DivergingParentAndTargetSymlinksRejectsUnsafeResolvedParent",
			path: "/opt/link/parameters.txt",
			lstatMap: map[string]unix.Stat_t{
				"/opt/link": {Uid: 0, Mode: unix.S_IFLNK | 0o777},
				"/tmp":      {Uid: 0, Gid: 0, Mode: unix.S_IFDIR | 0o1777},
			},
			statMap: map[string]unix.Stat_t{
				"/opt/link": {Uid: 0, Mode: unix.S_IFDIR | 0o755},
				"/tmp":      {Uid: 0, Gid: 0, Mode: unix.S_IFDIR | 0o1777},
			},
			evalSymlinks: map[string]string{
				"/opt/link":                "/tmp/sub",
				"/opt/link/parameters.txt": "/etc/safe/parameters.txt",
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "RejectsUnsafeDirHitOnlyAfterEvalSymlinksFull",
			path: "/etc/backint/parameters.txt",
			lstatMap: map[string]unix.Stat_t{
				"/etc/backint/parameters.txt":     {Uid: 0, Mode: unix.S_IFLNK | 0o777},
				"/var/log/google-cloud-sap-agent": {Uid: 0, Gid: 79, Mode: unix.S_IFDIR | 0o770},
			},
			statMap: map[string]unix.Stat_t{
				"/etc/backint/parameters.txt":     {Uid: 0, Mode: 0o640},
				"/var/log/google-cloud-sap-agent": {Uid: 0, Gid: 79, Mode: unix.S_IFDIR | 0o770},
			},
			evalSymlinks: map[string]string{
				"/etc/backint":                "/etc/backint",
				"/etc/backint/parameters.txt": "/var/log/google-cloud-sap-agent/parameters.txt",
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "NonRootFileInsideGroupWritableRootDirDelegatesInsteadOfFailing",
			path: "/var/log/google-cloud-sap-agent/parameters.txt",
			lstatMap: map[string]unix.Stat_t{
				"/var/log/google-cloud-sap-agent":                {Uid: 0, Gid: 79, Mode: unix.S_IFDIR | 0o770},
				"/var/log/google-cloud-sap-agent/parameters.txt": {Uid: 1001, Gid: 79, Mode: 0o640},
			},
			wantUID: 1001,
		},
		{
			name:     "FileNotFound",
			path:     "/root/missing.txt",
			lstatErr: map[string]error{"/root/missing.txt": os.ErrNotExist},
			wantErr:  cmpopts.AnyError,
		},
		{
			name:     "LstatFileError",
			path:     "/root/parameters.txt",
			lstatErr: map[string]error{"/root/parameters.txt": os.ErrPermission},
			wantErr:  cmpopts.AnyError,
		},
		{
			name:     "LstatParentError",
			path:     "/home/sapuser/parameters.txt",
			lstatErr: map[string]error{"/home/sapuser": os.ErrPermission},
			wantErr:  cmpopts.AnyError,
		},
		{
			name:    "StatParentError",
			path:    "/home/sapuser/parameters.txt",
			statErr: map[string]error{"/home/sapuser": os.ErrPermission},
			wantErr: cmpopts.AnyError,
		},
		{
			name:    "StatTargetError",
			path:    "/root/dangling.json",
			statErr: map[string]error{"/root/dangling.json": os.ErrNotExist},
			wantErr: cmpopts.AnyError,
		},
		{
			name:    "EvalSymlinksError",
			path:    "/root/parameters.json",
			evalErr: map[string]error{"/root/parameters.json": os.ErrPermission},
			wantErr: cmpopts.AnyError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := ConfigureBackint{
				getwd: func() (string, error) {
					if tc.wd != "" {
						return tc.wd, nil
					}
					return "/", nil
				},
				lstat: func(p string, st *unix.Stat_t) error {
					if err, ok := tc.lstatErr[p]; ok {
						return err
					}
					*st = tc.lstatMap[p]
					return nil
				},
				stat: func(p string, st *unix.Stat_t) error {
					if err, ok := tc.statErr[p]; ok {
						return err
					}
					if s, ok := tc.statMap[p]; ok {
						*st = s
					} else {
						*st = tc.lstatMap[p]
					}
					return nil
				},
				evalSymlinks: func(p string) (string, error) {
					if err, ok := tc.evalErr[p]; ok {
						return "", err
					}
					if resolved, ok := tc.evalSymlinks[p]; ok {
						return resolved, nil
					}
					return p, nil
				},
			}
			gotUID, gotCanonical, gotErr := c.findNonRootOwner(tc.path)
			if gotUID != tc.wantUID || gotCanonical != tc.wantCanonical || !cmp.Equal(gotErr, tc.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("findNonRootOwner(%q) = (%d, %q, %v), want (%d, %q, %v)", tc.path, gotUID, gotCanonical, gotErr, tc.wantUID, tc.wantCanonical, tc.wantErr)
			}
		})
	}
}

func TestResolveUsername(t *testing.T) {
	tests := []struct {
		name       string
		uid        uint32
		lookupUser *user.User
		lookupErr  error
		execResult commandlineexecutor.Result
		wantUser   string
		wantErr    error
		wantExec   bool
	}{
		{
			name:       "LocalLookupSucceedsWithoutGetent",
			uid:        1001,
			lookupUser: &user.User{Uid: "1001", Username: "dehadm"},
			wantUser:   "dehadm",
		},
		{
			name:       "FallsBackToGetentForNonLocalAccount",
			uid:        2005,
			lookupErr:  errors.New("unknown userid 2005"),
			execResult: commandlineexecutor.Result{StdOut: "prdadm:x:2005:79:SAP Admin:/home/prdadm:/bin/csh\n"},
			wantUser:   "prdadm",
			wantExec:   true,
		},
		{
			name:       "FailsWhenBothLookupAndGetentFail",
			uid:        2006,
			lookupErr:  errors.New("unknown userid 2006"),
			execResult: commandlineexecutor.Result{Error: errors.New("exit status 2"), StdErr: "not found"},
			wantErr:    cmpopts.AnyError,
			wantExec:   true,
		},
		{
			name:       "FailsOnMismatchedGetentOutput",
			uid:        2007,
			lookupErr:  errors.New("unknown userid 2007"),
			execResult: commandlineexecutor.Result{StdOut: "other:x:9999:79::/home/other:/bin/sh\n"},
			wantErr:    cmpopts.AnyError,
			wantExec:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotParams []commandlineexecutor.Params
			c := ConfigureBackint{
				lookupUID: func(string) (*user.User, error) {
					return tc.lookupUser, tc.lookupErr
				},
				exec: func(_ context.Context, p commandlineexecutor.Params) commandlineexecutor.Result {
					gotParams = append(gotParams, p)
					return tc.execResult
				},
			}
			gotUser, gotErr := c.resolveUsername(context.Background(), tc.uid)
			if gotUser != tc.wantUser || !cmp.Equal(gotErr, tc.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("resolveUsername(%d) = (%q, %v), want (%q, %v)", tc.uid, gotUser, gotErr, tc.wantUser, tc.wantErr)
			}
			if tc.wantExec {
				if len(gotParams) != 1 || gotParams[0].Executable != "getent" {
					t.Errorf("expected single getent invocation, got %+v", gotParams)
				}
			} else if len(gotParams) != 0 {
				t.Errorf("unexpected exec calls %+v", gotParams)
			}
		})
	}
}

func TestRunAsOwner(t *testing.T) {
	ownerCmd := func(username string, args ...string) []commandlineexecutor.Params {
		return []commandlineexecutor.Params{{
			Executable: agentBinary,
			Args:       args,
			User:       username,
			Env:        []string{ownerMarkerEnv + "=true"},
			Timeout:    ownerRunTimeoutSec,
		}}
	}

	tests := []struct {
		name        string
		flags       map[string]string
		nilFlagSet  bool
		fileName    string
		wd          string
		markerEnv   string
		lookupErr   error
		execResults []commandlineexecutor.Result
		wantStatus  subcommands.ExitStatus
		wantErr     error
		wantParams  []commandlineexecutor.Params
	}{
		{
			name:       "FailAlreadySwitchedStillRoot",
			flags:      map[string]string{"f": "/home/sapuser/parameters.txt"},
			markerEnv:  "true",
			wantStatus: subcommands.ExitFailure,
			wantErr:    cmpopts.AnyError,
		},
		{
			name:        "FailLookupUIDAndGetent",
			flags:       map[string]string{"f": "/home/sapuser/parameters.txt"},
			lookupErr:   errors.New("unknown uid"),
			execResults: []commandlineexecutor.Result{{Error: errors.New("exit status 2")}},
			wantStatus:  subcommands.ExitFailure,
			wantErr:     cmpopts.AnyError,
			wantParams: []commandlineexecutor.Params{{
				Executable: "getent",
				Args:       []string{"passwd", "1001"},
				Timeout:    uidLookupTimeoutSec,
			}},
		},
		{
			name:      "SuccessViaGetentFallback",
			flags:     map[string]string{"f": "/home/sapuser/parameters.txt"},
			lookupErr: errors.New("unknown uid"),
			execResults: []commandlineexecutor.Result{
				{StdOut: "ldapadm:x:1001:79::/home/ldapadm:/bin/bash\n"},
				{StdOut: "Backint configuration: SUCCESS\n"},
			},
			wantStatus: subcommands.ExitSuccess,
			wantParams: []commandlineexecutor.Params{
				{
					Executable: "getent",
					Args:       []string{"passwd", "1001"},
					Timeout:    uidLookupTimeoutSec,
				},
				{
					Executable: agentBinary,
					Args:       []string{"configurebackint", "-f=/home/sapuser/parameters.txt"},
					User:       "ldapadm",
					Env:        []string{ownerMarkerEnv + "=true"},
					Timeout:    ownerRunTimeoutSec,
				},
			},
		},
		{
			name:        "FailStartCommand",
			flags:       map[string]string{"f": "/home/sapuser/parameters.txt"},
			execResults: []commandlineexecutor.Result{{Error: errors.New("failed to fetch IDs")}},
			wantStatus:  subcommands.ExitFailure,
			wantErr:     cmpopts.AnyError,
			wantParams:  ownerCmd("dehadm", "configurebackint", "-f=/home/sapuser/parameters.txt"),
		},
		{
			name:        "ChildExitsNonZero",
			flags:       map[string]string{"f": "/home/sapuser/parameters.txt", "bucket": "my-bucket"},
			execResults: []commandlineexecutor.Result{{StdErr: "Backint configuration: FAILED\n", Error: errors.New("exit status 1"), ExitCode: 1, ExitStatusParsed: true}},
			wantStatus:  subcommands.ExitFailure,
			wantParams:  ownerCmd("dehadm", "configurebackint", "-bucket=my-bucket", "-f=/home/sapuser/parameters.txt"),
		},
		{
			name:        "SuccessForwardsAllSetFlags",
			flags:       map[string]string{"f": "/home/sapuser/parameters.txt", "bucket": "my-bucket", "compress": "true", "retries": "3", "log-path": "/tmp/custom.log"},
			execResults: []commandlineexecutor.Result{{StdOut: "Backint configuration: SUCCESS\n"}},
			wantStatus:  subcommands.ExitSuccess,
			wantParams:  ownerCmd("dehadm", "configurebackint", "-bucket=my-bucket", "-compress=true", "-f=/home/sapuser/parameters.txt", "-log-path=/tmp/custom.log", "-retries=3"),
		},
		{
			name:        "RelativeFilePreservesParentTraversal",
			flags:       map[string]string{"f": "../parameters.txt"},
			wd:          "/opt/link",
			execResults: []commandlineexecutor.Result{{StdOut: "Backint configuration: SUCCESS\n"}},
			wantStatus:  subcommands.ExitSuccess,
			wantParams:  ownerCmd("dehadm", "configurebackint", "-f=/opt/link/../parameters.txt"),
		},
		{
			name:        "NilFlagSetUsesFileNameFallback",
			nilFlagSet:  true,
			fileName:    "parameters.txt",
			wd:          "/home/sapuser",
			execResults: []commandlineexecutor.Result{{StdOut: "Backint configuration: SUCCESS\n"}},
			wantStatus:  subcommands.ExitSuccess,
			wantParams:  ownerCmd("dehadm", "configurebackint", "-f=/home/sapuser/parameters.txt"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(ownerMarkerEnv, tc.markerEnv)
			var gotParams []commandlineexecutor.Params
			callIdx := 0
			c := ConfigureBackint{
				fileName: tc.fileName,
				getwd: func() (string, error) {
					if tc.wd != "" {
						return tc.wd, nil
					}
					return "/", nil
				},
				lookupUID: func(uid string) (*user.User, error) {
					if tc.lookupErr != nil {
						return nil, tc.lookupErr
					}
					return &user.User{Uid: uid, Username: "dehadm"}, nil
				},
				exec: func(_ context.Context, p commandlineexecutor.Params) commandlineexecutor.Result {
					gotParams = append(gotParams, p)
					var res commandlineexecutor.Result
					if callIdx < len(tc.execResults) {
						res = tc.execResults[callIdx]
					}
					callIdx++
					return res
				},
			}
			var fs *flag.FlagSet
			if !tc.nilFlagSet {
				fs = flag.NewFlagSet("flags", flag.ExitOnError)
				c.SetFlags(fs)
				for k, v := range tc.flags {
					if err := fs.Set(k, v); err != nil {
						t.Fatalf("fs.Set(%q, %q) failed: %v", k, v, err)
					}
				}
			}

			gotStatus, gotErr := c.runAsOwner(context.Background(), fs, 1001)
			if gotStatus != tc.wantStatus || !cmp.Equal(gotErr, tc.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("runAsOwner() = (%v, %v), want (%v, %v)", gotStatus, gotErr, tc.wantStatus, tc.wantErr)
			}
			if diff := cmp.Diff(tc.wantParams, gotParams); diff != "" {
				t.Errorf("runAsOwner() ran unexpected commands (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRunPrivilegeDropBehavior(t *testing.T) {
	t.Run("RootReExecsAsNonRootFileOwner", func(t *testing.T) {
		t.Setenv(ownerMarkerEnv, "")
		var gotParams []commandlineexecutor.Params
		readCalled := false
		writeCalled := false
		c := ConfigureBackint{
			geteuid: func() int { return 0 },
			lstat: func(p string, st *unix.Stat_t) error {
				if p == "/usr/sap/DEH" {
					st.Uid = 1001
				}
				return nil
			},
			stat: func(p string, st *unix.Stat_t) error {
				if p == "/usr/sap/DEH" {
					st.Uid = 1001
				}
				return nil
			},
			lookupUID: func(uid string) (*user.User, error) {
				return &user.User{Uid: uid, Username: "dehadm"}, nil
			},
			exec: func(_ context.Context, p commandlineexecutor.Params) commandlineexecutor.Result {
				gotParams = append(gotParams, p)
				return commandlineexecutor.Result{StdOut: "Backint configuration: SUCCESS\n"}
			},
			readFile: func(string) ([]byte, error) {
				readCalled = true
				return nil, nil
			},
			writeAndChown: func(string, []byte, os.FileMode, int, int, bool, bool) error {
				writeCalled = true
				return nil
			},
		}
		fs := flag.NewFlagSet("flags", flag.ExitOnError)
		c.SetFlags(fs)
		_ = fs.Set("f", "/usr/sap/DEH/SYS/global/hdb/opt/backint/backint-gcs/parameters.txt")
		_ = fs.Set("bucket", "prod-bucket")

		if got := c.run(context.Background(), fs); got != subcommands.ExitSuccess {
			t.Fatalf("run() = %v, want %v", got, subcommands.ExitSuccess)
		}
		if readCalled || writeCalled {
			t.Errorf("root run performed local file I/O (read=%t, write=%t), want delegation only", readCalled, writeCalled)
		}
		if len(gotParams) != 1 || gotParams[0].User != "dehadm" {
			t.Errorf("got exec params %+v, want 1 call as dehadm", gotParams)
		}
	})

	t.Run("RootReturnsFailureOnOwnerCheckError", func(t *testing.T) {
		c := ConfigureBackint{
			geteuid: func() int { return 0 },
			lstat: func(p string, st *unix.Stat_t) error {
				if p == "/tmp" {
					st.Mode = unix.S_IFDIR | 0o1777
				}
				return nil
			},
			stat: func(p string, st *unix.Stat_t) error {
				if p == "/tmp" {
					st.Mode = unix.S_IFDIR | 0o1777
				}
				return nil
			},
			evalSymlinks: func(p string) (string, error) { return p, nil },
		}
		fs := flag.NewFlagSet("flags", flag.ExitOnError)
		c.SetFlags(fs)
		_ = fs.Set("f", "/tmp/parameters.txt")

		if got := c.run(context.Background(), fs); got != subcommands.ExitFailure {
			t.Errorf("run() = %v, want %v", got, subcommands.ExitFailure)
		}
	})

	t.Run("RootReturnsFailureOnRunAsOwnerError", func(t *testing.T) {
		t.Setenv(ownerMarkerEnv, "")
		execCalled := false
		c := ConfigureBackint{
			geteuid: func() int { return 0 },
			lstat: func(p string, st *unix.Stat_t) error {
				if p == "/home/sapuser" {
					st.Uid = 1001
				}
				return nil
			},
			stat: func(p string, st *unix.Stat_t) error {
				if p == "/home/sapuser" {
					st.Uid = 1001
				}
				return nil
			},
			lookupUID: func(string) (*user.User, error) {
				return nil, errors.New("unknown uid")
			},
			exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
				execCalled = true
				return commandlineexecutor.Result{Error: errors.New("getent failed")}
			},
		}
		fs := flag.NewFlagSet("flags", flag.ExitOnError)
		c.SetFlags(fs)
		_ = fs.Set("f", "/home/sapuser/parameters.txt")

		if got := c.run(context.Background(), fs); got != subcommands.ExitFailure {
			t.Errorf("run() = %v, want %v", got, subcommands.ExitFailure)
		}
		if !execCalled {
			t.Errorf("expected runAsOwner to invoke getent fallback before failing")
		}
	})

	t.Run("RootPropagatesChildNonZeroExitStatus", func(t *testing.T) {
		t.Setenv(ownerMarkerEnv, "")
		c := ConfigureBackint{
			geteuid: func() int { return 0 },
			lstat: func(p string, st *unix.Stat_t) error {
				if p == "/home/sapuser" {
					st.Uid = 1001
				}
				return nil
			},
			stat: func(p string, st *unix.Stat_t) error {
				if p == "/home/sapuser" {
					st.Uid = 1001
				}
				return nil
			},
			lookupUID: func(uid string) (*user.User, error) {
				return &user.User{Uid: uid, Username: "sapuser"}, nil
			},
			exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{Error: errors.New("exit status 2"), ExitCode: 2, ExitStatusParsed: true}
			},
		}
		fs := flag.NewFlagSet("flags", flag.ExitOnError)
		c.SetFlags(fs)
		_ = fs.Set("f", "/home/sapuser/parameters.txt")

		if got := c.run(context.Background(), fs); got != subcommands.ExitUsageError {
			t.Errorf("run() = %v, want %v", got, subcommands.ExitUsageError)
		}
	})

	t.Run("RootRunsLocallyOnRootOwnedPathWithStrictNoFollow", func(t *testing.T) {
		execCalled := false
		gotNoFollow := false
		gotNoFollowAncestors := false
		gotFile := ""
		c := ConfigureBackint{
			geteuid: func() int { return 0 },
			lstat: func(p string, st *unix.Stat_t) error {
				st.Uid = 0
				st.Mode = unix.S_IFDIR | 0o755
				return nil
			},
			stat: func(p string, st *unix.Stat_t) error {
				st.Uid = 0
				st.Mode = unix.S_IFDIR | 0o755
				return nil
			},
			evalSymlinks: func(p string) (string, error) { return p, nil },
			readFile: func(string) ([]byte, error) {
				return []byte(fileContents), nil
			},
			writeAndChown: func(file string, _ []byte, _ os.FileMode, _, _ int, noFollow, noFollowAncestors bool) error {
				gotFile = file
				gotNoFollow = noFollow
				gotNoFollowAncestors = noFollowAncestors
				return nil
			},
			exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
				execCalled = true
				return commandlineexecutor.Result{}
			},
		}
		fs := flag.NewFlagSet("flags", flag.ExitOnError)
		c.SetFlags(fs)
		_ = fs.Set("f", "/etc/backint/parameters.json")

		if got := c.run(context.Background(), fs); got != subcommands.ExitSuccess {
			t.Fatalf("run() = %v, want %v", got, subcommands.ExitSuccess)
		}
		if execCalled {
			t.Errorf("root-owned path unexpectedly called exec")
		}
		if gotFile != "/etc/backint/parameters.json" {
			t.Errorf("write file = %q, want /etc/backint/parameters.json", gotFile)
		}
		if !gotNoFollow || !gotNoFollowAncestors {
			t.Errorf("root write called with noFollow=%t noFollowAncestors=%t, want true, true", gotNoFollow, gotNoFollowAncestors)
		}
	})

	t.Run("NonRootDoesNotExecAllowsJSONSymlinkAndAdjustsChownIDs", func(t *testing.T) {
		execCalled := false
		gotNoFollow := true
		gotNoFollowAncestors := true
		gotUID := 999
		gotGID := 999
		c := ConfigureBackint{
			geteuid:   func() int { return 1001 },
			getegid:   func() int { return 1001 },
			getgroups: func() ([]int, error) { return []int{1001, 79}, nil },
			stat: func(_ string, st *unix.Stat_t) error {
				st.Uid = 0
				st.Gid = 79
				return nil
			},
			readFile: defaultReadFile(1),
			writeAndChown: func(_ string, _ []byte, _ os.FileMode, uid, gid int, noFollow, noFollowAncestors bool) error {
				gotUID = uid
				gotGID = gid
				gotNoFollow = noFollow
				gotNoFollowAncestors = noFollowAncestors
				return nil
			},
			exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
				execCalled = true
				return commandlineexecutor.Result{}
			},
		}
		fs := flag.NewFlagSet("flags", flag.ExitOnError)
		c.SetFlags(fs)
		_ = fs.Set("f", "/usr/sap/DEH/SYS/global/hdb/opt/hdbconfig/parameters.json")

		if got := c.run(context.Background(), fs); got != subcommands.ExitSuccess {
			t.Fatalf("run() = %v, want %v", got, subcommands.ExitSuccess)
		}
		if execCalled {
			t.Errorf("non-root run unexpectedly called exec")
		}
		if gotNoFollow || gotNoFollowAncestors {
			t.Errorf("non-root .json write called with noFollow=%t noFollowAncestors=%t, want false, false", gotNoFollow, gotNoFollowAncestors)
		}
		if gotUID != -1 || gotGID != 79 {
			t.Errorf("non-root writeAndChown got uid=%d gid=%d, want -1, 79", gotUID, gotGID)
		}
	})

	t.Run("NonRootSkipsUnownedGIDOnDelegatedRootFile", func(t *testing.T) {
		gotUID := 999
		gotGID := 999
		c := ConfigureBackint{
			geteuid:   func() int { return 1001 },
			getegid:   func() int { return 1001 },
			getgroups: func() ([]int, error) { return []int{1001, 79}, nil },
			stat: func(_ string, st *unix.Stat_t) error {
				st.Uid = 0
				st.Gid = 0
				return nil
			},
			readFile: func(string) ([]byte, error) { return []byte("#BUCKET test-bucket\n"), nil },
			writeAndChown: func(_ string, _ []byte, _ os.FileMode, uid, gid int, _, _ bool) error {
				gotUID = uid
				gotGID = gid
				return nil
			},
		}
		fs := flag.NewFlagSet("flags", flag.ExitOnError)
		c.SetFlags(fs)
		_ = fs.Set("f", "/home/sapuser/parameters.txt")

		if got := c.run(context.Background(), fs); got != subcommands.ExitSuccess {
			t.Fatalf("run() = %v, want %v", got, subcommands.ExitSuccess)
		}
		if gotUID != -1 || gotGID != -1 {
			t.Errorf("non-root delegated root file writeAndChown got uid=%d gid=%d, want -1, -1", gotUID, gotGID)
		}
	})
}

func TestWriteAndChownSymlinkHandling(t *testing.T) {
	resolvedTempDir := func(t *testing.T) string {
		t.Helper()
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatalf("EvalSymlinks(TempDir) failed: %v", err)
		}
		return dir
	}

	t.Run("TxtMigrationRejectsOutputSymlinkToExistingFile", func(t *testing.T) {
		dir := resolvedTempDir(t)
		target := filepath.Join(dir, "target_file")
		if err := os.WriteFile(target, []byte("original-content\n"), 0644); err != nil {
			t.Fatalf("WriteFile target failed: %v", err)
		}
		txtFile := filepath.Join(dir, "parameters.txt")
		if err := os.WriteFile(txtFile, []byte("#BUCKET test-bucket\n"), 0644); err != nil {
			t.Fatalf("WriteFile txt failed: %v", err)
		}
		jsonSymlink := filepath.Join(dir, "parameters.json")
		if err := os.Symlink(target, jsonSymlink); err != nil {
			t.Fatalf("Symlink failed: %v", err)
		}

		c := ConfigureBackint{}
		fs := flag.NewFlagSet("flags", flag.ExitOnError)
		c.SetFlags(fs)
		_ = fs.Set("f", txtFile)
		_ = fs.Set("bucket", "updated-bucket")

		err := c.configureBackintHandler(context.Background(), fs)
		if err == nil {
			t.Fatalf("configureBackintHandler() succeeded through symlink, want error")
		}
		gotTarget, readErr := os.ReadFile(target)
		if readErr != nil || string(gotTarget) != "original-content\n" {
			t.Errorf("target file was modified: (%q, %v)", string(gotTarget), readErr)
		}
	})

	t.Run("TxtMigrationRejectsDanglingOutputSymlink", func(t *testing.T) {
		dir := resolvedTempDir(t)
		nonexistent := filepath.Join(dir, "should_not_be_created")
		txtFile := filepath.Join(dir, "parameters.txt")
		if err := os.WriteFile(txtFile, []byte("#BUCKET test-bucket\n"), 0644); err != nil {
			t.Fatalf("WriteFile txt failed: %v", err)
		}
		jsonSymlink := filepath.Join(dir, "parameters.json")
		if err := os.Symlink(nonexistent, jsonSymlink); err != nil {
			t.Fatalf("Symlink failed: %v", err)
		}

		c := ConfigureBackint{}
		fs := flag.NewFlagSet("flags", flag.ExitOnError)
		c.SetFlags(fs)
		_ = fs.Set("f", txtFile)

		if err := c.configureBackintHandler(context.Background(), fs); err == nil {
			t.Fatalf("configureBackintHandler() succeeded through dangling symlink, want error")
		}
		if _, err := os.Lstat(nonexistent); !os.IsNotExist(err) {
			t.Errorf("dangling symlink target was created: err=%v", err)
		}
	})

	t.Run("RootJSONEditRejectsSymlink", func(t *testing.T) {
		dir := resolvedTempDir(t)
		target := filepath.Join(dir, "target.json")
		if err := os.WriteFile(target, []byte(`{"bucket": "original"}`), 0644); err != nil {
			t.Fatalf("WriteFile target failed: %v", err)
		}
		jsonSymlink := filepath.Join(dir, "parameters.json")
		if err := os.Symlink(target, jsonSymlink); err != nil {
			t.Fatalf("Symlink failed: %v", err)
		}

		c := ConfigureBackint{geteuid: func() int { return 0 }}
		fs := flag.NewFlagSet("flags", flag.ExitOnError)
		c.SetFlags(fs)
		_ = fs.Set("f", jsonSymlink)
		_ = fs.Set("bucket", "overwritten")

		if err := c.configureBackintHandler(context.Background(), fs); err == nil {
			t.Fatalf("root configureBackintHandler() succeeded through .json symlink, want error")
		}
		gotTarget, err := os.ReadFile(target)
		if err != nil || string(gotTarget) != `{"bucket": "original"}` {
			t.Errorf("target file was modified: (%q, %v)", string(gotTarget), err)
		}
	})

	t.Run("RootWriteRejectsIntermediateDirectorySymlink", func(t *testing.T) {
		dir := resolvedTempDir(t)
		realSub := filepath.Join(dir, "real_sub")
		if err := os.MkdirAll(realSub, 0755); err != nil {
			t.Fatalf("MkdirAll failed: %v", err)
		}
		linkSub := filepath.Join(dir, "link_sub")
		if err := os.Symlink(realSub, linkSub); err != nil {
			t.Fatalf("Symlink failed: %v", err)
		}
		target := filepath.Join(linkSub, "parameters.json")

		err := writeAndChownFile(target, []byte(`{"bucket":"b"}`), 0640, -1, -1, true, true)
		if err == nil {
			t.Fatalf("writeAndChownFile() with noFollowAncestors=true succeeded through parent symlink, want error")
		}
		if _, statErr := os.Lstat(filepath.Join(realSub, "parameters.json")); !os.IsNotExist(statErr) {
			t.Errorf("target file was created through parent symlink: err=%v", statErr)
		}
	})

	t.Run("WriteAndChownFileSetsPermissionsAndHandlesChownErrors", func(t *testing.T) {
		dir := resolvedTempDir(t)
		outFile := filepath.Join(dir, "parameters.json")
		if err := writeAndChownFile(outFile, []byte(`{"bucket":"b"}`), 0640, -1, -1, true, true); err != nil {
			t.Fatalf("writeAndChownFile() failed: %v", err)
		}
		info, err := os.Stat(outFile)
		if err != nil {
			t.Fatalf("os.Stat(%q) failed: %v", outFile, err)
		}
		if gotPerm := info.Mode().Perm(); gotPerm != 0640 {
			t.Errorf("file mode = %04o, want 0640", gotPerm)
		}

		if os.Geteuid() != 0 {
			// Passing UID 0 as a non-root process must trigger f.Chown failure.
			if err := writeAndChownFile(outFile, []byte(`{"bucket":"b2"}`), 0640, 0, 0, true, false); err == nil {
				t.Errorf("writeAndChownFile() with mismatched uid=0 as non-root succeeded, want error")
			}
		}
	})

	t.Run("NonRootDelegatedMigrationOfRootOwnedTxtSucceeds", func(t *testing.T) {
		dir := resolvedTempDir(t)
		txtFile := filepath.Join(dir, "parameters.txt")
		if err := os.WriteFile(txtFile, []byte("#BUCKET old-bucket\n"), 0644); err != nil {
			t.Fatalf("WriteFile txt failed: %v", err)
		}
		c := ConfigureBackint{
			geteuid:   func() int { return 1001 },
			getegid:   func() int { return 1001 },
			getgroups: func() ([]int, error) { return []int{1001}, nil },
			stat: func(_ string, st *unix.Stat_t) error {
				st.Uid = 0
				st.Gid = 0
				return nil
			},
		}
		fs := flag.NewFlagSet("flags", flag.ExitOnError)
		c.SetFlags(fs)
		_ = fs.Set("f", txtFile)
		_ = fs.Set("bucket", "migrated-bucket")

		if err := c.configureBackintHandler(context.Background(), fs); err != nil {
			t.Fatalf("non-root migration of root-owned txt failed: %v", err)
		}
		jsonFile := filepath.Join(dir, "parameters.json")
		info, err := os.Stat(jsonFile)
		if err != nil {
			t.Fatalf("Stat(%q) failed: %v", jsonFile, err)
		}
		if gotPerm := info.Mode().Perm(); gotPerm != 0640 {
			t.Errorf("migrated json mode = %04o, want 0640", gotPerm)
		}
		gotBytes, err := os.ReadFile(jsonFile)
		if err != nil || !strings.Contains(string(gotBytes), `"migrated-bucket"`) {
			t.Errorf("migrated json = (%q, %v), want bucket migrated-bucket", string(gotBytes), err)
		}
	})

	t.Run("LegitimateTxtMigrationAndNonRootJSONSymlinkSucceed", func(t *testing.T) {
		dir := resolvedTempDir(t)
		txtFile := filepath.Join(dir, "parameters.txt")
		if err := os.WriteFile(txtFile, []byte("#BUCKET old-bucket\n"), 0644); err != nil {
			t.Fatalf("WriteFile txt failed: %v", err)
		}
		c := ConfigureBackint{geteuid: func() int { return os.Geteuid() }}
		fs := flag.NewFlagSet("flags", flag.ExitOnError)
		c.SetFlags(fs)
		_ = fs.Set("f", txtFile)
		_ = fs.Set("bucket", "new-bucket")

		if err := c.configureBackintHandler(context.Background(), fs); err != nil {
			t.Fatalf("legitimate txt migration failed: %v", err)
		}
		jsonFile := filepath.Join(dir, "parameters.json")
		info, err := os.Stat(jsonFile)
		if err != nil {
			t.Fatalf("os.Stat(%q) failed: %v", jsonFile, err)
		}
		if gotPerm := info.Mode().Perm(); gotPerm != 0640 {
			t.Errorf("migrated json mode = %04o, want 0640", gotPerm)
		}
		gotBytes, err := os.ReadFile(jsonFile)
		if err != nil || !strings.Contains(string(gotBytes), `"new-bucket"`) {
			t.Fatalf("migrated json = (%q, %v), want bucket new-bucket", string(gotBytes), err)
		}

		// Mirror installbackint's hdbconfig/parameters.json symlink -> ../backint-gcs/parameters.json.
		hdbconfigDir := filepath.Join(dir, "hdbconfig")
		if err := os.MkdirAll(hdbconfigDir, 0755); err != nil {
			t.Fatalf("MkdirAll failed: %v", err)
		}
		symlinkPath := filepath.Join(hdbconfigDir, "parameters.json")
		if err := os.Symlink(jsonFile, symlinkPath); err != nil {
			t.Fatalf("Symlink failed: %v", err)
		}

		c2 := ConfigureBackint{geteuid: func() int { return 1001 }}
		fs2 := flag.NewFlagSet("flags", flag.ExitOnError)
		c2.SetFlags(fs2)
		_ = fs2.Set("f", symlinkPath)
		_ = fs2.Set("bucket", "updated-via-symlink")

		if err := c2.configureBackintHandler(context.Background(), fs2); err != nil {
			t.Fatalf("non-root symlink edit failed: %v", err)
		}
		gotBytes, err = os.ReadFile(jsonFile)
		if err != nil || !strings.Contains(string(gotBytes), `"updated-via-symlink"`) {
			t.Errorf("symlink-edited json = (%q, %v), want bucket updated-via-symlink", string(gotBytes), err)
		}
	})
}
