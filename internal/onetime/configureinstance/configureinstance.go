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

// Package configureinstance implements OTE mode for checking and applying
// OS settings to support SAP HANA workloads.
package configureinstance

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"flag"
	"golang.org/x/exp/slices"
	"github.com/Masterminds/semver/v3"
	"github.com/google/subcommands"
	"github.com/GoogleCloudPlatform/sapagent/internal/onetime"
	"github.com/GoogleCloudPlatform/sapagent/internal/usagemetrics"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/commandlineexecutor"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"
)

type (
	// WriteFileFunc provides a testable replacement for os.WriteFile.
	WriteFileFunc func(string, []byte, os.FileMode) error

	// ReadFileFunc provides a testable replacement for os.ReadFile.
	ReadFileFunc func(string) ([]byte, error)

	// MkdirAllFunc provides a testable replacement for os.MkdirAll.
	MkdirAllFunc func(string, os.FileMode) error
)

const (
	hyperThreadingDefault = "default"
	hyperThreadingOn      = "on"
	hyperThreadingOff     = "off"

	dateTimeFormat = "2006-01-02T15:04:05Z"

	operationRegenerateFile   = "REGENERATE_FILE"
	operationRegenerateKeyVal = "REGENERATE_KEY_VALUE"
	operationMissingKeyVal    = "MISSING_KEY_VALUE"
	operationRemoveLine       = "REMOVE_LINE"
	operationRemoveValue      = "REMOVE_VALUE"
	operationLogMessage       = "LOG_MESSAGE"

	tunedMainConfPath     = "/etc/tuned/tuned-main.conf"
	tunedLegacyProfileDir = "/etc/tuned"
	tunedNewProfileDir    = "/etc/tuned/profiles"
)

type diff struct {
	Filename  string `json:"filename"`
	Operation string `json:"operation"`
	Got       string `json:"got"`
	Want      string `json:"want"`
}

// ConfigRule describes a single configuration parameter, expected/current value, and reboot requirement.
type ConfigRule struct {
	Category       string `json:"category"`
	TargetFile     string `json:"target_file"`
	ParameterKey   string `json:"parameter_key"`
	ExpectedValue  string `json:"expected_value"`
	CurrentValue   string `json:"current_value"`
	RebootRequired bool   `json:"reboot_required"`
}

// DescribeOutput represents the JSON output format for configureinstance -describe.
type DescribeOutput struct {
	Series string       `json:"series"`
	Rules  []ConfigRule `json:"rules"`
}

// ConfigureInstance has args for configureinstance subcommands.
type ConfigureInstance struct {
	Apply          bool   `json:"apply,string"`
	Check          bool   `json:"check,string"`
	Describe       bool   `json:"describe,string"`
	Format         string `json:"format"`
	MachineType    string `json:"overrideType"`
	HyperThreading string `json:"hyperThreading"`
	PrintDiff      bool   `json:"printDiff,string"`
	Help           bool   `json:"help,string"`
	LogPath        string `json:"log-path"`
	TimeoutSec     int    `json:"timeoutSec"`

	WriteFile   WriteFileFunc
	ReadFile    ReadFileFunc
	MkdirAll    MkdirAllFunc
	ExecuteFunc commandlineexecutor.Execute
	IIOTEParams *onetime.InternallyInvokedOTE
	diffs       []diff
	oteLogger   *onetime.OTELogger
}

// Name implements the subcommand interface for configureinstance.
func (*ConfigureInstance) Name() string { return "configureinstance" }

// Synopsis implements the subcommand interface for configureinstance.
func (*ConfigureInstance) Synopsis() string {
	return "check and apply OS settings to support SAP HANA workloads"
}

// Usage implements the subcommand interface for configureinstance.
func (*ConfigureInstance) Usage() string {
	return `Usage: configureinstance <subcommand> [args]

  Subcommands:
    -check	Check settings and print errors, but do not apply any changes
    -apply	Make changes as necessary to the settings
    -describe	Print all configuration parameters, target files, expected values, and reboot requirements

  Args (optional):
    [-format="csv"]		Format for describe output: csv or json
    [-overrideType="type"]	Override the machine type (by default this is retrieved from metadata)
    [-hyperThreading="on"]	Sets hyper threading settings for X4 machines
                              	Possible values: ["on", "off"]
    [-printDiff=false]		If true, prints all configuration diffs and log messages to stdout as JSON
    [-log-path="/var/log/google-cloud-sap-agent/configureinstance.log"]			The full linux log path to write the log file (optional).
		                            Default value is /var/log/google-cloud-sap-agent/configureinstance.log

  Global options:
    [-h]` + "\n"
}

// SetFlags implements the subcommand interface for configureinstance.
func (c *ConfigureInstance) SetFlags(fs *flag.FlagSet) {
	fs.BoolVar(&c.Check, "check", false, "Check settings and print errors, but do not apply any changes")
	fs.BoolVar(&c.Apply, "apply", false, "Apply changes as necessary to the settings")
	fs.BoolVar(&c.Describe, "describe", false, "Print all configuration parameters, target files, expected values, and reboot requirements")
	fs.StringVar(&c.Format, "format", "csv", "Format for describe output: csv or json")
	fs.BoolVar(&c.PrintDiff, "printDiff", false, "Prints all configuration diffs and log messages to stdout as JSON")
	fs.StringVar(&c.MachineType, "overrideType", "", "Bypass the metadata machine type lookup")
	fs.StringVar(&c.HyperThreading, "hyperThreading", "on", "Sets hyper threading settings for X4 machines")
	fs.StringVar(&c.LogPath, "log-path", "", "The log path to write the log file (optional), default value is /var/log/google-cloud-sap-agent/configureinstance.log")
	fs.IntVar(&c.TimeoutSec, "timeoutSec", 300, "The timeout in seconds for long-running command line executions")
	fs.BoolVar(&c.Help, "h", false, "Displays help")
}

// Execute implements the subcommand interface for configureinstance.
func (c *ConfigureInstance) Execute(ctx context.Context, f *flag.FlagSet, args ...any) subcommands.ExitStatus {
	_, cloudProps, exitStatus, completed := onetime.Init(ctx, onetime.InitOptions{
		Name:     c.Name(),
		Help:     c.Help,
		Fs:       f,
		LogLevel: "info",
		LogPath:  c.LogPath,
		IIOTE:    c.IIOTEParams,
	}, args...)
	if !completed {
		return exitStatus
	}
	if c.WriteFile == nil {
		c.WriteFile = os.WriteFile
	}
	if c.ReadFile == nil {
		c.ReadFile = os.ReadFile
	}
	if c.MkdirAll == nil {
		c.MkdirAll = os.MkdirAll
	}
	if c.ExecuteFunc == nil {
		c.ExecuteFunc = commandlineexecutor.ExecuteCommand
	}

	status, msg := c.Run(ctx, onetime.CreateRunOptions(cloudProps, false))
	if msg != "" {
		c.LogToBoth(ctx, msg)
	}
	if status == subcommands.ExitFailure {
		c.oteLogger.LogUsageError(usagemetrics.ConfigureInstanceFailure)
	}
	c.LogToBoth(ctx, fmt.Sprintf("\nDetailed logs are at %s", onetime.LogFilePath(c.Name(), c.IIOTEParams)))
	if c.PrintDiff {
		if jsonDiffs, err := json.MarshalIndent(c.diffs, "", "  "); err != nil {
			message := "ConfigureInstance failed to marshal diffs"
			c.LogToBoth(ctx, message)
		} else {
			c.oteLogger.LogMessageToConsole(string(jsonDiffs))
		}
	}
	return status
}

/* LINT.IfChange(supported_machine_types) */

// IsSupportedMachineType checks if the configureinstance subcommand provides support
// for the machine type (used by check, apply, and describe subcommands).
func (c *ConfigureInstance) IsSupportedMachineType() bool {
	return strings.HasPrefix(c.MachineType, "x4") || strings.HasPrefix(c.MachineType, "x5")
}

/* LINT.ThenChange(:configure_handler_machine_types) */

// Run performs the functionality specified by the configureinstance subcommand.
//
// Return values:
//   - subcommands.ExitStatus: The exit status of the subcommand.
//   - string: A message providing additional details about the exit status.
func (c *ConfigureInstance) Run(ctx context.Context, opts *onetime.RunOptions) (subcommands.ExitStatus, string) {
	c.oteLogger = onetime.CreateOTELogger(opts.DaemonMode)
	c.setDefaults()
	modeCount := 0
	if c.Check {
		modeCount++
	}
	if c.Apply {
		modeCount++
	}
	if c.Describe {
		modeCount++
	}
	if modeCount != 1 {
		return subcommands.ExitUsageError, "ConfigureInstance Usage Error: exactly one of -check, -apply, or -describe must be specified"
	}
	if c.Describe && !slices.Contains([]string{"csv", "json"}, strings.ToLower(c.Format)) {
		return subcommands.ExitUsageError, `ConfigureInstance Usage Error: -format must be one of ["csv", "json"]`
	}
	if !slices.Contains([]string{hyperThreadingDefault, hyperThreadingOn, hyperThreadingOff}, c.HyperThreading) {
		return subcommands.ExitUsageError, `ConfigureInstance Usage Error: hyperThreading must be one of ["on", "off"]`
	}
	if c.MachineType == "" {
		c.MachineType = opts.CloudProperties.MachineType
	}
	return c.configureInstanceHandler(ctx)
}

// setDefaults sets default values. These will not be set by the flag defaults if coming from guestactions.
func (c *ConfigureInstance) setDefaults() {
	if c.Format == "" {
		c.Format = "csv"
	}
	if c.HyperThreading == "" {
		c.HyperThreading = hyperThreadingOn
	}
	if c.TimeoutSec == 0 {
		c.TimeoutSec = 300
	}
}

// configureInstanceHandler checks and applies OS settings
// depending on the machine type.
func (c *ConfigureInstance) configureInstanceHandler(ctx context.Context) (subcommands.ExitStatus, string) {
	if c.oteLogger == nil {
		c.oteLogger = onetime.CreateOTELogger(false)
	}
	if c.ExecuteFunc == nil {
		c.ExecuteFunc = commandlineexecutor.ExecuteCommand
	}
	if c.ReadFile == nil {
		c.ReadFile = os.ReadFile
	}
	c.LogToBoth(ctx, fmt.Sprintf("ConfigureInstance starting: %s", strings.Join(os.Args, " ")))
	c.oteLogger.LogUsageAction(usagemetrics.ConfigureInstanceStarted)
	rebootRequired := false
	var err error

	log.CtxLogger(ctx).Infof("Using machine type: %s", c.MachineType)
	/* LINT.IfChange(configure_handler_machine_types) */
	switch {
	case strings.HasPrefix(c.MachineType, "x4"):
		if c.Describe {
			return c.describeX4(ctx)
		}
		if rebootRequired, err = c.configureX4(ctx); err != nil {
			return subcommands.ExitFailure, err.Error()
		}
	case strings.HasPrefix(c.MachineType, "x5"):
		if c.Describe {
			return c.describeX5(ctx)
		}
		if rebootRequired, err = c.configureX5(ctx); err != nil {
			return subcommands.ExitFailure, err.Error()
		}
	default:
		return subcommands.ExitUsageError, fmt.Sprintf("ConfigureInstance Usage Error: this machine type (%s) is not currently supported for automatic configuration", c.MachineType)
	}
	/* LINT.ThenChange(:supported_machine_types) */

	c.oteLogger.LogUsageAction(usagemetrics.ConfigureInstanceFinished)
	if c.Check {
		c.oteLogger.LogUsageAction(usagemetrics.ConfigureInstanceCheckFinished)
	}
	if c.Apply {
		c.oteLogger.LogUsageAction(usagemetrics.ConfigureInstanceApplyFinished)
	}
	exitStatus := subcommands.ExitSuccess
	if c.Apply || (c.Check && !rebootRequired) {
		message := "ConfigureInstance: SUCCESS"
		c.LogToBoth(ctx, message)
	}
	if c.Apply && rebootRequired {
		message := "\nPlease note that a reboot is required for the changes to take effect."
		c.LogToBoth(ctx, message)
	}
	if c.Check && rebootRequired {
		message := "ConfigureInstance: Your system configuration doesn't match best practice for your instance type. Please run 'configureinstance -apply' to fix."
		c.LogToBoth(ctx, message)
		exitStatus = subcommands.ExitFailure
	}
	return exitStatus, ""
}

// LogToBoth prints to the console and writes an INFO msg to the log file.
func (c *ConfigureInstance) LogToBoth(ctx context.Context, msg string) {
	if c.PrintDiff {
		c.diffs = append(c.diffs, diff{Filename: "", Got: msg, Want: "", Operation: operationLogMessage})
	} else {
		c.oteLogger.LogMessageToConsole(msg)
	}
	log.CtxLogger(ctx).Info(msg)
}

// backupAndWriteFile stores a backup of the file with a timestamp and writes
// the new contents to the file, creating any directories that don't exist.
func (c *ConfigureInstance) backupAndWriteFile(ctx context.Context, filePath string, data []byte, perm os.FileMode) error {
	if err := c.MkdirAll(path.Dir(filePath), perm); err != nil {
		c.LogToBoth(ctx, fmt.Sprintf("Failed to create directories %s: %v", path.Dir(filePath), err))
		return err
	}
	backup := fmt.Sprintf("%s-old-%s", filePath, time.Now().Format(dateTimeFormat))
	if res := c.ExecuteFunc(ctx, commandlineexecutor.Params{Executable: "cp", ArgsToSplit: fmt.Sprintf("%s %s", filePath, backup)}); res.ExitCode != 0 {
		log.CtxLogger(ctx).Infof("'cp %s %s' failed, continuing with write, code: %d, stderr: %s", filePath, backup, res.ExitCode, res.StdErr)
	}
	return c.WriteFile(filePath, data, perm)
}

// removeLines verifies lines of filePath and comments out any lines containing
// the substrings present in removeLines. Returns true if any line is removed.
// removeLines should be formatted with the longest substring key to be
// removed to avoid removing other lines. If the line is already commented out,
// it is not removed.
func (c *ConfigureInstance) removeLines(ctx context.Context, filePath string, removeLines []string) (bool, error) {
	fileLines, err := c.ReadFile(filePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	regenerate := false
	gotLines := strings.Split(string(fileLines), "\n")
	for _, remove := range removeLines {
		for i, got := range gotLines {
			if strings.Contains(got, remove) && !strings.HasPrefix(got, "#") {
				log.CtxLogger(ctx).Infof("%s is out of date. Line: '%s' should be commented out", filePath, got)
				gotLines[i] = "#" + got
				regenerate = true
				c.diffs = append(c.diffs, diff{Filename: filePath, Got: got, Want: gotLines[i], Operation: operationRemoveLine})
			}
		}
	}

	if regenerate {
		if c.Check {
			log.CtxLogger(ctx).Infof("To regenerate %s, run 'configureinstance -apply'.", filePath)
		} else {
			log.CtxLogger(ctx).Infof("Regenerating %s.", filePath)

			if err := c.backupAndWriteFile(ctx, filePath, []byte(strings.Join(gotLines, "\n")), 0644); err != nil {
				return false, err
			}
		}
		return true, nil
	}

	log.CtxLogger(ctx).Infof("%s is up to date", filePath)
	return false, nil
}

// removeValues verifies lines of filePath and removes any values from the
// key if they are present. Returns true if any line is regenerated.
// removeLines should be formatted as a single key/value: 'key=value',
// where the value will be removed from the key.
func (c *ConfigureInstance) removeValues(ctx context.Context, filePath string, removeLines []string) (bool, error) {
	fileLines, err := c.ReadFile(filePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	regenerate := false
	gotLines := strings.Split(string(fileLines), "\n")
	for _, remove := range removeLines {
		split := strings.SplitN(remove, "=", 2)
		if len(split) != 2 {
			return false, fmt.Errorf("removeLines should be formatted as 'key=value', got: '%s'", remove)
		}
		key := split[0]
		value := split[1]
		for i, got := range gotLines {
			if strings.Contains(got, key) && strings.Contains(got, value) {
				log.CtxLogger(ctx).Infof("%s is out of date. Value: '%s' should be removed from Key: '%s', Got: %s", filePath, value, key, got)
				// Handle the replace if it's the first value or later in the list.
				gotLines[i] = strings.ReplaceAll(gotLines[i], " "+value, "")
				gotLines[i] = strings.ReplaceAll(gotLines[i], "="+value, "=")
				regenerate = true
				c.diffs = append(c.diffs, diff{Filename: filePath, Got: got, Want: gotLines[i], Operation: operationRemoveValue})
			}
		}
	}

	if regenerate {
		if c.Check {
			log.CtxLogger(ctx).Infof("To regenerate %s, run 'configureinstance -apply'.", filePath)
		} else {
			log.CtxLogger(ctx).Infof("Regenerating %s.", filePath)
			if err := c.backupAndWriteFile(ctx, filePath, []byte(strings.Join(gotLines, "\n")), 0644); err != nil {
				return false, err
			}
		}
		return true, nil
	}

	log.CtxLogger(ctx).Infof("%s is up to date", filePath)
	return false, nil
}

// checkAndRegenerateFile verifies the contents of filePath and regenerates the
// entire file if it is out of date. Returns true if the file is regenerated.
func (c *ConfigureInstance) checkAndRegenerateFile(ctx context.Context, filePath string, want []byte) (bool, error) {
	got, err := c.ReadFile(filePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if errors.Is(err, os.ErrNotExist) || !bytes.Equal(got, want) {
		log.CtxLogger(ctx).Infow("File is out of date.", "filePath", filePath, "got", string(got), "want", string(want))
		c.diffs = append(c.diffs, diff{Filename: filePath, Got: string(got), Want: string(want), Operation: operationRegenerateFile})
		if c.Check {
			log.CtxLogger(ctx).Infof("To regenerate %s, run 'configureinstance -apply'.", filePath)
		} else {
			log.CtxLogger(ctx).Infof("Regenerating %s.", filePath)
			if err := c.backupAndWriteFile(ctx, filePath, want, 0644); err != nil {
				return false, err
			}
		}
		return true, nil
	}
	log.CtxLogger(ctx).Infof("%s is up to date", filePath)
	return false, nil
}

// checkAndRegenerateLines verifies lines of filePath and regenerates the
// lines if they are out of date. Returns true if any line is regenerated.
// wantLines should be formatted as either a single key/value: 'key=value',
// or multiple values for one key: 'key="value1 value2 value3"'.
func (c *ConfigureInstance) checkAndRegenerateLines(ctx context.Context, filePath string, wantLines []string) (bool, error) {
	fileLines, err := c.ReadFile(filePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	regenerate := false
	gotLines := strings.Split(string(fileLines), "\n")
	for _, want := range wantLines {
		key := strings.Split(want, "=")[0]
		found := false
		for i, got := range gotLines {
			// The line in the file may be commented out, or have an improper value.
			// Check if the key is anywhere in the line before regenerating.
			if strings.Contains(got, key) {
				found = true
				if got != want {
					var updated bool
					if updated, gotLines[i] = regenerateLine(ctx, got, want); updated == true {
						log.CtxLogger(ctx).Infof("%s is out of date. Got: '%s', want: '%s'", filePath, got, gotLines[i])
						regenerate = true
						c.diffs = append(c.diffs, diff{Filename: filePath, Got: got, Want: gotLines[i], Operation: operationRegenerateKeyVal})
					}
				}
			}
		}
		// If the key is missing entirely, add it to the end of the file.
		if !found {
			log.CtxLogger(ctx).Infof("%s is out of date. Missing line: '%s'", filePath, want)
			gotLines = append(gotLines, want+"\n")
			regenerate = true
			c.diffs = append(c.diffs, diff{Filename: filePath, Got: "", Want: want, Operation: operationMissingKeyVal})
		}
	}

	if regenerate {
		if c.Check {
			log.CtxLogger(ctx).Infof("To regenerate %s, run 'configureinstance -apply'.", filePath)
		} else {
			log.CtxLogger(ctx).Infof("Regenerating %s.", filePath)
			if err := c.backupAndWriteFile(ctx, filePath, []byte(strings.Join(gotLines, "\n")), 0644); err != nil {
				return false, err
			}
		}
		return true, nil
	}

	log.CtxLogger(ctx).Infof("%s is up to date", filePath)
	return false, nil
}

// regenerateLine will override values in 'got' provided by 'want,' while
// preserving any original values not present in 'want'.
// 'want' should be formatted as either a single key/value: 'key=value',
// or multiple values for one key: 'key="value1 value2=4 value3=5"'.
// Returns true if a substitution occurred.
func regenerateLine(ctx context.Context, got, want string) (bool, string) {
	if got == want {
		return false, got
	}
	// Single value, just replace 'got' with 'want'.
	if !strings.Contains(got, " ") && !strings.Contains(want, " ") {
		return true, want
	}
	// Multiple values will iterate through each, applying changes if necessary.
	split := strings.SplitN(want, "=", 2)
	if len(split) != 2 {
		log.CtxLogger(ctx).Errorf("Invalid format for want: '%s'", want)
		return false, got
	}
	values := strings.Trim(split[1], `"`)
	updated := false
	for _, val := range strings.Split(values, " ") {
		if strings.Contains(got, val) {
			continue
		}

		split := strings.Split(val, "=")
		if len(split) == 2 {
			key := split[0]
			val := split[1]
			re := regexp.MustCompile(`([\s\"]` + key + `=)[^\s\"]*`)
			log.CtxLogger(ctx).Infof("Replacing value in line. Got: %s, re: %s, val: %s", got, re.String(), val)
			got = re.ReplaceAllString(got, "${1}"+val)
		}

		// If not found, append to the end of 'got'.
		if !strings.Contains(got, val) {
			log.CtxLogger(ctx).Infof("Missing value. Got: '%s', want: '%s'", got, val)
			got = strings.TrimSuffix(got, `"`) + fmt.Sprintf(` %s"`, val)
		}
		updated = true
	}
	return updated, got
}

var (
	saptuneSolutionRegex        = regexp.MustCompile(`(?i)enabled Solution:[ \t]*([^\r\n]+)`)
	saptuneNotesRegex           = regexp.MustCompile(`(?i)additional enabled Notes:[ \t]*([^\r\n]+)`)
	rhelMinVersionTunedProfiles = semver.MustParse("10.0")
)

func parseSaptuneSolution(stdout string) string {
	if match := saptuneSolutionRegex.FindStringSubmatch(stdout); len(match) > 1 {
		val := strings.TrimSpace(match[1])
		val = strings.TrimSpace(strings.Split(val, "(")[0])
		if val != "" && !strings.EqualFold(val, "NONE") {
			return val
		}
	}
	trimmed := strings.TrimSpace(stdout)
	if trimmed != "" && !strings.Contains(trimmed, "\n") {
		trimmed = strings.TrimSpace(strings.Split(trimmed, "(")[0])
		if trimmed != "" && !strings.EqualFold(trimmed, "NONE") {
			return trimmed
		}
	}
	return "NOT_SET"
}

func parseSaptuneNotes(stdout string) string {
	if match := saptuneNotesRegex.FindStringSubmatch(stdout); len(match) > 1 {
		val := strings.TrimSpace(match[1])
		val = strings.TrimSpace(strings.Split(val, "(")[0])
		if val != "" && !strings.EqualFold(val, "NONE") {
			return val
		}
	}
	return "NOT_SET"
}

func containsWord(s, word string) bool {
	for _, w := range strings.Fields(s) {
		if w == word {
			return true
		}
	}
	return false
}

// formatDescribeOutput formats the collected configuration rules as CSV or JSON.
func (c *ConfigureInstance) formatDescribeOutput(series string, rules []ConfigRule) (subcommands.ExitStatus, string) {
	if strings.ToLower(c.Format) == "json" {
		out := DescribeOutput{
			Series: series,
			Rules:  rules,
		}
		b, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return subcommands.ExitFailure, fmt.Sprintf("failed to marshal json: %v", err)
		}
		return subcommands.ExitSuccess, string(b)
	}

	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	w.Write([]string{"Series", "Category", "TargetFile", "ParameterKey", "ExpectedValue", "CurrentValue", "RebootRequired"})
	for _, r := range rules {
		rebootStr := "NO"
		if r.RebootRequired {
			rebootStr = "YES"
		}
		w.Write([]string{series, r.Category, r.TargetFile, r.ParameterKey, r.ExpectedValue, r.CurrentValue, rebootStr})
	}
	w.Flush()
	return subcommands.ExitSuccess, buf.String()
}

// readCurrentLineValue finds the current line value for a given key in a file.
func (c *ConfigureInstance) readCurrentLineValue(filePath, key string) string {
	if c.ReadFile == nil {
		c.ReadFile = os.ReadFile
	}
	data, err := c.ReadFile(filePath)
	if err != nil {
		return "NOT_SET"
	}
	hasComment := false
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			uncommented := strings.TrimSpace(strings.TrimPrefix(trimmed, "#"))
			if strings.Contains(uncommented, key) {
				hasComment = true
			}
			continue
		}
		if strings.Contains(trimmed, key) {
			parts := strings.SplitN(trimmed, "=", 2)
			if len(parts) == 2 {
				return strings.TrimSpace(parts[1])
			}
			return trimmed
		}
	}
	if hasComment {
		return "<COMMENTED_OUT>"
	}
	return "NOT_SET"
}

// readCurrentFileContent reads the entire content of a file or returns NOT_SET.
func (c *ConfigureInstance) readCurrentFileContent(filePath string) string {
	if c.ReadFile == nil {
		c.ReadFile = os.ReadFile
	}
	data, err := c.ReadFile(filePath)
	if err != nil {
		return "NOT_SET"
	}
	return strings.TrimSpace(string(data))
}

// tunedProfilePath returns the full path to tuned.conf for the given profile.
// It checks profile_dirs in /etc/tuned/tuned-main.conf first, then falls back
// to RHEL version detection (RHEL 10+ uses /etc/tuned/profiles/).
func (c *ConfigureInstance) tunedProfilePath(ctx context.Context, osRelease, profile string) string {
	if c.ReadFile == nil {
		c.ReadFile = os.ReadFile
	}
	if data, err := c.ReadFile(tunedMainConfPath); err == nil {
		if dir, ok := parseTunedProfileDir(string(data)); ok {
			p := path.Join(dir, profile, "tuned.conf")
			log.CtxLogger(ctx).Infof("Resolved tuned profile path from %s: %s", tunedMainConfPath, p)
			return p
		}
	}
	if strings.Contains(osRelease, "Red Hat Enterprise Linux") {
		if matches := versionRegex.FindStringSubmatch(osRelease); len(matches) == 2 && matches[1] != "" {
			if version, err := semver.NewVersion(matches[1]); err == nil && version.GreaterThanEqual(rhelMinVersionTunedProfiles) {
				p := path.Join(tunedNewProfileDir, profile, "tuned.conf")
				log.CtxLogger(ctx).Infof("Resolved tuned profile path from RHEL version %s: %s", matches[1], p)
				return p
			}
		}
	}
	return path.Join(tunedLegacyProfileDir, profile, "tuned.conf")
}

// parseTunedProfileDir extracts the user profile directory from tuned-main.conf's
// profile_dirs directive, iterating in reverse so later entries take precedence
// (matching TuneD behavior).
func parseTunedProfileDir(mainConf string) (string, bool) {
	for _, line := range strings.Split(mainConf, "\n") {
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 || strings.TrimSpace(parts[0]) != "profile_dirs" {
			continue
		}
		dirs := strings.FieldsFunc(parts[1], func(r rune) bool {
			return r == ',' || r == ';'
		})
		for i := len(dirs) - 1; i >= 0; i-- {
			dir := path.Clean(strings.TrimSpace(dirs[i]))
			if dir == tunedNewProfileDir || dir == tunedLegacyProfileDir {
				return dir, true
			}
		}
	}
	return "", false
}
