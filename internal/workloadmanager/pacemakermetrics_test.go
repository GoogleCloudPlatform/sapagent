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

package workloadmanager

import (
	"context"
	_ "embed"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"golang.org/x/oauth2/google"
	"golang.org/x/oauth2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/testing/protocmp"
	"github.com/GoogleCloudPlatform/sapagent/internal/configuration"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/commandlineexecutor"

	metricpb "google.golang.org/genproto/googleapis/api/metric"
	monitoredresourcepb "google.golang.org/genproto/googleapis/api/monitoredres"
	cpb "google.golang.org/genproto/googleapis/monitoring/v3"
	mrpb "google.golang.org/genproto/googleapis/monitoring/v3"
	timestamppb "google.golang.org/protobuf/types/known/timestamppb"
	cdpb "github.com/GoogleCloudPlatform/sapagent/protos/collectiondefinition"
)

type (
	fakeToken struct {
		T *oauth2.Token
	}
	roundTripFunc func(*http.Request) (*http.Response, error)
)

func (ft fakeToken) Token() (*oauth2.Token, error) {
	return ft.T, nil
}

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

var (
	//go:embed test_data/credentials.json
	defaultCredentials string
	//go:embed test_data/pacemaker-clone.xml
	pacemakerCloneXML string

	defaultExec = func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
		return commandlineexecutor.Result{
			StdOut: "",
			StdErr: "",
		}
	}
	defaultExists      = func(string) bool { return true }
	defaultTokenGetter = func(context.Context, ...string) (oauth2.TokenSource, error) {
		return fakeToken{T: &oauth2.Token{AccessToken: defaultCredentials}}, nil
	}
	defaultCredGetter = func(context.Context, []byte, ...string) (*google.Credentials, error) {
		return &google.Credentials{
			TokenSource: fakeToken{T: &oauth2.Token{AccessToken: defaultCredentials}},
			JSON:        []byte{},
		}, nil
	}
)

func wantErrorPacemakerMetrics(ts *timestamppb.Timestamp, pacemakerExists float64, os string) WorkloadMetrics {
	return WorkloadMetrics{
		Metrics: []*mrpb.TimeSeries{{
			Metric: &metricpb.Metric{
				Type:   "workload.googleapis.com/sap/validation/pacemaker",
				Labels: map[string]string{"saphanasr_angi_installed": "true"},
			},
			MetricKind: metricpb.MetricDescriptor_GAUGE,
			Resource: &monitoredresourcepb.MonitoredResource{
				Type: "gce_instance",
				Labels: map[string]string{
					"instance_id": "test-instance-id",
					"zone":        "test-region-zone",
					"project_id":  "test-project-id",
				},
			},
			Points: []*mrpb.Point{{
				Interval: &cpb.TimeInterval{
					StartTime: ts,
					EndTime:   ts,
				},
				Value: &cpb.TypedValue{
					Value: &cpb.TypedValue_DoubleValue{
						DoubleValue: pacemakerExists,
					},
				},
			}},
		}},
	}
}

func wantDefaultPacemakerMetrics(ts *timestamppb.Timestamp, pacemakerExists float64, os string) WorkloadMetrics {
	return WorkloadMetrics{
		Metrics: []*mrpb.TimeSeries{{
			Metric: &metricpb.Metric{
				Type: "workload.googleapis.com/sap/validation/pacemaker",
				Labels: map[string]string{
					"fence_agent":                        "fence_gce",
					"fence_agent_compute_api_access":     "false",
					"fence_agent_logging_api_access":     "false",
					"location_preference_set":            "false",
					"maintenance_mode_active":            "false",
					"migration_threshold":                "5000",
					"pcmk_delay_max":                     "test-instance-name=30",
					"pcmk_delay_base":                    "",
					"pcmk_monitor_retries":               "4",
					"pcmk_reboot_timeout":                "300",
					"resource_stickiness":                "1000",
					"saphana_demote_timeout":             "3600",
					"saphana_promote_timeout":            "3600",
					"saphana_start_timeout":              "3600",
					"saphana_stop_timeout":               "3600",
					"saphana_primary_monitor_interval":   "59",
					"saphana_primary_monitor_timeout":    "700",
					"saphana_secondary_monitor_interval": "61",
					"saphana_secondary_monitor_timeout":  "700",
					"saphanatopology_monitor_interval":   "10",
					"saphanatopology_monitor_timeout":    "600",
					"saphanatopology_start_timeout":      "600",
					"saphanatopology_stop_timeout":       "300",
					"ascs_instance":                      "",
					"ers_instance":                       "",
					"enqueue_server":                     "",
					"ascs_automatic_recover":             "false",
					"ascs_failure_timeout":               "60",
					"ascs_migration_threshold":           "3",
					"ascs_resource_stickiness":           "5000",
					"ascs_monitor_interval":              "20",
					"ascs_monitor_timeout":               "60",
					"ensa2_capable":                      "true",
					"ascs_ip":                            "",
					"ers_ip":                             "",
					"ascs_virtual_ip":                    "",
					"ers_virtual_ip":                     "",
					"ers_automatic_recover":              "false",
					"is_ers":                             "true",
					"ers_monitor_interval":               "20",
					"ers_monitor_timeout":                "60",
					"op_timeout":                         "600",
					"stonith_enabled":                    "true",
					"stonith_timeout":                    "300",
					"saphanacontroller_ra_configured":    "false",
					"saphana_automated_register":         "true",
					"saphana_duplicate_primary_timeout":  "7200",
					"saphana_prefer_site_takeover":       "true",
					"saphana_notify":                     "true",
					"saphana_clone_max":                  "2",
					"saphana_clone_node_max":             "1",
					"saphana_interleave":                 "true",
					"saphanatopology_clone_node_max":     "1",
					"saphanatopology_interleave":         "true",
					"healthcheck_monitor_interval":       "",
					"healthcheck_monitor_timeout":        "",
					"ilb_monitor_interval":               "",
					"ilb_monitor_timeout":                "",
					"ascs_healthcheck_monitor_interval":  "10",
					"ascs_healthcheck_monitor_timeout":   "20",
					"ascs_ilb_monitor_interval":          "3600",
					"ascs_ilb_monitor_timeout":           "60",
					"ers_healthcheck_monitor_interval":   "10",
					"ers_healthcheck_monitor_timeout":    "20",
					"ers_ilb_monitor_interval":           "3600",
					"ers_ilb_monitor_timeout":            "60",
					"has_alias_ip":                       "false",
					"cluster_healthy":                    "true",
					"saphanasr_angi_installed":           "true",
				},
			},
			MetricKind: metricpb.MetricDescriptor_GAUGE,
			Resource: &monitoredresourcepb.MonitoredResource{
				Type: "gce_instance",
				Labels: map[string]string{
					"instance_id": "test-instance-id",
					"zone":        "test-region-zone",
					"project_id":  "test-project-id",
				},
			},
			Points: []*mrpb.Point{{
				Interval: &cpb.TimeInterval{
					StartTime: ts,
					EndTime:   ts,
				},
				Value: &cpb.TypedValue{
					Value: &cpb.TypedValue_DoubleValue{
						DoubleValue: pacemakerExists,
					},
				},
			}},
		}},
	}
}

func TestCollectPacemakerMetricsFromConfig(t *testing.T) {
	collectionDefinition := &cdpb.CollectionDefinition{}
	err := protojson.Unmarshal(configuration.DefaultCollectionDefinition, collectionDefinition)
	if err != nil {
		t.Fatalf("Failed to load collection definition. %v", err)
	}

	tests := []struct {
		name                 string
		exec                 commandlineexecutor.Execute
		osVendorID           string
		wantPacemakerExists  float64
		wantPacemakerMetrics func(*timestamppb.Timestamp, float64, string) WorkloadMetrics
	}{
		{
			name: "ZeroValue",
			exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{} // Empty Pacemaker XML
			},
			osVendorID:           "rhel",
			wantPacemakerExists:  float64(0.0),
			wantPacemakerMetrics: wantErrorPacemakerMetrics,
		},
		{
			name: "CollectPacemakerMetricsSuccess",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if params.Executable == "rpm" {
					return commandlineexecutor.Result{}
				}
				return commandlineexecutor.Result{
					StdOut: pacemakerCloneXML,
				}
			},
			osVendorID:           "sles",
			wantPacemakerExists:  float64(1.0),
			wantPacemakerMetrics: wantDefaultPacemakerMetrics,
		},
	}

	now = func() int64 {
		return int64(1660930735)
	}
	nts := &timestamppb.Timestamp{
		Seconds: now(),
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			defaultIIR.Read(context.Background(), defaultConfiguration, defaultMapperFunc)
			want := test.wantPacemakerMetrics(nts, test.wantPacemakerExists, "test-os-version")

			exec := func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if params.Executable == "curl" {
					t.Errorf("CollectPacemakerMetricsFromConfig() executed curl subprocess, want in-process HTTP client")
				}
				return test.exec(ctx, params)
			}
			httpClient := &http.Client{
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusForbidden,
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"message":"denied"}}`)),
						Header:     make(http.Header),
					}, nil
				}),
			}

			p := Parameters{
				Config:                defaultConfiguration,
				Execute:               exec,
				Exists:                defaultExists,
				ConfigFileReader:      defaultFileReader,
				DefaultTokenGetter:    defaultTokenGetter,
				JSONCredentialsGetter: defaultCredGetter,
				HTTPClient:            httpClient,
				WorkloadConfig:        collectionDefinition.GetWorkloadValidation(),
				OSType:                "linux",
				osVendorID:            test.osVendorID,
			}
			got := CollectPacemakerMetricsFromConfig(t.Context(), p)
			if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
				t.Errorf("CollectPacemakerMetricsFromConfig() returned unexpected metric labels diff (-want +got):\n%s", diff)
			}
		})
	}
}
