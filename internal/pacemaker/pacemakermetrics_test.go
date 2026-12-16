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

package pacemaker

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"google.golang.org/api/compute/v1"
	"golang.org/x/oauth2/google"
	"golang.org/x/oauth2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/testing/protocmp"
	"github.com/GoogleCloudPlatform/sapagent/internal/configuration"
	"github.com/GoogleCloudPlatform/sapagent/internal/instanceinfo"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/commandlineexecutor"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/gce/fake"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"

	timestamppb "google.golang.org/protobuf/types/known/timestamppb"
	wpb "google.golang.org/protobuf/types/known/wrapperspb"
	cdpb "github.com/GoogleCloudPlatform/sapagent/protos/collectiondefinition"
	cnfpb "github.com/GoogleCloudPlatform/sapagent/protos/configuration"
	iipb "github.com/GoogleCloudPlatform/sapagent/protos/instanceinfo"
	wvpb "github.com/GoogleCloudPlatform/sapagent/protos/wlmvalidation"
	cmpb "github.com/GoogleCloudPlatform/workloadagentplatform/sharedprotos/configurablemetrics"
)

func TestMain(t *testing.M) {
	log.SetupLoggingForTest()
	os.Exit(t.Run())
}

type (
	mockReadCloser struct{}
	fakeToken      struct {
		T *oauth2.Token
	}
	fakeErrorToken struct{}
	fakeDiskMapper struct {
		err error
		out string
	}
	roundTripFunc func(*http.Request) (*http.Response, error)
)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newMockHTTPClient(statusCode int, body string, err error) *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			if err != nil {
				return nil, err
			}
			return &http.Response{
				StatusCode: statusCode,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}),
	}
}

var (
	//go:embed test_data/credentials.json
	defaultCredentials string
	//go:embed test_data/crm-mon.xml
	defaultCRMMonXML string
	//go:embed test_data/metricoverride.yaml
	testFS embed.FS

	defaultPacemakerConfigNoCloudProperties = &cnfpb.Configuration{
		BareMetal: false,
	}

	defaultExec = func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
		return commandlineexecutor.Result{
			StdOut: "",
			StdErr: "",
		}
	}
	defaultExists      = func(string) bool { return true }
	defaultToxenGetter = func(context.Context, ...string) (oauth2.TokenSource, error) {
		return fakeToken{T: &oauth2.Token{AccessToken: defaultCredentials}}, nil
	}
	defaultCredGetter = func(context.Context, []byte, ...string) (*google.Credentials, error) {
		return &google.Credentials{
			TokenSource: fakeToken{T: &oauth2.Token{AccessToken: defaultCredentials}},
			JSON:        []byte{},
		}, nil
	}

	defaultFileReader = ConfigFileReader(func(data string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(data)), nil
	})
	fileReaderError = ConfigFileReader(func(data string) (io.ReadCloser, error) {
		return nil, errors.New("Could not find file")
	})

	defaultDiskMapper = &fakeDiskMapper{err: nil, out: "disk-mapping"}
	defaultMapperFunc = func() (map[instanceinfo.InterfaceName][]instanceinfo.NetworkAddress, error) {
		return map[instanceinfo.InterfaceName][]instanceinfo.NetworkAddress{"lo": []instanceinfo.NetworkAddress{instanceinfo.NetworkAddress(defaultNetworkIP)}}, nil
	}
	defaultNetworkIP = "127.0.0.1"

	defaultGCEService = &fake.TestGCE{
		GetDiskResp: []*compute.Disk{{
			Type: "/some/path/default-disk-type",
		}, {
			Type: "/some/path/default-disk-type",
		}, {
			Type: "/some/path/default-disk-type",
		}},
		GetDiskErr: []error{nil, nil, nil},
		ListDisksResp: []*compute.DiskList{
			{
				Items: []*compute.Disk{
					{
						Name: "disk-name",
						Type: "/some/path/default-disk-type",
					},
					{
						Name: "other-disk-device-name",
						Type: "/some/path/default-disk-type",
					},
					{
						Name: "hana-disk-name",
						Type: "/some/path/default-disk-type",
					},
				},
			},
		},
		ListDisksErr: []error{nil},
		GetInstanceResp: []*compute.Instance{{
			MachineType:       "test-machine-type",
			CpuPlatform:       "test-cpu-platform",
			CreationTimestamp: "test-creation-timestamp",
			Disks: []*compute.AttachedDisk{
				{
					Source:     "/some/path/disk-name",
					DeviceName: "disk-device-name",
					Type:       "PERSISTENT",
				},
				{
					Source:     "",
					DeviceName: "other-disk-device-name",
					Type:       "SCRATCH",
				},
				{
					Source:     "/some/path/hana-disk-name",
					DeviceName: "sdb",
					Type:       "PERSISTENT",
				},
			},
			NetworkInterfaces: []*compute.NetworkInterface{
				{
					Name:      "network-name",
					Network:   "test-network",
					NetworkIP: defaultNetworkIP,
				},
			},
		},
		},
		GetInstanceErr: []error{nil},
		ListZoneOperationsResp: []*compute.OperationList{{
			Items: []*compute.Operation{
				{
					EndTime: "2022-08-23T12:00:01.000-04:00",
				},
				{
					EndTime: "2022-08-23T12:00:00.000-04:00",
				},
			},
		},
		},
		ListZoneOperationsErr: []error{nil},
	}
	defaultIIR = instanceinfo.New(defaultDiskMapper, defaultGCEService)

	jsonResponseError = `
{
	"error": {
		"code": "1",
		"message": "generic error message"
	}
}
`
	jsonHealthyResponse = `
{
	"error": null
}
`
	defaultConfiguration = &cnfpb.Configuration{
		CloudProperties: &iipb.CloudProperties{
			InstanceName: "test-instance-name",
			InstanceId:   "test-instance-id",
			Zone:         "test-region-zone",
			ProjectId:    "test-project-id",
		},
		AgentProperties: &cnfpb.AgentProperties{Name: "sapagent", Version: "1.0"},
		CollectionConfiguration: &cnfpb.CollectionConfiguration{
			CollectWorkloadValidationMetrics: wpb.Bool(true),
		},
		SupportConfiguration: &cnfpb.SupportConfiguration{
			SendWorkloadValidationMetricsToCloudMonitoring: &wpb.BoolValue{Value: true},
		},
	}
)

func (f *fakeDiskMapper) ForDeviceName(ctx context.Context, deviceName string) (string, error) {
	return deviceName, f.err
}

func (ft fakeToken) Token() (*oauth2.Token, error) {
	return ft.T, nil
}

func (ft fakeErrorToken) Token() (*oauth2.Token, error) {
	return nil, errors.New("Could not generate token")
}

func (m mockReadCloser) Read(p []byte) (n int, err error) {
	return 0, errors.New("Stream error")
}

func (m mockReadCloser) Close() error {
	return nil
}

func wantErrorPacemakerMetrics(ts *timestamppb.Timestamp, pacemakerExists float64, os string, locationPref string) map[string]string {
	return map[string]string{
		"saphanasr_angi_installed": "true",
	}
}

func wantServiceAccountErrorPacemakerMetrics(ts *timestamppb.Timestamp, pacemakerExists float64, os string, locationPref string) map[string]string {
	return map[string]string{
		"fence_agent":              "fence_gce",
		"pcmk_delay_max":           "test-instance-name=45",
		"pcmk_delay_base":          "",
		"pcmk_monitor_retries":     "5",
		"pcmk_reboot_timeout":      "200",
		"saphanasr_angi_installed": "false",
	}
}

func wantDefaultPacemakerMetrics(ts *timestamppb.Timestamp, pacemakerExists float64, os string, locationPref string) map[string]string {
	return map[string]string{
		"fence_agent":                       "fence_gce",
		"pcmk_delay_max":                    "test-instance-name=45",
		"pcmk_delay_base":                   "",
		"pcmk_monitor_retries":              "5",
		"pcmk_reboot_timeout":               "200",
		"fence_agent_compute_api_access":    "false",
		"fence_agent_logging_api_access":    "false",
		"location_preference_set":           locationPref,
		"maintenance_mode_active":           "false",
		"stonith_enabled":                   "",
		"stonith_timeout":                   "",
		"ascs_instance":                     "",
		"ers_instance":                      "",
		"enqueue_server":                    "",
		"saphanacontroller_ra_configured":   "false",
		"saphana_automated_register":        "",
		"saphana_duplicate_primary_timeout": "",
		"saphana_prefer_site_takeover":      "",
		"saphana_notify":                    "",
		"saphana_clone_max":                 "",
		"saphana_clone_node_max":            "",
		"saphana_interleave":                "",
		"saphanatopology_clone_node_max":    "",
		"saphanatopology_interleave":        "",
		"ascs_automatic_recover":            "",
		"ascs_failure_timeout":              "",
		"ascs_migration_threshold":          "",
		"ascs_resource_stickiness":          "",
		"ascs_monitor_interval":             "",
		"ascs_monitor_timeout":              "",
		"ensa2_capable":                     "",
		"ascs_ip":                           "",
		"ers_ip":                            "",
		"ascs_virtual_ip":                   "",
		"ers_virtual_ip":                    "",
		"ers_automatic_recover":             "",
		"is_ers":                            "",
		"ers_monitor_interval":              "",
		"ers_monitor_timeout":               "",
		"op_timeout":                        "",
		"healthcheck_monitor_interval":      "",
		"healthcheck_monitor_timeout":       "",
		"ilb_monitor_interval":              "",
		"ilb_monitor_timeout":               "",
		"ascs_healthcheck_monitor_interval": "",
		"ascs_healthcheck_monitor_timeout":  "",
		"ascs_ilb_monitor_interval":         "",
		"ascs_ilb_monitor_timeout":          "",
		"ers_healthcheck_monitor_interval":  "",
		"ers_healthcheck_monitor_timeout":   "",
		"ers_ilb_monitor_interval":          "",
		"ers_ilb_monitor_timeout":           "",
		"has_alias_ip":                      "false",
		"cluster_healthy":                   "true",
		"saphanasr_angi_installed":          "true",
	}
}

func wantCustomWorkloadConfigMetrics(ts *timestamppb.Timestamp, pacemakerExists float64, os string, locationPref string) map[string]string {
	return map[string]string{
		"location_preference_set": locationPref,
		"foo":                     "true",
	}
}

func wantCLIPreferPacemakerMetrics(ts *timestamppb.Timestamp, pacemakerExists float64, os string, locationPref string) map[string]string {
	return map[string]string{
		"fence_agent":                        "gcpstonith",
		"pcmk_delay_max":                     "test-instance-name=30",
		"pcmk_delay_base":                    "",
		"pcmk_monitor_retries":               "4",
		"pcmk_reboot_timeout":                "300",
		"migration_threshold":                "5000",
		"fence_agent_compute_api_access":     "false",
		"fence_agent_logging_api_access":     "false",
		"location_preference_set":            locationPref,
		"maintenance_mode_active":            "true",
		"resource_stickiness":                "1000",
		"saphana_demote_timeout":             "3600",
		"saphana_promote_timeout":            "3600",
		"saphana_start_timeout":              "3600",
		"saphana_stop_timeout":               "3600",
		"saphana_primary_monitor_interval":   "60",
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
		"saphanacontroller_ra_configured":    "true",
		"saphana_automated_register":         "true",
		"saphana_duplicate_primary_timeout":  "7200",
		"saphana_prefer_site_takeover":       "true",
		"saphana_notify":                     "true",
		"saphana_clone_max":                  "2",
		"saphana_clone_node_max":             "1",
		"saphana_interleave":                 "true",
		"saphanatopology_clone_node_max":     "1",
		"saphanatopology_interleave":         "true",
		"ascs_automatic_recover":             "",
		"ascs_failure_timeout":               "",
		"ascs_migration_threshold":           "",
		"ascs_resource_stickiness":           "",
		"ascs_monitor_interval":              "",
		"ascs_monitor_timeout":               "",
		"ensa2_capable":                      "",
		"ascs_ip":                            "",
		"ers_ip":                             "",
		"ascs_virtual_ip":                    "",
		"ers_virtual_ip":                     "",
		"ers_automatic_recover":              "",
		"is_ers":                             "",
		"ers_monitor_interval":               "",
		"ers_monitor_timeout":                "",
		"op_timeout":                         "600",
		"stonith_enabled":                    "true",
		"stonith_timeout":                    "300",
		"healthcheck_monitor_interval":       "10",
		"healthcheck_monitor_timeout":        "20",
		"ilb_monitor_interval":               "3600",
		"ilb_monitor_timeout":                "60",
		"ascs_healthcheck_monitor_interval":  "",
		"ascs_healthcheck_monitor_timeout":   "",
		"ascs_ilb_monitor_interval":          "",
		"ascs_ilb_monitor_timeout":           "",
		"ers_healthcheck_monitor_interval":   "",
		"ers_healthcheck_monitor_timeout":    "",
		"ers_ilb_monitor_interval":           "",
		"ers_ilb_monitor_timeout":            "",
		"has_alias_ip":                       "false",
		"cluster_healthy":                    "true",
		"saphanasr_angi_installed":           "true",
	}
}

func wantClonePacemakerMetrics(ts *timestamppb.Timestamp, pacemakerExists float64, os string, locationPref string) map[string]string {
	return map[string]string{
		"fence_agent":                        "fence_gce",
		"pcmk_delay_max":                     "rhel-ha1=30",
		"pcmk_delay_base":                    "",
		"pcmk_monitor_retries":               "4",
		"pcmk_reboot_timeout":                "300",
		"migration_threshold":                "5000",
		"fence_agent_compute_api_access":     "false",
		"fence_agent_logging_api_access":     "false",
		"location_preference_set":            locationPref,
		"maintenance_mode_active":            "false",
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
	}
}

func wantNoPropertiesPacemakerMetrics(ts *timestamppb.Timestamp, pacemakerExists float64, os string, locationPref string) map[string]string {
	return map[string]string{
		"saphanasr_angi_installed": "true",
	}
}

func wantSuccessfulAccessPacemakerMetrics(ts *timestamppb.Timestamp, pacemakerExists float64, os string, locationPref string) map[string]string {
	return map[string]string{
		"fence_agent":                       "fence_gce",
		"pcmk_delay_max":                    "test-instance-name=45",
		"pcmk_delay_base":                   "",
		"pcmk_monitor_retries":              "5",
		"pcmk_reboot_timeout":               "200",
		"fence_agent_compute_api_access":    "true",
		"fence_agent_logging_api_access":    "true",
		"location_preference_set":           locationPref,
		"maintenance_mode_active":           "false",
		"stonith_enabled":                   "",
		"stonith_timeout":                   "",
		"ascs_instance":                     "",
		"ers_instance":                      "",
		"enqueue_server":                    "",
		"saphanacontroller_ra_configured":   "false",
		"saphana_automated_register":        "",
		"saphana_duplicate_primary_timeout": "",
		"saphana_prefer_site_takeover":      "",
		"saphana_notify":                    "",
		"saphana_clone_max":                 "",
		"saphana_clone_node_max":            "",
		"saphana_interleave":                "",
		"saphanatopology_clone_node_max":    "",
		"saphanatopology_interleave":        "",
		"ascs_automatic_recover":            "",
		"ascs_failure_timeout":              "",
		"ascs_migration_threshold":          "",
		"ascs_resource_stickiness":          "",
		"ascs_monitor_interval":             "",
		"ascs_monitor_timeout":              "",
		"ensa2_capable":                     "",
		"ascs_ip":                           "",
		"ers_ip":                            "",
		"ascs_virtual_ip":                   "",
		"ers_virtual_ip":                    "",
		"ers_automatic_recover":             "",
		"is_ers":                            "",
		"ers_monitor_interval":              "",
		"ers_monitor_timeout":               "",
		"op_timeout":                        "",
		"healthcheck_monitor_interval":      "",
		"healthcheck_monitor_timeout":       "",
		"ilb_monitor_interval":              "",
		"ilb_monitor_timeout":               "",
		"ascs_healthcheck_monitor_interval": "",
		"ascs_healthcheck_monitor_timeout":  "",
		"ascs_ilb_monitor_interval":         "",
		"ascs_ilb_monitor_timeout":          "",
		"ers_healthcheck_monitor_interval":  "",
		"ers_healthcheck_monitor_timeout":   "",
		"ers_ilb_monitor_interval":          "",
		"ers_ilb_monitor_timeout":           "",
		"has_alias_ip":                      "false",
		"cluster_healthy":                   "true",
		"saphanasr_angi_installed":          "true",
	}
}

func mustParseCRMMon(t *testing.T, xmlData string) *CRMMon {
	t.Helper()
	crmMon, err := parseCRMMon([]byte(xmlData))
	if err != nil {
		t.Fatalf("parseCRMMon() returned unexpected error: %v", err)
	}
	return crmMon
}

func TestCheckAPIAccess(t *testing.T) {
	tests := []struct {
		name        string
		client      *http.Client
		method      string
		endpointURL string
		body        []byte
		want        bool
		wantErr     bool
	}{
		{
			name:        "transport_error",
			client:      newMockHTTPClient(0, "", errors.New("could not resolve URL")),
			method:      http.MethodGet,
			endpointURL: "https://compute.googleapis.com/compute/v1/projects/test-project?fields=id",
			want:        false,
			wantErr:     true,
		},
		{
			name:        "invalid_url",
			client:      newMockHTTPClient(http.StatusOK, jsonHealthyResponse, nil),
			method:      http.MethodGet,
			endpointURL: "://bad-url",
			want:        false,
			wantErr:     true,
		},
		{
			name:        "unauthorized_status",
			client:      newMockHTTPClient(http.StatusUnauthorized, `{"error":{"code":401,"message":"unauthorized"}}`, nil),
			method:      http.MethodGet,
			endpointURL: "https://compute.googleapis.com/compute/v1/projects/test-project?fields=id",
			want:        false,
			wantErr:     false,
		},
		{
			name:        "forbidden_status",
			client:      newMockHTTPClient(http.StatusForbidden, `{"error":{"code":403,"message":"permission denied"}}`, nil),
			method:      http.MethodGet,
			endpointURL: "https://compute.googleapis.com/compute/v1/projects/test-project?fields=id",
			want:        false,
			wantErr:     false,
		},
		{
			name:        "server_error_status",
			client:      newMockHTTPClient(http.StatusInternalServerError, `{"error":{"code":500,"message":"internal error"}}`, nil),
			method:      http.MethodGet,
			endpointURL: "https://compute.googleapis.com/compute/v1/projects/test-project?fields=id",
			want:        false,
			wantErr:     true,
		},
		{
			name:        "invalid_json_body",
			client:      newMockHTTPClient(http.StatusOK, "<http>Error 403</http>", nil),
			method:      http.MethodGet,
			endpointURL: "https://compute.googleapis.com/compute/v1/projects/test-project?fields=id",
			want:        false,
			wantErr:     true,
		},
		{
			name:        "valid_json_response_error_string_code",
			client:      newMockHTTPClient(http.StatusOK, jsonResponseError, nil),
			method:      http.MethodGet,
			endpointURL: "https://compute.googleapis.com/compute/v1/projects/test-project?fields=id",
			want:        false,
			wantErr:     false,
		},
		{
			name:        "valid_json_response_error_numeric_code",
			client:      newMockHTTPClient(http.StatusOK, `{"error":{"code":403,"message":"denied"}}`, nil),
			method:      http.MethodGet,
			endpointURL: "https://compute.googleapis.com/compute/v1/projects/test-project?fields=id",
			want:        false,
			wantErr:     false,
		},
		{
			name:        "valid_json_null_error",
			client:      newMockHTTPClient(http.StatusOK, jsonHealthyResponse, nil),
			method:      http.MethodGet,
			endpointURL: "https://compute.googleapis.com/compute/v1/projects/test-project?fields=id",
			want:        true,
			wantErr:     false,
		},
		{
			name:        "valid_json_empty_object",
			client:      newMockHTTPClient(http.StatusOK, `{}`, nil),
			method:      http.MethodPost,
			endpointURL: "https://logging.googleapis.com/v2/entries:write",
			body:        []byte(`{"dryRun":true}`),
			want:        true,
			wantErr:     false,
		},
		{
			name:        "valid_json_compute_id",
			client:      newMockHTTPClient(http.StatusOK, `{"id":"123456789"}`, nil),
			method:      http.MethodGet,
			endpointURL: "https://compute.googleapis.com/compute/v1/projects/test-project?fields=id",
			want:        true,
			wantErr:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, gotErr := checkAPIAccess(t.Context(), tc.client, tc.method, tc.endpointURL, "test-token", tc.body)
			if got != tc.want {
				t.Errorf("checkAPIAccess(%q, %q) = %v, want %v", tc.method, tc.endpointURL, got, tc.want)
			}
			if (gotErr != nil) != tc.wantErr {
				t.Errorf("checkAPIAccess(%q, %q) error = %v, wantErr %v", tc.method, tc.endpointURL, gotErr, tc.wantErr)
			}
		})
	}
}

func TestSetPacemakerAPIAccess(t *testing.T) {
	tests := []struct {
		name   string
		client *http.Client
		want   map[string]string
	}{
		{
			name:   "access_failures_json_error",
			client: newMockHTTPClient(http.StatusOK, jsonResponseError, nil),
			want: map[string]string{
				"fence_agent_compute_api_access": "false",
				"fence_agent_logging_api_access": "false",
			},
		},
		{
			name:   "access_failures_forbidden",
			client: newMockHTTPClient(http.StatusForbidden, `{"error":{"code":403,"message":"denied"}}`, nil),
			want: map[string]string{
				"fence_agent_compute_api_access": "false",
				"fence_agent_logging_api_access": "false",
			},
		},
		{
			name:   "access_errors",
			client: newMockHTTPClient(0, "", errors.New("could not resolve URL")),
			want: map[string]string{
				"fence_agent_compute_api_access": "false",
				"fence_agent_logging_api_access": "false",
			},
		},
		{
			name:   "access_successful",
			client: newMockHTTPClient(http.StatusOK, jsonHealthyResponse, nil),
			want: map[string]string{
				"fence_agent_compute_api_access": "true",
				"fence_agent_logging_api_access": "true",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := map[string]string{}
			setPacemakerAPIAccess(t.Context(), got, "test-project", "test-token", tc.client)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("setPacemakerAPIAccess() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSetPacemakerAPIAccessRequestEncodingAndAuth(t *testing.T) {
	tests := []struct {
		name        string
		projectID   string
		bearerToken string
	}{
		{
			name:        "standard_project_id",
			projectID:   "core-connect-dev",
			bearerToken: "ya29.test-token",
		},
		{
			name:        "path_and_query_injection_chars",
			projectID:   "proj/../other?injected=1#frag",
			bearerToken: "ya29.test-token",
		},
		{
			name:        "json_injection_chars",
			projectID:   `proj","dryRun":false,"x":"`,
			bearerToken: "ya29.test-token",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			type capturedRequest struct {
				method      string
				rawURL      string
				query       string
				authHeader  string
				contentType string
				body        []byte
			}
			var captured []capturedRequest
			client := &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					var bodyBytes []byte
					if req.Body != nil {
						var err error
						bodyBytes, err = io.ReadAll(req.Body)
						if err != nil {
							return nil, err
						}
					}
					captured = append(captured, capturedRequest{
						method:      req.Method,
						rawURL:      req.URL.String(),
						query:       req.URL.RawQuery,
						authHeader:  req.Header.Get("Authorization"),
						contentType: req.Header.Get("Content-Type"),
						body:        bodyBytes,
					})
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{}`)),
						Header:     make(http.Header),
					}, nil
				}),
			}

			labels := map[string]string{}
			setPacemakerAPIAccess(t.Context(), labels, tc.projectID, tc.bearerToken, client)

			wantLabels := map[string]string{
				"fence_agent_compute_api_access": "true",
				"fence_agent_logging_api_access": "true",
			}
			if diff := cmp.Diff(wantLabels, labels); diff != "" {
				t.Errorf("setPacemakerAPIAccess(%q) labels diff (-want +got):\n%s", tc.projectID, diff)
			}
			if len(captured) != 2 {
				t.Fatalf("setPacemakerAPIAccess(%q) made %d HTTP requests, want 2", tc.projectID, len(captured))
			}

			wantAuth := "Bearer " + tc.bearerToken
			escapedProjectID := url.PathEscape(tc.projectID)

			computeReq := captured[0]
			if computeReq.method != http.MethodGet {
				t.Errorf("compute request method = %q, want %q", computeReq.method, http.MethodGet)
			}
			wantComputeURL := fmt.Sprintf("https://compute.googleapis.com/compute/v1/projects/%s?fields=id", escapedProjectID)
			if computeReq.rawURL != wantComputeURL {
				t.Errorf("compute request URL = %q, want %q", computeReq.rawURL, wantComputeURL)
			}
			if computeReq.query != "fields=id" {
				t.Errorf("compute request query = %q, want %q", computeReq.query, "fields=id")
			}
			if computeReq.authHeader != wantAuth {
				t.Errorf("compute request Authorization header = %q, want %q", computeReq.authHeader, wantAuth)
			}

			loggingReq := captured[1]
			if loggingReq.method != http.MethodPost {
				t.Errorf("logging request method = %q, want %q", loggingReq.method, http.MethodPost)
			}
			wantLoggingURL := "https://logging.googleapis.com/v2/entries:write"
			if loggingReq.rawURL != wantLoggingURL {
				t.Errorf("logging request URL = %q, want %q", loggingReq.rawURL, wantLoggingURL)
			}
			if loggingReq.authHeader != wantAuth {
				t.Errorf("logging request Authorization header = %q, want %q", loggingReq.authHeader, wantAuth)
			}
			if loggingReq.contentType != "application/json" {
				t.Errorf("logging request Content-Type = %q, want %q", loggingReq.contentType, "application/json")
			}
			var gotPayload loggingWriteRequest
			if err := json.Unmarshal(loggingReq.body, &gotPayload); err != nil {
				t.Fatalf("json.Unmarshal(logging request body %q) failed: %v", string(loggingReq.body), err)
			}
			wantPayload := loggingWriteRequest{
				DryRun: true,
				Entries: []loggingEntry{{
					LogName:     fmt.Sprintf("projects/%s/logs/test-log", escapedProjectID),
					Resource:    loggingResource{Type: "gce_instance"},
					TextPayload: "foo",
				}},
			}
			if diff := cmp.Diff(wantPayload, gotPayload); diff != "" {
				t.Errorf("logging request payload diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestIsPacemakerTruthy(t *testing.T) {
	tests := []struct {
		name string
		val  string
		want bool
	}{
		{name: "True", val: "true", want: true},
		{name: "TrueUpperCase", val: "TRUE", want: true},
		{name: "Yes", val: "yes", want: true},
		{name: "YesMixedCaseWithSpaces", val: "  Yes  ", want: true},
		{name: "On", val: "on", want: true},
		{name: "One", val: "1", want: true},
		{name: "False", val: "false", want: false},
		{name: "No", val: "no", want: false},
		{name: "Off", val: "off", want: false},
		{name: "Zero", val: "0", want: false},
		{name: "Empty", val: "", want: false},
		{name: "Invalid", val: "enabled", want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isPacemakerTruthy(test.val); got != test.want {
				t.Errorf("isPacemakerTruthy(%q) = %v, want %v", test.val, got, test.want)
			}
		})
	}
}

func TestSetPacemakerMaintenanceMode(t *testing.T) {
	tests := []struct {
		name string
		cib  *CIB
		want map[string]string
	}{
		{
			name: "NilCIB",
			cib:  nil,
			want: map[string]string{"maintenance_mode_active": "false"},
		},
		{
			name: "MaintenanceModeAbsent",
			cib: &CIB{
				Configuration: Configuration{
					CRMConfig: CRMConfig{
						ClusterPropertySets: []ClusterPropertySet{
							{
								ID: "cib-bootstrap-options",
								NVPairs: []NVPair{
									{Name: "stonith-enabled", Value: "true"},
								},
							},
						},
					},
				},
			},
			want: map[string]string{"maintenance_mode_active": "false"},
		},
		{
			name: "NonBootstrapPropertySetIgnored",
			cib: &CIB{
				Configuration: Configuration{
					CRMConfig: CRMConfig{
						ClusterPropertySets: []ClusterPropertySet{
							{
								ID: "custom-options",
								NVPairs: []NVPair{
									{Name: "maintenance-mode", Value: "true"},
								},
							},
						},
					},
				},
			},
			want: map[string]string{"maintenance_mode_active": "false"},
		},
		{
			name: "MaintenanceModeFalsy",
			cib: &CIB{
				Configuration: Configuration{
					CRMConfig: CRMConfig{
						ClusterPropertySets: []ClusterPropertySet{
							{
								ID: "cib-bootstrap-options",
								NVPairs: []NVPair{
									{Name: "maintenance-mode", Value: "false"},
								},
							},
						},
					},
				},
			},
			want: map[string]string{"maintenance_mode_active": "false"},
		},
		{
			name: "MaintenanceModeTruthy",
			cib: &CIB{
				Configuration: Configuration{
					CRMConfig: CRMConfig{
						ClusterPropertySets: []ClusterPropertySet{
							{
								ID: "cib-bootstrap-options",
								NVPairs: []NVPair{
									{Name: "maintenance-mode", Value: "true"},
								},
							},
						},
					},
				},
			},
			want: map[string]string{"maintenance_mode_active": "true"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := map[string]string{}
			setPacemakerMaintenanceMode(t.Context(), got, test.cib)

			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("setPacemakerMaintenanceMode() returned unexpected metric labels diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSetPacemakerClusterHealthy(t *testing.T) {
	tests := []struct {
		name string
		exec commandlineexecutor.Execute
		want map[string]string
	}{
		{
			name: "TestClusterHealthy",
			exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{
					StdOut: "Cluster Summary:\n* Stack: corosync\n* Online: [ hana-ha-test-primary hana-ha-test-secondary ]",
					StdErr: "",
				}
			},
			want: map[string]string{"cluster_healthy": "true"},
		},
		{
			name: "TestClusterUnhealthyOffline",
			exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{
					StdOut: "Cluster Summary\n*StackNode List\nOffline: [ hana-ha-test-primary hana-ha-test-secondary ]\nFailed Fencing Actions",
					StdErr: "",
				}
			},
			want: map[string]string{"cluster_healthy": "false"},
		},
		{
			name: "TestClusterUnhealthyUnclean",
			exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{
					StdOut: "Cluster Summary\n*StackNode List\nUnclean: [ hana-ha-test-secondary ]\nFailed Fencing Actions\nMigration Summary:\n",
					StdErr: "",
				}
			},
			want: map[string]string{"cluster_healthy": "false"},
		},
		{
			name: "TestClusterHealthyCommandFailed",
			exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{
					StdOut: "",
					StdErr: "102",
					Error:  errors.New("crm_mon: Error: cluster is not available on this node"),
				}
			},
			want: map[string]string{"cluster_healthy": "command_failed"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := map[string]string{}
			setPacemakerClusterHealthy(context.Background(), got, test.exec)

			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("setPacemakerClusterHealthy() returned unexpected metric labels diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestPacemakerSetLabelsForRscNvPairs(t *testing.T) {
	tests := []struct {
		name       string
		nvPairs    []NVPair
		nameToFind string
		want       map[string]string
	}{
		{
			name:       "TestRSCNVPairsEmptyArray",
			nvPairs:    []NVPair{},
			nameToFind: "TestValue",
			want:       map[string]string{},
		},
		{
			name: "TestRSCNVPairsMatchedValues",
			nvPairs: []NVPair{
				NVPair{
					Name:  "TestValue",
					Value: "TestMappingForValue",
				},
				NVPair{
					Name:  "TestValue",
					Value: "SecondMapping",
				},
				NVPair{
					Name:  "SecondValue",
					Value: "ThirdMapping",
				},
			},
			nameToFind: "TestValue",
			want:       map[string]string{"TestValue": "SecondMapping"},
		},
		{
			name: "TestRSCNVPairsNoMatch",
			nvPairs: []NVPair{
				NVPair{
					Name:  "Test-Value",
					Value: "TestMappingForValue",
				},
			},
			nameToFind: "Test-Value",
			want:       map[string]string{"Test_Value": "TestMappingForValue"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := map[string]string{}
			setLabelsForRSCNVPairs(got, test.nvPairs, test.nameToFind)

			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("setLabelsForRscNvPairs() returned unexpected metric labels diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestIteratePrimitiveChild(t *testing.T) {
	tests := []struct {
		name         string
		attribute    ClusterPropertySet
		classNode    string
		typeNode     string
		idNode       string
		returnMap    map[string]string
		instanceName string
		want         string
		wantLabels   map[string]string
	}{
		{
			name: "TestIteratePrimitiveChildNoMatches",
			attribute: ClusterPropertySet{
				ID: "Test",
				NVPairs: []NVPair{
					{
						Name:  "TestValue",
						Value: "TestMappingForValue",
					},
				},
			},
			classNode:    "fake-class",
			typeNode:     "fake-type",
			idNode:       "asdf",
			returnMap:    map[string]string{},
			instanceName: "instance-name",
			want:         "",
			wantLabels:   map[string]string{},
		},
		{
			name: "TestIteratePrimitiveChildFenceKeys",
			attribute: ClusterPropertySet{
				ID: "Test",
				NVPairs: []NVPair{
					{
						Name:  "pcmk_delay_base",
						Value: "2",
					},
					{
						Name:  "pcmk_reboot_timeout",
						Value: "1",
					},
					{
						Name:  "pcmk_monitor_retries",
						Value: "3",
					},
				},
			},
			classNode:    "fake-class",
			typeNode:     "fake-type",
			idNode:       "instance_node_1",
			returnMap:    map[string]string{},
			instanceName: "instance_node_1",
			want:         "",
			wantLabels: map[string]string{
				"pcmk_delay_base":      "2",
				"pcmk_reboot_timeout":  "1",
				"pcmk_monitor_retries": "3",
			},
		},
		{
			name: "TestIteratePrimitiveChildServicePath",
			attribute: ClusterPropertySet{ID: "Test",
				NVPairs: []NVPair{
					NVPair{
						Name:  "serviceaccount",
						Value: "test/account/path",
					},
				},
			},
			classNode:    "fake-class",
			typeNode:     "fake-type",
			idNode:       "instance_node_1",
			returnMap:    map[string]string{},
			instanceName: "instance_node_1",
			want:         "test/account/path",
			wantLabels: map[string]string{
				"pcmk_delay_base":      "",
				"pcmk_reboot_timeout":  "",
				"pcmk_monitor_retries": "",
			},
		},
		{
			name: "TestIteratePrimitiveChildFenceGCE",
			attribute: ClusterPropertySet{ID: "Test",
				NVPairs: []NVPair{
					NVPair{
						Name:  "pcmk_delay_base",
						Value: "0",
					},
					NVPair{
						Name:  "port",
						Value: "instance_node_1",
					},
				},
			},
			classNode:    "fake-class",
			typeNode:     "fence_gce",
			idNode:       "fake_node",
			returnMap:    map[string]string{},
			instanceName: "instance_node_1",
			want:         "",
			wantLabels: map[string]string{
				"pcmk_delay_base":      "0",
				"pcmk_reboot_timeout":  "",
				"pcmk_monitor_retries": "",
			},
		},
		{
			name: "TestIteratePrimitiveChildFenceGCENoPortMatch",
			attribute: ClusterPropertySet{ID: "Test",
				NVPairs: []NVPair{
					NVPair{
						Name:  "pcmk_delay_base",
						Value: "0",
					},
					NVPair{
						Name:  "port",
						Value: "instance_node_2",
					},
				},
			},
			classNode:    "fake-class",
			typeNode:     "fence_gce",
			idNode:       "fake_node",
			returnMap:    map[string]string{},
			instanceName: "instance_node_1",
			want:         "",
			wantLabels:   map[string]string{},
		},
		{
			name: "TestIteratePrimitiveChildStonith",
			attribute: ClusterPropertySet{ID: "Test",
				NVPairs: []NVPair{
					NVPair{
						Name:  "pcmk_delay_base",
						Value: "0",
					},
					NVPair{
						Name:  "serviceaccount",
						Value: "external/test/account/path",
					},
				},
			},
			classNode:    "stonith",
			typeNode:     "external/fake-type",
			idNode:       "instance_node_1",
			returnMap:    map[string]string{},
			instanceName: "instance_node_1",
			want:         "external/test/account/path",
			wantLabels: map[string]string{
				"pcmk_delay_base":      "0",
				"pcmk_reboot_timeout":  "",
				"pcmk_monitor_retries": "",
				"fence_agent":          "fake-type",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			gotLabels := map[string]string{}
			got := iteratePrimitiveChild(gotLabels, test.attribute, test.classNode, test.typeNode, test.idNode, test.returnMap, test.instanceName)

			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("iteratePrimitiveChild() returned unexpected account path value (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(test.wantLabels, gotLabels); diff != "" {
				t.Errorf("iteratePrimitiveChild() returned unexpected metric labels diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestIteratePrimitiveChildReturnMap(t *testing.T) {
	tests := []struct {
		name         string
		attribute    ClusterPropertySet
		classNode    string
		typeNode     string
		idNode       string
		instanceName string
		wantMap      map[string]string
	}{
		{
			name: "TestIteratePrimitiveChildNoMatches",
			attribute: ClusterPropertySet{
				ID: "Test",
				NVPairs: []NVPair{
					{
						Name:  "projectId",
						Value: "test-project-id",
					},
				},
			},
			classNode:    "fake-class",
			typeNode:     "fake-type",
			idNode:       "asdf",
			instanceName: "instance-name",
			wantMap:      map[string]string{},
		},
		{
			name: "TestIteratePrimitiveChildNoMatches",
			attribute: ClusterPropertySet{
				ID: "Test",
				NVPairs: []NVPair{
					{
						Name:  "project",
						Value: "test-project-id",
					},
				},
			},
			classNode:    "fake-class",
			typeNode:     "fake-type",
			idNode:       "asdf",
			instanceName: "instance-name",
			wantMap: map[string]string{
				"projectId": "test-project-id",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			gotMap := map[string]string{}
			iteratePrimitiveChild(map[string]string{}, test.attribute, test.classNode, test.typeNode, test.idNode, gotMap, test.instanceName)

			if diff := cmp.Diff(test.wantMap, gotMap); diff != "" {
				t.Errorf("iteratePrimitiveChild() returned unexpected return map diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSetPacemakerPrimitives(t *testing.T) {
	tests := []struct {
		name       string
		c          *cnfpb.Configuration
		instances  []string
		resources  Resources
		want       map[string]string
		wantLabels map[string]string
	}{
		{
			name:      "TestSetPacemakerPrimitivesImproperTypes",
			c:         defaultConfiguration,
			instances: []string{"fake-id"},
			resources: Resources{
				Primitives: []PrimitiveClass{
					{
						ClassType: "fake-type",
						InstanceAttributes: ClusterPropertySet{
							ID: "fake-id",
							NVPairs: []NVPair{
								NVPair{
									Name:  "serviceaccount",
									Value: "external/test/account/path",
								},
							},
						},
					},
				},
			},
			want: map[string]string{
				"serviceAccountJsonFile": "",
			},
			wantLabels: map[string]string{},
		},
		{
			name:      "TestSetPacemakerPrimitivesNoMatch",
			c:         defaultConfiguration,
			instances: []string{"fake-id"},
			resources: Resources{
				Primitives: []PrimitiveClass{
					{
						ClassType: "fence_gce",
						InstanceAttributes: ClusterPropertySet{
							ID:      "fake-id",
							NVPairs: []NVPair{},
						},
					},
				},
			},
			want: map[string]string{
				"serviceAccountJsonFile": "",
			},
			wantLabels: map[string]string{},
		},
		{
			name:      "TestSetPacemakerPrimitivesBasicMatch1",
			c:         defaultConfiguration,
			instances: []string{"instance-name"},
			resources: Resources{
				Primitives: []PrimitiveClass{
					{
						ClassType: "fake-type",
						InstanceAttributes: ClusterPropertySet{
							ID: "test-instance-name-instance_attributes",
							NVPairs: []NVPair{
								NVPair{
									Name:  "serviceaccount",
									Value: "external/test/account/path",
								},
							},
						},
					},
				},
			},
			want: map[string]string{
				"serviceAccountJsonFile": "external/test/account/path",
			},
			wantLabels: map[string]string{},
		},
		{
			name:      "TestSetPacemakerPrimitivesBasicMatch2",
			c:         defaultConfiguration,
			instances: []string{"instance-name", "fake-id"},
			resources: Resources{
				Primitives: []PrimitiveClass{
					{
						ClassType: "fake-type",
						InstanceAttributes: ClusterPropertySet{
							ID:      "test-instance-name-instance_attributes",
							NVPairs: []NVPair{},
						},
					},
					{
						ClassType: "fence_gce",
						InstanceAttributes: ClusterPropertySet{
							ID: "fake-id",
							NVPairs: []NVPair{
								NVPair{
									Name:  "serviceaccount",
									Value: "external/test/account/path2",
								},
							},
						},
					},
				},
			},
			want: map[string]string{
				"serviceAccountJsonFile": "external/test/account/path2",
			},
			wantLabels: map[string]string{},
		},
		{
			name:      "pcmkDelayMaxSingleValue",
			c:         defaultConfiguration,
			instances: []string{"instance-name-1", "instance-name-2", "instance-name-3", "instance-name-4"},
			resources: Resources{
				Primitives: []PrimitiveClass{
					{
						ClassType: "stonith",
						ID:        "STONITH-instance-name-1",
						InstanceAttributes: ClusterPropertySet{
							ID:      "STONITH-instance-name-1-instance_attributes",
							NVPairs: []NVPair{},
						},
					},
					{
						ClassType: "stonith",
						ID:        "invalid",
						InstanceAttributes: ClusterPropertySet{
							ID: "STONITH-instance-name-2-instance_attributes",
							NVPairs: []NVPair{
								{ID: "STONITH-instance-name-2-instance_attributes-pcmk_delay_max", Name: "pcmk_delay_max", Value: "60"},
							},
						},
					},
					{
						ClassType: "stonith",
						ID:        "STONITH-instance-name-3",
						InstanceAttributes: ClusterPropertySet{
							ID: "STONITH-instance-name-3-instance_attributes",
							NVPairs: []NVPair{
								{ID: "STONITH-invalid-instance_attributes-pcmk_delay_max", Name: "pcmk_delay_max", Value: "90"},
							},
						},
					},
					{
						ClassType: "stonith",
						ID:        "STONITH-instance-name-4",
						InstanceAttributes: ClusterPropertySet{
							ID: "STONITH-instance-name-4-instance_attributes",
							NVPairs: []NVPair{
								{ID: "STONITH-instance-name-4-instance_attributes-pcmk_delay_max", Name: "pcmk_delay_max", Value: "30"},
							},
						},
					},
				},
			},
			want: map[string]string{
				"serviceAccountJsonFile": "",
			},
			wantLabels: map[string]string{
				"pcmk_delay_max": "instance-name-4=30",
			},
		},
		{
			name:      "pcmkDelayMaxMultipleValues",
			c:         defaultConfiguration,
			instances: []string{"instance-name-1", "instance-name-2"},
			resources: Resources{
				Primitives: []PrimitiveClass{
					{
						ClassType: "stonith",
						ID:        "STONITH-instance-name-1",
						InstanceAttributes: ClusterPropertySet{
							ID: "STONITH-instance-name-1-instance_attributes",
							NVPairs: []NVPair{
								{ID: "STONITH-instance-name-1-instance_attributes-pcmk_delay_max", Name: "pcmk_delay_max", Value: "60"},
							},
						},
					},
					{
						ClassType: "stonith",
						ID:        "STONITH-instance-name-2",
						InstanceAttributes: ClusterPropertySet{
							ID: "STONITH-instance-name-2-instance_attributes",
							NVPairs: []NVPair{
								{ID: "STONITH-instance-name-2-instance_attributes-pcmk_delay_max", Name: "pcmk_delay_max", Value: "30"},
							},
						},
					},
				},
			},
			want: map[string]string{
				"serviceAccountJsonFile": "",
			},
			wantLabels: map[string]string{
				"pcmk_delay_max": "instance-name-1=60,instance-name-2=30",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			gotLabels := map[string]string{}
			ctx := context.Background()
			got := setPacemakerPrimitives(ctx, gotLabels, test.resources, test.instances, test.c)

			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("setPacemakerPrimitives() returned unexpected return map diff (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(test.wantLabels, gotLabels); diff != "" {
				t.Errorf("setPacemakerPrimitives() returned unexpected labels diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestGetDefaultBearerToken(t *testing.T) {
	tests := []struct {
		name        string
		ctx         context.Context
		file        string
		tokenGetter DefaultTokenGetter
		want        string
		wantErr     error
	}{
		{
			name: "GetDefaultBearerTokenTest",
			ctx:  context.Background(),
			file: defaultCredentials,
			tokenGetter: func(context.Context, ...string) (oauth2.TokenSource, error) {
				ts := fakeToken{
					T: &oauth2.Token{
						AccessToken: defaultCredentials,
					},
				}
				return ts, nil
			},
			want:    defaultCredentials,
			wantErr: nil,
		},
		{
			name: "GetDefaultBearerTokenTestBadTokenFile",
			ctx:  context.Background(),
			file: "{}",
			tokenGetter: func(context.Context, ...string) (oauth2.TokenSource, error) {
				return fakeToken{T: nil}, errors.New("Could not build token")
			},
			want:    "",
			wantErr: cmpopts.AnyError,
		},
		{
			name: "GetDefaultBearerTokenTestBadTokenGenerator",
			ctx:  context.Background(),
			file: "",
			tokenGetter: func(context.Context, ...string) (oauth2.TokenSource, error) {
				return fakeErrorToken{}, nil
			},
			want:    "",
			wantErr: cmpopts.AnyError,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {

			got, err := getDefaultBearerToken(test.ctx, test.tokenGetter)

			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("getDefaultBearerToken() returned unexpected diff (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(test.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("getDefaultBearerToken() returned unexpected error diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestGetJSONBearerToken(t *testing.T) {
	tests := []struct {
		name       string
		ctx        context.Context
		file       string
		fileReader ConfigFileReader
		credGetter JSONCredentialsGetter
		want       string
		wantErr    error
	}{
		{
			name:       "GetJSONBearerTokenTestFileReaderError",
			ctx:        context.Background(),
			file:       "",
			fileReader: func(string) (io.ReadCloser, error) { return nil, errors.New("Failed to read file") },
			credGetter: func(context.Context, []byte, ...string) (*google.Credentials, error) { return nil, nil },
			want:       "",
			wantErr:    cmpopts.AnyError,
		},
		{
			name: "GetJSONBearerTokenTestFileReaderError2",
			ctx:  context.Background(),
			file: "",
			fileReader: func(string) (io.ReadCloser, error) {
				return mockReadCloser{}, nil
			},
			credGetter: func(context.Context, []byte, ...string) (*google.Credentials, error) { return nil, nil },
			want:       "",
			wantErr:    cmpopts.AnyError,
		},
		{
			name:       "GetJSONBearerTokenTestFileReaderError3",
			ctx:        context.Background(),
			file:       "",
			fileReader: defaultFileReader,
			credGetter: func(context.Context, []byte, ...string) (*google.Credentials, error) {
				return nil, errors.New("Could not build credentials")
			},
			want:    "",
			wantErr: cmpopts.AnyError,
		},
		{
			name:       "GetJSONBearerTokenTestFileReaderError4",
			ctx:        context.Background(),
			file:       "",
			fileReader: defaultFileReader,
			credGetter: func(context.Context, []byte, ...string) (*google.Credentials, error) {
				return &google.Credentials{
					TokenSource: fakeErrorToken{},
					JSON:        []byte{},
				}, nil
			},
			want:    "",
			wantErr: cmpopts.AnyError,
		},
		{
			name:       "GetJSONBearerTokenTestFileReaderError5",
			ctx:        context.Background(),
			file:       "",
			fileReader: defaultFileReader,
			credGetter: func(context.Context, []byte, ...string) (*google.Credentials, error) {
				return &google.Credentials{
					TokenSource: fakeErrorToken{},
					JSON:        nil,
				}, nil
			},
			want:    "",
			wantErr: cmpopts.AnyError,
		},
		{
			name:       "GetJSONBearerTokenTestAccessTokens",
			ctx:        context.Background(),
			file:       "",
			fileReader: defaultFileReader,
			credGetter: defaultCredGetter,
			want:       defaultCredentials,
			wantErr:    nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := getJSONBearerToken(test.ctx, "", test.fileReader, test.credGetter)

			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("getJSONBearerToken() returned unexpected diff (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(test.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("getJSONBearerToken() returned unexpected error diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestGetBearerToken(t *testing.T) {
	tests := []struct {
		name                   string
		serviceAccountJSONFile string
		fileReader             ConfigFileReader
		tokenGetter            DefaultTokenGetter
		credGetter             JSONCredentialsGetter
		want                   string
		wantErr                error
	}{
		{
			name:                   "DefaultTokenTest",
			serviceAccountJSONFile: "",
			fileReader:             func(string) (io.ReadCloser, error) { return nil, nil },
			tokenGetter:            defaultToxenGetter,
			want:                   defaultCredentials,
			wantErr:                nil,
		},
		{
			name:                   "DefaultTokenTest",
			serviceAccountJSONFile: "/etc/jsoncreds.json",
			fileReader:             defaultFileReader,
			tokenGetter: func(context.Context, ...string) (oauth2.TokenSource, error) {
				return fakeToken{T: &oauth2.Token{AccessToken: "fake token"}}, nil
			},
			credGetter: defaultCredGetter,
			want:       defaultCredentials,
			wantErr:    nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := getBearerToken(context.Background(), test.serviceAccountJSONFile, test.fileReader, test.credGetter, test.tokenGetter)

			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("getBearerToken() returned unexpected diff (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(test.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("getBearerToken() returned unexpected error diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCollectPacemakerMetrics(t *testing.T) {
	collectionDefinition := &cdpb.CollectionDefinition{}
	err := protojson.Unmarshal(configuration.DefaultCollectionDefinition, collectionDefinition)
	if err != nil {
		t.Fatalf("Failed to load collection definition. %v", err)
	}

	tests := []struct {
		name                string
		osVendorID          string
		exec                commandlineexecutor.Execute
		exists              commandlineexecutor.Exists
		config              *cnfpb.Configuration
		workloadConfig      *wvpb.WorkloadValidation
		fileReader          ConfigFileReader
		credGetter          JSONCredentialsGetter
		tokenGetter         DefaultTokenGetter
		httpClient          *http.Client
		wantPacemakerExists float64
		wantPacemakerLabels func(*timestamppb.Timestamp, float64, string, string) map[string]string
		locationPref        string
	}{
		{
			name:       "NilCloudProperties",
			osVendorID: "rhel",
			exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{
					StdOut: pacemakerCloneXML,
					StdErr: "",
				}
			},
			exists:              defaultExists,
			config:              defaultPacemakerConfigNoCloudProperties,
			workloadConfig:      collectionDefinition.GetWorkloadValidation(),
			wantPacemakerExists: float64(0.0),
			wantPacemakerLabels: wantNoPropertiesPacemakerMetrics,
			locationPref:        "false",
		},
		{
			name:       "XMLNotFound",
			osVendorID: "rhel",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if params.Executable == "rpm" {
					return commandlineexecutor.Result{}
				}
				return commandlineexecutor.Result{
					Error:    errors.New("command not found"),
					ExitCode: 1,
				}
			},
			exists:              func(string) bool { return false },
			config:              defaultConfiguration,
			workloadConfig:      collectionDefinition.GetWorkloadValidation(),
			wantPacemakerExists: float64(0.0),
			wantPacemakerLabels: wantErrorPacemakerMetrics,
		},
		{
			name:       "UnparseableXML",
			osVendorID: "rhel",
			exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{
					StdOut: "Not XML content",
					StdErr: "",
				}
			},
			exists:              defaultExists,
			config:              defaultConfiguration,
			workloadConfig:      collectionDefinition.GetWorkloadValidation(),
			wantPacemakerExists: float64(0.0),
			wantPacemakerLabels: wantErrorPacemakerMetrics,
		},
		{
			name:       "ServiceAccountReadError",
			osVendorID: "sles",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if params.Executable == "rpm" {
					return commandlineexecutor.Result{ExitCode: 1}
				}
				return commandlineexecutor.Result{
					StdOut: pacemakerServiceAccountXML,
					StdErr: "",
				}
			},
			exists:              defaultExists,
			config:              defaultConfiguration,
			workloadConfig:      collectionDefinition.GetWorkloadValidation(),
			fileReader:          fileReaderError,
			wantPacemakerExists: float64(0.0),
			wantPacemakerLabels: wantServiceAccountErrorPacemakerMetrics,
		},
		{
			name:       "ServiceAccountReadWithNoAccess",
			osVendorID: "rhel",
			exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{
					StdOut: pacemakerServiceAccountXML,
					StdErr: "",
				}
			},
			exists:              defaultExists,
			config:              defaultConfiguration,
			workloadConfig:      collectionDefinition.GetWorkloadValidation(),
			fileReader:          defaultFileReader,
			credGetter:          defaultCredGetter,
			wantPacemakerExists: float64(1.0),
			wantPacemakerLabels: wantDefaultPacemakerMetrics,
			locationPref:        "false",
		},
		{
			name:       "ServiceAccountReadWithAccess",
			osVendorID: "rhel",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{
					StdOut: pacemakerServiceAccountXML,
					StdErr: "",
				}
			},
			httpClient: &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Header.Get("Authorization") != "Bearer "+defaultCredentials {
						return &http.Response{
							StatusCode: http.StatusUnauthorized,
							Body:       io.NopCloser(strings.NewReader(jsonResponseError)),
							Header:     make(http.Header),
						}, nil
					}
					if req.Method == http.MethodGet && req.URL.String() == "https://compute.googleapis.com/compute/v1/projects/core-connect-dev?fields=id" {
						return &http.Response{
							StatusCode: http.StatusOK,
							Body:       io.NopCloser(strings.NewReader(jsonHealthyResponse)),
							Header:     make(http.Header),
						}, nil
					}
					if req.Method == http.MethodPost && req.URL.String() == "https://logging.googleapis.com/v2/entries:write" {
						bodyBytes, err := io.ReadAll(req.Body)
						if err != nil {
							return nil, err
						}
						var payload loggingWriteRequest
						if err := json.Unmarshal(bodyBytes, &payload); err == nil &&
							payload.DryRun &&
							len(payload.Entries) == 1 &&
							payload.Entries[0].LogName == "projects/core-connect-dev/logs/test-log" {
							return &http.Response{
								StatusCode: http.StatusOK,
								Body:       io.NopCloser(strings.NewReader(jsonHealthyResponse)),
								Header:     make(http.Header),
							}, nil
						}
					}
					return &http.Response{
						StatusCode: http.StatusForbidden,
						Body:       io.NopCloser(strings.NewReader(jsonResponseError)),
						Header:     make(http.Header),
					}, nil
				}),
			},
			exists:              defaultExists,
			config:              defaultConfiguration,
			workloadConfig:      collectionDefinition.GetWorkloadValidation(),
			fileReader:          defaultFileReader,
			credGetter:          defaultCredGetter,
			wantPacemakerExists: float64(1.0),
			wantPacemakerLabels: wantSuccessfulAccessPacemakerMetrics,
			locationPref:        "false",
		},
		{
			name:       "CustomWorkloadConfig",
			osVendorID: "sles",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if params.Executable == "cibadmin" {
					return commandlineexecutor.Result{
						StdOut: pacemakerServiceAccountXML,
						StdErr: "",
					}
				}
				if params.Executable == "rpm" {
					return commandlineexecutor.Result{}
				}
				return commandlineexecutor.Result{
					StdOut: "foobar",
					StdErr: "",
				}
			},
			exists: defaultExists,
			config: defaultConfiguration,
			workloadConfig: &wvpb.WorkloadValidation{
				ValidationPacemaker: &wvpb.ValidationPacemaker{
					ConfigMetrics: &wvpb.PacemakerConfigMetrics{
						RscLocationMetrics: []*wvpb.PacemakerRSCLocationMetric{
							{
								MetricInfo: &cmpb.MetricInfo{
									Type:  "workload.googleapis.com/sap/validation/pacemaker",
									Label: "location_preference_set",
								},
								Value: wvpb.RSCLocationVariable_LOCATION_PREFERENCE_SET,
							},
						},
					},
					OsCommandMetrics: []*cmpb.OSCommandMetric{
						{
							MetricInfo: &cmpb.MetricInfo{
								Type:  "workload.googleapis.com/sap/validation/corosync",
								Label: "foo",
							},
							OsVendor: cmpb.OSVendor_SLES,
							EvalRuleTypes: &cmpb.OSCommandMetric_AndEvalRules{
								AndEvalRules: &cmpb.EvalMetricRule{
									EvalRules: []*cmpb.EvalRule{
										&cmpb.EvalRule{
											OutputSource:  cmpb.OutputSource_STDOUT,
											EvalRuleTypes: &cmpb.EvalRule_OutputEquals{OutputEquals: "foobar"},
										},
									},
									IfTrue: &cmpb.EvalResult{
										EvalResultTypes: &cmpb.EvalResult_ValueFromLiteral{ValueFromLiteral: "true"},
									},
									IfFalse: &cmpb.EvalResult{
										EvalResultTypes: &cmpb.EvalResult_ValueFromLiteral{ValueFromLiteral: "false"},
									},
								},
							},
						},
						{
							OsVendor: cmpb.OSVendor_OS_VENDOR_UNSPECIFIED,
						},
					},
				},
			},
			fileReader:          defaultFileReader,
			credGetter:          defaultCredGetter,
			wantPacemakerExists: float64(1.0),
			wantPacemakerLabels: wantCustomWorkloadConfigMetrics,
			locationPref:        "false",
		},
		{
			name:       "LocationPrefAndMaintenanceMode",
			osVendorID: "sles",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if params.Executable == "rpm" {
					return commandlineexecutor.Result{}
				}
				return commandlineexecutor.Result{
					StdOut: pacemakerClipReferXML,
					StdErr: "",
				}
			},
			exists:              defaultExists,
			config:              defaultConfiguration,
			workloadConfig:      collectionDefinition.GetWorkloadValidation(),
			fileReader:          defaultFileReader,
			tokenGetter:         defaultToxenGetter,
			wantPacemakerExists: float64(1.0),
			wantPacemakerLabels: wantCLIPreferPacemakerMetrics,
			locationPref:        "true",
		},
		{
			name:       "LocationPrefBan",
			osVendorID: "sles",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if params.Executable == "rpm" {
					return commandlineexecutor.Result{}
				}
				return commandlineexecutor.Result{
					StdOut: strings.ReplaceAll(pacemakerClipReferXML, "cli-prefer-", "cli-ban-"),
				}
			},
			exists:              defaultExists,
			config:              defaultConfiguration,
			workloadConfig:      collectionDefinition.GetWorkloadValidation(),
			fileReader:          defaultFileReader,
			tokenGetter:         defaultToxenGetter,
			wantPacemakerExists: 1.0,
			wantPacemakerLabels: wantCLIPreferPacemakerMetrics,
			locationPref:        "true",
		},
		{
			name:       "CloneMetrics",
			osVendorID: "rhel",
			exec: func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{
					StdOut: pacemakerCloneXML,
					StdErr: "",
				}
			},
			exists: defaultExists,
			config: &cnfpb.Configuration{
				CloudProperties: &iipb.CloudProperties{
					InstanceName: "rhel-ha1",
					InstanceId:   "test-instance-id",
					Zone:         "test-region-zone",
					ProjectId:    "test-project-id",
				},
				AgentProperties: &cnfpb.AgentProperties{Name: "sapagent", Version: "1.0"},
				CollectionConfiguration: &cnfpb.CollectionConfiguration{
					CollectWorkloadValidationMetrics: wpb.Bool(true),
				},
				SupportConfiguration: &cnfpb.SupportConfiguration{
					SendWorkloadValidationMetricsToCloudMonitoring: &wpb.BoolValue{Value: true},
				},
			},
			workloadConfig:      collectionDefinition.GetWorkloadValidation(),
			fileReader:          defaultFileReader,
			tokenGetter:         defaultToxenGetter,
			wantPacemakerExists: float64(1.0),
			wantPacemakerLabels: wantClonePacemakerMetrics,
			locationPref:        "false",
		},
	}

	now := func() int64 {
		return int64(1660930735)
	}
	nts := &timestamppb.Timestamp{
		Seconds: now(),
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			defaultIIR.Read(t.Context(), test.config, defaultMapperFunc)
			want := test.wantPacemakerLabels(nts, test.wantPacemakerExists, "test-os-version", test.locationPref)

			httpClient := test.httpClient
			if httpClient == nil {
				httpClient = newMockHTTPClient(http.StatusForbidden, jsonResponseError, nil)
			}
			exec := func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if params.Executable == "curl" {
					t.Errorf("CollectPacemakerMetrics() executed curl subprocess with args %v, want in-process HTTP client", params.Args)
				}
				return test.exec(ctx, params)
			}

			p := Parameters{
				Config:                test.config,
				Execute:               exec,
				Exists:                test.exists,
				ConfigFileReader:      test.fileReader,
				DefaultTokenGetter:    test.tokenGetter,
				JSONCredentialsGetter: test.credGetter,
				HTTPClient:            httpClient,
				WorkloadConfig:        test.workloadConfig,
				OSVendorID:            test.osVendorID,
			}
			val, got := CollectPacemakerMetrics(t.Context(), p)
			if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
				t.Errorf("CollectPacemakerMetrics() returned unexpected metric labels diff (-want +got):\n%s", diff)
			}
			if val != test.wantPacemakerExists {
				t.Errorf("CollectPacemakerMetrics() returned unexpected value: got %v, want %v", val, test.wantPacemakerExists)
			}
		})
	}
}

func TestFilterPrimitiveOpsByType(t *testing.T) {
	tests := []struct {
		name           string
		primitives     []PrimitiveClass
		primitiveTypes []string
		want           []Op
	}{
		{
			name: "TestFilterPrimitiveOpsByTypeNoMatches",
			primitives: []PrimitiveClass{
				{
					ClassType: "Test",
					Operations: []Op{
						{ID: "1", Interval: "2", Timeout: "3", Name: "4"},
					},
				},
			},
			primitiveTypes: []string{"TestMatch"},
			want:           nil,
		},
		{
			name: "TestFilterPrimitiveOpsByTypeSomeMatches",
			primitives: []PrimitiveClass{
				{
					ClassType: "TestMatch",
					Operations: []Op{
						{ID: "1", Interval: "2", Timeout: "3", Name: "4"},
						{ID: "5", Interval: "6", Timeout: "7", Name: "8"},
					},
				},
				{
					ClassType: "TestDudMatch",
					Operations: []Op{
						{ID: "A", Interval: "B", Timeout: "C", Name: "D"},
					},
				},
			},
			primitiveTypes: []string{"TestNoMatch", "TestMatch"},
			want: []Op{
				{ID: "1", Interval: "2", Timeout: "3", Name: "4"},
				{ID: "5", Interval: "6", Timeout: "7", Name: "8"},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := filterPrimitiveOpsByType(test.primitives, test.primitiveTypes)

			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("filterPrimitiveOpsByType() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSetPacemakerHanaOperations(t *testing.T) {
	tests := []struct {
		name string
		ops  []Op
		want map[string]string
	}{
		{
			name: "TestSetPacemakerHanaOperationsNoMatch",
			ops: []Op{
				{
					Name:    "dud",
					Timeout: "0",
				},
			},
			want: map[string]string{},
		},
		{
			name: "TestSetPacemakerHanaOperationsMatches",
			ops: []Op{
				{
					Name:    "dud",
					Timeout: "0",
				},
				{
					Name:    "start",
					Timeout: "1s",
				},
				{
					Name:    "stop",
					Timeout: "2s",
				},
				{
					Name:    "promote",
					Timeout: "3s",
				},
				{
					Name:    "demote",
					Timeout: "4s",
				},
				{
					Name:     "monitor",
					Role:     "Master",
					Interval: "5s",
					Timeout:  "6s",
				},
				{
					Name:     "monitor",
					Role:     "Slave",
					Interval: "7s",
					Timeout:  "8s",
				},
			},
			want: map[string]string{
				"saphana_start_timeout":              "1",
				"saphana_stop_timeout":               "2",
				"saphana_promote_timeout":            "3",
				"saphana_demote_timeout":             "4",
				"saphana_primary_monitor_interval":   "5",
				"saphana_primary_monitor_timeout":    "6",
				"saphana_secondary_monitor_interval": "7",
				"saphana_secondary_monitor_timeout":  "8",
			},
		},
		{
			name: "TestSetPacemakerHanaOperationsMatchesPromotedUnpromoted",
			ops: []Op{
				{
					Name:    "dud",
					Timeout: "0",
				},
				{
					Name:    "start",
					Timeout: "1",
				},
				{
					Name:    "stop",
					Timeout: "2",
				},
				{
					Name:    "promote",
					Timeout: "3",
				},
				{
					Name:    "demote",
					Timeout: "4",
				},
				{
					Name:     "monitor",
					Role:     "Promoted",
					Interval: "5",
					Timeout:  "6",
				},
				{
					Name:     "monitor",
					Role:     "Unpromoted",
					Interval: "7",
					Timeout:  "8",
				},
			},
			want: map[string]string{
				"saphana_start_timeout":              "1",
				"saphana_stop_timeout":               "2",
				"saphana_promote_timeout":            "3",
				"saphana_demote_timeout":             "4",
				"saphana_primary_monitor_interval":   "5",
				"saphana_primary_monitor_timeout":    "6",
				"saphana_secondary_monitor_interval": "7",
				"saphana_secondary_monitor_timeout":  "8",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := map[string]string{}

			setPacemakerHanaOperations(got, test.ops)

			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("setPacemakerHanaOperations() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestPacemakerHanaTopology(t *testing.T) {
	tests := []struct {
		name string
		ops  []Op
		want map[string]string
	}{
		{
			name: "monitorPrimitiveNotFound",
			ops: []Op{
				{
					Name:    "invalid",
					Timeout: "0",
				},
			},
			want: map[string]string{},
		},
		{
			name: "monitorPrimitiveFound",
			ops: []Op{
				{
					Name:    "start",
					Timeout: "1s",
				},
				{
					Name:    "stop",
					Timeout: "2s",
				},
				{
					Name:     "monitor",
					Timeout:  "600s",
					Interval: "30s",
				},
			},
			want: map[string]string{
				"saphanatopology_monitor_timeout":  "600",
				"saphanatopology_monitor_interval": "30",
				"saphanatopology_start_timeout":    "1",
				"saphanatopology_stop_timeout":     "2",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := map[string]string{}

			pacemakerHanaTopology(got, test.ops)

			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("pacemakerHanaTopology() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCollectASCSInstance(t *testing.T) {
	defaultCSResources := Resources{
		Groups: []Group{
			{
				ID: "grp_RX1_ASCS00",
				Primitives: []PrimitiveClass{
					{
						ID:        "rsc_sap_RX1_ASCS00",
						ClassType: "SAPInstance",
						InstanceAttributes: ClusterPropertySet{
							NVPairs: []NVPair{
								{Name: "START_PROFILE", Value: "/sapmnt/RX1/profile/RX1_ASCS00_rx1ascs"},
							},
						},
					},
				},
			},
			{
				ID: "nw8_ERS10_group",
				Primitives: []PrimitiveClass{
					{
						ID:        "custom_ers_primitive",
						ClassType: "SAPInstance",
						InstanceAttributes: ClusterPropertySet{
							NVPairs: []NVPair{
								{Name: "START_PROFILE", Value: "/sapmnt/RX1/profile/RX1_ERS10_rx1ers"},
							},
						},
					},
				},
			},
			{
				ID: "sap_app_servers",
				Primitives: []PrimitiveClass{
					{
						ID:        "rsc_sap_RX1_D00",
						ClassType: "SAPInstance",
						InstanceAttributes: ClusterPropertySet{
							NVPairs: []NVPair{
								{Name: "START_PROFILE", Value: "/sapmnt/RX1/profile/RX1_D00_rx1app"},
							},
						},
					},
				},
			},
		},
	}
	defaultCRMMon := mustParseCRMMon(t, defaultCRMMonXML)

	tests := []struct {
		name          string
		resources     Resources
		crmMon        *CRMMon
		localNodeName string
		instanceName  string
		want          map[string]string
	}{
		{
			name:          "NoCRMMonData",
			resources:     defaultCSResources,
			localNodeName: "sap-posascs11",
			instanceName:  "vm-sap-posascs11",
			crmMon:        nil,
			want: map[string]string{
				"ascs_instance": "",
				"ers_instance":  "",
			},
		},
		{
			name:          "NoSAPInstancePrimitives",
			resources:     Resources{},
			crmMon:        defaultCRMMon,
			localNodeName: "sap-posascs11",
			instanceName:  "vm-sap-posascs11",
			want: map[string]string{
				"ascs_instance": "",
				"ers_instance":  "",
			},
		},
		{
			name:      "StoppedResources",
			resources: defaultCSResources,
			crmMon: &CRMMon{
				Resources: CRMResources{
					Group: []CRMResource{
						{
							ID:    "grp_RX1_ASCS00",
							Agent: "ocf::heartbeat:SAPInstance",
							Role:  "Stopped",
							Node:  CRMResourceNode{Name: "sap-posascs11"},
						},
						{
							ID:    "nw8_ERS10_group",
							Agent: "ocf::heartbeat:SAPInstance",
							Role:  "Stopped",
							Node:  CRMResourceNode{Name: "sap-posers12"},
						},
					},
				},
			},
			want: map[string]string{
				"ascs_instance": "",
				"ers_instance":  "",
			},
		},
		{
			name:          "ASCSInstanceNameSubstitution",
			resources:     defaultCSResources,
			crmMon:        defaultCRMMon,
			localNodeName: "sap-posascs11",
			instanceName:  "vm-sap-posascs11",
			want: map[string]string{
				"ascs_instance": "vm-sap-posascs11",
				"ers_instance":  "sap-posers12",
			},
		},
		{
			name:          "ERSInstanceNameSubstitution",
			resources:     defaultCSResources,
			crmMon:        defaultCRMMon,
			localNodeName: "sap-posers12",
			instanceName:  "vm-sap-posers12",
			want: map[string]string{
				"ascs_instance": "sap-posascs11",
				"ers_instance":  "vm-sap-posers12",
			},
		},
		{
			name: "JavaSCSInstanceNameFallbackAndUngroupedResources",
			resources: Resources{
				Primitives: []PrimitiveClass{
					{
						ID:        "java_scs_primitive",
						ClassType: "SAPInstance",
						InstanceAttributes: ClusterPropertySet{
							NVPairs: []NVPair{
								{Name: "InstanceName", Value: "ERS_SCS01_ax1scs"},
							},
						},
					},
					{
						ID:        "java_ers_primitive",
						ClassType: "SAPInstance",
						InstanceAttributes: ClusterPropertySet{
							NVPairs: []NVPair{
								{Name: "START_PROFILE", Value: "/sapmnt/SCS/profile/SCS_ERS10_ax1ers"},
							},
						},
					},
				},
			},
			crmMon: &CRMMon{
				Resources: CRMResources{
					General: []CRMResource{
						{
							ID:    "java_scs_primitive",
							Agent: "ocf::heartbeat:SAPInstance",
							Role:  "Started",
							Node:  CRMResourceNode{Name: "sap-javascs01"},
						},
						{
							ID:    "java_ers_primitive",
							Agent: "ocf::heartbeat:SAPInstance",
							Role:  "Started",
							Node:  CRMResourceNode{Name: "sap-javaers02"},
						},
					},
				},
			},
			want: map[string]string{
				"ascs_instance": "sap-javascs01",
				"ers_instance":  "sap-javaers02",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := map[string]string{}
			collectASCSInstance(t.Context(), got, tc.resources, tc.crmMon, tc.localNodeName, tc.instanceName)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("collectASCSInstance(%v) returned unexpected diff (-want +got):\n%s", tc.resources, diff)
			}
		})
	}
}

func TestCollectEnqueueServer(t *testing.T) {
	tests := []struct {
		name string
		exec commandlineexecutor.Execute
		want string
	}{
		{
			name: "sapservicesError",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if strings.Contains(params.ArgsToSplit, "sapservices") {
					return commandlineexecutor.Result{
						Error: errors.New("Something went wrong"),
					}
				}
				return commandlineexecutor.Result{
					StdOut: "enq/replicatorhost = aliders11",
				}
			},
			want: "",
		},
		{
			name: "sapservicesParseError",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if strings.Contains(params.ArgsToSplit, "sapservices") {
					return commandlineexecutor.Result{
						StdOut: `
#systemctl --no-ask-password start SAPPOS_11 # sapstartsrv pf=/sapmnt/POS/profile/POS_ASCS11_alidascs11
systemctl --no-ask-password start SAPPOS_11 # sapstartsrv pf=/invalid/POS/profile/POS_ASCS11_alidascs11
#systemctl --no-ask-password start SAPPOS_12 # sapstartsrv pf=/usr/sap/POS/SYS/profile/POS_ERS12_aliders11
systemctl --no-ask-password start SAPPOS_12 # sapstartsrv pf=/usr/sap/INVALID/SYS/profile/POS_ERS12_aliders11
`,
					}
				}
				return commandlineexecutor.Result{
					StdOut: "enq/replicatorhost = aliders11",
				}
			},
			want: "",
		},
		{
			name: "replicatorError",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if strings.Contains(params.ArgsToSplit, "enq/replicator") {
					return commandlineexecutor.Result{
						Error:    errors.New("Something went wrong"),
						ExitCode: 2,
					}
				}
				return commandlineexecutor.Result{
					StdOut: "systemctl --no-ask-password start SAPPOS_11 # sapstartsrv pf=/sapmnt/POS/profile/POS_ASCS11_alidascs11",
				}
			},
			want: "",
		},
		{
			name: "ENSA1",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if strings.Contains(params.ArgsToSplit, "enq/replicator") {
					return commandlineexecutor.Result{
						ExitCode: 1,
					}
				}
				return commandlineexecutor.Result{
					StdOut: "systemctl --no-ask-password start SAPPOS_11 # sapstartsrv pf=/usr/sap/POS/profile/POS_ASCS11_alidascs1",
				}
			},
			want: "ENSA1",
		},
		{
			name: "ENSA2",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if strings.Contains(params.ArgsToSplit, "enq/replicator") {
					return commandlineexecutor.Result{
						StdOut:   "enq/replicatorhost = aliders11",
						ExitCode: 0,
					}
				}
				return commandlineexecutor.Result{
					StdOut: "systemctl --no-ask-password start SAPPOS_11 # sapstartsrv pf=/sapmnt/POS/profile/POS_ASCS11_alidascs1",
				}
			},
			want: "ENSA2",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := map[string]string{}
			collectEnqueueServer(context.Background(), got, test.exec)
			if got["enqueue_server"] != test.want {
				t.Errorf("collectEnqueueServer() got %v, want %v", got["enqueue_server"], test.want)
			}
		})
	}
}

func TestSetASCSConfigMetrics(t *testing.T) {
	validInstanceAttributes := ClusterPropertySet{
		NVPairs: []NVPair{
			{Name: "START_PROFILE", Value: "/sapmnt/NW1/profile/NW1_ASCS12_alidascs11"},
			{Name: "AUTOMATIC_RECOVER", Value: "false"},
		},
	}
	validMetaAttributes := ClusterPropertySet{
		NVPairs: []NVPair{
			{Name: "failure-timeout", Value: "60"},
			{Name: "migration-threshold", Value: "3"},
			{Name: "resource-stickiness", Value: "5000"},
		},
	}
	validOperations := []Op{
		{Name: "monitor", Interval: "20", Timeout: "60"},
	}
	validExec := func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
		return commandlineexecutor.Result{
			StdOut:   "_ENQ = enq.sap$(SAPSYSTEMNAME)_$(INSTANCE_NAME)",
			ExitCode: 0,
		}
	}
	wantEmpty := map[string]string{
		"ascs_automatic_recover":   "",
		"ascs_failure_timeout":     "",
		"ascs_migration_threshold": "",
		"ascs_resource_stickiness": "",
		"ascs_monitor_interval":    "",
		"ascs_monitor_timeout":     "",
		"ensa2_capable":            "",
	}

	tests := []struct {
		name   string
		groups []Group
		exec   commandlineexecutor.Execute
		want   map[string]string
	}{
		{
			name:   "NoGroups",
			groups: []Group{},
			exec:   validExec,
			want:   wantEmpty,
		},
		{
			name: "NoASCSGroup",
			groups: []Group{
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPInstance",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									{Name: "START_PROFILE", Value: "/sapmnt/NW1/profile/NW1_ERS10_aliders11"},
									{Name: "AUTOMATIC_RECOVER", Value: "false"},
								},
							},
							MetaAttributes: validMetaAttributes,
							Operations:     validOperations,
						},
					},
				},
			},
			exec: validExec,
			want: wantEmpty,
		},
		{
			name: "NoSAPInstanceType",
			groups: []Group{
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType:          "NotSAPInstance",
							InstanceAttributes: validInstanceAttributes,
							MetaAttributes:     validMetaAttributes,
							Operations:         validOperations,
						},
					},
				},
			},
			exec: validExec,
			want: wantEmpty,
		},
		{
			name: "KeyMismatch",
			groups: []Group{
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPInstance",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									{Name: "START_PROFILE", Value: "/sapmnt/NW1/profile/NW1_ASCS12_alidascs11"},
									{Name: "not-AUTOMATIC_RECOVER", Value: "false"},
								},
							},
							MetaAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									{Name: "not-failure-timeout", Value: "60"},
									{Name: "not-migration-threshold", Value: "3"},
									{Name: "not-resource-stickiness", Value: "5000"},
								},
							},
							Operations: []Op{
								{Name: "not-monitor", Interval: "20", Timeout: "60"},
							},
						},
					},
				},
			},
			exec: validExec,
			want: map[string]string{
				"ascs_automatic_recover":   "",
				"ascs_failure_timeout":     "",
				"ascs_migration_threshold": "",
				"ascs_resource_stickiness": "",
				"ascs_monitor_interval":    "",
				"ascs_monitor_timeout":     "",
				"ensa2_capable":            "true",
			},
		},
		{
			name: "StartProfileError",
			groups: []Group{
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType:          "SAPInstance",
							InstanceAttributes: validInstanceAttributes,
							MetaAttributes:     validMetaAttributes,
							Operations:         validOperations,
						},
					},
				},
			},
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{Error: errors.New("Something went wrong")}
			},
			want: map[string]string{
				"ascs_automatic_recover":   "false",
				"ascs_failure_timeout":     "60",
				"ascs_migration_threshold": "3",
				"ascs_resource_stickiness": "5000",
				"ascs_monitor_interval":    "20",
				"ascs_monitor_timeout":     "60",
				"ensa2_capable":            "false",
			},
		},
		{
			name: "NotENSA2Capable",
			groups: []Group{
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType:          "SAPInstance",
							InstanceAttributes: validInstanceAttributes,
							MetaAttributes:     validMetaAttributes,
							Operations:         validOperations,
						},
					},
				},
			},
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{Error: errors.New("Pattern not found"), ExitCode: 1, ExitStatusParsed: true}
			},
			want: map[string]string{
				"ascs_automatic_recover":   "false",
				"ascs_failure_timeout":     "60",
				"ascs_migration_threshold": "3",
				"ascs_resource_stickiness": "5000",
				"ascs_monitor_interval":    "20",
				"ascs_monitor_timeout":     "60",
				"ensa2_capable":            "false",
			},
		},
		{
			name: "Success",
			groups: []Group{
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType:          "SAPInstance",
							InstanceAttributes: validInstanceAttributes,
							MetaAttributes:     validMetaAttributes,
							Operations:         validOperations,
						},
					},
				},
			},
			exec: validExec,
			want: map[string]string{
				"ascs_automatic_recover":   "false",
				"ascs_failure_timeout":     "60",
				"ascs_migration_threshold": "3",
				"ascs_resource_stickiness": "5000",
				"ascs_monitor_interval":    "20",
				"ascs_monitor_timeout":     "60",
				"ensa2_capable":            "true",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := map[string]string{}
			setASCSConfigMetrics(context.Background(), got, test.groups, test.exec)
			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("setASCSConfigMetrics() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSetERSConfigMetrics(t *testing.T) {
	validInstanceAttributes := ClusterPropertySet{
		NVPairs: []NVPair{
			{Name: "START_PROFILE", Value: "/sapmnt/NW1/profile/NW1_ERS10_aliders11"},
			{Name: "AUTOMATIC_RECOVER", Value: "false"},
			{Name: "IS_ERS", Value: "true"},
		},
	}
	validOperations := []Op{
		{Name: "monitor", Interval: "20", Timeout: "60"},
	}
	wantEmpty := map[string]string{
		"ers_automatic_recover": "",
		"is_ers":                "",
		"ers_monitor_interval":  "",
		"ers_monitor_timeout":   "",
	}

	tests := []struct {
		name   string
		groups []Group
		want   map[string]string
	}{
		{
			name:   "NoGroups",
			groups: []Group{},
			want:   wantEmpty,
		},
		{
			name: "NoERSGroup",
			groups: []Group{
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPInstance",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									{Name: "START_PROFILE", Value: "/sapmnt/NW1/profile/NW1_ASCS12_alidascs11"},
									{Name: "AUTOMATIC_RECOVER", Value: "false"},
								},
							},
							Operations: validOperations,
						},
					},
				},
			},
			want: wantEmpty,
		},
		{
			name: "NoSAPInstanceType",
			groups: []Group{
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType:          "NotSAPInstance",
							InstanceAttributes: validInstanceAttributes,
							Operations:         validOperations,
						},
					},
				},
			},
			want: wantEmpty,
		},
		{
			name: "KeyMismatch",
			groups: []Group{
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPInstance",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									{Name: "START_PROFILE", Value: "/sapmnt/NW1/profile/NW1_ERS10_aliders11"},
									{Name: "not-AUTOMATIC_RECOVER", Value: "false"},
									{Name: "not-IS_ERS", Value: "true"},
								},
							},
							Operations: []Op{
								{Name: "not-monitor", Interval: "20", Timeout: "60"},
							},
						},
					},
				},
			},
			want: wantEmpty,
		},
		{
			name: "Success",
			groups: []Group{
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType:          "SAPInstance",
							InstanceAttributes: validInstanceAttributes,
							Operations:         validOperations,
						},
					},
				},
			},
			want: map[string]string{
				"ers_automatic_recover": "false",
				"is_ers":                "true",
				"ers_monitor_interval":  "20",
				"ers_monitor_timeout":   "60",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := map[string]string{}
			setERSConfigMetrics(context.Background(), got, test.groups)
			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("setERSConfigMetrics() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCollectASCSIP(t *testing.T) {
	tests := []struct {
		name   string
		groups []Group
		want   map[string]string
	}{
		{
			name:   "NoGroups",
			groups: []Group{},
			want:   map[string]string{"ascs_ip": "", "ers_ip": ""},
		},
		{
			name: "Success",
			groups: []Group{
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPInstance",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									{Name: "START_PROFILE", Value: "/sapmnt/NW1/profile/NW1_ASCS11_testascs11"},
									{Name: "AUTOMATIC_RECOVER", Value: "false"},
								},
							},
						},
						PrimitiveClass{
							ClassType: "IPaddr2",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									{Name: "ip", Value: "12.123.123.12"},
								},
							},
						},
					},
				},
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPInstance",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									{Name: "START_PROFILE", Value: "/sapmnt/NW1/profile/NW1_ERS11_testers11"},
								},
							},
						},
						PrimitiveClass{
							ClassType: "IPaddr2",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									{Name: "ip", Value: "12.123.123.23"},
								},
							},
						},
					},
				},
			},
			want: map[string]string{"ascs_ip": "12.123.123.12", "ers_ip": "12.123.123.23"},
		},
		{
			name: "NoIPaddr2",
			groups: []Group{
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPInstance",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									{Name: "START_PROFILE", Value: "/sapmnt/NW1/profile/NW1_ASCS11_testascs11"},
									{Name: "AUTOMATIC_RECOVER", Value: "false"},
								},
							},
						},
					},
				},
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPInstance",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									{Name: "START_PROFILE", Value: "/sapmnt/NW1/profile/NW1_ERS11_testers11"},
								},
							},
						},
					},
				},
			},
			want: map[string]string{"ascs_ip": "", "ers_ip": ""},
		},
		{
			name: "MissingIPInOneGroup",
			groups: []Group{
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPInstance",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									{Name: "START_PROFILE", Value: "/sapmnt/NW1/profile/NW1_ASCS11_testascs11"},
								},
							},
						},
						PrimitiveClass{
							ClassType: "IPaddr2",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									{Name: "ip", Value: "12.123.123.12"},
								},
							},
						},
					},
				},
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPInstance",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									{Name: "START_PROFILE", Value: "/sapmnt/NW1/profile/NW1_ERS11_testers11"},
								},
							},
						},
					},
				},
			},
			want: map[string]string{"ascs_ip": "12.123.123.12", "ers_ip": ""},
		},
		{
			name: "NoSAPInstance",
			groups: []Group{
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "IPaddr2",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									{Name: "ip", Value: "12.123.123.12"},
								},
							},
						},
					},
				},
				{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "IPaddr2",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									{Name: "ip", Value: "12.123.123.23"},
								},
							},
						},
					},
				},
			},
			want: map[string]string{"ascs_ip": "", "ers_ip": ""},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := map[string]string{}
			collectASCSIP(context.Background(), got, test.groups)
			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("collectASCSIP() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCollectASCSVirtualIP(t *testing.T) {
	tests := []struct {
		name   string
		exec   commandlineexecutor.Execute
		labels map[string]string
		want   map[string]string
	}{
		{
			name: "SuccessENSA2",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				switch {
				case strings.Contains(params.ArgsToSplit, "/usr/sap/sapservices"):
					return commandlineexecutor.Result{
						StdOut: "sapstartsrv pf=/usr/sap/NW1/SYS/profile/NW1_ERS12_testers12 -D -u nw1adm\n",
					}
				case strings.Contains(params.ArgsToSplit, "^enq/serverhost"):
					return commandlineexecutor.Result{
						StdOut: "enq/serverhost=12.123.123.12\n",
					}
				case strings.Contains(params.ArgsToSplit, "^enq/replicatorhost"):
					return commandlineexecutor.Result{
						StdOut: "enq/replicatorhost=12.123.123.23\n",
					}
				}
				return commandlineexecutor.Result{}
			},
			labels: map[string]string{
				"enqueue_server": "ENSA2",
			},
			want: map[string]string{
				"ascs_virtual_ip": "12.123.123.12",
				"ers_virtual_ip":  "12.123.123.23",
				"enqueue_server":  "ENSA2",
			},
		},
		{
			name: "SuccessENSA1",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				switch {
				case strings.Contains(params.ArgsToSplit, "/usr/sap/sapservices"):
					return commandlineexecutor.Result{
						StdOut: "sapstartsrv pf=/usr/sap/NW1/SYS/profile/NW1_ASCS12_testascs12 -D -u nw1adm\n",
					}
				case strings.Contains(params.ArgsToSplit, "^enque/serverhost"):
					return commandlineexecutor.Result{
						StdOut: "enq/serverhost=12.123.123.12\n",
					}
				}
				return commandlineexecutor.Result{}
			},
			labels: map[string]string{
				"enqueue_server": "ENSA1",
			},
			want: map[string]string{
				"ascs_virtual_ip": "12.123.123.12",
				"ers_virtual_ip":  "",
				"enqueue_server":  "ENSA1",
			},
		},
		{
			name: "J2EEFallback",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				switch {
				case strings.Contains(params.ArgsToSplit, "/usr/sap/sapservices"):
					return commandlineexecutor.Result{
						StdOut: "sapstartsrv pf=/usr/sap/NW1/SYS/profile/NW1_ASCS12_testascs12 -D -u nw1adm\n",
					}
				case strings.Contains(params.ArgsToSplit, "^enque/serverhost"):
					return commandlineexecutor.Result{}
				case strings.Contains(params.ArgsToSplit, "^j2ee/scs/host"):
					return commandlineexecutor.Result{
						StdOut: "j2ee/scs/host=12.123.123.13\n",
					}
				}
				return commandlineexecutor.Result{}
			},
			labels: map[string]string{
				"enqueue_server": "ENSA1",
			},
			want: map[string]string{
				"ascs_virtual_ip": "12.123.123.13",
				"ers_virtual_ip":  "",
				"enqueue_server":  "ENSA1",
			},
		},
		{
			name: "ABAPFallback",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				switch {
				case strings.Contains(params.ArgsToSplit, "/usr/sap/sapservices"):
					return commandlineexecutor.Result{
						StdOut: "sapstartsrv pf=/usr/sap/NW1/SYS/profile/NW1_ASCS12_testascs12 -D -u nw1adm\n",
					}
				case strings.Contains(params.ArgsToSplit, "^enque/serverhost"):
					return commandlineexecutor.Result{
						StdOut: "enq/serverhost=$(SAPLOCALHOST)",
					}
				case strings.Contains(params.ArgsToSplit, "^j2ee/scs/host"):
					return commandlineexecutor.Result{
						StdOut: "j2ee/scs/host=12.123.123.13\n",
					}
				}
				return commandlineexecutor.Result{}
			},
			labels: map[string]string{
				"enqueue_server": "ENSA1",
			},
			want: map[string]string{
				"ascs_virtual_ip": "12.123.123.13",
				"ers_virtual_ip":  "",
				"enqueue_server":  "ENSA1",
			},
		},
		{
			name: "InvalidEnqueueServer",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				switch {
				case strings.Contains(params.ArgsToSplit, "/usr/sap/sapservices"):
					return commandlineexecutor.Result{
						StdOut: "sapstartsrv pf=/usr/sap/NW1/SYS/profile/NW1_ASCS12_testascs12 -D -u nw1adm\n",
					}
				case strings.Contains(params.ArgsToSplit, "/profile/DEFAULT.PFL"):
					return commandlineexecutor.Result{
						StdOut: "enq/serverhost=12.123.123.12\n",
					}
				}
				return commandlineexecutor.Result{}
			},
			labels: map[string]string{
				"enqueue_server": "INVALID",
			},
			want: map[string]string{
				"ascs_virtual_ip": "",
				"ers_virtual_ip":  "",
				"enqueue_server":  "INVALID",
			},
		},
		{
			name: "UnknownEnqueueServer",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				switch {
				case strings.Contains(params.ArgsToSplit, "/usr/sap/sapservices"):
					return commandlineexecutor.Result{
						StdOut: "sapstartsrv pf=/usr/sap/NW1/SYS/profile/NW1_ASCS12_testascs12 -D -u nw1adm\n",
					}
				case strings.Contains(params.ArgsToSplit, "/profile/DEFAULT.PFL"):
					return commandlineexecutor.Result{
						StdOut: "enq/serverhost=12.123.123.12\n",
					}
				}
				return commandlineexecutor.Result{}
			},
			labels: map[string]string{
				"enqueue_server": "",
			},
			want: map[string]string{
				"ascs_virtual_ip": "",
				"ers_virtual_ip":  "",
				"enqueue_server":  "",
			},
		},
		{
			name: "LookupIPError",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				switch {
				case strings.Contains(params.ArgsToSplit, "/usr/sap/sapservices"):
					return commandlineexecutor.Result{
						StdOut: "sapstartsrv pf=/usr/sap/NW1/SYS/profile/NW1_ASCS12_testascs12 -D -u nw1adm\n",
					}
				case strings.Contains(params.ArgsToSplit, "^enque/serverhost"):
					return commandlineexecutor.Result{
						StdOut: "enq/serverhost=sapxapp21\n",
					}
				}
				return commandlineexecutor.Result{}
			},
			labels: map[string]string{
				"enqueue_server": "ENSA1",
			},
			want: map[string]string{
				"ascs_virtual_ip": "",
				"ers_virtual_ip":  "",
				"enqueue_server":  "ENSA1",
			},
		},
		{
			name: "VirtualHostNameError",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				switch {
				case strings.Contains(params.ArgsToSplit, "/usr/sap/sapservices"):
					return commandlineexecutor.Result{
						StdOut: "sapstartsrv pf=/usr/sap/NW1/SYS/profile/NW1_ASCS12_testascs12 -D -u nw1adm\n",
					}
				case strings.Contains(params.ArgsToSplit, "/profile/DEFAULT.PFL"):
					return commandlineexecutor.Result{
						StdOut: "enq/serverhost=12.123.123.12\n",
						Error:  errors.New("Something went wrong"),
					}
				}
				return commandlineexecutor.Result{}
			},
			labels: map[string]string{
				"enqueue_server": "ENSA2",
			},
			want: map[string]string{
				"ascs_virtual_ip": "",
				"ers_virtual_ip":  "",
				"enqueue_server":  "ENSA2",
			},
		},
		{
			name: "VirtualHostNameEmpty",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				switch {
				case strings.Contains(params.ArgsToSplit, "/usr/sap/sapservices"):
					return commandlineexecutor.Result{
						StdOut: "sapstartsrv pf=/usr/sap/NW1/SYS/profile/NW1_ASCS12_testascs12 -D -u nw1adm\n",
					}
				case strings.Contains(params.ArgsToSplit, "^enq/serverhost"):
					return commandlineexecutor.Result{
						StdOut: "enq/serverhost=",
					}
				}
				return commandlineexecutor.Result{}
			},
			labels: map[string]string{
				"enqueue_server": "ENSA2",
			},
			want: map[string]string{
				"ascs_virtual_ip": "",
				"ers_virtual_ip":  "",
				"enqueue_server":  "ENSA2",
			},
		},
		{
			name: "NoSapServices",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				switch {
				case strings.Contains(params.ArgsToSplit, "/usr/sap/sapservices"):
					return commandlineexecutor.Result{
						Error: errors.New("Something went wrong"),
					}
				case strings.Contains(params.ArgsToSplit, "^enq/serverhost"):
					return commandlineexecutor.Result{
						StdOut: "enq/serverhost=12.123.123.12\n",
					}
				}
				return commandlineexecutor.Result{}
			},
			labels: map[string]string{
				"enqueue_server": "ENSA2",
			},
			want: map[string]string{
				"ascs_virtual_ip": "",
				"ers_virtual_ip":  "",
				"enqueue_server":  "ENSA2",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			collectASCSVirtualIP(context.Background(), test.labels, test.exec)
			if diff := cmp.Diff(test.want, test.labels); diff != "" {
				t.Errorf("collectASCSVirtualIP() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSetOPOptions(t *testing.T) {
	tests := []struct {
		name      string
		opOptions ClusterPropertySet
		want      map[string]string
	}{
		{
			name: "Success",
			opOptions: ClusterPropertySet{
				ID: "op-options",
				NVPairs: []NVPair{
					{Name: "timeout", Value: "600s"},
				},
			},
			want: map[string]string{
				"op_timeout": "600",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := map[string]string{}
			setOPOptions(got, test.opOptions)
			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("setOPOptions() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSetPacemakerStonithClusterProperty(t *testing.T) {
	tests := []struct {
		name string
		cps  []ClusterPropertySet
		want map[string]string
	}{
		{
			name: "NoCIBBootstrapOptions",
			cps: []ClusterPropertySet{
				{
					ID: "not-cib-bootstrap-options",
					NVPairs: []NVPair{
						{Name: "stonith-enabled", Value: "true"},
						{Name: "stonith-timeout", Value: "10"},
					},
				},
			},
			want: map[string]string{
				"stonith_enabled": "",
				"stonith_timeout": "",
			},
		},
		{
			name: "Success",
			cps: []ClusterPropertySet{
				{
					ID: "cib-bootstrap-options",
					NVPairs: []NVPair{
						{Name: "stonith-enabled", Value: "true"},
						{Name: "stonith-timeout", Value: "10s"},
					},
				},
			},
			want: map[string]string{
				"stonith_enabled": "true",
				"stonith_timeout": "10",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := map[string]string{}
			setPacemakerStonithClusterProperty(got, test.cps)
			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("setPacemakerStonithClusterProperty() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSetPacemakerHANACloneAttrs(t *testing.T) {
	tests := []struct {
		name   string
		clones []Clone
		want   map[string]string
	}{
		{
			name: "NoMetaAttributes",
			clones: []Clone{
				Clone{
					ID: "NoMetaAttributes",
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPHana",
						},
					},
				},
			},
			want: map[string]string{
				"saphanacontroller_ra_configured":   "false",
				"saphana_automated_register":        "",
				"saphana_duplicate_primary_timeout": "",
				"saphana_prefer_site_takeover":      "",
				"saphana_notify":                    "",
				"saphana_clone_max":                 "",
				"saphana_clone_node_max":            "",
				"saphana_interleave":                "",
			},
		},
		{
			name: "SuccessRHEL",
			clones: []Clone{
				Clone{
					ID: "SAPHanaTopology",
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPHanaTopology",
							MetaAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									NVPair{Name: "notify", Value: "false"},
									NVPair{Name: "clone-max", Value: "20"},
									NVPair{Name: "clone-node-max", Value: "10"},
									NVPair{Name: "interleave", Value: "false"},
								},
							},
						},
					},
				},
				Clone{
					ID: "SAPHana",
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPHana",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									NVPair{Name: "AUTOMATED_REGISTER", Value: "true"},
									NVPair{Name: "DUPLICATE_PRIMARY_TIMEOUT", Value: "7200"},
									NVPair{Name: "PREFER_SITE_TAKEOVER", Value: "true"},
								},
							},
							MetaAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									NVPair{Name: "notify", Value: "true"},
									NVPair{Name: "clone-max", Value: "2"},
									NVPair{Name: "clone-node-max", Value: "1"},
									NVPair{Name: "interleave", Value: "true"},
								},
							},
						},
					},
				},
			},
			want: map[string]string{
				"saphanacontroller_ra_configured":   "false",
				"saphana_automated_register":        "true",
				"saphana_duplicate_primary_timeout": "7200",
				"saphana_prefer_site_takeover":      "true",
				"saphana_notify":                    "true",
				"saphana_clone_max":                 "2",
				"saphana_clone_node_max":            "1",
				"saphana_interleave":                "true",
			},
		},
		{
			name: "SuccessSLES",
			clones: []Clone{
				Clone{
					ID: "SAPHanaTopology",
					Attributes: ClusterPropertySet{
						NVPairs: []NVPair{
							NVPair{Name: "notify", Value: "false"},
							NVPair{Name: "clone-max", Value: "20"},
							NVPair{Name: "clone-node-max", Value: "10"},
							NVPair{Name: "interleave", Value: "false"},
						},
					},
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPHanaTopology",
						},
					},
				},
				Clone{
					ID: "SAPHanaController",
					Attributes: ClusterPropertySet{
						NVPairs: []NVPair{
							NVPair{Name: "notify", Value: "true"},
							NVPair{Name: "clone-max", Value: "2"},
							NVPair{Name: "clone-node-max", Value: "1"},
							NVPair{Name: "interleave", Value: "true"},
						},
					},
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPHanaController",
							Provider:  "suse",
							Class:     "ocf",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									NVPair{Name: "AUTOMATED_REGISTER", Value: "true"},
									NVPair{Name: "DUPLICATE_PRIMARY_TIMEOUT", Value: "7200"},
									NVPair{Name: "PREFER_SITE_TAKEOVER", Value: "true"},
								},
							},
						},
					},
				},
			},
			want: map[string]string{
				"saphanacontroller_ra_configured":   "true",
				"saphana_automated_register":        "true",
				"saphana_duplicate_primary_timeout": "7200",
				"saphana_prefer_site_takeover":      "true",
				"saphana_notify":                    "true",
				"saphana_clone_max":                 "2",
				"saphana_clone_node_max":            "1",
				"saphana_interleave":                "true",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := map[string]string{}
			setPacemakerHANACloneAttrs(got, test.clones)
			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("setPacemakerHANACloneAttrs() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSetPacemakerHANATopologyCloneAttrs(t *testing.T) {
	tests := []struct {
		name   string
		clones []Clone
		want   map[string]string
	}{
		{
			name: "NoMetaAttributes",
			clones: []Clone{
				Clone{
					ID: "NoMetaAttributes",
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPHanaTopology",
						},
					},
				},
			},
			want: map[string]string{
				"saphanatopology_clone_node_max": "",
				"saphanatopology_interleave":     "",
			},
		},
		{
			name: "SuccessRHEL",
			clones: []Clone{
				Clone{
					ID: "SAPHana",
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPHana",
							MetaAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									NVPair{Name: "clone-node-max", Value: "10"},
									NVPair{Name: "interleave", Value: "false"},
								},
							},
						},
					},
				},
				Clone{
					ID: "SAPHanaTopology",
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPHanaTopology",
							MetaAttributes: ClusterPropertySet{
								NVPairs: []NVPair{
									NVPair{Name: "clone-node-max", Value: "1"},
									NVPair{Name: "interleave", Value: "true"},
								},
							},
						},
					},
				},
			},
			want: map[string]string{
				"saphanatopology_clone_node_max": "1",
				"saphanatopology_interleave":     "true",
			},
		},
		{
			name: "SuccessSLES",
			clones: []Clone{
				Clone{
					ID: "SAPHana",
					Attributes: ClusterPropertySet{
						NVPairs: []NVPair{
							NVPair{Name: "clone-node-max", Value: "10"},
							NVPair{Name: "interleave", Value: "false"},
						},
					},
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPHana",
						},
					},
				},
				Clone{
					ID: "SAPHanaTopology",
					Attributes: ClusterPropertySet{
						NVPairs: []NVPair{
							NVPair{Name: "clone-node-max", Value: "1"},
							NVPair{Name: "interleave", Value: "true"},
						},
					},
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType: "SAPHanaTopology",
						},
					},
				},
			},
			want: map[string]string{
				"saphanatopology_clone_node_max": "1",
				"saphanatopology_interleave":     "true",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := map[string]string{}
			setPacemakerHANATopologyCloneAttrs(got, test.clones)
			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("setPacemakerHANATopologyCloneAttrs() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSetHealthCheckInternalLoadBalancerMetrics(t *testing.T) {
	tests := []struct {
		name   string
		groups []Group
		want   map[string]string
	}{
		{
			name:   "NoGroups",
			groups: []Group{},
			want: map[string]string{
				"healthcheck_monitor_interval":      "",
				"healthcheck_monitor_timeout":       "",
				"ilb_monitor_interval":              "",
				"ilb_monitor_timeout":               "",
				"ascs_healthcheck_monitor_interval": "",
				"ascs_healthcheck_monitor_timeout":  "",
				"ascs_ilb_monitor_interval":         "",
				"ascs_ilb_monitor_timeout":          "",
				"ers_healthcheck_monitor_interval":  "",
				"ers_healthcheck_monitor_timeout":   "",
				"ers_ilb_monitor_interval":          "",
				"ers_ilb_monitor_timeout":           "",
				"has_alias_ip":                      "false",
			},
		},
		{
			name: "DatabaseSettings",
			groups: []Group{
				Group{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType:  "haproxy",
							Operations: []Op{{Name: "monitor", Interval: "10s", Timeout: "20s"}},
						},
						PrimitiveClass{
							ClassType: "IPaddr2",
							Provider:  "gcp",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{{Name: "type", Value: "alias"}},
							},
							Operations: []Op{{Name: "monitor", Interval: "3600s", Timeout: "60s"}},
						},
					},
				},
			},
			want: map[string]string{
				"healthcheck_monitor_interval":      "10",
				"healthcheck_monitor_timeout":       "20",
				"ilb_monitor_interval":              "3600",
				"ilb_monitor_timeout":               "60",
				"ascs_healthcheck_monitor_interval": "",
				"ascs_healthcheck_monitor_timeout":  "",
				"ascs_ilb_monitor_interval":         "",
				"ascs_ilb_monitor_timeout":          "",
				"ers_healthcheck_monitor_interval":  "",
				"ers_healthcheck_monitor_timeout":   "",
				"ers_ilb_monitor_interval":          "",
				"ers_ilb_monitor_timeout":           "",
				"has_alias_ip":                      "true",
			},
		},
		{
			name: "CentralServicesSettings",
			groups: []Group{
				Group{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType:  "anything",
							Operations: []Op{{Name: "monitor", Interval: "10s", Timeout: "20s"}},
						},
						PrimitiveClass{
							ClassType: "IPaddr2",
							Provider:  "gcp",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{{Name: "type", Value: "alias"}},
							},
							Operations: []Op{{Name: "monitor", Interval: "3600s", Timeout: "60s"}},
						},
						PrimitiveClass{
							ClassType: "SAPInstance",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{{Name: "START_PROFILE", Value: "/sapmnt/NW1/profile/NW1_ASCS01_alidascs01"}},
							},
						},
					},
				},
				Group{
					Primitives: []PrimitiveClass{
						PrimitiveClass{
							ClassType:  "anything",
							Operations: []Op{{Name: "monitor", Interval: "10s", Timeout: "20s"}},
						},
						PrimitiveClass{
							ClassType:  "IPaddr2",
							Operations: []Op{{Name: "monitor", Interval: "3600s", Timeout: "60s"}},
						},
						PrimitiveClass{
							ClassType: "SAPInstance",
							InstanceAttributes: ClusterPropertySet{
								NVPairs: []NVPair{{Name: "START_PROFILE", Value: "/sapmnt/NW1/profile/NW1_ERS01_aliders01"}},
							},
						},
					},
				},
			},
			want: map[string]string{
				"healthcheck_monitor_interval":      "",
				"healthcheck_monitor_timeout":       "",
				"ilb_monitor_interval":              "",
				"ilb_monitor_timeout":               "",
				"ascs_healthcheck_monitor_interval": "10",
				"ascs_healthcheck_monitor_timeout":  "20",
				"ascs_ilb_monitor_interval":         "3600",
				"ascs_ilb_monitor_timeout":          "60",
				"ers_healthcheck_monitor_interval":  "10",
				"ers_healthcheck_monitor_timeout":   "20",
				"ers_ilb_monitor_interval":          "3600",
				"ers_ilb_monitor_timeout":           "60",
				"has_alias_ip":                      "true",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := map[string]string{}
			setHealthCheckInternalLoadBalancerMetrics(got, test.groups)
			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("setHealthCheckInternalLoadBalancerMetrics() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSetPacemakerAPIAccessRequestBodyIsValidJSON(t *testing.T) {
	var gotBodies []string
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				bodyBytes, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				if len(bodyBytes) > 0 {
					gotBodies = append(gotBodies, string(bodyBytes))
				}
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(jsonHealthyResponse)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	got := map[string]string{}
	setPacemakerAPIAccess(t.Context(), got, "test-project", "token", client)

	if len(gotBodies) != 1 {
		t.Fatalf("setPacemakerAPIAccess() sent %d request bodies, want 1", len(gotBodies))
	}
	if !json.Valid([]byte(gotBodies[0])) {
		t.Errorf("setPacemakerAPIAccess() sent invalid JSON request body: %s", gotBodies[0])
	}
}

func TestSetPacemakerAPIAccessUniverseDomain(t *testing.T) {
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "apis-berlin-build0.goog")
	var gotURLs []string
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			gotURLs = append(gotURLs, req.URL.String())
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(jsonHealthyResponse)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	got := map[string]string{}
	setPacemakerAPIAccess(t.Context(), got, "test-project", "token", client)

	wantURLs := []string{
		"https://compute.apis-berlin-build0.goog/compute/v1/projects/test-project?fields=id",
		"https://logging.apis-berlin-build0.goog/v2/entries:write",
	}
	if diff := cmp.Diff(wantURLs, gotURLs); diff != "" {
		t.Errorf("setPacemakerAPIAccess() requested unexpected URLs diff (-want +got):\n%s", diff)
	}
	wantLabels := map[string]string{
		"fence_agent_compute_api_access": "true",
		"fence_agent_logging_api_access": "true",
	}
	if diff := cmp.Diff(wantLabels, got); diff != "" {
		t.Errorf("setPacemakerAPIAccess() returned unexpected metric labels diff (-want +got):\n%s", diff)
	}
}

func TestCollectPacemakerMigrationThresholdAndResourceStickiness(t *testing.T) {
	collectionDefinition := &cdpb.CollectionDefinition{}
	if err := protojson.Unmarshal(configuration.DefaultCollectionDefinition, collectionDefinition); err != nil {
		t.Fatalf("Failed to load collection definition: %v", err)
	}

	buildCIB := func(resourcesXML, rscDefaultsXML string) string {
		return fmt.Sprintf(`<cib>
  <configuration>
    <nodes>
      <node id="1" uname="test-instance-name"/>
    </nodes>
    <resources>
      <primitive class="stonith" id="STONITH-test-instance-name" type="fence_gce">
        <instance_attributes id="stonith-attrs">
          <nvpair id="port" name="port" value="test-instance-name"/>
          <nvpair id="project" name="project" value="test-project"/>
        </instance_attributes>
      </primitive>
      %s
    </resources>
    %s
  </configuration>
</cib>`, resourcesXML, rscDefaultsXML)
	}

	tests := []struct {
		name                   string
		cibXML                 string
		wantMigrationThreshold string
		wantHasMigration       bool
		wantResourceStickiness string
		wantHasStickiness      bool
	}{
		{
			name: "AbsentFromRSCDefaultsAndHANA",
			cibXML: buildCIB(`
      <clone id="SAPHanaTopology_HDB_00-clone">
        <meta_attributes id="topo-meta">
          <nvpair id="topo-mt" name="migration-threshold" value="99"/>
          <nvpair id="topo-rs" name="resource-stickiness" value="999"/>
        </meta_attributes>
        <primitive class="ocf" id="SAPHanaTopology_HDB_00" provider="suse" type="SAPHanaTopology"/>
      </clone>
      <clone id="SAPHana_HDB_00-clone">
        <primitive class="ocf" id="SAPHana_HDB_00" provider="suse" type="SAPHana"/>
      </clone>`, ""),
			wantHasMigration:  false,
			wantHasStickiness: false,
		},
		{
			name: "SLESMasterMetaAttributesFallback",
			cibXML: buildCIB(`
      <master id="msl_SAPHana_HDB_00">
        <meta_attributes id="msl-meta">
          <nvpair id="msl-mt" name="migration-threshold" value="5000"/>
          <nvpair id="msl-rs" name="resource-stickiness" value="1000"/>
        </meta_attributes>
        <primitive class="ocf" id="rsc_SAPHana_HDB_00" provider="suse" type="SAPHana"/>
      </master>`, ""),
			wantMigrationThreshold: "5000",
			wantHasMigration:       true,
			wantResourceStickiness: "1000",
			wantHasStickiness:      true,
		},
		{
			name: "SLESCloneMetaAttributesFallback",
			cibXML: buildCIB(`
      <clone id="mst_SAPHanaCon_HDB_00">
        <meta_attributes id="mst-meta">
          <nvpair id="mst-mt" name="migration-threshold" value="5000"/>
          <nvpair id="mst-rs" name="resource-stickiness" value="1000"/>
        </meta_attributes>
        <primitive class="ocf" id="rsc_SAPHanaCon_HDB_00" provider="suse" type="SAPHanaController"/>
      </clone>`, ""),
			wantMigrationThreshold: "5000",
			wantHasMigration:       true,
			wantResourceStickiness: "1000",
			wantHasStickiness:      true,
		},
		{
			name: "RHELPrimitiveMetaAttributesFallback",
			cibXML: buildCIB(`
      <clone id="SAPHanaController_HDB_00-clone">
        <primitive class="ocf" id="SAPHanaController_HDB_00" provider="heartbeat" type="SAPHanaController">
          <meta_attributes id="prim-meta">
            <nvpair id="prim-mt" name="migration-threshold" value="5000"/>
            <nvpair id="prim-rs" name="resource-stickiness" value="1000"/>
          </meta_attributes>
        </primitive>
      </clone>`, ""),
			wantMigrationThreshold: "5000",
			wantHasMigration:       true,
			wantResourceStickiness: "1000",
			wantHasStickiness:      true,
		},
		{
			name: "HANAMetaAttributesOverrideRSCDefaults",
			cibXML: buildCIB(`
      <clone id="SAPHanaController_HDB_00-clone">
        <meta_attributes id="clone-meta">
          <nvpair id="clone-mt" name="migration-threshold" value="10"/>
          <nvpair id="clone-rs" name="resource-stickiness" value="2000"/>
        </meta_attributes>
        <primitive class="ocf" id="SAPHanaController_HDB_00" provider="heartbeat" type="SAPHanaController">
          <meta_attributes id="prim-meta">
            <nvpair id="prim-mt" name="migration-threshold" value="3"/>
          </meta_attributes>
        </primitive>
      </clone>`, `
    <rsc_defaults>
      <meta_attributes id="rsc_defaults-meta">
        <nvpair id="rsc-mt" name="migration-threshold" value="5000"/>
        <nvpair id="rsc-rs" name="resource-stickiness" value="1000"/>
      </meta_attributes>
    </rsc_defaults>`),
			wantMigrationThreshold: "3",
			wantHasMigration:       true,
			wantResourceStickiness: "2000",
			wantHasStickiness:      true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			p := Parameters{
				Config: defaultConfiguration,
				Execute: func(_ context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
					if params.Executable == "curl" {
						t.Errorf("CollectPacemakerMetrics() executed curl subprocess, want in-process HTTP client")
					}
					if params.Executable == "rpm" {
						return commandlineexecutor.Result{}
					}
					return commandlineexecutor.Result{StdOut: test.cibXML}
				},
				Exists:             defaultExists,
				ConfigFileReader:   defaultFileReader,
				DefaultTokenGetter: defaultToxenGetter,
				HTTPClient:         newMockHTTPClient(http.StatusForbidden, jsonResponseError, nil),
				WorkloadConfig:     collectionDefinition.GetWorkloadValidation(),
				OSVendorID:         "sles",
			}
			val, got := CollectPacemakerMetrics(t.Context(), p)
			if val != 1.0 {
				t.Fatalf("CollectPacemakerMetrics() returned value %v, want 1.0", val)
			}
			gotMigration, hasMigration := got["migration_threshold"]
			if hasMigration != test.wantHasMigration || gotMigration != test.wantMigrationThreshold {
				t.Errorf("migration_threshold = (%q, %v), want (%q, %v)", gotMigration, hasMigration, test.wantMigrationThreshold, test.wantHasMigration)
			}
			gotStickiness, hasStickiness := got["resource_stickiness"]
			if hasStickiness != test.wantHasStickiness || gotStickiness != test.wantResourceStickiness {
				t.Errorf("resource_stickiness = (%q, %v), want (%q, %v)", gotStickiness, hasStickiness, test.wantResourceStickiness, test.wantHasStickiness)
			}
		})
	}
}
