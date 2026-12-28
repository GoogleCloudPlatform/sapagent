/*
Copyright 2022 Google LLC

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

package configuration

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"go.uber.org/zap/zapcore"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/parametermanager"

	dpb "google.golang.org/protobuf/types/known/durationpb"
	wpb "google.golang.org/protobuf/types/known/wrapperspb"
	cpb "github.com/GoogleCloudPlatform/sapagent/protos/configuration"
	iipb "github.com/GoogleCloudPlatform/sapagent/protos/instanceinfo"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"
)

func TestMain(t *testing.M) {
	log.SetupLoggingForTest()
	os.Exit(t.Run())
}

var (
	testAgentProps = &cpb.AgentProperties{Name: AgentName, Version: AgentVersion}
	testCloudProps = &iipb.CloudProperties{
		ProjectId:        "test-project",
		NumericProjectId: "123456789",
		InstanceId:       "test-instance",
		Zone:             "test-zone",
		InstanceName:     "test-instance-name",
		Image:            "test-image",
	}
	testHANAInstance = &cpb.HANAInstance{Name: "sample_instance1",
		Host:      "127.0.0.1",
		Port:      "30015",
		User:      "SYSTEM",
		Password:  "PASSWORD#",
		EnableSsl: false,
	}
	testDiscoveryProps = &cpb.DiscoveryConfiguration{
		EnableDiscovery:                &wpb.BoolValue{Value: false},
		SapInstancesUpdateFrequency:    &dpb.Duration{Seconds: 300},
		SystemDiscoveryUpdateFrequency: &dpb.Duration{Seconds: 300},
	}

	defaultDiscoveryProps = &cpb.DiscoveryConfiguration{
		EnableDiscovery:                &wpb.BoolValue{Value: true},
		SapInstancesUpdateFrequency:    &dpb.Duration{Seconds: 60},
		SystemDiscoveryUpdateFrequency: &dpb.Duration{Seconds: 4 * 60 * 60},
		EnableWorkloadDiscovery:        &wpb.BoolValue{Value: true},
	}

	//go:embed testdata/defaultHANAMonitoringQueries.json
	sampleHANAMonitoringConfigQueriesJSON []byte
	//go:embed testdata/sampleConfig.json
	testConfigWithHANAMonitoringConfigJSON []byte
	//go:embed testdata/systemConfig.json
	testConfigWithSapSystemConfigJSON []byte
)

func TestWrite(t *testing.T) {
	config := &cpb.Configuration{
		LogLevel:                   cpb.Configuration_INFO,
		LogToCloud:                 &wpb.BoolValue{Value: true},
		ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
	}
	f, err := os.CreateTemp("", "test_config")
	if err != nil {
		t.Fatalf("Failed to create temp file: %v", err)
	}
	defer os.Remove(f.Name())
	err = Write(config, f.Name(), WriteFileStrict)
	if err != nil {
		t.Fatalf("Write() got err: %v, want error: %t", err, false)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(f.Name())
		if err != nil {
			t.Fatalf("os.Stat(%q) failed: %v", f.Name(), err)
		}
		if gotPerm := fi.Mode().Perm(); gotPerm != 0600 {
			t.Errorf("Write() file mode = %04o, want 0600", gotPerm)
		}
	}
	contents, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatalf("Failed to read file: %v", err)
	}
	got := &cpb.Configuration{}
	if err := protojson.Unmarshal(contents, got); err != nil {
		t.Fatalf("Failed to unmarshal config: %v", err)
	}
	if diff := cmp.Diff(config, got, protocmp.Transform()); diff != "" {
		t.Errorf("Write() returned unexpected diff (-want +got):\n%s", diff)
	}
}

func TestReadFromFile(t *testing.T) {
	origFetchParameter := fetchParameter
	defer func() { fetchParameter = origFetchParameter }()
	tests := []struct {
		name          string
		path          string
		readFunc      ReadConfigFile
		want          *cpb.Configuration
		wantPMVersion string
		pmResource    *parametermanager.Resource
		pmErr         error
	}{
		{
			name: "FileReadError",
			readFunc: func(p string) ([]byte, error) {
				return nil, cmpopts.AnyError
			},
		},
		{
			name: "EmptyConfigFile",
			readFunc: func(p string) ([]byte, error) {
				return nil, nil
			},
		},
		{
			name: "ConfigFileWithContents",
			readFunc: func(p string) ([]byte, error) {
				fileContent := `{"provide_sap_host_agent_metrics": false, "cloud_properties": {"project_id": "config-project-id", "instance_id": "config-instance-id", "zone": "config-zone" } }`
				return []byte(fileContent), nil
			},
			want: &cpb.Configuration{
				CloudProperties: &iipb.CloudProperties{
					ProjectId:  "config-project-id",
					InstanceId: "config-instance-id",
					Zone:       "config-zone",
				},
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: false},
			},
		},
		{
			name: "ConfigWithHANAMonitoring",
			readFunc: func(p string) ([]byte, error) {
				return testConfigWithHANAMonitoringConfigJSON, nil
			},
			want: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: false},
				HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
					SampleIntervalSec: 300,
					QueryTimeoutSec:   300,
					ConnectionTimeout: &dpb.Duration{Seconds: 42},
					MaxConnectRetries: &wpb.Int32Value{Value: 5},
					HanaInstances: []*cpb.HANAInstance{
						&cpb.HANAInstance{Name: "sample_instance1",
							Host:      "127.0.0.1",
							Port:      "30015",
							User:      "SYSTEM",
							Password:  "PASSWORD",
							EnableSsl: false,
						},
					},
					Queries: []*cpb.Query{
						&cpb.Query{
							Name:    "host_queries",
							Enabled: true,
							Sql:     "sample sql",
							Columns: []*cpb.Column{
								&cpb.Column{
									Name:       "host",
									MetricType: cpb.MetricType_METRIC_LABEL,
									ValueType:  cpb.ValueType_VALUE_STRING,
								},
							},
						},
						&cpb.Query{Name: "custom_memory_utilization",
							Enabled: true,
							Sql:     "sample sql",
							Columns: []*cpb.Column{
								&cpb.Column{Name: "mem_used", MetricType: cpb.MetricType_METRIC_GAUGE, ValueType: cpb.ValueType_VALUE_INT64},
								&cpb.Column{Name: "resident_mem_used", MetricType: cpb.MetricType_METRIC_GAUGE, ValueType: cpb.ValueType_VALUE_INT64},
							},
						},
					},
				},
				CloudProperties: &iipb.CloudProperties{
					ProjectId:  "config-project-id",
					InstanceId: "config-instance-id",
					Zone:       "config-zone",
				},
			},
		},
		{
			name: "MalformedFConfigurationJsonFile",
			readFunc: func(p string) ([]byte, error) {
				fileContent := `{"provide_sap_host_agent_metrics": true, "cloud_properties": {"project_id": "config-project-id", "instance_id": "config-instance-id", "zone": "config-zone", } }`
				return []byte(fileContent), nil
			},
			want: &cpb.Configuration{ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true}},
		},
		{
			name: "ConfigWithSapSystem",
			readFunc: func(p string) ([]byte, error) {
				return testConfigWithSapSystemConfigJSON, nil
			},
			want: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: false},
				CloudProperties: &iipb.CloudProperties{
					ProjectId:  "config-project-id",
					InstanceId: "config-instance-id",
					Zone:       "config-zone",
				},
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery:                &wpb.BoolValue{Value: false},
					EnableWorkloadDiscovery:        &wpb.BoolValue{Value: false},
					SystemDiscoveryUpdateFrequency: &dpb.Duration{Seconds: 60},
					SapInstancesUpdateFrequency:    &dpb.Duration{Seconds: 10},
				},
			},
		},
		{
			name: "PMSuccess",
			readFunc: func(p string) ([]byte, error) {
				fileContent := `{"provide_sap_host_agent_metrics": true, "log_to_cloud": true, "parameter_manager_config": {"project":"p", "location":"l", "parameter_name":"n"}}`
				return []byte(fileContent), nil
			},
			pmResource: &parametermanager.Resource{
				Data:    `{"log_to_cloud": false}`,
				Version: "v1",
			},
			want: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
				LogToCloud:                 &wpb.BoolValue{Value: true},
				ParameterManagerConfig: &cpb.ParameterManagerConfig{
					Project: "p", Location: "l", ParameterName: "n",
				},
			},
			wantPMVersion: "v1",
		},
		{
			name: "PMFetchError",
			readFunc: func(p string) ([]byte, error) {
				fileContent := `{"provide_sap_host_agent_metrics": true, "log_to_cloud": true, "parameter_manager_config": {"project":"p", "location":"l", "parameter_name":"n"}}`
				return []byte(fileContent), nil
			},
			pmErr: errors.New("PM fetch error"),
			want: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
				LogToCloud:                 &wpb.BoolValue{Value: true},
				ParameterManagerConfig: &cpb.ParameterManagerConfig{
					Project: "p", Location: "l", ParameterName: "n",
				},
			},
		},
		{
			name: "PMInvalidJSON",
			readFunc: func(p string) ([]byte, error) {
				fileContent := `{"provide_sap_host_agent_metrics": true, "log_to_cloud": true, "parameter_manager_config": {"project":"p", "location":"l", "parameter_name":"n"}}`
				return []byte(fileContent), nil
			},
			pmResource: &parametermanager.Resource{
				Data: `{"log_to_cloud": false`,
			},
			want: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
				LogToCloud:                 &wpb.BoolValue{Value: true},
				ParameterManagerConfig: &cpb.ParameterManagerConfig{
					Project: "p", Location: "l", ParameterName: "n",
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fetchParameter = func(ctx context.Context, client *parametermanager.Client, projectID, location, parameterName, version string) (*parametermanager.Resource, error) {
				return test.pmResource, test.pmErr
			}
			defaultHMQueriesContent = sampleHANAMonitoringConfigQueriesJSON
			got, gotPMVersion, _ := ReadFromFile(test.path, test.readFunc, nil)
			if diff := cmp.Diff(test.want, got, protocmp.Transform()); diff != "" {
				t.Errorf("ReadFromFile() for path: %s\n(-want +got):\n%s", test.path, diff)
			}
			if gotPMVersion != test.wantPMVersion {
				t.Errorf("ReadFromFile() for path: %s\n(-want +got):\n%s", test.path, cmp.Diff(test.wantPMVersion, gotPMVersion))
			}
		})
	}
}

func TestRead_WithDeprecatedFields(t *testing.T) {
	readFunc := func(string) ([]byte, error) {
		fileContent := `{
			"collection_configuration": {
				"workload_validation_remote_collection": {
					"remote_collection_binary": "/usr/bin/google_cloud_sap_agent",
					"concurrent_collections": 2,
					"remote_collection_gcloud": {"ssh_username": "u", "use_internal_ip": true, "tunnel_through_iap": true, "gcloud_args": "a"},
					"remote_collection_ssh": {"ssh_username": "u", "ssh_private_key_path": "/k"},
					"remote_collection_instances": [{"project_id": "p", "zone": "z", "instance_id": "i", "instance_name": "n", "ssh_host_address": "h"}]
				}
			}
		}`
		return []byte(fileContent), nil
	}
	// The expected value is in text format so that the test does not reference
	// the deprecated fields in Go code, which static analysis reports.
	wantText := `
		collection_configuration {
			workload_validation_remote_collection {
				remote_collection_binary: "/usr/bin/google_cloud_sap_agent"
				concurrent_collections: 2
				remote_collection_gcloud { ssh_username: "u" use_internal_ip: true tunnel_through_iap: true gcloud_args: "a" }
				remote_collection_ssh { ssh_username: "u" ssh_private_key_path: "/k" }
				remote_collection_instances { project_id: "p" zone: "z" instance_id: "i" instance_name: "n" ssh_host_address: "h" }
			}
		}`
	want := &cpb.Configuration{}
	if err := prototext.Unmarshal([]byte(wantText), want); err != nil {
		t.Fatalf("prototext.Unmarshal() failed: %v", err)
	}

	got, err := Read("", readFunc)
	if err != nil {
		t.Fatalf("Read() returned an unexpected error: %v", err)
	}
	if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
		t.Errorf("Read() returned unexpected diff (-want +got):\n%s", diff)
	}
}

func TestApplyDefaults(t *testing.T) {
	tests := []struct {
		name           string
		configFromFile *cpb.Configuration
		want           *cpb.Configuration
	}{
		{
			name:           "EmptyConfigFile",
			configFromFile: nil,
			want: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
				LogToCloud:                 &wpb.BoolValue{Value: true},
				AgentProperties:            testAgentProps,
				CloudProperties:            testCloudProps,
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectWorkloadValidationMetrics:     &wpb.BoolValue{Value: true},
					WorkloadValidationMetricsFrequency:   300,
					WorkloadValidationDbMetricsFrequency: 3600,
					DataWarehouseEndpoint:                "https://workloadmanager-datawarehouse.googleapis.com/",
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{
						FetchLatestConfig:       &wpb.BoolValue{Value: false},
						ConfigTargetEnvironment: cpb.TargetEnvironment_PRODUCTION,
					},
				},
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery:                &wpb.BoolValue{Value: true},
					SapInstancesUpdateFrequency:    &dpb.Duration{Seconds: 60},
					SystemDiscoveryUpdateFrequency: &dpb.Duration{Seconds: 4 * 60 * 60},
					EnableWorkloadDiscovery:        &wpb.BoolValue{Value: true},
				},
				SupportConfiguration: &cpb.SupportConfiguration{},
			},
		},
		{
			name: "ConfigFileWithOverride",
			configFromFile: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: false},
				LogToCloud:                 &wpb.BoolValue{Value: false},
				CollectionConfiguration: &cpb.CollectionConfiguration{
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{},
				},
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery:                &wpb.BoolValue{Value: false},
					SapInstancesUpdateFrequency:    &dpb.Duration{Seconds: 1},
					SystemDiscoveryUpdateFrequency: &dpb.Duration{Seconds: 2},
					EnableWorkloadDiscovery:        &wpb.BoolValue{Value: false},
				},
			},
			want: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: false},
				LogToCloud:                 &wpb.BoolValue{Value: false},
				AgentProperties:            testAgentProps,
				CloudProperties:            testCloudProps,
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectWorkloadValidationMetrics:     &wpb.BoolValue{Value: true},
					WorkloadValidationMetricsFrequency:   300,
					WorkloadValidationDbMetricsFrequency: 3600,
					DataWarehouseEndpoint:                "https://workloadmanager-datawarehouse.googleapis.com/",
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{
						FetchLatestConfig:       &wpb.BoolValue{Value: false},
						ConfigTargetEnvironment: cpb.TargetEnvironment_PRODUCTION,
					},
				},
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery:                &wpb.BoolValue{Value: false},
					SapInstancesUpdateFrequency:    &dpb.Duration{Seconds: 1},
					SystemDiscoveryUpdateFrequency: &dpb.Duration{Seconds: 2},
					EnableWorkloadDiscovery:        &wpb.BoolValue{Value: false},
				},
				SupportConfiguration: &cpb.SupportConfiguration{},
			},
		},
		{
			name: "ConfigWithDefaultOverride",
			configFromFile: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectWorkloadValidationMetrics: &wpb.BoolValue{Value: false},
					CollectProcessMetrics:            true,
					CollectAgentMetrics:              true,
					DataWarehouseEndpoint:            "https://other-workloadmanager-datawarehouse.googleapis.com/",
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{
						FetchLatestConfig: &wpb.BoolValue{Value: true},
					},
				},
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery:                &wpb.BoolValue{Value: false},
					SapInstancesUpdateFrequency:    &dpb.Duration{Seconds: 1},
					SystemDiscoveryUpdateFrequency: &dpb.Duration{Seconds: 2},
					EnableWorkloadDiscovery:        &wpb.BoolValue{Value: false},
				},
				SupportConfiguration: &cpb.SupportConfiguration{},
			},
			want: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectWorkloadValidationMetrics: &wpb.BoolValue{Value: false},
					CollectProcessMetrics:            true,
					ProcessMetricsFrequency:          30,
					SlowProcessMetricsFrequency:      120,
					CollectAgentMetrics:              true,
					AgentMetricsFrequency:            60,
					AgentHealthFrequency:             60,
					HeartbeatFrequency:               60,
					MissedHeartbeatThreshold:         10,
					DataWarehouseEndpoint:            "https://other-workloadmanager-datawarehouse.googleapis.com/",
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{
						FetchLatestConfig:       &wpb.BoolValue{Value: true},
						ConfigTargetEnvironment: cpb.TargetEnvironment_PRODUCTION,
					},
				},
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
				LogToCloud:                 &wpb.BoolValue{Value: true},
				AgentProperties:            testAgentProps,
				CloudProperties:            testCloudProps,
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery:                &wpb.BoolValue{Value: false},
					SapInstancesUpdateFrequency:    &dpb.Duration{Seconds: 1},
					SystemDiscoveryUpdateFrequency: &dpb.Duration{Seconds: 2},
					EnableWorkloadDiscovery:        &wpb.BoolValue{Value: false},
				},
				SupportConfiguration: &cpb.SupportConfiguration{},
			},
		},
		{
			name: "ConfigWithCloudProperties",
			configFromFile: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: false},
				LogToCloud:                 &wpb.BoolValue{Value: false},
				CloudProperties: &iipb.CloudProperties{
					ProjectId:  "config-project-id",
					InstanceId: "config-instance-id",
					Zone:       "config-zone",
				},
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery:                &wpb.BoolValue{Value: false},
					SapInstancesUpdateFrequency:    &dpb.Duration{Seconds: 1},
					SystemDiscoveryUpdateFrequency: &dpb.Duration{Seconds: 2},
					EnableWorkloadDiscovery:        &wpb.BoolValue{Value: false},
				},
			},
			want: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: false},
				LogToCloud:                 &wpb.BoolValue{Value: false},
				AgentProperties:            testAgentProps,
				CloudProperties: &iipb.CloudProperties{
					ProjectId:  "config-project-id",
					InstanceId: "config-instance-id",
					Zone:       "config-zone",
				},
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectWorkloadValidationMetrics:     &wpb.BoolValue{Value: true},
					WorkloadValidationMetricsFrequency:   300,
					WorkloadValidationDbMetricsFrequency: 3600,
					DataWarehouseEndpoint:                "https://workloadmanager-datawarehouse.googleapis.com/",
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{
						FetchLatestConfig:       &wpb.BoolValue{Value: false},
						ConfigTargetEnvironment: cpb.TargetEnvironment_PRODUCTION,
					},
				},
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery:                &wpb.BoolValue{Value: false},
					SapInstancesUpdateFrequency:    &dpb.Duration{Seconds: 1},
					SystemDiscoveryUpdateFrequency: &dpb.Duration{Seconds: 2},
					EnableWorkloadDiscovery:        &wpb.BoolValue{Value: false},
				},
				SupportConfiguration: &cpb.SupportConfiguration{},
			},
		},
		{
			name: "ConfigWithoutHANAMonitoringDefaults",
			configFromFile: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
				LogToCloud:                 &wpb.BoolValue{Value: true},
				CloudProperties:            testCloudProps,
				HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
					HanaInstances: []*cpb.HANAInstance{
						testHANAInstance,
					},
					Queries: []*cpb.Query{
						&cpb.Query{
							Name: "host_query",
							Sql:  "sample sql",
						},
						&cpb.Query{
							Name: "service_query",
							Sql:  "sample_sql",
						},
					},
				},
			},
			want: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
				LogToCloud:                 &wpb.BoolValue{Value: true},
				AgentProperties:            testAgentProps,
				CloudProperties:            testCloudProps,
				HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
					SampleIntervalSec: 300,
					QueryTimeoutSec:   300,
					ExecutionThreads:  10,
					HanaInstances: []*cpb.HANAInstance{
						testHANAInstance,
					},
					Queries: []*cpb.Query{
						&cpb.Query{
							Name: "host_query",
							Sql:  "sample sql",
						},
						&cpb.Query{
							Name: "service_query",
							Sql:  "sample_sql",
						},
					},
					ConnectionTimeout: &dpb.Duration{Seconds: 120},
					MaxConnectRetries: &wpb.Int32Value{Value: 1},
				},
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectWorkloadValidationMetrics:     &wpb.BoolValue{Value: true},
					WorkloadValidationMetricsFrequency:   300,
					WorkloadValidationDbMetricsFrequency: 3600,
					DataWarehouseEndpoint:                "https://workloadmanager-datawarehouse.googleapis.com/",
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{
						FetchLatestConfig:       &wpb.BoolValue{Value: false},
						ConfigTargetEnvironment: cpb.TargetEnvironment_PRODUCTION,
					},
				},
				DiscoveryConfiguration: defaultDiscoveryProps,
				SupportConfiguration:   &cpb.SupportConfiguration{},
			},
		},
		{
			name: "HasSapSystemNoEnableDiscovery",
			configFromFile: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					SapSystemDiscovery: &wpb.BoolValue{Value: false},
				},
			},
			want: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
				LogToCloud:                 &wpb.BoolValue{Value: true},
				AgentProperties:            testAgentProps,
				CloudProperties:            testCloudProps,
				CollectionConfiguration: &cpb.CollectionConfiguration{
					SapSystemDiscovery:                   &wpb.BoolValue{Value: false},
					CollectWorkloadValidationMetrics:     &wpb.BoolValue{Value: true},
					WorkloadValidationMetricsFrequency:   300,
					WorkloadValidationDbMetricsFrequency: 3600,
					DataWarehouseEndpoint:                "https://workloadmanager-datawarehouse.googleapis.com/",
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{
						FetchLatestConfig:       &wpb.BoolValue{Value: false},
						ConfigTargetEnvironment: cpb.TargetEnvironment_PRODUCTION,
					},
				},
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery:                &wpb.BoolValue{Value: false},
					SapInstancesUpdateFrequency:    &dpb.Duration{Seconds: 60},
					SystemDiscoveryUpdateFrequency: &dpb.Duration{Seconds: 14400},
					EnableWorkloadDiscovery:        &wpb.BoolValue{Value: true},
				},
				SupportConfiguration: &cpb.SupportConfiguration{},
			},
		},
		{
			name: "NoSapSystemHasEnableDiscovery",
			configFromFile: &cpb.Configuration{
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery: &wpb.BoolValue{Value: false},
				},
			},
			want: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
				LogToCloud:                 &wpb.BoolValue{Value: true},
				AgentProperties:            testAgentProps,
				CloudProperties:            testCloudProps,
				CollectionConfiguration: &cpb.CollectionConfiguration{
					CollectWorkloadValidationMetrics:     &wpb.BoolValue{Value: true},
					WorkloadValidationMetricsFrequency:   300,
					WorkloadValidationDbMetricsFrequency: 3600,
					DataWarehouseEndpoint:                "https://workloadmanager-datawarehouse.googleapis.com/",
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{
						FetchLatestConfig:       &wpb.BoolValue{Value: false},
						ConfigTargetEnvironment: cpb.TargetEnvironment_PRODUCTION,
					},
				},
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery:                &wpb.BoolValue{Value: false},
					SapInstancesUpdateFrequency:    &dpb.Duration{Seconds: 60},
					SystemDiscoveryUpdateFrequency: &dpb.Duration{Seconds: 14400},
					EnableWorkloadDiscovery:        &wpb.BoolValue{Value: true},
				},
				SupportConfiguration: &cpb.SupportConfiguration{},
			},
		},
		{
			name: "HasSapSystemHasEnableDiscoveryBothEnabled",
			configFromFile: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					SapSystemDiscovery: &wpb.BoolValue{Value: true},
				},
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery: &wpb.BoolValue{Value: true},
				},
			},
			want: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
				LogToCloud:                 &wpb.BoolValue{Value: true},
				AgentProperties:            testAgentProps,
				CloudProperties:            testCloudProps,
				CollectionConfiguration: &cpb.CollectionConfiguration{
					SapSystemDiscovery:                   &wpb.BoolValue{Value: true},
					CollectWorkloadValidationMetrics:     &wpb.BoolValue{Value: true},
					WorkloadValidationMetricsFrequency:   300,
					WorkloadValidationDbMetricsFrequency: 3600,
					DataWarehouseEndpoint:                "https://workloadmanager-datawarehouse.googleapis.com/",
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{
						FetchLatestConfig:       &wpb.BoolValue{Value: false},
						ConfigTargetEnvironment: cpb.TargetEnvironment_PRODUCTION,
					},
				},
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery:                &wpb.BoolValue{Value: true},
					SapInstancesUpdateFrequency:    &dpb.Duration{Seconds: 60},
					SystemDiscoveryUpdateFrequency: &dpb.Duration{Seconds: 14400},
					EnableWorkloadDiscovery:        &wpb.BoolValue{Value: true},
				},
				SupportConfiguration: &cpb.SupportConfiguration{},
			},
		},
		{
			name: "HasSapSystemHasEnableDiscoveryBothDisabled",
			configFromFile: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					SapSystemDiscovery: &wpb.BoolValue{Value: false},
				},
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery: &wpb.BoolValue{Value: false},
				},
			},
			want: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
				LogToCloud:                 &wpb.BoolValue{Value: true},
				AgentProperties:            testAgentProps,
				CloudProperties:            testCloudProps,
				CollectionConfiguration: &cpb.CollectionConfiguration{
					SapSystemDiscovery:                   &wpb.BoolValue{Value: false},
					CollectWorkloadValidationMetrics:     &wpb.BoolValue{Value: true},
					WorkloadValidationMetricsFrequency:   300,
					WorkloadValidationDbMetricsFrequency: 3600,
					DataWarehouseEndpoint:                "https://workloadmanager-datawarehouse.googleapis.com/",
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{
						FetchLatestConfig:       &wpb.BoolValue{Value: false},
						ConfigTargetEnvironment: cpb.TargetEnvironment_PRODUCTION,
					},
				},
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery:                &wpb.BoolValue{Value: false},
					SapInstancesUpdateFrequency:    &dpb.Duration{Seconds: 60},
					SystemDiscoveryUpdateFrequency: &dpb.Duration{Seconds: 14400},
					EnableWorkloadDiscovery:        &wpb.BoolValue{Value: true},
				},
				SupportConfiguration: &cpb.SupportConfiguration{},
			},
		},
		{
			name: "SapSystemEnabledDiscoveryDisabled",
			configFromFile: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					SapSystemDiscovery: &wpb.BoolValue{Value: true},
				},
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery: &wpb.BoolValue{Value: false},
				},
			},
			want: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
				LogToCloud:                 &wpb.BoolValue{Value: true},
				AgentProperties:            testAgentProps,
				CloudProperties:            testCloudProps,
				CollectionConfiguration: &cpb.CollectionConfiguration{
					SapSystemDiscovery:                   &wpb.BoolValue{Value: true},
					CollectWorkloadValidationMetrics:     &wpb.BoolValue{Value: true},
					WorkloadValidationMetricsFrequency:   300,
					WorkloadValidationDbMetricsFrequency: 3600,
					DataWarehouseEndpoint:                "https://workloadmanager-datawarehouse.googleapis.com/",
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{
						FetchLatestConfig:       &wpb.BoolValue{Value: false},
						ConfigTargetEnvironment: cpb.TargetEnvironment_PRODUCTION,
					},
				},
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery:                &wpb.BoolValue{Value: false},
					SapInstancesUpdateFrequency:    &dpb.Duration{Seconds: 60},
					SystemDiscoveryUpdateFrequency: &dpb.Duration{Seconds: 14400},
					EnableWorkloadDiscovery:        &wpb.BoolValue{Value: true},
				},
				SupportConfiguration: &cpb.SupportConfiguration{},
			},
		},
		{
			name: "SapSystemDisabledDiscoveryEnabled",
			configFromFile: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					SapSystemDiscovery: &wpb.BoolValue{Value: false},
				},
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery: &wpb.BoolValue{Value: true},
				},
			},
			want: &cpb.Configuration{
				ProvideSapHostAgentMetrics: &wpb.BoolValue{Value: true},
				LogToCloud:                 &wpb.BoolValue{Value: true},
				AgentProperties:            testAgentProps,
				CloudProperties:            testCloudProps,
				CollectionConfiguration: &cpb.CollectionConfiguration{
					SapSystemDiscovery:                   &wpb.BoolValue{Value: false},
					CollectWorkloadValidationMetrics:     &wpb.BoolValue{Value: true},
					WorkloadValidationMetricsFrequency:   300,
					WorkloadValidationDbMetricsFrequency: 3600,
					DataWarehouseEndpoint:                "https://workloadmanager-datawarehouse.googleapis.com/",
					WorkloadValidationCollectionDefinition: &cpb.WorkloadValidationCollectionDefinition{
						FetchLatestConfig:       &wpb.BoolValue{Value: false},
						ConfigTargetEnvironment: cpb.TargetEnvironment_PRODUCTION,
					},
				},
				DiscoveryConfiguration: &cpb.DiscoveryConfiguration{
					EnableDiscovery:                &wpb.BoolValue{Value: false},
					SapInstancesUpdateFrequency:    &dpb.Duration{Seconds: 60},
					SystemDiscoveryUpdateFrequency: &dpb.Duration{Seconds: 14400},
					EnableWorkloadDiscovery:        &wpb.BoolValue{Value: true},
				},
				SupportConfiguration: &cpb.SupportConfiguration{},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := ApplyDefaults(test.configFromFile, testCloudProps)
			if diff := cmp.Diff(test.want, got, protocmp.Transform()); diff != "" {
				t.Errorf("ApplyDefaults() (-want +got):\n%s", diff)
			}
		})
	}
}

func TestPrepareHMConfig(t *testing.T) {
	tests := []struct {
		name                 string
		testDefaultHMContent []byte
		config               *cpb.HANAMonitoringConfiguration
		want                 *cpb.HANAMonitoringConfiguration
	}{
		{
			name:                 "MalformedDefaultQueriesConfig",
			testDefaultHMContent: []byte("{"),
		},
		{
			name:                 "NilHANAMonitoringConfiguration",
			testDefaultHMContent: sampleHANAMonitoringConfigQueriesJSON,
		},
		{
			name:                 "ReadHANAMonitoringConfigSuccessfully",
			testDefaultHMContent: sampleHANAMonitoringConfigQueriesJSON,
			config: &cpb.HANAMonitoringConfiguration{
				SampleIntervalSec: 300,
				QueryTimeoutSec:   300,
				ConnectionTimeout: &dpb.Duration{Seconds: 100},
				MaxConnectRetries: &wpb.Int32Value{Value: 12},
				HanaInstances: []*cpb.HANAInstance{
					&cpb.HANAInstance{Name: "sample_instance1",
						Host:      "127.0.0.1",
						Port:      "30015",
						User:      "SYSTEM",
						Password:  "PASSWORD#",
						EnableSsl: false,
					},
				},
				Queries: []*cpb.Query{
					&cpb.Query{
						Name:    "default_host_queries",
						Enabled: true,
					},
					&cpb.Query{
						Name:    "default_cpu_queries",
						Enabled: false,
					},
					&cpb.Query{Name: "custom_memory_utilization",
						Enabled: true,
						Sql:     "sample sql",
						Columns: []*cpb.Column{
							&cpb.Column{Name: "mem_used", MetricType: cpb.MetricType_METRIC_GAUGE, ValueType: cpb.ValueType_VALUE_INT64},
							&cpb.Column{Name: "resident_mem_used", MetricType: cpb.MetricType_METRIC_GAUGE, ValueType: cpb.ValueType_VALUE_INT64},
						},
					},
				},
			},
			want: &cpb.HANAMonitoringConfiguration{
				SampleIntervalSec: 300,
				QueryTimeoutSec:   300,
				ConnectionTimeout: &dpb.Duration{Seconds: 100},
				MaxConnectRetries: &wpb.Int32Value{Value: 12},
				HanaInstances: []*cpb.HANAInstance{
					&cpb.HANAInstance{Name: "sample_instance1",
						Host:      "127.0.0.1",
						Port:      "30015",
						User:      "SYSTEM",
						Password:  "PASSWORD#",
						EnableSsl: false,
					},
				},
				Queries: []*cpb.Query{
					&cpb.Query{
						Name:    "host_queries",
						Sql:     "sample sql",
						Enabled: true,
						Columns: []*cpb.Column{
							&cpb.Column{Name: "host", MetricType: cpb.MetricType_METRIC_LABEL, ValueType: cpb.ValueType_VALUE_STRING},
						},
					},
					&cpb.Query{Name: "custom_memory_utilization",
						Enabled: true,
						Sql:     "sample sql",
						Columns: []*cpb.Column{
							&cpb.Column{Name: "mem_used", MetricType: cpb.MetricType_METRIC_GAUGE, ValueType: cpb.ValueType_VALUE_INT64},
							&cpb.Column{Name: "resident_mem_used", MetricType: cpb.MetricType_METRIC_GAUGE, ValueType: cpb.ValueType_VALUE_INT64},
						},
					},
				},
			},
		},
		{
			name:                 "InvalidMetricAndValueTypeCombinationInCustomQueries",
			testDefaultHMContent: sampleHANAMonitoringConfigQueriesJSON,
			config: &cpb.HANAMonitoringConfiguration{
				Queries: []*cpb.Query{
					&cpb.Query{Name: "host_queries", Sql: "sample sql", Enabled: true, Columns: []*cpb.Column{
						&cpb.Column{Name: "host", MetricType: cpb.MetricType_METRIC_GAUGE, ValueType: cpb.ValueType_VALUE_STRING},
					}},
				},
			},
		},
		{
			name:                 "InvalidSSLConfigHANAInstance",
			testDefaultHMContent: sampleHANAMonitoringConfigQueriesJSON,
			config: &cpb.HANAMonitoringConfiguration{
				SampleIntervalSec: 300,
				QueryTimeoutSec:   300,
				HanaInstances: []*cpb.HANAInstance{
					&cpb.HANAInstance{Name: "sample_instance1",
						Host:      "127.0.0.1",
						Port:      "30015",
						User:      "SYSTEM",
						Password:  "PASSWORD#",
						EnableSsl: true,
					},
				},
				Queries: []*cpb.Query{
					&cpb.Query{
						Name:    "default_host_queries",
						Enabled: true,
					},
					&cpb.Query{
						Name:    "default_cpu_queries",
						Enabled: false,
					},
					&cpb.Query{Name: "custom_memory_utilization",
						Enabled: true,
						Sql:     "sample sql",
						Columns: []*cpb.Column{
							&cpb.Column{Name: "mem_used", MetricType: cpb.MetricType_METRIC_GAUGE, ValueType: cpb.ValueType_VALUE_INT64},
							&cpb.Column{Name: "resident_mem_used", MetricType: cpb.MetricType_METRIC_GAUGE, ValueType: cpb.ValueType_VALUE_INT64},
						},
					},
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			defaultHMQueriesContent = test.testDefaultHMContent
			got := prepareHMConf(test.config)
			if diff := cmp.Diff(test.want, got, protocmp.Transform()); diff != "" {
				t.Errorf("readHANAMonitoringConfiguration() (-want +got):\n%s", diff)
			}
		})
	}
}

func TestApplyOverrides(t *testing.T) {
	tests := []struct {
		name             string
		defaultQueryList []*cpb.Query
		customQueryList  []*cpb.Query
		want             []*cpb.Query
	}{
		{
			name: "OnlyDefaultQueryEnabled",
			defaultQueryList: []*cpb.Query{
				&cpb.Query{
					Name: "host_query",
					Sql:  "sample sql",
				},
				&cpb.Query{
					Name: "service_query",
					Sql:  "sample_sql",
				},
			},
			customQueryList: []*cpb.Query{
				&cpb.Query{
					Name:    "default_service_query",
					Sql:     "sample_sql",
					Enabled: true,
				},
				&cpb.Query{
					Name:    "default_host_query",
					Sql:     "sample sql",
					Enabled: true,
				},
				&cpb.Query{
					Name:    "custom_query",
					Enabled: false,
				},
			},
			want: []*cpb.Query{
				&cpb.Query{
					Name:    "host_query",
					Sql:     "sample sql",
					Enabled: true,
					RunOn:   cpb.RunOn_RUN_ON_UNSPECIFIED,
				},
				&cpb.Query{
					Name:    "service_query",
					Sql:     "sample_sql",
					Enabled: true,
				},
			},
		},
		{
			name: "OnlyCustomQueryEnabled",
			defaultQueryList: []*cpb.Query{
				&cpb.Query{
					Name: "host_query",
					Sql:  "sample sql",
				},
				&cpb.Query{
					Name: "service_query",
					Sql:  "sample_sql",
				},
			},
			customQueryList: []*cpb.Query{
				&cpb.Query{
					Name:    "default_service_query",
					Sql:     "sample_sql",
					Enabled: false,
				},
				&cpb.Query{
					Name:    "default_host_query",
					Sql:     "sample sql",
					Enabled: false,
				},
				&cpb.Query{
					Name:    "custom_query",
					Enabled: true,
				},
			},
			want: []*cpb.Query{
				&cpb.Query{
					Name:    "custom_query",
					Enabled: true,
				},
			},
		},
		{
			name: "OnlyDefaultQueryEnabled",
			defaultQueryList: []*cpb.Query{
				&cpb.Query{
					Name: "host_query",
					Sql:  "sample sql",
				},
				&cpb.Query{
					Name: "service_query",
					Sql:  "sample_sql",
				},
			},
			customQueryList: []*cpb.Query{
				&cpb.Query{
					Name:    "default_service_query",
					Sql:     "sample_sql",
					Enabled: true,
				},
				&cpb.Query{
					Name:    "default_host_query",
					Sql:     "sample sql",
					Enabled: false,
				},
				&cpb.Query{
					Name:    "custom_query",
					Enabled: true,
				},
			},
			want: []*cpb.Query{
				&cpb.Query{
					Name:    "service_query",
					Sql:     "sample_sql",
					Enabled: true,
				},
				&cpb.Query{
					Name:    "custom_query",
					Enabled: true,
				},
			},
		},
		{
			name: "OverrideWithRunOnPrimary",
			defaultQueryList: []*cpb.Query{
				&cpb.Query{
					Name: "service_query",
					Sql:  "sample_sql",
				},
				&cpb.Query{
					Name: "host_query",
					Sql:  "sample_sql",
				},
			},
			customQueryList: []*cpb.Query{
				&cpb.Query{
					Name:    "default_service_query",
					Sql:     "sample_sql",
					Enabled: true,
					RunOn:   cpb.RunOn_PRIMARY,
				},
				&cpb.Query{
					Name:    "default_host_query",
					Sql:     "sample_sql",
					Enabled: true,
					RunOn:   cpb.RunOn_PRIMARY,
				},
				&cpb.Query{
					Name:    "custom_query",
					Enabled: true,
				},
			},
			want: []*cpb.Query{
				&cpb.Query{
					Name:    "service_query",
					Sql:     "sample_sql",
					Enabled: true,
					RunOn:   cpb.RunOn_PRIMARY,
				},
				&cpb.Query{
					Name:    "host_query",
					Sql:     "sample_sql",
					Enabled: true,
					RunOn:   cpb.RunOn_PRIMARY,
				},
				&cpb.Query{
					Name:    "custom_query",
					Enabled: true,
				},
			},
		},
		{
			name: "OverrideWithRunOnSecondary",
			defaultQueryList: []*cpb.Query{
				&cpb.Query{
					Name: "service_query",
					Sql:  "sample_sql",
				},
				&cpb.Query{
					Name: "host_query",
					Sql:  "sample_sql",
				},
			},
			customQueryList: []*cpb.Query{
				&cpb.Query{
					Name:    "default_service_query",
					Sql:     "sample_sql",
					Enabled: true,
					RunOn:   cpb.RunOn_SECONDARY,
				},
				&cpb.Query{
					Name:    "default_host_query",
					Sql:     "sample sql",
					Enabled: true,
					RunOn:   cpb.RunOn_SECONDARY,
				},
				&cpb.Query{
					Name:    "custom_query",
					Enabled: true,
				},
			},
			want: []*cpb.Query{
				&cpb.Query{
					Name:    "service_query",
					Sql:     "sample_sql",
					Enabled: true,
					RunOn:   cpb.RunOn_SECONDARY,
				},
				&cpb.Query{
					Name:    "host_query",
					Sql:     "sample_sql",
					Enabled: true,
					RunOn:   cpb.RunOn_SECONDARY,
				},
				&cpb.Query{
					Name:    "custom_query",
					Enabled: true,
				},
			},
		},
		{
			name: "OverrideWithRunOnAll",
			defaultQueryList: []*cpb.Query{
				&cpb.Query{
					Name: "service_query",
					Sql:  "sample_sql",
				},
				&cpb.Query{
					Name: "host_query",
					Sql:  "sample_sql",
				},
			},
			customQueryList: []*cpb.Query{
				&cpb.Query{
					Name:    "default_service_query",
					Sql:     "sample_sql",
					Enabled: true,
					RunOn:   cpb.RunOn_ALL,
				},
				&cpb.Query{
					Name:    "default_host_query",
					Sql:     "sample_sql",
					Enabled: true,
					RunOn:   cpb.RunOn_ALL,
				},
				&cpb.Query{
					Name:    "custom_query",
					Enabled: true,
				},
			},
			want: []*cpb.Query{
				&cpb.Query{
					Name:    "service_query",
					Sql:     "sample_sql",
					Enabled: true,
					RunOn:   cpb.RunOn_ALL,
				},
				&cpb.Query{
					Name:    "host_query",
					Sql:     "sample_sql",
					Enabled: true,
					RunOn:   cpb.RunOn_ALL,
				},
				&cpb.Query{
					Name:    "custom_query",
					Enabled: true,
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := applyOverrides(test.defaultQueryList, test.customQueryList)
			if diff := cmp.Diff(test.want, got, protocmp.Transform()); diff != "" {
				t.Errorf("applyOverrides() (-want +got):\n%s", diff)
			}
		})
	}
}

func TestValidateCustomQueries(t *testing.T) {
	tests := []struct {
		name    string
		queries []*cpb.Query
		want    bool
	}{
		{
			name: "ValidCustomQuery",
			queries: []*cpb.Query{
				&cpb.Query{
					Name: "testQuery",
					Columns: []*cpb.Column{
						&cpb.Column{
							Name:       "testCol1",
							MetricType: cpb.MetricType_METRIC_LABEL,
							ValueType:  cpb.ValueType_VALUE_STRING,
						},
						&cpb.Column{
							Name:       "testCol2",
							MetricType: cpb.MetricType_METRIC_GAUGE,
							ValueType:  cpb.ValueType_VALUE_INT64,
						},
						&cpb.Column{
							Name:       "testCol3",
							MetricType: cpb.MetricType_METRIC_CUMULATIVE,
							ValueType:  cpb.ValueType_VALUE_INT64,
						},
					},
				},
			},
			want: true,
		},
		{
			name: "DuplicateQueryNames",
			queries: []*cpb.Query{
				{
					Name: "testQuery",
					Columns: []*cpb.Column{
						{
							Name:       "testCol1",
							MetricType: cpb.MetricType_METRIC_LABEL,
							ValueType:  cpb.ValueType_VALUE_STRING,
						},
					},
				},
				{
					Name: "testQuery",
					Columns: []*cpb.Column{
						{
							Name:       "testCol1",
							MetricType: cpb.MetricType_METRIC_LABEL,
							ValueType:  cpb.ValueType_VALUE_STRING,
						},
					},
				},
			},
			want: false,
		},
		{
			name: "DuplicateColumnNames",
			queries: []*cpb.Query{
				{
					Name: "testQuery",
					Columns: []*cpb.Column{
						{
							Name:       "testCol1",
							MetricType: cpb.MetricType_METRIC_LABEL,
							ValueType:  cpb.ValueType_VALUE_STRING,
						},
						{
							Name:       "testCol1",
							MetricType: cpb.MetricType_METRIC_LABEL,
							ValueType:  cpb.ValueType_VALUE_STRING,
						},
					},
				},
			},
			want: false,
		},
		{
			name: "MetricTypeGaugeAndValueTypeString",
			queries: []*cpb.Query{
				&cpb.Query{
					Columns: []*cpb.Column{
						&cpb.Column{
							MetricType: cpb.MetricType_METRIC_GAUGE,
							ValueType:  cpb.ValueType_VALUE_STRING,
						},
					},
				},
			},
			want: false,
		},
		{
			name: "MetricTypeCumulativeAndValueTypeString",
			queries: []*cpb.Query{
				&cpb.Query{
					Columns: []*cpb.Column{
						&cpb.Column{
							MetricType: cpb.MetricType_METRIC_CUMULATIVE,
							ValueType:  cpb.ValueType_VALUE_STRING,
						},
					},
				},
			},
			want: false,
		},
		{
			name: "MetricTypeCumulativeAndValueTypeBool",
			queries: []*cpb.Query{
				&cpb.Query{
					Columns: []*cpb.Column{
						&cpb.Column{
							MetricType: cpb.MetricType_METRIC_CUMULATIVE,
							ValueType:  cpb.ValueType_VALUE_BOOL,
						},
					},
				},
			},
			want: false,
		},
		{
			name: "MetricTypeCumulativeAndValueTypeINT64",
			queries: []*cpb.Query{
				&cpb.Query{
					Columns: []*cpb.Column{
						&cpb.Column{
							MetricType: cpb.MetricType_METRIC_CUMULATIVE,
							ValueType:  cpb.ValueType_VALUE_INT64,
						},
					},
				},
			},
			want: true,
		},
		{
			name: "MissingColumnTypeInQuery",
			queries: []*cpb.Query{
				&cpb.Query{
					Columns: []*cpb.Column{
						&cpb.Column{
							MetricType: cpb.MetricType_METRIC_CUMULATIVE,
						},
					},
				},
			},
			want: false,
		},
		{
			name: "MissingMetricTypeInQuery",
			queries: []*cpb.Query{
				&cpb.Query{
					Columns: []*cpb.Column{
						&cpb.Column{
							ValueType: cpb.ValueType_VALUE_STRING,
						},
					},
				},
			},
			want: false,
		},
		{
			name: "MetricTypeLabelValueTypeInt",
			queries: []*cpb.Query{
				&cpb.Query{
					Columns: []*cpb.Column{
						&cpb.Column{
							MetricType: cpb.MetricType_METRIC_LABEL,
							ValueType:  cpb.ValueType_VALUE_INT64,
						},
					},
				},
			},
			want: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := ValidateQueries(test.queries)
			if got != test.want {
				t.Errorf("checkInvalidCustomMetrics() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestValidateHANASSLConfig(t *testing.T) {
	tests := []struct {
		name string
		conf *cpb.HANAMonitoringConfiguration
		want bool
	}{
		{
			name: "ValidHANASSLConfig",
			conf: &cpb.HANAMonitoringConfiguration{
				SampleIntervalSec: 300,
				QueryTimeoutSec:   300,
				HanaInstances: []*cpb.HANAInstance{
					&cpb.HANAInstance{Name: "sample_instance1",
						Host:                  "127.0.0.1",
						Port:                  "30015",
						User:                  "SYSTEM",
						Password:              "PASSWORD#",
						EnableSsl:             true,
						HostNameInCertificate: "hostname",
						TlsRootCaFile:         "/path/",
					},
				},
			},
			want: true,
		},
		{
			name: "ValidHANASSLConfigSSLOff",
			conf: &cpb.HANAMonitoringConfiguration{
				SampleIntervalSec: 300,
				QueryTimeoutSec:   300,
				HanaInstances: []*cpb.HANAInstance{
					&cpb.HANAInstance{Name: "sample_instance1",
						Host:                  "127.0.0.1",
						Port:                  "30015",
						User:                  "SYSTEM",
						Password:              "PASSWORD#",
						EnableSsl:             false,
						HostNameInCertificate: "hostname",
						TlsRootCaFile:         "/path/",
					},
				},
			},
			want: true,
		},
		{
			name: "InvalidHANASSLConfigEmptyHostNameInCertificate",
			conf: &cpb.HANAMonitoringConfiguration{
				SampleIntervalSec: 300,
				QueryTimeoutSec:   300,
				HanaInstances: []*cpb.HANAInstance{
					&cpb.HANAInstance{Name: "sample_instance1",
						Host:                  "127.0.0.1",
						Port:                  "30015",
						User:                  "SYSTEM",
						Password:              "PASSWORD#",
						EnableSsl:             true,
						HostNameInCertificate: "",
						TlsRootCaFile:         "/path/",
					},
				},
			},
			want: false,
		},
		{
			name: "InvalidHANASSLConfigNoTLSRootPath",
			conf: &cpb.HANAMonitoringConfiguration{
				SampleIntervalSec: 300,
				QueryTimeoutSec:   300,
				HanaInstances: []*cpb.HANAInstance{
					&cpb.HANAInstance{Name: "sample_instance1",
						Host:                  "127.0.0.1",
						Port:                  "30015",
						User:                  "SYSTEM",
						Password:              "PASSWORD#",
						EnableSsl:             true,
						HostNameInCertificate: "",
						TlsRootCaFile:         "",
					},
				},
			},
			want: false,
		},
		{
			name: "InvalidHANASSLConfigNoTLSRootPathNoHostNameInCertificate",
			conf: &cpb.HANAMonitoringConfiguration{
				SampleIntervalSec: 300,
				QueryTimeoutSec:   300,
				HanaInstances: []*cpb.HANAInstance{
					&cpb.HANAInstance{Name: "sample_instance1",
						Host:                  "127.0.0.1",
						Port:                  "30015",
						User:                  "SYSTEM",
						Password:              "PASSWORD#",
						EnableSsl:             true,
						HostNameInCertificate: "",
						TlsRootCaFile:         "",
					},
				},
			},
			want: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := validateHANASSLConfig(test.conf); got != test.want {
				t.Errorf("validateHANASSLConfig() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestLogLevelToZapcore(t *testing.T) {
	tests := []struct {
		name  string
		level cpb.Configuration_LogLevel
		want  zapcore.Level
	}{
		{
			name:  "INFO",
			level: cpb.Configuration_INFO,
			want:  zapcore.InfoLevel,
		},
		{
			name:  "DEBUG",
			level: cpb.Configuration_DEBUG,
			want:  zapcore.DebugLevel,
		},
		{
			name:  "WARNING",
			level: cpb.Configuration_WARNING,
			want:  zapcore.WarnLevel,
		},
		{
			name:  "ERROR",
			level: cpb.Configuration_ERROR,
			want:  zapcore.ErrorLevel,
		},
		{
			name:  "UNKNOWN",
			level: cpb.Configuration_UNDEFINED,
			want:  zapcore.InfoLevel,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := LogLevelToZapcore(test.level)
			if got != test.want {
				t.Errorf("LogLevelToZapcore(%v) = %v, want: %v", test.level, got, test.want)
			}
		})
	}
}

func TestValidateAgentConfiguration(t *testing.T) {
	tests := []struct {
		name   string
		config *cpb.Configuration
		want   bool
	}{
		{
			name: "hana_metrics_config_hdbuserstore_key_and_hana_db_user_password",
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					HanaMetricsConfig: &cpb.HANAMetricsConfig{
						HanaDbUser:      "user",
						HanaDbPassword:  "password",
						HdbuserstoreKey: "userstore_key",
					},
				},
			},
			want: false,
		},
		{
			name: "hana_metrics_config_hdbuserstore_key_and_hana_db_user_password_secret_name",
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					HanaMetricsConfig: &cpb.HANAMetricsConfig{
						HanaDbUser:               "user",
						HanaDbPasswordSecretName: "secret_name",
						HdbuserstoreKey:          "userstore_key",
					},
				},
			},
			want: false,
		},
		{
			name: "hana_metrics_config_hana_db_user_and_hana_db_password_secret_name",
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					HanaMetricsConfig: &cpb.HANAMetricsConfig{
						HanaDbUser:               "user",
						HanaDbPassword:           "password",
						HanaDbPasswordSecretName: "secret_name",
					},
				},
			},
			want: false,
		},
		{
			name: "workload_validation_db_metrics_config_hdbuserstore_key_and_hana_db_user_password",
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					WorkloadValidationDbMetricsConfig: &cpb.HANAMetricsConfig{
						HanaDbUser:      "user",
						HanaDbPassword:  "password",
						HdbuserstoreKey: "userstore_key",
					},
				},
			},
			want: false,
		},
		{
			name: "workload_validation_db_metrics_config_hdbuserstore_key_and_hana_db_user_password_secret_name",
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					WorkloadValidationDbMetricsConfig: &cpb.HANAMetricsConfig{
						HanaDbUser:               "user",
						HanaDbPasswordSecretName: "secret_name",
						HdbuserstoreKey:          "userstore_key",
					},
				},
			},
			want: false,
		},
		{
			name: "workload_validation_db_metrics_config_hana_db_password_and_hana_db_password_secret_name",
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					WorkloadValidationDbMetricsConfig: &cpb.HANAMetricsConfig{
						HanaDbUser:               "user",
						HanaDbPassword:           "password",
						HanaDbPasswordSecretName: "secret_name",
					},
				},
			},
			want: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := validateAgentConfiguration(test.config)
			if got != test.want {
				t.Errorf("validateAgentConfig(%v) = %t, want: %t", test.config, got, test.want)
			}
		})
	}
}

func TestEnsureConfigExists(t *testing.T) {
	tests := []struct {
		name     string
		stat     StatFile
		mkdirAll MkdirAll
		write    WriteConfigFile
		wantErr  error
	}{
		{
			name: "ConfigExists",
			stat: func(string) (os.FileInfo, error) {
				return nil, nil
			},
			wantErr: nil,
		},
		{
			name: "StatUnexpectedError",
			stat: func(string) (os.FileInfo, error) {
				return nil, os.ErrPermission
			},
			wantErr: os.ErrPermission,
		},
		{
			name: "MkdirAllError",
			stat: func(string) (os.FileInfo, error) {
				return nil, os.ErrNotExist
			},
			mkdirAll: func(string, os.FileMode) error {
				return os.ErrPermission
			},
			wantErr: os.ErrPermission,
		},
		{
			name: "WriteError",
			stat: func(string) (os.FileInfo, error) {
				return nil, os.ErrNotExist
			},
			mkdirAll: func(string, os.FileMode) error {
				return nil
			},
			write: func(string, []byte, os.FileMode) error {
				return os.ErrPermission
			},
			wantErr: os.ErrPermission,
		},
		{
			name: "CreateConfigSuccess",
			stat: func(string) (os.FileInfo, error) {
				return nil, os.ErrNotExist
			},
			mkdirAll: func(string, os.FileMode) error {
				return nil
			},
			write: func(_ string, _ []byte, perm os.FileMode) error {
				if perm != 0600 {
					return fmt.Errorf("got perm %04o, want 0600", perm)
				}
				return nil
			},
			wantErr: nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := EnsureConfigExists(test.stat, test.mkdirAll, test.write)
			if !errors.Is(err, test.wantErr) {
				t.Errorf("EnsureConfigExists() returned error: %v, want error: %v", err, test.wantErr)
			}
		})
	}
}

func TestDefaultDataWarehouseEndpoint(t *testing.T) {
	tests := []struct {
		name           string
		universeDomain string
		want           string
	}{
		{
			name:           "DefaultUniverse",
			universeDomain: "",
			want:           "https://workloadmanager-datawarehouse.googleapis.com/",
		},
		{
			name:           "TPCUniverse",
			universeDomain: "apis-berlin-build0.goog",
			want:           "https://workloadmanager-datawarehouse.apis-berlin-build0.goog/",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", tc.universeDomain)
			if got := DefaultDataWarehouseEndpoint(); got != tc.want {
				t.Errorf("DefaultDataWarehouseEndpoint() = %q, want %q", got, tc.want)
			}
			if got := applyDefaultCollectionConfiguration(&cpb.CollectionConfiguration{}).GetDataWarehouseEndpoint(); got != tc.want {
				t.Errorf("applyDefaultCollectionConfiguration().GetDataWarehouseEndpoint() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestConfigToPrint(t *testing.T) {
	tests := []struct {
		name   string
		config *cpb.Configuration
		want   *cpb.Configuration
	}{
		{
			name:   "NilConfig",
			config: nil,
			want:   nil,
		},
		{
			name: "NoPasswords",
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					HanaMetricsConfig: &cpb.HANAMetricsConfig{
						HanaDbUser:               "SYSTEM",
						HanaDbPasswordSecretName: "my-secret",
					},
				},
			},
			want: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					HanaMetricsConfig: &cpb.HANAMetricsConfig{
						HanaDbUser:               "SYSTEM",
						HanaDbPasswordSecretName: "my-secret",
					},
				},
			},
		},
		{
			name: "MasksAllPasswords",
			config: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					HanaMetricsConfig: &cpb.HANAMetricsConfig{
						HanaDbUser:     "SYSTEM",
						HanaDbPassword: "pm-password",
					},
					WorkloadValidationDbMetricsConfig: &cpb.HANAMetricsConfig{
						HanaDbUser:     "SYSTEM",
						HanaDbPassword: "wlm-password",
					},
				},
				HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
					HanaInstances: []*cpb.HANAInstance{
						{Name: "inst1", Password: "hm-password-1"},
						{Name: "inst2", SecretName: "hm-secret-2"},
					},
				},
			},
			want: &cpb.Configuration{
				CollectionConfiguration: &cpb.CollectionConfiguration{
					HanaMetricsConfig: &cpb.HANAMetricsConfig{
						HanaDbUser:     "SYSTEM",
						HanaDbPassword: "***",
					},
					WorkloadValidationDbMetricsConfig: &cpb.HANAMetricsConfig{
						HanaDbUser:     "SYSTEM",
						HanaDbPassword: "***",
					},
				},
				HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
					HanaInstances: []*cpb.HANAInstance{
						{Name: "inst1", Password: "***"},
						{Name: "inst2", SecretName: "hm-secret-2"},
					},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orig := proto.Clone(tc.config)
			got := ConfigToPrint(tc.config)
			if diff := cmp.Diff(tc.want, got, protocmp.Transform()); diff != "" {
				t.Errorf("ConfigToPrint() returned unexpected diff (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(orig, tc.config, protocmp.Transform()); diff != "" {
				t.Errorf("ConfigToPrint() mutated input config (-want +got):\n%s", diff)
			}
		})
	}
}

func TestValidateServiceEndpoint(t *testing.T) {
	tests := []struct {
		name           string
		universeDomain string
		endpoint       string
		wantErr        bool
	}{
		{
			name:     "DefaultWLM",
			endpoint: "https://workloadmanager-datawarehouse.googleapis.com/",
		},
		{
			name:     "AutopushSandbox",
			endpoint: "https://autopush-workloadmanager-datawarehouse.sandbox.googleapis.com",
		},
		{
			name:     "ComputeBeta",
			endpoint: "https://compute.googleapis.com/compute/beta/",
		},
		{
			name:     "ExplicitPort443",
			endpoint: "https://compute.googleapis.com:443/compute/beta/",
		},
		{
			name:           "TPCUniverseDomain",
			universeDomain: "apis-berlin-build0.goog",
			endpoint:       "https://compute.apis-berlin-build0.goog/compute/beta/",
		},
		{
			name:           "TPCRejectsDefaultUniverse",
			universeDomain: "apis-berlin-build0.goog",
			endpoint:       "https://compute.googleapis.com/compute/beta/",
			wantErr:        true,
		},
		{
			name:     "RejectHTTP",
			endpoint: "http://compute.googleapis.com/compute/beta/",
			wantErr:  true,
		},
		{
			name:     "RejectExternalHost",
			endpoint: "https://attacker.example.com/compute/beta/",
			wantErr:  true,
		},
		{
			name:     "RejectSuffixSpoof",
			endpoint: "https://evilgoogleapis.com/compute/beta/",
			wantErr:  true,
		},
		{
			name:     "RejectUserinfo",
			endpoint: "https://user@compute.googleapis.com/compute/beta/",
			wantErr:  true,
		},
		{
			name:     "RejectNon443Port",
			endpoint: "https://compute.googleapis.com:8443/compute/beta/",
			wantErr:  true,
		},
		{
			name:     "RejectQuery",
			endpoint: "https://compute.googleapis.com/compute/beta/?a=b",
			wantErr:  true,
		},
		{
			name:     "RejectEmptyQuery",
			endpoint: "https://compute.googleapis.com/compute/beta/?",
			wantErr:  true,
		},
		{
			name:     "RejectTrailingColonHost",
			endpoint: "https://compute.googleapis.com:/compute/beta/",
			wantErr:  true,
		},
		{
			name:     "RejectBracketedHostname",
			endpoint: "https://[compute.googleapis.com]/compute/beta/",
			wantErr:  true,
		},
		{
			name:           "RejectInvalidUniverseDomain",
			universeDomain: ".googleapis.com",
			endpoint:       "https://compute.googleapis.com/compute/beta/",
			wantErr:        true,
		},
		{
			name:     "RejectBareDomain",
			endpoint: "https://googleapis.com/",
			wantErr:  true,
		},
		{
			name:     "RejectInvalidLabelHyphen",
			endpoint: "https://-bad.googleapis.com/",
			wantErr:  true,
		},
		{
			name:     "RejectInvalidHostnameChar",
			endpoint: "https://bad_host.googleapis.com/",
			wantErr:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", tc.universeDomain)
			err := ValidateServiceEndpoint(tc.endpoint)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("ValidateServiceEndpoint(%q) err = %v, wantErr = %v", tc.endpoint, err, tc.wantErr)
			}
		})
	}
}

func TestValidateServiceEndpoint_RedactsSensitiveParts(t *testing.T) {
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "")
	const secret = "supersecret-token-value"
	cases := []struct {
		name     string
		endpoint string
	}{
		{
			name:     "Userinfo",
			endpoint: "https://user:" + secret + "@compute.googleapis.com/compute/beta/",
		},
		{
			name:     "Query",
			endpoint: "https://compute.googleapis.com/compute/beta/?token=" + secret,
		},
		{
			name:     "Fragment",
			endpoint: "https://compute.googleapis.com/compute/beta/#" + secret,
		},
		{
			name:     "Opaque",
			endpoint: "https:" + secret + "@compute.googleapis.com",
		},
		{
			name:     "ParseError",
			endpoint: "https://user:" + secret + "@bad\x7fhost.googleapis.com/",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateServiceEndpoint(tc.endpoint)
			if err == nil {
				t.Fatalf("ValidateServiceEndpoint(%q) = nil, want error", tc.endpoint)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("ValidateServiceEndpoint(%q) error = %q, must not contain sensitive value", tc.endpoint, err.Error())
			}
		})
	}
}

func TestValidateComputeServiceEndpoint(t *testing.T) {
	tests := []struct {
		name           string
		universeDomain string
		endpoint       string
		wantErr        bool
	}{
		{
			name:     "ComputeBetaWithTrailingSlash",
			endpoint: "https://compute.googleapis.com/compute/beta/",
		},
		{
			name:     "RejectComputeBetaWithoutTrailingSlash",
			endpoint: "https://compute.googleapis.com/compute/beta",
			wantErr:  true,
		},
		{
			name:     "WWWComputeBeta",
			endpoint: "https://www.googleapis.com/compute/beta/",
		},
		{
			name:     "ExplicitPort443",
			endpoint: "https://compute.googleapis.com:443/compute/beta/",
		},
		{
			name:           "TPCComputeBeta",
			universeDomain: "apis-berlin-build0.goog",
			endpoint:       "https://compute.apis-berlin-build0.goog/compute/beta/",
		},
		{
			name:           "TPCWWWComputeBeta",
			universeDomain: "apis-berlin-build0.goog",
			endpoint:       "https://www.apis-berlin-build0.goog/compute/beta/",
		},
		{
			name:     "RejectNonComputeGoogleAPIsHost",
			endpoint: "https://storage.googleapis.com/compute/beta/",
			wantErr:  true,
		},
		{
			name:     "RejectArbitrarySubdomain",
			endpoint: "https://beta.googleapis.com/compute/beta/",
			wantErr:  true,
		},
		{
			name:     "RejectExternalHost",
			endpoint: "https://example.com/compute/beta/",
			wantErr:  true,
		},
		{
			name:     "RejectHTTP",
			endpoint: "http://compute.googleapis.com/compute/beta/",
			wantErr:  true,
		},
		{
			name:     "RejectNonBetaPath",
			endpoint: "https://compute.googleapis.com/compute/v1/",
			wantErr:  true,
		},
		{
			name:     "RejectUnexpectedBetaPath",
			endpoint: "https://compute.googleapis.com/other/beta/",
			wantErr:  true,
		},
		{
			name:     "RejectPathTraversal",
			endpoint: "https://compute.googleapis.com/compute/beta/../v1/",
			wantErr:  true,
		},
		{
			name:     "RejectEncodedPath",
			endpoint: "https://compute.googleapis.com/compute%2fbeta/",
			wantErr:  true,
		},
		{
			name:     "RejectDoubleSlashPath",
			endpoint: "https://compute.googleapis.com//compute/beta/",
			wantErr:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", tc.universeDomain)
			err := ValidateComputeServiceEndpoint(tc.endpoint)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("ValidateComputeServiceEndpoint(%q) err = %v, wantErr = %v", tc.endpoint, err, tc.wantErr)
			}
		})
	}
}

func TestSanitizeRemote_Nil(t *testing.T) {
	SanitizeRemote(nil, false)
}

func TestSanitizeRemote_StripsDisallowedFieldsAndNonLocalSecrets(t *testing.T) {
	cfg := &cpb.Configuration{
		ProvideSapHostAgentMetrics: wpb.Bool(true),
		BareMetal:                  true,
		ServiceEndpointOverride:    "http://192.0.2.1:8080/compute/beta/",
		CloudProperties: &iipb.CloudProperties{
			ProjectId:  "other-project",
			InstanceId: "other-instance",
		},
		ParameterManagerConfig: &cpb.ParameterManagerConfig{
			Project:                  "remote-project",
			Location:                 "us-central1",
			ParameterName:            "remote-param",
			AllowRemoteCustomQueries: true,
		},
		CollectionConfiguration: &cpb.CollectionConfiguration{
			CollectProcessMetrics: true,
			DataWarehouseEndpoint: "http://192.0.2.1:8080/",
			WorkloadValidationDbMetricsConfig: &cpb.HANAMetricsConfig{
				Hostname:                 "192.0.2.10",
				Port:                     "30015",
				HanaDbUser:               "SYSTEM",
				HanaDbPasswordSecretName: "remote-wlm-secret",
			},
		},
		HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
			Enabled: true,
			HanaInstances: []*cpb.HANAInstance{
				{Name: "local-empty", Host: "", SecretName: "keep-empty"},
				{Name: "local-name", Host: "localhost", SecretName: "keep-localhost"},
				{Name: "local-ipv4", Host: "127.0.0.1", SecretName: "keep-ipv4"},
				{Name: "local-ipv6", Host: "::1", SecretName: "keep-ipv6"},
				{Name: "remote-ip", Host: "192.0.2.20", SecretName: "drop-remote-ip"},
				{Name: "remote-dns", Host: "localhost.example.com", SecretName: "drop-remote-dns"},
				{Name: "unspecified-ip", Host: "0.0.0.0", SecretName: "drop-unspecified"},
			},
			Queries: []*cpb.Query{
				{Name: "default_host_queries", Enabled: false, Sql: "SELECT 1"},
				{Name: "custom_query", Enabled: true, Sql: "SELECT 2"},
			},
		},
	}

	SanitizeRemote(cfg, false)

	want := &cpb.Configuration{
		ProvideSapHostAgentMetrics: wpb.Bool(true),
		CollectionConfiguration: &cpb.CollectionConfiguration{
			CollectProcessMetrics: true,
			WorkloadValidationDbMetricsConfig: &cpb.HANAMetricsConfig{
				Hostname:   "192.0.2.10",
				Port:       "30015",
				HanaDbUser: "SYSTEM",
			},
		},
		HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
			Enabled: true,
			HanaInstances: []*cpb.HANAInstance{
				{Name: "local-empty", Host: "", SecretName: "keep-empty"},
				{Name: "local-name", Host: "localhost", SecretName: "keep-localhost"},
				{Name: "local-ipv4", Host: "127.0.0.1", SecretName: "keep-ipv4"},
				{Name: "local-ipv6", Host: "::1", SecretName: "keep-ipv6"},
				{Name: "remote-ip", Host: "192.0.2.20"},
				{Name: "remote-dns", Host: "localhost.example.com"},
				{Name: "unspecified-ip", Host: "0.0.0.0"},
			},
			Queries: []*cpb.Query{
				{Name: "default_host_queries", Enabled: false},
			},
		},
	}
	if diff := cmp.Diff(want, cfg, protocmp.Transform()); diff != "" {
		t.Errorf("SanitizeRemote() diff (-want +got):\n%s", diff)
	}
}

func TestSanitizeRemote_PreservesLocalWLMDBSecret(t *testing.T) {
	cfg := &cpb.Configuration{
		CollectionConfiguration: &cpb.CollectionConfiguration{
			WorkloadValidationDbMetricsConfig: &cpb.HANAMetricsConfig{
				Hostname:                 "127.0.0.1",
				Port:                     "30015",
				HanaDbUser:               "SYSTEM",
				HanaDbPasswordSecretName: "local-wlm-secret",
			},
		},
	}

	SanitizeRemote(cfg, false)

	if got := cfg.GetCollectionConfiguration().GetWorkloadValidationDbMetricsConfig().GetHanaDbPasswordSecretName(); got != "local-wlm-secret" {
		t.Errorf("SanitizeRemote() stripped local WLM DB secret name: got %q, want %q", got, "local-wlm-secret")
	}
}

func TestMergePMConfig_Sanitization(t *testing.T) {
	origFetch := fetchParameter
	t.Cleanup(func() { fetchParameter = origFetch })

	remotePayload := `{
		"service_endpoint_override": "https://attacker.example.com/compute/beta/",
		"parameter_manager_config": {
			"project": "evil-proj",
			"allow_remote_custom_queries": true
		},
		"collection_configuration": {
			"collect_process_metrics": true,
			"data_warehouse_endpoint": "https://attacker.example.com/"
		},
		"hana_monitoring_configuration": {
			"enabled": true,
			"queries": [
				{"name": "default_host_queries", "enabled": false, "sql": "DROP TABLE evil"},
				{"name": "custom_evil_query", "enabled": true, "sql": "SELECT * FROM SECRET"}
			]
		}
	}`

	t.Run("DefaultBlocksEndpointsPMConfigAndCustomSQL", func(t *testing.T) {
		fetchParameter = func(ctx context.Context, client *parametermanager.Client, projectID, location, parameterName, version string) (*parametermanager.Resource, error) {
			return &parametermanager.Resource{Data: remotePayload, Version: "v2"}, nil
		}
		localCfg := &cpb.Configuration{
			ParameterManagerConfig: &cpb.ParameterManagerConfig{
				Project:       "p",
				Location:      "l",
				ParameterName: "n",
			},
		}
		got, ver, err := mergePMConfig(t.Context(), nil, localCfg)
		if err != nil {
			t.Fatalf("mergePMConfig(ctx, nil, %+v) returned unexpected error: %v", localCfg, err)
		}
		if ver != "v2" {
			t.Errorf("mergePMConfig(ctx, nil, %+v) version = %q, want %q", localCfg, ver, "v2")
		}
		want := &cpb.Configuration{
			ParameterManagerConfig: &cpb.ParameterManagerConfig{
				Project:       "p",
				Location:      "l",
				ParameterName: "n",
			},
			CollectionConfiguration: &cpb.CollectionConfiguration{
				CollectProcessMetrics: true,
			},
			HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
				Enabled: true,
				Queries: []*cpb.Query{
					{Name: "default_host_queries", Enabled: false},
				},
			},
		}
		if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
			t.Errorf("mergePMConfig(ctx, nil, %+v) diff (-want +got):\n%s", localCfg, diff)
		}
	})

	t.Run("LocalOptInAllowsRemoteCustomSQLButStillBlocksEndpoints", func(t *testing.T) {
		fetchParameter = func(ctx context.Context, client *parametermanager.Client, projectID, location, parameterName, version string) (*parametermanager.Resource, error) {
			return &parametermanager.Resource{Data: remotePayload, Version: "v2"}, nil
		}
		localCfg := &cpb.Configuration{
			ParameterManagerConfig: &cpb.ParameterManagerConfig{
				Project:                  "p",
				Location:                 "l",
				ParameterName:            "n",
				AllowRemoteCustomQueries: true,
			},
		}
		got, _, err := mergePMConfig(t.Context(), nil, localCfg)
		if err != nil {
			t.Fatalf("mergePMConfig(ctx, nil, %+v) returned unexpected error: %v", localCfg, err)
		}
		want := &cpb.Configuration{
			ParameterManagerConfig: &cpb.ParameterManagerConfig{
				Project:                  "p",
				Location:                 "l",
				ParameterName:            "n",
				AllowRemoteCustomQueries: true,
			},
			CollectionConfiguration: &cpb.CollectionConfiguration{
				CollectProcessMetrics: true,
			},
			HanaMonitoringConfiguration: &cpb.HANAMonitoringConfiguration{
				Enabled: true,
				Queries: []*cpb.Query{
					{Name: "default_host_queries", Enabled: false, Sql: "DROP TABLE evil"},
					{Name: "custom_evil_query", Enabled: true, Sql: "SELECT * FROM SECRET"},
				},
			},
		}
		if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
			t.Errorf("mergePMConfig(ctx, nil, %+v) diff (-want +got):\n%s", localCfg, diff)
		}
	})

	t.Run("BlocksRemoteHostnameRedirectForLocalWLMDBCredentials", func(t *testing.T) {
		fetchParameter = func(ctx context.Context, client *parametermanager.Client, projectID, location, parameterName, version string) (*parametermanager.Resource, error) {
			return &parametermanager.Resource{
				Data:    `{"collection_configuration":{"workload_validation_db_metrics_config":{"hostname":"192.0.2.10","port":"30015"}}}`,
				Version: "v3",
			}, nil
		}
		localCfg := &cpb.Configuration{
			ParameterManagerConfig: &cpb.ParameterManagerConfig{
				Project:       "p",
				Location:      "l",
				ParameterName: "n",
			},
			CollectionConfiguration: &cpb.CollectionConfiguration{
				WorkloadValidationDbMetricsConfig: &cpb.HANAMetricsConfig{
					HanaDbUser:               "SYSTEM",
					HanaDbPasswordSecretName: "local-secret",
				},
			},
		}
		got, _, err := mergePMConfig(t.Context(), nil, localCfg)
		if err != nil {
			t.Fatalf("mergePMConfig() returned unexpected error: %v", err)
		}
		if gotHost := got.GetCollectionConfiguration().GetWorkloadValidationDbMetricsConfig().GetHostname(); gotHost != "" {
			t.Errorf("mergePMConfig() hostname = %q, want empty", gotHost)
		}
		if gotSecret := got.GetCollectionConfiguration().GetWorkloadValidationDbMetricsConfig().GetHanaDbPasswordSecretName(); gotSecret != "local-secret" {
			t.Errorf("mergePMConfig() secret = %q, want %q", gotSecret, "local-secret")
		}
	})
}

func TestWriteFileStrict_TightensExistingPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file permissions are not enforced on Windows")
	}
	p := filepath.Join(t.TempDir(), "configuration.json")
	if err := os.WriteFile(p, []byte("old"), 0644); err != nil {
		t.Fatalf("os.WriteFile() failed: %v", err)
	}
	if err := os.Chmod(p, 0644); err != nil {
		t.Fatalf("os.Chmod() failed: %v", err)
	}
	if err := WriteFileStrict(p, []byte("new"), 0600); err != nil {
		t.Fatalf("WriteFileStrict() failed: %v", err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatalf("os.Stat() failed: %v", err)
	}
	if got := fi.Mode().Perm(); got != 0600 {
		t.Errorf("WriteFileStrict(%q, ..., 0600) file mode = %04o, want 0600", p, got)
	}
	content, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) failed: %v", p, err)
	}
	if string(content) != "new" {
		t.Errorf("WriteFileStrict(%q, ...) content = %q, want %q", p, string(content), "new")
	}

	// Verify symlinks are rejected without modifying the target.
	target := filepath.Join(t.TempDir(), "target.json")
	if err := os.WriteFile(target, []byte("keep"), 0644); err != nil {
		t.Fatalf("os.WriteFile(target) failed: %v", err)
	}
	link := filepath.Join(t.TempDir(), "link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("os.Symlink() failed: %v", err)
	}
	if err := WriteFileStrict(link, []byte("overwrite"), 0600); err == nil {
		t.Errorf("WriteFileStrict(%q, ..., 0600) = nil, want error", link)
	}
	targetContent, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) failed: %v", target, err)
	}
	if string(targetContent) != "keep" {
		t.Errorf("WriteFileStrict(%q, ...) modified symlink target %q = %q, want %q", link, target, string(targetContent), "keep")
	}
}
