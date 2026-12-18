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

// Package status implements the status subcommand to provide information
// on the agent, configuration, IAM and functional statuses.

package status

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"flag"
	store "cloud.google.com/go/storage"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/fsouza/fake-gcs-server/fakestorage"
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/testing/protocmp"
	"github.com/google/subcommands"
	"github.com/GoogleCloudPlatform/sapagent/internal/configuration"
	"github.com/GoogleCloudPlatform/sapagent/internal/databaseconnector"
	"github.com/GoogleCloudPlatform/sapagent/internal/iam"
	"github.com/GoogleCloudPlatform/sapagent/internal/system"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/commandlineexecutor"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/gce/fake"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/iam"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/parametermanager"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/statushelper"

	arpb "cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	dpb "google.golang.org/protobuf/types/known/durationpb"
	wpb "google.golang.org/protobuf/types/known/wrapperspb"
	cpb "github.com/GoogleCloudPlatform/sapagent/protos/configuration"
	iipb "github.com/GoogleCloudPlatform/sapagent/protos/instanceinfo"
	sapb "github.com/GoogleCloudPlatform/sapagent/protos/sapapp"
	spb "github.com/GoogleCloudPlatform/workloadagentplatform/sharedprotos/status"
)

const (
	defaultBucketName = "fake-bucket"
)

var (
	defaultStorageClient = func(ctx context.Context, opts ...option.ClientOption) (*store.Client, error) {
		return fakeServer(defaultBucketName).Client(), nil
	}
	equateSpaces = cmp.Transformer("EquateSpaces", func(s string) string {
		return strings.ReplaceAll(s, "\u00a0", " ")
	})
	fakeSecondaryDiscovery = func(ctx context.Context, s system.SapSystemDiscoveryInterface) *sapb.SAPInstances {
		return &sapb.SAPInstances{
			Instances: []*sapb.SAPInstance{
				{
					Type:   sapb.InstanceType_HANA,
					Sapsid: "HDB",
					Site:   sapb.InstanceSite_HANA_SECONDARY,
				},
			},
		}
	}
	fakePrimaryDiscovery = func(ctx context.Context, s system.SapSystemDiscoveryInterface) *sapb.SAPInstances {
		return &sapb.SAPInstances{
			Instances: []*sapb.SAPInstance{
				{
					Type:   sapb.InstanceType_HANA,
					Sapsid: "HDB",
					Site:   sapb.InstanceSite_HANA_PRIMARY,
				},
			},
		}
	}
)

type mockArtifactRegistryClient struct {
	Versions []*arpb.Version
}

type mockVersionIterator struct {
	Versions []*arpb.Version
}

func (m *mockArtifactRegistryClient) ListVersions(ctx context.Context, req *arpb.ListVersionsRequest, opts ...gax.CallOption) statushelper.VersionIterator {
	return &mockVersionIterator{Versions: m.Versions}
}

func (m *mockVersionIterator) Next() (*arpb.Version, error) {
	if len(m.Versions) == 0 {
		return nil, iterator.Done
	}
	version := m.Versions[0]
	m.Versions = m.Versions[1:]
	return version, nil
}

func fakeArtifactRegistryClient(versions []string) statushelper.ARClientInterface {
	var arVersions []*arpb.Version
	for _, version := range versions {
		arVersions = append(arVersions, &arpb.Version{Name: version})
	}
	return &mockArtifactRegistryClient{Versions: arVersions}
}

type mockFileInfo struct{ perm os.FileMode }

func (m *mockFileInfo) Name() string       { return "mock_file" }
func (m *mockFileInfo) Size() int64        { return 0 }
func (m *mockFileInfo) Mode() os.FileMode  { return m.perm }
func (m *mockFileInfo) ModTime() time.Time { return time.Now() }
func (m *mockFileInfo) IsDir() bool        { return false }
func (m *mockFileInfo) Sys() any           { return nil }

func fakeServer(bucketName string) *fakestorage.Server {
	return fakestorage.NewServer([]fakestorage.Object{
		{
			ObjectAttrs: fakestorage.ObjectAttrs{
				BucketName: bucketName,
				Name:       "object.txt",
			},
			Content: []byte("hello world"),
		},
	})
}

func httpGetFailure(url string) (*http.Response, error) {
	return nil, fmt.Errorf("endpoint failure")
}

func httpGetError(url string) (*http.Response, error) {
	return &http.Response{
		StatusCode: 500,
		Body:       io.NopCloser(strings.NewReader("internal error")),
	}, nil
}

func httpGetSuccess(url string) (*http.Response, error) {
	return &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader("{\"metrics\": [\"test\"]}")),
	}, nil
}

func dbConnectorSuccess(ctx context.Context, p databaseconnector.Params) (*databaseconnector.DBHandle, error) {
	return &databaseconnector.DBHandle{}, nil
}

func dbConnectorFailure(ctx context.Context, p databaseconnector.Params) (*databaseconnector.DBHandle, error) {
	return nil, fmt.Errorf("connection failure")
}

func TestGetRepositoryLocation(t *testing.T) {
	tests := []struct {
		name string
		cp   *iipb.CloudProperties
		want string
	}{
		{
			name: "NilCloudProps",
			cp:   nil,
			want: "us",
		},
		{
			name: "EmptyZone",
			cp:   &iipb.CloudProperties{},
			want: "us",
		},
		{
			name: "USZone",
			cp:   &iipb.CloudProperties{Zone: "us-central1-a"},
			want: "us",
		},
		{
			name: "EuropeZone",
			cp:   &iipb.CloudProperties{Zone: "europe-west1-b"},
			want: "europe",
		},
		{
			name: "AsiaZone",
			cp:   &iipb.CloudProperties{Zone: "asia-southeast1-c"},
			want: "asia",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := getRepositoryLocation(tc.cp)
			if got != tc.want {
				t.Errorf("getRepositoryLocation(%v) = %q, want %q", tc.cp, got, tc.want)
			}
		})
	}
}

func TestSynopsisForStatus(t *testing.T) {
	want := "get the status of the agent and its services"
	s := Status{}
	got := s.Synopsis()
	if got != want {
		t.Errorf("Synopsis()=%v, want=%v", got, want)
	}
}

func TestSetFlagsForStatus(t *testing.T) {
	s := Status{}
	fs := flag.NewFlagSet("flags", flag.ExitOnError)
	flags := []string{"config", "c", "backint", "b", "compact", "h"}
	s.SetFlags(fs)
	for _, flag := range flags {
		got := fs.Lookup(flag)
		if got == nil {
			t.Errorf("SetFlags(%#v) flag not found: %s", fs, flag)
		}
	}
}

func TestExecuteStatus(t *testing.T) {
	tests := []struct {
		name string
		s    Status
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
			s: Status{
				help: true,
			},
			want: subcommands.ExitSuccess,
			args: []any{
				"test",
				log.Parameters{},
				&iipb.CloudProperties{},
			},
		},
		{
			name: "FailedToCreateClient",
			s:    Status{},
			want: subcommands.ExitFailure,
			args: []any{
				"test",
				log.Parameters{},
				&iipb.CloudProperties{},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := test.s.Execute(context.Background(), &flag.FlagSet{Usage: func() { return }}, test.args...)
			if got != test.want {
				t.Errorf("Execute(%v, %v)=%v, want %v", test.s, test.args, got, test.want)
			}
		})
	}
}

func TestInitSetsFunctions(t *testing.T) {
	s := Status{}
	err := s.Init(t.Context())
	if err != nil && !strings.Contains(err.Error(), "credentials") {
		t.Fatalf("Init() returned an unexpected error: %v", err)
	}
	if s.permissionsStatus == nil {
		t.Errorf("Init() did not set s.permissionsStatus")
	}
	if s.fetchParameter == nil {
		t.Errorf("Init() did not set s.fetchParameter")
	}
}

func TestInitSetsFeature(t *testing.T) {
	tests := []struct {
		name string
		s    Status
		want string
	}{
		{
			name: "NoFeatureSetToAll",
			s: Status{
				Feature: "",
			},
			want: allFeatures,
		},
		{
			name: "SomeFeatureSetToSame",
			s: Status{
				Feature: "hanaMonitoring,sapDiscovery",
			},
			want: "hanaMonitoring,sapDiscovery",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			test.s.Init(context.Background())
			if test.s.Feature != test.want {
				t.Errorf("Init() set Feature to %q, want %q", test.s.Feature, test.want)
			}
		})
	}
}

func TestStartStatusCollection(t *testing.T) {
	s := Status{
		iamService: &iam.IAM{},
		permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
			return nil, nil
		},
		config:     &cpb.Configuration{},
		CloudProps: &iipb.CloudProperties{},
	}
	if !s.StartStatusCollection(context.Background()) {
		t.Errorf("StartStatusCollection()=false, want true")
	}
}

func TestCollectAndSendStatus(t *testing.T) {
	tests := []struct {
		name string
		s    Status
		want error
	}{
		{
			name: "SuccessEmptyConfig",
			s: Status{
				readFile: func(string) ([]byte, error) {
					return nil, nil
				},
				backintReadFile: func(string) ([]byte, error) {
					return nil, nil
				},
				exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
					return commandlineexecutor.Result{StdOut: "enabled", StdErr: "", ExitCode: 0, Error: nil}
				},
				stat: func(name string) (os.FileInfo, error) {
					return &mockFileInfo{perm: 0077}, nil
				},
				readDir: func(dirname string) ([]fs.FileInfo, error) {
					return []fs.FileInfo{
						&mockFileInfo{perm: 0400},
					}, nil
				},
				CloudProps: &iipb.CloudProperties{
					Scopes: []string{requiredScope},
					Zone:   "us-central1-a",
					Region: "test-region",
				},
				httpGet:        httpGetSuccess,
				createDBHandle: dbConnectorSuccess,
				iamService:     &iam.IAM{},
				arClient:       fakeArtifactRegistryClient([]string{""}),
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				WLMService: &fake.TestWLM{
					WriteInsightArgs: []fake.WriteInsightArgs{},
					WriteInsightErrs: []error{nil},
				},
			},
			want: nil,
		},
		{
			name: "SuccessAllEnabled",
			s: Status{
				readFile: func(string) ([]byte, error) {
					return []byte(`
{
  "provide_sap_host_agent_metrics": true,
  "log_level": "INFO",
  "log_to_cloud": true,
  "collection_configuration": {
    "collect_workload_validation_metrics": true,
    "collect_process_metrics": true
  },
  "discovery_configuration": {
    "enable_discovery": true
  },
  "hana_monitoring_configuration": {
    "enabled": true,
		"hana_instances": [
			{
				"name": "instance1",
				"user": "user1",
				"host": "host1",
				"port": "1234",
				"secret_name": "secret1"
			}
		]
  }
}
`), nil
				},
				backintReadFile: func(string) ([]byte, error) {
					return []byte(`
{
  "bucket": "fake-bucket",
  "log_to_cloud": true,
	"parallel_streams": 16,
	"threads": 1,
	"service_account_key": "fake-key"
}
`), nil
				},
				exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
					return commandlineexecutor.Result{StdOut: "", StdErr: "error", ExitCode: 0, Error: fmt.Errorf("error")}
				},
				CloudProps: &iipb.CloudProperties{
					Scopes: []string{},
					Zone:   "us-central1-a",
					Region: "test-region",
				},
				stat: func(name string) (os.FileInfo, error) {
					return &mockFileInfo{perm: 0400}, nil
				},
				readDir: func(dirname string) ([]fs.FileInfo, error) {
					return []fs.FileInfo{
						&mockFileInfo{perm: 0400},
					}, nil
				},
				BackintParametersPath: "fake-path/backint-gcs/parameters.json",
				backintClient:         defaultStorageClient,
				arClient:              fakeArtifactRegistryClient([]string{"fake-version/0:1.10-1", "fake-version/0:1.1-2", "fake-version/0:1.2-3"}),
				httpGet:               httpGetSuccess,
				createDBHandle:        dbConnectorSuccess,
				iamService:            &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				WLMService: &fake.TestWLM{
					WriteInsightArgs: []fake.WriteInsightArgs{},
					WriteInsightErrs: []error{nil},
				},
			},
			want: nil,
		},
		{
			name: "StatusStructNotInitialized",
			s:    Status{},
			want: cmpopts.AnyError,
		},
		{
			name: "FailedToWriteInsight",
			s: Status{
				readFile: func(string) ([]byte, error) {
					return nil, nil
				},
				backintReadFile: func(string) ([]byte, error) {
					return nil, nil
				},
				exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
					return commandlineexecutor.Result{StdOut: "enabled", StdErr: "", ExitCode: 0, Error: nil}
				},
				stat: func(name string) (os.FileInfo, error) {
					return &mockFileInfo{perm: 0077}, nil
				},
				readDir: func(dirname string) ([]fs.FileInfo, error) {
					return []fs.FileInfo{
						&mockFileInfo{perm: 0400},
					}, nil
				},
				CloudProps: &iipb.CloudProperties{
					Scopes: []string{requiredScope},
					Zone:   "us-central1-a",
					Region: "test-region",
				},
				httpGet:        httpGetSuccess,
				createDBHandle: dbConnectorSuccess,
				iamService:     &iam.IAM{},
				arClient:       fakeArtifactRegistryClient([]string{""}),
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				WLMService: &fake.TestWLM{
					WriteInsightArgs: []fake.WriteInsightArgs{},
					WriteInsightErrs: []error{cmpopts.AnyError},
				},
			},
			want: cmpopts.AnyError,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := test.s.collectAndSendStatus(context.Background())
			if !cmp.Equal(got, test.want, cmpopts.EquateErrors()) {
				t.Errorf("statusHandler()=%v want %v", got, test.want)
			}
		})
	}
}

func TestDiskSnapshotStatus(t *testing.T) {
	tests := []struct {
		name   string
		s      Status
		config *cpb.Configuration
		want   *spb.ServiceStatus
	}{
		{
			name: "PermissionsNotGranted",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"compute.disks.createSnapshot": false,
					}, nil
				},
				CloudProps: &iipb.CloudProperties{
					ProjectId: "test-project",
					Scopes:    []string{requiredScope},
					Region:    "test-region",
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Disk Snapshot",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "compute.disks.createSnapshot",
						Granted: spb.State_FAILURE_STATE,
					},
				},
				ErrorMessage: "IAM permissions not granted",
			},
		},
		{
			name: "Success",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"compute.disks.createSnapshot": true,
					}, nil
				},
				CloudProps: &iipb.CloudProperties{
					ProjectId: "test-project",
					Scopes:    []string{requiredScope},
					Region:    "test-region",
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Disk Snapshot",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_SUCCESS_STATE,
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "compute.disks.createSnapshot",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{},
			},
		},
		{
			name: "ErrorGettingPermissions",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return nil, fmt.Errorf("error getting permissions")
				},
				CloudProps: &iipb.CloudProperties{
					ProjectId: "test-project",
					Scopes:    []string{requiredScope},
					Region:    "test-region",
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Disk Snapshot",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_ERROR_STATE,
				IamPermissions:  nil,
				ErrorMessage:    "Error checking IAM permissions: error getting permissions",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.s.diskSnapshotStatus(context.Background(), tc.config)
			if diff := cmp.Diff(tc.want, got, protocmp.Transform(), equateSpaces); diff != "" {
				t.Errorf("diskSnapshotStatus() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestHostMetricsStatus(t *testing.T) {
	tests := []struct {
		name   string
		s      Status
		config *cpb.Configuration
		want   *spb.ServiceStatus
	}{
		{
			name: "HostMetricsDisabled",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return nil, nil
				},
				config: &cpb.Configuration{
					ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: false},
				},
			},
			want: &spb.ServiceStatus{
				Name:  "Host Metrics",
				State: spb.State_FAILURE_STATE,
				ConfigValues: []*spb.ConfigValue{
					{Name: "provide_sap_host_agent_metrics", Value: "false", IsDefault: false},
				},
			},
		},
		{
			name: "PermissionsNotGranted",
			config: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
			},
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": false,
						"monitoring.timeSeries.list":   true,
					}, nil
				},
				CloudProps: &iipb.CloudProperties{
					ProjectId:  "test-project",
					InstanceId: "test-instance",
					Zone:       "test-zone",
					Region:     "test-region",
					Scopes:     []string{requiredScope},
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Host Metrics",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_FAILURE_STATE,
					},
					{
						Name:    "monitoring.timeSeries.list",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "provide_sap_host_agent_metrics", Value: "true", IsDefault: true},
				},
				ErrorMessage: "IAM permissions not granted",
			},
		},
		{
			name: "EndpointFailure",
			config: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
			},
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				CloudProps: &iipb.CloudProperties{
					ProjectId:  "test-project",
					InstanceId: "test-instance",
					Zone:       "test-zone",
					Region:     "test-region",
					Scopes:     []string{requiredScope},
				},
				httpGet: httpGetFailure,
			},
			want: &spb.ServiceStatus{
				Name:            "Host Metrics",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_ERROR_STATE,
				ErrorMessage:    "Error verifying endpoint: endpoint failure",
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "provide_sap_host_agent_metrics", Value: "true", IsDefault: true},
				},
			},
		},
		{
			name: "ErrorResponseFromEndpoint",
			config: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
			},
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				CloudProps: &iipb.CloudProperties{
					ProjectId:  "test-project",
					InstanceId: "test-instance",
					Zone:       "test-zone",
					Region:     "test-region",
					Scopes:     []string{requiredScope},
				},
				httpGet: httpGetError,
			},
			want: &spb.ServiceStatus{
				Name:            "Host Metrics",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ErrorMessage:    "Endpoint verification failed with code: 500",
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "provide_sap_host_agent_metrics", Value: "true", IsDefault: true},
				},
			},
		},
		{
			name: "Success",
			config: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
			},
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				CloudProps: &iipb.CloudProperties{
					ProjectId:  "test-project",
					InstanceId: "test-instance",
					Zone:       "test-zone",
					Region:     "test-region",
					Scopes:     []string{requiredScope},
				},
				httpGet: httpGetSuccess,
			},
			want: &spb.ServiceStatus{
				Name:            "Host Metrics",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_SUCCESS_STATE,
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "provide_sap_host_agent_metrics", Value: "true", IsDefault: true},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.s.hostMetricsStatus(context.Background(), tc.config)
			if diff := cmp.Diff(tc.want, got, protocmp.Transform(), equateSpaces); diff != "" {
				t.Errorf("hostMetricsStatus() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestProcessMetricsStatus(t *testing.T) {
	tests := []struct {
		name    string
		s       Status
		config  *cpb.Configuration
		want    *spb.ServiceStatus
		wantErr error
	}{
		{
			name: "ProcessMetricsDisabled",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return nil, nil
				},
			},
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectProcessMetrics: false,
				},
			},
			want: &spb.ServiceStatus{
				Name:           "Process Metrics",
				State:          spb.State_FAILURE_STATE,
				IamPermissions: []*spb.IAMPermission{},
				ConfigValues: []*spb.ConfigValue{
					{Name: "collect_process_metrics", Value: "false", IsDefault: true},
					{Name: "process_metrics_frequency", Value: "0", IsDefault: false},
					{Name: "process_metrics_to_skip", Value: "[]", IsDefault: true},
					{Name: "slow_process_metrics_frequency", Value: "0", IsDefault: false},
				},
			},
		},
		{
			name: "PermissionsNotGranted",
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectProcessMetrics:       true,
					ProcessMetricsFrequency:     10,
					ProcessMetricsToSkip:        []string{"test1", "test2"},
					SlowProcessMetricsFrequency: 20,
				},
			},
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": false,
						"monitoring.timeSeries.list":   true,
					}, nil
				},
				CloudProps: &iipb.CloudProperties{
					ProjectId: "test-project",
					Scopes:    []string{requiredScope},
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Process Metrics",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_FAILURE_STATE,
					},
					{
						Name:    "monitoring.timeSeries.list",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "collect_process_metrics", Value: "true", IsDefault: false},
					{Name: "process_metrics_frequency", Value: "10", IsDefault: false},
					{Name: "process_metrics_to_skip", Value: "[test1 test2]", IsDefault: false},
					{Name: "slow_process_metrics_frequency", Value: "20", IsDefault: false},
				},
				ErrorMessage: "IAM permissions not granted",
			},
		},
		{
			name: "UsrSapNotExecutable",
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectProcessMetrics:       true,
					ProcessMetricsFrequency:     10,
					ProcessMetricsToSkip:        []string{"test1", "test2"},
					SlowProcessMetricsFrequency: 20,
				},
			},
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				stat: func(name string) (os.FileInfo, error) {
					return &mockFileInfo{perm: 0100}, nil
				},
				CloudProps: &iipb.CloudProperties{
					ProjectId: "test-project",
					Scopes:    []string{requiredScope},
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Process Metrics",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "collect_process_metrics", Value: "true", IsDefault: false},
					{Name: "process_metrics_frequency", Value: "10", IsDefault: false},
					{Name: "process_metrics_to_skip", Value: "[test1 test2]", IsDefault: false},
					{Name: "slow_process_metrics_frequency", Value: "20", IsDefault: false},
				},
				ErrorMessage: "/usr/sap needs to be executable. Run 'sudo chmod +x /usr/sap'",
			},
		},
		{
			name: "ProcessMetricsEnabled",
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectProcessMetrics:       true,
					ProcessMetricsFrequency:     10,
					ProcessMetricsToSkip:        []string{"test1", "test2"},
					SlowProcessMetricsFrequency: 20,
				},
			},
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				stat: func(name string) (os.FileInfo, error) {
					return &mockFileInfo{perm: 0111}, nil
				},
				CloudProps: &iipb.CloudProperties{
					ProjectId: "test-project",
					Scopes:    []string{requiredScope},
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Process Metrics",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_SUCCESS_STATE,
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "collect_process_metrics", Value: "true", IsDefault: false},
					{Name: "process_metrics_frequency", Value: "10", IsDefault: false},
					{Name: "process_metrics_to_skip", Value: "[test1 test2]", IsDefault: false},
					{Name: "slow_process_metrics_frequency", Value: "20", IsDefault: false},
				},
			},
		},
		{
			name: "ProcessMetricsWithSecret_Success",
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectProcessMetrics:       true,
					ProcessMetricsFrequency:     10,
					ProcessMetricsToSkip:        []string{"test1", "test2"},
					SlowProcessMetricsFrequency: 20,
					HanaMetricsConfig: &cpb.HANAMetricsConfig{
						HanaDbPasswordSecretName: "my-secret",
					},
				},
			},
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					if serviceName == secretManagerLabel {
						if r.SecretName != "my-secret" {
							return nil, fmt.Errorf("unexpected secret name: %v", r.SecretName)
						}
						return map[string]bool{
							"secretmanager.versions.access": true,
						}, nil
					}
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				stat: func(name string) (os.FileInfo, error) {
					return &mockFileInfo{perm: 0111}, nil
				},
				CloudProps: &iipb.CloudProperties{
					ProjectId: "test-project",
					Scopes:    []string{requiredScope},
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Process Metrics",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_SUCCESS_STATE,
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
					{
						Name:    "secretmanager.versions.access",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "collect_process_metrics", Value: "true", IsDefault: false},
					{Name: "process_metrics_frequency", Value: "10", IsDefault: false},
					{Name: "process_metrics_to_skip", Value: "[test1 test2]", IsDefault: false},
					{Name: "slow_process_metrics_frequency", Value: "20", IsDefault: false},
				},
			},
		},
		{
			name: "ProcessMetricsWithSecret_Failure",
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectProcessMetrics:       true,
					ProcessMetricsFrequency:     10,
					ProcessMetricsToSkip:        []string{"test1", "test2"},
					SlowProcessMetricsFrequency: 20,
					HanaMetricsConfig: &cpb.HANAMetricsConfig{
						HanaDbPasswordSecretName: "my-secret",
					},
				},
			},
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					if serviceName == secretManagerLabel {
						if r.SecretName != "my-secret" {
							return nil, fmt.Errorf("unexpected secret name: %v", r.SecretName)
						}
						return map[string]bool{
							"secretmanager.versions.access": false,
						}, nil
					}
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				stat: func(name string) (os.FileInfo, error) {
					return &mockFileInfo{perm: 0111}, nil
				},
				CloudProps: &iipb.CloudProperties{
					ProjectId: "test-project",
					Scopes:    []string{requiredScope},
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Process Metrics",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
					{
						Name:    "secretmanager.versions.access",
						Granted: spb.State_FAILURE_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "collect_process_metrics", Value: "true", IsDefault: false},
					{Name: "process_metrics_frequency", Value: "10", IsDefault: false},
					{Name: "process_metrics_to_skip", Value: "[test1 test2]", IsDefault: false},
					{Name: "slow_process_metrics_frequency", Value: "20", IsDefault: false},
				},
				ErrorMessage: "IAM permissions not granted",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.s.processMetricsStatus(context.Background(), tc.config)
			if diff := cmp.Diff(tc.want, got, protocmp.Transform(), equateSpaces); diff != "" {
				t.Errorf("processMetricsStatus() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestHanaMonitoringMetricsStatus(t *testing.T) {
	tests := []struct {
		name    string
		s       Status
		want    *spb.ServiceStatus
		wantErr error
	}{
		{
			name: "HanaMonitoringDisabled",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return nil, nil
				},
				config: &cpb.Configuration{
					HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
						Enabled:               false,
						ConnectionTimeout:     &dpb.Duration{Seconds: 120},
						ExecutionThreads:      10,
						MaxConnectRetries:     wpb.Int32(1),
						QueryTimeoutSec:       300,
						SampleIntervalSec:     300,
						SendQueryResponseTime: false,
					},
				},
				createDBHandle: dbConnectorSuccess,
			},
			want: &spb.ServiceStatus{
				Name:  "HANA Monitoring Metrics",
				State: spb.State_FAILURE_STATE,
				ConfigValues: []*spb.ConfigValue{
					{Name: "connection_timeout", Value: "120", IsDefault: true},
					{Name: "enabled", Value: "false", IsDefault: true},
					{Name: "execution_threads", Value: "10", IsDefault: true},
					{Name: "max_connect_retries", Value: "1", IsDefault: true},
					{Name: "query_timeout_sec", Value: "300", IsDefault: true},
					{Name: "sample_interval_sec", Value: "300", IsDefault: true},
					{Name: "send_query_response_time", Value: "false", IsDefault: true},
				},
			},
		},
		{
			name: "PermissionsNotGranted",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.list":   false,
						"monitoring.timeSeries.create": false,
					}, nil
				},
				config: &cpb.Configuration{
					HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
						Enabled:               true,
						ConnectionTimeout:     &dpb.Duration{Seconds: 120},
						ExecutionThreads:      10,
						MaxConnectRetries:     wpb.Int32(1),
						QueryTimeoutSec:       300,
						SampleIntervalSec:     300,
						SendQueryResponseTime: false,
						HanaInstances: []*cpb.HANAInstance{
							{
								Name: "instance1",
								User: "user1",
								Host: "host1",
								Port: "1234",
							},
							{
								Name: "instance2",
								User: "user2",
								Host: "host2",
								Port: "5678",
							},
						},
					},
				},
				gceService: &fake.TestGCE{
					GetSecretResp: []string{"password1", "password2"},
					GetSecretErr:  []error{nil, nil},
				},
				createDBHandle: dbConnectorSuccess,
			},
			want: &spb.ServiceStatus{
				Name:            "HANA Monitoring Metrics",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ConfigValues: []*spb.ConfigValue{
					{Name: "connection_timeout", Value: "120", IsDefault: true},
					{Name: "enabled", Value: "true", IsDefault: false},
					{Name: "execution_threads", Value: "10", IsDefault: true},
					{Name: "max_connect_retries", Value: "1", IsDefault: true},
					{Name: "query_timeout_sec", Value: "300", IsDefault: true},
					{Name: "sample_interval_sec", Value: "300", IsDefault: true},
					{Name: "send_query_response_time", Value: "false", IsDefault: true},
				},
				ErrorMessage: "IAM permissions not granted",
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_FAILURE_STATE,
					},
					{
						Name:    "monitoring.timeSeries.list",
						Granted: spb.State_FAILURE_STATE,
					},
				},
			},
		},
		{
			name: "HanaMonitoringEnabled",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				config: &cpb.Configuration{
					HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
						Enabled:               true,
						ConnectionTimeout:     &dpb.Duration{Seconds: 120},
						ExecutionThreads:      10,
						MaxConnectRetries:     wpb.Int32(1),
						QueryTimeoutSec:       300,
						SampleIntervalSec:     300,
						SendQueryResponseTime: false,
						HanaInstances: []*cpb.HANAInstance{
							{
								Name: "instance1",
								User: "user1",
								Host: "host1",
								Port: "1234",
							},
							{
								Name: "instance2",
								User: "user2",
								Host: "host2",
								Port: "5678",
							},
						},
					},
				},
				gceService: &fake.TestGCE{
					GetSecretResp: []string{"password1", "password2"},
					GetSecretErr:  []error{nil, nil},
				},
				createDBHandle: dbConnectorSuccess,
			},
			want: &spb.ServiceStatus{
				Name:            "HANA Monitoring Metrics",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_SUCCESS_STATE,
				ConfigValues: []*spb.ConfigValue{
					{Name: "connection_timeout", Value: "120", IsDefault: true},
					{Name: "enabled", Value: "true", IsDefault: false},
					{Name: "execution_threads", Value: "10", IsDefault: true},
					{Name: "max_connect_retries", Value: "1", IsDefault: true},
					{Name: "query_timeout_sec", Value: "300", IsDefault: true},
					{Name: "sample_interval_sec", Value: "300", IsDefault: true},
					{Name: "send_query_response_time", Value: "false", IsDefault: true},
				},
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
			},
		},
		{
			name: "HanaMonitoringConnectionFailure",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				config: &cpb.Configuration{
					HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
						Enabled:               true,
						ConnectionTimeout:     &dpb.Duration{Seconds: 120},
						ExecutionThreads:      10,
						MaxConnectRetries:     wpb.Int32(1),
						QueryTimeoutSec:       300,
						SampleIntervalSec:     300,
						SendQueryResponseTime: false,
						HanaInstances: []*cpb.HANAInstance{
							{
								Name: "instance1",
								User: "user1",
								Host: "host1",
								Port: "1234",
							},
						},
					},
				},
				gceService: &fake.TestGCE{
					GetSecretResp: []string{"password1"},
					GetSecretErr:  []error{nil},
				},
				createDBHandle: dbConnectorFailure,
			},
			want: &spb.ServiceStatus{
				Name:            "HANA Monitoring Metrics",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ErrorMessage:    "Failed to connect to HANA instances: instance1",
				ConfigValues: []*spb.ConfigValue{
					{Name: "connection_timeout", Value: "120", IsDefault: true},
					{Name: "enabled", Value: "true", IsDefault: false},
					{Name: "execution_threads", Value: "10", IsDefault: true},
					{Name: "max_connect_retries", Value: "1", IsDefault: true},
					{Name: "query_timeout_sec", Value: "300", IsDefault: true},
					{Name: "sample_interval_sec", Value: "300", IsDefault: true},
					{Name: "send_query_response_time", Value: "false", IsDefault: true},
				},
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
			},
		},
		{
			name: "HanaMonitoringWithSecret_Success",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					if serviceName == secretManagerLabel {
						return map[string]bool{
							"secretmanager.versions.access": true,
						}, nil
					}
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				config: &cpb.Configuration{
					HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
						Enabled:               true,
						ConnectionTimeout:     &dpb.Duration{Seconds: 120},
						ExecutionThreads:      10,
						MaxConnectRetries:     wpb.Int32(1),
						QueryTimeoutSec:       300,
						SampleIntervalSec:     300,
						SendQueryResponseTime: false,
						HanaInstances: []*cpb.HANAInstance{
							{
								Name:       "instance1",
								User:       "user1",
								Host:       "host1",
								Port:       "1234",
								SecretName: "my-secret",
							},
						},
					},
				},
				gceService: &fake.TestGCE{
					GetSecretResp: []string{"password1"},
					GetSecretErr:  []error{nil},
				},
				createDBHandle: dbConnectorSuccess,
			},
			want: &spb.ServiceStatus{
				Name:            "HANA Monitoring Metrics",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_SUCCESS_STATE,
				ConfigValues: []*spb.ConfigValue{
					{Name: "connection_timeout", Value: "120", IsDefault: true},
					{Name: "enabled", Value: "true", IsDefault: false},
					{Name: "execution_threads", Value: "10", IsDefault: true},
					{Name: "max_connect_retries", Value: "1", IsDefault: true},
					{Name: "query_timeout_sec", Value: "300", IsDefault: true},
					{Name: "sample_interval_sec", Value: "300", IsDefault: true},
					{Name: "send_query_response_time", Value: "false", IsDefault: true},
				},
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
					{
						Name:    "secretmanager.versions.access",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
			},
		},
		{
			name: "HanaMonitoringWithSecret_Failure",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					if serviceName == secretManagerLabel {
						return map[string]bool{
							"secretmanager.versions.access": false,
						}, nil
					}
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				config: &cpb.Configuration{
					HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
						Enabled:               true,
						ConnectionTimeout:     &dpb.Duration{Seconds: 120},
						ExecutionThreads:      10,
						MaxConnectRetries:     wpb.Int32(1),
						QueryTimeoutSec:       300,
						SampleIntervalSec:     300,
						SendQueryResponseTime: false,
						HanaInstances: []*cpb.HANAInstance{
							{
								Name:       "instance1",
								User:       "user1",
								Host:       "host1",
								Port:       "1234",
								SecretName: "my-secret",
							},
						},
					},
				},
				gceService: &fake.TestGCE{
					GetSecretResp: []string{"password1"},
					GetSecretErr:  []error{nil},
				},
				createDBHandle: dbConnectorSuccess,
			},
			want: &spb.ServiceStatus{
				Name:            "HANA Monitoring Metrics",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ConfigValues: []*spb.ConfigValue{
					{Name: "connection_timeout", Value: "120", IsDefault: true},
					{Name: "enabled", Value: "true", IsDefault: false},
					{Name: "execution_threads", Value: "10", IsDefault: true},
					{Name: "max_connect_retries", Value: "1", IsDefault: true},
					{Name: "query_timeout_sec", Value: "300", IsDefault: true},
					{Name: "sample_interval_sec", Value: "300", IsDefault: true},
					{Name: "send_query_response_time", Value: "false", IsDefault: true},
				},
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
					{
						Name:    "secretmanager.versions.access",
						Granted: spb.State_FAILURE_STATE,
					},
				},
				ErrorMessage: "Secret Manager permissions not granted for some instances",
			},
		},
		{
			name: "HanaMonitoringSecondaryPassiveLocal_Pass",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				config: &cpb.Configuration{
					HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
						Enabled:               true,
						ConnectionTimeout:     &dpb.Duration{Seconds: 120},
						ExecutionThreads:      10,
						MaxConnectRetries:     wpb.Int32(1),
						QueryTimeoutSec:       300,
						SampleIntervalSec:     300,
						SendQueryResponseTime: false,
						HanaInstances: []*cpb.HANAInstance{
							{
								Name: "instance1",
								User: "user1",
								Host: "localhost",
								Port: "1234",
								Sid:  "HDB",
							},
						},
					},
				},
				gceService: &fake.TestGCE{
					GetSecretResp: []string{"password1"},
					GetSecretErr:  []error{nil},
				},
				createDBHandle: dbConnectorFailure,
				appsDiscovery:  fakeSecondaryDiscovery,
			},
			want: &spb.ServiceStatus{
				Name:            "HANA Monitoring Metrics",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_SUCCESS_STATE,
				ConfigValues: []*spb.ConfigValue{
					{Name: "connection_timeout", Value: "120", IsDefault: true},
					{Name: "enabled", Value: "true", IsDefault: false},
					{Name: "execution_threads", Value: "10", IsDefault: true},
					{Name: "max_connect_retries", Value: "1", IsDefault: true},
					{Name: "query_timeout_sec", Value: "300", IsDefault: true},
					{Name: "sample_interval_sec", Value: "300", IsDefault: true},
					{Name: "send_query_response_time", Value: "false", IsDefault: true},
				},
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
			},
		},
		{
			name: "HanaMonitoringSecondaryPassiveRemote_Fail",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				config: &cpb.Configuration{
					HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
						Enabled:               true,
						ConnectionTimeout:     &dpb.Duration{Seconds: 120},
						ExecutionThreads:      10,
						MaxConnectRetries:     wpb.Int32(1),
						QueryTimeoutSec:       300,
						SampleIntervalSec:     300,
						SendQueryResponseTime: false,
						HanaInstances: []*cpb.HANAInstance{
							{
								Name: "instance1",
								User: "user1",
								Host: "remote-vip",
								Port: "1234",
								Sid:  "HDB",
							},
						},
					},
				},
				gceService: &fake.TestGCE{
					GetSecretResp: []string{"password1"},
					GetSecretErr:  []error{nil},
				},
				createDBHandle: dbConnectorFailure,
				appsDiscovery:  fakeSecondaryDiscovery,
			},
			want: &spb.ServiceStatus{
				Name:            "HANA Monitoring Metrics",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ErrorMessage:    "Failed to connect to HANA instances: instance1",
				ConfigValues: []*spb.ConfigValue{
					{Name: "connection_timeout", Value: "120", IsDefault: true},
					{Name: "enabled", Value: "true", IsDefault: false},
					{Name: "execution_threads", Value: "10", IsDefault: true},
					{Name: "max_connect_retries", Value: "1", IsDefault: true},
					{Name: "query_timeout_sec", Value: "300", IsDefault: true},
					{Name: "sample_interval_sec", Value: "300", IsDefault: true},
					{Name: "send_query_response_time", Value: "false", IsDefault: true},
				},
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
			},
		},
		{
			name: "HanaMonitoringPrimaryFailure_Fail",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				config: &cpb.Configuration{
					HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
						Enabled:               true,
						ConnectionTimeout:     &dpb.Duration{Seconds: 120},
						ExecutionThreads:      10,
						MaxConnectRetries:     wpb.Int32(1),
						QueryTimeoutSec:       300,
						SampleIntervalSec:     300,
						SendQueryResponseTime: false,
						HanaInstances: []*cpb.HANAInstance{
							{
								Name: "instance1",
								User: "user1",
								Host: "localhost",
								Port: "1234",
								Sid:  "HDB",
							},
						},
					},
				},
				gceService: &fake.TestGCE{
					GetSecretResp: []string{"password1"},
					GetSecretErr:  []error{nil},
				},
				createDBHandle: dbConnectorFailure,
				appsDiscovery:  fakePrimaryDiscovery,
			},
			want: &spb.ServiceStatus{
				Name:            "HANA Monitoring Metrics",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ErrorMessage:    "Failed to connect to HANA instances: instance1",
				ConfigValues: []*spb.ConfigValue{
					{Name: "connection_timeout", Value: "120", IsDefault: true},
					{Name: "enabled", Value: "true", IsDefault: false},
					{Name: "execution_threads", Value: "10", IsDefault: true},
					{Name: "max_connect_retries", Value: "1", IsDefault: true},
					{Name: "query_timeout_sec", Value: "300", IsDefault: true},
					{Name: "sample_interval_sec", Value: "300", IsDefault: true},
					{Name: "send_query_response_time", Value: "false", IsDefault: true},
				},
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.s.hanaMonitoringMetricsStatus(context.Background(), tc.s.config)
			if diff := cmp.Diff(tc.want, got, protocmp.Transform(), equateSpaces); diff != "" {
				t.Errorf("hanaMonitoringMetricsStatus() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestHanaMonitoringMetricsStatusClosesDBHandles(t *testing.T) {
	var handles []*databaseconnector.DBHandle
	var gotParams []databaseconnector.Params

	s := Status{
		iamService: &iam.IAM{},
		permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
			return map[string]bool{"monitoring.timeSeries.create": true}, nil
		},
		createDBHandle: func(ctx context.Context, p databaseconnector.Params) (*databaseconnector.DBHandle, error) {
			gotParams = append(gotParams, p)
			h, err := databaseconnector.NewGoDBHandle(ctx, databaseconnector.Params{
				Username:        p.Username,
				Password:        "dummy-password",
				Host:            p.Host,
				Port:            p.Port,
				MaxOpenConns:    p.MaxOpenConns,
				MaxIdleConns:    p.MaxIdleConns,
				ConnMaxIdleTime: p.ConnMaxIdleTime,
			})
			if err != nil {
				return nil, err
			}
			handles = append(handles, h)
			return h, nil
		},
	}
	cfg := &cpb.Configuration{
		HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
			Enabled: true,
			HanaInstances: []*cpb.HANAInstance{
				{Name: "instance1", User: "user1", Host: "host1", Port: "30015", Password: "pw1"},
				{Name: "instance2", User: "user2", Host: "host2", Port: "30015", Password: "pw2"},
			},
		},
	}

	got := s.hanaMonitoringMetricsStatus(context.Background(), cfg)
	if got.GetFullyFunctional() != spb.State_SUCCESS_STATE {
		t.Fatalf("hanaMonitoringMetricsStatus() FullyFunctional = %v, want %v (err: %s)", got.GetFullyFunctional(), spb.State_SUCCESS_STATE, got.GetErrorMessage())
	}
	if len(handles) != 2 {
		t.Fatalf("created %d DB handles, want 2", len(handles))
	}
	for idx, h := range handles {
		if err := h.Ping(context.Background()); err == nil || !strings.Contains(err.Error(), "database is closed") {
			t.Errorf("handle[%d].Ping() = %v, want database closed error (DB handle was not closed)", idx, err)
		}
	}
	for idx, p := range gotParams {
		if p.MaxOpenConns != 1 || p.MaxIdleConns != -1 {
			t.Errorf("params[%d] pool limits = (MaxOpenConns=%d, MaxIdleConns=%d), want (1, -1)", idx, p.MaxOpenConns, p.MaxIdleConns)
		}
		if p.PingSpec == nil || p.PingSpec.Timeout != hanaPingTimeout {
			t.Errorf("params[%d].PingSpec = %+v, want Timeout=%v", idx, p.PingSpec, hanaPingTimeout)
		}
	}
}

func TestHanaMonitoringMetricsStatusUsesDaemonHealthCheck(t *testing.T) {
	tests := []struct {
		name              string
		instance          *cpb.HANAInstance
		healthCheck       HANAHealthCheckFunc
		appsDiscovery     appsDiscoveryFunc
		wantFunctional    spb.State
		wantErrorContains string
	}{
		{
			name:     "Connected",
			instance: &cpb.HANAInstance{Name: "instance1", Host: "host1", User: "user1", Port: "30015"},
			healthCheck: func(i *cpb.HANAInstance) (bool, bool, error) {
				return true, true, nil
			},
			wantFunctional: spb.State_SUCCESS_STATE,
		},
		{
			name:     "Disconnected",
			instance: &cpb.HANAInstance{Name: "instance1", Host: "host1", User: "user1", Port: "30015"},
			healthCheck: func(i *cpb.HANAInstance) (bool, bool, error) {
				return false, true, errors.New("authentication failed")
			},
			wantFunctional:    spb.State_FAILURE_STATE,
			wantErrorContains: "Failed to connect to HANA instances: instance1",
		},
		{
			name:     "SecondaryPassiveLocalAllowed",
			instance: &cpb.HANAInstance{Name: "instance1", Host: "localhost", User: "user1", Port: "30015", Sid: "HDB"},
			healthCheck: func(i *cpb.HANAInstance) (bool, bool, error) {
				return false, true, errors.New("connection refused")
			},
			appsDiscovery:  fakeSecondaryDiscovery,
			wantFunctional: spb.State_SUCCESS_STATE,
		},
		{
			name:     "InitialCheckInProgress",
			instance: &cpb.HANAInstance{Name: "instance1", Host: "host1", User: "user1", Port: "30015"},
			healthCheck: func(i *cpb.HANAInstance) (bool, bool, error) {
				return false, false, nil
			},
			wantFunctional:    spb.State_UNSPECIFIED_STATE,
			wantErrorContains: "connection check in progress",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			createCalled := false
			s := Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{"monitoring.timeSeries.create": true}, nil
				},
				createDBHandle: func(ctx context.Context, p databaseconnector.Params) (*databaseconnector.DBHandle, error) {
					createCalled = true
					return nil, errors.New("unexpected direct DB probe")
				},
				HANAHealthCheck: tc.healthCheck,
				appsDiscovery:   tc.appsDiscovery,
			}
			cfg := &cpb.Configuration{
				HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
					Enabled:       true,
					HanaInstances: []*cpb.HANAInstance{tc.instance},
				},
			}

			got := s.hanaMonitoringMetricsStatus(context.Background(), cfg)
			if createCalled {
				t.Error("createDBHandle was called despite HANAHealthCheck being configured")
			}
			if got.GetFullyFunctional() != tc.wantFunctional {
				t.Errorf("FullyFunctional = %v, want %v (err: %s)", got.GetFullyFunctional(), tc.wantFunctional, got.GetErrorMessage())
			}
			if tc.wantErrorContains != "" && !strings.Contains(got.GetErrorMessage(), tc.wantErrorContains) {
				t.Errorf("ErrorMessage = %q, want substring %q", got.GetErrorMessage(), tc.wantErrorContains)
			}
		})
	}
}

func TestHanaMonitoringMetricsStatusAuthFailureBackoff(t *testing.T) {
	probeCounts := map[string]int{}
	s := Status{
		iamService: &iam.IAM{},
		permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
			return map[string]bool{"monitoring.timeSeries.create": true}, nil
		},
		createDBHandle: func(ctx context.Context, p databaseconnector.Params) (*databaseconnector.DBHandle, error) {
			probeCounts[p.Host]++
			if p.Host == "bad-auth-host" {
				return nil, errors.New("SQL Error 10 - authentication failed")
			}
			return databaseconnector.NewGoDBHandle(ctx, databaseconnector.Params{
				Username: p.Username,
				Password: "dummy-password",
				Host:     p.Host,
				Port:     p.Port,
			})
		},
	}
	cfg := &cpb.Configuration{
		HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
			Enabled: true,
			HanaInstances: []*cpb.HANAInstance{
				{Name: "bad-inst", User: "user1", Host: "bad-auth-host", Port: "30015", Password: "wrong"},
				{Name: "good-inst", User: "user2", Host: "good-host", Port: "30015", Password: "right"},
			},
		},
	}

	// Simulate 3 consecutive 60-second status ticks.
	for tick := 1; tick <= 3; tick++ {
		got := s.hanaMonitoringMetricsStatus(context.Background(), cfg)
		if got.GetFullyFunctional() != spb.State_FAILURE_STATE {
			t.Fatalf("tick %d: FullyFunctional = %v, want %v", tick, got.GetFullyFunctional(), spb.State_FAILURE_STATE)
		}
		if !strings.Contains(got.GetErrorMessage(), "bad-inst") {
			t.Errorf("tick %d: ErrorMessage = %q, want bad-inst", tick, got.GetErrorMessage())
		}
	}

	if probeCounts["bad-auth-host"] != 1 {
		t.Errorf("bad-auth-host probe count = %d, want 1 (must back off after auth error)", probeCounts["bad-auth-host"])
	}
	if probeCounts["good-host"] != 3 {
		t.Errorf("good-host probe count = %d, want 3", probeCounts["good-host"])
	}
}

func TestHanaMonitoringMetricsStatusHDBUserstoreKeyAuthBackoff(t *testing.T) {
	probeCounts := map[string]int{}
	s := Status{
		iamService: &iam.IAM{},
		permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
			return map[string]bool{"monitoring.timeSeries.create": true}, nil
		},
		createDBHandle: func(ctx context.Context, p databaseconnector.Params) (*databaseconnector.DBHandle, error) {
			probeCounts[p.SID]++
			if p.SID == "HDB" {
				return nil, errors.New("command failed with exit code 332, stderr: * 332: user is locked; try again later SQLSTATE: 28000")
			}
			return databaseconnector.NewCMDDBHandle(p)
		},
	}
	cfg := &cpb.Configuration{
		HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
			Enabled: true,
			HanaInstances: []*cpb.HANAInstance{
				{Name: "shared-name", Sid: "HDB", HdbuserstoreKey: "MON_KEY"},
				{Name: "shared-name", Sid: "PRD", HdbuserstoreKey: "MON_KEY"},
			},
		},
	}

	for tick := 1; tick <= 3; tick++ {
		got := s.hanaMonitoringMetricsStatus(context.Background(), cfg)
		if got.GetFullyFunctional() != spb.State_FAILURE_STATE {
			t.Fatalf("tick %d: FullyFunctional = %v, want %v", tick, got.GetFullyFunctional(), spb.State_FAILURE_STATE)
		}
	}

	if probeCounts["HDB"] != 1 {
		t.Errorf("SID HDB probe count = %d, want 1 (must back off after hdbsql auth lockout)", probeCounts["HDB"])
	}
	if probeCounts["PRD"] != 3 {
		t.Errorf("SID PRD probe count = %d, want 3 (must be disambiguated by SID)", probeCounts["PRD"])
	}
}

func TestHanaMonitoringMetricsStatusSecondaryPassiveAuthErrorNotLatched(t *testing.T) {
	s := Status{
		iamService: &iam.IAM{},
		permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
			return map[string]bool{"monitoring.timeSeries.create": true}, nil
		},
		createDBHandle: func(ctx context.Context, p databaseconnector.Params) (*databaseconnector.DBHandle, error) {
			return nil, errors.New("SQL Error 10 - authentication failed")
		},
		appsDiscovery: fakeSecondaryDiscovery,
	}
	cfg := &cpb.Configuration{
		HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
			Enabled: true,
			HanaInstances: []*cpb.HANAInstance{
				{Name: "secondary-local", User: "user1", Host: "localhost", Port: "30015", Sid: "HDB", Password: "pw"},
			},
		},
	}

	// Across multiple ticks, a local passive secondary must remain SUCCESS_STATE
	// and not be latched into auth-failure suppression.
	for tick := 1; tick <= 2; tick++ {
		got := s.hanaMonitoringMetricsStatus(context.Background(), cfg)
		if got.GetFullyFunctional() != spb.State_SUCCESS_STATE {
			t.Fatalf("tick %d: FullyFunctional = %v, want %v (err: %s)", tick, got.GetFullyFunctional(), spb.State_SUCCESS_STATE, got.GetErrorMessage())
		}
	}
}

func TestWorkloadManagerStatus(t *testing.T) {
	tests := []struct {
		name   string
		s      Status
		config *cpb.Configuration
		want   *spb.ServiceStatus
	}{
		{
			name: "WorkloadManagerDisabled",
			s:    Status{},
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectWorkloadValidationMetrics: &wpb.BoolValue{Value: false},
				},
			},
			want: &spb.ServiceStatus{
				Name:  "Workload Manager Evaluation",
				State: spb.State_FAILURE_STATE,
				ConfigValues: []*spb.ConfigValue{
					{Name: "collect_workload_validation_metrics", Value: "false", IsDefault: false},
					{Name: "config_target_environment", Value: "TARGET_ENVIRONMENT_UNSPECIFIED", IsDefault: false},
					{Name: "fetch_latest_config", Value: "false", IsDefault: true},
					{Name: "workload_validation_db_metrics_frequency", Value: "0", IsDefault: false},
					{Name: "workload_validation_metrics_frequency", Value: "0", IsDefault: false},
				},
			},
		},
		{
			name: "PermissionsNotGranted",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": false,
					}, nil
				},
				CloudProps: &iipb.CloudProperties{
					ProjectId: "test-project",
					Scopes:    []string{requiredScope},
				},
			},
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectWorkloadValidationMetrics: &wpb.BoolValue{Value: true},
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{
						ConfigTargetEnvironment: cpb.TargetEnvironment_TARGET_ENVIRONMENT_UNSPECIFIED,
						FetchLatestConfig:       &wpb.BoolValue{Value: true},
					},
					WorkloadValidationDbMetricsFrequency: 3600,
					WorkloadValidationMetricsFrequency:   300,
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Workload Manager Evaluation",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_FAILURE_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "collect_workload_validation_metrics", Value: "true", IsDefault: true},
					{Name: "config_target_environment", Value: "TARGET_ENVIRONMENT_UNSPECIFIED", IsDefault: false},
					{Name: "fetch_latest_config", Value: "true", IsDefault: false},
					{Name: "workload_validation_db_metrics_frequency", Value: "3600", IsDefault: true},
					{Name: "workload_validation_metrics_frequency", Value: "300", IsDefault: true},
				},
				ErrorMessage: "IAM permissions not granted",
			},
		},
		{
			name: "Success",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				CloudProps: &iipb.CloudProperties{
					ProjectId: "test-project",
					Scopes:    []string{requiredScope},
				},
			},
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectWorkloadValidationMetrics: &wpb.BoolValue{Value: true},
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{
						ConfigTargetEnvironment: cpb.TargetEnvironment_PRODUCTION,
						FetchLatestConfig:       &wpb.BoolValue{Value: true},
					},
					WorkloadValidationDbMetricsFrequency: 3600,
					WorkloadValidationMetricsFrequency:   300,
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Workload Manager Evaluation",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_SUCCESS_STATE,
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "collect_workload_validation_metrics", Value: "true", IsDefault: true},
					{Name: "config_target_environment", Value: "PRODUCTION", IsDefault: true},
					{Name: "fetch_latest_config", Value: "true", IsDefault: false},
					{Name: "workload_validation_db_metrics_frequency", Value: "3600", IsDefault: true},
					{Name: "workload_validation_metrics_frequency", Value: "300", IsDefault: true},
				},
			},
		},
		{
			name: "ErrorGettingPermissions",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return nil, fmt.Errorf("error getting permissions")
				},
				CloudProps: &iipb.CloudProperties{
					ProjectId: "test-project",
					Scopes:    []string{requiredScope},
				},
			},
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectWorkloadValidationMetrics: &wpb.BoolValue{Value: true},
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{
						ConfigTargetEnvironment: cpb.TargetEnvironment_PRODUCTION,
						FetchLatestConfig:       &wpb.BoolValue{Value: true},
					},
					WorkloadValidationDbMetricsFrequency: 3600,
					WorkloadValidationMetricsFrequency:   300,
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Workload Manager Evaluation",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_ERROR_STATE,
				IamPermissions:  nil,
				ErrorMessage:    "Error checking IAM permissions: error getting permissions",
				ConfigValues: []*spb.ConfigValue{
					{Name: "collect_workload_validation_metrics", Value: "true", IsDefault: true},
					{Name: "config_target_environment", Value: "PRODUCTION", IsDefault: true},
					{Name: "fetch_latest_config", Value: "true", IsDefault: false},
					{Name: "workload_validation_db_metrics_frequency", Value: "3600", IsDefault: true},
					{Name: "workload_validation_metrics_frequency", Value: "300", IsDefault: true},
				},
			},
		},
		{
			name: "WorkloadManagerWithSecret_Success",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					if serviceName == secretManagerLabel {
						return map[string]bool{
							"secretmanager.versions.access": true,
						}, nil
					}
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				CloudProps: &iipb.CloudProperties{
					ProjectId: "test-project",
					Scopes:    []string{requiredScope},
				},
			},
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectWorkloadValidationMetrics: &wpb.BoolValue{Value: true},
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{
						ConfigTargetEnvironment: cpb.TargetEnvironment_PRODUCTION,
						FetchLatestConfig:       &wpb.BoolValue{Value: true},
					},
					WorkloadValidationDbMetricsFrequency: 3600,
					WorkloadValidationMetricsFrequency:   300,
					WorkloadValidationDbMetricsConfig: &cpb.HANAMetricsConfig{
						HanaDbPasswordSecretName: "my-secret",
					},
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Workload Manager Evaluation",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_SUCCESS_STATE,
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
					{
						Name:    "secretmanager.versions.access",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "collect_workload_validation_metrics", Value: "true", IsDefault: true},
					{Name: "config_target_environment", Value: "PRODUCTION", IsDefault: true},
					{Name: "fetch_latest_config", Value: "true", IsDefault: false},
					{Name: "workload_validation_db_metrics_frequency", Value: "3600", IsDefault: true},
					{Name: "workload_validation_metrics_frequency", Value: "300", IsDefault: true},
				},
			},
		},
		{
			name: "WorkloadManagerWithSecret_Failure",
			s: Status{
				iamService: &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					if serviceName == secretManagerLabel {
						return map[string]bool{
							"secretmanager.versions.access": false,
						}, nil
					}
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				CloudProps: &iipb.CloudProperties{
					ProjectId: "test-project",
					Scopes:    []string{requiredScope},
				},
			},
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectWorkloadValidationMetrics: &wpb.BoolValue{Value: true},
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{
						ConfigTargetEnvironment: cpb.TargetEnvironment_PRODUCTION,
						FetchLatestConfig:       &wpb.BoolValue{Value: true},
					},
					WorkloadValidationDbMetricsFrequency: 3600,
					WorkloadValidationMetricsFrequency:   300,
					WorkloadValidationDbMetricsConfig: &cpb.HANAMetricsConfig{
						HanaDbPasswordSecretName: "my-secret",
					},
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Workload Manager Evaluation",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
					{
						Name:    "secretmanager.versions.access",
						Granted: spb.State_FAILURE_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "collect_workload_validation_metrics", Value: "true", IsDefault: true},
					{Name: "config_target_environment", Value: "PRODUCTION", IsDefault: true},
					{Name: "fetch_latest_config", Value: "true", IsDefault: false},
					{Name: "workload_validation_db_metrics_frequency", Value: "3600", IsDefault: true},
					{Name: "workload_validation_metrics_frequency", Value: "300", IsDefault: true},
				},
				ErrorMessage: "IAM permissions not granted",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.s.workloadManagerStatus(context.Background(), tc.config)
			if diff := cmp.Diff(tc.want, got, protocmp.Transform(), equateSpaces); diff != "" {
				t.Errorf("workloadManagerStatus() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestStatusHandler(t *testing.T) {
	tests := []struct {
		name    string
		s       Status
		want    *spb.AgentStatus
		wantErr error
	}{
		{
			name: "SuccessEmptyConfig",
			s: Status{
				readFile: func(string) ([]byte, error) {
					return nil, nil
				},
				backintReadFile: func(string) ([]byte, error) {
					return nil, nil
				},
				exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
					return commandlineexecutor.Result{StdOut: "enabled", StdErr: "", ExitCode: 0, Error: nil}
				},
				stat: func(name string) (os.FileInfo, error) {
					return &mockFileInfo{perm: 0077}, nil
				},
				readDir: func(dirname string) ([]fs.FileInfo, error) {
					return []fs.FileInfo{
						&mockFileInfo{perm: 0400},
					}, nil
				},
				CloudProps: &iipb.CloudProperties{
					Scopes: []string{requiredScope},
				},
				httpGet:        httpGetSuccess,
				createDBHandle: dbConnectorSuccess,
				iamService:     &iam.IAM{},
				arClient:       fakeArtifactRegistryClient([]string{""}),
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				Feature: allFeatures,
			},
			want: &spb.AgentStatus{
				AgentName:                       agentPackageName,
				InstalledVersion:                fmt.Sprintf("%s-%s", configuration.AgentVersion, configuration.AgentBuildChange),
				AvailableVersion:                "",
				SystemdServiceEnabled:           spb.State_SUCCESS_STATE,
				SystemdServiceRunning:           spb.State_SUCCESS_STATE,
				ConfigurationFilePath:           configuration.LinuxConfigPath,
				ConfigurationValid:              spb.State_SUCCESS_STATE,
				CloudApiAccessFullScopesGranted: spb.State_SUCCESS_STATE,
				KernelVersion:                   &spb.KernelVersion{RawString: "enabled"},
				InstanceUri:                     "projects//zones//instances/",
				Services: []*spb.ServiceStatus{
					{
						Name:            "Host Metrics",
						State:           spb.State_SUCCESS_STATE,
						FullyFunctional: spb.State_SUCCESS_STATE,
						IamPermissions: []*spb.IAMPermission{
							{Name: "monitoring.timeSeries.create", Granted: spb.State_SUCCESS_STATE},
						},
						ConfigValues: []*spb.ConfigValue{
							{Name: "provide_sap_host_agent_metrics", Value: "true", IsDefault: true},
						},
					},
					{
						Name:           "Process Metrics",
						State:          spb.State_FAILURE_STATE,
						IamPermissions: []*spb.IAMPermission{},
						ConfigValues: []*spb.ConfigValue{
							{Name: "collect_process_metrics", Value: "false", IsDefault: true},
							{Name: "process_metrics_frequency", Value: "0", IsDefault: false},
							{Name: "process_metrics_to_skip", Value: "[]", IsDefault: true},
							{Name: "slow_process_metrics_frequency", Value: "0", IsDefault: false},
						},
					},
					{
						Name:           "HANA Monitoring Metrics",
						State:          spb.State_FAILURE_STATE,
						IamPermissions: []*spb.IAMPermission{},
						ConfigValues: []*spb.ConfigValue{
							{Name: "connection_timeout", Value: "0", IsDefault: false},
							{Name: "enabled", Value: "false", IsDefault: true},
							{Name: "execution_threads", Value: "0", IsDefault: false},
							{Name: "max_connect_retries", Value: "0", IsDefault: false},
							{Name: "query_timeout_sec", Value: "0", IsDefault: false},
							{Name: "sample_interval_sec", Value: "0", IsDefault: false},
							{Name: "send_query_response_time", Value: "false", IsDefault: true},
						},
					},
					{
						Name:            "System Discovery",
						State:           spb.State_SUCCESS_STATE,
						FullyFunctional: spb.State_FAILURE_STATE,
						ErrorMessage:    "/usr/sap/sapservices has incorrect permissions. Got: 077, want: 0400",
						IamPermissions: []*spb.IAMPermission{
							{Name: "monitoring.timeSeries.create", Granted: spb.State_SUCCESS_STATE},
						},
						ConfigValues: []*spb.ConfigValue{
							{Name: "enable_discovery", Value: "true", IsDefault: true},
							{Name: "enable_workload_discovery", Value: "true", IsDefault: true},
							{Name: "sap_instances_update_frequency", Value: "60", IsDefault: true},
							{Name: "system_discovery_update_frequency", Value: "14400", IsDefault: true},
						},
					},
					{
						Name:            "Disk Snapshot",
						State:           spb.State_SUCCESS_STATE,
						FullyFunctional: spb.State_SUCCESS_STATE,
						IamPermissions: []*spb.IAMPermission{
							{Name: "monitoring.timeSeries.create", Granted: spb.State_SUCCESS_STATE},
						},
						ConfigValues: []*spb.ConfigValue{},
					},
					{
						Name:  "Workload Manager Evaluation",
						State: spb.State_SUCCESS_STATE,
						IamPermissions: []*spb.IAMPermission{
							{Name: "monitoring.timeSeries.create", Granted: spb.State_SUCCESS_STATE},
						},
						ConfigValues: []*spb.ConfigValue{
							{Name: "collect_workload_validation_metrics", Value: "true", IsDefault: true},
							{Name: "config_target_environment", Value: "PRODUCTION", IsDefault: true},
							{Name: "fetch_latest_config", Value: "false", IsDefault: true},
							{Name: "workload_validation_db_metrics_frequency", Value: "3600", IsDefault: true},
							{Name: "workload_validation_metrics_frequency", Value: "300", IsDefault: true},
						},
						FullyFunctional: spb.State_SUCCESS_STATE,
					},
				},
				References: []*spb.Reference{
					{
						Name: "Release notes",
						Url:  "https://cloud.google.com/solutions/sap/docs/agent-for-sap/whats-new",
					},
					{
						Name: "Guides",
						Url:  "https://cloud.google.com/solutions/sap/docs/agent-for-sap/latest/all-guides",
					},
				},
			},
		},
		{
			name: "SuccessAllEnabled",
			s: Status{
				readFile: func(string) ([]byte, error) {
					return []byte(`
{
  "provide_sap_host_agent_metrics": true,
  "log_level": "INFO",
  "log_to_cloud": true,
  "collection_configuration": {
    "collect_workload_validation_metrics": true,
    "collect_process_metrics": true
  },
  "discovery_configuration": {
    "enable_discovery": true
  },
  "hana_monitoring_configuration": {
    "enabled": true,
		"hana_instances": [
			{
				"name": "instance1",
				"user": "user1",
				"host": "host1",
				"port": "1234",
				"secret_name": "secret1"
			}
		]
  },
	"parameter_manager_config": {
		"project": "project-id",
		"location": "zone-id",
		"parameter_name": "parameter-name",
		"parameter_version": "latest"
	}
}
`), nil
				},
				backintReadFile: func(string) ([]byte, error) {
					return []byte(`
{
  "bucket": "fake-bucket",
  "log_to_cloud": true,
	"parallel_streams": 16,
	"threads": 1,
	"service_account_key": "fake-key"
}
`), nil
				},
				exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
					return commandlineexecutor.Result{StdOut: "", StdErr: "error", ExitCode: 0, Error: fmt.Errorf("error")}
				},
				CloudProps: &iipb.CloudProperties{
					Scopes:       []string{requiredScope},
					InstanceId:   "instance-id",
					InstanceName: "instance-name",
					ProjectId:    "project-id",
					Zone:         "zone-id",
				},
				stat: func(name string) (os.FileInfo, error) {
					return &mockFileInfo{perm: 0711}, nil
				},
				readDir: func(dirname string) ([]fs.FileInfo, error) {
					return []fs.FileInfo{
						&mockFileInfo{perm: 0400},
					}, nil
				},
				BackintParametersPath: "fake-path/backint-gcs/parameters.json",
				backintClient:         defaultStorageClient,
				arClient:              fakeArtifactRegistryClient([]string{"fake-version/0:1.10-1", "fake-version/0:1.1-2", "fake-version/0:1.2-3"}),
				httpGet:               httpGetSuccess,
				createDBHandle:        dbConnectorSuccess,
				iamService:            &iam.IAM{},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					res := map[string]bool{"monitoring.timeSeries.create": true}
					if serviceName == secretManagerLabel {
						return map[string]bool{"secretmanager.versions.access": true}, nil
					}
					if serviceName == "PARAMETER_MANAGER" {
						res["parametermanager.parameterVersions.get"] = true
						res["parametermanager.parameterVersions.list"] = true
						res["parametermanager.parameterVersions.render"] = true
					}
					return res, nil
				},

				fetchParameter: func(ctx context.Context, client *parametermanager.Client, project, location, name, version string) (*parametermanager.Resource, error) {
					return &parametermanager.Resource{Data: `{"provide_sap_host_agent_metrics": true}`}, nil
				},
				Feature: allFeatures,
			},
			want: &spb.AgentStatus{
				AgentName:                       agentPackageName,
				InstalledVersion:                fmt.Sprintf("%s-%s", configuration.AgentVersion, configuration.AgentBuildChange),
				AvailableVersion:                "1.10-1",
				SystemdServiceEnabled:           spb.State_ERROR_STATE,
				SystemdServiceRunning:           spb.State_ERROR_STATE,
				ConfigurationFilePath:           configuration.LinuxConfigPath,
				ConfigurationValid:              spb.State_SUCCESS_STATE,
				CloudApiAccessFullScopesGranted: spb.State_SUCCESS_STATE,
				InstanceUri:                     "projects/project-id/zones/zone-id/instances/instance-name",
				Services: []*spb.ServiceStatus{
					{
						Name:            "Host Metrics",
						State:           spb.State_SUCCESS_STATE,
						FullyFunctional: spb.State_SUCCESS_STATE,
						IamPermissions: []*spb.IAMPermission{
							{Name: "monitoring.timeSeries.create", Granted: spb.State_SUCCESS_STATE},
						},
						ConfigValues: []*spb.ConfigValue{
							{Name: "provide_sap_host_agent_metrics", Value: "true", IsDefault: true},
						},
					},
					{
						Name:            "Process Metrics",
						State:           spb.State_SUCCESS_STATE,
						FullyFunctional: spb.State_SUCCESS_STATE,
						IamPermissions: []*spb.IAMPermission{
							{Name: "monitoring.timeSeries.create", Granted: spb.State_SUCCESS_STATE},
						},
						ConfigValues: []*spb.ConfigValue{
							{Name: "collect_process_metrics", Value: "true", IsDefault: false},
							{Name: "process_metrics_frequency", Value: "30", IsDefault: true},
							{Name: "process_metrics_to_skip", Value: "[]", IsDefault: true},
							{Name: "slow_process_metrics_frequency", Value: "120", IsDefault: true},
						},
					},
					{
						Name:            "HANA Monitoring Metrics",
						State:           spb.State_SUCCESS_STATE,
						FullyFunctional: spb.State_SUCCESS_STATE,
						IamPermissions: []*spb.IAMPermission{
							{Name: "monitoring.timeSeries.create", Granted: spb.State_SUCCESS_STATE},
							{Name: "secretmanager.versions.access", Granted: spb.State_SUCCESS_STATE},
						},
						ConfigValues: []*spb.ConfigValue{
							{Name: "connection_timeout", Value: "120", IsDefault: true},
							{Name: "enabled", Value: "true", IsDefault: false},
							{Name: "execution_threads", Value: "10", IsDefault: true},
							{Name: "max_connect_retries", Value: "1", IsDefault: true},
							{Name: "query_timeout_sec", Value: "300", IsDefault: true},
							{Name: "sample_interval_sec", Value: "300", IsDefault: true},
							{Name: "send_query_response_time", Value: "false", IsDefault: true},
						},
					},
					{
						Name:            "System Discovery",
						State:           spb.State_SUCCESS_STATE,
						FullyFunctional: spb.State_SUCCESS_STATE,
						IamPermissions: []*spb.IAMPermission{
							{Name: "monitoring.timeSeries.create", Granted: spb.State_SUCCESS_STATE},
						},
						ConfigValues: []*spb.ConfigValue{
							{Name: "enable_discovery", Value: "true", IsDefault: true},
							{Name: "enable_workload_discovery", Value: "true", IsDefault: true},
							{Name: "sap_instances_update_frequency", Value: "60", IsDefault: true},
							{Name: "system_discovery_update_frequency", Value: "14400", IsDefault: true},
						},
					},
					{
						Name:            "Backint",
						State:           spb.State_SUCCESS_STATE,
						FullyFunctional: spb.State_SUCCESS_STATE,
						IamPermissions: []*spb.IAMPermission{
							{Name: "monitoring.timeSeries.create", Granted: spb.State_SUCCESS_STATE},
						},
						ConfigValues: []*spb.ConfigValue{
							{Name: "bucket", Value: "fake-bucket", IsDefault: false},
							{Name: "log_to_cloud", Value: "true", IsDefault: true},
							{Name: "param_file", Value: "fake-path/backint-gcs/parameters.json", IsDefault: false},
							{Name: "parallel_streams", Value: "16", IsDefault: false},
							{Name: "service_account_key", Value: "***", IsDefault: false},
							{Name: "threads", Value: "1", IsDefault: false},
						},
					},
					{
						Name:            "Disk Snapshot",
						State:           spb.State_SUCCESS_STATE,
						FullyFunctional: spb.State_SUCCESS_STATE,
						IamPermissions: []*spb.IAMPermission{
							{Name: "monitoring.timeSeries.create", Granted: spb.State_SUCCESS_STATE},
						},
						ConfigValues: []*spb.ConfigValue{},
					},
					{
						Name:  "Workload Manager Evaluation",
						State: spb.State_SUCCESS_STATE,
						IamPermissions: []*spb.IAMPermission{
							{Name: "monitoring.timeSeries.create", Granted: spb.State_SUCCESS_STATE},
						},
						ConfigValues: []*spb.ConfigValue{
							{Name: "collect_workload_validation_metrics", Value: "true", IsDefault: true},
							{Name: "config_target_environment", Value: "PRODUCTION", IsDefault: true},
							{Name: "fetch_latest_config", Value: "false", IsDefault: true},
							{Name: "workload_validation_db_metrics_frequency", Value: "3600", IsDefault: true},
							{Name: "workload_validation_metrics_frequency", Value: "300", IsDefault: true},
						},
						FullyFunctional: spb.State_SUCCESS_STATE,
					},
					{
						Name:            "Parameter Manager",
						State:           spb.State_SUCCESS_STATE,
						FullyFunctional: spb.State_SUCCESS_STATE,
						ConfigValues: []*spb.ConfigValue{
							{Name: "project", Value: "project-id"},
							{Name: "location", Value: "zone-id"},
							{Name: "parameter_name", Value: "parameter-name"},
							{Name: "parameter_version", Value: "latest"},
						},
						IamPermissions: []*spb.IAMPermission{
							{Name: "monitoring.timeSeries.create", Granted: spb.State_SUCCESS_STATE},
							{Name: "parametermanager.parameterVersions.get", Granted: spb.State_SUCCESS_STATE},
							{Name: "parametermanager.parameterVersions.list", Granted: spb.State_SUCCESS_STATE},
							{Name: "parametermanager.parameterVersions.render", Granted: spb.State_SUCCESS_STATE},
						},
					},
				},
				References: []*spb.Reference{
					{
						Name: "Release notes",
						Url:  "https://cloud.google.com/solutions/sap/docs/agent-for-sap/whats-new",
					},
					{
						Name: "Guides",
						Url:  "https://cloud.google.com/solutions/sap/docs/agent-for-sap/latest/all-guides",
					},
				},
			},
		},
		{
			name: "SuccessNoFeaturesEnabled",
			s: Status{
				readFile: func(string) ([]byte, error) {
					return nil, nil
				},
				backintReadFile: func(string) ([]byte, error) {
					return nil, nil
				},
				exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
					return commandlineexecutor.Result{StdOut: "enabled", StdErr: "", ExitCode: 0, Error: nil}
				},
				stat: func(name string) (os.FileInfo, error) {
					return &mockFileInfo{perm: 0077}, nil
				},
				readDir: func(dirname string) ([]fs.FileInfo, error) {
					return []fs.FileInfo{
						&mockFileInfo{perm: 0400},
					}, nil
				},
				CloudProps: &iipb.CloudProperties{
					Scopes: []string{requiredScope},
				},
				httpGet:        httpGetSuccess,
				createDBHandle: dbConnectorSuccess,
				iamService:     &iam.IAM{},
				arClient:       fakeArtifactRegistryClient([]string{""}),
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				Feature: "",
			},
			want: &spb.AgentStatus{
				AgentName:                       agentPackageName,
				InstalledVersion:                fmt.Sprintf("%s-%s", configuration.AgentVersion, configuration.AgentBuildChange),
				AvailableVersion:                "",
				SystemdServiceEnabled:           spb.State_SUCCESS_STATE,
				SystemdServiceRunning:           spb.State_SUCCESS_STATE,
				ConfigurationFilePath:           configuration.LinuxConfigPath,
				ConfigurationValid:              spb.State_SUCCESS_STATE,
				CloudApiAccessFullScopesGranted: spb.State_SUCCESS_STATE,
				KernelVersion:                   &spb.KernelVersion{RawString: "enabled"},
				InstanceUri:                     "projects//zones//instances/",
				Services:                        []*spb.ServiceStatus{},
				References: []*spb.Reference{
					{
						Name: "Release notes",
						Url:  "https://cloud.google.com/solutions/sap/docs/agent-for-sap/whats-new",
					},
					{
						Name: "Guides",
						Url:  "https://cloud.google.com/solutions/sap/docs/agent-for-sap/latest/all-guides",
					},
				},
			},
		},
		{
			name:    "StatusStructNotInitialized",
			s:       Status{},
			want:    nil,
			wantErr: cmpopts.AnyError,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, gotErr := test.s.statusHandler(context.Background())
			if diff := cmp.Diff(test.want, got, protocmp.Transform(), equateSpaces); diff != "" {
				t.Errorf("statusHandler() returned unexpected diff (-want +got):\n%s", diff)
			}
			if !cmp.Equal(gotErr, test.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("statusHandler()=%v want %v", gotErr, test.wantErr)
			}
		})
	}
}

func TestBackintStatusFailures(t *testing.T) {
	tests := []struct {
		name string
		s    Status
		want *spb.ServiceStatus
	}{
		{
			name: "NoBackintParametersFile",
			s: Status{
				backintReadFile: func(string) ([]byte, error) {
					return nil, nil
				},
			},
			want: nil,
		},
		{
			name: "FailedToParseBackintParametersFile",
			s: Status{
				backintReadFile: func(string) ([]byte, error) {
					return []byte(`
{
}
`), nil
				},
				BackintParametersPath: "fake-path/backint-gcs/parameters.json",
				backintClient:         defaultStorageClient,
			},
			want: &spb.ServiceStatus{
				Name:         "Backint",
				State:        spb.State_ERROR_STATE,
				ErrorMessage: `bucket must be provided`,
				ConfigValues: []*spb.ConfigValue{},
			},
		},
		{
			name: "IAMPermissionsNotGranted",
			s: Status{
				backintReadFile: func(string) ([]byte, error) {
					return []byte(`
{
  "bucket": "fake-bucket",
  "log_to_cloud": true,
	"threads": 1
}
`), nil
				},
				BackintParametersPath: "fake-path/backint-gcs/parameters.json",
				backintClient:         defaultStorageClient,
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"storage.objects.create":          false,
						"storage.objects.delete":          false,
						"storage.multipartUploads.create": false,
					}, nil
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Backint",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ErrorMessage:    "IAM permissions not granted",
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "storage.multipartUploads.create",
						Granted: spb.State_FAILURE_STATE,
					},
					{
						Name:    "storage.objects.create",
						Granted: spb.State_FAILURE_STATE,
					},
					{
						Name:    "storage.objects.delete",
						Granted: spb.State_FAILURE_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "bucket", Value: "fake-bucket", IsDefault: false},
					{Name: "log_to_cloud", Value: "true", IsDefault: true},
					{Name: "param_file", Value: "fake-path/backint-gcs/parameters.json", IsDefault: false},
					{Name: "threads", Value: "1", IsDefault: false},
				},
			},
		},
		{
			name: "PermissionsStatusFailure",
			s: Status{
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return nil, fmt.Errorf("error getting permissions")
				},
				backintReadFile: func(string) ([]byte, error) {
					return []byte(`
{
  "bucket": "fake-bucket",
  "log_to_cloud": true,
	"threads": 1
}
`), nil
				},
				BackintParametersPath: "fake-path/backint-gcs/parameters.json",
				backintClient:         defaultStorageClient,
			},
			want: &spb.ServiceStatus{
				Name:            "Backint",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_ERROR_STATE,
				ErrorMessage:    "Error checking IAM permissions: error getting permissions",
				IamPermissions:  nil,
				ConfigValues: []*spb.ConfigValue{
					{Name: "bucket", Value: "fake-bucket", IsDefault: false},
					{Name: "log_to_cloud", Value: "true", IsDefault: true},
					{Name: "param_file", Value: "fake-path/backint-gcs/parameters.json", IsDefault: false},
					{Name: "threads", Value: "1", IsDefault: false},
				},
			},
		},
		{
			name: "MultipartIAMPermissionsNotGranted",
			s: Status{
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					if serviceName == backintMultipartLabel {
						return map[string]bool{
							"storage.multipartUploads.create": false,
						}, nil
					}
					return map[string]bool{
						"storage.objects.create": true,
						"storage.objects.delete": true,
					}, nil
				},
				backintReadFile: func(string) ([]byte, error) {
					return []byte(`
{
  "bucket": "fake-bucket",
  "log_to_cloud": true,
	"threads": 1,
  "xml_multipart_upload": true
}
`), nil
				},
				BackintParametersPath: "fake-path/backint-gcs/parameters.json",
				backintClient:         defaultStorageClient,
			},
			want: &spb.ServiceStatus{
				Name:            "Backint",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ErrorMessage:    "IAM permissions not granted",
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "storage.objects.create",
						Granted: spb.State_SUCCESS_STATE,
					},
					{
						Name:    "storage.objects.delete",
						Granted: spb.State_SUCCESS_STATE,
					},
					{
						Name:    "storage.multipartUploads.create",
						Granted: spb.State_FAILURE_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "bucket", Value: "fake-bucket", IsDefault: false},
					{Name: "log_to_cloud", Value: "true", IsDefault: true},
					{Name: "param_file", Value: "fake-path/backint-gcs/parameters.json", IsDefault: false},
					{Name: "parallel_streams", Value: "16", IsDefault: false},
					{Name: "threads", Value: "1", IsDefault: false},
					{Name: "xml_multipart_upload", Value: "true", IsDefault: false},
				},
			},
		},
		{
			name: "FailedToConnectToBucket",
			s: Status{
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"storage.objects.create":          true,
						"storage.objects.delete":          true,
						"storage.multipartUploads.create": true,
					}, nil
				},
				backintReadFile: func(string) ([]byte, error) {
					return []byte(`
{
  "bucket": "bucket-does-not-exist",
  "log_to_cloud": true,
	"threads": 1
}
`), nil
				},
				BackintParametersPath: "fake-path/backint-gcs/parameters.json",
				backintClient:         defaultStorageClient,
			},
			want: &spb.ServiceStatus{
				Name:            "Backint",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ErrorMessage:    "Failed to connect to bucket",
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "storage.multipartUploads.create",
						Granted: spb.State_SUCCESS_STATE,
					},
					{
						Name:    "storage.objects.create",
						Granted: spb.State_SUCCESS_STATE,
					},
					{
						Name:    "storage.objects.delete",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "bucket", Value: "bucket-does-not-exist", IsDefault: false},
					{Name: "log_to_cloud", Value: "true", IsDefault: true},
					{Name: "param_file", Value: "fake-path/backint-gcs/parameters.json", IsDefault: false},
					{Name: "threads", Value: "1", IsDefault: false},
				},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := test.s.backintStatus(context.Background())
			if diff := cmp.Diff(test.want, got, protocmp.Transform(), equateSpaces); diff != "" {
				t.Errorf("backintStatus() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSystemDiscoveryStatusFailures(t *testing.T) {
	tests := []struct {
		name   string
		s      Status
		config *cpb.Configuration
		want   *spb.ServiceStatus
	}{
		{
			name: "FailedToStatSapServices",
			s: Status{
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				stat: func(name string) (os.FileInfo, error) {
					return nil, fmt.Errorf("failed to stat sapservices")
				},
				readDir: func(dirname string) ([]fs.FileInfo, error) {
					return nil, nil
				},
			},
			config: &cpb.Configuration{
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery: wpb.Bool(true),
				},
			},
			want: &spb.ServiceStatus{
				Name:            "System Discovery",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ErrorMessage:    "failed to stat sapservices",
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "enable_discovery", Value: "true", IsDefault: true},
					{Name: "enable_workload_discovery", Value: "false", IsDefault: false},
					{Name: "sap_instances_update_frequency", Value: "0", IsDefault: false},
					{Name: "system_discovery_update_frequency", Value: "0", IsDefault: false},
				},
			},
		},
		{
			name: "IAMPermissionsNotGranted",
			s: Status{
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": false,
					}, nil
				},
				stat: func(name string) (os.FileInfo, error) {
					return &mockFileInfo{perm: 0400}, nil
				},
				readDir: func(dirname string) ([]fs.FileInfo, error) {
					return nil, nil
				},
			},
			config: &cpb.Configuration{
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery: wpb.Bool(true),
				},
			},
			want: &spb.ServiceStatus{
				Name:            "System Discovery",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ErrorMessage:    "IAM permissions not granted",
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_FAILURE_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "enable_discovery", Value: "true", IsDefault: true},
					{Name: "enable_workload_discovery", Value: "false", IsDefault: false},
					{Name: "sap_instances_update_frequency", Value: "0", IsDefault: false},
					{Name: "system_discovery_update_frequency", Value: "0", IsDefault: false},
				},
			},
		},
		{
			name: "IAMPermissionsError",
			s: Status{
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return nil, fmt.Errorf("error getting permissions")
				},
				stat: func(name string) (os.FileInfo, error) {
					return &mockFileInfo{perm: 0400}, nil
				},
				readDir: func(dirname string) ([]fs.FileInfo, error) {
					return nil, nil
				},
			},
			config: &cpb.Configuration{
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery: wpb.Bool(true),
				},
			},
			want: &spb.ServiceStatus{
				Name:            "System Discovery",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_ERROR_STATE,
				ErrorMessage:    "Error checking IAM permissions: error getting permissions",
				IamPermissions:  nil,
				ConfigValues: []*spb.ConfigValue{
					{Name: "enable_discovery", Value: "true", IsDefault: true},
					{Name: "enable_workload_discovery", Value: "false", IsDefault: false},
					{Name: "sap_instances_update_frequency", Value: "0", IsDefault: false},
					{Name: "system_discovery_update_frequency", Value: "0", IsDefault: false},
				},
			},
		},
		{
			name: "FailedToReadDir",
			s: Status{
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				stat: func(name string) (os.FileInfo, error) {
					return &mockFileInfo{perm: 0400}, nil
				},
				readDir: func(dirname string) ([]fs.FileInfo, error) {
					return nil, fmt.Errorf("failed to read dir")
				},
			},
			config: &cpb.Configuration{
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery: wpb.Bool(true),
				},
			},
			want: &spb.ServiceStatus{
				Name:            "System Discovery",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ErrorMessage:    "failed to read dir",
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "enable_discovery", Value: "true", IsDefault: true},
					{Name: "enable_workload_discovery", Value: "false", IsDefault: false},
					{Name: "sap_instances_update_frequency", Value: "0", IsDefault: false},
					{Name: "system_discovery_update_frequency", Value: "0", IsDefault: false},
				},
			},
		},
		{
			name: "FileAndFolderDoesNotExist",
			s: Status{
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"monitoring.timeSeries.create": true,
					}, nil
				},
				stat: func(name string) (os.FileInfo, error) {
					return nil, os.ErrNotExist
				},
				readDir: func(dirname string) ([]fs.FileInfo, error) {
					return nil, os.ErrNotExist
				},
			},
			config: &cpb.Configuration{
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery: wpb.Bool(true),
				},
			},
			want: &spb.ServiceStatus{
				Name:            "System Discovery",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_SUCCESS_STATE,
				ErrorMessage:    "",
				IamPermissions: []*spb.IAMPermission{
					{
						Name:    "monitoring.timeSeries.create",
						Granted: spb.State_SUCCESS_STATE,
					},
				},
				ConfigValues: []*spb.ConfigValue{
					{Name: "enable_discovery", Value: "true", IsDefault: true},
					{Name: "enable_workload_discovery", Value: "false", IsDefault: false},
					{Name: "sap_instances_update_frequency", Value: "0", IsDefault: false},
					{Name: "system_discovery_update_frequency", Value: "0", IsDefault: false},
				},
			},
		},
		{
			name: "SystemDiscoveryDisabled",
			s:    Status{},
			config: &cpb.Configuration{
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery:                wpb.Bool(false),
					EnableWorkloadDiscovery:        wpb.Bool(false),
					SapInstancesUpdateFrequency:    dpb.New(time.Second * 0),
					SystemDiscoveryUpdateFrequency: dpb.New(time.Second * 0),
				},
			},
			want: &spb.ServiceStatus{
				Name:  "System Discovery",
				State: spb.State_FAILURE_STATE,
				ConfigValues: []*spb.ConfigValue{
					{Name: "enable_discovery", Value: "false", IsDefault: false},
					{Name: "enable_workload_discovery", Value: "false", IsDefault: false},
					{Name: "sap_instances_update_frequency", Value: "0", IsDefault: false},
					{Name: "system_discovery_update_frequency", Value: "0", IsDefault: false},
				},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := test.s.systemDiscoveryStatus(context.Background(), test.config)
			if diff := cmp.Diff(test.want, got, protocmp.Transform(), equateSpaces); diff != "" {
				t.Errorf("systemDiscoveryStatus() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestParameterManagerStatus(t *testing.T) {
	tests := []struct {
		name   string
		s      Status
		config *cpb.Configuration
		want   *spb.ServiceStatus
	}{
		{
			name:   "NilParameterManagerConfig_ReturnsUnspecifiedState",
			s:      Status{},
			config: &cpb.Configuration{},
			want:   nil,
		},
		{
			name: "MissingRequiredConfigFields_ReturnsFailureState",
			s: Status{
				CloudProps: &iipb.CloudProperties{Scopes: []string{requiredScope}},
			},
			config: &cpb.Configuration{
				ParameterManagerConfig: &cpb.ParameterManagerConfig{
					Project: "project",
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Parameter Manager",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ErrorMessage:    "Invalid Parameter Manager configuration: project, location, and parameter_name must be provided",
				ConfigValues: []*spb.ConfigValue{
					{Name: "project", Value: "project"},
					{Name: "location", Value: "", IsDefault: true},
					{Name: "parameter_name", Value: "", IsDefault: true},
					{Name: "parameter_version", Value: "", IsDefault: true},
				},
			},
		},
		{
			name: "CloudPropertiesNotAvailable_ReturnsFailureState",
			s:    Status{},
			config: &cpb.Configuration{
				ParameterManagerConfig: &cpb.ParameterManagerConfig{
					Project:       "project",
					Location:      "location",
					ParameterName: "name",
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Parameter Manager",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ErrorMessage:    "Cloud properties not available",
				ConfigValues: []*spb.ConfigValue{
					{Name: "project", Value: "project"},
					{Name: "location", Value: "location"},
					{Name: "parameter_name", Value: "name"},
					{Name: "parameter_version", Value: "", IsDefault: true},
				},
			},
		},
		{
			name: "MissingRequiredAPIScope_ReturnsFailureState",
			s: Status{
				CloudProps: &iipb.CloudProperties{Scopes: []string{"other-scope"}},
			},
			config: &cpb.Configuration{
				ParameterManagerConfig: &cpb.ParameterManagerConfig{
					Project:       "project",
					Location:      "location",
					ParameterName: "name",
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Parameter Manager",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ErrorMessage:    "Missing required scope for Parameter Manager API. Need: https://www.googleapis.com/auth/cloud-platform",
				ConfigValues: []*spb.ConfigValue{
					{Name: "project", Value: "project"},
					{Name: "location", Value: "location"},
					{Name: "parameter_name", Value: "name"},
					{Name: "parameter_version", Value: "", IsDefault: true},
				},
			},
		},
		{
			name: "IAMPermissionFetchFailure_ReturnsErrorState",
			s: Status{
				CloudProps: &iipb.CloudProperties{Scopes: []string{requiredScope}},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return nil, fmt.Errorf("error")
				},
			},
			config: &cpb.Configuration{
				ParameterManagerConfig: &cpb.ParameterManagerConfig{
					Project:       "project",
					Location:      "location",
					ParameterName: "name",
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Parameter Manager",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_ERROR_STATE,
				ErrorMessage:    "Error checking IAM permissions: error",
				ConfigValues: []*spb.ConfigValue{
					{Name: "project", Value: "project"},
					{Name: "location", Value: "location"},
					{Name: "parameter_name", Value: "name"},
					{Name: "parameter_version", Value: "", IsDefault: true},
				},
			},
		},
		{
			name: "RequiredIAMPermissionsNotGranted_ReturnsFailureState",
			s: Status{
				CloudProps: &iipb.CloudProperties{Scopes: []string{requiredScope}},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"parametermanager.parameterVersions.get": false,
					}, nil
				},
			},
			config: &cpb.Configuration{
				ParameterManagerConfig: &cpb.ParameterManagerConfig{
					Project:       "project",
					Location:      "location",
					ParameterName: "name",
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Parameter Manager",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ErrorMessage:    "IAM permissions not granted",
				ConfigValues: []*spb.ConfigValue{
					{Name: "project", Value: "project"},
					{Name: "location", Value: "location"},
					{Name: "parameter_name", Value: "name"},
					{Name: "parameter_version", Value: "", IsDefault: true},
				},
				IamPermissions: []*spb.IAMPermission{
					{Name: "parametermanager.parameterVersions.get", Granted: spb.State_FAILURE_STATE},
				},
			},
		},
		{
			name: "ParameterFetchFromManagerFailure_ReturnsFailureState",
			s: Status{
				CloudProps: &iipb.CloudProperties{Scopes: []string{requiredScope}},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"parametermanager.parameterVersions.get":    true,
						"parametermanager.parameterVersions.list":   true,
						"parametermanager.parameterVersions.render": true,
					}, nil
				},
				fetchParameter: func(ctx context.Context, client *parametermanager.Client, project, location, name, version string) (*parametermanager.Resource, error) {
					return nil, fmt.Errorf("error")
				},
			},
			config: &cpb.Configuration{
				ParameterManagerConfig: &cpb.ParameterManagerConfig{
					Project:       "project",
					Location:      "location",
					ParameterName: "name",
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Parameter Manager",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ErrorMessage:    "Failed to fetch configuration from Parameter Manager: error",
				ConfigValues: []*spb.ConfigValue{
					{Name: "project", Value: "project"},
					{Name: "location", Value: "location"},
					{Name: "parameter_name", Value: "name"},
					{Name: "parameter_version", Value: "", IsDefault: true},
				},
				IamPermissions: []*spb.IAMPermission{
					{Name: "parametermanager.parameterVersions.get", Granted: spb.State_SUCCESS_STATE},
					{Name: "parametermanager.parameterVersions.list", Granted: spb.State_SUCCESS_STATE},
					{Name: "parametermanager.parameterVersions.render", Granted: spb.State_SUCCESS_STATE},
				},
			},
		},
		{
			name: "MalformedParameterManagerConfigData_ReturnsFailureState",
			s: Status{
				CloudProps: &iipb.CloudProperties{Scopes: []string{requiredScope}},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"parametermanager.parameterVersions.get":    true,
						"parametermanager.parameterVersions.list":   true,
						"parametermanager.parameterVersions.render": true,
					}, nil
				},
				fetchParameter: func(ctx context.Context, client *parametermanager.Client, project, location, name, version string) (*parametermanager.Resource, error) {
					return &parametermanager.Resource{Data: "malformed"}, nil
				},
			},
			config: &cpb.Configuration{
				ParameterManagerConfig: &cpb.ParameterManagerConfig{
					Project:       "project",
					Location:      "location",
					ParameterName: "name",
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Parameter Manager",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_FAILURE_STATE,
				ErrorMessage:    "Failed to parse configuration from Parameter Manager: proto: syntax error (line 1:1): invalid value malformed",
				ConfigValues: []*spb.ConfigValue{
					{Name: "project", Value: "project"},
					{Name: "location", Value: "location"},
					{Name: "parameter_name", Value: "name"},
					{Name: "parameter_version", Value: "", IsDefault: true},
				},
				IamPermissions: []*spb.IAMPermission{
					{Name: "parametermanager.parameterVersions.get", Granted: spb.State_SUCCESS_STATE},
					{Name: "parametermanager.parameterVersions.list", Granted: spb.State_SUCCESS_STATE},
					{Name: "parametermanager.parameterVersions.render", Granted: spb.State_SUCCESS_STATE},
				},
			},
		},
		{
			name: "SuccessfulParameterFetchAndParse_ReturnsSuccessState",
			s: Status{
				CloudProps: &iipb.CloudProperties{Scopes: []string{requiredScope}},
				permissionsStatus: func(ctx context.Context, iamService permissions.IAMService, serviceName string, r *permissions.ResourceDetails) (map[string]bool, error) {
					return map[string]bool{
						"parametermanager.parameterVersions.get":    true,
						"parametermanager.parameterVersions.list":   true,
						"parametermanager.parameterVersions.render": true,
					}, nil
				},
				fetchParameter: func(ctx context.Context, client *parametermanager.Client, project, location, name, version string) (*parametermanager.Resource, error) {
					return &parametermanager.Resource{Data: `{"provide_sap_host_agent_metrics": true}`}, nil
				},
			},
			config: &cpb.Configuration{
				ParameterManagerConfig: &cpb.ParameterManagerConfig{
					Project:       "project",
					Location:      "location",
					ParameterName: "name",
				},
			},
			want: &spb.ServiceStatus{
				Name:            "Parameter Manager",
				State:           spb.State_SUCCESS_STATE,
				FullyFunctional: spb.State_SUCCESS_STATE,
				ConfigValues: []*spb.ConfigValue{
					{Name: "project", Value: "project"},
					{Name: "location", Value: "location"},
					{Name: "parameter_name", Value: "name"},
					{Name: "parameter_version", Value: "", IsDefault: true},
				},
				IamPermissions: []*spb.IAMPermission{
					{Name: "parametermanager.parameterVersions.get", Granted: spb.State_SUCCESS_STATE},
					{Name: "parametermanager.parameterVersions.list", Granted: spb.State_SUCCESS_STATE},
					{Name: "parametermanager.parameterVersions.render", Granted: spb.State_SUCCESS_STATE},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.s.parameterManagerStatus(t.Context(), tc.config)
			if diff := cmp.Diff(tc.want, got, protocmp.Transform(), equateSpaces); diff != "" {
				t.Errorf("parameterManagerStatus() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestIsLocalHost(t *testing.T) {
	tests := []struct {
		name         string
		host         string
		instanceName string
		want         bool
	}{
		{
			name: "Localhost",
			host: "localhost",
			want: true,
		},
		{
			name: "IPv4Loopback",
			host: "127.0.0.1",
			want: true,
		},
		{
			name: "IPv6Loopback",
			host: "::1",
			want: true,
		},
		{
			name: "Local",
			host: "local",
			want: true,
		},
		{
			name:         "InstanceNameMatch",
			host:         "sap-whpdb01",
			instanceName: "sap-whpdb01",
			want:         true,
		},
		{
			name:         "InstanceNameFQDN",
			host:         "sap-whpdb01.c.project.internal",
			instanceName: "sap-whpdb01",
			want:         true,
		},
		{
			name:         "RemoteHost",
			host:         "sap-whpdb00",
			instanceName: "sap-whpdb01",
			want:         false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := isLocalHost(tc.host, tc.instanceName)
			if got != tc.want {
				t.Errorf("isLocalHost(%q, %q) = %v, want %v", tc.host, tc.instanceName, got, tc.want)
			}
		})
	}
}

func TestIsSecondaryHANA(t *testing.T) {
	tests := []struct {
		name string
		s    Status
		sid  string
		want bool
	}{
		{
			name: "NilAppsDiscovery",
			s:    Status{},
			sid:  "HDB",
			want: false,
		},
		{
			name: "SecondaryHANA",
			s: Status{
				appsDiscovery: fakeSecondaryDiscovery,
			},
			sid:  "HDB",
			want: true,
		},
		{
			name: "SecondaryHANA_EmptySID",
			s: Status{
				appsDiscovery: fakeSecondaryDiscovery,
			},
			sid:  "",
			want: true,
		},
		{
			name: "PrimaryHANA",
			s: Status{
				appsDiscovery: fakePrimaryDiscovery,
			},
			sid:  "HDB",
			want: false,
		},
		{
			name: "NonMatchingSID",
			s: Status{
				appsDiscovery: fakeSecondaryDiscovery,
			},
			sid:  "OTHER",
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.s.isSecondaryHANA(context.Background(), tc.sid)
			if got != tc.want {
				t.Errorf("isSecondaryHANA() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMain(m *testing.M) {
	// Don't wait between retries in tests.
	retryDelay = 0
	os.Exit(m.Run())
}

func TestRetryOnce(t *testing.T) {
	errFail := errors.New("failure")
	tests := []struct {
		name string
		// Results returned by successive calls to the operation.
		results   []error
		wantErr   error
		wantCalls int
	}{
		{
			name:      "SucceedsFirstAttempt",
			results:   []error{nil},
			wantErr:   nil,
			wantCalls: 1,
		},
		{
			name:      "SucceedsOnRetry",
			results:   []error{errFail, nil},
			wantErr:   nil,
			wantCalls: 2,
		},
		{
			name:      "FailsBothAttempts",
			results:   []error{errFail, errFail},
			wantErr:   errFail,
			wantCalls: 2,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			gotErr := retryOnce(context.Background(), "test", func() error {
				calls++
				return tc.results[calls-1]
			})
			if !errors.Is(gotErr, tc.wantErr) || calls != tc.wantCalls {
				t.Errorf("retryOnce() = %v with %d calls, want %v with %d calls", gotErr, calls, tc.wantErr, tc.wantCalls)
			}
		})
	}
}

func TestRetryOnceStopsOnCanceledContext(t *testing.T) {
	oldDelay := retryDelay
	retryDelay = time.Hour
	defer func() { retryDelay = oldDelay }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	calls := 0
	gotErr := retryOnce(ctx, "test", func() error {
		calls++
		return errors.New("failure")
	})
	if gotErr == nil || calls != 1 {
		t.Errorf("retryOnce() with canceled context = %v with %d calls, want an error with 1 call", gotErr, calls)
	}
}
