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

// Package supportbundle implements one time execution mode for
// supportbundle.
package supportbundle

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"flag"
	"cloud.google.com/go/monitoring/apiv3/v2"
	st "cloud.google.com/go/storage"
	"google.golang.org/protobuf/encoding/protojson"
	"github.com/google/subcommands"
	"github.com/GoogleCloudPlatform/sapagent/internal/configuration"
	"github.com/GoogleCloudPlatform/sapagent/internal/hostmetrics/cloudmetricreader"
	"github.com/GoogleCloudPlatform/sapagent/internal/onetime"
	"github.com/GoogleCloudPlatform/sapagent/internal/usagemetrics"
	"github.com/GoogleCloudPlatform/sapagent/internal/utils/filesystem"
	"github.com/GoogleCloudPlatform/sapagent/internal/utils/zipper"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/cloudmonitoring"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/commandlineexecutor"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/gce/metadataserver"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/rest"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/storage"

	cpb "google.golang.org/genproto/googleapis/monitoring/v3"
	mpb "google.golang.org/genproto/googleapis/monitoring/v3"
	mrpb "google.golang.org/genproto/googleapis/monitoring/v3"
	configurationpb "github.com/GoogleCloudPlatform/sapagent/protos/configuration"
	ipb "github.com/GoogleCloudPlatform/sapagent/protos/instanceinfo"
	systempb "github.com/GoogleCloudPlatform/workloadagentplatform/sharedprotos/system"
)

var (
	ipRegex                   = regexp.MustCompile(`[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}`)
	backupParameterFilesRegex = regexp.MustCompile(`_backup_parameter_file.*`)
	dotFilesRegex             = regexp.MustCompile(`.*\.dot$`)
	nameServerTraceRegex      = regexp.MustCompile(`nameserver.*[0-9]\.[0-9][0-9][0-9]\.trc`)
	indexServerRegex          = regexp.MustCompile(`indexserver.*[0-9]\.[0-9][0-9][0-9]\.trc`)
	backupLogRegex            = regexp.MustCompile(`backup(.*?).log`)
	backintLogRegex           = regexp.MustCompile(`backint(.*?).log`)
	rteDumpRegex              = regexp.MustCompile(`.*rtedump.*\.trc$`)
	sidRegex                  = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9]{2}$`)
	instanceNumRegex          = regexp.MustCompile(`^[0-9]{2}$`)
	hostnameRegex             = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9._-]{0,253}[a-zA-Z0-9])?$`)
	bundleNameRegex           = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
)

// SupportBundle is the structure for the support bundle command.
type SupportBundle struct {
	Sid                    string                        `json:"sid"`
	TenantSid              string                        `json:"tenant-sid"`
	InstanceNums           string                        `json:"instance-numbers"`
	instanceNumsAfterSplit []string                      `json:"-"`
	Hostname               string                        `json:"hostname"`
	PacemakerDiagnosis     bool                          `json:"pacemaker-diagnosis,string"`
	AgentLogsOnly          bool                          `json:"agent-logs-only,string"`
	Metrics                bool                          `json:"metrics,string"`
	MaskIPs                bool                          `json:"mask-ips,string"`
	Timestamp              string                        `json:"timestamp"`
	BeforeDuration         int                           `json:"before-duration"`
	AfterDuration          int                           `json:"after-duration"`
	Help                   bool                          `json:"help,string"`
	LogLevel               string                        `json:"loglevel"`
	ResultBucket           string                        `json:"result-bucket"`
	IIOTEParams            *onetime.InternallyInvokedOTE `json:"-"`
	LogPath                string                        `json:"log-path"`
	BundleName             string                        `json:"bundle-name"`
	SupportBundlePath      string                        `json:"support-bundle-path"`
	RecentOnly             bool                          `json:"recent-only"`
	bundleUploaded         bool
	endingTimestamp        string
	cmr                    *cloudmetricreader.CloudMetricReader
	mmc                    cloudmonitoring.TimeSeriesDescriptorQuerier
	rest                   RestService
	createQueryClient      createQueryClient
	createMetricClient     createMetricClient
	geteuid                func() int
	defaultOTELogDir       func(string) string
	lookupUser             func(string) (*user.User, error)
	oteLogger              *onetime.OTELogger
}

type (
	// zipperHelper is a testable struct for zipper.
	zipperHelper struct{}

	// uploader interface provides abstraction for ease of testing.
	uploader interface {
		Upload(ctx context.Context) (int64, error)
	}

	// getReaderWriter is a function to get the reader writer for uploading the file.
	getReaderWriter func(rw storage.ReadWriter) uploader

	// RestService is the interface for rest.Rest.
	RestService interface {
		NewRest()
		GetResponse(ctx context.Context, method string, baseURL string, data []byte) ([]byte, error)
	}
	// httpClient is the interface for http.Client.
	httpClient interface {
		Do(req *http.Request) (*http.Response, error)
	}

	// CloudLoggingRequest is the request for cloud logging.
	CloudLoggingRequest struct {
		ResourceNames []string `json:"resource_names"`
		Filter        string   `json:"filter"`
		OrderBy       string   `json:"orderBy"`
		PageSize      int      `json:"pageSize"`
		PageToken     string   `json:"pageToken"`
	}

	// DiscEntriesResponse is the response for listEntries for querying sapdiscovery details.
	DiscEntriesResponse struct {
		Entries       []DiscEntry `json:"entries"`
		NextPageToken string      `json:"nextPageToken"`
	}

	// DiscEntry is the entry for listEntries which mirrors the proto for sapdiscovery response.
	DiscEntry struct {
		InsertID         string          `json:"insertId"`
		JSONPayload      DiscJSONPayload `json:"jsonPayload"`
		Resource         any             `json:"resource"`
		Timestamp        string          `json:"timestamp"`
		Severity         string          `json:"severity"`
		LogName          string          `json:"logName"`
		ReceiveTimestamp string          `json:"receiveTimestamp"`
	}

	// DiscJSONPayload is the payload for the entry which mirrors the proto for sapdiscovery response.
	DiscJSONPayload struct {
		Type      string `json:"type"`
		Discovery string `json:"discovery"`
	}

	// EventsEntriesResponse is the response for listEntries for querying sap events details.
	EventsEntriesResponse struct {
		Entries       []EventsEntry `json:"entries"`
		NextPageToken string        `json:"nextPageToken"`
	}

	// EventsEntry is the entry for listEntries which mirrors the proto for sap events response.
	EventsEntry struct {
		InsertID         string            `json:"insertId"`
		JSONPayload      EventsJSONPayload `json:"jsonPayload"`
		Resource         any               `json:"resource"`
		Timestamp        string            `json:"timestamp"`
		Severity         string            `json:"severity"`
		LogName          string            `json:"logName"`
		ReceiveTimestamp string            `json:"receiveTimestamp"`
	}

	// EventsJSONPayload is the payload for the entry which mirrors the proto for sap events response.
	EventsJSONPayload struct {
		Caller         string `json:"caller"`
		CurrentLabels  any    `json:"currentLabels"`
		PreviousLabels any    `json:"previousLabels"`
		CurrentValue   string `json:"currentValue"`
		PreviousValue  string `json:"previousValue"`
		Message        string `json:"message"`
		Metric         string `json:"metric"`
		MetricEvent    bool   `json:"metricEvent"`
		Stack          string `json:"stack"`
	}

	// Event is the event data which mirrors the proto.
	Event struct {
		Message        string `json:"message"`
		Metric         string `json:"metric"`
		PreviousLabels any    `json:"previousLabels"`
		CurrentLabels  any    `json:"currentLabels"`
		CurrentValue   string `json:"currentValue"`
		PreviousValue  string `json:"previousValue"`
		Timestamp      string `json:"timestamp"`
	}

	// TimeSeries is the time series data which mirrors the proto.
	TimeSeries struct {
		Metric string            `json:"metric"`
		Labels map[string]string `json:"labels"`
		Values []Value           `json:"values"`
	}

	// Value is the value data which mirrors the proto.
	Value struct {
		Values    []string `json:"values"`
		Timestamp string   `json:"timestamp"`
	}

	// createQueryClient is an abstracted function to create a query client.
	createQueryClient func(context.Context) (cloudmonitoring.TimeSeriesQuerier, error)

	// createMetricClient is an abstracted function to create a metric client.
	createMetricClient func(context.Context) (cloudmonitoring.TimeSeriesDescriptorQuerier, error)
)

// NewWriter is testable version of zip.NewWriter method.
func (h zipperHelper) NewWriter(w io.Writer) *zip.Writer {
	return zip.NewWriter(w)
}

// FileInfoHeader is testable version of zip.FileInfoHeader method.
func (h zipperHelper) FileInfoHeader(f fs.FileInfo) (*zip.FileHeader, error) {
	return zip.FileInfoHeader(f)
}

// CreateHeader is testable version of CreateHeader method.
func (h zipperHelper) CreateHeader(w *zip.Writer, zfh *zip.FileHeader) (io.Writer, error) {
	return w.CreateHeader(zfh)
}

func (h zipperHelper) Close(w *zip.Writer) error {
	return w.Close()
}

const (
	destFilePathPrefix    = `/var/lib/google-cloud-sap-agent/bundles/`
	linuxConfigFilePath   = `/etc/google-cloud-sap-agent/configuration.json`
	linuxLogFilesPath     = `/var/log/`
	agentOnetimeFilesPath = `/var/log/google-cloud-sap-agent/`
	systemDBErrorsFile    = `_SYSTEM_DB_BACKUP_ERROR.txt`
	journalCTLLogs        = `_JOURNAL_CTL_LOGS.txt`
	varLogMessagesFile    = `_VAR_LOG_MESSAGES.txt`
	hanaVersionFile       = `_HANA_VERSION.txt`
	tenantDBErrorsFile    = `_TENANT_DB_BACKUP_ERROR.txt`
	backintErrorsFile     = `_BACKINT_ERROR.txt`
	globalINIFile         = `/custom/config/global.ini`
	backintGCSPath        = `/opt/backint/backint-gcs`
	sapDiscoveryFile      = `sapdiscovery.json`
	workloadMetricPrefix     = "workload.googleapis.com"
	computeMetricPrefix      = "compute.googleapis.com"
	recentLogsCount          = 3
	maxBackintParamFileBytes = "10485760"
	maxSIDAdmOTELogBytes     = "26214400" // 25 MiB, matching rotated OTE log max size
	maxSIDAdmOTELogFiles     = 50
	backintReadTimeoutSec    = 10
)

// cloudLoggingURL returns the Cloud Logging entries:list endpoint for the current universe.
func cloudLoggingURL() string {
	return metadataserver.ServiceEndpoint("logging") + "/v2/entries:list"
}

var (
	computeMetricsList = []string{
		"instance/cpu/utilization",
	}

	processMetricsList = []string{
		"sap/hana/service",
		"sap/hana/ha/replication",
		"sap/hana/availability",
		"sap/hana/ha/availability",
		"sap/hana/query/state",
		"sap/hana/query/overalltime",
		"sap/hana/query/servertime",
		"sap/hana/log/utilisationkb",
		"sap/cluster/failcounts",
		"sap/cluster/nodes",
		"sap/cluster/resources",
		"sap/nw/availability",
		"sap/nw/service",
		"sap/nw/icm/rcode",
		"sap/nw/icm/rtime",
		"sap/nw/ms/rcode",
		"sap/nw/ms/rtime",
		"sap/nw/ms/wp",
		"sap/nw/abap/proc/busy",
		"sap/nw/abap/proc/count",
		"sap/nw/abap/queue/current",
		"sap/nw/abap/queue/peak",
		"sap/nw/abap/sessions",
		"sap/nw/abap/rfc",
		"sap/nw/enq/locks/usercountowner",
		"sap/mntmode",
		"sap/service/is-failed",
		"sap/service/is-disabled",
		"sap/hana/cpu/utilization",
		"sap/nw/cpu/utilization",
		"sap/control/cpu/utilization",
		"sap/hana/memory/utilization",
		"sap/nw/memory/utilization",
		"sap/control/memory/utilization",
		"sap/hana/iops/reads",
		"sap/hana/iops/writes",
		"sap/nw/iops/reads",
		"sap/nw/iops/writes",
		"sap/infra/migration",
		"sap/pacemaker",
		"sap/hana/volumes",
		"sap/networkstats/rtt",
		"sap/networkstats/rcv_rtt",
		"sap/networkstats/rto",
		"sap/networkstats/bytes_acked",
		"sap/networkstats/bytes_received",
		"sap/networkstats/lastsnd",
		"sap/networkstats/lastrcv",
		"sap/compute/os/memory/mem_free_kb",
		"sap/compute/os/memory/mem_available_kb",
		"sap/compute/os/memory/mem_total_kb",
		"sap/compute/os/memory/buffers_kb",
		"sap/compute/os/memory/cached_kb",
		"sap/compute/os/memory/swap_cached_kb",
		"sap/compute/os/memory/commit_kb",
		"sap/compute/os/memory/commit_percent",
		"sap/compute/os/memory/active_kb",
		"sap/compute/os/memory/inactive_kb",
		"sap/compute/os/memory/dirty_kb",
		"sap/compute/os/memory/shmem_kb",
		"sap/compute/os/memory/freemem_used_kb",
		"sap/compute/os/memory/freemem_total_kb",
		"sap/compute/os/memory/freemem_free_kb",
		"sap/compute/os/memory/freemem_shared_kb",
		"sap/compute/os/memory/freemem_buffers_and_cache_kb",
		"sap/compute/os/memory/freemem_available_kb",
		"sap/compute/os/memory/freeswap_total_kb",
		"sap/compute/os/memory/freeswap_used_kb",
		"sap/compute/os/memory/freeswap_free_kb",
	}

	hanaMonitoringMetricsList = []string{
		"sap/hanamonitoring/column/memory/total_size",
		"sap/hanamonitoring/component/memory/total_used_size",
		"sap/hanamonitoring/system/connection/total",
		"sap/hanamonitoring/host/cpu/usage_time",
		"sap/hanamonitoring/system/alert/total",
		"sap/hanamonitoring/host/memory/total_size",
		"sap/hanamonitoring/host/memory/total_used_size",
		"sap/hanamonitoring/host/swap_space/total_size",
		"sap/hanamonitoring/host/swap_space/total_used_size",
		"sap/hanamonitoring/host/instance_memory/total_used_size",
		"sap/hanamonitoring/host/instance_memory/total_peak_used_size",
		"sap/hanamonitoring/host/instance_memory/total_allocated_size",
		"sap/hanamonitoring/host/instance_code/total_size",
		"sap/hanamonitoring/host/instance_shared_memory/total_allocated_size",
		"sap/hanamonitoring/system/replication_data_latency/total_time",
		"sap/hanamonitoring/rowstore/memory/total_size",
		"sap/hanamonitoring/schema/memory/total_size",
		"sap/hanamonitoring/schema/record/total",
		"sap/hanamonitoring/schema/memory/estimated_max_total_size",
		"sap/hanamonitoring/schema/record/last_compressed_total",
		"sap/hanamonitoring/schema/read/total_count",
		"sap/hanamonitoring/schema/write/total_count",
		"sap/hanamonitoring/schema/merge/total_count",
		"sap/hanamonitoring/service/memory/total_used_size",
		"sap/hanamonitoring/service/logical_memory/total_size",
		"sap/hanamonitoring/service/physical_memory/total_size",
		"sap/hanamonitoring/service/code/total_size",
		"sap/hanamonitoring/service/stack/total_size",
		"sap/hanamonitoring/service/heap_memory/total_allocated_size",
		"sap/hanamonitoring/service/heap_memory/total_used_size",
		"sap/hanamonitoring/service/shared_memory/total_allocated_size",
		"sap/hanamonitoring/service/shared_memory/total_used_size",
		"sap/hanamonitoring/service/compactor/total_allocated_size",
		"sap/hanamonitoring/service/compactors/total_freeable_size",
		"sap/hanamonitoring/service/memory/allocation_limit",
		"sap/hanamonitoring/service/memory/effective_allocation_limit",
		"sap/hanamonitoring/system/transaction/total_count",
		"sap/hanamonitoring/transactions/blocked",
		"sap/hanamonitoring/backups/data",
		"sap/hanamonitoring/backups/snapshot",
		"sap/hanamonitoring/backups/log",
		"sap/hanamonitoring/memory/unloads",
		"sap/hanamonitoring/disk/writetime",
		"sap/hanamonitoring/disk/readtime",
		"sap/hanamonitoring/backups/data/catalog",
		"sap/hanamonitoring/backups/log/catalog",
		"sap/hanamonitoring/backups/data/duration_s",
		"sap/hanamonitoring/backups/data/size_mb",
		"sap/hanamonitoring/backups/data/throughput_mb_s",
		"sap/hanamonitoring/backups/log/duration_s",
		"sap/hanamonitoring/backups/log/size_mb",
		"sap/hanamonitoring/backups/log/throughput_mb_s",
		"sap/hanamonitoring/backups/catalog/size_mb",
		"sap/hanamonitoring/backups/catalog/retention_days",
		"sap/hanamonitoring/fast_restart_enabled",
		"sap/hanamonitoring/logshipping_max_retention_size",
	}
)

// Name implements the subcommand interface for collecting support bundle report collection for support team.
func (*SupportBundle) Name() string {
	return "supportbundle"
}

// Synopsis implements the subcommand interface for support bundle report collection for support team.
func (*SupportBundle) Synopsis() string {
	return "collect support bundle of Agent for SAP for the support team"
}

// Usage implements the subcommand interface for support bundle report collection for support team.
func (*SupportBundle) Usage() string {
	return `Usage: supportbundle [-sid=<SAP System Identifier>] [-tenant-sid=<Tenant SAP System Identifier>] [-instance-numbers=<Instance numbers>]
	[-hostname=<Hostname>] [-agent-logs-only=true|false] [-pacemaker-diagnosis=true|false] [-metrics=true|false] [-mask-ips=true|false]
	[-timestamp=<YYYY-MM-DD HH:MM:SS>] [-before-duration=<duration in seconds>] [-after-duration=<duration in seconds>]
	[-h] [-loglevel=<info|warn|error>]
	[-result-bucket=<name of the result bucket where bundle zip is uploaded>] [-support-bundle-path=<support-bundle-path>] [-log-path=<log-path>]
	Example: supportbundle -sid="DEH" -instance-numbers="00 01 11" -hostname="sample_host"` + "\n"
}

// SetFlags implements the subcommand interface for support bundle report collection.
func (s *SupportBundle) SetFlags(fs *flag.FlagSet) {
	fs.StringVar(&s.Sid, "sid", "", "SAP System Identifier - optional. If not provided, it will be fetched from SAP system discovery.")
	fs.StringVar(&s.TenantSid, "tenant-sid", "", "Tenant SAP System Identifier - optional. If not provided, the main system SID will be used.")
	fs.StringVar(&s.InstanceNums, "instance-numbers", "", "Instance numbers - optional. If not provided, it will be fetched from SAP system discovery.")
	fs.StringVar(&s.Hostname, "hostname", "", "Hostname - optional. If not provided, it will be fetched from SAP system discovery.s")
	fs.BoolVar(&s.PacemakerDiagnosis, "pacemaker-diagnosis", false, "Indicate if pacemaker support files are to be collected")
	fs.BoolVar(&s.AgentLogsOnly, "agent-logs-only", false, "Indicate if only agent logs are to be collected")
	fs.BoolVar(&s.Metrics, "metrics", false, "Indicate if metrics(process and hana monitoring) are to be collected from cloud monitoring.")
	fs.BoolVar(&s.MaskIPs, "mask-ips", false, "Indicate if public IPs are to be masked from messages and pacemaker logs.")
	fs.StringVar(&s.Timestamp, "timestamp", "", "Timestamp(in system timezone) to be used for collecting metrics, format: YYYY-MM-DD HH:MM:SS(eg: 2024-11-11 12:34:56). If not provided, current timestamp will be used.")
	fs.IntVar(&s.BeforeDuration, "before-duration", 3600, "Before duration(in seconds) to be used for collecting metrics, default value is 3600 seconds (1 hour)")
	fs.IntVar(&s.AfterDuration, "after-duration", 1800, "After duration(in seconds) to be used for collecting metrics, default value is 1800 seconds (30 minutes)")
	fs.BoolVar(&s.Help, "h", false, "Displays help")
	fs.StringVar(&s.LogLevel, "loglevel", "info", "Sets the logging level for a log file")
	fs.StringVar(&s.ResultBucket, "result-bucket", "", "Name of the result bucket where bundle zip is uploaded")
	fs.StringVar(&s.BundleName, "bundle-name", "", "Name of the support bundle file to be created (optional)")
	fs.StringVar(&s.SupportBundlePath, "support-bundle-path", "", "The directory path where the support bundle will be created (optional), defaults to /var/lib/google-cloud-sap-agent/bundles/ for root or ~/.local/state/google-cloud-sap-agent/bundles/ for non-root users")
	fs.StringVar(&s.LogPath, "log-path", "", "The log path to write the log file (optional), default value is /var/log/google-cloud-sap-agent/supportbundle.log")
	fs.BoolVar(&s.RecentOnly, "recent-only", false, "Indicate if only recent log files are to be collected - collects the most recent 3 log files by default")
}

func getReadWriter(rw storage.ReadWriter) uploader {
	return &rw
}

// Execute implements the subcommand interface for support bundle report collection.
func (s *SupportBundle) Execute(ctx context.Context, f *flag.FlagSet, args ...any) subcommands.ExitStatus {
	_, cp, exitStatus, completed := onetime.Init(ctx, onetime.InitOptions{
		Name:     s.Name(),
		Help:     s.Help,
		LogLevel: s.LogLevel,
		LogPath:  s.LogPath,
		Fs:       f,
		IIOTE:    s.IIOTEParams,
	}, args...)
	if !completed {
		return exitStatus
	}

	// TODO: Colour code success and failure messages.
	msg, exitStatus := s.Run(ctx, onetime.CreateRunOptions(cp, false), commandlineexecutor.ExecuteCommand)
	s.oteLogger.LogMessageToFileAndConsole(ctx, msg)
	return exitStatus
}

// Run executes the command and returns the message and exit status.
func (s *SupportBundle) Run(ctx context.Context, opts *onetime.RunOptions, exec commandlineexecutor.Execute) (string, subcommands.ExitStatus) {
	s.oteLogger = onetime.CreateOTELogger(opts.DaemonMode)
	return s.supportBundleHandler(ctx, defaultBundleDir(os.Geteuid, user.LookupId), exec, filesystem.Helper{}, zipperHelper{}, opts.CloudProperties)
}

// CollectAgentSupport collects the agent support bundle on the local machine.
func CollectAgentSupport(ctx context.Context, f *flag.FlagSet, lp log.Parameters, cp *ipb.CloudProperties, ote string) subcommands.ExitStatus {
	return CollectAgentSupportWithPath(ctx, f, lp, cp, ote, "")
}

// CollectAgentSupportWithPath collects the agent support bundle on the local machine at the specified path.
func CollectAgentSupportWithPath(ctx context.Context, f *flag.FlagSet, lp log.Parameters, cp *ipb.CloudProperties, ote, supportBundlePath string) subcommands.ExitStatus {
	s := &SupportBundle{
		IIOTEParams: &onetime.InternallyInvokedOTE{
			InvokedBy: ote,
			Lp:        lp,
			Cp:        cp,
		},
		AgentLogsOnly:     true,
		SupportBundlePath: supportBundlePath,
	}
	return s.Execute(ctx, f, lp, cp)
}

// defaultBundleDir returns the default staging directory (with trailing slash)
// for support bundles. Root writes to /var/lib/google-cloud-sap-agent/bundles/;
// non-root users (e.g. <sid>adm during Backint failure collection) write to a
// user-owned directory resolved from the user database for the effective UID.
func defaultBundleDir(geteuid func() int, lookupUserID func(string) (*user.User, error)) string {
	uid := geteuid()
	if uid == 0 {
		return destFilePathPrefix
	}
	if u, err := lookupUserID(strconv.Itoa(uid)); err == nil && u != nil && u.HomeDir != "" {
		return filepath.Join(u.HomeDir, ".local", "state", "google-cloud-sap-agent", "bundles") + "/"
	}
	return destFilePathPrefix
}

func (s *SupportBundle) supportBundleHandler(ctx context.Context, destFilePathPrefix string, exec commandlineexecutor.Execute, fs filesystem.FileSystem, z zipper.Zipper, cp *ipb.CloudProperties) (string, subcommands.ExitStatus) {
	// Override the default destination directory when a custom -support-bundle-path
	// is provided, ensuring a trailing slash for bundle creation and rotation.
	if s.SupportBundlePath != "" {
		destFilePathPrefix = strings.TrimSuffix(s.SupportBundlePath, "/") + "/"
	}
	if errs := s.validateParams(); len(errs) > 0 {
		errMessage := strings.Join(errs, ", ")
		s.oteLogger.LogErrorToFileAndConsole(ctx, "Invalid params for collecting support bundle Report for Agent for SAP", errors.New(errMessage))
		return fmt.Sprintf("Invalid params for collecting support bundle Report for Agent for SAP: %s", errMessage), subcommands.ExitUsageError
	}
	log.CtxLogger(ctx).Infow("Successfully validated params", "sid", s.Sid, "instanceNums", s.InstanceNums, "hostname", s.Hostname, "agentLogsOnly", s.AgentLogsOnly, "pacemakerDiagnosis", s.PacemakerDiagnosis, "metrics", s.Metrics, "timestamp", s.Timestamp, "beforeDuration", s.BeforeDuration, "afterDuration", s.AfterDuration, "resultBucket", s.ResultBucket, "bundleName", s.BundleName)
	s.oteLogger.LogUsageAction(usagemetrics.SupportBundle)
	s.Sid = strings.ToUpper(s.Sid)
	if s.BundleName == "" {
		s.BundleName = fmt.Sprintf("supportbundle-%s-%s", s.Hostname, strings.Replace(time.Now().Format(time.RFC3339), ":", "-", -1))
	}
	destFilesPath := fmt.Sprintf("%s%s", destFilePathPrefix, s.BundleName)
	if err := fs.MkdirAll(destFilesPath, 0700); err != nil {
		errMessage := "Error while making directory: " + destFilesPath
		s.oteLogger.LogErrorToFileAndConsole(ctx, errMessage, err)
		return errMessage, subcommands.ExitFailure
	}
	s.oteLogger.LogMessageToFileAndConsole(ctx, "Collecting Support Bundle Report for Agent for SAP...")
	if !s.AgentLogsOnly && (s.Hostname == "" || s.Sid == "" || len(s.instanceNumsAfterSplit) == 0) {
		if err := s.processDiscoveryData(ctx, cloudLoggingURL(), destFilesPath, cp, fs); err != nil {
			s.oteLogger.LogErrorToFileAndConsole(ctx, "Failed to process discovery data", err)
			return fmt.Sprintf("Failed to process discovery data: %v", err), subcommands.ExitFailure
		}
	}

	if s.TenantSid == "" {
		s.TenantSid = s.Sid
	}
	s.TenantSid = strings.ToUpper(s.TenantSid)


	var reqFilePaths []string
	var backintParamFiles []string
	globalPath := fmt.Sprintf(`/usr/sap/%s/SYS/global/hdb`, s.Sid)

	var hanaPaths []string
	for _, inr := range s.instanceNumsAfterSplit {
		hanaPaths = append(hanaPaths, fmt.Sprintf(`/usr/sap/%s/HDB%s/%s`, s.Sid, inr, s.Hostname))
	}

	var failureMsgs []string
	if !s.AgentLogsOnly {
		if isError := s.extractSystemDBErrors(ctx, destFilesPath, s.Hostname, hanaPaths, exec, fs); isError {
			failureMsgs = append(failureMsgs, "Error while extracting system DB errors")
		}
		if isError := s.extractTenantDBErrors(ctx, destFilesPath, s.TenantSid, s.Hostname, hanaPaths, exec, fs); isError {
			failureMsgs = append(failureMsgs, "Error while extracting tenant DB errors")
		}
		if isError := s.extractBackintErrors(ctx, destFilesPath, globalPath, s.Hostname, exec, fs); isError {
			failureMsgs = append(failureMsgs, "Error while extracting backint errors")
		}
		if isError := s.extractJournalCTLLogs(ctx, destFilesPath, s.Hostname, exec, fs); isError {
			failureMsgs = append(failureMsgs, "Error while extracting journalctl logs")
		}
		if isError := s.copyVarLogMessagesToBundle(ctx, destFilesPath, s.Hostname, fs); isError {
			failureMsgs = append(failureMsgs, "Error while copying var log messages to bundle")
		}
		if isError := s.extractHANAVersion(ctx, destFilesPath, s.Sid, s.Hostname, exec, fs); isError {
			failureMsgs = append(failureMsgs, "Error while extracting HANA version")
		}
		if isError := s.fetchPackageInfo(ctx, destFilesPath, s.Hostname, exec, fs); isError != nil {
			failureMsgs = append(failureMsgs, "Error while fetching package info")
		}
		if isError := s.fetchOSProcesses(ctx, destFilesPath, s.Hostname, exec, fs); isError != nil {
			failureMsgs = append(failureMsgs, "Error while fetching OS processes")
		}
		if isError := s.fetchSystemDServices(ctx, destFilesPath, s.Hostname, exec, fs); isError != nil {
			failureMsgs = append(failureMsgs, "Error while fetching systemd services")
		}
		reqFilePaths = append(reqFilePaths, s.nameServerTracesAndBackupLogs(ctx, hanaPaths, s.Sid, fs)...)
		reqFilePaths = append(reqFilePaths, s.tenantDBNameServerTracesAndBackupLogs(ctx, hanaPaths, s.TenantSid, fs)...)
		reqFilePaths = append(reqFilePaths, s.dotFiles(ctx, hanaPaths, fs)...)
		backintParamFiles = s.backintParameterFiles(ctx, globalPath, s.Sid, exec, fs)
		reqFilePaths = append(reqFilePaths, s.backintLogs(ctx, globalPath, s.Sid, fs)...)
		reqFilePaths = append(reqFilePaths, s.collectMessagesLogs(ctx, linuxLogFilesPath, fs)...)
	}
	reqFilePaths = append(reqFilePaths, s.agentLogFiles(ctx, linuxLogFilesPath, fs)...)
	defaultLogDir := s.defaultOTELogDir
	if defaultLogDir == nil {
		defaultLogDir = onetime.DefaultOTELogDir
	}
	oteLogDir := defaultLogDir("linux")
	if oteLogDir == "" {
		oteLogDir = agentOnetimeFilesPath
	}
	reqFilePaths = append(reqFilePaths, s.agentOTELogFiles(ctx, oteLogDir, fs)...)
	// If the invoking OTE command used a custom -log-path outside the default OTE log
	// directory, explicitly include that log file in the support bundle.
	if s.IIOTEParams != nil && s.IIOTEParams.Lp.LogFileName != "" && !strings.HasPrefix(s.IIOTEParams.Lp.LogFileName, oteLogDir) && !slices.Contains(reqFilePaths, s.IIOTEParams.Lp.LogFileName) {
		reqFilePaths = append(reqFilePaths, s.IIOTEParams.Lp.LogFileName)
	}
	var sidAdmOTELogs []string
	if s.isRoot() && sidRegex.MatchString(s.Sid) {
		sidAdmOTELogs = s.sidAdmOTELogFiles(ctx, s.Sid, exec)
	}
	reqFilePaths = append(reqFilePaths, s.pacemakerLogFiles(ctx, linuxLogFilesPath, fs)...)

	copyBundleFile := func(filePath string, copier func(src, dst string) error) {
		s.oteLogger.LogMessageToFileAndConsole(ctx, fmt.Sprintf("Copying file %s ...", filePath))
		destPath, err := confinedSubpath(destFilesPath, filePath)
		if err != nil {
			errMessage := "Error while copying file: " + filePath
			s.oteLogger.LogErrorToFileAndConsole(ctx, errMessage, err)
			failureMsgs = append(failureMsgs, errMessage)
			return
		}
		if err := copier(filePath, destPath); err != nil {
			errMessage := "Error while copying file: " + filePath
			s.oteLogger.LogErrorToFileAndConsole(ctx, errMessage, err)
			failureMsgs = append(failureMsgs, errMessage)
			return
		}
		if s.MaskIPs && (strings.Contains(filePath, "messages") || strings.Contains(filePath, "pacemaker")) {
			if err := s.anonymizeFile(ctx, destPath, fs); err != nil {
				errMessage := "Error while masking file: " + destPath
				s.oteLogger.LogErrorToFileAndConsole(ctx, errMessage, err)
				failureMsgs = append(failureMsgs, errMessage)
			}
		}
	}
	if destPath, err := confinedSubpath(destFilesPath, linuxConfigFilePath); err != nil {
		errMessage := "Error while copying file: " + linuxConfigFilePath
		s.oteLogger.LogErrorToFileAndConsole(ctx, errMessage, err)
		failureMsgs = append(failureMsgs, errMessage)
	} else if err := copySanitizedAgentConfig(linuxConfigFilePath, destPath, fs); err != nil {
		errMessage := "Error while copying file: " + linuxConfigFilePath
		s.oteLogger.LogErrorToFileAndConsole(ctx, errMessage, err)
		failureMsgs = append(failureMsgs, errMessage)
	}
	copyDirect := func(src, dst string) error {
		return copyFile(src, dst, fs)
	}
	copyBackint := func(src, dst string) error {
		if s.isRoot() {
			return copyFileAsSIDAdm(ctx, src, dst, s.Sid, exec, fs)
		}
		return copyFile(src, dst, fs)
	}
	copySIDAdmLog := func(src, dst string) error {
		if s.isRoot() {
			return copyOTELogAsSIDAdm(ctx, src, dst, s.Sid, exec, fs)
		}
		return copyFile(src, dst, fs)
	}
	for _, filePath := range reqFilePaths {
		copyBundleFile(filePath, copyDirect)
	}
	for _, filePath := range backintParamFiles {
		copyBundleFile(filePath, copyBackint)
	}
	for _, filePath := range sidAdmOTELogs {
		copyBundleFile(filePath, copySIDAdmLog)
	}

	if !s.AgentLogsOnly {
		if err := s.collectSapDiscovery(ctx, cloudLoggingURL(), destFilesPath, cp, fs); err != nil {
			errMessage := "Error while collecting GCP Agent for SAP's Discovery data"
			s.oteLogger.LogErrorToFileAndConsole(ctx, errMessage, err)
			failureMsgs = append(failureMsgs, errMessage)
		}
	}

	if s.Metrics {
		if errMsgs := s.collectMetrics(ctx, processMetricsList, destFilesPath, "process_metrics", cp, fs, exec); len(errMsgs) > 0 {
			failureMsgs = append(failureMsgs, errMsgs...)
		}
		if errMsgs := s.collectMetrics(ctx, hanaMonitoringMetricsList, destFilesPath, "hana_monitoring_metrics", cp, fs, exec); len(errMsgs) > 0 {
			failureMsgs = append(failureMsgs, errMsgs...)
		}
		if errMsgs := s.collectMetrics(ctx, computeMetricsList, destFilesPath, "compute_metrics", cp, fs, exec); len(errMsgs) > 0 {
			failureMsgs = append(failureMsgs, errMsgs...)
		}
		if err := s.collectSapEvents(ctx, cloudLoggingURL(), destFilesPath, cp, fs, exec); err != nil {
			failureMsgs = append(failureMsgs, fmt.Sprintf("Error while collecting SAP events: %s", err.Error()))
		}
	}

	var successMsgs []string
	zipfile := fmt.Sprintf("%s/%s.zip", destFilesPath, s.BundleName)
	if err := zipSource(destFilesPath, zipfile, fs, z); err != nil {
		errMessage := fmt.Sprintf("Error while zipping destination folder %s", destFilesPath)
		s.oteLogger.LogErrorToFileAndConsole(ctx, errMessage, err)
		failureMsgs = append(failureMsgs, errMessage)
	} else {
		msg := fmt.Sprintf("Zipped destination support bundle file HANA/Backint at %s", zipfile)
		s.oteLogger.LogMessageToFileAndConsole(ctx, msg)
		successMsgs = append(successMsgs, msg)
		s.removeUncompressedFiles(ctx, destFilesPath, s.BundleName+".zip", fs)
	}

	if s.ResultBucket != "" {
		s.oteLogger.LogUsageAction(usagemetrics.SupportBundleUploadStarted)
		if err := s.uploadZip(ctx, zipfile, s.BundleName, storage.ConnectToBucket, getReadWriter, fs, st.NewClient); err != nil {
			errMessage := fmt.Sprintf("Error while uploading zip file %s to bucket %s", destFilePathPrefix+".zip", s.ResultBucket)
			s.oteLogger.LogMessageToConsole(fmt.Sprintf(errMessage, " Error: ", err))
			failureMsgs = append(failureMsgs, errMessage)
			s.oteLogger.LogUsageError(usagemetrics.SupportBundleUploadFailure)
		} else {
			s.bundleUploaded = true
			msg := fmt.Sprintf("Bundle uploaded to bucket %s, path: %s", s.ResultBucket, fmt.Sprintf("gs://%s/%s/%s.zip", s.ResultBucket, s.Name(), s.BundleName))
			if len(successMsgs) > 0 {
				successMsgs[len(successMsgs)-1] = msg
			} else {
				successMsgs = append(successMsgs, msg)
			}
			// removing the destination directory after zip file is created.
			if err := s.removeDestinationFolder(ctx, destFilesPath, fs); err != nil {
				errMessage := fmt.Sprintf("Error while removing destination folder %s", destFilesPath)
				s.oteLogger.LogMessageToConsole(fmt.Sprintf(errMessage, " Error: ", err))
				failureMsgs = append(failureMsgs, errMessage)
			}
		}
	} else {
		s.oteLogger.LogUsageAction(usagemetrics.SupportBundleLocalCollection)
	}

	// Rotate out old support bundles so we don't fill the file system.
	if err := s.rotateOldBundles(ctx, destFilePathPrefix, fs); err != nil {
		errMessage := fmt.Sprintf("Error while rotating old support bundles: %s", err.Error())
		failureMsgs = append(failureMsgs, errMessage)
	}

	if s.PacemakerDiagnosis {
		// collect pacemaker reports using OS Specific commands
		pacemakerFilesDir := fmt.Sprintf("%spacemaker-%s", destFilePathPrefix, time.Now().UTC().String()[:16])
		pacemakerFilesDir = strings.ReplaceAll(pacemakerFilesDir, " ", "-")
		pacemakerFilesDir = strings.ReplaceAll(pacemakerFilesDir, ":", "-")
		err := s.pacemakerLogs(ctx, pacemakerFilesDir, exec, fs)
		if err != nil {
			errMessage := "Error while collecting pacemaker logs"
			s.oteLogger.LogErrorToFileAndConsole(ctx, errMessage, err)
			failureMsgs = append(failureMsgs, errMessage)
		} else {
			msg := fmt.Sprintf("Pacemaker logs are collected and sent to directory %s", pacemakerFilesDir)
			s.oteLogger.LogMessageToFileAndConsole(ctx, msg)
			successMsgs = append(successMsgs, msg)
		}
	}

	messages := fmt.Sprintf("Success:\n%s\n--------------------------------------------\nError(s):\n%s", strings.Join(successMsgs, "\n"), strings.Join(failureMsgs, "\n"))
	if s.bundleUploaded {
		return messages, subcommands.ExitSuccess
	}
	return messages, subcommands.ExitFailure
}

// uploadZip uploads the zip file to the bucket provided.
func (s *SupportBundle) uploadZip(ctx context.Context, destFilesPath, bundleName string, ctb storage.BucketConnector, grw getReaderWriter, fs filesystem.FileSystem, client storage.Client) error {
	s.oteLogger.LogMessageToConsole(fmt.Sprintf("Uploading bundle %s to bucket %s", destFilesPath, s.ResultBucket))
	f, err := fs.Open(destFilesPath)
	if err != nil {
		return err
	}
	defer f.Close()

	fileInfo, err := fs.Stat(destFilesPath)
	if err != nil {
		return err
	}

	connectParams := &storage.ConnectParameters{
		StorageClient:    client,
		BucketName:       s.ResultBucket,
		UserAgentSuffix:  "Support Bundle",
		VerifyConnection: true,
		UserAgent:        configuration.StorageAgentName(),
	}
	bucketHandle, ok := ctb(ctx, connectParams)
	if !ok {
		err := errors.New("error establishing connection to bucket, please check the logs")
		return err
	}

	objectName := fmt.Sprintf("%s/%s.zip", s.Name(), bundleName)
	fileSize := fileInfo.Size()
	readWriter := storage.ReadWriter{
		Reader:       f,
		Copier:       io.Copy,
		BucketHandle: bucketHandle,
		BucketName:   s.ResultBucket,
		ObjectName:   objectName,
		TotalBytes:   fileSize,
		VerifyUpload: true,
	}

	rw := grw(readWriter)
	var bytesWritten int64
	if bytesWritten, err = rw.Upload(ctx); err != nil {
		return err
	}
	log.CtxLogger(ctx).Infow("File uploaded", "bucket", s.ResultBucket, "bytesWritten", bytesWritten, "fileSize", fileSize)
	s.oteLogger.LogMessageToConsole(fmt.Sprintf("Bundle uploaded to bucket %s", s.ResultBucket))
	return nil
}

// isPublicIP checks if an IP address is public.
func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	return !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !ip.IsLinkLocalMulticast() && !ip.IsUnspecified()
}

// anonymizeFile anonymizes public IPs in a given file.
func (s *SupportBundle) anonymizeFile(ctx context.Context, filePath string, fs filesystem.FileSystem) error {
	if !(strings.Contains(filePath, "messages") || strings.Contains(filePath, "pacemaker")) {
		return nil
	}
	content, err := fs.ReadFile(filePath)
	if err != nil {
		return err
	}
	originalContent := string(content)

	modifiedContent := ipRegex.ReplaceAllStringFunc(originalContent, func(ipStr string) string {
		ip := net.ParseIP(ipStr)
		if ip != nil && isPublicIP(ip) {
			s.oteLogger.LogMessageToFileAndConsole(ctx, fmt.Sprintf("Masking public IP: %s in file: %s", ipStr, filePath))
			return "[REDACTED_IP]"
		}
		return ipStr
	})

	if modifiedContent != originalContent {
		info, err := fs.Stat(filePath)
		if err != nil {
			return err
		}
		f, err := fs.OpenFile(filePath, os.O_WRONLY|os.O_TRUNC, info.Mode())
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = fs.WriteStringToFile(f, modifiedContent)
		return err
	}
	return nil
}

// copySanitizedAgentConfig reads configuration.json, masks sensitive fields via
// configuration.ConfigToPrint, and writes the sanitized JSON into the bundle.
// It fails closed on read, empty, or parse errors rather than copying raw
// unparsed contents that could still contain plaintext credentials.
func copySanitizedAgentConfig(src, dst string, fs filesystem.FileSystem) error {
	content, err := fs.ReadFile(src)
	if err != nil {
		return err
	}
	if len(content) == 0 {
		return fmt.Errorf("configuration file %q is empty", src)
	}
	cfg := &configurationpb.Configuration{}
	if err := protojson.Unmarshal(content, cfg); err != nil {
		return err
	}
	sanitized, err := protojson.MarshalOptions{
		Multiline:     true,
		UseProtoNames: true,
	}.Marshal(configuration.ConfigToPrint(cfg))
	if err != nil {
		return err
	}
	if err := fs.MkdirAll(path.Dir(dst), 0700); err != nil {
		return err
	}
	dstFD, err := fs.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer dstFD.Close()
	_, err = fs.WriteStringToFile(dstFD, string(sanitized))
	return err
}

func copyFile(src, dst string, fs filesystem.FileSystem) error {
	var err error
	var srcFD, dstFD *os.File

	destFolder := path.Dir(dst)

	if err := fs.MkdirAll(destFolder, 0700); err != nil {
		return err
	}
	if srcFD, err = fs.Open(src); err != nil {
		return err
	}
	defer srcFD.Close()

	if dstFD, err = fs.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600); err != nil {
		return err
	}
	defer dstFD.Close()

	if _, err = fs.Copy(dstFD, srcFD); err != nil {
		return err
	}
	return nil
}

func zipSource(source, target string, fs filesystem.FileSystem, z zipper.Zipper) error {
	// Creating zip at a temporary location in the bundle parent directory to
	// prevent a blank zip file from being created in the final bundle and avoid
	// cross-device rename errors when a custom support bundle path is used.
	tempZip := path.Join(path.Dir(source), fmt.Sprintf("tmp-%s.zip", path.Base(source)))
	f, err := fs.OpenFile(tempZip, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	writer := z.NewWriter(f)
	if err := fs.WalkAndZip(source, z, writer); err != nil {
		_ = z.Close(writer)
		_ = f.Close()
		fs.RemoveAll(tempZip)
		return err
	}
	// Close the zip writer and backing file before renaming so the central
	// directory is flushed and write/close errors are not silently dropped.
	if err := z.Close(writer); err != nil {
		_ = f.Close()
		fs.RemoveAll(tempZip)
		return err
	}
	if err := f.Close(); err != nil {
		fs.RemoveAll(tempZip)
		return err
	}
	if err := fs.Rename(tempZip, target); err != nil {
		fs.RemoveAll(tempZip)
		return err
	}
	return nil
}

func (s *SupportBundle) isRoot() bool {
	if s.geteuid != nil {
		return s.geteuid() == 0
	}
	return os.Geteuid() == 0
}

// confinedSubpath joins subPath under destFilesPath and rejects any path that escapes destFilesPath.
func confinedSubpath(destFilesPath, subPath string) (string, error) {
	if subPath == "" || strings.ContainsRune(subPath, 0) || strings.Contains(subPath, `\`) {
		return "", fmt.Errorf("invalid bundle subpath %q", subPath)
	}
	base := path.Clean(destFilesPath)
	joined := path.Join(base, subPath)
	prefix := base + "/"
	if base == "/" {
		prefix = "/"
	}
	if joined == base || !strings.HasPrefix(joined, prefix) {
		return "", fmt.Errorf("bundle destination %q escapes staging directory %q", joined, base)
	}
	return joined, nil
}

// confinedBundleFile ensures fileName is a single path segment without directory traversal before
// joining it directly under destFilesPath.
func confinedBundleFile(destFilesPath, fileName string) (string, error) {
	if fileName == "" || fileName == "." || fileName == ".." || strings.ContainsAny(fileName, `/\`) || strings.ContainsRune(fileName, 0) {
		return "", fmt.Errorf("invalid bundle output file name %q", fileName)
	}
	return confinedSubpath(destFilesPath, fileName)
}

// isValidBackintParamPath validates paths read from <sid>adm-writable global.ini so they are clean
// Unix absolute paths outside virtual/device filesystems.
func isValidBackintParamPath(p string) bool {
	if p == "" || !strings.HasPrefix(p, "/") || strings.Contains(p, `\`) || strings.ContainsRune(p, 0) {
		return false
	}
	if p != path.Clean(p) || p == "/" || p == linuxConfigFilePath {
		return false
	}
	for _, disallowed := range []string{"/proc", "/sys", "/dev", "/root"} {
		if p == disallowed || strings.HasPrefix(p, disallowed+"/") {
			return false
		}
	}
	return true
}

// readFileAsSIDAdmWithCmd reads a file in a child subprocess running under
// <sid>adm's OS credentials using executable (e.g. "head" or "tail") bounded to
// maxBytes so the root daemon never uses ambient root authority to read
// <sid>adm-nominated paths.
func readFileAsSIDAdmWithCmd(ctx context.Context, src, sid, executable, maxBytes string, exec commandlineexecutor.Execute) ([]byte, error) {
	if !sidRegex.MatchString(sid) {
		return nil, fmt.Errorf("invalid SID %q for reading file as <sid>adm", sid)
	}
	if exec == nil {
		return nil, errors.New("command executor is nil")
	}
	res := exec(ctx, commandlineexecutor.Params{
		User:       fmt.Sprintf("%sadm", strings.ToLower(sid)),
		Executable: executable,
		Args:       []string{"-c", maxBytes, "--", src},
		Timeout:    backintReadTimeoutSec,
	})
	if res.Error != nil {
		if stdErr := strings.TrimSpace(res.StdErr); stdErr != "" {
			return nil, fmt.Errorf("%w: %s", res.Error, stdErr)
		}
		return nil, res.Error
	}
	if res.ExitCode != 0 {
		if res.StdErr != "" {
			return nil, errors.New(res.StdErr)
		}
		return nil, fmt.Errorf("reading %s as %sadm exited with code %d", src, strings.ToLower(sid), res.ExitCode)
	}
	return []byte(res.StdOut), nil
}

// readFileAsSIDAdm reads a Backint parameter file in a child subprocess running
// under <sid>adm's OS credentials.
func readFileAsSIDAdm(ctx context.Context, src, sid string, exec commandlineexecutor.Execute) ([]byte, error) {
	return readFileAsSIDAdmWithCmd(ctx, src, sid, "head", maxBackintParamFileBytes, exec)
}

func copyFileAsSIDAdmWithCmd(ctx context.Context, src, dst, sid, executable, maxBytes string, exec commandlineexecutor.Execute, fs filesystem.FileSystem) error {
	content, err := readFileAsSIDAdmWithCmd(ctx, src, sid, executable, maxBytes, exec)
	if err != nil {
		return err
	}
	if err := fs.MkdirAll(path.Dir(dst), 0700); err != nil {
		return err
	}
	dstFD, err := fs.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer dstFD.Close()
	_, err = fs.WriteStringToFile(dstFD, string(content))
	return err
}

// copyFileAsSIDAdm reads a Backint parameter file as <sid>adm and writes its
// contents into dst inside the bundle folder.
func copyFileAsSIDAdm(ctx context.Context, src, dst, sid string, exec commandlineexecutor.Execute, fs filesystem.FileSystem) error {
	return copyFileAsSIDAdmWithCmd(ctx, src, dst, sid, "head", maxBackintParamFileBytes, exec, fs)
}

// copyOTELogAsSIDAdm reads up to the most recent maxSIDAdmOTELogBytes of an OTE
// log file as <sid>adm and writes its contents into dst inside the bundle folder.
func copyOTELogAsSIDAdm(ctx context.Context, src, dst, sid string, exec commandlineexecutor.Execute, fs filesystem.FileSystem) error {
	return copyFileAsSIDAdmWithCmd(ctx, src, dst, sid, "tail", maxSIDAdmOTELogBytes, exec, fs)
}

func (s *SupportBundle) backintParameterFiles(ctx context.Context, globalPath, sid string, exec commandlineexecutor.Execute, fs filesystem.FileSystem) []string {
	globalINIPath := globalPath + globalINIFile
	res := []string{globalINIPath}

	var (
		content []byte
		err     error
	)
	if s.isRoot() {
		content, err = readFileAsSIDAdm(ctx, globalINIPath, sid, exec)
	} else {
		content, err = fs.ReadFile(globalINIPath)
	}
	if err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, "Error while reading file: "+globalINIPath, err)
		return nil
	}
	contentData := string(content)
	for _, rawLine := range strings.Split(contentData, "\n") {
		trimmedLine := strings.TrimSpace(rawLine)
		if trimmedLine == "" || strings.HasPrefix(trimmedLine, "#") || strings.HasPrefix(trimmedLine, ";") {
			continue
		}
		op := backupParameterFilesRegex.FindAllString(trimmedLine, -1)
		for _, match := range op {
			pathSplit := strings.Split(match, "=")
			if len(pathSplit) != 2 {
				msg := fmt.Sprintf("Unexpected output from global.ini content for %s", match)
				s.oteLogger.LogMessageToFileAndConsole(ctx, msg)
				continue
			}
			rfp := strings.TrimSpace(pathSplit[1])
			if !isValidBackintParamPath(rfp) {
				s.oteLogger.LogMessageToFileAndConsole(ctx, fmt.Sprintf("Skipping invalid backint parameter file path %s from global.ini.", rfp))
				continue
			}
			s.oteLogger.LogMessageToFileAndConsole(ctx, fmt.Sprintf("Adding file %s to collection.", rfp))
			res = append(res, rfp)
		}
	}
	return res
}

func (s *SupportBundle) fetchLogPaths(ctx context.Context, dirPath string, fs filesystem.FileSystem, matchFunc func(string) bool) []string {
	fds, err := fs.ReadDir(dirPath)
	if err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, "Error while reading directory: "+dirPath, err)
		return nil
	}

	var matchingFiles []os.FileInfo
	for _, fd := range fds {
		if fd.IsDir() {
			continue
		}
		if matchFunc(fd.Name()) {
			matchingFiles = append(matchingFiles, fd)
		}
	}

	if s.RecentOnly {
		sort.Slice(matchingFiles, func(i, j int) bool {
			return matchingFiles[i].ModTime().After(matchingFiles[j].ModTime())
		})
		if len(matchingFiles) > recentLogsCount {
			matchingFiles = matchingFiles[:recentLogsCount]
		}
	}

	var res []string
	for _, fd := range matchingFiles {
		filePath := path.Join(dirPath, fd.Name())
		s.oteLogger.LogMessageToFileAndConsole(ctx, fmt.Sprintf("Adding file %s to collection.", filePath))
		res = append(res, filePath)
	}
	return res
}

func (s *SupportBundle) nameServerTracesAndBackupLogs(ctx context.Context, hanaPaths []string, sid string, fs filesystem.FileSystem) []string {
	var res []string
	for _, hanaPath := range hanaPaths {
		tracePath := fmt.Sprintf("%s/trace", hanaPath)
		res = append(res, s.fetchLogPaths(ctx, tracePath, fs, matchNameServerTraceAndBackup)...)
	}
	return res
}

func (s *SupportBundle) tenantDBNameServerTracesAndBackupLogs(ctx context.Context, hanaPaths []string, tenantSid string, fs filesystem.FileSystem) []string {
	var res []string
	for _, hanaPath := range hanaPaths {
		tracePath := fmt.Sprintf("%s/trace/DB_%s", hanaPath, tenantSid)
		res = append(res, s.fetchLogPaths(ctx, tracePath, fs, matchNameServerTraceAndBackup)...)
	}
	return res
}

func (s *SupportBundle) dotFiles(ctx context.Context, hanaPaths []string, fs filesystem.FileSystem) []string {
	var res []string
	for _, hanaPath := range hanaPaths {
		tracePath := fmt.Sprintf("%s/trace", hanaPath)
		res = append(res, s.fetchLogPaths(ctx, tracePath, fs, dotFilesRegex.MatchString)...)
	}
	return res
}

func matchNameServerTraceAndBackup(name string) bool {
	return nameServerTraceRegex.MatchString(name) ||
		indexServerRegex.MatchString(name) ||
		backupLogRegex.MatchString(name) ||
		backintLogRegex.MatchString(name) ||
		rteDumpRegex.MatchString(name)
}

// backintLogs returns the list of backint logs to be collected.
func (s *SupportBundle) backintLogs(ctx context.Context, globalPath, sid string, fs filesystem.FileSystem) []string {
	res := []string{}
	fds, err := fs.ReadDir(globalPath + backintGCSPath)
	if err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, "Error while reading directory: "+globalPath+backintGCSPath, err)
		return nil
	}
	for _, fd := range fds {
		if fd.IsDir() {
			continue
		}
		switch fd.Name() {
		case "installation.log", "logs", "VERSION.txt", "logging.properties":
			res = append(res, path.Join(globalPath, backintGCSPath, fd.Name()))
		}
	}
	return res
}

// agentOTELogFiles returns the list of agent OTE log files to be collected.
func (s *SupportBundle) agentOTELogFiles(ctx context.Context, agentOTEFilesPath string, fu filesystem.FileSystem) []string {
	res := []string{}
	fds, err := fu.ReadDir(agentOTEFilesPath)
	if err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, "Error while reading directory: "+agentOTEFilesPath, err)
		return res
	}
	for _, fd := range fds {
		res = append(res, path.Join(agentOTEFilesPath, fd.Name()))
	}
	return res
}

// sidAdmOTELogFiles enumerates regular OTE log files from <sid>adm's per-user
// state directory in a subprocess running under <sid>adm's credentials so root
// never traverses <sid>adm-controlled paths with ambient root authority.
func (s *SupportBundle) sidAdmOTELogFiles(ctx context.Context, sid string, exec commandlineexecutor.Execute) []string {
	if !sidRegex.MatchString(sid) || exec == nil {
		return nil
	}
	username := strings.ToLower(sid) + "adm"
	lookup := s.lookupUser
	if lookup == nil {
		lookup = user.Lookup
	}
	homeDir := ""
	if u, err := lookup(username); err == nil && u != nil && u.HomeDir != "" {
		homeDir = u.HomeDir
	} else {
		// Under nocgo builds, os/user only parses /etc/passwd; fall back to
		// `getent passwd` so LDAP/SSSD/NSS <sid>adm accounts resolve.
		res := exec(ctx, commandlineexecutor.Params{
			Executable: "getent",
			Args:       []string{"passwd", username},
			Timeout:    backintReadTimeoutSec,
		})
		if res.Error == nil && res.ExitCode == 0 {
			for _, line := range strings.Split(res.StdOut, "\n") {
				fields := strings.Split(strings.TrimSpace(line), ":")
				if len(fields) >= 6 && fields[0] == username && fields[5] != "" {
					homeDir = fields[5]
					break
				}
			}
		}
	}
	if homeDir == "" {
		return nil
	}
	cleanHome := path.Clean(homeDir)
	if !strings.HasPrefix(cleanHome, "/") || cleanHome == "/" {
		return nil
	}
	// Omit trailing slash so `find -P` never follows a symlink at the directory itself.
	dir := cleanHome + "/.local/state/google-cloud-sap-agent"
	res := exec(ctx, commandlineexecutor.Params{
		User:       fmt.Sprintf("%sadm", strings.ToLower(sid)),
		Executable: "find",
		Args:       []string{"-P", dir, "-maxdepth", "1", "-type", "f", "-name", "*.log*"},
		Timeout:    backintReadTimeoutSec,
	})
	if res.Error != nil || res.ExitCode != 0 {
		if !strings.Contains(res.StdErr, "No such file or directory") {
			s.oteLogger.LogErrorToFileAndConsole(ctx, "Error while reading directory: "+dir, fmt.Errorf("exit=%d err=%v stderr=%s", res.ExitCode, res.Error, strings.TrimSpace(res.StdErr)))
		}
		return nil
	}
	var resPaths []string
	for _, line := range strings.Split(res.StdOut, "\n") {
		p := strings.TrimSpace(line)
		if p == "" || strings.ContainsRune(p, 0) || strings.Contains(p, `\`) {
			continue
		}
		if !strings.HasPrefix(p, dir+"/") || path.Dir(p) != dir || path.Clean(p) != p {
			continue
		}
		resPaths = append(resPaths, p)
	}
	sort.Strings(resPaths)
	if len(resPaths) > maxSIDAdmOTELogFiles {
		s.oteLogger.LogMessageToFileAndConsole(ctx, fmt.Sprintf("Found %d OTE log files in %s; capping collection to %d files.", len(resPaths), dir, maxSIDAdmOTELogFiles))
		resPaths = resPaths[:maxSIDAdmOTELogFiles]
	}
	return resPaths
}

func (s *SupportBundle) agentLogFiles(ctx context.Context, linuxLogFilesPath string, fu filesystem.FileSystem) []string {
	res := []string{}
	fds, err := fu.ReadDir(linuxLogFilesPath)
	if err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, "Error while reading directory: "+linuxLogFilesPath, err)
		return res
	}
	for _, fd := range fds {
		if fd.IsDir() {
			continue
		}
		if strings.Contains(fd.Name(), "google-cloud-sap-agent") {
			res = append(res, path.Join(linuxLogFilesPath, fd.Name()))
		}
	}
	return res
}

// pacemakerLogFiles returns the list of pacemaker log files to be collected.
func (s *SupportBundle) pacemakerLogFiles(ctx context.Context, linuxLogFilesPath string, fu filesystem.FileSystem) []string {
	pacemakerFolderPath := path.Join(linuxLogFilesPath, "pacemaker")
	return s.fetchLogPaths(ctx, pacemakerFolderPath, fu, func(name string) bool {
		return strings.Contains(name, "pacemaker.log")
	})
}

// extractJournalCTLLogs extracts the journalctl logs for google-cloud-sap-agent.
func (s *SupportBundle) extractJournalCTLLogs(ctx context.Context, destFilesPath, hostname string, exec commandlineexecutor.Execute, fu filesystem.FileSystem) bool {
	s.oteLogger.LogMessageToFileAndConsole(ctx, "Extracting journal CTL logs...")
	var hasErrors bool
	p := commandlineexecutor.Params{
		Executable:  "bash",
		ArgsToSplit: "-c 'journalctl | grep google-cloud-sap-agent'",
	}
	if err := s.execAndWriteToFile(ctx, destFilesPath, hostname, exec, p, journalCTLLogs, fu); err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, "Error while executing command: journalctl | grep google-cloud-sap-agent", err)
		hasErrors = true
	}
	return hasErrors
}

// copies /var/log/messages file to the support bundle. It returns true if there is an error.
func (s *SupportBundle) copyVarLogMessagesToBundle(ctx context.Context, destFilesPath, hostname string, fu filesystem.FileSystem) bool {
	s.oteLogger.LogMessageToFileAndConsole(ctx, "Copying /var/log/messages file to the support bundle...")
	logFile := fmt.Sprintf("%smessages", linuxLogFilesPath)
	srcFile, err := fu.Open(logFile)
	if err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, fmt.Sprintf("Error while opening file: %s", logFile), err)
		return true
	}
	defer srcFile.Close()
	destFilePath, err := confinedBundleFile(destFilesPath, hostname+varLogMessagesFile)
	if err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, "Invalid destination path for /var/log/messages", err)
		return true
	}
	destFile, err := fu.OpenFile(destFilePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, fmt.Sprintf("Error while opening file: %s", destFilePath), err)
		return true
	}
	defer destFile.Close()
	if _, err := fu.Copy(destFile, srcFile); err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, "Error while copying file: /var/log/messages", err)
		return true
	}
	return false
}

// collectMessagesLogs collects the messages including rolled over messages file paths.
func (s *SupportBundle) collectMessagesLogs(ctx context.Context, logFilesPath string, fu filesystem.FileSystem) []string {
	s.oteLogger.LogMessageToFileAndConsole(ctx, "Collecting /var/log/messages files...")
	return s.fetchLogPaths(ctx, logFilesPath, fu, func(name string) bool {
		return strings.Contains(name, "messages")
	})
}

// extractSystemDBErrors extracts the errors from system DB backup logs.
func (s *SupportBundle) extractSystemDBErrors(ctx context.Context, destFilesPath, hostname string, hanaPaths []string, exec commandlineexecutor.Execute, fu filesystem.FileSystem) bool {
	s.oteLogger.LogMessageToFileAndConsole(ctx, "Extracting errors from System DB files...")
	var hasErrors bool
	for _, hanaPath := range hanaPaths {
		backupLogPath := fmt.Sprintf("%s/trace/backup.log", hanaPath)
		p := commandlineexecutor.Params{
			Executable: "grep",
			Args:       []string{"-w", "ERROR", "--", backupLogPath},
		}
		s.oteLogger.LogMessageToFileAndConsole(ctx, "Executing command: grep -w ERROR "+backupLogPath)
		if err := s.execAndWriteToFile(ctx, destFilesPath, hostname, exec, p, systemDBErrorsFile, fu); err != nil && !errors.Is(err, os.ErrNotExist) {
			hasErrors = true
		}
	}
	return hasErrors
}

// extractTenantDBErrors extracts the errors from tenant DB backup logs.
func (s *SupportBundle) extractTenantDBErrors(ctx context.Context, destFilesPath, tenantSID, hostname string, hanaPaths []string, exec commandlineexecutor.Execute, fu filesystem.FileSystem) bool {
	s.oteLogger.LogMessageToFileAndConsole(ctx, "Extracting errors from TenantDB files...")
	var hasErrors bool
	for _, hanaPath := range hanaPaths {
		filePath := fmt.Sprintf("%s/trace/DB_%s/backup.log", hanaPath, tenantSID)
		p := commandlineexecutor.Params{
			Executable: "grep",
			Args:       []string{"-w", "ERROR", "--", filePath},
		}
		s.oteLogger.LogMessageToFileAndConsole(ctx, "Executing command: grep -w ERROR"+filePath)
		if err := s.execAndWriteToFile(ctx, destFilesPath, hostname, exec, p, tenantDBErrorsFile, fu); err != nil && !errors.Is(err, os.ErrNotExist) {
			hasErrors = true
		}
	}
	return hasErrors
}

// extractBackintErrors extracts the errors from backint logs.
func (s *SupportBundle) extractBackintErrors(ctx context.Context, destFilesPath, globalPath, hostname string, exec commandlineexecutor.Execute, fu filesystem.FileSystem) bool {
	s.oteLogger.LogMessageToFileAndConsole(ctx, "Extracting errors from Backint logs...")
	fds, err := fu.ReadDir(globalPath + backintGCSPath + "/logs")
	if err != nil {
		return true
	}
	var hasErrors bool
	for _, fd := range fds {
		logFilePath := fmt.Sprintf("%s%s/logs/%s", globalPath, backintGCSPath, fd.Name())
		p := commandlineexecutor.Params{
			Executable: "grep",
			Args:       []string{"-w", "SEVERE", "--", logFilePath},
		}
		s.oteLogger.LogMessageToFileAndConsole(ctx, "Executing command: grep -w SEVERE"+logFilePath)
		if err := s.execAndWriteToFile(ctx, destFilesPath, hostname, exec, p, backintErrorsFile, fu); err != nil {
			hasErrors = true
		}
	}
	return hasErrors
}

// extractHANAVersion extracts the HANA version from the sap env.
func (s *SupportBundle) extractHANAVersion(ctx context.Context, destFilesPath, sid, hostname string, exec commandlineexecutor.Execute, fu filesystem.FileSystem) bool {
	if !sidRegex.MatchString(sid) {
		s.oteLogger.LogErrorToFileAndConsole(ctx, "Invalid SID while extracting HANA version", fmt.Errorf("invalid SID %q", sid))
		return true
	}
	params := commandlineexecutor.Params{
		User:       fmt.Sprintf("%sadm", strings.ToLower(sid)),
		Executable: "bash",
		Args:       []string{"-c", `source "/usr/sap/$1/home/.sapenv.sh" && /usr/sap/"$1"/*/HDB version`, "_", sid},
	}
	s.oteLogger.LogMessageToFileAndConsole(ctx, "Executing command: bash -c 'HDB version'")
	err := s.execAndWriteToFile(ctx, destFilesPath, hostname, exec, params, hanaVersionFile, fu)
	if err != nil {
		return true
	}
	return false
}

// execAndWriteToFile executes the command and writes the output to the file.
func (s *SupportBundle) execAndWriteToFile(ctx context.Context, destFilesPath, hostname string, exec commandlineexecutor.Execute, params commandlineexecutor.Params, opFile string, fu filesystem.FileSystem) error {
	destFilePath, err := confinedBundleFile(destFilesPath, hostname+opFile)
	if err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, "Invalid destination file path", err)
		return err
	}
	res := exec(ctx, params)
	if res.ExitCode != 0 && res.StdErr != "" {
		// "No such file or directory" is an expected error when a log file does not exist, so we can ignore it.
		if strings.Contains(res.StdErr, "No such file or directory") {
			return nil
		}
		err := errors.New(res.StdErr)
		s.oteLogger.LogErrorToFileAndConsole(ctx, "Error while executing command", err)
		return err
	}
	f, err := fu.OpenFile(destFilePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, "Error while opening the file", err)
		return err
	}
	defer f.Close()
	if _, err := fu.WriteStringToFile(f, res.StdOut); err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, "Error while writing to the file", err)
		return err
	}
	return nil
}

// pacemakerLogs collects the pacemaker logs.
func (s *SupportBundle) pacemakerLogs(ctx context.Context, destFilesPath string, exec commandlineexecutor.Execute, fs filesystem.FileSystem) error {
	rhelParams := commandlineexecutor.Params{
		Executable:  "grep",
		ArgsToSplit: "-qE rhel /etc/os-release",
	}
	if val := s.checkForLinuxOSType(ctx, exec, rhelParams); val {
		if err := s.rhelPacemakerLogs(ctx, exec, destFilesPath, fs); err != nil {
			return err
		}
		return nil
	}
	slesParams := commandlineexecutor.Params{
		Executable:  "grep",
		ArgsToSplit: "-qE SLES /etc/os-release",
	}
	if val := s.checkForLinuxOSType(ctx, exec, slesParams); val {
		if err := s.slesPacemakerLogs(ctx, exec, destFilesPath, fs); err != nil {
			return err
		}
		return nil
	}
	return errors.New("incompatible os type for collecting pacemaker logs")
}

// checkForLinuxOSType checks if the OS type is RHEL or SLES.
func (s *SupportBundle) checkForLinuxOSType(ctx context.Context, exec commandlineexecutor.Execute, p commandlineexecutor.Params) bool {
	res := exec(ctx, p)
	return res.ExitCode == 0
}

// slesPacemakerLogs collects the pacemaker logs for SLES OS type.
func (s *SupportBundle) slesPacemakerLogs(ctx context.Context, exec commandlineexecutor.Execute, destFilesPath string, fu filesystem.FileSystem) error {
	// time.Now().UTC() returns current time UTC format with milliseconds precision,
	// we only need it till first 16 characters to satisfy the hb_report and crm_report command
	to := time.Now().UTC().String()[:16]
	from := time.Now().UTC().AddDate(0, 0, -3).String()[:16]
	if err := fu.MkdirAll(destFilesPath, 0700); err != nil {
		return err
	}
	s.oteLogger.LogMessageToFileAndConsole(ctx, "Collecting hb_report...")
	res := exec(ctx, commandlineexecutor.Params{
		Executable:  "hb_report",
		ArgsToSplit: fmt.Sprintf("-S -f %s -t %s %s", from[:10], to[:10], destFilesPath+"/report"),
		Timeout:     3600,
	})
	if res.ExitCode != 0 {
		s.oteLogger.LogMessageToFileAndConsole(ctx, "Collecting crm_report...")
		res := exec(ctx, commandlineexecutor.Params{
			Executable:  "crm_report",
			ArgsToSplit: fmt.Sprintf("-S -f %s -t %s %s", from[:10], to[:10], destFilesPath+"/report"),
			Timeout:     3600,
		})
		if res.ExitCode != 0 {
			return errors.New(res.StdErr)
		}
	}
	s.oteLogger.LogMessageToFileAndConsole(ctx, "Collecting supportconfig...")
	res = exec(ctx, commandlineexecutor.Params{
		Executable:  "supportconfig",
		ArgsToSplit: fmt.Sprintf("-bl -R %s", destFilesPath),
		Timeout:     3600,
	})
	if res.ExitCode != 0 {
		return errors.New(res.StdErr)
	}
	if s.MaskIPs {
		return s.maskIPsFromFiles(ctx, destFilesPath, fu)
	}
	return nil
}

// rhelPacemakerLogs collects the pacemaker logs for RHEL OS type.
func (s *SupportBundle) rhelPacemakerLogs(ctx context.Context, exec commandlineexecutor.Execute, destFilesPath string, fu filesystem.FileSystem) error {
	s.oteLogger.LogMessageToFileAndConsole(ctx, "Collecting sosreport...")
	p := commandlineexecutor.Params{
		Executable:  "sosreport",
		ArgsToSplit: fmt.Sprintf("--batch --tmp-dir %s", destFilesPath),
		Timeout:     3600,
	}
	if err := fu.MkdirAll(destFilesPath, 0700); err != nil {
		return err
	}
	res := exec(ctx, p)
	if res.ExitCode != 0 && res.StdErr != "" {
		s.oteLogger.LogErrorToFileAndConsole(ctx, fmt.Sprintf("Error while executing command %s", p.Executable), errors.New(res.StdErr))
		// if sosreport is unsuccessful in collecting pacemaker data, we will fallback to crm_report
		from := time.Now().UTC().AddDate(0, 0, -3).String()[:16]
		to := time.Now().UTC().String()[:16]
		s.oteLogger.LogMessageToFileAndConsole(ctx, "Collecting crm_report...")
		crmRes := exec(ctx, commandlineexecutor.Params{
			Executable:  "crm_report",
			ArgsToSplit: fmt.Sprintf("-S -f '%s' -t '%s' --dest %s", from, to, destFilesPath+"/report"),
			Timeout:     3600,
		})
		if crmRes.ExitCode != 0 {
			return errors.New(crmRes.StdErr)
		}
	}
	if s.MaskIPs {
		return s.maskIPsFromFiles(ctx, destFilesPath, fu)
	}
	return nil
}

// fetchPackageInfo collects the information about various packages installed on the VM.
func (s *SupportBundle) fetchPackageInfo(ctx context.Context, destFilesPath, hostname string, exec commandlineexecutor.Execute, fu filesystem.FileSystem) error {
	s.oteLogger.LogMessageToFileAndConsole(ctx, "Collecting package info...")
	p := commandlineexecutor.Params{
		Executable:  "sudo",
		ArgsToSplit: "rpm -qa",
	}
	return s.execAndWriteToFile(ctx, destFilesPath, hostname, exec, p, "packages.txt", fu)
}

func (s *SupportBundle) fetchOSProcesses(ctx context.Context, destFilesPath, hostname string, exec commandlineexecutor.Execute, fu filesystem.FileSystem) error {
	s.oteLogger.LogMessageToFileAndConsole(ctx, "Collecting OS processes...")
	p := commandlineexecutor.Params{
		Executable:  "sudo",
		ArgsToSplit: "ps aux",
	}
	return s.execAndWriteToFile(ctx, destFilesPath, hostname, exec, p, "processes.txt", fu)
}

func (s *SupportBundle) fetchSystemDServices(ctx context.Context, destFilesPath, hostname string, exec commandlineexecutor.Execute, fu filesystem.FileSystem) error {
	s.oteLogger.LogMessageToFileAndConsole(ctx, "Collecting systemd services...")
	p := commandlineexecutor.Params{
		Executable:  "sudo",
		ArgsToSplit: "systemctl list-units --type=service",
	}
	return s.execAndWriteToFile(ctx, destFilesPath, hostname, exec, p, "systemd_services.txt", fu)
}

// collectSapDiscovery collects the SAP Discovery logs from cloud logging.
func (s *SupportBundle) collectSapDiscovery(ctx context.Context, baseURL, destFilePathPrefix string, cp *ipb.CloudProperties, fs filesystem.FileSystem) (err error) {
	// Read from cloud logging
	logName := "log_id(google-cloud-sap-agent)"
	resourceTypeFilter := "(resource.type=generic_node OR resource.type=gce_instance OR resource.type=aws_ec2_instance OR resource.type=baremetalsolution.googleapis.com/Instance)"
	resourceIDFilter := fmt.Sprintf("resource.labels.instance_id=\"%s\"", cp.GetInstanceId())
	resourceFilter := fmt.Sprintf("%s AND %s", resourceTypeFilter, resourceIDFilter)
	sapDiscoverFilter := "jsonPayload.type=\"SapDiscovery\""
	timestampFilter := fmt.Sprintf("timestamp>=\"%s\"", time.Now().Add(-24*time.Hour).Format(time.RFC3339))

	filter := fmt.Sprintf("%s AND %s AND %s AND %s", logName, resourceFilter, sapDiscoverFilter, timestampFilter)

	request := CloudLoggingRequest{
		ResourceNames: []string{fmt.Sprintf("projects/%s", cp.GetProjectId())},
		Filter:        filter,
		OrderBy:       "timestamp desc",
		PageSize:      1,
	}
	bodyBytes, err := s.queryCloudLogging(ctx, request, baseURL)
	if err != nil {
		return err
	}
	var entriesResponse DiscEntriesResponse
	err = json.Unmarshal(bodyBytes, &entriesResponse)
	if err != nil {
		return fmt.Errorf("failed to unmarshal JSON: %v", err)
	}

	var entry DiscEntry
	if len(entriesResponse.Entries) == 0 {
		s.oteLogger.LogMessageToFileAndConsole(ctx, "No entries found, could not discover SAP Landscape configuration")
		return fmt.Errorf("no entries found, could not discover SAP Landscape configuration")
	}
	entry = entriesResponse.Entries[0]
	discovery := entry.JSONPayload.Discovery

	filePath := fmt.Sprintf("%s/%s", destFilePathPrefix, sapDiscoveryFile)
	f, err := fs.OpenFile(filePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		log.CtxLogger(ctx).Errorw("Error while creating file", "file", filePath, "err", err)
		return err
	}
	defer f.Close()

	_, err = f.Write([]byte(discovery))
	if err != nil {
		log.CtxLogger(ctx).Errorw("Error while writing to file", "file", filePath, "err", err)
		return err
	}
	return nil
}

func (s *SupportBundle) maskIPsFromFiles(ctx context.Context, dir string, fs filesystem.FileSystem) error {
	fds, err := fs.ReadDir(dir)
	if err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, fmt.Sprintf("Error while reading folder %s", dir), err)
		return err
	}

	for _, fd := range fds {
		if fd.IsDir() {
			continue
		}
		filePath := path.Join(dir, fd.Name())
		if err := s.anonymizeFile(ctx, filePath, fs); err != nil {
			s.oteLogger.LogErrorToFileAndConsole(ctx, fmt.Sprintf("Error while masking file %s", filePath), err)
			return err
		}
	}
	return nil
}

// queryCloudLogging queries the discovery logs from cloud logging using the given filter.
func (s *SupportBundle) queryCloudLogging(ctx context.Context, request CloudLoggingRequest, baseURL string) ([]byte, error) {
	jsonData, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to query cloud logging: %v", err)
	}
	data := []byte(string(jsonData))

	bodyBytes, err := s.rest.GetResponse(ctx, "POST", baseURL, data)
	if err != nil {
		return nil, fmt.Errorf("failed to query cloud logging: %v", err)
	}
	return bodyBytes, nil
}

// collectSapEvents collects the SAP events from cloud logging.
func (s *SupportBundle) collectSapEvents(ctx context.Context, baseURL, destFilePathPrefix string, cp *ipb.CloudProperties, fs filesystem.FileSystem, exec commandlineexecutor.Execute) (err error) {
	// Read from cloud logging
	s.oteLogger.LogMessageToFileAndConsole(ctx, "Collecting SAP events...")
	logName := "log_id(google-cloud-sap-agent)"
	resourceTypeFilter := "(resource.type=generic_node OR resource.type=gce_instance OR resource.type=aws_ec2_instance OR resource.type=baremetalsolution.googleapis.com/Instance)"
	resourceIDFilter := fmt.Sprintf("resource.labels.instance_id=\"%s\"", cp.GetInstanceId())
	resourceFilter := fmt.Sprintf("%s AND %s", resourceTypeFilter, resourceIDFilter)
	sapEventFilter := "jsonPayload.metricEvent=true"

	t, err := s.parseTimeInLocation(ctx, exec)
	if err != nil {
		return err
	}
	utcTime := t.UTC()
	endingTime := utcTime.Add(time.Duration(s.AfterDuration) * time.Second)
	startingTime := utcTime.Add(-time.Duration(s.BeforeDuration) * time.Second)
	timestampFilter := fmt.Sprintf("timestamp>=\"%s\" AND timestamp<\"%s\"", startingTime.Format(time.RFC3339), endingTime.Format(time.RFC3339))

	filter := fmt.Sprintf("%s AND %s AND %s AND %s", logName, resourceFilter, sapEventFilter, timestampFilter)

	var bodyBytes []byte
	request := CloudLoggingRequest{
		ResourceNames: []string{fmt.Sprintf("projects/%s", cp.GetProjectId())},
		Filter:        filter,
	}
	bodyBytes, err = s.queryCloudLogging(ctx, request, baseURL)
	if err != nil {
		return err
	}

	entriesMap := make(map[string][]Event)
	for {
		var entriesResponse EventsEntriesResponse
		err = json.Unmarshal(bodyBytes, &entriesResponse)
		if err != nil {
			return fmt.Errorf("failed to unmarshal JSON: %v", err)
		}
		for _, entry := range entriesResponse.Entries {
			var event Event
			event.Message = entry.JSONPayload.Message
			event.Metric = entry.JSONPayload.Metric
			event.CurrentValue = entry.JSONPayload.CurrentValue
			event.PreviousValue = entry.JSONPayload.PreviousValue
			event.Timestamp = entry.Timestamp
			event.PreviousLabels = entry.JSONPayload.PreviousLabels
			event.CurrentLabels = entry.JSONPayload.CurrentLabels

			message := strings.ReplaceAll(entry.JSONPayload.Message, " ", "_")
			if _, ok := entriesMap[message]; !ok {
				entriesMap[message] = []Event{}
			}
			entriesMap[message] = append(entriesMap[message], event)
		}

		nextPageToken := entriesResponse.NextPageToken
		if nextPageToken == "" {
			break
		}

		request.PageToken = nextPageToken
		bodyBytes, err = s.queryCloudLogging(ctx, request, baseURL)
		if err != nil {
			return err
		}
	}

	eventsFolderPath := path.Join(destFilePathPrefix, "sap_events")
	if err := fs.MkdirAll(eventsFolderPath, 0700); err != nil {
		return fmt.Errorf("failed to create %s events folder: %v", eventsFolderPath, err)
	}
	for message, events := range entriesMap {
		f, err := fs.OpenFile(fmt.Sprintf("%s/se_%s.json", eventsFolderPath, message), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
		if err != nil {
			return fmt.Errorf("failed to create %s file: %v", message, err)
		}
		defer f.Close()

		for _, event := range events {
			jsonData, err := json.MarshalIndent(event, "", "  ")
			if err != nil {
				return fmt.Errorf("failed to marshal JSON: %v", err)
			}
			_, err = f.Write(append(jsonData, []byte("\n")...))
			if err != nil {
				return fmt.Errorf("failed to write to file: %v", err)
			}
		}
	}

	return nil
}

// collectMetrics collects the metrics for the given metrics and metrics type.
func (s *SupportBundle) collectMetrics(ctx context.Context, metrics []string, destFilesPath, metricsType string, cp *ipb.CloudProperties, fs filesystem.FileSystem, exec commandlineexecutor.Execute) []string {
	var message, filePrefix, metricPrefix string
	switch {
	case metricsType == "hana_monitoring_metrics":
		message = "Collecting hana monitoring metrics..."
		filePrefix = "hm"
		metricPrefix = workloadMetricPrefix
	case metricsType == "process_metrics":
		message = "Collecting process metrics..."
		filePrefix = "pm"
		metricPrefix = workloadMetricPrefix
	case metricsType == "compute_metrics":
		message = "Collecting compute metrics..."
		filePrefix = "cm"
		metricPrefix = computeMetricPrefix
	default:
		return nil
	}
	s.oteLogger.LogMessageToFileAndConsole(ctx, message)

	var errMsgs []string
	var err error
	if err = s.getMetricsClients(ctx); err != nil {
		errMsgs = append(errMsgs, fmt.Sprintf("Failed to create Cloud Monitoring clients: %v", err))
		return errMsgs
	}

	metricsFolderPath := path.Join(destFilesPath, metricsType)
	if err := fs.MkdirAll(metricsFolderPath, 0700); err != nil {
		errMsgs = append(errMsgs, fmt.Sprintf("Failed to create %s metrics folder: %v", metricsType, err))
		return errMsgs
	}

	s.endingTimestamp, err = s.getEndingTimestampForMetrics(ctx, exec)
	if err != nil {
		errMsgs = append(errMsgs, fmt.Sprintf("Failed to get ending timestamp: %v", err))
		return errMsgs
	}

	for _, metric := range metrics {
		metricFileName := strings.ReplaceAll(metric, "/", "_")
		metric = path.Join(metricPrefix, metric)
		timeSeries, err := s.fetchTimeSeriesData(ctx, cp, metric)
		if err != nil {
			errMsgs = append(errMsgs, fmt.Sprintf("Failed to fetch time series data for metric %s: %v", metric, err))
			continue
		}
		if len(timeSeries) == 0 {
			log.CtxLogger(ctx).Infof("No time series data found for metric %s", metric)
			continue
		}

		f, err := fs.OpenFile(fmt.Sprintf("%s/%s_%s.json", metricsFolderPath, filePrefix, metricFileName), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
		if err != nil {
			errMsgs = append(errMsgs, fmt.Sprintf("Error while creating file: %v", err))
			continue
		}
		defer f.Close()

		jsonData, err := json.MarshalIndent(timeSeries, "", "  ")
		if err != nil {
			errMsgs = append(errMsgs, fmt.Sprintf("Error while marshaling JSON: %v", err))
			continue
		}
		_, err = f.Write(jsonData)
		if err != nil {
			errMsgs = append(errMsgs, fmt.Sprintf("Error while writing to file: %v", err))
			continue
		}
	}

	return errMsgs
}

// getEndingTimestampForMetrics returns the ending timestamp for the time interval for which the metrics are collected.
func (s *SupportBundle) getEndingTimestampForMetrics(ctx context.Context, exec commandlineexecutor.Execute) (string, error) {
	if s.endingTimestamp != "" {
		return s.endingTimestamp, nil
	}

	t, err := s.parseTimeInLocation(ctx, exec)
	if err != nil {
		return "", fmt.Errorf("failed to parse timestamp %s: %v", s.Timestamp, err)
	}

	utcTime := t.UTC()
	endingTime := utcTime.Add(time.Duration(s.AfterDuration) * time.Second)
	endingTimestamp := strings.ReplaceAll(endingTime.Format("2006-01-02 15:04"), "-", "/")

	return endingTimestamp, nil
}

// parseTimeInLocation parses the time in the system location.
func (s *SupportBundle) parseTimeInLocation(ctx context.Context, exec commandlineexecutor.Execute) (time.Time, error) {
	timezone, err := getTimezone(ctx, exec)
	if err != nil {
		s.oteLogger.LogMessageToFileAndConsole(ctx, fmt.Sprintf("Using UTC as timezone as failed to get timezone: %v", err))
		timezone = "UTC"
	}
	location, err := time.LoadLocation(timezone)
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to load location: %v", err)
	}
	t, err := time.ParseInLocation("2006-01-02 15:04:05", s.Timestamp, location)
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to parse timestamp %s: %v", s.Timestamp, err)
	}
	return t, nil
}

// getTimezone returns the timezone of the system.
func getTimezone(ctx context.Context, exec commandlineexecutor.Execute) (string, error) {
	p := commandlineexecutor.Params{
		Executable:  "sudo",
		ArgsToSplit: "timedatectl show -p Timezone",
	}
	res := exec(ctx, p)
	if res.ExitCode != 0 {
		return "", fmt.Errorf("failed to get timezone: %v", res.StdErr)
	}

	parts := strings.Split(strings.TrimSpace(res.StdOut), "=")
	if len(parts) != 2 {
		return "", fmt.Errorf("failed to get timezone: %v", res.StdErr)
	}

	return parts[1], nil
}

// getMetricsClients returns the clients for reading process metrics and hana monitoring metrics.
func (s *SupportBundle) getMetricsClients(ctx context.Context) error {
	if s.cmr != nil && s.mmc != nil {
		return nil
	}

	qc, err := s.createQueryClient(ctx)
	if err != nil {
		s.oteLogger.LogUsageError(usagemetrics.QueryClientCreateFailure)
		return err
	}
	cmr := &cloudmetricreader.CloudMetricReader{
		QueryClient: qc,
		BackOffs:    cloudmonitoring.NewDefaultBackOffIntervals(),
	}

	mmc, err := s.createMetricClient(ctx)
	if err != nil {
		s.oteLogger.LogUsageError(usagemetrics.MetricClientCreateFailure)
		return err
	}

	s.cmr = cmr
	s.mmc = mmc
	return nil
}

// fetchTimeSeriesData fetches the time series data for a given metric.
func (s *SupportBundle) fetchTimeSeriesData(ctx context.Context, cp *ipb.CloudProperties, metric string) ([]TimeSeries, error) {
	labelNames, err := s.fetchLabelDescriptors(ctx, cp, metric, "gce_instance")
	if err != nil {
		return nil, fmt.Errorf("failed to fetch label descriptors for metric %s: %v", metric, err)
	}

	totalDurationInMinutes := (s.AfterDuration + s.BeforeDuration) / 60
	query := fmt.Sprintf("fetch gce_instance | metric '%s' | filter (resource.instance_id = '%s') | within %dm, d'%s'", metric, cp.GetInstanceId(), totalDurationInMinutes, s.endingTimestamp)
	// TODO: - Fix deprecated mpb.QueryTimeSeriesRequest.
	req := &mpb.QueryTimeSeriesRequest{
		Name:  fmt.Sprintf("projects/%s", cp.GetProjectId()),
		Query: query,
	}
	data, err := cloudmonitoring.QueryTimeSeriesWithRetry(ctx, s.cmr.QueryClient, req, s.cmr.BackOffs)
	if err != nil {
		return nil, err
	}

	var timeSeries []TimeSeries
	for _, d := range data {
		labels := make(map[string]string)
		itr := 0
		for _, lv := range d.GetLabelValues() {
			if labelValue, err := getLabelValue(ctx, lv); err == nil {
				labels[labelNames[itr]] = labelValue
			}
			itr++
		}
		// Removing empty labels.
		for k, v := range labels {
			if v == "" {
				delete(labels, k)
			}
		}

		var values []Value
		for _, p := range d.GetPointData() {
			var currVal Value

			unixTimestamp := int64(p.GetTimeInterval().GetEndTime().GetSeconds())
			t := time.Unix(unixTimestamp, 0)
			currVal.Timestamp = t.Format("2006-01-02 15:04:05")

			for _, v := range p.GetValues() {
				if pv, err := getPointValue(ctx, v); err == nil {
					currVal.Values = append(currVal.Values, pv)
				}
			}
			values = append(values, currVal)
		}

		timeSeries = append(timeSeries, TimeSeries{
			Metric: metric,
			Labels: labels,
			Values: values,
		})

	}

	return timeSeries, nil
}

// getLabelValue returns the string representation of the label value.
func getLabelValue(ctx context.Context, lv *mrpb.LabelValue) (string, error) {
	switch lv.Value.(type) {
	case *mrpb.LabelValue_StringValue:
		return lv.GetStringValue(), nil
	case *mrpb.LabelValue_Int64Value:
		return fmt.Sprintf("%d", lv.GetInt64Value()), nil
	case *mrpb.LabelValue_BoolValue:
		return fmt.Sprintf("%t", lv.GetBoolValue()), nil
	default:
		return "", fmt.Errorf("unsupported label value type: %T", lv.Value)
	}
}

// getPointValue returns the string representation of the point value.
func getPointValue(ctx context.Context, v *cpb.TypedValue) (string, error) {
	switch tv := v.Value.(type) {
	case *cpb.TypedValue_Int64Value:
		return fmt.Sprintf("%d", tv.Int64Value), nil
	case *cpb.TypedValue_StringValue:
		return tv.StringValue, nil
	case *cpb.TypedValue_BoolValue:
		return fmt.Sprintf("%t", tv.BoolValue), nil
	case *cpb.TypedValue_DoubleValue:
		return fmt.Sprintf("%f", tv.DoubleValue), nil
	default:
		return "", fmt.Errorf("unsupported value type: %T", tv)
	}
}

// fetchLabelDescriptors fetches the label descriptors for the given metric and resource type.
func (s *SupportBundle) fetchLabelDescriptors(ctx context.Context, cp *ipb.CloudProperties, metricType, resourceType string) ([]string, error) {
	var labels []string
	rdReq := &mpb.GetMonitoredResourceDescriptorRequest{
		Name: fmt.Sprintf("projects/%s/monitoredResourceDescriptors/%s", cp.GetProjectId(), resourceType),
	}
	rd, err := s.mmc.GetMonitoredResourceDescriptor(ctx, rdReq)
	if err != nil {
		return nil, fmt.Errorf("failed to get monitored resource descriptor for %s: %v", resourceType, err)
	}
	for _, l := range rd.GetLabels() {
		labels = append(labels, l.GetKey())
	}

	mdReq := &mpb.GetMetricDescriptorRequest{
		Name: fmt.Sprintf("projects/%s/metricDescriptors/%s", cp.GetProjectId(), metricType),
	}
	md, err := s.mmc.GetMetricDescriptor(ctx, mdReq)
	if err != nil {
		return nil, fmt.Errorf("failed to get metric descriptor for %s: %v", metricType, err)
	}
	for _, l := range md.GetLabels() {
		labels = append(labels, l.GetKey())
	}

	return labels, nil
}

// newQueryClient abstracts the creation of a new Cloud Monitoring query client for testing purposes.
func (s *SupportBundle) newQueryClient(ctx context.Context) (cloudmonitoring.TimeSeriesQuerier, error) {
	mqc, err := monitoring.NewQueryClient(ctx)
	if err != nil {
		s.oteLogger.LogUsageError(usagemetrics.QueryClientCreateFailure)
		return nil, fmt.Errorf("failed to create Cloud Monitoring query client: %v", err)
	}

	return &cloudmetricreader.QueryClient{Client: mqc}, nil
}

// newMetricClient abstracts the creation of a new Cloud Monitoring metric client for testing purposes.
func (s *SupportBundle) newMetricClient(ctx context.Context) (cloudmonitoring.TimeSeriesDescriptorQuerier, error) {
	mmc, err := monitoring.NewMetricClient(ctx)
	if err != nil {
		s.oteLogger.LogUsageError(usagemetrics.MetricClientCreateFailure)
		return nil, fmt.Errorf("failed to create Cloud Monitoring metric client: %v", err)
	}

	return mmc, nil
}

func isValidHostname(hostname string) bool {
	return hostnameRegex.MatchString(hostname) && !strings.Contains(hostname, "..")
}

func isValidBundleName(bundleName string) bool {
	return bundleNameRegex.MatchString(bundleName) && !strings.Contains(bundleName, "..")
}

func (s *SupportBundle) validateSAPFields() []string {
	var errs []string
	if s.Sid != "" && !sidRegex.MatchString(s.Sid) {
		errs = append(errs, fmt.Sprintf("invalid SID %s, must be 3 alphanumeric characters starting with a letter", s.Sid))
	}
	if s.TenantSid != "" && !sidRegex.MatchString(s.TenantSid) {
		errs = append(errs, fmt.Sprintf("invalid tenant SID %s, must be 3 alphanumeric characters starting with a letter", s.TenantSid))
	}
	if s.Hostname != "" && !isValidHostname(s.Hostname) {
		errs = append(errs, fmt.Sprintf("invalid hostname %s", s.Hostname))
	}
	for _, nos := range s.instanceNumsAfterSplit {
		if !instanceNumRegex.MatchString(nos) {
			errs = append(errs, fmt.Sprintf("invalid instance number %s", nos))
		}
	}
	return errs
}

func (s *SupportBundle) validateParams() []string {
	var errs []string
	if s.BundleName != "" && !isValidBundleName(s.BundleName) {
		errs = append(errs, fmt.Sprintf("invalid bundle name %s", s.BundleName))
	}
	if s.AgentLogsOnly {
		if s.Hostname != "" && !isValidHostname(s.Hostname) {
			errs = append(errs, fmt.Sprintf("invalid hostname %s", s.Hostname))
		}
		return errs
	}
	if s.InstanceNums != "" {
		s.instanceNumsAfterSplit = strings.Split(s.InstanceNums, " ")
	}
	errs = append(errs, s.validateSAPFields()...)
	if s.Metrics && s.Timestamp == "" {
		s.Timestamp = time.Now().Format("2006-01-02 15:04:05")
	}
	if s.BeforeDuration == 0 {
		s.BeforeDuration = 3600
	}
	if s.AfterDuration == 0 {
		s.AfterDuration = 1800
	}

	s.rest = &rest.Rest{}
	s.rest.NewRest()

	s.createQueryClient = s.newQueryClient
	s.createMetricClient = s.newMetricClient

	return errs
}

func (s *SupportBundle) removeDestinationFolder(ctx context.Context, path string, fu filesystem.FileSystem) error {
	if err := fu.RemoveAll(path); err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, fmt.Sprintf("Error while removing folder %s", path), err)
		return err
	}
	return nil
}

func (s *SupportBundle) processDiscoveryData(ctx context.Context, baseURL, destFilesPath string, cp *ipb.CloudProperties, fs filesystem.FileSystem) error {
	s.oteLogger.LogMessageToFileAndConsole(ctx, "Attempting to fetch SID and Instance Numbers from SAP Discovery...")
	if err := s.collectSapDiscovery(ctx, baseURL, destFilesPath, cp, fs); err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, "Failed to fetch SAP Discovery data, please provide -sid and -instance-numbers", err)
		return fmt.Errorf("Failed to fetch SAP Discovery data: %v", err)
	}
	discoveryData, err := fs.ReadFile(path.Join(destFilesPath, sapDiscoveryFile))
	if err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, "Failed to read SAP Discovery data", err)
		return fmt.Errorf("Failed to read SAP Discovery data: %v", err)
	}
	log.CtxLogger(ctx).Debugf("Read SAP Discovery data from file: %s", path.Join(destFilesPath, sapDiscoveryFile))
	log.CtxLogger(ctx).Debugf("SAP Discovery data: %s", string(discoveryData))
	var sapDiscovery systempb.SapDiscovery
	if err := protojson.Unmarshal(discoveryData, &sapDiscovery); err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, "Failed to parse SAP discovery data", err)
		return fmt.Errorf("Failed to parse SAP discovery data: %v", err)
	}

	var discoveredSIDs []string
	var discoveredInstanceNumbers []string

	// Extract from DatabaseLayer
	if sapDiscovery.GetDatabaseLayer() != nil {
		log.CtxLogger(ctx).Debugf("Extracting from DatabaseLayer")
		for _, res := range sapDiscovery.GetDatabaseLayer().GetResources() {
			if res.GetResourceKind() == systempb.SapDiscovery_Resource_RESOURCE_KIND_INSTANCE {
				if res.GetInstanceProperties().GetAppInstances() != nil {
					for _, app := range res.GetInstanceProperties().GetAppInstances() {
						if app.GetNumber() != "" {
							discoveredInstanceNumbers = append(discoveredInstanceNumbers, app.GetNumber())
							log.CtxLogger(ctx).Debugf("Discovered instance number from DatabaseLayer: %s", app.GetNumber())
						}
					}
				}
			}
		}
		if sapDiscovery.GetDatabaseLayer().GetSid() != "" {
			discoveredSIDs = append(discoveredSIDs, sapDiscovery.GetDatabaseLayer().GetSid())
			log.CtxLogger(ctx).Debugf("Discovered SID from DatabaseLayer: %s", sapDiscovery.GetDatabaseLayer().GetSid())
		}
	}

	// Extract from ApplicationLayer
	if sapDiscovery.GetApplicationLayer() != nil {
		log.CtxLogger(ctx).Infof("Extracting from ApplicationLayer")
		for _, res := range sapDiscovery.GetApplicationLayer().GetResources() {
			if res.GetResourceKind() == systempb.SapDiscovery_Resource_RESOURCE_KIND_INSTANCE {
				if res.GetInstanceProperties().GetAppInstances() != nil {
					for _, app := range res.GetInstanceProperties().GetAppInstances() {
						if app.GetNumber() != "" {
							discoveredInstanceNumbers = append(discoveredInstanceNumbers, app.GetNumber())
							log.CtxLogger(ctx).Debugf("Discovered instance number from ApplicationLayer: %s", app.GetNumber())
						}
					}
				}
			}
		}
		if sapDiscovery.GetApplicationLayer().GetSid() != "" {
			discoveredSIDs = append(discoveredSIDs, sapDiscovery.GetApplicationLayer().GetSid())
			log.CtxLogger(ctx).Debugf("Discovered SID from ApplicationLayer: %s", sapDiscovery.GetApplicationLayer().GetSid())
		}
	}

	if s.Sid == "" && len(discoveredSIDs) > 0 {
		s.Sid = strings.ToUpper(discoveredSIDs[0])
	}

	if len(s.instanceNumsAfterSplit) == 0 && len(discoveredInstanceNumbers) > 0 {
		s.instanceNumsAfterSplit = discoveredInstanceNumbers
	}
	if s.Hostname == "" {
		// Extract hostname from discovery data
		if sapDiscovery.GetDatabaseLayer() != nil {
			for _, res := range sapDiscovery.GetDatabaseLayer().GetResources() {
				if res.GetResourceKind() == systempb.SapDiscovery_Resource_RESOURCE_KIND_INSTANCE && res.GetInstanceProperties().GetVirtualHostname() != "" {
					s.Hostname = res.GetInstanceProperties().GetVirtualHostname()
					log.CtxLogger(ctx).Debugw("Using discovered hostname from DatabaseLayer", "hostname", s.Hostname)
					break
				}
			}
		}
		if s.Hostname == "" && sapDiscovery.GetApplicationLayer() != nil {
			for _, res := range sapDiscovery.GetApplicationLayer().GetResources() {
				if res.GetResourceKind() == systempb.SapDiscovery_Resource_RESOURCE_KIND_INSTANCE && res.GetInstanceProperties().GetVirtualHostname() != "" {
					s.Hostname = res.GetInstanceProperties().GetVirtualHostname()
					log.CtxLogger(ctx).Debugw("Using discovered hostname from ApplicationLayer", "hostname", s.Hostname)
					break
				}
			}
		}
	}

	log.CtxLogger(ctx).Infow("Using discovered values", "sid", s.Sid, "instanceNumbers", s.instanceNumsAfterSplit, "hostname", s.Hostname)

	if s.Sid == "" {
		return fmt.Errorf("could not determine SID, please provide with -sid flag")
	}
	if len(s.instanceNumsAfterSplit) == 0 {
		return fmt.Errorf("could not determine instance numbers, please provide with -instance-numbers flag")
	}
	if s.Hostname == "" {
		return fmt.Errorf("could not determine hostname, please provide with -hostname flag")
	}
	if errs := s.validateSAPFields(); len(errs) > 0 {
		return fmt.Errorf("invalid discovered SAP parameters: %s", strings.Join(errs, ", "))
	}
	return nil
}

// removeUncompressedFiles removes all uncompressed collected files and subdirectories inside
// destFilesPath after the zip archive has been created, keeping only zipFileName.
func (s *SupportBundle) removeUncompressedFiles(ctx context.Context, destFilesPath, zipFileName string, fs filesystem.FileSystem) error {
	entries, err := fs.ReadDir(destFilesPath)
	if err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, fmt.Sprintf("Error while reading destination folder %s for cleanup", destFilesPath), err)
		return err
	}
	var removeErr error
	for _, entry := range entries {
		// Retain the generated zip archive and delete all other uncompressed files/subdirectories.
		if entry.Name() == zipFileName {
			continue
		}
		entryPath := path.Join(destFilesPath, entry.Name())
		if err := fs.RemoveAll(entryPath); err != nil {
			s.oteLogger.LogErrorToFileAndConsole(ctx, fmt.Sprintf("Error while removing uncompressed path %s", entryPath), err)
			removeErr = err
		}
	}
	return removeErr
}

// rotateOldBundles keeps the 5 most recent support bundles in dir and removes older ones.
func (s *SupportBundle) rotateOldBundles(ctx context.Context, dir string, fs filesystem.FileSystem) error {
	fds, err := fs.ReadDir(dir)
	if err != nil {
		s.oteLogger.LogErrorToFileAndConsole(ctx, fmt.Sprintf("Error while reading folder %s", dir), err)
		return err
	}
	sort.Slice(fds, func(i, j int) bool { return fds[i].ModTime().After(fds[j].ModTime()) })
	bundleCount := 0
	var removeErr error
	for _, fd := range fds {
		if strings.Contains(fd.Name(), "supportbundle") {
			bundleCount++
			if bundleCount > 5 {
				s.oteLogger.LogMessageToFileAndConsole(ctx, fmt.Sprintf("Removing old bundle %s", dir+fd.Name()))
				if err := fs.RemoveAll(dir + fd.Name()); err != nil {
					s.oteLogger.LogErrorToFileAndConsole(ctx, fmt.Sprintf("Error while removing old bundle %s", dir+fd.Name()), err)
					// Continue rotating remaining old bundles even if removing one fails (e.g. due to permissions).
					removeErr = err
				}
			}
		}
	}
	return removeErr
}
