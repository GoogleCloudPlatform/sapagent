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

package hanamonitoring

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"github.com/gammazero/workerpool"
	"github.com/GoogleCloudPlatform/sapagent/internal/databaseconnector"
	"github.com/GoogleCloudPlatform/sapagent/internal/system"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/cloudmonitoring"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/commandlineexecutor"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"

	mpb "google.golang.org/genproto/googleapis/api/metric"
	mrespb "google.golang.org/genproto/googleapis/api/monitoredres"
	cpb "google.golang.org/genproto/googleapis/monitoring/v3"
	mrpb "google.golang.org/genproto/googleapis/monitoring/v3"
	tspb "google.golang.org/protobuf/types/known/timestamppb"
	configpb "github.com/GoogleCloudPlatform/sapagent/protos/configuration"
	ipb "github.com/GoogleCloudPlatform/sapagent/protos/instanceinfo"
	sapb "github.com/GoogleCloudPlatform/sapagent/protos/sapapp"
	gcefake "github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/gce/fake"
)

func TestMain(t *testing.M) {
	log.SetupLoggingForTest()
	os.Exit(t.Run())
}

var (
	defaultParams = Parameters{
		Config: &configpb.Configuration{
			CloudProperties: &ipb.CloudProperties{
				ProjectId:  "test-project",
				Zone:       "test-zone",
				InstanceId: "123456",
			},
			HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
				Enabled: true,
			},
		},
		GCEService: &gcefake.TestGCE{
			GetSecretResp: []string{"fakePassword"},
			GetSecretErr:  []error{nil},
		},
		BackOffs:                cloudmonitoring.NewBackOffIntervals(time.Millisecond, time.Millisecond),
		ConnectionRetryInterval: 1 * time.Second,
	}
	defaultParamsWithExpMetrics = Parameters{
		Config: &configpb.Configuration{
			CloudProperties: &ipb.CloudProperties{
				ProjectId:  "test-project",
				Zone:       "test-zone",
				InstanceId: "123456",
			},
			CollectionConfiguration: &configpb.CollectionConfiguration{
				CollectExperimentalMetrics: true,
			},
			HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
				Enabled: true,
				Queries: []*configpb.Query{
					&configpb.Query{SampleIntervalSec: 5},
				},
			},
		},
		ConnectionRetryInterval: 1 * time.Second,
	}
	defaultTimestamp = &tspb.Timestamp{Seconds: 123}
	defaultDb        = &database{
		queryFunc: fakeQueryFuncError,
		instance:  &configpb.HANAInstance{Password: "fakePassword"},
	}
	defaultQuery = &configpb.Query{
		Columns: []*configpb.Column{
			&configpb.Column{},
		},
	}
)

func newDefaultCumulativeMetric(st, et int64) *mrpb.TimeSeries {
	return &mrpb.TimeSeries{
		MetricKind: mpb.MetricDescriptor_CUMULATIVE,
		Resource: &mrespb.MonitoredResource{
			Type: "gce_instance",
			Labels: map[string]string{
				"project_id":  "test-project",
				"zone":        "test-zone",
				"instance_id": "123456",
			},
		},
		Points: []*mrpb.Point{
			{
				Interval: &cpb.TimeInterval{
					StartTime: tspb.New(time.Unix(st, 0)),
					EndTime:   tspb.New(time.Unix(et, 0)),
				},
				Value: &cpb.TypedValue{},
			},
		},
	}
}

func fakeHRCSucessPrimary(ctx context.Context, user, sid, instID string, sys system.SapSystemDiscoveryInterface) (int, int64, *sapb.HANAReplicaSite, error) {
	return 1, 1, nil, nil
}

func fakeHRCSucessSecondary(ctx context.Context, user, sid, instID string, sys system.SapSystemDiscoveryInterface) (int, int64, *sapb.HANAReplicaSite, error) {
	return 2, 2, nil, nil
}

func fakeHRCSucessError(ctx context.Context, user, sid, instID string, sys system.SapSystemDiscoveryInterface) (int, int64, *sapb.HANAReplicaSite, error) {
	return 0, 0, nil, errors.New("fake error")
}

func fakeHRCSuccessForStandAlone(ctx context.Context, user, sid, instID string, sys system.SapSystemDiscoveryInterface) (int, int64, *sapb.HANAReplicaSite, error) {
	return 0, 1, nil, nil
}

func newTimeSeriesKey(metricType, metricLabels string) timeSeriesKey {
	tsk := timeSeriesKey{
		MetricKind:   mpb.MetricDescriptor_CUMULATIVE.String(),
		MetricType:   metricType,
		MetricLabels: metricLabels,
	}
	return tsk
}

func fakeQueryFunc(context.Context, string, commandlineexecutor.Execute) (*databaseconnector.QueryResults, error) {
	return &databaseconnector.QueryResults{}, nil
}

func fakeQueryFuncError(context.Context, string, commandlineexecutor.Execute) (*databaseconnector.QueryResults, error) {
	return nil, cmpopts.AnyError
}

func newDefaultMetrics() *mrpb.TimeSeries {
	return &mrpb.TimeSeries{
		MetricKind: mpb.MetricDescriptor_GAUGE,
		Resource: &mrespb.MonitoredResource{
			Type: "gce_instance",
			Labels: map[string]string{
				"project_id":  "test-project",
				"zone":        "test-zone",
				"instance_id": "123456",
			},
		},
		Points: []*mrpb.Point{
			{
				Interval: &cpb.TimeInterval{
					StartTime: tspb.New(time.Unix(123, 0)),
					EndTime:   tspb.New(time.Unix(123, 0)),
				},
				Value: &cpb.TypedValue{},
			},
		},
	}
}

func TestStart(t *testing.T) {
	tests := []struct {
		name   string
		params Parameters
		want   bool
	}{
		{
			name: "FailsWithEmptyConfig",
			params: Parameters{
				Config:                  &configpb.Configuration{},
				ConnectionRetryInterval: 1 * time.Second,
			},
			want: false,
		},
		{
			name: "FailsWithDisabled",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						Enabled: false,
					},
				},
				ConnectionRetryInterval: 1 * time.Second,
			},
			want: false,
		},
		{
			name: "FailsWithEmptyQueries",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						Enabled: true,
					},
				},
				ConnectionRetryInterval: 1 * time.Second,
			},
			want: false,
		},
		{
			name: "FailsWithEmptyDatabases",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						Enabled: true,
						Queries: []*configpb.Query{
							&configpb.Query{},
						},
					},
				},
				ConnectionRetryInterval: 1 * time.Second,
			},
			want: false,
		},
		{
			name: "FailedToFetchSID",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						Enabled: true,
						Queries: []*configpb.Query{
							&configpb.Query{SampleIntervalSec: 5},
						},
						HanaInstances: []*configpb.HANAInstance{
							&configpb.HANAInstance{Password: "fakePassword"},
						},
					},
				},
				ConnectionRetryInterval: 1 * time.Second,
			},
			want: true,
		},
		{
			name: "Succeeds",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						Enabled: true,
						Queries: []*configpb.Query{
							&configpb.Query{SampleIntervalSec: 5},
						},
						HanaInstances: []*configpb.HANAInstance{
							&configpb.HANAInstance{Sid: "fakeSID", HdbuserstoreKey: "fakeKey"},
						},
					},
				},
				ConnectionRetryInterval: 1 * time.Second,
			},
			want: true,
		},
		{
			name: "SucceedsWithQueriesToRunDefined_WithRunAllTrue",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						Enabled: true,
						Queries: []*configpb.Query{
							&configpb.Query{SampleIntervalSec: 5},
						},
						HanaInstances: []*configpb.HANAInstance{
							&configpb.HANAInstance{
								Password: "fakePassword",
								Sid:      "fakeSID",
								QueriesToRun: &configpb.QueriesToRun{
									RunAll: true,
								},
							},
						},
					},
				},
				ConnectionRetryInterval: 1 * time.Second,
			},
			want: true,
		},
		{
			name: "SucceedsWithQueriesToRunDefined_WithRunAllFalse",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						Enabled: true,
						Queries: []*configpb.Query{
							&configpb.Query{SampleIntervalSec: 5, Name: "fakeQueryName"},
							&configpb.Query{SampleIntervalSec: 5, Name: "fakeQueryName2"},
						},
						HanaInstances: []*configpb.HANAInstance{
							&configpb.HANAInstance{
								Password: "fakePassword",
								Sid:      "fakeSID",
								QueriesToRun: &configpb.QueriesToRun{
									RunAll:     false,
									QueryNames: []string{"fakeQueryName", "InvalidQueryName"},
								},
							},
						},
					},
				},
				ConnectionRetryInterval: 1 * time.Second,
			},
			want: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			got := Start(ctx, test.params)
			if got != test.want {
				t.Errorf("Start(%#v) = %t, want: %t", test.params, got, test.want)
			}
		})
	}
}

func TestCreateWorkerPool(t *testing.T) {
	tests := []struct {
		name   string
		params Parameters
	}{
		{
			name: "ContextCancelled",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						Enabled: true,
						Queries: []*configpb.Query{
							&configpb.Query{SampleIntervalSec: 5, Name: "fakeQueryName"},
							&configpb.Query{SampleIntervalSec: 5, Name: "fakeQueryName2"},
						},
						HanaInstances: []*configpb.HANAInstance{
							&configpb.HANAInstance{User: "fakeUser1", Password: "fakePassword", QueriesToRun: &configpb.QueriesToRun{
								RunAll:     false,
								QueryNames: []string{"fakeQueryName", "InvalidQueryName"},
							}},
							&configpb.HANAInstance{User: "fakeUser2", Password: "fakePassword"},
							&configpb.HANAInstance{User: "fakeUser3", Password: "fakePassword"}},
					},
				},
				ConnectionRetryInterval: 15 * time.Second,
			},
		},
		{
			name: "AllDBsConnected",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						Enabled: true,
						Queries: []*configpb.Query{
							&configpb.Query{SampleIntervalSec: 5, Name: "fakeQueryName"},
							&configpb.Query{SampleIntervalSec: 5, Name: "fakeQueryName2"},
						},
						HanaInstances: []*configpb.HANAInstance{
							&configpb.HANAInstance{User: "fakeUser1", Password: "fakePassword"},
							&configpb.HANAInstance{User: "fakeUser2", Password: "fakePassword"},
							&configpb.HANAInstance{User: "fakeUser3", Password: "fakePassword"}},
					},
				},
				ConnectionRetryInterval: 5 * time.Second,
			},
		},
		{
			name: "NoDBsConnected",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						Enabled: true,
						Queries: []*configpb.Query{
							&configpb.Query{SampleIntervalSec: 5, Name: "fakeQueryName"},
							&configpb.Query{SampleIntervalSec: 5, Name: "fakeQueryName2"},
						},
						HanaInstances: []*configpb.HANAInstance{
							&configpb.HANAInstance{User: "fakeUser1", Host: "fakeHost1", Port: "fakePort1", Password: "fakePassword"},
							&configpb.HANAInstance{User: "fakeUser2", Host: "fakeHost2", Port: "fakePort2", Password: "fakePassword"},
							&configpb.HANAInstance{User: "fakeUser3", Host: "fakeHost3", Port: "fakePort3", Password: "fakePassword"}},
					},
				},
				ConnectionRetryInterval: 5 * time.Second,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			t.Cleanup(cancel)
			createWorkerPool(ctx, test.params)
		})
	}
}

func TestQueryAndSend(t *testing.T) {
	// We test that the queryAndSend() workflow returns an error and retries or cancels
	// the query based on the if the query results in an authentication error.
	tests := []struct {
		name        string
		opts        queryOptions
		isCancelled bool
		want        bool
		wantErr     error
	}{
		{
			name: "queryRetried",
			opts: queryOptions{
				db:        defaultDb,
				query:     defaultQuery,
				params:    defaultParams,
				wp:        workerpool.New(1),
				failCount: 0,
			},
			want:    true,
			wantErr: cmpopts.AnyError,
		},
		{
			name: "queryRetriedWithExperimentalMetrics",
			opts: queryOptions{
				db:        defaultDb,
				query:     defaultQuery,
				params:    defaultParamsWithExpMetrics,
				wp:        workerpool.New(1),
				failCount: 0,
			},
			want:    true,
			wantErr: cmpopts.AnyError,
		},
		{
			name: "queryCancelled",
			opts: queryOptions{
				db:     defaultDb,
				query:  defaultQuery,
				params: defaultParams,
				wp:     workerpool.New(1),
			},
			isCancelled: true,
			want:        false,
			wantErr:     cmpopts.AnyError,
		},
		{
			name: "authFailure",
			opts: queryOptions{
				db:     defaultDb,
				query:  defaultQuery,
				params: defaultParams,
				wp:     workerpool.New(1),
				isAuthErrorFunc: func(err error) bool {
					return true
				},
			},
			want:    false,
			wantErr: cmpopts.AnyError,
		},
		{
			name: "nonAuthFailure",
			opts: queryOptions{
				db:     defaultDb,
				query:  defaultQuery,
				params: defaultParams,
				wp:     workerpool.New(1),
				isAuthErrorFunc: func(err error) bool {
					return false
				},
			},
			want:    true,
			wantErr: cmpopts.AnyError,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)

			if test.isCancelled {
				cancel()
			}

			got, gotErr := queryAndSend(ctx, test.opts)
			if !cmp.Equal(gotErr, test.wantErr, cmpopts.EquateErrors()) {
				t.Fatalf("queryAndSend(%#v) = %v want: %v.", test.opts, gotErr, test.wantErr)
			}
			if got != test.want {
				t.Fatalf("queryAndSend(%#v) = %t want: %t", test.opts, got, test.want)
			}
		})
	}
}

func TestCreateColumns(t *testing.T) {
	tests := []struct {
		name string
		cols []*configpb.Column
		want []any
	}{
		{
			name: "EmptyColumns",
			cols: nil,
			want: nil,
		},
		{
			name: "ColumnsWithMultipleTypes",
			cols: []*configpb.Column{
				&configpb.Column{
					ValueType: configpb.ValueType_VALUE_BOOL,
				},
				&configpb.Column{
					ValueType: configpb.ValueType_VALUE_STRING,
				},
				&configpb.Column{
					ValueType: configpb.ValueType_VALUE_INT64,
				},
				&configpb.Column{
					ValueType: configpb.ValueType_VALUE_DOUBLE,
				},
				&configpb.Column{
					ValueType: configpb.ValueType_VALUE_UNSPECIFIED,
				},
			},
			want: []any{
				new(bool),
				new(string),
				new(int64),
				new(float64),
				new(any),
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := createColumns(test.cols)

			if diff := cmp.Diff(test.want, got, protocmp.Transform()); diff != "" {
				t.Errorf("createColumns(%#v) unexpected diff: (-want +got):\n%s", test.cols, diff)
			}
		})
	}
}

func TestQueryDatabase(t *testing.T) {
	tests := []struct {
		name      string
		params    Parameters
		queryFunc queryFunc
		query     *configpb.Query
		want      error
	}{
		{
			name:  "FailsWithNilQuery",
			query: nil,
			want:  cmpopts.AnyError,
		},
		{
			name: "FailsWithNilColumns",
			query: &configpb.Query{
				Columns: nil,
			},
			want: cmpopts.AnyError,
		},
		{
			name: "FailsWithQueryError",
			query: &configpb.Query{
				Columns: []*configpb.Column{
					&configpb.Column{},
				},
			},
			queryFunc: fakeQueryFuncError,
			want:      cmpopts.AnyError,
		},
		{
			name: "Succeeds",
			query: &configpb.Query{
				Columns: []*configpb.Column{
					&configpb.Column{},
				},
			},
			queryFunc: fakeQueryFunc,
			want:      nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, got := queryDatabase(context.Background(), test.queryFunc, test.query)

			if !cmp.Equal(got, test.want, cmpopts.EquateErrors()) {
				t.Errorf("queryDatabase(%#v, %#v) = %v, want: %v", test.queryFunc, test.query, got, test.want)
			}
		})
	}
}

func TestConnectToDatabases(t *testing.T) {
	// For go-hdb driver: Connecting to a database with empty user, host and port arguments will still be able to validate the driver and create a Database Handle.
	// For command-line based access: Connecting to a database needs the SID and HDBUserstore key.
	tests := []struct {
		name         string
		params       Parameters
		connectedDBs map[string]bool
		authErrorDBs map[string]bool
		want         int
		wantErr      error
	}{
		{
			name: "ConnectValidatesDriver",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						HanaInstances: []*configpb.HANAInstance{
							&configpb.HANAInstance{User: "fakeUser1", Password: "fakePassword"},
							&configpb.HANAInstance{User: "fakeUser2", Password: "fakePassword"},
							&configpb.HANAInstance{User: "fakeUser3", Password: "fakePassword"}},
					},
				},
			},
			connectedDBs: make(map[string]bool),
			authErrorDBs: make(map[string]bool),
			want:         3,
		},
		{
			name: "AlreadyConnected",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						HanaInstances: []*configpb.HANAInstance{
							&configpb.HANAInstance{User: "fakeUser1", Host: "fakeHost1", Port: "fakePort1", Password: "fakePassword"},
							&configpb.HANAInstance{User: "fakeUser2", Host: "fakeHost2", Port: "fakePort2", Password: "fakePassword"},
							&configpb.HANAInstance{User: "fakeUser3", Host: "fakeHost3", Port: "fakePort3", Password: "fakePassword"}},
					},
				},
			},
			connectedDBs: map[string]bool{
				instanceHealthKey(&configpb.HANAInstance{User: "fakeUser1", Host: "fakeHost1", Port: "fakePort1"}): true,
				instanceHealthKey(&configpb.HANAInstance{User: "fakeUser2", Host: "fakeHost2", Port: "fakePort2"}): true,
				instanceHealthKey(&configpb.HANAInstance{User: "fakeUser3", Host: "fakeHost3", Port: "fakePort3"}): true,
				instanceHealthKey(&configpb.HANAInstance{User: "fakeUser4", Host: "fakeHost4", Port: "fakePort4"}): true,
			},
			authErrorDBs: make(map[string]bool),
			want:         0,
		},
		{
			name: "ConnectFailsEmptyInstance",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						HanaInstances: []*configpb.HANAInstance{
							&configpb.HANAInstance{},
						},
					},
				},
			},
			connectedDBs: make(map[string]bool),
			authErrorDBs: make(map[string]bool),
			want:         0,
		},
		{
			name: "ConnectFailsPassword",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						HanaInstances: []*configpb.HANAInstance{
							&configpb.HANAInstance{
								User:     "fakeUser",
								Password: "fakePassword",
								Host:     "fakeHost",
								Port:     "fakePort",
							},
						},
					},
				},
			},
			connectedDBs: make(map[string]bool),
			authErrorDBs: make(map[string]bool),
			want:         0,
		},
		{
			name: "PreExistingAuthErrorDBs",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						HanaInstances: []*configpb.HANAInstance{
							&configpb.HANAInstance{
								User:     "fakeUser",
								Password: "fakePassword",
								Host:     "fakeHost",
								Port:     "fakePort",
							},
						},
					},
				},
			},
			connectedDBs: make(map[string]bool),
			authErrorDBs: map[string]bool{
				instanceHealthKey(&configpb.HANAInstance{User: "fakeUser", Host: "fakeHost", Port: "fakePort"}): true,
			},
			want: 0,
		},
		{
			name: "ConnectFailsSecretNameOverride",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						HanaInstances: []*configpb.HANAInstance{
							&configpb.HANAInstance{
								User:       "fakeUser",
								Host:       "fakeHost",
								Port:       "fakePort",
								SecretName: "fakeSecretName",
							},
						},
					},
				},
				GCEService: &gcefake.TestGCE{
					GetSecretResp: []string{"fakePassword"},
					GetSecretErr:  []error{nil},
				},
			},
			connectedDBs: make(map[string]bool),
			authErrorDBs: make(map[string]bool),
			want:         0,
		},
		{
			name: "SecretNameFailsToReadNoDBConnection",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						HanaInstances: []*configpb.HANAInstance{
							&configpb.HANAInstance{
								SecretName: "fakeSecretName",
							},
						},
					},
				},
				GCEService: &gcefake.TestGCE{
					GetSecretResp: []string{"fakePassword"},
					GetSecretErr:  []error{errors.New("error")},
				},
			},
			connectedDBs: make(map[string]bool),
			authErrorDBs: make(map[string]bool),
			want:         0,
		},
		{
			name: "HANAMonitoringConfigNotSet",
			params: Parameters{
				Config: &configpb.Configuration{},
			},
			connectedDBs: make(map[string]bool),
			want:         0,
		},
		{
			name: "ConnectViaHDBUserstoreKey",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						HanaInstances: []*configpb.HANAInstance{
							{User: "fakeUser1", Sid: "HDB", HdbuserstoreKey: "fakeKey"},
							{User: "fakeUser2", Sid: "HDB", HdbuserstoreKey: "fakeKey"},
							{User: "fakeUser3", Sid: "HDB", HdbuserstoreKey: "fakeKey"},
						},
					},
				},
			},
			connectedDBs: make(map[string]bool),
			authErrorDBs: make(map[string]bool),
			want:         3,
		},
		{
			name: "ConnectMultipleHDBUserstoreKeysWithoutHostUserPort",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						HanaInstances: []*configpb.HANAInstance{
							{Name: "inst1", Sid: "HDB", HdbuserstoreKey: "KEY1"},
							{Name: "inst2", Sid: "PRD", HdbuserstoreKey: "KEY2"},
						},
					},
				},
			},
			connectedDBs: make(map[string]bool),
			authErrorDBs: make(map[string]bool),
			want:         2,
		},
		{
			name: "ConnectViaHDBUserstoreKeyFailsNoSID",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						HanaInstances: []*configpb.HANAInstance{
							&configpb.HANAInstance{HdbuserstoreKey: "fakeKey"}},
					},
				},
			},
			connectedDBs: make(map[string]bool),
			authErrorDBs: make(map[string]bool),
			want:         0,
		},
		{
			name: "ConnectViaHDBUserstoreKeyFailsNoKey",
			params: Parameters{
				Config: &configpb.Configuration{
					HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
						HanaInstances: []*configpb.HANAInstance{
							&configpb.HANAInstance{Sid: "fakeSID"}},
					},
				},
			},
			connectedDBs: make(map[string]bool),
			authErrorDBs: make(map[string]bool),
			want:         0,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := connectToDatabases(context.Background(), test.params, test.connectedDBs, test.authErrorDBs)

			if len(got) != test.want {
				t.Errorf("ConnectToDatabases(%#v) returned unexpected database count, got: %d, want: %d", test.params, len(got), test.want)
			}
		})
	}
}

func TestCreateMetricsForRow(t *testing.T) {
	// This test simulates a row with several GAUGE metrics (3), a couple LABELs (2).
	// The labels will be appended to each of the gauge metrics, making the number of gauge metrics (3) be the desired want value.
	query := &configpb.Query{
		Name: "testQuery",
		Columns: []*configpb.Column{
			{ValueType: configpb.ValueType_VALUE_INT64, Name: "testColInt", MetricType: configpb.MetricType_METRIC_GAUGE},
			{ValueType: configpb.ValueType_VALUE_DOUBLE, Name: "testColDouble", MetricType: configpb.MetricType_METRIC_GAUGE},
			{ValueType: configpb.ValueType_VALUE_BOOL, Name: "testColBool", MetricType: configpb.MetricType_METRIC_GAUGE},
			{ValueType: configpb.ValueType_VALUE_STRING, Name: "stringLabel", MetricType: configpb.MetricType_METRIC_LABEL},
			{ValueType: configpb.ValueType_VALUE_STRING, Name: "stringLabel2", MetricType: configpb.MetricType_METRIC_LABEL},
			{ValueType: configpb.ValueType_VALUE_DOUBLE, Name: "testColDouble2", MetricType: configpb.MetricType_METRIC_CUMULATIVE},
			// Add a misconfigured column (STRING cannot be GAUGE. This would be caught in the config validator) to kill mutants.
			{ValueType: configpb.ValueType_VALUE_STRING, Name: "misconfiguredCol", MetricType: configpb.MetricType_METRIC_GAUGE},
		},
	}
	cols := make([]any, len(query.Columns))
	cols[0], cols[1], cols[2], cols[3], cols[4], cols[5], cols[6] = new(int64), new(float64), new(bool), new(string), new(string), new(float64), new(string)

	runningSum := make(map[timeSeriesKey]prevVal)
	tsKey := newTimeSeriesKey("workload.googleapis.com/sap/hanamonitoring/testQuery/testColDouble2", "instance_name:testName,sid:testSID,stringLabel2:,stringLabel:")
	runningSum[tsKey] = prevVal{val: float64(123.456), startTime: &tspb.Timestamp{Seconds: 0}}

	wantMetrics := 4
	got := createMetricsForRow(context.Background(), "testName", "testSID", query, cols, defaultParams, runningSum)
	gotMetrics := len(got)
	if gotMetrics != wantMetrics {
		t.Errorf("createMetricsForRow(%#v) = %d, want metrics length: %d", query, gotMetrics, wantMetrics)
	}

	// 2 correctly configured labels in the column plus 2 default labels for instance_name and sid.
	wantLabels := 4
	gotLabels := 0
	if len(got) > 0 {
		gotLabels = len(got[0].Metric.Labels)
	}
	if gotLabels != wantLabels {
		t.Errorf("createMetricsForRow(%#v) = %d, want labels length: %d", query, gotLabels, wantLabels)
	}
}

// For the following test, QueryResults.ReadRow() requires pointers in order to populate the column values.
// These values will eventually be passed to createGaugeMetric(). Simulate this behavior by creating pointers and populating them with a value.
func TestCreateGaugeMetric(t *testing.T) {
	tests := []struct {
		name       string
		column     *configpb.Column
		val        any
		want       *mrpb.TimeSeries
		wantMetric *mpb.Metric
		wantValue  *cpb.TypedValue
	}{
		{
			name:       "Int",
			column:     &configpb.Column{ValueType: configpb.ValueType_VALUE_INT64, Name: "testCol"},
			val:        proto.Int64(123),
			want:       newDefaultMetrics(),
			wantMetric: &mpb.Metric{Type: "workload.googleapis.com/sap/hanamonitoring/testQuery/testCol", Labels: map[string]string{"abc": "def"}},
			wantValue:  &cpb.TypedValue{Value: &cpb.TypedValue_Int64Value{Int64Value: 123}},
		},
		{
			name:       "Double",
			column:     &configpb.Column{ValueType: configpb.ValueType_VALUE_DOUBLE, Name: "testCol"},
			val:        proto.Float64(123.456),
			want:       newDefaultMetrics(),
			wantMetric: &mpb.Metric{Type: "workload.googleapis.com/sap/hanamonitoring/testQuery/testCol", Labels: map[string]string{"abc": "def"}},
			wantValue:  &cpb.TypedValue{Value: &cpb.TypedValue_DoubleValue{DoubleValue: 123.456}},
		},
		{
			name:       "BoolWithNameOverride",
			column:     &configpb.Column{ValueType: configpb.ValueType_VALUE_BOOL, Name: "testCol", NameOverride: "override/metric/path"},
			val:        proto.Bool(true),
			want:       newDefaultMetrics(),
			wantMetric: &mpb.Metric{Type: "workload.googleapis.com/sap/hanamonitoring/override/metric/path", Labels: map[string]string{"abc": "def"}},
			wantValue:  &cpb.TypedValue{Value: &cpb.TypedValue_BoolValue{BoolValue: true}},
		},
		{
			name:   "Fails",
			column: &configpb.Column{ValueType: configpb.ValueType_VALUE_STRING, Name: "testCol"},
			val:    proto.String("test"),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.want != nil {
				test.want.Metric = test.wantMetric
				test.want.Points[0].Value = test.wantValue
			}
			got, _ := createGaugeMetric(test.column, test.val, map[string]string{"abc": "def"}, "testQuery", defaultParams, defaultTimestamp)
			if diff := cmp.Diff(test.want, got, protocmp.Transform()); diff != "" {
				t.Errorf("createGaugeMetric(%#v) unexpected diff: (-want +got):\n%s", test.column, diff)
			}
		})
	}
}

func TestCreateCumulativeMetric(t *testing.T) {
	tests := []struct {
		name       string
		column     *configpb.Column
		val        any
		want       *mrpb.TimeSeries
		runningSum map[timeSeriesKey]prevVal
		wantMetric *mpb.Metric
		wantValue  *cpb.TypedValue
	}{
		{
			name:       "FirstValueInCumulativeTimeSeriesInt",
			column:     &configpb.Column{ValueType: configpb.ValueType_VALUE_INT64, Name: "testCol", MetricType: configpb.MetricType_METRIC_CUMULATIVE},
			val:        proto.Int64(123),
			runningSum: map[timeSeriesKey]prevVal{},
			want:       nil,
			wantMetric: nil,
			wantValue:  nil,
		},
		{
			name:       "FirstValueInCumulativeTimeSeriesDouble",
			column:     &configpb.Column{ValueType: configpb.ValueType_VALUE_DOUBLE, Name: "testCol", MetricType: configpb.MetricType_METRIC_CUMULATIVE},
			val:        proto.Float64(123.23),
			runningSum: map[timeSeriesKey]prevVal{},
			want:       nil,
			wantMetric: nil,
			wantValue:  nil,
		},
		{
			name:   "KeyAlreadyExistInCumulativeTimeSeries",
			column: &configpb.Column{ValueType: configpb.ValueType_VALUE_INT64, Name: "testCol", MetricType: configpb.MetricType_METRIC_CUMULATIVE},
			val:    proto.Int64(123),
			runningSum: map[timeSeriesKey]prevVal{
				newTimeSeriesKey("workload.googleapis.com/sap/hanamonitoring/testQuery/testCol", "abc:def"): prevVal{val: int64(123), startTime: &tspb.Timestamp{Seconds: 0}},
			},
			want:       newDefaultCumulativeMetric(0, 123),
			wantMetric: &mpb.Metric{Type: "workload.googleapis.com/sap/hanamonitoring/testQuery/testCol", Labels: map[string]string{"abc": "def"}},
			wantValue:  &cpb.TypedValue{Value: &cpb.TypedValue_Int64Value{Int64Value: 246}},
		},
		{
			name:   "CumulativeTimeSeriesDouble",
			column: &configpb.Column{ValueType: configpb.ValueType_VALUE_DOUBLE, Name: "testCol", MetricType: configpb.MetricType_METRIC_CUMULATIVE},
			val:    proto.Float64(123.23),
			runningSum: map[timeSeriesKey]prevVal{
				newTimeSeriesKey("workload.googleapis.com/sap/hanamonitoring/testQuery/testCol", "abc:def"): prevVal{val: float64(123.23), startTime: &tspb.Timestamp{Seconds: 0}},
			},
			want:       newDefaultCumulativeMetric(0, 123),
			wantMetric: &mpb.Metric{Type: "workload.googleapis.com/sap/hanamonitoring/testQuery/testCol", Labels: map[string]string{"abc": "def"}},
			wantValue:  &cpb.TypedValue{Value: &cpb.TypedValue_DoubleValue{DoubleValue: 246.46}},
		},
		{
			name:   "IntWithNameOverride",
			column: &configpb.Column{ValueType: configpb.ValueType_VALUE_INT64, Name: "testCol", MetricType: configpb.MetricType_METRIC_CUMULATIVE, NameOverride: "override/path"},
			val:    proto.Int64(123),
			runningSum: map[timeSeriesKey]prevVal{
				newTimeSeriesKey("workload.googleapis.com/sap/hanamonitoring/override/path", "abc:def"): prevVal{val: int64(123), startTime: &tspb.Timestamp{Seconds: 0}},
			},
			want:       newDefaultCumulativeMetric(0, 123),
			wantMetric: &mpb.Metric{Type: "workload.googleapis.com/sap/hanamonitoring/override/path", Labels: map[string]string{"abc": "def"}},
			wantValue:  &cpb.TypedValue{Value: &cpb.TypedValue_Int64Value{Int64Value: 246}},
		},
		{
			name:   "Fails",
			column: &configpb.Column{ValueType: configpb.ValueType_VALUE_STRING, Name: "testCol"},
			val:    proto.String("test"),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.want != nil {
				test.want.Metric = test.wantMetric
				test.want.Points[0].Value = test.wantValue
			}
			got, _ := createCumulativeMetric(context.Background(), test.column, test.val, map[string]string{"abc": "def"}, "testQuery", defaultParams, defaultTimestamp, test.runningSum)
			if diff := cmp.Diff(test.want, got, protocmp.Transform()); diff != "" {
				t.Errorf("createCumulativeMetric(%#v) unexpected diff: (-want +got):\n%s", test.column, diff)
			}
		})
	}
}

func TestPrepareTimeSeriesKey(t *testing.T) {
	tests := []struct {
		name         string
		metricType   string
		metricKind   string
		metricLabels map[string]string
		want         timeSeriesKey
	}{
		{
			name:         "PrepareKey",
			metricType:   "workload.googleapis.com/sap/hanamonitoring/testQuery/testCol",
			metricKind:   mpb.MetricDescriptor_CUMULATIVE.String(),
			metricLabels: map[string]string{"sample": "labels", "abc": "def"},
			want: timeSeriesKey{
				MetricKind:   mpb.MetricDescriptor_CUMULATIVE.String(),
				MetricType:   "workload.googleapis.com/sap/hanamonitoring/testQuery/testCol",
				MetricLabels: "abc:def,sample:labels",
			},
		},
		{
			name:         "PrepareKeyWithDifferentOrderLabels",
			metricType:   "workload.googleapis.com/sap/hanamonitoring/testQuery/testCol",
			metricKind:   mpb.MetricDescriptor_CUMULATIVE.String(),
			metricLabels: map[string]string{"abc": "def", "sample": "labels"},
			want: timeSeriesKey{
				MetricKind:   mpb.MetricDescriptor_CUMULATIVE.String(),
				MetricType:   "workload.googleapis.com/sap/hanamonitoring/testQuery/testCol",
				MetricLabels: "abc:def,sample:labels",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := prepareKey(test.metricType, test.metricKind, test.metricLabels)
			if got != test.want {
				t.Errorf("prepareKey() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestCreateQueryTimeTakenMetric(t *testing.T) {
	dbName := "testDb"
	sid := "testSID"
	query := &configpb.Query{
		Name: "testQuery",
	}
	timeTaken := 2
	ts := tspb.Now()
	ctx := context.Background()
	createQueryResponseTimeMetric(ctx, dbName, sid, query, defaultParams, int64(timeTaken), ts)
}

func TestMatchQyeryAndInstanceType(t *testing.T) {
	tests := []struct {
		name    string
		opts    queryOptions
		testHRC hanaReplicationConfig
		want    bool
	}{
		{
			name: "InstanceNotMarkedLocal",
			opts: queryOptions{
				db: defaultDb,
			},
			want: true,
		},
		{
			name: "InstanceNumberMissing",
			opts: queryOptions{
				db: &database{instance: &configpb.HANAInstance{IsLocal: true}},
			},
			want: true,
		},
		{
			name: "QueryRunOnUnspecified",
			opts: queryOptions{
				db: &database{
					instance: &configpb.HANAInstance{
						IsLocal:     true,
						InstanceNum: "00",
					},
				},
				query: &configpb.Query{
					Name:  "testQuery",
					RunOn: configpb.RunOn_RUN_ON_UNSPECIFIED,
				},
			},
			want: true,
		},
		{
			name: "QuerySpecifiedRunOnAll",
			opts: queryOptions{
				db: &database{
					instance: &configpb.HANAInstance{
						IsLocal:     true,
						InstanceNum: "00",
					},
				},
				query: &configpb.Query{
					Name:  "testQuery",
					RunOn: configpb.RunOn_ALL,
				},
			},
			want: true,
		},
		{
			name: "ErrorInGettingInstanceRole",
			opts: queryOptions{
				db: &database{
					instance: &configpb.HANAInstance{
						IsLocal:     true,
						InstanceNum: "00",
					},
				},
				query: &configpb.Query{
					Name:  "testQuery",
					RunOn: configpb.RunOn_PRIMARY,
				},
				params: Parameters{HRC: fakeHRCSucessError},
			},
			want: false,
		},
		{
			name: "QueryRunOnPrimary",
			opts: queryOptions{
				db: &database{
					instance: &configpb.HANAInstance{
						IsLocal:     true,
						InstanceNum: "00",
					},
				},
				query: &configpb.Query{
					Name:  "testQuery",
					RunOn: configpb.RunOn_PRIMARY,
				},
				params: Parameters{HRC: fakeHRCSucessPrimary},
			},
			want: true,
		},
		{
			name: "QueryRunOnSecondary",
			opts: queryOptions{
				db: &database{
					instance: &configpb.HANAInstance{
						IsLocal:     true,
						InstanceNum: "00",
					},
				},
				query: &configpb.Query{
					Name:  "testQuery",
					RunOn: configpb.RunOn_SECONDARY,
				},
				params: Parameters{
					HRC: fakeHRCSucessSecondary,
				},
			},
			want: true,
		},
		{
			name: "QueryMisMatchedOnInstanceType",
			opts: queryOptions{
				db: &database{
					instance: &configpb.HANAInstance{
						IsLocal:     true,
						InstanceNum: "00",
					},
				},
				query: &configpb.Query{
					Name:  "testQuery",
					RunOn: configpb.RunOn_PRIMARY,
				},
				params: Parameters{
					HRC: fakeHRCSucessSecondary,
				},
			},
			want: false,
		},
		{
			name: "StandAloneInstance",
			opts: queryOptions{
				db: &database{
					instance: &configpb.HANAInstance{
						IsLocal:     true,
						InstanceNum: "00",
					},
				},
				query: &configpb.Query{
					Name:  "testQuery",
					RunOn: configpb.RunOn_PRIMARY,
				},
				params: Parameters{
					HRC: fakeHRCSuccessForStandAlone,
				},
			},
			want: false,
		},
	}

	ctx := context.Background()

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := matchQueryAndInstanceType(ctx, tc.opts)
			if got != tc.want {
				t.Errorf("matchQyeryAndInstanceType(%v) = %v, want: %v", tc.opts, got, tc.want)
			}
		})
	}
}

func TestCollectExpiementalMetrics(t *testing.T) {
	tests := []struct {
		name   string
		params Parameters
		want   bool
	}{
		{
			name:   "CollectExpiementalMetrics",
			params: defaultParamsWithExpMetrics,
			want:   true,
		},
		{
			name:   "NoExpMetrics",
			params: defaultParams,
			want:   false,
		},
	}

	ctx := context.Background()

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := collectExpiementalMetrics(ctx, tc.params)
			if got != tc.want {
				t.Errorf("collectExpiementalMetrics(%v) = %v, want: %v", tc.params, got, tc.want)
			}
		})
	}
}

func TestHealthTrackerLifecycle(t *testing.T) {
	var nilTracker *HealthTracker
	instA := &configpb.HANAInstance{Name: "hana-a", Host: "host-a", User: "user-a", Port: "30015"}
	instB := &configpb.HANAInstance{Name: "hana-b", Sid: "HDB", HdbuserstoreKey: "KEY_B"}
	instC := &configpb.HANAInstance{Name: "hana-c", Sid: "PRD", HdbuserstoreKey: "KEY_C"}

	if connected, known, err := nilTracker.InstanceHealth(instA); connected || known || err != nil {
		t.Errorf("nilTracker.InstanceHealth() = (%v, %v, %v), want (false, false, nil)", connected, known, err)
	}

	tracker := NewHealthTracker()
	if connected, known, err := tracker.InstanceHealth(instA); connected || known || err != nil {
		t.Errorf("initial InstanceHealth() = (%v, %v, %v), want (false, false, nil)", connected, known, err)
	}

	tracker.SetConnected(instA)
	if connected, known, err := tracker.InstanceHealth(instA); !connected || !known || err != nil {
		t.Errorf("after SetConnected InstanceHealth() = (%v, %v, %v), want (true, true, nil)", connected, known, err)
	}

	connErr := errors.New("connection lost")
	tracker.SetError(instA, connErr)
	if connected, known, err := tracker.InstanceHealth(instA); connected || !known || !errors.Is(err, connErr) {
		t.Errorf("after SetError InstanceHealth() = (%v, %v, %v), want (false, true, %v)", connected, known, err, connErr)
	}

	authErr := errors.New("authentication failed")
	tracker.SetError(instB, authErr)
	tracker.SetConnected(instC)
	if connected, known, err := tracker.InstanceHealth(instB); connected || !known || !errors.Is(err, authErr) {
		t.Errorf("instB InstanceHealth() = (%v, %v, %v), want (false, true, %v)", connected, known, err, authErr)
	}
	if connected, known, err := tracker.InstanceHealth(instC); !connected || !known || err != nil {
		t.Errorf("instC InstanceHealth() = (%v, %v, %v), want (true, true, nil)", connected, known, err)
	}

	// Verify hdbuserstore_key instances sharing Name and Key are still disambiguated by Sid.
	sameKeyHDB := &configpb.HANAInstance{Name: "shared", Sid: "HDB", HdbuserstoreKey: "MON"}
	sameKeyPRD := &configpb.HANAInstance{Name: "shared", Sid: "PRD", HdbuserstoreKey: "MON"}
	tracker.SetError(sameKeyHDB, authErr)
	tracker.SetConnected(sameKeyPRD)
	if connected, known, err := tracker.InstanceHealth(sameKeyHDB); connected || !known || !errors.Is(err, authErr) {
		t.Errorf("sameKeyHDB InstanceHealth() = (%v, %v, %v), want (false, true, %v)", connected, known, err, authErr)
	}
	if connected, known, err := tracker.InstanceHealth(sameKeyPRD); !connected || !known || err != nil {
		t.Errorf("sameKeyPRD InstanceHealth() = (%v, %v, %v), want (true, true, nil)", connected, known, err)
	}

	// Verify zero-value HealthTracker lazily initializes its map on SetConnected and SetError.
	var zeroConnected HealthTracker
	zeroConnected.SetConnected(instA)
	if connected, known, err := zeroConnected.InstanceHealth(instA); !connected || !known || err != nil {
		t.Errorf("zeroConnected.InstanceHealth() = (%v, %v, %v), want (true, true, nil)", connected, known, err)
	}
	var zeroErr HealthTracker
	zeroErr.SetError(instA, connErr)
	if connected, known, err := zeroErr.InstanceHealth(instA); connected || !known || !errors.Is(err, connErr) {
		t.Errorf("zeroErr.InstanceHealth() = (%v, %v, %v), want (false, true, %v)", connected, known, err, connErr)
	}
}

func TestHealthTrackerSurvivesInPlaceSIDMutation(t *testing.T) {
	tracker := NewHealthTracker()
	// Simulate config without SID as read from disk by status.go.
	fromDisk := &configpb.HANAInstance{Name: "hana-1", Host: "host-1", User: "user-1", Port: "30015"}
	// Simulate in-memory instance owned by hanamonitoring.
	inMemory := &configpb.HANAInstance{Name: "hana-1", Host: "host-1", User: "user-1", Port: "30015"}

	tracker.SetConnected(inMemory)
	// Simulate submitQueriesToWorkerPool populating Sid via fetchSID.
	inMemory.Sid = "HDB"
	authErr := errors.New("SQL Error 10 - authentication failed")
	tracker.SetError(inMemory, authErr)

	connected, known, err := tracker.InstanceHealth(fromDisk)
	if connected || !known || !errors.Is(err, authErr) {
		t.Errorf("InstanceHealth(fromDisk) after SID mutation = (%v, %v, %v), want (false, true, %v)", connected, known, err, authErr)
	}
}

func TestHealthTrackerUpdatedByConnectAndQuery(t *testing.T) {
	instGood := &configpb.HANAInstance{Name: "good", Host: "host1", User: "user1", Port: "30015", Password: "pw"}
	instBad := &configpb.HANAInstance{Name: "bad", Host: "host2", User: "user2", Port: "30015"}
	tracker := NewHealthTracker()

	params := Parameters{
		Config: &configpb.Configuration{
			HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
				HanaInstances: []*configpb.HANAInstance{instGood, instBad},
			},
		},
		HealthTracker: tracker,
	}
	connectToDatabases(context.Background(), params, map[string]bool{}, map[string]bool{})

	if connected, known, err := tracker.InstanceHealth(instGood); !connected || !known || err != nil {
		t.Errorf("instGood InstanceHealth() = (%v, %v, %v), want (true, true, nil)", connected, known, err)
	}
	if connected, known, err := tracker.InstanceHealth(instBad); connected || !known || err == nil {
		t.Errorf("instBad InstanceHealth() = (%v, %v, %v), want (false, true, non-nil err)", connected, known, err)
	}

	// Simulate subsequent query auth error on previously connected instance.
	queryParams := defaultParams
	queryParams.HealthTracker = tracker
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, _ = queryAndSend(ctx, queryOptions{
		db: &database{
			queryFunc: func(context.Context, string, commandlineexecutor.Execute) (*databaseconnector.QueryResults, error) {
				return nil, errors.New("SQL Error 10 - authentication failed")
			},
			instance: instGood,
		},
		query:  defaultQuery,
		params: queryParams,
	})
	if connected, known, err := tracker.InstanceHealth(instGood); connected || !known || err == nil {
		t.Errorf("instGood InstanceHealth() after query auth error = (%v, %v, %v), want (false, true, non-nil err)", connected, known, err)
	}
}

func TestQueryAndSendOnceUpdatesHealthTracker(t *testing.T) {
	inst := &configpb.HANAInstance{Name: "hana-1", Sid: "HDB", HdbuserstoreKey: "KEY1"}
	cmdHandle, err := databaseconnector.NewCMDDBHandle(databaseconnector.Params{
		SID:        "HDB",
		HDBUserKey: "KEY1",
	})
	if err != nil {
		t.Fatalf("NewCMDDBHandle() unexpected error: %v", err)
	}
	query := &configpb.Query{
		Name: "test_query",
		Sql:  "SELECT 42 FROM DUMMY",
		Columns: []*configpb.Column{
			{Name: "col1", ValueType: configpb.ValueType_VALUE_INT64},
		},
	}

	tracker := NewHealthTracker()
	tracker.SetError(inst, errors.New("temporary disconnect"))
	params := defaultParams
	params.HealthTracker = tracker

	// Successful query recovers health state back to connected.
	okDB := &database{
		instance: inst,
		queryFunc: func(ctx context.Context, q string, _ commandlineexecutor.Execute) (*databaseconnector.QueryResults, error) {
			return cmdHandle.Query(ctx, q, func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{StdOut: "42"}
			})
		},
	}
	if _, _, err := queryAndSendOnce(context.Background(), okDB, query, params, map[timeSeriesKey]prevVal{}); err != nil {
		t.Fatalf("queryAndSendOnce() unexpected error: %v", err)
	}
	if connected, known, err := tracker.InstanceHealth(inst); !connected || !known || err != nil {
		t.Errorf("InstanceHealth() after successful query = (%v, %v, %v), want (true, true, nil)", connected, known, err)
	}

	// Row-scan / type mismatch error does NOT mark the instance disconnected.
	badRowDB := &database{
		instance: inst,
		queryFunc: func(ctx context.Context, q string, _ commandlineexecutor.Execute) (*databaseconnector.QueryResults, error) {
			return cmdHandle.Query(ctx, q, func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{StdOut: "not-an-int"}
			})
		},
	}
	if _, _, err := queryAndSendOnce(context.Background(), badRowDB, query, params, map[timeSeriesKey]prevVal{}); err == nil {
		t.Fatal("queryAndSendOnce() err = nil, want row parse error")
	}
	if connected, known, err := tracker.InstanceHealth(inst); !connected || !known || err != nil {
		t.Errorf("InstanceHealth() after row parse error = (%v, %v, %v), want (true, true, nil)", connected, known, err)
	}

	// Single-query SQL error does NOT mark the instance disconnected.
	sqlErrDB := &database{
		instance: inst,
		queryFunc: func(context.Context, string, commandlineexecutor.Execute) (*databaseconnector.QueryResults, error) {
			return nil, errors.New("command failed with exit code 1, stderr: * 259: invalid table name")
		},
	}
	if _, _, err := queryAndSendOnce(context.Background(), sqlErrDB, query, params, map[timeSeriesKey]prevVal{}); err == nil {
		t.Fatal("queryAndSendOnce() err = nil, want SQL error")
	}
	if connected, known, err := tracker.InstanceHealth(inst); !connected || !known || err != nil {
		t.Errorf("InstanceHealth() after non-connection SQL error = (%v, %v, %v), want (true, true, nil)", connected, known, err)
	}

	// Connection/transport failure marks the instance disconnected.
	connErrDB := &database{
		instance: inst,
		queryFunc: func(context.Context, string, commandlineexecutor.Execute) (*databaseconnector.QueryResults, error) {
			return nil, errors.New("dial tcp 127.0.0.1:30015: connect: connection refused")
		},
	}
	if _, _, err := queryAndSendOnce(context.Background(), connErrDB, query, params, map[timeSeriesKey]prevVal{}); err == nil {
		t.Fatal("queryAndSendOnce() err = nil, want connection error")
	}
	if connected, known, err := tracker.InstanceHealth(inst); connected || !known || err == nil {
		t.Errorf("InstanceHealth() after connection error = (%v, %v, %v), want (false, true, non-nil err)", connected, known, err)
	}
}

func TestFetchSID(t *testing.T) {
	cmdHandle, err := databaseconnector.NewCMDDBHandle(databaseconnector.Params{
		SID:        "HDB",
		HDBUserKey: "KEY1",
	})
	if err != nil {
		t.Fatalf("NewCMDDBHandle() unexpected error: %v", err)
	}
	db := &database{
		queryFunc: func(ctx context.Context, q string, _ commandlineexecutor.Execute) (*databaseconnector.QueryResults, error) {
			return cmdHandle.Query(ctx, q, func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{StdOut: `"HDB"`}
			})
		},
	}

	sid, err := fetchSID(context.Background(), db)
	if err != nil {
		t.Fatalf("fetchSID() unexpected error: %v", err)
	}
	if sid != "HDB" {
		t.Errorf("fetchSID() = %q, want %q", sid, "HDB")
	}
}

func TestCreateWorkerPoolKeepsRetryingUnconnectedInstances(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tracker := NewHealthTracker()
	params := Parameters{
		Config: &configpb.Configuration{
			HanaMonitoringConfiguration: &configpb.HANAMonitoringConfiguration{
				Enabled:          true,
				ExecutionThreads: 1,
				HanaInstances: []*configpb.HANAInstance{
					// Missing credentials causes connectToDatabases to fail on each tick.
					{Name: "unconnected", Host: "host1", User: "user1", Port: "30015"},
				},
			},
		},
		ConnectionRetryInterval: 5 * time.Millisecond,
		HealthTracker:           tracker,
	}

	done := make(chan struct{})
	go func() {
		createWorkerPool(ctx, params)
		close(done)
	}()

	// Must remain in the retry loop across multiple ticks rather than exiting early.
	select {
	case <-done:
		t.Fatal("createWorkerPool exited early while an instance was still unconnected")
	case <-time.After(30 * time.Millisecond):
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("createWorkerPool did not exit after context cancellation")
	}
}
