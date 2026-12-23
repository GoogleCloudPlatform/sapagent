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

package performancediagnostics

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"flag"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/fsouza/fake-gcs-server/fakestorage"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/testing/protocmp"
	"github.com/shirou/gopsutil/v3/process"
	"github.com/google/subcommands"
	"github.com/GoogleCloudPlatform/sapagent/internal/onetime"
	"github.com/GoogleCloudPlatform/sapagent/internal/processmetrics/computeresources"
	"github.com/GoogleCloudPlatform/sapagent/internal/system"
	"github.com/GoogleCloudPlatform/sapagent/internal/utils/filesystem/fake"
	"github.com/GoogleCloudPlatform/sapagent/internal/utils/filesystem"
	"github.com/GoogleCloudPlatform/sapagent/internal/utils/zipper"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/commandlineexecutor"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/storage"

	tpb "google.golang.org/protobuf/types/known/timestamppb"
	wpb "google.golang.org/protobuf/types/known/wrapperspb"
	s "cloud.google.com/go/storage"
	clouddiscoveryfake "github.com/GoogleCloudPlatform/sapagent/internal/system/clouddiscovery/fake"
	bpb "github.com/GoogleCloudPlatform/sapagent/protos/backint"
	ipb "github.com/GoogleCloudPlatform/sapagent/protos/instanceinfo"
	sappb "github.com/GoogleCloudPlatform/sapagent/protos/sapapp"
	spb "github.com/GoogleCloudPlatform/workloadagentplatform/sharedprotos/system"
)

func TestMain(t *testing.M) {
	log.SetupLoggingForTest()
	os.Exit(t.Run())
}

const expectedCPUPercentage float64 = 46

var (
	fakeServer = fakestorage.NewServer([]fakestorage.Object{
		{
			ObjectAttrs: fakestorage.ObjectAttrs{
				BucketName: "test-bucket",
				Name:       "object.txt",
			},
			Content: []byte("test content"),
		},
		{
			ObjectAttrs: fakestorage.ObjectAttrs{
				BucketName: "test-bucket",
				// The backup object name is in the format <userID>/<fileName>/<externalBackupID>.bak
				Name: "test@TST/object.txt/12345.bak",
			},
			Content: []byte("test content"),
		},
	})
	defaultStorageClient = func(ctx context.Context, opts ...option.ClientOption) (*s.Client, error) {
		return fakeServer.Client(), nil
	}
	defaultCloudProperties = &ipb.CloudProperties{
		ProjectId:        "default-project",
		InstanceId:       "default-id",
		InstanceName:     "default-instance",
		Zone:             "default-zone",
		NumericProjectId: "13102003",
	}

	defaultOteLogger     = onetime.CreateOTELogger(false)
	defaultRunOpts       = onetime.CreateRunOptions(defaultCloudProperties, false)
	defaultAppsDiscovery = func(context.Context, system.SapSystemDiscoveryInterface) *sappb.SAPInstances {
		return &sappb.SAPInstances{
			Instances: []*sappb.SAPInstance{
				{
					Sapsid:         "test-hana-1",
					InstanceNumber: "001",
					Type:           sappb.InstanceType_HANA,
				},
				{
					Sapsid:         "test-hana-2",
					InstanceNumber: "002",
					Type:           sappb.InstanceType_HANA,
				},
			},
		}
	}

	defaultBackintFileJSON = `{
		"bucket": "test-bucket",
		"retries": 5,
		"parallel_streams": 2,
		"buffer_size_mb": 100,
		"encryption_key": "",
		"compress": false,
		"kms_key": "",
		"service_account_key": "",
		"rate_limit_mb": 0,
		"file_read_timeout_ms": 1000,
		"dump_data": false,
		"log_level": "INFO",
		"log_delay_sec": 3
	}
	`

	defaultMetrics = []*computeresources.Metric{
		{
			Value:     13.0,
			TimeStamp: &tpb.Timestamp{Seconds: 13102003, Nanos: 2003},
		},
		nil,
	}

	defaultTimeString = time.Unix(13102003, 2003).Format(timeStampFormat)
	defaultReport     = `

----	Process: 1455:hdbindexserver	----
| TimeStamp(HH:MM:SS)	 | ` + defaultTimeString + ` | -------- | 
| CPU(usage in percent)	 |  13.0000 | -------- | 
| Memory(VMS in MB)	 |  13.0000 | -------- | 
| Memory(RSS in MB)	 |  13.0000 | -------- | 
| Memory(Swap in MB)	 |  13.0000 | -------- | 
| IOPS(DeltaReads /s)	 |  13.0000 | -------- | 
| IOPS(DeltaWrites /s)	 |  13.0000 | -------- | `
)

type fakeBucketHandle struct {
	attrs *s.BucketAttrs
	err   error
}

type mockedZipper struct {
	fileInfoErr     error
	createHeaderErr error
}

type mockedWriter struct {
	err error
}

type mockedFileInfo struct {
	FileName    string
	FileSize    int64
	FileMode    fs.FileMode
	FileModTime time.Time
	Dir         bool
	System      any
}

func fakeExecForErr(ctx context.Context, p commandlineexecutor.Params) commandlineexecutor.Result {
	return commandlineexecutor.Result{ExitCode: 2, StdErr: "failure", Error: cmpopts.AnyError}
}

func fakeExecForSuccess(ctx context.Context, p commandlineexecutor.Params) commandlineexecutor.Result {
	return commandlineexecutor.Result{ExitCode: 0, StdErr: "success", Error: nil}
}

func (f *fakeBucketHandle) Attrs(ctx context.Context) (*s.BucketAttrs, error) {
	return f.attrs, f.err
}

func (w mockedWriter) Write([]byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	return 10, nil
}

func (mz mockedZipper) NewWriter(w io.Writer) *zip.Writer {
	return &zip.Writer{}
}

func (mz mockedZipper) FileInfoHeader(fi fs.FileInfo) (*zip.FileHeader, error) {
	if mz.fileInfoErr != nil {
		return nil, mz.fileInfoErr
	}
	return &zip.FileHeader{}, nil
}

func (mz mockedZipper) CreateHeader(w *zip.Writer, fh *zip.FileHeader) (io.Writer, error) {
	if mz.createHeaderErr != nil {
		return nil, mz.createHeaderErr
	}
	return mockedWriter{err: nil}, nil
}

func (mz mockedZipper) Close(w *zip.Writer) error {
	if w == nil {
		return cmpopts.AnyError
	}
	return nil
}

func (mfi mockedFileInfo) Name() string {
	return mfi.FileName
}

func (mfi mockedFileInfo) Size() int64 {
	return mfi.FileSize
}

func (mfi mockedFileInfo) Mode() fs.FileMode {
	return mfi.FileMode
}

func (mfi mockedFileInfo) ModTime() time.Time {
	return mfi.FileModTime
}

func (mfi mockedFileInfo) IsDir() bool {
	return mfi.Dir
}

func (mfi mockedFileInfo) Sys() any {
	return mfi.System
}

func (mfi mockedFileInfo) Write([]byte) (int, error) {
	return 0, nil
}

type fakeReadWriter struct {
	err error
}

func (f *fakeReadWriter) Upload(ctx context.Context) (int64, error) {
	return 0, f.err
}

func defaultParametersFile(t *testing.T) *os.File {
	filePath := t.TempDir() + "/parameters.json"
	f, err := os.Create(filePath)
	if err != nil {
		t.Fatalf("os.Create(%v) failed: %v", filePath, err)
	}
	f.WriteString(defaultBackintFileJSON)
	return f
}

func countMissedMetrics(metrics []*computeresources.Metric) int {
	var count int
	for _, metric := range metrics {
		if metric == nil {
			count++
		}
	}
	return count
}

type fakeUsageReader struct {
	wantErrMemoryUsage      error
	wantErrForCPUUsageStats error
	wantErrForIOPStats      error
}

func (ur fakeUsageReader) CPUPercentWithContext(ctx context.Context) (float64, error) {
	if ur.wantErrForCPUUsageStats != nil {
		return 0, ur.wantErrForCPUUsageStats
	}
	return expectedCPUPercentage * float64(runtime.NumCPU()), nil
}

func (ur fakeUsageReader) MemoryInfoWithContext(ctx context.Context) (*process.MemoryInfoStat, error) {
	if ur.wantErrMemoryUsage != nil {
		return nil, ur.wantErrMemoryUsage
	}
	op := &process.MemoryInfoStat{
		RSS:  2000000,
		VMS:  4000000,
		Swap: 6000000,
	}
	return op, nil
}

func (ur fakeUsageReader) IOCountersWithContext(ctx context.Context) (*process.IOCountersStat, error) {
	if ur.wantErrForIOPStats != nil {
		return nil, ur.wantErrForIOPStats
	}
	return &process.IOCountersStat{
		ReadBytes:  12000,
		WriteBytes: 24000,
	}, nil
}

func newProcessWithContextHelperTest(ctx context.Context, pid int32) (computeresources.UsageReader, error) {
	// treating 111 as the PID which results into errors
	if pid == 111 {
		return nil, errors.New("could not create new process")
	}
	if pid == 222 {
		return fakeUsageReader{wantErrForCPUUsageStats: errors.New("could not get CPU percentage stats")}, nil
	}
	if pid == 333 {
		return fakeUsageReader{wantErrMemoryUsage: errors.New("could not get memory usage stats")}, nil
	}
	if pid == 444 {
		return fakeUsageReader{wantErrForIOPStats: errors.New("could not get IOP stats")}, nil
	}
	return fakeUsageReader{}, nil
}

func fakeFileSystem(isValid bool) *fake.FileSystem {
	if isValid {
		return &fake.FileSystem{
			MkDirErr:              []error{nil},
			OpenFileResp:          []*os.File{&os.File{}, &os.File{}, &os.File{}, &os.File{}},
			OpenFileErr:           []error{nil, nil, nil, nil},
			WriteStringToFileResp: []int{0, 0, 0, 0},
			WriteStringToFileErr:  []error{nil, nil, nil, nil},
		}
	}

	return &fake.FileSystem{
		OpenErr:      []error{nil},
		OpenResp:     []*os.File{&os.File{}},
		CopyResp:     []int64{0},
		CopyErr:      []error{nil},
		OpenFileResp: []*os.File{{}},
		OpenFileErr:  []error{nil},
		MkDirErr:     []error{fmt.Errorf("error")},
	}
}

func TestExecute(t *testing.T) {
	tests := []struct {
		name string
		d    *Diagnose
		args []any
		want subcommands.ExitStatus
	}{
		{
			name: "FailLengthArgs",
			d:    &Diagnose{},
			want: subcommands.ExitUsageError,
			args: []any{},
		},
		{
			name: "FailAssertArgs",
			d:    &Diagnose{},
			want: subcommands.ExitUsageError,
			args: []any{
				"test",
				"test2",
				"test3",
			},
		},
		{
			name: "FailParseAndValidateConfig",
			d:    &Diagnose{},
			want: subcommands.ExitUsageError,
			args: []any{
				"test",
				log.Parameters{},
				defaultCloudProperties,
			},
		},
		{
			name: "SuccessForHelp",
			d: &Diagnose{
				help: true,
			},
			args: []any{
				"test",
				log.Parameters{},
				defaultCloudProperties,
			},
			want: subcommands.ExitSuccess,
		},
	}

	ctx := context.Background()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.d.Execute(ctx, &flag.FlagSet{Usage: func() { return }}, tc.args...)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Execute() returned an unexpected diff (-want +got): %v", diff)
			}
		})
	}
}

func TestSetFlags(t *testing.T) {
	c := &Diagnose{}
	fs := flag.NewFlagSet("flags", flag.ExitOnError)
	c.SetFlags(fs)

	flags := []string{
		"type", "test-bucket", "backint-config-file", "output-bucket", "output-file-name",
		"hyper-threading", "output-file-path", "frequency",
		"total-points", "fio-target-dir", "fio-file-size-gb", "fio-rate-limit",
		"allow-live-hana-io", "print-diff", "loglevel", "help", "h", "log-path",
	}
	for _, flag := range flags {
		got := fs.Lookup(flag)
		if got == nil {
			t.Errorf("SetFlags(%#v) flag not found: %s", fs, flag)
		}
	}
}

func TestValidateParams(t *testing.T) {
	tests := []struct {
		name                string
		d                   *Diagnose
		wantErr             bool
		wantFreq            int
		wantTotalDataPoints int
		wantFIOTargetDir    string
		wantFIOFileSizeGB   int
		wantFIORateLimit    string
	}{
		{
			name: "InvalidType",
			d: &Diagnose{
				Type: "nw",
			},
			wantErr: true,
		},
		{
			name: "NoParamFileAndTestBucket1",
			d: &Diagnose{
				Type: "all",
			},
			wantErr: true,
		},
		{
			name: "NoParamFileAndTestBucket2",
			d: &Diagnose{
				Type: "backup",
			},
			wantErr: true,
		},
		{
			name: "InvalidFrequencyApplyDefaults",
			d: &Diagnose{
				Type:      "compute",
				Frequency: minFrequency - 2,
			},
			wantFreq:            minFrequency,
			wantTotalDataPoints: defaultTotalDataPoints,
		},
		{
			name: "InvalidTotalDataPointsApplyDefaults",
			d: &Diagnose{
				Type:            "compute",
				Frequency:       minFrequency + 1,
				TotalDataPoints: minTotalDataPoints - 1,
			},
			wantFreq:            minFrequency + 1,
			wantTotalDataPoints: defaultTotalDataPoints,
		},
		{
			name: "InvalidFrequencyAndTotalDataPointsApplyDefaults",
			d: &Diagnose{
				Type:            "compute",
				Frequency:       minFrequency - 1,
				TotalDataPoints: minTotalDataPoints - 1,
			},
			wantFreq:            minFrequency,
			wantTotalDataPoints: defaultTotalDataPoints,
		},
		{
			name: "ValidFrequencyAndTotalDataPoints",
			d: &Diagnose{
				Type:            "compute",
				Frequency:       minFrequency + 1,
				TotalDataPoints: minTotalDataPoints + 1,
			},
			wantFreq:            minFrequency + 1,
			wantTotalDataPoints: minTotalDataPoints + 1,
		},
		{
			name: "ParamFilePresent",
			d: &Diagnose{
				Type:              "all",
				BackintConfigFile: "/tmp/param_file.txt",
				Frequency:         minFrequency + 2,
				TotalDataPoints:   minTotalDataPoints + 2,
			},
			wantFreq:            minFrequency + 2,
			wantTotalDataPoints: minTotalDataPoints + 2,
			wantFIOTargetDir:    defaultFIOTargetDir,
			wantFIOFileSizeGB:   defaultFIOFileSizeGB,
			wantFIORateLimit:    defaultFIORateLimit,
		},
		{
			name: "TestBucketPresent",
			d: &Diagnose{
				Type:            "all",
				TestBucket:      "test_bucket",
				Frequency:       minFrequency + 4,
				TotalDataPoints: minTotalDataPoints + 1,
			},
			wantFreq:            minFrequency + 4,
			wantTotalDataPoints: minTotalDataPoints + 1,
			wantFIOTargetDir:    defaultFIOTargetDir,
			wantFIOFileSizeGB:   defaultFIOFileSizeGB,
			wantFIORateLimit:    defaultFIORateLimit,
		},
		{
			name: "SuccessForIO",
			d: &Diagnose{
				Type:           "io",
				OutputFilePath: "/tmp/path.txt",
				OutputFileName: "test_bundle",
			},
			wantFIOTargetDir:  defaultFIOTargetDir,
			wantFIOFileSizeGB: defaultFIOFileSizeGB,
			wantFIORateLimit:  defaultFIORateLimit,
		},
		{
			name: "SuccessForBackupAndIO",
			d: &Diagnose{
				Type:           "backup,io",
				TestBucket:     "test_bucket",
				OutputFilePath: "/tmp/path.txt",
				OutputFileName: "test_bundle",
			},
			wantFIOTargetDir:  defaultFIOTargetDir,
			wantFIOFileSizeGB: defaultFIOFileSizeGB,
			wantFIORateLimit:  defaultFIORateLimit,
		},
		{
			name: "SuccessForCompute",
			d: &Diagnose{
				Type:            "compute",
				Frequency:       minFrequency + 1,
				TotalDataPoints: minTotalDataPoints + 1,
			},
			wantFreq:            minFrequency + 1,
			wantTotalDataPoints: minTotalDataPoints + 1,
		},
		{
			name: "NegativeFIOFileSizeGB",
			d: &Diagnose{
				Type:          "io",
				FIOFileSizeGB: -1,
			},
			wantErr: true,
		},
		{
			name: "OverflowFIOFileSizeGB",
			d: &Diagnose{
				Type:          "io",
				FIOFileSizeGB: 17179869184,
			},
			wantErr: true,
		},
		{
			name: "InvalidFIORateLimit",
			d: &Diagnose{
				Type:         "io",
				FIORateLimit: "250m --rw=write",
			},
			wantErr: true,
		},
		{
			name: "InvalidFIOTargetDirColon",
			d: &Diagnose{
				Type:         "io",
				FIOTargetDir: "/mnt/a:b",
			},
			wantErr: true,
		},
		{
			name: "ValidFIOFlagsUnlimitedRate",
			d: &Diagnose{
				Type:          "io",
				FIOTargetDir:  "/mnt/scratch",
				FIOFileSizeGB: 25,
				FIORateLimit:  "0",
			},
			wantFIOTargetDir:  "/mnt/scratch",
			wantFIOFileSizeGB: 25,
			wantFIORateLimit:  "0",
		},
	}

	ctx := context.Background()
	for _, tc := range tests {
		tc.d.oteLogger = defaultOteLogger
		t.Run(tc.name, func(t *testing.T) {
			err := tc.d.validateParams(ctx)
			gotErr := err != nil
			if gotErr != tc.wantErr {
				t.Errorf("validateParams(ctx) = %v, want error presence = %v", err, tc.wantErr)
			}
			if !gotErr && tc.d.Frequency != tc.wantFreq {
				t.Errorf("validateParams(ctx), got frequency = %v, want = %v", tc.d.Frequency, tc.wantFreq)
			}
			if !gotErr && tc.d.TotalDataPoints != tc.wantTotalDataPoints {
				t.Errorf("validateParams(ctx), got total data points = %v, want = %v", tc.d.TotalDataPoints, tc.wantTotalDataPoints)
			}
			if !gotErr && tc.d.FIOTargetDir != tc.wantFIOTargetDir {
				t.Errorf("validateParams(ctx) FIOTargetDir = %q, want %q", tc.d.FIOTargetDir, tc.wantFIOTargetDir)
			}
			if !gotErr && tc.d.FIOFileSizeGB != tc.wantFIOFileSizeGB {
				t.Errorf("validateParams(ctx) FIOFileSizeGB = %d, want %d", tc.d.FIOFileSizeGB, tc.wantFIOFileSizeGB)
			}
			if !gotErr && tc.d.FIORateLimit != tc.wantFIORateLimit {
				t.Errorf("validateParams(ctx) FIORateLimit = %q, want %q", tc.d.FIORateLimit, tc.wantFIORateLimit)
			}
		})
	}
}

func TestListOperations(t *testing.T) {
	tests := []struct {
		name       string
		operations []string
		want       map[string]struct{}
	}{
		{
			name:       "InvalidOpPresent",
			operations: []string{"backup", " nw"},
			want: map[string]struct{}{
				"backup": {},
			},
		},
		{
			name:       "AllPresent",
			operations: []string{"all", "backup", "io"},
			want: map[string]struct{}{
				"all": {},
			},
		},
		{
			name:       "AllAbsent",
			operations: []string{"backup", "io"},
			want: map[string]struct{}{
				"backup": {},
				"io":     {},
			},
		},
		{
			name:       "Spaces",
			operations: []string{" backup  ", "  io"},
			want: map[string]struct{}{
				"backup": {},
				"io":     {},
			},
		},
		{
			name:       "DuplicateOps",
			operations: []string{"backup", "backup", "io", "io", " io"},
			want: map[string]struct{}{
				"backup": {},
				"io":     {},
			},
		},
	}

	ctx := context.Background()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := listOperations(ctx, tc.operations)
			if diff := cmp.Diff(tc.want, got, cmpopts.SortMaps(func(a, b string) bool { return a < b })); diff != "" {
				t.Errorf("listOperations(%v) returned an unexpected diff (-want +got): %v", tc.operations, diff)
			}
		})
	}
}

func TestCheckRetention(t *testing.T) {
	tests := []struct {
		name    string
		d       *Diagnose
		client  storage.Client
		ctb     connectToBucket
		config  *bpb.BackintConfiguration
		wantErr error
	}{
		{
			name:    "NoBucket",
			d:       &Diagnose{},
			config:  &bpb.BackintConfiguration{},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "ErrorConnectingToBucket",
			d: &Diagnose{
				TestBucket: "test-bucket-1",
			},
			config: &bpb.BackintConfiguration{
				Bucket: "test-bucket",
			},
			ctb: func(ctx context.Context, p *storage.ConnectParameters) (attributes, bool) {
				return nil, false
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "ConfigBucketHasRetention",
			d:    &Diagnose{},
			config: &bpb.BackintConfiguration{
				Bucket: "test-bucket",
			},
			ctb: func(ctx context.Context, p *storage.ConnectParameters) (attributes, bool) {
				fbh := &fakeBucketHandle{
					attrs: &s.BucketAttrs{
						Name: "test-bucket",
						RetentionPolicy: &s.RetentionPolicy{
							RetentionPeriod: time.Nanosecond,
						},
					},
				}
				return fbh, true
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "TestBucketPresentHasNoRetention",
			d: &Diagnose{
				TestBucket: "test-bucket-1",
			},
			config: &bpb.BackintConfiguration{
				Bucket: "test-bucket",
			},
			ctb: func(ctx context.Context, p *storage.ConnectParameters) (attributes, bool) {
				fbh := &fakeBucketHandle{
					attrs: &s.BucketAttrs{
						Name: "test-bucket-1",
					},
				}
				return fbh, true
			},
			wantErr: nil,
		},
		{
			name: "TestBucketPresentHasRetention",
			d: &Diagnose{
				TestBucket: "test-bucket-1",
			},
			config: &bpb.BackintConfiguration{
				Bucket: "test-bucket",
			},
			ctb: func(ctx context.Context, p *storage.ConnectParameters) (attributes, bool) {
				fbh := &fakeBucketHandle{
					attrs: &s.BucketAttrs{
						Name: "test-bucket-1",
						RetentionPolicy: &s.RetentionPolicy{
							RetentionPeriod: time.Nanosecond,
						},
					},
				}
				return fbh, true
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "NoRetention1",
			d: &Diagnose{
				BackintConfigFile: "/tmp/param_file.json",
			},
			config: &bpb.BackintConfiguration{
				Bucket: "test-bucket",
			},
			ctb: func(ctx context.Context, p *storage.ConnectParameters) (attributes, bool) {
				fbh := &fakeBucketHandle{
					attrs: &s.BucketAttrs{
						Name: "test-bucket",
					},
				}
				return fbh, true
			},
			wantErr: nil,
		},
		{
			name: "NoRetention2",
			d: &Diagnose{
				BackintConfigFile: "/tmp/param_file.json",
				TestBucket:        "test-bucket-1",
			},
			config: &bpb.BackintConfiguration{
				Bucket: "test-bucket",
			},
			ctb: func(ctx context.Context, p *storage.ConnectParameters) (attributes, bool) {
				fbh := &fakeBucketHandle{
					attrs: &s.BucketAttrs{
						Name: "test-bucket",
					},
				}
				return fbh, true
			},
			wantErr: nil,
		},
	}

	ctx := context.Background()

	for _, tc := range tests {
		tc.d.oteLogger = defaultOteLogger
		t.Run(tc.name, func(t *testing.T) {
			gotErr := tc.d.checkRetention(ctx, tc.client, tc.ctb, tc.config)
			if diff := cmp.Diff(gotErr, tc.wantErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("checkRetention(%v, %v, %v) returned error: %v, want error: %v", tc.client, tc.ctb, tc.config, gotErr, tc.wantErr)
			}
		})
	}
}

func TestAddToBundle(t *testing.T) {
	tests := []struct {
		name    string
		paths   []moveFiles
		fs      filesystem.FileSystem
		wantErr error
	}{
		{
			name:    "Empty",
			wantErr: nil,
		},
		{
			name: "InvalidPaths",
			paths: []moveFiles{
				{
					oldPath: "/tmp/old_path",
				},
				{
					newPath: "/tmp/new_path",
				},
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "ValidPaths",
			paths: []moveFiles{
				{
					oldPath: "/tmp/old/path.txt",
					newPath: "/tmp/new/path.txt",
				},
			},
			fs:      filesystem.Helper{},
			wantErr: nil,
		},
	}

	ctx := context.Background()
	if err := os.MkdirAll("/tmp/old", 0777); err != nil {
		fmt.Printf("os.MkdirAll(%s, 0777) failed: %v", "/tmp/old", err)
	}
	if err := os.MkdirAll("/tmp/new", 0777); err != nil {
		fmt.Printf("os.MkdirAll(%s, 0777) failed: %v", "/tmp/new", err)
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, path := range tc.paths {
				if path.oldPath == "" || path.newPath == "" {
					continue
				}
				if _, err := tc.fs.Create(path.oldPath); err != nil {
					fmt.Printf("tc.fs.Create(%s) failed, failed to create temp file at oldPath: %v", path.oldPath, err)
				}
			}
			d := &Diagnose{
				oteLogger: defaultOteLogger,
			}
			gotErr := d.addToBundle(ctx, tc.paths, tc.fs)
			if diff := cmp.Diff(gotErr, tc.wantErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("addToBundle(%v, %v) returned error: %v, want error: %v", tc.paths, tc.fs, gotErr, tc.wantErr)
			}

			for _, path := range tc.paths {
				if path.oldPath == "" || path.newPath == "" {
					continue
				}
				fi, err := tc.fs.Stat(path.newPath)
				if os.IsNotExist(err) {
					t.Errorf("addToBundle(%v, %v) did not create new file: %s", tc.paths, tc.fs, path.newPath)
				} else if err == nil && fi.Mode().Perm() != 0600 {
					t.Errorf("addToBundle(%v, %v) created %s with mode %04o, want 0600", tc.paths, tc.fs, path.newPath, fi.Mode().Perm())
				}
			}
		})
	}
}

func TestGetParamFileName(t *testing.T) {
	tests := []struct {
		name string
		d    *Diagnose
		want string
	}{
		{
			name: "Empty",
			d:    &Diagnose{},
		},
		{
			name: "SampleParamFile1",
			d: &Diagnose{
				BackintConfigFile: "/tmp/sample_param_file.txt",
			},
			want: "sample_param_file.txt",
		},
		{
			name: "SampleParamFile2",
			d: &Diagnose{
				BackintConfigFile: "sample_param_file.txt",
			},
			want: "sample_param_file.txt",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := test.d.getParamFileName()
			if got != test.want {
				t.Errorf("getParamFileName(%#v) = %s, want %s", test.d, got, test.want)
			}
		})
	}
}

func TestSetBackintConfig(t *testing.T) {
	tests := []struct {
		name       string
		d          *Diagnose
		read       ReadConfigFile
		wantConfig *bpb.BackintConfiguration
		wantErr    error
	}{
		{
			name: "NoTestBucketAndParamFileProvided",
			d:    &Diagnose{},
			read: func(string) ([]byte, error) {
				return []byte{}, nil
			},
			wantConfig: nil,
			wantErr:    cmpopts.AnyError,
		},
		{
			name: "TestBucketError",
			d: &Diagnose{
				TestBucket:        "test_bucket-2",
				BackintConfigFile: "/tmp/param_file.json",
			},
			read: func(string) ([]byte, error) {
				return []byte{}, fmt.Errorf("error")
			},
			wantConfig: nil,
			wantErr:    cmpopts.AnyError,
		},
		{
			name: "UnmarshalError",
			d: &Diagnose{
				BackintConfigFile: "/tmp/param_file.json",
			},
			read: func(string) ([]byte, error) {
				return []byte{}, fmt.Errorf("error")
			},
			wantConfig: nil,
			wantErr:    cmpopts.AnyError,
		},
		{
			name: "EmptyConfigWithNoTestBucket",
			d: &Diagnose{
				BackintConfigFile: "/tmp/param_file.json",
			},
			read: func(string) ([]byte, error) {
				return []byte{}, nil
			},
			wantConfig: nil,
			wantErr:    cmpopts.AnyError,
		},
		{
			name: "MalformedConfig",
			d: &Diagnose{
				BackintConfigFile: "/tmp/param_file.json",
			},
			read: func(string) ([]byte, error) {
				fileContent := `{"test_bucket": "test_bucket", "enc": "true"}`
				return []byte(fileContent), nil
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "ValidConfig",
			d: &Diagnose{
				BackintConfigFile: "/tmp/param_file.json",
			},
			read: func(string) ([]byte, error) {
				fileContent := `{"bucket": "test_bucket", "threads": 64}`
				return []byte(fileContent), nil
			},
			wantConfig: &bpb.BackintConfiguration{
				Bucket:                  "test_bucket",
				BufferSizeMb:            100,
				FileReadTimeoutMs:       60000,
				InputFile:               "/dev/stdin",
				LogToCloud:              &wpb.BoolValue{Value: true},
				LogLevel:                bpb.LogLevel_INFO,
				OutputFile:              "backup/backint-output.log",
				ParallelStreams:         1,
				Retries:                 5,
				SendMetricsToMonitoring: &wpb.BoolValue{Value: true},
				DiagnoseFileMaxSizeGb:   1,
				Threads:                 64,
			},
		},
	}

	ctx := context.Background()

	fs := &fake.FileSystem{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.d.setBackintConfig(ctx, fs, tc.read)
			if diff := cmp.Diff(tc.wantConfig, got, protocmp.Transform()); diff != "" {
				t.Errorf("unmarshalBackintConfig(%v) returned an unexpected diff (-want +got): %v", tc.read, diff)
			}
			if diff := cmp.Diff(err, tc.wantErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unmarshalBackintConfig(%v) returned an unexpected error: %v", tc.read, err)
			}
		})
	}
}

func TestCreateTempParamFile(t *testing.T) {
	tests := []struct {
		name       string
		d          *Diagnose
		fs         filesystem.FileSystem
		read       ReadConfigFile
		wantConfig *bpb.BackintConfiguration
		wantErr    error
	}{
		{
			name: "unmarshalBackintError",
			d: &Diagnose{
				TestBucket:        "test_bucket-2",
				BackintConfigFile: "/tmp/param_file.json",
			},
			read: func(string) ([]byte, error) {
				return nil, fmt.Errorf("error")
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "createError",
			d: &Diagnose{
				TestBucket:        "test_bucket-2",
				BackintConfigFile: "/tmp/param_file.json",
			},
			read: func(string) ([]byte, error) {
				fileContent := `{"bucket": "test_bucket"}`
				return []byte(fileContent), nil
			},
			fs: &fake.FileSystem{
				OpenFileResp: []*os.File{nil},
				OpenFileErr:  []error{fmt.Errorf("error")},
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "Success",
			d: &Diagnose{
				TestBucket:        "test_bucket-2",
				BackintConfigFile: "/tmp/param_file.json",
				OutputFilePath:    os.TempDir(),
			},
			read: func(string) ([]byte, error) {
				fileContent := `{"bucket": "test_bucket"}`
				return []byte(fileContent), nil
			},
			fs: filesystem.Helper{},
			wantConfig: &bpb.BackintConfiguration{
				Bucket: "test_bucket-2",
			},
			wantErr: nil,
		},
		{
			name: "SuccessWithEmptyConfig",
			d: &Diagnose{
				TestBucket:        "test_bucket-2",
				BackintConfigFile: "/tmp/param_file.txt",
				OutputFilePath:    os.TempDir(),
			},
			read: func(string) ([]byte, error) {
				return []byte{}, nil
			},
			fs: filesystem.Helper{},
			wantConfig: &bpb.BackintConfiguration{
				Bucket: "test_bucket-2",
			},
			wantErr: nil,
		},
		{
			name: "SuccessWithEmptyParamFile",
			d: &Diagnose{
				TestBucket:     "test_bucket-2",
				OutputFilePath: os.TempDir(),
			},
			read: func(string) ([]byte, error) {
				return []byte{}, nil
			},
			fs: filesystem.Helper{},
			wantConfig: &bpb.BackintConfiguration{
				Bucket: "test_bucket-2",
			},
			wantErr: nil,
		},
	}

	// Creating a backup directory for SuccessWithEmptyParamFile testcase.
	if err := os.MkdirAll(path.Join(os.TempDir(), "backup"), 0777); err != nil {
		t.Fatalf("os.MkdirAll(%v, 0777) returned an unexpected error: %v", os.TempDir(), err)
	}
	ctx := context.Background()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotErr := tc.d.createTempParamFile(ctx, tc.fs, tc.read)
			if diff := cmp.Diff(gotErr, tc.wantErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("createTempParamFile(%v, %v) returned an unexpected error: %v", tc.fs, tc.read, gotErr)
			}

			if tc.wantConfig != nil {
				got, err := tc.d.unmarshalBackintConfig(ctx, os.ReadFile)
				if err != nil {
					t.Errorf("unmarshalBackintConfig(%v, %v) returned an unexpected error: %v", tc.fs, tc.read, err)
				}
				if diff := cmp.Diff(tc.wantConfig, got, protocmp.Transform()); diff != "" {
					t.Errorf("unmarshalBackintConfig(%v, %v) returned an unexpected diff (-want +got): %v", tc.fs, tc.read, diff)
				}
			}
		})
	}
}

func TestUnmarshalBackintConfig(t *testing.T) {
	tests := []struct {
		name       string
		d          *Diagnose
		read       ReadConfigFile
		wantConfig *bpb.BackintConfiguration
		wantErr    error
	}{
		{
			name: "NoParamFile",
			d:    &Diagnose{},
			read: func(string) ([]byte, error) {
				return nil, nil
			},
			wantConfig: nil,
		},
		{
			name: "ErrorRead",
			d: &Diagnose{
				BackintConfigFile: "/tmp/param_file.json",
			},
			read: func(string) ([]byte, error) {
				return nil, fmt.Errorf("error")
			},
			wantConfig: nil,
			wantErr:    cmpopts.AnyError,
		},
		{
			name: "EmptyParamFile",
			d: &Diagnose{
				BackintConfigFile: "/tmp/param_file.json",
			},
			read: func(string) ([]byte, error) {
				return []byte{}, nil
			},
			wantConfig: nil,
			wantErr:    nil,
		},
		{
			name: "ErrorUnmarshal",
			d: &Diagnose{
				BackintConfigFile: "/tmp/param_file.json",
			},
			read: func(string) ([]byte, error) {
				fileContent := `{"test_bucket": "test_bucket", "enc": "true"}`
				return []byte(fileContent), nil
			},
			wantConfig: nil,
			wantErr:    cmpopts.AnyError,
		},
		{
			name: "ValidConfig",
			d: &Diagnose{
				BackintConfigFile: "/tmp/param_file.json",
			},
			read: func(string) ([]byte, error) {
				fileContent := `{"bucket": "test_bucket"}`
				return []byte(fileContent), nil
			},
			wantConfig: &bpb.BackintConfiguration{
				Bucket: "test_bucket",
			},
			wantErr: nil,
		},
	}

	ctx := context.Background()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.d.unmarshalBackintConfig(ctx, tc.read)
			if diff := cmp.Diff(tc.wantConfig, got, protocmp.Transform()); diff != "" {
				t.Errorf("unmarshalBackintConfig(%v) returned an unexpected diff (-want +got): %v", tc.read, diff)
			}
			if diff := cmp.Diff(err, tc.wantErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unmarshalBackintConfig(%v) returned an unexpected error: %v", tc.read, err)
			}
		})
	}
}

func TestRunPerfDiag(t *testing.T) {
	tests := []struct {
		name       string
		d          *Diagnose
		opts       *options
		wantErrCnt int
	}{
		{
			name: "TestBucketFromFlag",
			d: &Diagnose{
				TestBucket: "test_bucket",
			},
			opts: &options{
				exec: fakeExecForSuccess,
			},
			wantErrCnt: 0,
		},
		{
			name: "TestBucketFromParamFile",
			d: &Diagnose{
				BackintConfigFile: "/tmp/param_file.json",
			},
			opts: &options{
				config: &bpb.BackintConfiguration{
					Bucket: "test_bucket",
				},
				exec: fakeExecForSuccess,
			},
			wantErrCnt: 0,
		},
		{
			name: "ErrorInCommandExecution",
			d: &Diagnose{
				BackintConfigFile: "/tmp/param_file.json",
			},
			opts: &options{
				config: &bpb.BackintConfiguration{
					Bucket: "test_bucket",
				},
				exec: fakeExecForErr,
			},
			wantErrCnt: 4,
		},
	}

	ctx := context.Background()

	for _, tc := range tests {
		tc.d.oteLogger = defaultOteLogger
		t.Run(tc.name, func(t *testing.T) {
			got := tc.d.runPerfDiag(ctx, tc.opts)
			if len(got) != tc.wantErrCnt {
				t.Errorf("runPerfDiag(%v) returned an unexpected diff (-want +got): %d, %d", tc.opts, tc.wantErrCnt, got)
			}
		})
	}
}

type fakeFIOTargetDir struct {
	availBytes   uint64
	totalBytes   uint64
	diskSpaceErr error
	leafUID      uint32
	leafGID      uint32
	tempDir      string
	createErr    error
	cleanupErr   error
	cleanupCount int
	closed       bool
}

func (f *fakeFIOTargetDir) Owner() (uint32, uint32) {
	return f.leafUID, f.leafGID
}

func (f *fakeFIOTargetDir) DiskSpace() (uint64, uint64, error) {
	return f.availBytes, f.totalBytes, f.diskSpaceErr
}

func (f *fakeFIOTargetDir) CreateTempDir() (string, func() error, error) {
	if f.createErr != nil {
		return "", nil, f.createErr
	}
	return f.tempDir, func() error {
		f.cleanupCount++
		return f.cleanupErr
	}, nil
}

func (f *fakeFIOTargetDir) Close() error {
	f.closed = true
	return nil
}

func newFIOFakeFS() *fake.FileSystem {
	return &fake.FileSystem{
		MkDirErr:              []error{nil},
		OpenFileResp:          []*os.File{{}, {}, {}, {}},
		OpenFileErr:           []error{nil, nil, nil, nil},
		WriteStringToFileResp: []int{0, 0, 0, 0},
		WriteStringToFileErr:  []error{nil, nil, nil, nil},
	}
}

func TestIsLiveHANAPath(t *testing.T) {
	tests := []struct {
		dir  string
		want bool
	}{
		{"/hana/data", true},
		{"/hana/data/PRD/mnt00001", true},
		{"/hana/log/PRD", true},
		{"/hana/shared", true},
		{"/hana/data2", false},
		{"/mnt/scratch", false},
	}
	for _, tc := range tests {
		if got := isLiveHANAPath(tc.dir); got != tc.want {
			t.Errorf("isLiveHANAPath(%q) = %v, want %v", tc.dir, got, tc.want)
		}
	}
}

func TestCheckFIODiskSpace(t *testing.T) {
	tests := []struct {
		name       string
		fileSizeGB int
		availBytes uint64
		totalBytes uint64
		statErr    error
		wantErr    bool
	}{
		{name: "sufficient_space", fileSizeGB: 10, availBytes: 35 * bytesPerGiB, totalBytes: 50 * bytesPerGiB},
		{name: "below_20gib_floor", fileSizeGB: 10, availBytes: 29 * bytesPerGiB, totalBytes: 50 * bytesPerGiB, wantErr: true},
		{name: "below_20_percent_margin", fileSizeGB: 10, availBytes: 150 * bytesPerGiB, totalBytes: 1000 * bytesPerGiB, wantErr: true},
		{name: "avail_less_than_file_size", fileSizeGB: 100, availBytes: 50 * bytesPerGiB, totalBytes: 500 * bytesPerGiB, wantErr: true},
		{name: "overflow_file_size_rejected", fileSizeGB: 17179869184, availBytes: 500 * bytesPerGiB, totalBytes: 1000 * bytesPerGiB, wantErr: true},
		{name: "statfs_error", fileSizeGB: 10, statErr: errors.New("statfs failed"), wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			diskSpace := func() (uint64, uint64, error) {
				return tc.availBytes, tc.totalBytes, tc.statErr
			}
			err := checkFIODiskSpace("/hana/data", tc.fileSizeGB, diskSpace)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("checkFIODiskSpace(%q, %d) error = %v, want error = %v", "/hana/data", tc.fileSizeGB, err, tc.wantErr)
			}
		})
	}
}

func TestRunFIOCommands(t *testing.T) {
	const fakeTempDir = "/mnt/scratch/.google-cloud-sap-agent-fio-test"
	passthroughSymlinks := func(p string) (string, error) { return p, nil }
	newDefaultTarget := func() *fakeFIOTargetDir {
		return &fakeFIOTargetDir{
			availBytes: 500 * bytesPerGiB,
			totalBytes: 1000 * bytesPerGiB,
			tempDir:    fakeTempDir,
		}
	}

	tests := []struct {
		name             string
		d                *Diagnose
		explicitIO       bool
		euid             int
		exec             commandlineexecutor.Execute
		fs               *fake.FileSystem
		openTargetErr    error
		targetDir        *fakeFIOTargetDir
		evalSymlinks     func(string) (string, error)
		wantErrCount     int
		wantExecCalls    int
		wantExecutable   string
		wantUser         string
		wantCleanupCalls int
		wantRateArg      string
		wantFileSizeArg  string
		wantFilenameArg  string
		lookupUID        func(string) (*user.User, error)
	}{
		{
			name:          "live_hana_blocked_explicit_io",
			d:             &Diagnose{FIOTargetDir: "/hana/data"},
			explicitIO:    true,
			exec:          fakeExecForSuccess,
			fs:            newFIOFakeFS(),
			evalSymlinks:  passthroughSymlinks,
			wantErrCount:  1,
			wantExecCalls: 0,
		},
		{
			name:          "live_hana_skipped_for_all",
			d:             &Diagnose{FIOTargetDir: "/hana/data"},
			explicitIO:    false,
			exec:          fakeExecForSuccess,
			fs:            newFIOFakeFS(),
			evalSymlinks:  passthroughSymlinks,
			wantErrCount:  0,
			wantExecCalls: 0,
		},
		{
			name:          "symlink_to_live_hana_blocked",
			d:             &Diagnose{FIOTargetDir: "/tmp/link"},
			explicitIO:    true,
			exec:          fakeExecForSuccess,
			fs:            newFIOFakeFS(),
			evalSymlinks:  func(string) (string, error) { return "/hana/data/PRD", nil },
			wantErrCount:  1,
			wantExecCalls: 0,
		},
		{
			name:          "unsafe_target_dir_rejected",
			d:             &Diagnose{FIOTargetDir: "/mnt/unsafe"},
			explicitIO:    true,
			exec:          fakeExecForSuccess,
			fs:            newFIOFakeFS(),
			openTargetErr: errors.New("world-writable without sticky bit"),
			evalSymlinks:  passthroughSymlinks,
			wantErrCount:  1,
			wantExecCalls: 0,
		},
		{
			name:       "insufficient_disk_space_aborts",
			d:          &Diagnose{FIOTargetDir: "/hana/data", FIOFileSizeGB: 100, AllowLiveHANAIO: true},
			explicitIO: true,
			exec:       fakeExecForSuccess,
			fs:         newFIOFakeFS(),
			targetDir: &fakeFIOTargetDir{
				availBytes: 105 * bytesPerGiB,
				totalBytes: 500 * bytesPerGiB,
				tempDir:    fakeTempDir,
			},
			evalSymlinks:  passthroughSymlinks,
			wantErrCount:  1,
			wantExecCalls: 0,
		},
		{
			name:             "fio_error_still_cleans_up",
			d:                &Diagnose{FIOTargetDir: "/mnt/scratch"},
			explicitIO:       true,
			euid:             0,
			exec:             fakeExecForErr,
			fs:               &fake.FileSystem{MkDirErr: []error{nil}},
			evalSymlinks:     passthroughSymlinks,
			wantErrCount:     4,
			wantExecCalls:    4,
			wantExecutable:   "fio",
			wantCleanupCalls: 1,
			wantRateArg:      "--rate=250m",
			wantFileSizeArg:  "--filesize=10G",
			wantFilenameArg:  "--filename=" + filepath.Join(fakeTempDir, "testfile"),
		},
		{
			name:       "cleanup_failure_returns_error",
			d:          &Diagnose{FIOTargetDir: "/mnt/scratch"},
			explicitIO: true,
			euid:       0,
			exec:       fakeExecForSuccess,
			fs:         newFIOFakeFS(),
			targetDir: &fakeFIOTargetDir{
				availBytes: 500 * bytesPerGiB,
				totalBytes: 1000 * bytesPerGiB,
				tempDir:    fakeTempDir,
				cleanupErr: errors.New("permission denied"),
			},
			evalSymlinks:     passthroughSymlinks,
			wantErrCount:     1,
			wantExecCalls:    4,
			wantExecutable:   "fio",
			wantCleanupCalls: 1,
			wantRateArg:      "--rate=250m",
			wantFileSizeArg:  "--filesize=10G",
			wantFilenameArg:  "--filename=" + filepath.Join(fakeTempDir, "testfile"),
		},
		{
			name:             "root_live_hana_opt_in_throttled",
			d:                &Diagnose{FIOTargetDir: "/hana/data", FIOFileSizeGB: 10, FIORateLimit: "250m", AllowLiveHANAIO: true},
			explicitIO:       true,
			euid:             0,
			exec:             fakeExecForSuccess,
			fs:               newFIOFakeFS(),
			evalSymlinks:     passthroughSymlinks,
			wantErrCount:     0,
			wantExecCalls:    4,
			wantExecutable:   "fio",
			wantCleanupCalls: 1,
			wantRateArg:      "--rate=250m",
			wantFileSizeArg:  "--filesize=10G",
			wantFilenameArg:  "--filename=" + filepath.Join(fakeTempDir, "testfile"),
		},
		{
			name:       "root_drops_privileges_for_non_root_hana_leaf",
			d:          &Diagnose{FIOTargetDir: "/hana/data", FIOFileSizeGB: 10, FIORateLimit: "250m", AllowLiveHANAIO: true},
			explicitIO: true,
			euid:       0,
			exec:       fakeExecForSuccess,
			fs:         newFIOFakeFS(),
			targetDir: &fakeFIOTargetDir{
				availBytes: 500 * bytesPerGiB,
				totalBytes: 1000 * bytesPerGiB,
				leafUID:    1001,
				leafGID:    1001,
				tempDir:    fakeTempDir,
			},
			lookupUID:        func(uid string) (*user.User, error) { return &user.User{Uid: uid, Username: "hdbadm"}, nil },
			evalSymlinks:     passthroughSymlinks,
			wantErrCount:     0,
			wantExecCalls:    4,
			wantExecutable:   "fio",
			wantUser:         "hdbadm",
			wantCleanupCalls: 1,
			wantRateArg:      "--rate=250m",
			wantFileSizeArg:  "--filesize=10G",
			wantFilenameArg:  "--filename=" + filepath.Join(fakeTempDir, "testfile"),
		},
		{
			name:       "root_aborts_if_non_root_leaf_owner_unresolvable",
			d:          &Diagnose{FIOTargetDir: "/hana/data", AllowLiveHANAIO: true},
			explicitIO: true,
			euid:       0,
			exec:       fakeExecForErr,
			fs:         newFIOFakeFS(),
			targetDir: &fakeFIOTargetDir{
				availBytes: 500 * bytesPerGiB,
				totalBytes: 1000 * bytesPerGiB,
				leafUID:    1001,
				leafGID:    1001,
				tempDir:    fakeTempDir,
			},
			lookupUID:     func(string) (*user.User, error) { return nil, errors.New("unknown uid") },
			evalSymlinks:  passthroughSymlinks,
			wantErrCount:  1,
			wantExecCalls: 1, // getent fallback attempt
		},
		{
			name:             "non_root_uses_sudo_unlimited_rate",
			d:                &Diagnose{FIOTargetDir: "/mnt/scratch", FIOFileSizeGB: 25, FIORateLimit: "0"},
			explicitIO:       true,
			euid:             1000,
			exec:             fakeExecForSuccess,
			fs:               newFIOFakeFS(),
			evalSymlinks:     passthroughSymlinks,
			wantErrCount:     0,
			wantExecCalls:    4,
			wantExecutable:   "sudo",
			wantCleanupCalls: 1,
			wantRateArg:      "",
			wantFileSizeArg:  "--filesize=25G",
			wantFilenameArg:  "--filename=" + filepath.Join(fakeTempDir, "testfile"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			target := tc.targetDir
			if target == nil {
				target = newDefaultTarget()
			}
			var recordedParams []commandlineexecutor.Params
			var openedTarget bool
			opts := &options{
				exec: func(ctx context.Context, p commandlineexecutor.Params) commandlineexecutor.Result {
					recordedParams = append(recordedParams, p)
					return tc.exec(ctx, p)
				},
				fs:           tc.fs,
				evalSymlinks: tc.evalSymlinks,
				geteuid:      func() int { return tc.euid },
				lookupUID:    tc.lookupUID,
				openFIOTargetDir: func(string, bool) (fioTargetDir, error) {
					if tc.openTargetErr != nil {
						return nil, tc.openTargetErr
					}
					openedTarget = true
					return target, nil
				},
			}
			tc.d.oteLogger = defaultOteLogger
			got := tc.d.runFIOCommands(t.Context(), opts, tc.explicitIO)
			if len(got) != tc.wantErrCount {
				t.Errorf("runFIOCommands(explicitIO=%v) error count = %d (errors: %v), want %d", tc.explicitIO, len(got), got, tc.wantErrCount)
			}
			if len(recordedParams) != tc.wantExecCalls {
				t.Errorf("runFIOCommands(explicitIO=%v) exec calls = %d, want %d", tc.explicitIO, len(recordedParams), tc.wantExecCalls)
			}
			if target.cleanupCount != tc.wantCleanupCalls {
				t.Errorf("runFIOCommands(explicitIO=%v) cleanup calls = %d, want %d", tc.explicitIO, target.cleanupCount, tc.wantCleanupCalls)
			}
			if openedTarget && !target.closed {
				t.Errorf("runFIOCommands(explicitIO=%v) did not close target directory handle", tc.explicitIO)
			}
			for i, p := range recordedParams {
				if p.Executable == "getent" {
					continue
				}
				if p.Executable != tc.wantExecutable {
					t.Errorf("runFIOCommands(explicitIO=%v) exec call %d Executable = %q, want %q", tc.explicitIO, i, p.Executable, tc.wantExecutable)
				}
				if p.User != tc.wantUser {
					t.Errorf("runFIOCommands(explicitIO=%v) exec call %d User = %q, want %q", tc.explicitIO, i, p.User, tc.wantUser)
				}
				if p.ArgsToSplit != "" {
					t.Errorf("runFIOCommands(explicitIO=%v) exec call %d ArgsToSplit = %q, want empty", tc.explicitIO, i, p.ArgsToSplit)
				}
				if !slices.Contains(p.Args, tc.wantFilenameArg) || !slices.Contains(p.Args, tc.wantFileSizeArg) {
					t.Errorf("runFIOCommands(explicitIO=%v) exec call %d Args = %v, want %q and %q", tc.explicitIO, i, p.Args, tc.wantFilenameArg, tc.wantFileSizeArg)
				}
				hasRate := slices.ContainsFunc(p.Args, func(a string) bool { return strings.HasPrefix(a, "--rate=") })
				if tc.wantRateArg != "" && !slices.Contains(p.Args, tc.wantRateArg) {
					t.Errorf("runFIOCommands(explicitIO=%v) exec call %d Args = %v, want %q", tc.explicitIO, i, p.Args, tc.wantRateArg)
				}
				if tc.wantRateArg == "" && hasRate {
					t.Errorf("runFIOCommands(explicitIO=%v) exec call %d Args = %v, want no --rate flag", tc.explicitIO, i, p.Args)
				}
			}
		})
	}
}

func TestRunFIOCommandsCancelCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	target := &fakeFIOTargetDir{
		availBytes: 500 * bytesPerGiB,
		totalBytes: 1000 * bytesPerGiB,
		tempDir:    "/mnt/scratch/.google-cloud-sap-agent-fio-cancel",
	}
	var execCalls int
	opts := &options{
		exec: func(ctx context.Context, p commandlineexecutor.Params) commandlineexecutor.Result {
			execCalls++
			cancel()
			return commandlineexecutor.Result{ExitCode: 130, Error: context.Canceled}
		},
		fs:               &fake.FileSystem{MkDirErr: []error{nil}},
		evalSymlinks:     func(p string) (string, error) { return p, nil },
		geteuid:          func() int { return 0 },
		openFIOTargetDir: func(string, bool) (fioTargetDir, error) { return target, nil },
	}
	d := &Diagnose{FIOTargetDir: "/mnt/scratch", oteLogger: defaultOteLogger}

	if got := d.runFIOCommands(ctx, opts, true); len(got) != 1 {
		t.Errorf("runFIOCommands(canceled ctx) error count = %d (errors: %v), want 1", len(got), got)
	}
	if execCalls != 1 {
		t.Errorf("runFIOCommands(canceled ctx) exec calls = %d, want 1", execCalls)
	}
	if target.cleanupCount != 1 || !target.closed {
		t.Errorf("runFIOCommands(canceled ctx) cleanup=%d closed=%v, want 1, true", target.cleanupCount, target.closed)
	}
}

func TestExecAndWriteToFile(t *testing.T) {
	tests := []struct {
		name       string
		opFile     string
		targetPath string
		params     commandlineexecutor.Params
		opts       *options
		wantErr    error
	}{
		{
			name:       "CommandFailure",
			opFile:     "test_file.txt",
			targetPath: bundlePath,
			params:     commandlineexecutor.Params{},
			opts: &options{
				exec: fakeExecForErr,
				fs: &fake.FileSystem{
					MkDirErr:     []error{nil},
					OpenFileResp: []*os.File{&os.File{}},
				},
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name:       "CommandNonZeroExitEmptyStdErr",
			opFile:     "test_file.txt",
			targetPath: bundlePath,
			params:     commandlineexecutor.Params{Executable: "sudo"},
			opts: &options{
				exec: func(ctx context.Context, p commandlineexecutor.Params) commandlineexecutor.Result {
					return commandlineexecutor.Result{ExitCode: 1}
				},
				fs: &fake.FileSystem{
					MkDirErr:     []error{nil},
					OpenFileResp: []*os.File{{}},
				},
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name:       "FileCreationFailure",
			opFile:     "test_file.txt",
			targetPath: bundlePath,
			params:     commandlineexecutor.Params{},
			opts: &options{
				exec: fakeExecForSuccess,
				fs: &fake.FileSystem{
					MkDirErr:     []error{nil},
					OpenFileErr:  []error{fmt.Errorf("error")},
					OpenFileResp: []*os.File{&os.File{}},
				},
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name:       "FalureWritingToFile",
			opFile:     "test_file.txt",
			targetPath: bundlePath,
			params:     commandlineexecutor.Params{},
			opts: &options{
				exec: fakeExecForSuccess,
				fs: &fake.FileSystem{
					MkDirErr:              []error{nil},
					WriteStringToFileResp: []int{0},
					WriteStringToFileErr:  []error{fmt.Errorf("error")},
					OpenFileResp:          []*os.File{&os.File{}},
					OpenFileErr:           []error{nil},
				},
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name:       "Success",
			opFile:     "test_file.txt",
			targetPath: bundlePath,
			params:     commandlineexecutor.Params{},
			opts: &options{
				exec: fakeExecForSuccess,
				fs: &fake.FileSystem{
					MkDirErr:              []error{nil},
					OpenFileResp:          []*os.File{&os.File{}},
					OpenFileErr:           []error{nil},
					WriteStringToFileResp: []int{0},
					WriteStringToFileErr:  []error{nil},
				},
			},
		},
	}

	ctx := context.Background()

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotErr := execAndWriteToFile(ctx, tc.opFile, tc.targetPath, tc.params, tc.opts)
			if !cmp.Equal(gotErr, tc.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("execAndWriteToFile(%q, %q, %v, %v) returned error: %v, want error: %v", tc.opFile, tc.targetPath, tc.params, tc.opts, gotErr, tc.wantErr)
			}
		})
	}
}

func TestZipSource(t *testing.T) {
	openDevNull := func(t *testing.T) *os.File {
		t.Helper()
		f, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatalf("os.Open(%q) failed: %v", os.DevNull, err)
		}
		return f
	}
	tests := []struct {
		name   string
		source string
		target string
		fu     filesystem.FileSystem
		z      zipper.Zipper
		want   error
	}{
		{
			name:   "CreateError",
			source: "sampleFile",
			target: "failure",
			fu: &fake.FileSystem{
				OpenFileErr:  []error{fmt.Errorf("create error")},
				OpenFileResp: []*os.File{nil},
			},
			z:    mockedZipper{},
			want: cmpopts.AnyError,
		},
		{
			name:   "WalkAndZipError",
			source: "failure",
			target: "destFile",
			fu: &fake.FileSystem{
				OpenFileErr:   []error{nil},
				OpenFileResp:  []*os.File{openDevNull(t)},
				WalkAndZipErr: []error{fmt.Errorf("zip error")},
				RemoveAllErr:  []error{nil},
			},
			z:    mockedZipper{},
			want: cmpopts.AnyError,
		},
		{
			name:   "RenameError",
			source: "sampleFile",
			target: "dest",
			fu: &fake.FileSystem{
				OpenFileErr:   []error{nil},
				OpenFileResp:  []*os.File{openDevNull(t)},
				WalkAndZipErr: []error{nil},
				RenameErr:     []error{fmt.Errorf("rename error")},
				RemoveAllErr:  []error{nil},
			},
			z:    mockedZipper{},
			want: cmpopts.AnyError,
		},
		{
			name:   "Success",
			source: "sampleFile",
			target: "destFile",
			fu: &fake.FileSystem{
				OpenFileErr:   []error{nil},
				OpenFileResp:  []*os.File{openDevNull(t)},
				WalkAndZipErr: []error{nil},
				RenameErr:     []error{nil},
			},
			z:    mockedZipper{},
			want: nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := zipSource(test.source, test.target, test.fu, test.z)
			if !cmp.Equal(got, test.want, cmpopts.EquateErrors()) {
				t.Errorf("zipSource(%q, %q) = %v, want %v", test.source, test.target, got, test.want)
			}
		})
	}
}

func TestZipSource_ExclusiveAndMode0600(t *testing.T) {
	tmpDir := t.TempDir()
	srcDir := path.Join(tmpDir, "diagbundle")
	if err := os.MkdirAll(srcDir, 0700); err != nil {
		t.Fatalf("os.MkdirAll(%q) failed: %v", srcDir, err)
	}
	sampleFile := path.Join(srcDir, "sample.txt")
	if err := os.WriteFile(sampleFile, []byte("hello"), 0600); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", sampleFile, err)
	}

	preExistingTemp := path.Join(tmpDir, "tmp-diagbundle.zip")
	if err := os.WriteFile(preExistingTemp, []byte("existing"), 0600); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", preExistingTemp, err)
	}
	targetZip := path.Join(srcDir, "diagbundle.zip")
	if err := zipSource(srcDir, targetZip, filesystem.Helper{}, zipperHelper{}); err == nil {
		t.Errorf("zipSource(%q, %q) = nil, want O_EXCL error", srcDir, targetZip)
	}
	if err := os.Remove(preExistingTemp); err != nil {
		t.Fatalf("os.Remove(%q) failed: %v", preExistingTemp, err)
	}

	if err := zipSource(srcDir, targetZip, filesystem.Helper{}, zipperHelper{}); err != nil {
		t.Fatalf("zipSource(%q, %q) failed: %v", srcDir, targetZip, err)
	}
	fi, err := os.Stat(targetZip)
	if err != nil {
		t.Fatalf("os.Stat(%q) failed: %v", targetZip, err)
	}
	if got := fi.Mode().Perm(); got != 0600 {
		t.Errorf("os.Stat(%q).Mode().Perm() = %04o, want 0600", targetZip, got)
	}
	zr, err := zip.OpenReader(targetZip)
	if err != nil {
		t.Fatalf("zip.OpenReader(%q) failed: %v", targetZip, err)
	}
	defer zr.Close()
	if len(zr.File) == 0 {
		t.Errorf("zip archive %q contains no entries, want sample.txt", targetZip)
	}
}

func TestDefaultBundleDir(t *testing.T) {
	lookup := func(uid string) (*user.User, error) {
		return &user.User{Uid: uid, HomeDir: "/home/sidadm"}, nil
	}

	if got := defaultBundleDir(func() int { return 0 }, lookup); got != bundlePath {
		t.Errorf("defaultBundleDir(euid=0) = %q, want %q", got, bundlePath)
	}

	wantNonRoot := filepath.Join("/home/sidadm", ".local", "state", "google-cloud-sap-agent", "bundles") + "/"
	if got := defaultBundleDir(func() int { return 1001 }, lookup); got != wantNonRoot {
		t.Errorf("defaultBundleDir(euid=1001) = %q, want %q", got, wantNonRoot)
	}
}

func TestRemoveDestinationFolder(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		fu      filesystem.FileSystem
		wantErr error
	}{
		{
			name: "RemoveError",
			path: "failure",
			fu: &fake.FileSystem{
				RemoveAllErr: []error{fmt.Errorf("remove error")},
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "RemoveSuccess",
			path: "sampleFile",
			fu: &fake.FileSystem{
				RemoveAllErr: []error{nil},
			},
			wantErr: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := &Diagnose{
				oteLogger: defaultOteLogger,
			}
			gotErr := d.removeDestinationFolder(context.Background(), tc.path, tc.fu)
			if diff := cmp.Diff(gotErr, tc.wantErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("removeDestinationFolder(%q, %v) returned an unexpected diff (-want +got): %v", tc.path, tc.fu, diff)
			}
		})
	}
}

func TestUploadZip(t *testing.T) {
	tests := []struct {
		name          string
		d             *Diagnose
		destFilesPath string
		ctb           storage.BucketConnector
		grw           getReaderWriter
		opts          *options
		wantErr       error
	}{
		{
			name: "OpenFail",
			d: &Diagnose{
				OutputBucket: "test_bucket",
			},
			destFilesPath: "failure",
			ctb: func(ctx context.Context, p *storage.ConnectParameters) (*s.BucketHandle, bool) {
				return &s.BucketHandle{}, true
			},
			grw: func(rw storage.ReadWriter) uploader {
				return &fakeReadWriter{
					err: fmt.Errorf("error"),
				}
			},
			opts: &options{
				fs: &fake.FileSystem{
					OpenErr:  []error{fmt.Errorf("error")},
					OpenResp: []*os.File{nil},
				},
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "StatFail",
			d: &Diagnose{
				OutputBucket: "test_bucket",
			},
			destFilesPath: "sampleFile",
			ctb: func(ctx context.Context, p *storage.ConnectParameters) (*s.BucketHandle, bool) {
				return &s.BucketHandle{}, true
			},
			grw: func(rw storage.ReadWriter) uploader {
				return &fakeReadWriter{
					err: fmt.Errorf("error"),
				}
			},
			opts: &options{
				fs: &fake.FileSystem{
					OpenErr:  []error{nil},
					OpenResp: []*os.File{&os.File{}},
					StatErr:  []error{fmt.Errorf("error")},
					StatResp: []os.FileInfo{nil},
				},
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "ConnectToBucketFail",
			d: &Diagnose{
				OutputBucket: "test_bucket",
			},
			destFilesPath: "sampleFile",
			ctb: func(ctx context.Context, p *storage.ConnectParameters) (*s.BucketHandle, bool) {
				return nil, false
			},
			grw: func(rw storage.ReadWriter) uploader {
				return &fakeReadWriter{
					err: fmt.Errorf("error"),
				}
			},
			opts: &options{
				fs: &fake.FileSystem{
					OpenErr:  []error{nil},
					OpenResp: []*os.File{&os.File{}},
					StatErr:  []error{nil},
					StatResp: []os.FileInfo{
						mockedFileInfo{FileName: "samplefile", FileMode: 0777},
					},
				},
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "UploadFail",
			d: &Diagnose{
				OutputBucket: "test_bucket",
			},
			destFilesPath: "sampleFile",
			ctb: func(ctx context.Context, p *storage.ConnectParameters) (*s.BucketHandle, bool) {
				return &s.BucketHandle{}, true
			},
			grw: func(rw storage.ReadWriter) uploader {
				return &fakeReadWriter{
					err: fmt.Errorf("error"),
				}
			},
			opts: &options{
				fs: &fake.FileSystem{
					OpenErr:  []error{nil},
					OpenResp: []*os.File{&os.File{}},
					StatErr:  []error{nil},
					StatResp: []os.FileInfo{
						mockedFileInfo{FileName: "samplefile", FileMode: 0777},
					},
				},
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "UploadSuccess",
			d: &Diagnose{
				OutputBucket: "test_bucket",
			},
			destFilesPath: "sampleFile",
			ctb: func(ctx context.Context, p *storage.ConnectParameters) (*s.BucketHandle, bool) {
				return &s.BucketHandle{}, true
			},
			grw: func(rw storage.ReadWriter) uploader {
				return &fakeReadWriter{}
			},
			opts: &options{
				fs: &fake.FileSystem{
					OpenErr:  []error{nil},
					OpenResp: []*os.File{&os.File{}},
					StatErr:  []error{nil},
					StatResp: []os.FileInfo{
						mockedFileInfo{FileName: "samplefile", FileMode: 0777},
					},
				},
			},
			wantErr: nil,
		},
	}

	ctx := context.Background()

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotErr := tc.d.uploadZip(ctx, tc.destFilesPath, tc.ctb, tc.grw, tc.opts)
			if diff := cmp.Diff(gotErr, tc.wantErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("uploadZip(%q, %v, %v) returned an unexpected error: %v", tc.destFilesPath, tc.ctb, tc.grw, diff)
			}
		})
	}
}

func TestRunConfigureInstanceOTE(t *testing.T) {
	tests := []struct {
		name       string
		opts       *options
		logPath    string
		wantStatus subcommands.ExitStatus
	}{
		{
			name: "ErrorWhileExecutingOTE",
			opts: &options{
				exec: fakeExecForErr,
				fs: &fake.FileSystem{
					OpenErr:      []error{nil},
					OpenResp:     []*os.File{&os.File{}},
					CopyResp:     []int64{0},
					CopyErr:      []error{nil},
					OpenFileResp: []*os.File{{}},
					OpenFileErr:  []error{nil},
				},
			},
			wantStatus: subcommands.ExitUsageError,
		},
		{
			name:    "ErrorWhileAddingLogsToBundle",
			logPath: "/tmp/performance-diagnostics-configure-instance.log",
			opts: &options{
				exec: fakeExecForSuccess,
				fs: &fake.FileSystem{
					OpenResp:     []*os.File{&os.File{}},
					OpenErr:      []error{fmt.Errorf("error")},
					CopyResp:     []int64{0},
					CopyErr:      []error{fmt.Errorf("error")},
					OpenFileResp: []*os.File{{}},
					OpenFileErr:  []error{fmt.Errorf("error")},
				},
			},
			wantStatus: subcommands.ExitFailure,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d := &Diagnose{HyperThreading: "default", LogPath: test.logPath, oteLogger: defaultOteLogger, runOpts: defaultRunOpts}
			if got := d.runConfigureInstanceOTE(context.Background(), test.opts); got != test.wantStatus {
				t.Errorf("Execute(%v) returned status: %v, want status: %v", test.opts, got, test.wantStatus)
			}
		})
	}

}

func TestPerformDiagnosticsOps(t *testing.T) {
	tests := []struct {
		name    string
		d       *Diagnose
		opts    *options
		wantCnt int
	}{
		{
			name: "ErrorInConfigureInstanceWithTypeIO",
			d: &Diagnose{
				HyperThreading: "default",
				Type:           "io",
			},
			opts: &options{
				exec: fakeExecForSuccess,
				fs:   fakeFileSystem(false),
			},
			wantCnt: 2,
		},
		{
			name: "ErrorInConfigureInstanceWithTypeBackup",
			d: &Diagnose{
				HyperThreading: "default",
				Type:           "backup",
			},
			opts: &options{
				exec: fakeExecForSuccess,
				fs:   fakeFileSystem(false),
			},
			wantCnt: 2,
		},
		{
			name: "ErrorInConfigureInstanceWithTypeCompute",
			d: &Diagnose{
				HyperThreading: "default",
				Type:           "compute",
			},
			opts: &options{
				exec: fakeExecForSuccess,
				fs:   fakeFileSystem(false),
			},
			wantCnt: 2,
		},
		{
			name: "ErrorInConfigureInstanceWithTypeAll",
			d: &Diagnose{
				HyperThreading:  "default",
				Type:            "all",
				AllowLiveHANAIO: true,
			},
			opts: &options{
				exec: fakeExecForSuccess,
				fs: &fake.FileSystem{
					OpenErr:      []error{nil},
					OpenResp:     []*os.File{&os.File{}},
					CopyResp:     []int64{0},
					CopyErr:      []error{nil},
					OpenFileResp: []*os.File{{}},
					OpenFileErr:  []error{nil},
					MkDirErr:     []error{fmt.Errorf("error"), fmt.Errorf("error")},
				},
				openFIOTargetDir: func(string, bool) (fioTargetDir, error) {
					return &fakeFIOTargetDir{
						availBytes: 500 * bytesPerGiB,
						totalBytes: 1000 * bytesPerGiB,
					}, nil
				},
				evalSymlinks: func(p string) (string, error) { return p, nil },
			},
			wantCnt: 4,
		},
		{
			name: "ErrorInAllExceptCompute",
			d: &Diagnose{
				HyperThreading:  "default",
				Type:            "all",
				AllowLiveHANAIO: true,
			},
			opts: &options{
				exec: fakeExecForSuccess,
				fs: &fake.FileSystem{
					OpenErr:               []error{nil},
					OpenResp:              []*os.File{&os.File{}},
					CopyResp:              []int64{0},
					CopyErr:               []error{nil},
					MkDirErr:              []error{fmt.Errorf("error"), fmt.Errorf("error"), nil},
					OpenFileResp:          []*os.File{{}, {}},
					OpenFileErr:           []error{nil, nil},
					WriteStringToFileResp: []int{0, 1, 1},
					WriteStringToFileErr:  []error{nil, nil, nil},
				},
				openFIOTargetDir: func(string, bool) (fioTargetDir, error) {
					return &fakeFIOTargetDir{
						availBytes: 500 * bytesPerGiB,
						totalBytes: 1000 * bytesPerGiB,
					}, nil
				},
				evalSymlinks:  func(p string) (string, error) { return p, nil },
				cp:            defaultCloudProperties,
				appsDiscovery: defaultAppsDiscovery,
				cloudDiscoveryInterface: &clouddiscoveryfake.CloudDiscovery{
					DiscoverComputeResourcesResp: [][]*spb.SapDiscovery_Resource{{}, {}, {}},
				},
				collectProcesses: func(_ context.Context, p computeresources.Parameters) []*computeresources.ProcessInfo {
					return []*computeresources.ProcessInfo{
						{
							PID:  "001",
							Name: fmt.Sprintf("I-%s-S-%s-P-001", p.SAPInstance.GetInstanceNumber(), p.SAPInstance.GetSapsid()),
						},
					}
				},
			},
			wantCnt: 3,
		},
		{
			name: "ErrorInConfigureInstanceWithSuccessInTypeCompute",
			d: &Diagnose{
				HyperThreading: "default",
				Type:           "compute",
			},
			opts: &options{
				exec: fakeExecForSuccess,
				fs: &fake.FileSystem{
					OpenErr:               []error{nil},
					OpenResp:              []*os.File{&os.File{}},
					CopyResp:              []int64{0},
					CopyErr:               []error{nil},
					MkDirErr:              []error{nil},
					OpenFileResp:          []*os.File{{}, {}},
					OpenFileErr:           []error{nil, nil},
					WriteStringToFileResp: []int{1, 1, 1},
					WriteStringToFileErr:  []error{nil, nil, nil},
				},
				cp:            defaultCloudProperties,
				appsDiscovery: defaultAppsDiscovery,
				cloudDiscoveryInterface: &clouddiscoveryfake.CloudDiscovery{
					DiscoverComputeResourcesResp: [][]*spb.SapDiscovery_Resource{{}, {}},
				},
				collectProcesses: func(_ context.Context, p computeresources.Parameters) []*computeresources.ProcessInfo {
					return []*computeresources.ProcessInfo{
						{
							PID:  "001",
							Name: fmt.Sprintf("I-%s-S-%s-P-001", p.SAPInstance.GetInstanceNumber(), p.SAPInstance.GetSapsid()),
						},
					}
				},
			},
			wantCnt: 1,
		},
	}

	ctx := context.Background()

	for _, tc := range tests {
		tc.d.oteLogger = defaultOteLogger
		tc.d.runOpts = defaultRunOpts
		t.Run(tc.name, func(t *testing.T) {
			got := tc.d.performDiagnosticsOps(ctx, tc.opts)
			if len(got) != tc.wantCnt {
				t.Errorf("performDiagnosticsOps(%v, %v) returned an unexpected (-want +got): %v, %v", tc.d, tc.opts, tc.wantCnt, len(got))
			}
		})
	}
}

func TestBackup(t *testing.T) {
	tests := []struct {
		name    string
		opts    *options
		d       *Diagnose
		wantCnt int
	}{
		{
			name: "ErrorWhileUnmarshallingBackintParamFile",
			opts: &options{
				exec: fakeExecForSuccess,
				fs: &fake.FileSystem{
					OpenErr:      []error{nil},
					OpenResp:     []*os.File{&os.File{}},
					CopyResp:     []int64{0},
					CopyErr:      []error{nil},
					OpenFileResp: []*os.File{{}},
					OpenFileErr:  []error{nil},
					ReadFileResp: [][]byte{[]byte("sample")},
					ReadFileErr:  []error{fmt.Errorf("error")},
					MkDirErr:     []error{fmt.Errorf("error")},
				},
			},
			d: &Diagnose{
				HyperThreading:    "default",
				Type:              "backup",
				BackintConfigFile: "sampleFile",
			},
			wantCnt: 1,
		},
		{
			name: "MarshaledSuccessfully",
			opts: &options{
				exec: fakeExecForSuccess,
				fs: &fake.FileSystem{
					OpenErr:      []error{nil},
					OpenResp:     []*os.File{&os.File{}},
					CopyResp:     []int64{0},
					CopyErr:      []error{nil},
					OpenFileResp: []*os.File{{}},
					OpenFileErr:  []error{nil},
					ReadFileResp: [][]byte{[]byte(defaultBackintFileJSON)},
					ReadFileErr:  []error{nil},
					MkDirErr:     []error{fmt.Errorf("error")},
				},
			},
			d: &Diagnose{
				HyperThreading:    "default",
				Type:              "backup",
				BackintConfigFile: "sampleFile",
			},
			wantCnt: 1,
		},
	}

	ctx := context.Background()

	for _, tc := range tests {
		tc.d.oteLogger = defaultOteLogger
		t.Run(tc.name, func(t *testing.T) {
			got := tc.d.backup(ctx, tc.opts)
			if len(got) != tc.wantCnt {
				t.Errorf("backup(%v) returned an unexpected number of files: %v, want: %v", tc.opts, len(got), tc.wantCnt)
			}
		})
	}
}

func TestDiagnosticsHandler(t *testing.T) {
	tests := []struct {
		name string
		d    *Diagnose
		opts *options
		want subcommands.ExitStatus
	}{
		{
			name: "InvalidParams",
			d: &Diagnose{
				HyperThreading:    "default",
				Type:              "backup,disk",
				BackintConfigFile: "sampleFile",
			},
			opts: &options{
				exec: fakeExecForSuccess,
				fs:   fakeFileSystem(false),
			},
			want: subcommands.ExitUsageError,
		},
		{
			name: "MkDirError",
			d: &Diagnose{
				HyperThreading:    "default",
				Type:              "io",
				BackintConfigFile: "sampleFile",
				TestBucket:        "sample",
			},
			opts: &options{
				exec: fakeExecForSuccess,
				fs: &fake.FileSystem{
					OpenErr:      []error{nil},
					OpenResp:     []*os.File{&os.File{}},
					CopyResp:     []int64{0},
					CopyErr:      []error{nil},
					OpenFileResp: []*os.File{{}},
					OpenFileErr:  []error{nil},
					MkDirErr:     []error{fmt.Errorf("error")},
				},
			},
			want: subcommands.ExitFailure,
		},
		{
			name: "LocalBundleCollection",
			d: &Diagnose{
				HyperThreading:    "default",
				Type:              "io",
				BackintConfigFile: "sampleFile",
				TestBucket:        "sample",
				AllowLiveHANAIO:   true,
			},
			opts: &options{
				exec: fakeExecForSuccess,
				fs: &fake.FileSystem{
					OpenErr:               []error{nil, nil, nil, nil},
					OpenResp:              []*os.File{&os.File{}, &os.File{}, &os.File{}, &os.File{}},
					OpenFileResp:          []*os.File{{}, {}, {}, {}, {}, {}, {}, {}, {}},
					OpenFileErr:           []error{nil, nil, nil, nil, nil, nil, nil, nil, nil},
					CopyResp:              []int64{0, 0, 0, 0},
					CopyErr:               []error{nil, nil, nil, nil},
					MkDirErr:              []error{nil, nil},
					WalkAndZipErr:         []error{fmt.Errorf("error")},
					RemoveAllErr:          []error{nil},
					WriteStringToFileResp: []int{0, 0, 0, 0},
					WriteStringToFileErr:  []error{nil, nil, nil, nil},
				},
				openFIOTargetDir: func(string, bool) (fioTargetDir, error) {
					return &fakeFIOTargetDir{
						availBytes: 500 * bytesPerGiB,
						totalBytes: 1000 * bytesPerGiB,
						tempDir:    "/hana/data/.google-cloud-sap-agent-fio-test",
					}, nil
				},
				evalSymlinks: func(p string) (string, error) { return p, nil },
				geteuid:      func() int { return 0 },
				z:            mockedZipper{},
			},
			want: subcommands.ExitFailure,
		},
	}

	ctx := context.Background()

	for _, tc := range tests {
		tc.d.oteLogger = defaultOteLogger
		tc.d.runOpts = defaultRunOpts
		t.Run(tc.name, func(t *testing.T) {
			_, got := tc.d.diagnosticsHandler(ctx, tc.opts)
			if got != tc.want {
				t.Errorf("diagnosticsHandler(%v) returned an unexpected exit status: %v, want: %v", tc.opts, got, tc.want)
			}
		})
	}
}

func TestRunBackint(t *testing.T) {
	tests := []struct {
		name    string
		d       *Diagnose
		opts    *options
		wantErr error
	}{
		{
			name: "SetBucketError",
			d: &Diagnose{
				HyperThreading: "default",
				Type:           "backup",
			},
			opts: &options{
				exec: fakeExecForSuccess,
				fs:   fakeFileSystem(false),
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "RunBackInt",
			d: &Diagnose{
				HyperThreading:    "default",
				Type:              "backup",
				BackintConfigFile: "sampleFile",
				TestBucket:        "sample",
			},
			opts: &options{
				exec:   fakeExecForSuccess,
				config: &bpb.BackintConfiguration{Bucket: "sample"},
				fs: &fake.FileSystem{
					OpenErr:      []error{nil, nil},
					OpenResp:     []*os.File{&os.File{}, &os.File{}},
					CopyResp:     []int64{0, 0},
					CopyErr:      []error{nil, nil},
					OpenFileResp: []*os.File{{}, {}},
					OpenFileErr:  []error{nil, nil},
				},
			},
			wantErr: cmpopts.AnyError,
		},
	}

	ctx := context.Background()

	for _, tc := range tests {
		tc.d.oteLogger = defaultOteLogger
		tc.d.runOpts = defaultRunOpts
		t.Run(tc.name, func(t *testing.T) {
			gotErr := tc.d.runBackint(ctx, tc.opts)
			if !cmp.Equal(gotErr, tc.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("runBackint(%v) returned error: %v, want error: %v", tc.opts, gotErr, tc.wantErr)
			}
		})
	}
}

func TestFilterHANAInstances(t *testing.T) {
	tests := []struct {
		name          string
		sapInstances  *sappb.SAPInstances
		wantInstances []*sappb.SAPInstance
	}{
		{
			name: "SuccessSAPInstancesIsNil",
		},
		{
			name:         "SuccessSAPInstancesIsEmpty",
			sapInstances: &sappb.SAPInstances{},
		},
		{
			name: "SuccessSAPInstancesHasNoHANAInstances",
			sapInstances: &sappb.SAPInstances{
				Instances: []*sappb.SAPInstance{
					{
						Sapsid: "test-netweawer-1",
						Type:   sappb.InstanceType_NETWEAVER,
					},
					{
						Sapsid: "test-netweawer-2",
						Type:   sappb.InstanceType_NETWEAVER,
					},
				},
			},
		},
		{
			name: "SuccessSAPInstancesHasNoHANAInstances",
			sapInstances: &sappb.SAPInstances{
				Instances: []*sappb.SAPInstance{
					{
						Sapsid: "test-hana-1",
						Type:   sappb.InstanceType_HANA,
					},
					{
						Sapsid: "test-netweawer-2",
						Type:   sappb.InstanceType_NETWEAVER,
					},
					{
						Sapsid: "test-hana-3",
						Type:   sappb.InstanceType_HANA,
					},
				},
			},
			wantInstances: []*sappb.SAPInstance{
				{
					Sapsid: "test-hana-1",
					Type:   sappb.InstanceType_HANA,
				},
				{
					Sapsid: "test-hana-3",
					Type:   sappb.InstanceType_HANA,
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotInstances := filterHANAInstances(tc.sapInstances)
			if diff := cmp.Diff(gotInstances, tc.wantInstances, protocmp.Transform()); diff != "" {
				t.Errorf("extractHANAInstances(%v) returned an unexpected diff (-want +got): %v", tc.sapInstances, diff)
			}
		})
	}
}

func TestRunSystemDiscoveryOTE(t *testing.T) {
	tests := []struct {
		name              string
		d                 *Diagnose
		opts              *options
		wantErr           bool
		wantHANAInstances []*sappb.SAPInstance
	}{
		{
			name: "ErrorWhileExecutingOTE",
			d: &Diagnose{
				HyperThreading: "default",
				Type:           "compute",
			},
			opts: &options{
				exec: fakeExecForSuccess,
				fs:   fakeFileSystem(false),
			},
			wantErr: true,
		},
		{
			name: "SuccessExecutingOTE",
			d: &Diagnose{
				Type: "compute",
			},
			opts: &options{
				exec: fakeExecForSuccess,
				fs:   fakeFileSystem(false),
				cp:   defaultCloudProperties,
				cloudDiscoveryInterface: &clouddiscoveryfake.CloudDiscovery{
					DiscoverComputeResourcesResp: [][]*spb.SapDiscovery_Resource{{}, {}},
				},
				appsDiscovery: defaultAppsDiscovery,
			},
			wantHANAInstances: []*sappb.SAPInstance{
				{
					Sapsid:         "test-hana-1",
					InstanceNumber: "001",
					Type:           sappb.InstanceType_HANA,
				},
				{
					Sapsid:         "test-hana-2",
					InstanceNumber: "002",
					Type:           sappb.InstanceType_HANA,
				},
			},
		},
		{
			name: "FailNoInstances",
			d: &Diagnose{
				Type: "compute",
			},
			opts: &options{
				exec: fakeExecForSuccess,
				fs:   fakeFileSystem(false),
				cp:   defaultCloudProperties,
				cloudDiscoveryInterface: &clouddiscoveryfake.CloudDiscovery{
					DiscoverComputeResourcesResp: [][]*spb.SapDiscovery_Resource{{}, {}},
				},
				appsDiscovery: func(context.Context, system.SapSystemDiscoveryInterface) *sappb.SAPInstances {
					return &sappb.SAPInstances{}
				},
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		tc.d.oteLogger = defaultOteLogger
		tc.d.runOpts = defaultRunOpts
		t.Run(tc.name, func(t *testing.T) {
			gotHANAInstances, err := tc.d.runSystemDiscoveryOTE(context.Background(), tc.opts)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("runSystemDiscoveryOTE(%v) returned error: %v, want error presence: %v", tc.opts, err, tc.wantErr)
			}
			if diff := cmp.Diff(gotHANAInstances, tc.wantHANAInstances, protocmp.Transform()); diff != "" {
				t.Errorf("runSystemDiscoveryOTE(%v) returned an unexpected diff (-want +got): %v", tc.opts, diff)
			}
		})
	}
}

func TestComputeData(t *testing.T) {
	tests := []struct {
		name    string
		d       *Diagnose
		opts    *options
		wantErr bool
	}{
		{
			name: "FailInvalidCloudProperties",
			d: &Diagnose{
				Type: "compute",
			},
			opts: &options{
				exec: fakeExecForSuccess,
				fs:   fakeFileSystem(false),
				cp:   nil,
				cloudDiscoveryInterface: &clouddiscoveryfake.CloudDiscovery{
					DiscoverComputeResourcesResp: [][]*spb.SapDiscovery_Resource{{}, {}},
				},
			},
			wantErr: true,
		},
		{
			name: "FailToCreateComputeDirectory",
			d: &Diagnose{
				Type: "compute",
			},
			opts: &options{
				exec: fakeExecForSuccess,
				cp:   defaultCloudProperties,
				fs: &fake.FileSystem{
					MkDirErr: []error{fmt.Errorf("error")},
				},
				appsDiscovery: defaultAppsDiscovery,
				cloudDiscoveryInterface: &clouddiscoveryfake.CloudDiscovery{
					DiscoverComputeResourcesResp: [][]*spb.SapDiscovery_Resource{{}, {}},
				},
				collectProcesses: func(_ context.Context, p computeresources.Parameters) []*computeresources.ProcessInfo {
					return []*computeresources.ProcessInfo{
						{
							PID:  "222",
							Name: fmt.Sprintf("I-%s-S-%s-P-001", p.SAPInstance.GetInstanceNumber(), p.SAPInstance.GetSapsid()),
						},
					}
				},
				newProc: newProcessWithContextHelperTest,
			},
			wantErr: true,
		},
		{
			name: "FailToOpenFileInComputeDirectory",
			d: &Diagnose{
				Type: "compute",
			},
			opts: &options{
				exec: fakeExecForSuccess,
				cp:   defaultCloudProperties,
				fs: &fake.FileSystem{
					MkDirErr:     []error{nil},
					OpenFileErr:  []error{fmt.Errorf("error")},
					OpenFileResp: []*os.File{nil},
				},
				appsDiscovery: defaultAppsDiscovery,
				cloudDiscoveryInterface: &clouddiscoveryfake.CloudDiscovery{
					DiscoverComputeResourcesResp: [][]*spb.SapDiscovery_Resource{{}, {}},
				},
				collectProcesses: func(_ context.Context, p computeresources.Parameters) []*computeresources.ProcessInfo {
					return []*computeresources.ProcessInfo{
						{
							PID:  "222",
							Name: fmt.Sprintf("I-%s-S-%s-P-001", p.SAPInstance.GetInstanceNumber(), p.SAPInstance.GetSapsid()),
						},
					}
				},
				newProc: newProcessWithContextHelperTest,
			},
			wantErr: true,
		},
		{
			name: "FailToWriteToComputeFile",
			d: &Diagnose{
				Type: "compute",
			},
			opts: &options{
				exec: fakeExecForSuccess,
				cp:   defaultCloudProperties,
				fs: &fake.FileSystem{
					MkDirErr:              []error{nil},
					OpenFileErr:           []error{nil},
					OpenFileResp:          []*os.File{&os.File{}},
					WriteStringToFileErr:  []error{fmt.Errorf("error")},
					WriteStringToFileResp: []int{0},
				},
				appsDiscovery: defaultAppsDiscovery,
				cloudDiscoveryInterface: &clouddiscoveryfake.CloudDiscovery{
					DiscoverComputeResourcesResp: [][]*spb.SapDiscovery_Resource{{}, {}},
				},
				collectProcesses: func(_ context.Context, p computeresources.Parameters) []*computeresources.ProcessInfo {
					return []*computeresources.ProcessInfo{
						{
							PID:  "222",
							Name: fmt.Sprintf("I-%s-S-%s-P-001", p.SAPInstance.GetInstanceNumber(), p.SAPInstance.GetSapsid()),
						},
					}
				},
				newProc: newProcessWithContextHelperTest,
			},
			wantErr: true,
		},
		{
			name: "FailToAppendToComputeFile",
			d: &Diagnose{
				Type: "compute",
			},
			opts: &options{
				exec: fakeExecForSuccess,
				cp:   defaultCloudProperties,
				fs: &fake.FileSystem{
					MkDirErr:              []error{nil},
					OpenFileErr:           []error{nil},
					OpenFileResp:          []*os.File{&os.File{}},
					WriteStringToFileResp: []int{1, 1, 0},
					WriteStringToFileErr:  []error{nil, nil, fmt.Errorf("error")},
				},
				appsDiscovery: defaultAppsDiscovery,
				cloudDiscoveryInterface: &clouddiscoveryfake.CloudDiscovery{
					DiscoverComputeResourcesResp: [][]*spb.SapDiscovery_Resource{{}, {}},
				},
				collectProcesses: func(_ context.Context, p computeresources.Parameters) []*computeresources.ProcessInfo {
					return []*computeresources.ProcessInfo{
						{
							PID:  "222",
							Name: fmt.Sprintf("I-%s-S-%s-P-001", p.SAPInstance.GetInstanceNumber(), p.SAPInstance.GetSapsid()),
						},
					}
				},
				newProc: newProcessWithContextHelperTest,
			},
			wantErr: true,
		},
		{
			name: "FailCPUMetricCollection",
			d: &Diagnose{
				Type:            "compute",
				TotalDataPoints: 3,
			},
			opts: &options{
				exec: fakeExecForSuccess,
				cp:   defaultCloudProperties,
				fs: &fake.FileSystem{
					MkDirErr:              []error{nil},
					OpenFileErr:           []error{nil},
					OpenFileResp:          []*os.File{&os.File{}},
					WriteStringToFileResp: []int{1, 1, 1},
					WriteStringToFileErr:  []error{nil, nil, nil},
				},
				appsDiscovery: defaultAppsDiscovery,
				cloudDiscoveryInterface: &clouddiscoveryfake.CloudDiscovery{
					DiscoverComputeResourcesResp: [][]*spb.SapDiscovery_Resource{{}, {}},
				},
				collectProcesses: func(_ context.Context, p computeresources.Parameters) []*computeresources.ProcessInfo {
					return []*computeresources.ProcessInfo{
						{
							PID:  "222",
							Name: fmt.Sprintf("I-%s-S-%s-P-001", p.SAPInstance.GetInstanceNumber(), p.SAPInstance.GetSapsid()),
						},
					}
				},
				newProc: newProcessWithContextHelperTest,
			},
			wantErr: true,
		},
		{
			name: "FailMemoryMetricCollection",
			d: &Diagnose{
				Type:            "compute",
				TotalDataPoints: 3,
			},
			opts: &options{
				exec: fakeExecForSuccess,
				cp:   defaultCloudProperties,
				fs: &fake.FileSystem{
					MkDirErr:              []error{nil},
					OpenFileErr:           []error{nil},
					OpenFileResp:          []*os.File{&os.File{}},
					WriteStringToFileResp: []int{1, 1, 1},
					WriteStringToFileErr:  []error{nil, nil, nil},
				},
				appsDiscovery: defaultAppsDiscovery,
				cloudDiscoveryInterface: &clouddiscoveryfake.CloudDiscovery{
					DiscoverComputeResourcesResp: [][]*spb.SapDiscovery_Resource{{}, {}},
				},
				collectProcesses: func(_ context.Context, p computeresources.Parameters) []*computeresources.ProcessInfo {
					return []*computeresources.ProcessInfo{
						{
							PID:  "333",
							Name: fmt.Sprintf("I-%s-S-%s-P-001", p.SAPInstance.GetInstanceNumber(), p.SAPInstance.GetSapsid()),
						},
					}
				},
				newProc: newProcessWithContextHelperTest,
			},
			wantErr: true,
		},
		{
			name: "FailDiskIOPSMetricCollection",
			d: &Diagnose{
				Type:            "compute",
				TotalDataPoints: 3,
			},
			opts: &options{
				exec: fakeExecForSuccess,
				cp:   defaultCloudProperties,
				fs: &fake.FileSystem{
					MkDirErr:              []error{nil},
					OpenFileErr:           []error{nil},
					OpenFileResp:          []*os.File{&os.File{}},
					WriteStringToFileResp: []int{1, 1, 1},
					WriteStringToFileErr:  []error{nil, nil, nil},
				},
				appsDiscovery: defaultAppsDiscovery,
				cloudDiscoveryInterface: &clouddiscoveryfake.CloudDiscovery{
					DiscoverComputeResourcesResp: [][]*spb.SapDiscovery_Resource{{}, {}},
				},
				collectProcesses: func(_ context.Context, p computeresources.Parameters) []*computeresources.ProcessInfo {
					return []*computeresources.ProcessInfo{
						{
							PID:  "444",
							Name: fmt.Sprintf("I-%s-S-%s-P-001", p.SAPInstance.GetInstanceNumber(), p.SAPInstance.GetSapsid()),
						},
					}
				},
				newProc: newProcessWithContextHelperTest,
			},
			wantErr: true,
		},
		{
			name: "FailNoProcesses",
			d: &Diagnose{
				Type: "compute",
			},
			opts: &options{
				exec:          fakeExecForSuccess,
				cp:            defaultCloudProperties,
				appsDiscovery: defaultAppsDiscovery,
				cloudDiscoveryInterface: &clouddiscoveryfake.CloudDiscovery{
					DiscoverComputeResourcesResp: [][]*spb.SapDiscovery_Resource{{}, {}},
				},
				collectProcesses: func(_ context.Context, p computeresources.Parameters) []*computeresources.ProcessInfo {
					return []*computeresources.ProcessInfo{}
				},
			},
			wantErr: true,
		},
		{
			name: "SuccessComputeMetrics",
			d: &Diagnose{
				Type:            "compute",
				TotalDataPoints: 3,
			},
			opts: &options{
				exec:          fakeExecForSuccess,
				fs:            fakeFileSystem(true),
				cp:            defaultCloudProperties,
				appsDiscovery: defaultAppsDiscovery,
				cloudDiscoveryInterface: &clouddiscoveryfake.CloudDiscovery{
					DiscoverComputeResourcesResp: [][]*spb.SapDiscovery_Resource{{}, {}},
				},
				collectProcesses: func(_ context.Context, p computeresources.Parameters) []*computeresources.ProcessInfo {
					return []*computeresources.ProcessInfo{
						{
							PID:  "001",
							Name: fmt.Sprintf("I-%s-S-%s-P-001", p.SAPInstance.GetInstanceNumber(), p.SAPInstance.GetSapsid()),
						},
					}
				},
				newProc: newProcessWithContextHelperTest,
			},
		},
	}

	for _, tc := range tests {
		tc.d.oteLogger = defaultOteLogger
		tc.d.runOpts = defaultRunOpts
		t.Run(tc.name, func(t *testing.T) {
			err := tc.d.computeData(context.Background(), tc.opts)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("computeData(%v) = %v, want error presence: %v", tc.opts, gotErr, tc.wantErr)
			}
		})
	}
}

func TestFetchAllProcesses(t *testing.T) {
	tests := []struct {
		name          string
		opts          *options
		HANAInstances []*sappb.SAPInstance
		wantProcesses [][]*computeresources.ProcessInfo
		wantErr       bool
	}{
		{
			name: "SuccessProcessesFound",
			HANAInstances: []*sappb.SAPInstance{
				{
					Sapsid:         "test-hana-1",
					InstanceNumber: "001",
					Type:           sappb.InstanceType_HANA,
				},
			},
			opts: &options{
				exec: fakeExecForSuccess,
				collectProcesses: func(_ context.Context, p computeresources.Parameters) []*computeresources.ProcessInfo {
					return []*computeresources.ProcessInfo{
						{
							PID:  "001",
							Name: fmt.Sprintf("I-%s-S-%s-P-001", p.SAPInstance.GetInstanceNumber(), p.SAPInstance.GetSapsid()),
						},
					}
				},
			},
			wantProcesses: [][]*computeresources.ProcessInfo{
				{
					{
						PID:  "001",
						Name: "I-001-S-test-hana-1-P-001",
					},
				},
			},
		},
		{
			name: "FailNoProcessesFound",
			HANAInstances: []*sappb.SAPInstance{
				{
					Sapsid:         "test-hana-1",
					InstanceNumber: "001",
					Type:           sappb.InstanceType_HANA,
				},
			},
			opts: &options{
				exec: fakeExecForSuccess,
				collectProcesses: func(_ context.Context, p computeresources.Parameters) []*computeresources.ProcessInfo {
					return []*computeresources.ProcessInfo{}
				},
			},
			wantErr: true,
		},
		{
			name:          "FailNoInstancesPassed",
			HANAInstances: []*sappb.SAPInstance{},
			opts: &options{
				exec: fakeExecForSuccess,
				collectProcesses: func(_ context.Context, p computeresources.Parameters) []*computeresources.ProcessInfo {
					return []*computeresources.ProcessInfo{}
				},
			},
			wantErr: true,
		},
	}

	ctx := context.Background()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotProcesses, err := fetchAllProcesses(ctx, tc.opts, tc.HANAInstances)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("fetchAllProcesses(%v, %v, %v) returned error: %v, want error presence: %v", tc.opts, tc.HANAInstances, err, gotErr, tc.wantErr)
			}
			if diff := cmp.Diff(gotProcesses, tc.wantProcesses, protocmp.Transform()); diff != "" {
				t.Errorf("fetchAllProcesses(%v, %v, %v) returned an unexpected diff (-want +got): %v", tc.opts, tc.HANAInstances, err, diff)
			}
		})
	}
}

func TestCollectMetrics(t *testing.T) {
	tests := []struct {
		name      string
		d         *Diagnose
		opts      *options
		instance  *sappb.SAPInstance
		processes []*computeresources.ProcessInfo
		wantCount int
		wantErr   bool
	}{
		{
			name: "SuccessCollectMetrics",
			d: &Diagnose{
				Type:            "compute",
				TotalDataPoints: 2,
			},
			opts: &options{
				exec:    fakeExecForSuccess,
				newProc: newProcessWithContextHelperTest,
			},
			instance: &sappb.SAPInstance{
				Sapsid:         "test-hana-1",
				InstanceNumber: "001",
				Type:           sappb.InstanceType_HANA,
			},
			processes: []*computeresources.ProcessInfo{
				{
					PID:  "9023",
					Name: "I-001-S-test-hana-1-P-001",
				},
			},
			wantCount: 1,
		},
		{
			name: "FailCollectCPUMetrics",
			d: &Diagnose{
				Type:            "compute",
				TotalDataPoints: 2,
			},
			opts: &options{
				exec: fakeExecForSuccess,
			},
			instance: &sappb.SAPInstance{
				Sapsid:         "test-hana-1",
				InstanceNumber: "001",
				Type:           sappb.InstanceType_HANA,
			},
			processes: []*computeresources.ProcessInfo{
				{
					PID:  "222",
					Name: "I-001-S-test-hana-1-P-001",
				},
			},
			wantCount: 1,
			wantErr:   true,
		},
		{
			name: "FailCollectMemoryMetrics",
			d: &Diagnose{
				Type:            "compute",
				TotalDataPoints: 2,
			},
			opts: &options{
				exec: fakeExecForSuccess,
			},
			instance: &sappb.SAPInstance{
				Sapsid:         "test-hana-1",
				InstanceNumber: "001",
				Type:           sappb.InstanceType_HANA,
			},
			processes: []*computeresources.ProcessInfo{
				{
					PID:  "333",
					Name: "I-001-S-test-hana-1-P-001",
				},
			},
			wantCount: 1,
			wantErr:   true,
		},
		{
			name: "FailCollectIOPSMetrics",
			d: &Diagnose{
				Type:            "compute",
				TotalDataPoints: 2,
			},
			opts: &options{
				exec: fakeExecForSuccess,
			},
			instance: &sappb.SAPInstance{
				Sapsid:         "test-hana-1",
				InstanceNumber: "001",
				Type:           sappb.InstanceType_HANA,
			},
			processes: []*computeresources.ProcessInfo{
				{
					PID:  "444",
					Name: "I-001-S-test-hana-1-P-001",
				},
			},
			wantCount: 1,
			wantErr:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			metrics, err := tc.d.collectMetrics(context.Background(), tc.opts, tc.instance, tc.processes)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("collectMetrics(%v, %v, %v) returned error: %v, want error presence: %v", context.Background(), tc.opts, tc.instance, err, tc.wantErr)
			}
			if len(metrics) != tc.wantCount {
				t.Errorf("collectMetrics(%v, %v, %v) returned an unexpected number of metrics: %v, want: %v", context.Background(), tc.opts, tc.instance, len(metrics), tc.wantCount)
			}
		})
	}
}

// This test relies on context cancellation happening before the 2nd
// round of metric collection and hence frequency should be greater
// than cancelation timeout duration else the test will be flaky.
func TestCollectMetricsContextCancellation(t *testing.T) {
	d := &Diagnose{
		Type:            "compute",
		Frequency:       4,
		TotalDataPoints: 2,
	}
	opts := &options{
		exec:    fakeExecForSuccess,
		newProc: newProcessWithContextHelperTest,
	}
	instance := &sappb.SAPInstance{
		Sapsid:         "test-hana-1",
		InstanceNumber: "001",
		Type:           sappb.InstanceType_HANA,
	}
	processes := []*computeresources.ProcessInfo{
		{
			PID:  "9023",
			Name: "I-001-S-test-hana-1-P-001",
		},
	}

	// Minimum timeout duration of 2 seconds needed to ensure that
	// context is cancelled before 2nd round of metric collection.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	metrics, err := d.collectMetrics(ctx, opts, instance, processes)
	if err == nil {
		t.Errorf("collectMetrics() returned unexpected error: %v, want error to be non-nil", err)
	}

	processLabel := computeresources.FormatProcessLabel(processes[0].Name, processes[0].PID)

	// For cpuUsage and memoryUsage, 1 round of metric collection is
	// done before ctx is cancelled, so expect 1 missed metric.
	if missedMetrics := countMissedMetrics(metrics[processLabel].cpuUsage); missedMetrics != 1 {
		t.Errorf("collectMetrics() returned an unexpected number of missed metrics for cpuUsage: %v, want: %v", missedMetrics, 1)
	}
	if missedMetrics := countMissedMetrics(metrics[processLabel].vms); missedMetrics != 1 {
		t.Errorf("collectMetrics() returned an unexpected number of missed metrics for vms: %v, want: %v", missedMetrics, 1)
	}
	if missedMetrics := countMissedMetrics(metrics[processLabel].rss); missedMetrics != 1 {
		t.Errorf("collectMetrics() returned an unexpected number of missed metrics for rss: %v, want: %v", missedMetrics, 1)
	}
	if missedMetrics := countMissedMetrics(metrics[processLabel].swap); missedMetrics != 1 {
		t.Errorf("collectMetrics() returned an unexpected number of missed metrics for swap: %v, want: %v", missedMetrics, 1)
	}

	// For disk IOPS, as it's delta reads and writes, 2nd round is when
	// the 1st delta is calculated and ctx is cancelled before that so
	// expect that to be missed too.
	if missedMetrics := countMissedMetrics(metrics[processLabel].deltaReads); missedMetrics != 2 {
		t.Errorf("collectMetrics() returned an unexpected number of missed metrics for deltaReads: %v, want: %v", missedMetrics, 2)
	}
	if missedMetrics := countMissedMetrics(metrics[processLabel].deltaWrites); missedMetrics != 2 {
		t.Errorf("collectMetrics() returned an unexpected number of missed metrics for deltaWrites: %v, want: %v", missedMetrics, 2)
	}
}

func TestBuildReport(t *testing.T) {
	tests := []struct {
		name string
		ptsm map[string]*processStat
		want string
	}{
		{
			name: "SuccessNoProcesses",
			ptsm: map[string]*processStat{},
		},
		{
			name: "SuccessMetricsPresent",
			ptsm: map[string]*processStat{
				"hdbindexserver:1455": &processStat{
					processInfo: &computeresources.ProcessInfo{
						PID:  "1455",
						Name: "hdbindexserver",
					},
					cpuUsage:    defaultMetrics,
					vms:         defaultMetrics,
					rss:         defaultMetrics,
					swap:        defaultMetrics,
					deltaReads:  defaultMetrics,
					deltaWrites: defaultMetrics,
				},
			},
			want: defaultReport,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := buildReport(tc.ptsm)
			if diff := cmp.Diff(got, tc.want); diff != "" {
				t.Errorf("buildReport(%v) returned an unexpected diff (-want +got): %v", tc.ptsm, diff)
			}
		})
	}
}

func TestBuildMetricReport(t *testing.T) {
	tests := []struct {
		name       string
		metricName string
		metrics    []*computeresources.Metric
		maxWidth   int
		wantReport string
	}{
		{
			name:       "SuccessAllMetricsPresent",
			metricName: "Memory(VMS in MB)",
			maxWidth:   9,
			metrics: []*computeresources.Metric{
				{
					Value: 150.0,
				},
				{
					Value: 850.786,
				},
				{
					Value: 1310.2003,
				},
			},
			wantReport: "\n| Memory(VMS in MB)\t |  150.0000 |  850.7860 | 1310.2003 | ",
		},
		{
			name:       "SuccessMissingMetrics",
			metricName: "CPU(usage in percent)",
			maxWidth:   9,
			metrics: []*computeresources.Metric{
				{
					Value: 16.0,
				},
				nil,
				{
					Value: 1310.2003,
				},
			},
			wantReport: "\n| CPU(usage in percent)\t |   16.0000 | --------- | 1310.2003 | ",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotReport := buildMetricReport(tc.metricName, tc.metrics, tc.maxWidth)
			if diff := cmp.Diff(gotReport, tc.wantReport); diff != "" {
				t.Errorf("buildMetricReport(%v, %v, %v) returned an unexpected diff (-want +got): %v", tc.metricName, tc.metrics, tc.maxWidth, diff)
			}
		})
	}
}

func TestMaxWidthOf(t *testing.T) {
	tests := []struct {
		name    string
		metrics []*computeresources.Metric
		want    int
	}{
		{
			name: "SuccessAllPositiveValues",
			metrics: []*computeresources.Metric{
				{
					Value: 150.0,
				},
				{
					Value: 100.78956,
				},
				{
					Value: 18965.0,
				},
			},
			want: 10,
		},
		{
			name: "SuccessAllNegativeValues",
			metrics: []*computeresources.Metric{
				{
					Value: -150.0,
				},
				{
					Value: -100.78956,
				},
				{
					Value: -18965.0,
				},
			},
			want: 11,
		},
		{
			name: "SuccessPositiveAndNegativeValues",
			metrics: []*computeresources.Metric{
				{
					Value: -150.0,
				},
				{
					Value: -100.78956,
				},
				{
					Value: 18965.0,
				},
				{
					Value: -13102003.12,
				},
			},
			want: 14,
		},
		{
			name: "SuccessNilMetricsPresent",
			metrics: []*computeresources.Metric{
				{
					Value: -100.78956,
				},
				{
					Value: 18965.0,
				},
				nil,
			},
			want: 10,
		},
		{
			name: "SuccessNoMetrics",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := maxWidthOf(tc.metrics)
			if got != tc.want {
				t.Errorf("maxWidthOf(%v) = %v, want: %v", tc.metrics, got, tc.want)
			}
		})
	}
}
