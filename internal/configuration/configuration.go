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

// Package configuration provides configuration reading capabilities.
package configuration

import (
	"context"
	_ "embed" // Enable file embedding, see also http://go/go-embed.
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	wpb "google.golang.org/protobuf/types/known/wrapperspb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"go.uber.org/zap/zapcore"
	"github.com/GoogleCloudPlatform/sapagent/internal/usagemetrics"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/gce/metadataserver"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/parametermanager"

	dpb "google.golang.org/protobuf/types/known/durationpb"
	cpb "github.com/GoogleCloudPlatform/sapagent/protos/configuration"
	iipb "github.com/GoogleCloudPlatform/sapagent/protos/instanceinfo"
)

// ReadConfigFile abstracts os.ReadFile function for testability.
type ReadConfigFile func(string) ([]byte, error)

// WriteConfigFile abstracts os.WriteFile function for testability.
type WriteConfigFile func(string, []byte, os.FileMode) error

// StatFile abstracts os.Stat function for testability.
type StatFile func(string) (os.FileInfo, error)

// MkdirAll abstracts os.MkdirAll function for testability.
type MkdirAll func(string, os.FileMode) error

var (
	ros            = runtime.GOOS
	fetchParameter = parametermanager.FetchParameter
)

//go:embed defaultconfigs/configuration.json
var defaultConfigurationContent []byte

//go:embed defaultconfigs/hanamonitoring/default_queries.json
var defaultHMQueriesContent []byte

// DefaultCollectionDefinition embeds the contents of the file located at:
//
//go:embed defaultconfigs/collectiondefinition/collection_definition.json
var DefaultCollectionDefinition []byte

// AgentBuildChange is the change number that the agent was built at
// this will be replaced using "-X github.com/GoogleCloudPlatform/sapagent/internal/configuration.AgentBuildChange=$CLNUMBER" by the build process
var AgentBuildChange = `0`

const (
	// AgentName is a short-hand name of the agent.
	AgentName = `sapagent`

	

	// AgentVersion is the version of the agent.
	AgentVersion = `3.17`
	

	// LinuxConfigPath is the default path to agent configuration file on linux.
	LinuxConfigPath = `/etc/google-cloud-sap-agent/configuration.json`
	// WindowsConfigPath is the default path to agent configuration file on linux.
	WindowsConfigPath = `C:\Program Files\Google\google-cloud-sap-agent\conf\configuration.json`
)

// UserAgent provides the name of the configured user agent as a string.
func UserAgent() string {
	return fmt.Sprintf("sap-core-eng/%s/%s.%s", AgentName, AgentVersion, AgentBuildChange)
}

// StorageAgentName provides the name of the configured user agent for GCS as a string.
func StorageAgentName() string {
	return fmt.Sprintf("google-cloud-sap-agent/%s (GPN: Agent for SAP)", AgentVersion)
}

// Path returns the default configuration file path based on the OS.
func Path() string {
	if runtime.GOOS == "windows" {
		return WindowsConfigPath
	}
	return LinuxConfigPath
}

// Read just reads configuration from given file and parses it into config proto.
func Read(path string, read ReadConfigFile) (*cpb.Configuration, error) {
	content, err := read(path)
	if err != nil || len(content) == 0 {
		log.Logger.Errorw("Could not read from configuration file", "file", path, "error", err)
		usagemetrics.Error(usagemetrics.ConfigFileReadFailure)
		return nil, err
	}

	config := &cpb.Configuration{}
	err = protojson.Unmarshal(content, config)
	if err != nil {
		usagemetrics.Error(usagemetrics.MalformedConfigFile)
		log.Logger.Errorw("Invalid content in the configuration file", "file", path)
		log.Logger.Errorf("Configuration JSON at '%s' has error: %v. Only hostmetrics will be started. Please fix the JSON and restart the agent", path, err)
	}
	return config, err
}

// WriteFileStrict atomically writes content to path with perm via a temporary
// file in the same directory and rename, refusing to overwrite symlinks and
// replacing the target inode so any pre-existing permissive permissions or
// open file descriptors are not preserved.
func WriteFileStrict(path string, content []byte, perm os.FileMode) error {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write configuration through symlink %q", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	dir := filepath.Dir(path)
	tmpFile, err := os.CreateTemp(dir, ".configuration-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if runtime.GOOS != "windows" {
		if err := tmpFile.Chmod(perm); err != nil {
			_ = tmpFile.Close()
			return err
		}
	}
	if _, err := tmpFile.Write(content); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// Write writes the contents of a configuration proto to a file at the given path.
func Write(config *cpb.Configuration, path string, write WriteConfigFile) error {
	content, err := protojson.MarshalOptions{
		Multiline:     true,
		UseProtoNames: true,
	}.Marshal(config)
	if err != nil {
		return fmt.Errorf("marshaling configuration proto to JSON: %v", err)
	}
	return write(path, content, 0600)
}

// isLoopbackHost reports whether host is empty (local default) or refers to a
// local loopback address.
func isLoopbackHost(host string) bool {
	if host == "" {
		return true
	}
	h := strings.ToLower(host)
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// SanitizeRemote removes configuration fields that must not be controlled by
// remote configuration sources (such as Parameter Manager or VM Extension
// Policies). When allowRemoteCustomQueries is false, custom HANA monitoring SQL
// queries are dropped and SQL fields on default_* overrides are cleared.
func SanitizeRemote(remoteConfig *cpb.Configuration, allowRemoteCustomQueries bool) {
	if remoteConfig == nil {
		return
	}
	// Never allow a remote configuration payload to override local
	// ParameterManagerConfig settings (such as allow_remote_custom_queries or
	// parameter_version).
	if remoteConfig.GetParameterManagerConfig() != nil {
		log.Logger.Warn("Ignoring parameter_manager_config from remote configuration payload")
		remoteConfig.ParameterManagerConfig = nil
	}

	if remoteConfig.GetServiceEndpointOverride() != "" {
		log.Logger.Warn("Ignoring service_endpoint_override from remote configuration payload")
		remoteConfig.ServiceEndpointOverride = ""
	}
	if remoteConfig.GetBareMetal() {
		log.Logger.Warn("Ignoring bare_metal from remote configuration payload")
		remoteConfig.BareMetal = false
	}
	if remoteConfig.GetCloudProperties() != nil {
		log.Logger.Warn("Ignoring cloud_properties from remote configuration payload")
		remoteConfig.CloudProperties = nil
	}
	if cc := remoteConfig.GetCollectionConfiguration(); cc != nil {
		if cc.GetDataWarehouseEndpoint() != "" {
			log.Logger.Warn("Ignoring data_warehouse_endpoint from remote configuration payload")
			cc.DataWarehouseEndpoint = ""
		}
		if dbCfg := cc.GetWorkloadValidationDbMetricsConfig(); dbCfg.GetHanaDbPasswordSecretName() != "" && !isLoopbackHost(dbCfg.GetHostname()) {
			log.Logger.Warn("Ignoring workload_validation_db_metrics_config.hana_db_password_secret_name for non-local host in remote configuration payload")
			dbCfg.HanaDbPasswordSecretName = ""
		}
	}
	if hm := remoteConfig.GetHanaMonitoringConfiguration(); hm != nil {
		for _, inst := range hm.GetHanaInstances() {
			if inst.GetSecretName() != "" && !isLoopbackHost(inst.GetHost()) {
				log.Logger.Warnw("Ignoring hana_monitoring_configuration secret_name for non-local host in remote configuration payload", "instance", inst.GetName())
				inst.SecretName = ""
			}
		}
		if !allowRemoteCustomQueries {
			var kept []*cpb.Query
			var dropped []string
			for _, q := range hm.GetQueries() {
				if strings.HasPrefix(q.GetName(), "default_") {
					q.Sql = ""
					kept = append(kept, q)
					continue
				}
				dropped = append(dropped, q.GetName())
			}
			if len(dropped) > 0 {
				log.Logger.Warnw("Ignoring custom HANA monitoring queries from remote configuration because allow_remote_custom_queries is not enabled locally", "droppedQueries", dropped)
			}
			hm.Queries = kept
		}
	}
}

func mergePMConfig(ctx context.Context, pmClient *parametermanager.Client, config *cpb.Configuration) (*cpb.Configuration, string, error) {
	pmConfig := config.GetParameterManagerConfig()
	log.Logger.Info("Parameter manager config found, attempting to fetch remote config")
	resource, err := fetchParameter(ctx, pmClient, pmConfig.GetProject(), pmConfig.GetLocation(), pmConfig.GetParameterName(), pmConfig.GetParameterVersion())
	if err != nil {
		return nil, "", err
	}
	remoteConfig := &cpb.Configuration{}
	if err := protojson.Unmarshal([]byte(resource.Data), remoteConfig); err != nil {
		return nil, "", err
	}
	SanitizeRemote(remoteConfig, pmConfig.GetAllowRemoteCustomQueries())
	localWLMDB := config.GetCollectionConfiguration().GetWorkloadValidationDbMetricsConfig()
	hasLocalCredsWithoutHost := (localWLMDB.GetHanaDbPassword() != "" || localWLMDB.GetHanaDbPasswordSecretName() != "") && localWLMDB.GetHostname() == ""
	remoteWLMDB := remoteConfig.GetCollectionConfiguration().GetWorkloadValidationDbMetricsConfig()
	if remoteWLMDB != nil && hasLocalCredsWithoutHost && !isLoopbackHost(remoteWLMDB.GetHostname()) {
		log.Logger.Warn("Ignoring remote workload_validation_db_metrics_config.hostname because local configuration provides database credentials without an explicit hostname")
		remoteWLMDB.Hostname = ""
	}
	proto.Merge(remoteConfig, config)
	log.Logger.Info("Configuration successfully merged with Parameter Manager payload")
	return remoteConfig, resource.Version, nil
}

// ReadFromFile reads the final configuration from the given file. Besides parsing the file,
// it consists of the final HANA Monitoring configuration after parsing all the enabled
// HANA Monitoring queries, by applying overrides wherever necessary, into a proto.
func ReadFromFile(path string, read ReadConfigFile, pmClient *parametermanager.Client) (config *cpb.Configuration, pmVersion string, err error) {
	p := path
	if len(p) == 0 {
		p = LinuxConfigPath
		if ros == "windows" {
			p = WindowsConfigPath
		}
	}

	config, err = Read(p, read)
	if config == nil {
		return nil, "", err
	}

	if config.GetParameterManagerConfig() != nil {
		mergedConfig, version, err := mergePMConfig(context.Background(), pmClient, config)
		if err != nil {
			log.Logger.Errorw("Failed to merge configuration from Parameter Manager, continuing with local config", "error", err)
		} else {
			config = mergedConfig
			pmVersion = version
		}
	}

	config.HanaMonitoringConfiguration = prepareHMConf(config.HanaMonitoringConfiguration)
	log.Logger.Debugw("Configuration read for the agent", "Configuration", ConfigToPrint(config))
	validateAgentConfiguration(config)
	return config, pmVersion, err
}

// LogLevelToZapcore returns the zapcore equivalent of the configuration log level.
func LogLevelToZapcore(level cpb.Configuration_LogLevel) zapcore.Level {
	switch level {
	case cpb.Configuration_DEBUG:
		return zapcore.DebugLevel
	case cpb.Configuration_INFO:
		return zapcore.InfoLevel
	case cpb.Configuration_WARNING:
		return zapcore.WarnLevel
	case cpb.Configuration_ERROR:
		return zapcore.ErrorLevel
	default:
		log.Logger.Warnw("Unsupported log level, defaulting to INFO", "level", level.String())
		return zapcore.InfoLevel
	}
}

// ApplyDefaults will apply the default configuration settings to the configuration passed.
// The defaults are set only if the values passed are UNDEFINED or invalid.
func ApplyDefaults(configFromFile *cpb.Configuration, cloudProps *iipb.CloudProperties) *cpb.Configuration {
	config := configFromFile
	if config == nil {
		config = &cpb.Configuration{}
	}
	// Always set the agent name and version.
	config.AgentProperties = &cpb.AgentProperties{Name: AgentName, Version: AgentVersion}

	// The fields provide_sap_host_agent_metrics and log_to_cloud will be
	// defaulted to true if a user does not provide a value in the config.
	if config.GetProvideSapHostAgentMetrics() == nil {
		config.ProvideSapHostAgentMetrics = &wpb.BoolValue{Value: true}
	}
	if config.GetLogToCloud() == nil {
		config.LogToCloud = &wpb.BoolValue{Value: true}
	}

	// If the user did not pass cloud properties, set the values read from the metadata server.
	if config.GetCloudProperties() == nil {
		config.CloudProperties = cloudProps
	}

	// Special logic for handling two flags to disable system discovery
	if config.GetCollectionConfiguration().GetSapSystemDiscovery() != nil {
		if config.GetDiscoveryConfiguration() == nil {
			config.DiscoveryConfiguration = &cpb.DiscoveryConfiguration{}
		}
		if config.GetDiscoveryConfiguration().GetEnableDiscovery().GetValue() != config.GetCollectionConfiguration().GetSapSystemDiscovery().GetValue() {
			// Flags differ, assume disable.
			config.DiscoveryConfiguration.EnableDiscovery = &wpb.BoolValue{Value: false}
		} else {
			config.DiscoveryConfiguration.EnableDiscovery = config.GetCollectionConfiguration().GetSapSystemDiscovery()
		}
	}

	config.CollectionConfiguration = applyDefaultCollectionConfiguration(config.GetCollectionConfiguration())
	config.HanaMonitoringConfiguration = applyDefaultHMConfiguration(config.GetHanaMonitoringConfiguration())
	config.DiscoveryConfiguration = applyDefaultDiscoveryConfiguration(config.GetDiscoveryConfiguration())
	config.SupportConfiguration = applyDefaultSupportConfiguration(config.GetSupportConfiguration())

	return config
}

// DefaultDataWarehouseEndpoint returns the Workload Manager Data Warehouse API endpoint for the
// current universe, e.g. "https://workloadmanager-datawarehouse.googleapis.com/" in the Google
// Default Universe.
func DefaultDataWarehouseEndpoint() string {
	return metadataserver.ServiceEndpoint("workloadmanager-datawarehouse") + "/"
}

// redactEndpoint returns a log-safe representation of u with userinfo, query
// parameters, and fragments removed.
func redactEndpoint(u *url.URL) string {
	redacted := *u
	redacted.User = nil
	redacted.RawQuery = ""
	redacted.ForceQuery = false
	redacted.Fragment = ""
	redacted.RawFragment = ""
	return redacted.String()
}

// parseValidatedServiceEndpoint parses and validates endpoint against HTTPS,
// authority, and active universe-domain requirements, returning the parsed URL,
// normalized lowercase host, and normalized lowercase universe domain.
func parseValidatedServiceEndpoint(endpoint string) (*url.URL, string, string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, "", "", fmt.Errorf("invalid endpoint URL")
	}
	if u.Opaque != "" {
		return nil, "", "", fmt.Errorf("endpoint must not be opaque")
	}
	redacted := redactEndpoint(u)
	if u.Scheme != "https" {
		return nil, "", "", fmt.Errorf("endpoint %q must use https scheme", redacted)
	}
	if u.User != nil {
		return nil, "", "", fmt.Errorf("endpoint %q must not contain userinfo", redacted)
	}
	if u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return nil, "", "", fmt.Errorf("endpoint %q must not contain query parameters or fragments", redacted)
	}
	if port := u.Port(); port != "" && port != "443" {
		return nil, "", "", fmt.Errorf("endpoint %q uses unsupported port %q", redacted, port)
	}
	host := strings.ToLower(u.Hostname())
	if !isValidHostname(host) {
		return nil, "", "", fmt.Errorf("endpoint %q has invalid hostname %q", redacted, host)
	}
	lowerHostPort := strings.ToLower(u.Host)
	if lowerHostPort != host && lowerHostPort != host+":443" {
		return nil, "", "", fmt.Errorf("endpoint %q has malformed host authority %q", redacted, u.Host)
	}
	domain := strings.ToLower(strings.TrimSuffix(metadataserver.UniverseDomain(), "."))
	if !isValidHostname(domain) || !strings.HasSuffix(host, "."+domain) {
		return nil, "", "", fmt.Errorf("endpoint host %q is not a subdomain of universe domain %q", host, domain)
	}
	return u, host, domain, nil
}

// ValidateServiceEndpoint verifies that an API endpoint override uses HTTPS,
// has no userinfo, query parameters, fragments, or non-443 port, and targets a
// subdomain of the active universe domain (e.g., *.googleapis.com in GDU).
func ValidateServiceEndpoint(endpoint string) error {
	_, _, _, err := parseValidatedServiceEndpoint(endpoint)
	return err
}

// ValidateComputeServiceEndpoint verifies that a Compute beta service endpoint
// override satisfies ValidateServiceEndpoint, targets an exact Compute API host
// for the active universe domain (compute.<universe> or www.<universe>), and
// uses the /compute/beta/ path.
func ValidateComputeServiceEndpoint(endpoint string) error {
	u, host, domain, err := parseValidatedServiceEndpoint(endpoint)
	if err != nil {
		return err
	}
	if host != "compute."+domain && host != "www."+domain {
		return fmt.Errorf("endpoint host %q is not an allowed Compute API host for universe domain %q", host, domain)
	}
	if u.RawPath != "" || u.Path != "/compute/beta/" {
		return fmt.Errorf("endpoint %q must use /compute/beta/ path", redactEndpoint(u))
	}
	return nil
}

func isValidHostname(host string) bool {
	if host == "" || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	return true
}

func applyDefaultCollectionConfiguration(configFromFile *cpb.CollectionConfiguration) *cpb.CollectionConfiguration {
	cc := configFromFile
	if cc == nil {
		cc = &cpb.CollectionConfiguration{}
	}
	
	if cc.GetCollectWorkloadValidationMetrics() == nil {
		cc.CollectWorkloadValidationMetrics = &wpb.BoolValue{Value: true}
	}
	if cc.GetCollectWorkloadValidationMetrics().GetValue() && cc.GetWorkloadValidationMetricsFrequency() <= 0 {
		cc.WorkloadValidationMetricsFrequency = 300
	}
	if cc.GetCollectWorkloadValidationMetrics().GetValue() && cc.GetWorkloadValidationDbMetricsFrequency() <= 0 {
		cc.WorkloadValidationDbMetricsFrequency = 3600 // Default frequency is 1 hour.
	}
	if cc.GetCollectProcessMetrics() && cc.GetProcessMetricsFrequency() <= 0 {
		cc.ProcessMetricsFrequency = 30
	}
	if cc.GetCollectProcessMetrics() && cc.GetSlowProcessMetricsFrequency() <= 0 {
		cc.SlowProcessMetricsFrequency = 120
	}
	if cc.GetCollectAgentMetrics() && cc.GetAgentMetricsFrequency() <= 0 {
		cc.AgentMetricsFrequency = 60
	}
	if cc.GetCollectAgentMetrics() && cc.GetAgentHealthFrequency() <= 0 {
		cc.AgentHealthFrequency = 60
	}
	if cc.GetCollectAgentMetrics() && cc.GetHeartbeatFrequency() <= 0 {
		cc.HeartbeatFrequency = 60
	}
	
	if cc.GetCollectAgentMetrics() && cc.GetMissedHeartbeatThreshold() <= 0 {
		cc.MissedHeartbeatThreshold = 10
	}
	if cc.GetDataWarehouseEndpoint() == "" {
		cc.DataWarehouseEndpoint = DefaultDataWarehouseEndpoint()
	}
	if cc.GetWorkloadValidationCollectionDefinition() == nil {
		cc.WorkloadValidationCollectionDefinition = &cpb.WorkloadValidationCollectionDefinition{
			FetchLatestConfig:       &wpb.BoolValue{Value: false},
			ConfigTargetEnvironment: cpb.TargetEnvironment_PRODUCTION,
		}
	}
	if cc.GetWorkloadValidationCollectionDefinition().GetConfigTargetEnvironment() == cpb.TargetEnvironment_TARGET_ENVIRONMENT_UNSPECIFIED {
		cc.WorkloadValidationCollectionDefinition.ConfigTargetEnvironment = cpb.TargetEnvironment_PRODUCTION
	}
	if cc.GetWorkloadValidationCollectionDefinition().GetFetchLatestConfig() == nil {
		cc.WorkloadValidationCollectionDefinition.FetchLatestConfig = &wpb.BoolValue{Value: false}
	}
	return cc
}

func applyDefaultHMConfiguration(configFromFile *cpb.HANAMonitoringConfiguration) *cpb.HANAMonitoringConfiguration {
	hmConfig := configFromFile
	
	if hmConfig != nil && hmConfig.GetQueryTimeoutSec() <= 0 {
		hmConfig.QueryTimeoutSec = 300
	}
	if hmConfig != nil && hmConfig.GetSampleIntervalSec() < 5 {
		hmConfig.SampleIntervalSec = 300
	}
	
	if hmConfig != nil && hmConfig.GetExecutionThreads() <= 0 {
		hmConfig.ExecutionThreads = 10
	}

	if hmConfig != nil && hmConfig.GetConnectionTimeout() == nil {
		hmConfig.ConnectionTimeout = dpb.New(time.Duration(2 * time.Minute))

		// MaxConnectRetries only makes sense there is a connection timeout because the presence of a
		// connection timeout means that we are going to attempt to connect to the database when the
		// handle is created.
		if hmConfig.GetMaxConnectRetries() == nil {
			hmConfig.MaxConnectRetries = &wpb.Int32Value{Value: 1}
		}
	}

	return hmConfig
}

func applyDefaultDiscoveryConfiguration(configFromFile *cpb.DiscoveryConfiguration) *cpb.DiscoveryConfiguration {
	discoveryConfig := configFromFile
	if discoveryConfig == nil {
		discoveryConfig = &cpb.DiscoveryConfiguration{}
	}
	if discoveryConfig.GetEnableDiscovery() == nil {
		discoveryConfig.EnableDiscovery = &wpb.BoolValue{Value: true}
	}
	if discoveryConfig.GetSapInstancesUpdateFrequency() == nil {
		discoveryConfig.SapInstancesUpdateFrequency = dpb.New(time.Duration(1 * time.Minute))
	}
	if discoveryConfig.GetSystemDiscoveryUpdateFrequency() == nil {
		discoveryConfig.SystemDiscoveryUpdateFrequency = dpb.New(time.Duration(4 * time.Hour))
	}
	if discoveryConfig.GetEnableWorkloadDiscovery() == nil {
		discoveryConfig.EnableWorkloadDiscovery = &wpb.BoolValue{Value: true}
	}
	return discoveryConfig
}

func applyDefaultSupportConfiguration(configFromFile *cpb.SupportConfiguration) *cpb.SupportConfiguration {
	supportConfig := configFromFile
	if supportConfig == nil {
		supportConfig = &cpb.SupportConfiguration{}
	}
	return supportConfig
}

// validateAgentConfiguration checks a configuration for any invalid values.
func validateAgentConfiguration(config *cpb.Configuration) bool {
	valid := true

	// Validate the HANA Metrics config.
	hmConfig := config.GetCollectionConfiguration().GetHanaMetricsConfig()
	hasHANAUserPassword := hmConfig.GetHanaDbUser() != "" && hmConfig.GetHanaDbPassword() != ""
	hasHANAUserPasswordSecret := hmConfig.GetHanaDbUser() != "" && hmConfig.GetHanaDbPasswordSecretName() != ""
	if hmConfig.GetHdbuserstoreKey() != "" && hasHANAUserPassword {
		log.Logger.Info("For hana_metrics_config, if hdbuserstore_key is set, then hana_db_user and hana_db_password will be ignored.")
		valid = false
	}
	if hmConfig.GetHdbuserstoreKey() != "" && hasHANAUserPasswordSecret {
		log.Logger.Info("For hana_metrics_config, if hdbuserstore_key is set, then hana_db_user and hana_db_password_secret_name will be ignored.")
		valid = false
	}
	if hasHANAUserPassword && hasHANAUserPasswordSecret {
		log.Logger.Info("For hana_metrics_config, only one of hana_db_password and hana_db_password_secret_name needs to be set.")
		valid = false
	}

	// Validate the Workload Validation DB Metrics config.
	wlmDBConfig := config.GetCollectionConfiguration().GetWorkloadValidationDbMetricsConfig()
	hasHANAUserPassword = wlmDBConfig.GetHanaDbUser() != "" && wlmDBConfig.GetHanaDbPassword() != ""
	hasHANAUserPasswordSecret = wlmDBConfig.GetHanaDbUser() != "" && wlmDBConfig.GetHanaDbPasswordSecretName() != ""
	if wlmDBConfig.GetHdbuserstoreKey() != "" && hasHANAUserPassword {
		log.Logger.Info("For workload_validation_db_metrics_config, if hdbuserstore_key is set, then hana_db_user and hana_db_password will be ignored.")
		valid = false
	}
	if wlmDBConfig.GetHdbuserstoreKey() != "" && hasHANAUserPasswordSecret {
		log.Logger.Info("For workload_validation_db_metrics_config, if hdbuserstore_key is set, then hana_db_user and hana_db_password_secret_name will be ignored.")
		valid = false
	}
	if hasHANAUserPassword && hasHANAUserPasswordSecret {
		log.Logger.Info("For workload_validation_db_metrics_config, only one of hana_db_password and hana_db_password_secret_name needs to be set.")
		valid = false
	}

	return valid
}

// PrepareHMConf reads the default HANA Monitoring queries, parses them into a proto,
// applies overrides from user configuration and returns final HANA Monitoring Configuration.
func prepareHMConf(config *cpb.HANAMonitoringConfiguration) *cpb.HANAMonitoringConfiguration {
	defaultConfig := &cpb.HANAMonitoringConfiguration{}
	err := protojson.Unmarshal(defaultHMQueriesContent, defaultConfig)
	if err != nil {
		usagemetrics.Error(usagemetrics.MalformedDefaultHANAMonitoringQueriesFile)
		log.Logger.Errorw("Invalid content in the embedded default_queries.json file", "content", string(defaultHMQueriesContent), "error", err)
		return nil
	}
	if config == nil {
		log.Logger.Debugw("HANA Monitoring Configuration not set in config file", "file", LinuxConfigPath)
		return nil
	}
	if !validateHANASSLConfig(config) {
		return nil
	}
	config.Queries = applyOverrides(defaultConfig.GetQueries(), config.GetQueries())
	if !ValidateQueries(config.Queries) {
		return nil
	}
	return config
}

// applyOverrides takes defaultHMQueriesList and CustomHMQueriesList to control which queries are
// enabled/disabled. In case of default queries if there is no override item in the custom query list
// then default query is treated as enabled.
func applyOverrides(defaultHMQueriesList, customHMQueriesList []*cpb.Query) []*cpb.Query {
	var result []*cpb.Query
	for _, query := range defaultHMQueriesList {
		q := query
		q.Enabled = true
		for _, customQuery := range customHMQueriesList {
			if customQuery.GetName() == ("default_" + query.GetName()) {
				// every override query's name is of the form `default_` + queryName
				log.Logger.Debugw("Overriding query", "Query", query, "enabled", customQuery.GetEnabled())
				q.Enabled = customQuery.GetEnabled()
				q.RunOn = customQuery.GetRunOn()
				break
			}
		}
		if q.GetEnabled() {
			result = append(result, q)
		}
	}
	for _, query := range customHMQueriesList {
		if !strings.HasPrefix(query.GetName(), "default_") {
			if query.GetEnabled() {
				result = append(result, query)
			}
		}
	}
	return result
}

// validateHANASSLConfig ensures that if a HANA instance wants to use SSL connection,
// the certificate path and host name in certificate should be set.
func validateHANASSLConfig(config *cpb.HANAMonitoringConfiguration) bool {
	var errs []string
	for _, i := range config.GetHanaInstances() {
		if !i.GetEnableSsl() {
			continue
		}
		if i.GetHostNameInCertificate() == "" {
			errs = append(errs, fmt.Sprintf("missing hostname in certificate for HANA instance: %#q", i.GetName()))
		}
		if i.GetTlsRootCaFile() == "" {
			errs = append(errs, fmt.Sprintf("missing tls root ca file for HANA instance: %#q", i.GetName()))
		}
	}
	if len(errs) > 0 {
		log.Logger.Errorw("Invalid Config", "err", strings.Join(errs, ", "))
		return false
	}
	return true
}

// ValidateQueries is responsible for making sure that the custom queries have the correct metric
// and value type for the columns. In case of invalid combination it returns false.
// Query names and column names within each query must be unique as they are both used to path the metric URL to cloud monitoring.
func ValidateQueries(queries []*cpb.Query) bool {
	queryNames := make(map[string]bool)
	for _, q := range queries {
		if queryNames[q.Name] {
			usagemetrics.Error(usagemetrics.MalformedHANAMonitoringConfigFile)
			log.Logger.Errorw("Duplicate query name", "queryName", q.Name)
			return false
		}
		queryNames[q.Name] = true

		if !validateColumns(q) {
			return false
		}
	}
	return true
}

func validateColumns(q *cpb.Query) bool {
	columnNames := make(map[string]bool)
	for _, col := range q.GetColumns() {
		if columnNames[col.Name] {
			usagemetrics.Error(usagemetrics.MalformedHANAMonitoringConfigFile)
			log.Logger.Errorw("Duplicate column name", "queryName", q.Name, "column", col.Name)
			return false
		}
		columnNames[col.Name] = true

		if err := validateColumnTypes(col); err != nil {
			usagemetrics.Error(usagemetrics.MalformedHANAMonitoringConfigFile)
			log.Logger.Errorw("Invalid config", "error", err, "queryName", q.Name, "column", col.Name, "metricType", col.MetricType, "valueType", col.ValueType)
			return false
		}
	}
	return true
}

func validateColumnTypes(col *cpb.Column) error {
	if col.MetricType == cpb.MetricType_METRIC_UNSPECIFIED || col.ValueType == cpb.ValueType_VALUE_UNSPECIFIED {
		return errors.New("required fields for column not set")
	}
	if col.MetricType == cpb.MetricType_METRIC_LABEL && col.ValueType != cpb.ValueType_VALUE_STRING {
		return errors.New("incompatible metric and value type for column")
	}
	if col.MetricType == cpb.MetricType_METRIC_GAUGE && col.ValueType == cpb.ValueType_VALUE_STRING {
		return errors.New("the value type is not supported for GAUGE custom metrics on column")
	}
	if col.MetricType == cpb.MetricType_METRIC_CUMULATIVE && (col.ValueType == cpb.ValueType_VALUE_STRING || col.ValueType == cpb.ValueType_VALUE_BOOL) {
		return errors.New("the value type is not supported for CUMULATIVE custom metrics on column")
	}
	return nil
}

// EnsureConfigExists ensures that the sapagent configuration file exists.
// If the file does not exist, it creates the file and its parent directories.
func EnsureConfigExists(stat StatFile, mkdirAll MkdirAll, write WriteConfigFile) error {
	path := Path()
	_, err := stat(path)
	if err == nil {
		return nil
	}

	// We expect to see os.ErrNotExist if the file does not exist.
	// Any other error is unexpected and should be returned.
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to stat configuration file: %w", err)
	}

	dir := filepath.Dir(path)
	if err := mkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create configuration file directory %s: %w", dir, err)
	}
	if err := write(path, defaultConfigurationContent, 0600); err != nil {
		return fmt.Errorf("failed to write default configuration to file %s: %w", path, err)
	}

	log.Logger.Infow("Default configuration file created", "path", path)
	return nil
}

// ConfigToPrint returns a copy of the configuration with sensitive fields masked for logging.
func ConfigToPrint(config *cpb.Configuration) *cpb.Configuration {
	if config == nil {
		return nil
	}
	maskedConfig := proto.Clone(config).(*cpb.Configuration)
	if maskedConfig.GetCollectionConfiguration().GetHanaMetricsConfig().GetHanaDbPassword() != "" {
		maskedConfig.CollectionConfiguration.HanaMetricsConfig.HanaDbPassword = "***"
	}
	if maskedConfig.GetCollectionConfiguration().GetWorkloadValidationDbMetricsConfig().GetHanaDbPassword() != "" {
		maskedConfig.CollectionConfiguration.WorkloadValidationDbMetricsConfig.HanaDbPassword = "***"
	}
	for _, instance := range maskedConfig.GetHanaMonitoringConfiguration().GetHanaInstances() {
		if instance.GetPassword() != "" {
			instance.Password = "***"
		}
	}
	return maskedConfig
}
