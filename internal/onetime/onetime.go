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

// Package onetime contains the common methods which will be used by multiple OTE features to
// avoid duplication.
package onetime

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"flag"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/option"
	"golang.org/x/oauth2/google"
	"github.com/google/subcommands"
	"go.uber.org/zap/zapcore"
	"github.com/GoogleCloudPlatform/sapagent/internal/configuration"
	"github.com/GoogleCloudPlatform/sapagent/internal/usagemetrics"
	cpb "github.com/GoogleCloudPlatform/sapagent/protos/configuration"
	iipb "github.com/GoogleCloudPlatform/sapagent/protos/instanceinfo"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/gce"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"
)

type (
	// ComputeServiceFunc provides testable replacement
	// for compute.Service API.
	ComputeServiceFunc func(context.Context) (*compute.Service, error)

	// GCEServiceFunc provides testable replacement for gce.New API.
	GCEServiceFunc func(context.Context) (*gce.GCE, error)

	// GCEInterface is the testable equivalent for gce.GCE for secret manager access.
	GCEInterface interface {
		GetSecret(ctx context.Context, projectID, secretName string) (string, error)
	}

	// InternallyInvokedOTE is a struct which contains necessary context for an OTE when it is not
	// invoked via command line.
	// Follow the practice used in third_party/sapagent/internal/onetime/hanachangedisktype/hanachangedisktype.go
	// to invoke an OTE internally.
	InternallyInvokedOTE struct {
		InvokedBy string
		Lp        log.Parameters
		Cp        *iipb.CloudProperties
	}

	// InitOptions is a struct which contains necessary context for Init function to initialise the OTEs.
	InitOptions struct {
		Help                    bool
		Name, LogLevel, LogPath string
		Fs                      *flag.FlagSet
		IIOTE                   *InternallyInvokedOTE
	}

	// RunOptions is a struct which contains necessary context for the Run function.
	RunOptions struct {
		CloudProperties *iipb.CloudProperties
		DaemonMode      bool
	}

	// OTELogger is a struct which contains necessary context for the Onetime workflow logging.
	OTELogger struct {
		LogToConsole bool
		LogUsage     bool
	}
)

// Init performs all initialization steps for OTE subcommands.
// Args are verified, usage metrics configured, and logging is set up.
// If name is empty, file logging and usage metrics will not occur.
// Returns the parsed args, and a bool indicating if initialization completed.
func Init(ctx context.Context, opt InitOptions, args ...any) (log.Parameters, *iipb.CloudProperties, subcommands.ExitStatus, bool) {
	// If the user provided a log path, check that it is not a path to a directory
	// without opening it (avoiding blocking on FIFOs or following symlinks).
	if fi, err := os.Lstat(opt.LogPath); opt.LogPath != "" && err == nil && fi.IsDir() {
		log.CtxLogger(ctx).Errorf("Invalid log-path provided: %s is a directory. Please provide a path to a file", opt.LogPath)
		return log.Parameters{}, nil, subcommands.ExitUsageError, false
	}
	if opt.IIOTE != nil {
		// OTE is invoked internally, no need to run the below assertions, setting up one time logging
		// and usage metrics is enough.
		SetupOneTimeLogging(opt.IIOTE.Lp, opt.IIOTE.InvokedBy, log.StringLevelToZapcore(opt.LogLevel))
		ConfigureUsageMetricsForOTE(opt.IIOTE.Cp, "", "")
		return opt.IIOTE.Lp, opt.IIOTE.Cp, subcommands.ExitSuccess, true
	}
	if opt.Help {
		return log.Parameters{}, nil, HelpCommand(opt.Fs), false
	}

	if len(args) < 3 {
		log.CtxLogger(ctx).Errorf("Not enough args for Init(). Want: 3, Got: %d", len(args))
		return log.Parameters{}, nil, subcommands.ExitUsageError, false
	}
	lp, ok := args[1].(log.Parameters)
	if !ok {
		log.CtxLogger(ctx).Errorf("Unable to assert args[1] of type %T to log.Parameters.", args[1])
		return log.Parameters{}, nil, subcommands.ExitUsageError, false
	}
	cloudProps, ok := args[2].(*iipb.CloudProperties)
	if !ok {
		log.CtxLogger(ctx).Errorf("Unable to assert args[2] of type %T to *iipb.CloudProperties.", args[2])
		return log.Parameters{}, nil, subcommands.ExitUsageError, false
	}

	if opt.Name == "" {
		return lp, cloudProps, subcommands.ExitSuccess, true
	}
	if opt.LogLevel == "" {
		opt.LogLevel = "info"
	}
	if opt.LogPath != "" {
		lp.LogFileName = opt.LogPath
	}
	lp = SetupOneTimeLogging(lp, opt.Name, log.StringLevelToZapcore(opt.LogLevel))
	ConfigureUsageMetricsForOTE(cloudProps, "", "")
	return lp, cloudProps, subcommands.ExitSuccess, true
}

// ConfigureUsageMetricsForOTE configures usage metrics for Agent in one time execution mode.
func ConfigureUsageMetricsForOTE(cp *iipb.CloudProperties, name, version string) {
	if cp == nil {
		log.Logger.Error("CloudProperties is nil, not configuring usage metrics for OTE.")
		return
	}
	if name == "" {
		name = configuration.AgentName
	}
	if version == "" {
		version = configuration.AgentVersion
	}

	usagemetrics.SetProperties(&cpb.AgentProperties{
		Name:            name,
		Version:         version,
		LogUsageMetrics: true,
	}, cp)
}

const getentLookupTimeout = 5 * time.Second

var (
	geteuid                = os.Geteuid
	lookupUserID           = user.LookupId
	getentPasswd           = defaultGetentPasswd
	ensureOwnedDirFn       = ensureOwnedDir
	setupLoggingNoFollowFn = log.SetupLoggingNoFollow
)

func defaultGetentPasswd(ctx context.Context, key string) (string, error) {
	out, err := exec.CommandContext(ctx, "getent", "passwd", key).Output()
	return string(out), err
}

func lookupHomeDirByUID(uidStr string) string {
	if u, err := lookupUserID(uidStr); err == nil && u != nil && u.HomeDir != "" {
		return u.HomeDir
	}
	// Under nocgo builds, os/user only parses /etc/passwd; fall back to
	// `getent passwd` so LDAP/SSSD/NSS accounts resolve.
	ctx, cancel := context.WithTimeout(context.Background(), getentLookupTimeout)
	defer cancel()
	out, err := getentPasswd(ctx, uidStr)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Split(strings.TrimSpace(line), ":")
		if len(fields) >= 6 && fields[2] == uidStr && fields[5] != "" {
			return fields[5]
		}
	}
	return ""
}

// EnsureOwnedDir safely creates or validates a log directory on Unix without
// following symlinks or blocking on FIFOs, verifying ownership and enforcing
// mode on the opened directory descriptor. On Windows it is a no-op.
func EnsureOwnedDir(dir string, mode os.FileMode) error {
	return ensureOwnedDir(dir, mode)
}

// DefaultOTELogDir returns the default directory (with trailing separator) for
// one-time execution log files. On Linux, root uses /var/log/google-cloud-sap-agent/
// while non-root users write to a user-owned directory resolved from the user
// database for the effective UID (avoiding stale or inherited $HOME).
// Returns "" if the non-root user's home directory cannot be determined.
func DefaultOTELogDir(osType string) string {
	if osType == "windows" {
		return `C:\Program Files\Google\google-cloud-sap-agent\logs\`
	}
	uid := geteuid()
	if uid == 0 {
		return `/var/log/google-cloud-sap-agent/`
	}
	homeDir := lookupHomeDirByUID(strconv.Itoa(uid))
	if homeDir == "" {
		return ""
	}
	var cleanHome string
	if strings.HasPrefix(homeDir, "/") {
		cleanHome = path.Clean(homeDir)
		if cleanHome == "/" {
			return ""
		}
	} else if filepath.IsAbs(homeDir) {
		cleanHome = strings.TrimRight(homeDir, "/")
	} else {
		return ""
	}
	return cleanHome + "/.local/state/google-cloud-sap-agent/"
}

// SetupOneTimeLogging creates logging config for the agent's one time execution.
func SetupOneTimeLogging(params log.Parameters, subcommandName string, level zapcore.Level) log.Parameters {
	// If the user did not override the log file name, use the default log file name.
	if params.LogFileName == "" {
		oteDir := DefaultOTELogDir(params.OSType)
		if oteDir != "" {
			if params.OSType != "windows" {
				dirMode := os.FileMode(0700)
				if geteuid() == 0 {
					dirMode = 0750
				}
				if err := ensureOwnedDirFn(oteDir, dirMode); err != nil {
					fmt.Fprintf(os.Stderr, "Refusing to write log file to insecure directory %s: %v\n", oteDir, err)
				} else {
					params.LogFileName = oteDir + subcommandName + ".log"
				}
			} else {
				params.LogFileName = oteDir + subcommandName + ".log"
			}
		}
	}
	params.Level = level
	params.CloudLogName = "google-cloud-sap-agent-" + subcommandName
	return setupLoggingNoFollowFn(params)
}

// NewComputeService creates the compute service.
func NewComputeService(ctx context.Context) (cs *compute.Service, err error) {
	client, err := google.DefaultClient(ctx, compute.CloudPlatformScope)
	if err != nil {
		return nil, fmt.Errorf("%s", "failure creating compute HTTP client"+err.Error())
	}
	if cs, err = compute.NewService(ctx, option.WithHTTPClient(client)); err != nil {
		return nil, fmt.Errorf("%s", "failure creating compute service"+err.Error())
	}
	return cs, nil
}

// HelpCommand is used to subcommand requests with help as an arg.
func HelpCommand(f *flag.FlagSet) subcommands.ExitStatus {
	PrintAgentVersion()
	f.Usage()
	return subcommands.ExitSuccess
}

// GetAgentVersion returns the current version of the agent as a string.
func GetAgentVersion() string {
	return fmt.Sprintf("Google Cloud Agent for SAP version %s-%s", configuration.AgentVersion, configuration.AgentBuildChange)
}

// PrintAgentVersion prints the current version of the agent to stdout.
func PrintAgentVersion() subcommands.ExitStatus {
	fmt.Println(GetAgentVersion() + "\n")
	return subcommands.ExitSuccess
}

// LogFilePath returns the log file path for the OTE invoked depending if it is invoked internally or via command line.
func LogFilePath(name string, iiote *InternallyInvokedOTE) string {
	dir := DefaultOTELogDir("linux")
	if dir == "" {
		return ""
	}
	if iiote == nil {
		return fmt.Sprintf("%s%s.log", dir, name)
	}
	return fmt.Sprintf("%s%s.log", dir, iiote.InvokedBy)
}

// CreateRunOptions centralizes the RunOptions logic for OTE vs Daemon mode
// invocations, returning the corresponding RunOptions struct.
func CreateRunOptions(cloudProperties *iipb.CloudProperties, daemonMode bool) *RunOptions {
	return &RunOptions{
		CloudProperties: cloudProperties,
		DaemonMode:      daemonMode,
	}
}

// CreateOTELogger creates a new OTELogger based on the bool value of daemonMode.
func CreateOTELogger(daemonMode bool) *OTELogger {
	return &OTELogger{
		LogToConsole: !daemonMode,
		LogUsage:     !daemonMode,
	}
}

// LogMessageToConsole prints out the console message.
func (l *OTELogger) LogMessageToConsole(msg string) {
	if l.LogToConsole {
		fmt.Println(msg)
	}
}

// LogErrorToFileAndConsole prints out the error message to console and also to the log file.
func (l *OTELogger) LogErrorToFileAndConsole(ctx context.Context, msg string, err error) {
	if l.LogToConsole {
		log.Print(fmt.Sprintf("%s %s\nRefer to log file at:%s", msg, err.Error(), log.GetLogFile()))
	}
	log.CtxLogger(ctx).Errorw(msg, "error", err.Error())
}

// LogMessageToFileAndConsole prints out the console message and also to the log file.
func (l *OTELogger) LogMessageToFileAndConsole(ctx context.Context, msg string) {
	if l.LogToConsole {
		fmt.Println(msg)
	}
	log.CtxLogger(ctx).Info(msg)
}

// LogUsageAction logs the usagemetric action as per the OTELogger params.
func (l *OTELogger) LogUsageAction(action int) {
	if l.LogUsage {
		usagemetrics.Action(action)
	}
}

// LogUsageError logs the usagemetric action as per the OTELogger params.
func (l *OTELogger) LogUsageError(error int) {
	if l.LogUsage {
		usagemetrics.Error(error)
	}
}
