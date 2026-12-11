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

// Package configurebackint implements OTE mode for editing JSON configuration
// files for Backint and migrating to JSON from the old agent's TXT
// configuration. TXT configuration files are never updated from this OTE.
package configurebackint

import (
	"context"
	_ "embed"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"flag"
	wpb "google.golang.org/protobuf/types/known/wrapperspb"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/encoding/protojson"
	"github.com/google/subcommands"
	"github.com/GoogleCloudPlatform/sapagent/internal/backint/configuration"
	"github.com/GoogleCloudPlatform/sapagent/internal/onetime"
	"github.com/GoogleCloudPlatform/sapagent/internal/usagemetrics"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/commandlineexecutor"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"

	bpb "github.com/GoogleCloudPlatform/sapagent/protos/backint"
)

const (
	// agentBinary is the installed path of the Google Cloud Agent for SAP binary.
	agentBinary = "/usr/bin/google_cloud_sap_agent"

	// ownerMarkerEnv is set in the environment of the configurebackint run that
	// a root run starts as the file owner. It stops that run from starting another one.
	ownerMarkerEnv = "GOOGLE_CLOUD_SAP_AGENT_CONFIGUREBACKINT_OWNER_MARKER"

	// ownerRunTimeoutSec is the time limit, in seconds, for the configurebackint
	// run as the file owner.
	ownerRunTimeoutSec = 300

	// uidLookupTimeoutSec is the time limit, in seconds, for resolving a UID
	// via getent when user.LookupId cannot find non-local accounts.
	uidLookupTimeoutSec = 30
)

type (
	// statFunc provides a testable replacement for unix.Stat and unix.Lstat.
	statFunc func(string, *unix.Stat_t) error

	// readFileFunc provides a testable replacement for os.ReadFile.
	readFileFunc func(string) ([]byte, error)

	// writeAndChownFunc provides a testable replacement for writeAndChownFile.
	writeAndChownFunc func(file string, data []byte, permissions os.FileMode, uid, gid int, noFollow, noFollowAncestors bool) error
)

// ConfigureBackint has args for configurebackint subcommands.
type ConfigureBackint struct {
	fileName string
	help     bool

	bucket, recoveryBucket, folderPrefix, recoveryFolderPrefix                  string
	encryptionKey, kmsKey, logLevel, LogPath, serviceAccountKey, clientEndpoint string
	parallelStreams, threads, retries, bufferSizeMb, rateLimitMb                int64
	logDelaySec, fileReadTimeoutMs, retryBackoffInitial, retryBackoffMax        int64
	retryBackoffMultiplier                                                      float64
	compress, logToCloud                                                        bool

	stat          statFunc
	lstat         statFunc
	evalSymlinks  func(string) (string, error)
	getwd         func() (string, error)
	readFile      readFileFunc
	writeAndChown writeAndChownFunc
	geteuid       func() int
	getegid       func() int
	getgroups     func() ([]int, error)
	lookupUID     func(string) (*user.User, error)
	exec          commandlineexecutor.Execute
}

// Name implements the subcommand interface for configurebackint.
func (*ConfigureBackint) Name() string { return "configurebackint" }

// Synopsis implements the subcommand interface for configurebackint.
func (*ConfigureBackint) Synopsis() string {
	return "edit Backint JSON configuration files and migrate from legacy agent's TXT configuration files"
}

// Usage implements the subcommand interface for configurebackint.
func (*ConfigureBackint) Usage() string {
	return `Usage: configurebackint -f=<path/to/backint/parameters.json|path/to/backint/parameters.txt>

	[-bucket=<bucket-name>] [-recovery_bucket=<bucket-name>] [-log_to_cloud=<false>] [-log_level=<"INFO">]
	[-compress=<false>] [-encryption_key=</path/to/key/file>] [-kms_key=</path/to/key/file>]
	[-retries=<5>] [-parallel_streams=<1>] [-rate_limit_mb=<0>] [-service_account_key=</path/to/key/file>]
	[-threads=<64>] [-file_read_timeout_ms=<60000>]	[-buffer_size_mb=<100>]
	[-retry_backoff_initial=<10>]	[-retry_backoff_max=<300>] [-retry_backoff_multiplier=<2>]
	[-log_delay_sec=<60>]	[-client_endpoint=<"custom.endpoint.com">]
	[-folder_prefix=<"prefix/path">] [-recovery_folder_prefix=<"prefix/path">]
	[-log-path=<log-path>] [-h]` + "\n"
}

// SetFlags implements the subcommand interface for configurebackint.
func (c *ConfigureBackint) SetFlags(fs *flag.FlagSet) {
	fs.StringVar(&c.fileName, "f", "", "Path to the JSON or TXT configuration file")
	fs.BoolVar(&c.help, "h", false, "Displays help")

	// Using underscores for config parameters to match the proto values.
	fs.StringVar(&c.bucket, "bucket", "", "Specify the name of the Cloud Storage bucket that the Google Cloud's Agent for SAP writes to and reads from.")
	fs.StringVar(&c.recoveryBucket, "recovery_bucket", "", "Specify the name of the Cloud Storage bucket that the Google Cloud's Agent for SAP writes to and reads from for RESTORE operations.")
	fs.BoolVar(&c.logToCloud, "log_to_cloud", false, "To redirect the Backint related logs of Google Cloud's Agent for SAP, to Cloud Logging, specify true.")
	fs.StringVar(&c.logLevel, "log_level", "", "Specify the logging level for the Backint feature of Google Cloud's Agent for SAP.")
	fs.BoolVar(&c.compress, "compress", false, "Specify whether or not Google Cloud's Agent for SAP is to enable compression while writing backups to the Cloud Storage bucket.")
	fs.StringVar(&c.encryptionKey, "encryption_key", "", "Specify the path to the customer-supplied encryption key that you've configured your Cloud Storage bucket to use to encrypt backups.")
	fs.StringVar(&c.kmsKey, "kms_key", "", "Specify the path to the customer-managed encryption key that you've configured your Cloud Storage bucket to use to encrypt backups.")
	fs.Int64Var(&c.retries, "retries", 0, "Specifies the maximum number of times that Google Cloud's Agent for SAP retries a failed attempt to read or write to Cloud Storage.")
	fs.Int64Var(&c.parallelStreams, "parallel_streams", 0, "Specify to enable parallel upload and specifies the maximum number of parallel upload streams that Google Cloud's Agent for SAP can use.")
	fs.Int64Var(&c.rateLimitMb, "rate_limit_mb", 0, "Specify the upper limit, in MB, for the outbound network bandwidth of Compute Engine during backup or restore operations.")
	fs.StringVar(&c.serviceAccountKey, "service_account_key", "", "If Google Cloud's Agent for SAP is not running on a Compute Engine VM, then specify the fully-qualified path to the JSON-encoded Google Cloud service account.")
	fs.Int64Var(&c.threads, "threads", 0, "Specify the number of worker threads.")
	fs.Int64Var(&c.fileReadTimeoutMs, "file_read_timeout_ms", 0, "Specify the maximum amount of time, in milliseconds, that Google Cloud's Agent for SAP waits to open the backup file.")
	fs.Int64Var(&c.bufferSizeMb, "buffer_size_mb", 0, "Specify this parameter to control the size of HTTPS requests to Cloud Storage during backup or restore operations.")
	fs.Int64Var(&c.retryBackoffInitial, "retry_backoff_initial", 0, "Specify the initial value, in seconds, for the retry period used in the exponential backoff network retries.")
	fs.Int64Var(&c.retryBackoffMax, "retry_backoff_max", 0, "Specify the maximum value, in seconds, for the retry period used in the exponential backoff network retries.")
	fs.Float64Var(&c.retryBackoffMultiplier, "retry_backoff_multiplier", 0, "Specify the multiplier for the retry period used in the exponential backoff network retries.")
	fs.Int64Var(&c.logDelaySec, "log_delay_sec", 0, "Specify the logging delay, in seconds, for progress updates during reads and writes to the Cloud Storage bucket.")
	fs.StringVar(&c.clientEndpoint, "client_endpoint", "", "Specify the endpoint of the Cloud Storage client.")
	fs.StringVar(&c.folderPrefix, "folder_prefix", "", "Specify the folder prefix of the Cloud Storage bucket that the Google Cloud's Agent for SAP writes to and reads from.")
	fs.StringVar(&c.recoveryFolderPrefix, "recovery_folder_prefix", "", "Specify the folder prefix of the Cloud Storage bucket that the Google Cloud's Agent for SAP writes to and reads from for RESTORE operations.")
	fs.StringVar(&c.LogPath, "log-path", "", "The log path to write the log file (optional), defaults to /var/log/google-cloud-sap-agent/configurebackint.log for root or ~/.local/state/google-cloud-sap-agent/configurebackint.log for non-root users")
}

// Execute implements the subcommand interface for configurebackint.
func (c *ConfigureBackint) Execute(ctx context.Context, f *flag.FlagSet, args ...any) subcommands.ExitStatus {
	_, _, exitStatus, completed := onetime.Init(ctx, onetime.InitOptions{
		Name:     c.Name(),
		Help:     c.help,
		Fs:       f,
		LogLevel: c.logLevel,
		LogPath:  c.LogPath,
	}, args...)
	if !completed {
		return exitStatus
	}

	return c.run(ctx, f)
}

func (c *ConfigureBackint) run(ctx context.Context, f *flag.FlagSet) subcommands.ExitStatus {
	if c.fileName == "" {
		fmt.Printf("-f must be specified.\n%s\n", c.Usage())
		log.CtxLogger(ctx).Errorf("-f must be specified")
		return subcommands.ExitUsageError
	}

	if c.stat == nil {
		c.stat = unix.Stat
	}
	if c.lstat == nil {
		c.lstat = unix.Lstat
	}
	if c.evalSymlinks == nil {
		c.evalSymlinks = filepath.EvalSymlinks
	}
	if c.getwd == nil {
		c.getwd = os.Getwd
	}
	if c.readFile == nil {
		c.readFile = os.ReadFile
	}
	if c.writeAndChown == nil {
		c.writeAndChown = writeAndChownFile
	}
	if c.lookupUID == nil {
		c.lookupUID = user.LookupId
	}
	if c.exec == nil {
		c.exec = commandlineexecutor.ExecuteCommand
	}

	// configurebackint should not operate as root on paths owned by a non-root
	// user, so a root run hands execution over to the path owner.
	if c.isRoot() {
		targetUID, canonicalFile, err := c.findNonRootOwner(c.fileName)
		if err != nil {
			fmt.Println("Backint configuration: FAILED, detailed logs are at /var/log/google-cloud-sap-agent/configurebackint.log")
			log.CtxLogger(ctx).Errorw("ConfigureBackint failed", "fileName", c.fileName, "err", err)
			usagemetrics.Error(usagemetrics.ConfigureBackintFailure)
			return subcommands.ExitFailure
		}
		if targetUID != 0 {
			exitStatus, err := c.runAsOwner(ctx, f, targetUID)
			if err != nil {
				fmt.Println("Backint configuration: FAILED, detailed logs are at /var/log/google-cloud-sap-agent/configurebackint.log")
				log.CtxLogger(ctx).Errorw("ConfigureBackint failed", "fileName", c.fileName, "err", err)
				usagemetrics.Error(usagemetrics.ConfigureBackintFailure)
				return subcommands.ExitFailure
			}
			return exitStatus
		}
		if canonicalFile != "" {
			c.fileName = canonicalFile
		}
	}

	if err := c.configureBackintHandler(ctx, f); err != nil {
		if logFile := log.GetLogFile(); logFile != "" {
			fmt.Printf("Backint configuration: FAILED, detailed logs are at %s\n", logFile)
		} else {
			fmt.Println("Backint configuration: FAILED, detailed logs were written to console")
		}
		log.CtxLogger(ctx).Errorw("ConfigureBackint failed", "fileName", c.fileName, "err", err)
		usagemetrics.Error(usagemetrics.ConfigureBackintFailure)
		return subcommands.ExitFailure
	}
	return subcommands.ExitSuccess
}

func (c *ConfigureBackint) isRoot() bool {
	if c.geteuid != nil {
		return c.geteuid() == 0
	}
	return os.Geteuid() == 0
}

func (c *ConfigureBackint) inGroup(gid int) bool {
	if c.getegid != nil {
		if c.getegid() == gid {
			return true
		}
	} else if os.Getegid() == gid {
		return true
	}
	getgroups := c.getgroups
	if getgroups == nil {
		getgroups = os.Getgroups
	}
	groups, err := getgroups()
	if err != nil {
		return false
	}
	for _, g := range groups {
		if g == gid {
			return true
		}
	}
	return false
}

// toRawAbsPath converts filePath into an absolute path without lexically
// collapsing ".." across symlinks.
func (c *ConfigureBackint) toRawAbsPath(filePath string) (string, error) {
	if filepath.IsAbs(filePath) {
		return filePath, nil
	}
	getwd := c.getwd
	if getwd == nil {
		getwd = os.Getwd
	}
	wd, err := getwd()
	if err != nil {
		return "", fmt.Errorf("unable to determine working directory: %v", err)
	}
	trimmed := strings.TrimPrefix(filePath, "./")
	if trimmed == "" || trimmed == "." {
		return wd, nil
	}
	return strings.TrimRight(wd, "/") + "/" + trimmed, nil
}

// pathPrefixes returns all path prefixes from "/" down to rawAbsPath in
// top-down order without lexically collapsing ".." segments.
func pathPrefixes(rawAbsPath string) []string {
	prefixes := []string{"/"}
	cur := ""
	for _, seg := range strings.Split(strings.TrimPrefix(rawAbsPath, "/"), "/") {
		if seg == "" || seg == "." {
			continue
		}
		cur += "/" + seg
		prefixes = append(prefixes, cur)
	}
	return prefixes
}

// isNonRootWritableDir reports whether st represents a directory that is
// world-writable or group-writable by a non-root group. Symlink lstat entries
// (which always report mode 0777) are ignored here because their resolved
// target directory is inspected separately.
func isNonRootWritableDir(st unix.Stat_t) bool {
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return false
	}
	if st.Mode&0o002 != 0 {
		return true
	}
	return st.Gid != 0 && st.Mode&0o020 != 0
}

// inspectPathTopDown walks every component of rawAbsPath top-down from "/",
// returning the shallowest non-root UID encountered, or 0 alongside the first
// non-root-writable ancestor directory (if any) when all components are
// root-owned.
func (c *ConfigureBackint) inspectPathTopDown(rawAbsPath string) (uint32, string, error) {
	prefixes := pathPrefixes(rawAbsPath)
	unsafeDir := ""
	for i, p := range prefixes {
		isFinal := i == len(prefixes)-1
		var lst unix.Stat_t
		if err := c.lstat(p, &lst); os.IsNotExist(err) {
			if isFinal {
				return 0, "", fmt.Errorf("backint configuration file not found: %s", p)
			}
			return 0, "", fmt.Errorf("unable to stat directory %s: %v", p, err)
		} else if err != nil {
			if isFinal {
				return 0, "", fmt.Errorf("unable to stat backint configuration file: %s, err: %v", p, err)
			}
			return 0, "", fmt.Errorf("unable to stat directory %s: %v", p, err)
		}
		if lst.Uid != 0 {
			return lst.Uid, "", nil
		}
		if !isFinal && unsafeDir == "" && isNonRootWritableDir(lst) {
			unsafeDir = p
		}
		if c.stat != nil {
			var st unix.Stat_t
			if err := c.stat(p, &st); os.IsNotExist(err) {
				if isFinal {
					return 0, "", fmt.Errorf("backint configuration file not found: %s", p)
				}
				return 0, "", fmt.Errorf("unable to stat directory %s: %v", p, err)
			} else if err != nil {
				if isFinal {
					return 0, "", fmt.Errorf("unable to stat backint configuration file: %s, err: %v", p, err)
				}
				return 0, "", fmt.Errorf("unable to stat directory %s: %v", p, err)
			}
			if st.Uid != 0 {
				return st.Uid, "", nil
			}
			if !isFinal && unsafeDir == "" && isNonRootWritableDir(st) {
				unsafeDir = p
			}
		}
	}
	return 0, unsafeDir, nil
}

// splitRawParent splits rawAbsPath at its final "/" without lexically
// collapsing ".." segments.
func splitRawParent(rawAbsPath string) (string, string) {
	idx := strings.LastIndex(rawAbsPath, "/")
	if idx < 0 {
		return ".", rawAbsPath
	}
	parent := rawAbsPath[:idx]
	if parent == "" {
		parent = "/"
	}
	return parent, rawAbsPath[idx+1:]
}

// findNonRootOwner inspects filePath top-down across both its lexical path and
// its symlink-resolved path. It returns the shallowest non-root UID encountered,
// or 0 alongside a canonicalized parent path if every component is strictly
// root-owned and root-only writable.
func (c *ConfigureBackint) findNonRootOwner(filePath string) (uint32, string, error) {
	rawPath, err := c.toRawAbsPath(filePath)
	if err != nil {
		return 0, "", err
	}
	uid, unsafeDir, err := c.inspectPathTopDown(rawPath)
	if err != nil {
		return 0, "", err
	}
	if uid != 0 {
		return uid, "", nil
	}

	evalSymlinks := c.evalSymlinks
	if evalSymlinks == nil {
		evalSymlinks = filepath.EvalSymlinks
	}

	// Canonicalize parent directory symlinks (such as /var/run -> /run) while
	// preserving the final basename so writeAndChownFile still rejects a symlink
	// at the target filename itself.
	parentRaw, baseName := splitRawParent(rawPath)
	if baseName == "" || baseName == "." || baseName == ".." {
		return 0, "", fmt.Errorf("invalid backint configuration file path: %s", filePath)
	}
	resolvedParent, err := evalSymlinks(parentRaw)
	if err != nil {
		return 0, "", fmt.Errorf("unable to resolve parent directory for %s: %v", filePath, err)
	}
	if !filepath.IsAbs(resolvedParent) {
		resolvedParent, err = c.toRawAbsPath(resolvedParent)
		if err != nil {
			return 0, "", err
		}
	}
	canonicalFile := filepath.Join(resolvedParent, baseName)
	if canonicalFile != rawPath {
		uid, canonicalUnsafeDir, err := c.inspectPathTopDown(canonicalFile)
		if err != nil {
			return 0, "", err
		}
		if uid != 0 {
			return uid, "", nil
		}
		if unsafeDir == "" {
			unsafeDir = canonicalUnsafeDir
		}
	}

	resolvedFull, err := evalSymlinks(rawPath)
	if err != nil {
		return 0, "", fmt.Errorf("unable to resolve symlinks for %s: %v", filePath, err)
	}
	if !filepath.IsAbs(resolvedFull) {
		resolvedFull, err = c.toRawAbsPath(resolvedFull)
		if err != nil {
			return 0, "", err
		}
	}
	if resolvedFull != rawPath && resolvedFull != canonicalFile {
		uid, resolvedUnsafeDir, err := c.inspectPathTopDown(resolvedFull)
		if err != nil {
			return 0, "", err
		}
		if uid != 0 {
			return uid, "", nil
		}
		if unsafeDir == "" {
			unsafeDir = resolvedUnsafeDir
		}
	}

	if unsafeDir != "" {
		return 0, "", fmt.Errorf("refusing to run as root with non-root-writable directory %s in path %s; run configurebackint as a non-root user or restrict directory write permissions", unsafeDir, filePath)
	}
	return 0, canonicalFile, nil
}

// resolveUsername maps targetUID to a username via user.LookupId, falling back
// to `getent passwd <uid>` so LDAP/SSSD/NSS accounts resolve under nocgo builds.
func (c *ConfigureBackint) resolveUsername(ctx context.Context, targetUID uint32) (string, error) {
	uidStr := strconv.FormatUint(uint64(targetUID), 10)
	lookupUID := c.lookupUID
	if lookupUID == nil {
		lookupUID = user.LookupId
	}
	u, lookupErr := lookupUID(uidStr)
	if lookupErr == nil && u != nil && u.Username != "" {
		return u.Username, nil
	}

	log.CtxLogger(ctx).Warnw("user.LookupId failed, falling back to getent passwd", "uid", targetUID, "err", lookupErr)
	execFn := c.exec
	if execFn == nil {
		execFn = commandlineexecutor.ExecuteCommand
	}
	res := execFn(ctx, commandlineexecutor.Params{
		Executable: "getent",
		Args:       []string{"passwd", uidStr},
		Timeout:    uidLookupTimeoutSec,
	})
	if res.Error != nil {
		return "", fmt.Errorf("looking up user for uid %d: lookupUID err: %v, getent err: %v, stderr: %q", targetUID, lookupErr, res.Error, strings.TrimSpace(res.StdErr))
	}
	for _, line := range strings.Split(res.StdOut, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) >= 3 && fields[0] != "" && fields[2] == uidStr {
			return fields[0], nil
		}
	}
	return "", fmt.Errorf("looking up user for uid %d: lookupUID err: %v, unexpected getent output: %q", targetUID, lookupErr, strings.TrimSpace(res.StdOut))
}

// runAsOwner re-executes configurebackint under the OS user owning targetUID so
// the kernel enforces that user's permissions on all file and symlink operations.
func (c *ConfigureBackint) runAsOwner(ctx context.Context, f *flag.FlagSet, targetUID uint32) (subcommands.ExitStatus, error) {
	username, err := c.resolveUsername(ctx, targetUID)
	if err != nil {
		return subcommands.ExitFailure, err
	}
	if os.Getenv(ownerMarkerEnv) != "" {
		return subcommands.ExitFailure, fmt.Errorf("configurebackint is still root after switching to user %s, run configurebackint as user %s", username, username)
	}

	args := []string{c.Name()}
	hasFileFlag := false
	if f != nil {
		f.Visit(func(fl *flag.Flag) {
			val := fl.Value.String()
			if fl.Name == "f" {
				hasFileFlag = true
				if !filepath.IsAbs(val) {
					if rawAbs, err := c.toRawAbsPath(val); err == nil {
						val = rawAbs
					}
				}
			}
			args = append(args, fmt.Sprintf("-%s=%s", fl.Name, val))
		})
	}
	if !hasFileFlag {
		fileArg := c.fileName
		if !filepath.IsAbs(fileArg) {
			if rawAbs, err := c.toRawAbsPath(fileArg); err == nil {
				fileArg = rawAbs
			}
		}
		args = append(args, "-f="+fileArg)
	}

	fmt.Printf("configurebackint does not need root, running it as user %s.\n", username)
	log.CtxLogger(ctx).Infow("configurebackint does not need root, running as file owner", "user", username, "uid", targetUID)
	result := c.exec(ctx, commandlineexecutor.Params{
		Executable: agentBinary,
		Args:       args,
		User:       username,
		Env:        []string{ownerMarkerEnv + "=true"},
		Timeout:    ownerRunTimeoutSec,
	})
	for _, output := range []string{result.StdOut, result.StdErr} {
		if output = strings.TrimSpace(output); output != "" {
			fmt.Println(output)
			log.CtxLogger(ctx).Info(output)
		}
	}
	if result.Error != nil && !result.ExitStatusParsed {
		return subcommands.ExitFailure, fmt.Errorf("running configurebackint as user %s, run configurebackint as that user: %v", username, result.Error)
	}
	// configurebackint ran as the file owner. If it failed, it reported that itself.
	return subcommands.ExitStatus(result.ExitCode), nil
}

// configureBackintHandler edits JSON configuration files and migrates legacy
// TXT configuration files from the old agent.
func (c *ConfigureBackint) configureBackintHandler(ctx context.Context, f *flag.FlagSet) error {
	log.CtxLogger(ctx).Info("ConfigureBackint starting")
	usagemetrics.Action(usagemetrics.ConfigureBackintStarted)
	statFn := c.stat
	if statFn == nil {
		statFn = unix.Stat
	}
	var stat unix.Stat_t
	if err := statFn(c.fileName, &stat); os.IsNotExist(err) {
		return fmt.Errorf("backint configuration file not found: %s", c.fileName)
	} else if err != nil {
		return fmt.Errorf("unable to stat backint configuration file: %s, err: %v", c.fileName, err)
	}
	log.CtxLogger(ctx).Infow("Configuration file info", "fileName", c.fileName, "uid", int(stat.Uid), "gid", int(stat.Gid))

	config, err := c.unmarshalConfigFile(ctx)
	if err != nil {
		return err
	}
	config = c.updateConfig(ctx, config, f)
	chownUID, chownGID := int(stat.Uid), int(stat.Gid)
	if !c.isRoot() {
		// Non-root callers cannot chown files to another UID or an unowned GID
		// (for example, when root delegates migration of a root-owned .txt file
		// inside a non-root-owned directory).
		chownUID = -1
		if !c.inGroup(chownGID) {
			chownGID = -1
		}
	}
	if err := c.createAndChownFile(ctx, c.fileName, config, 0640, chownUID, chownGID); err != nil {
		return err
	}

	if logFile := log.GetLogFile(); logFile != "" {
		fmt.Printf("Backint configuration: SUCCESS, detailed logs are at %s\n", logFile)
	} else {
		fmt.Println("Backint configuration: SUCCESS, detailed logs were written to console")
	}
	log.CtxLogger(ctx).Info("ConfigureBackint succeeded")
	usagemetrics.Action(usagemetrics.ConfigureBackintFinished)
	return nil
}

// unmarshalConfigFile reads the config file (JSON or TXT) and
// unmarshals it using the Backint configuration package.
func (c *ConfigureBackint) unmarshalConfigFile(ctx context.Context) (*bpb.BackintConfiguration, error) {
	readFileFn := c.readFile
	if readFileFn == nil {
		readFileFn = os.ReadFile
	}
	content, err := readFileFn(c.fileName)
	if err != nil {
		return nil, fmt.Errorf("unable to read backint configuration file: %s, err: %v", c.fileName, err)
	}
	if len(content) == 0 {
		return nil, fmt.Errorf("empty backint configuration file: %s", c.fileName)
	}
	config, err := configuration.Unmarshal(c.fileName, content)
	if err != nil {
		return nil, fmt.Errorf("unable to unmarshal backint configuration file: %s, err: %v", c.fileName, err)
	}
	return config, nil
}

// updateConfig updates configuration options based on the OTE arguments.
func (c *ConfigureBackint) updateConfig(ctx context.Context, config *bpb.BackintConfiguration, f *flag.FlagSet) *bpb.BackintConfiguration {
	if f == nil {
		return config
	}
	// Visit() visits only those flags that have been set. This ensures empty
	// strings and other zero values will only be updated if explicitly set.
	f.Visit(func(f *flag.Flag) {
		log.CtxLogger(ctx).Infow("Updating configuration", "flagName", f.Name, "flagValue", f.Value.String())
		switch f.Name {
		case "bucket":
			config.Bucket = c.bucket
		case "recovery_bucket":
			config.RecoveryBucket = c.recoveryBucket
		case "log_to_cloud":
			config.LogToCloud = &wpb.BoolValue{Value: c.logToCloud}
		case "log_level":
			config.LogLevel = bpb.LogLevel(bpb.LogLevel_value[strings.ToUpper(c.logLevel)])
		case "compress":
			config.Compress = c.compress
		case "encryption_key":
			config.EncryptionKey = c.encryptionKey
		case "kms_key":
			config.KmsKey = c.kmsKey
		case "retries":
			config.Retries = c.retries
		case "parallel_streams":
			config.ParallelStreams = c.parallelStreams
		case "rate_limit_mb":
			config.RateLimitMb = c.rateLimitMb
		case "service_account_key":
			config.ServiceAccountKey = c.serviceAccountKey
		case "threads":
			config.Threads = c.threads
		case "file_read_timeout_ms":
			config.FileReadTimeoutMs = c.fileReadTimeoutMs
		case "buffer_size_mb":
			config.BufferSizeMb = c.bufferSizeMb
		case "retry_backoff_initial":
			config.RetryBackoffInitial = c.retryBackoffInitial
		case "retry_backoff_max":
			config.RetryBackoffMax = c.retryBackoffMax
		case "retry_backoff_multiplier":
			config.RetryBackoffMultiplier = float32(c.retryBackoffMultiplier)
		case "log_delay_sec":
			config.LogDelaySec = c.logDelaySec
		case "client_endpoint":
			config.ClientEndpoint = c.clientEndpoint
		case "folder_prefix":
			config.FolderPrefix = c.folderPrefix
		case "recovery_folder_prefix":
			config.RecoveryFolderPrefix = c.recoveryFolderPrefix
		}
	})
	return config
}

// createAndChownFile marshals the config data, creates the file if it does not
// exist, writes data, updates permissions, and chowns to the user and group.
func (c *ConfigureBackint) createAndChownFile(ctx context.Context, file string, config *bpb.BackintConfiguration, permissions os.FileMode, uid, gid int) error {
	isTxtMigration := strings.HasSuffix(file, ".txt")
	if isTxtMigration {
		file = strings.TrimSuffix(file, ".txt") + ".json"
		log.CtxLogger(ctx).Infow("Converting TXT input file to JSON output", "fileName", file)
	}
	log.CtxLogger(ctx).Infow("Writing configuration file", "fileName", file, "config", config)
	configData, err := protojson.MarshalOptions{Indent: "  ", UseProtoNames: true}.Marshal(config)
	if err != nil {
		return fmt.Errorf("unable to marshal config, err: %v", err)
	}
	writeAndChown := c.writeAndChown
	if writeAndChown == nil {
		writeAndChown = writeAndChownFile
	}
	// Refuse symlinks on derived .txt -> .json output paths and whenever running
	// as root, while still allowing non-root callers (including re-execed <sid>adm)
	// to edit legitimate Backint .json symlinks such as hdbconfig/parameters.json.
	isRoot := c.isRoot()
	noFollow := isTxtMigration || isRoot
	return writeAndChown(file, configData, permissions, uid, gid, noFollow, isRoot)
}

// openFileNoFollowAncestors opens an absolute file path component-by-component
// using openat(O_DIRECTORY|O_NOFOLLOW) on every parent directory and O_NOFOLLOW
// on the target file itself.
func openFileNoFollowAncestors(file string, flags int, permissions os.FileMode) (*os.File, error) {
	if !filepath.IsAbs(file) {
		return nil, fmt.Errorf("expected absolute path, got: %s", file)
	}
	parts := []string{}
	for _, seg := range strings.Split(strings.TrimPrefix(file, "/"), "/") {
		if seg == "" {
			continue
		}
		if seg == "." || seg == ".." {
			return nil, fmt.Errorf("invalid path segment %q in %s", seg, file)
		}
		parts = append(parts, seg)
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("invalid file path: %s", file)
	}
	dirFD, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer func() {
		if dirFD >= 0 {
			unix.Close(dirFD)
		}
	}()
	for _, seg := range parts[:len(parts)-1] {
		nextFD, err := unix.Openat(dirFD, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		unix.Close(dirFD)
		dirFD = nextFD
	}
	fd, err := unix.Openat(dirFD, parts[len(parts)-1], flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(permissions))
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), file), nil
}

// writeAndChownFile opens file (with O_NOFOLLOW when noFollow is true, and
// component-wise O_DIRECTORY|O_NOFOLLOW on ancestors when noFollowAncestors is
// true), writes data, and applies chmod and chown directly to the open file
// descriptor.
func writeAndChownFile(file string, data []byte, permissions os.FileMode, uid, gid int, noFollow, noFollowAncestors bool) (retErr error) {
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	var (
		f   *os.File
		err error
	)
	if noFollowAncestors {
		f, err = openFileNoFollowAncestors(file, flags, permissions)
	} else {
		if noFollow {
			flags |= unix.O_NOFOLLOW
		}
		f, err = os.OpenFile(file, flags, permissions)
	}
	if err != nil {
		return fmt.Errorf("unable to open file: %s, err: %v", file, err)
	}
	defer func() {
		if err := f.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("unable to close file: %s, err: %v", file, err)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("unable to write file: %s, err: %v", file, err)
	}
	if err := f.Chmod(permissions); err != nil {
		return fmt.Errorf("unable to chmod file: %s. err: %v", file, err)
	}
	if uid != -1 || gid != -1 {
		needChown := true
		if fi, err := f.Stat(); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				needChown = (uid != -1 && int(st.Uid) != uid) || (gid != -1 && int(st.Gid) != gid)
			}
		}
		if needChown {
			if err := f.Chown(uid, gid); err != nil {
				return fmt.Errorf("unable to chown file: %s, uid: %d, gid: %d, err: %v", file, uid, gid, err)
			}
		}
	}
	return nil
}
