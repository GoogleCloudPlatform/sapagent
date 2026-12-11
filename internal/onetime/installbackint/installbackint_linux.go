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

// Package installbackint implements OTE mode for installing Backint files
// necessary for SAP HANA, and migrating from the old Backint agent.
package installbackint

import (
	"context"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"flag"
	wpb "google.golang.org/protobuf/types/known/wrapperspb"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/encoding/protojson"
	"github.com/google/subcommands"
	"github.com/GoogleCloudPlatform/sapagent/internal/onetime"
	"github.com/GoogleCloudPlatform/sapagent/internal/usagemetrics"
	bpb "github.com/GoogleCloudPlatform/sapagent/protos/backint"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/commandlineexecutor"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"
)

//go:embed hdbbackint.sh
var hdbbackintScript []byte

// DateTimeMinutes is a reference for timestamps to minute granularity.
const DateTimeMinutes = "2006-01-02T15:04"

const (
	// agentBinary is the installed path of the Google Cloud Agent for SAP binary.
	agentBinary = "/usr/bin/google_cloud_sap_agent"

	// sidAdmMarkerEnv is set in the environment of the installbackint run that
	// a root run starts as <sid>adm. It stops that run from starting another one.
	sidAdmMarkerEnv = "GOOGLE_CLOUD_SAP_AGENT_INSTALLBACKINT_SIDADM_MARKER"

	// sidAdmTimeoutSec is the time limit, in seconds, for the installbackint
	// run as <sid>adm.
	sidAdmTimeoutSec = 300
)

// sidRegex matches a SAP system ID: three letters or digits, starting with a
// letter.
var sidRegex = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9]{2}$`)

type (
	// mkdirFunc provides a testable replacement for os.MkdirAll.
	mkdirFunc func(string, os.FileMode) error

	// writeFileFunc provides a testable replacement for os.WriteFile.
	writeFileFunc func(string, []byte, os.FileMode) error

	// symlinkFunc provides a testable replacement for os.Symlink.
	symlinkFunc func(string, string) error

	// statFunc provides a testable replacement for unix.Stat.
	statFunc func(string, *unix.Stat_t) error

	// renameFunc provides a testable replacement for os.Rename.
	renameFunc func(string, string) error

	// globFunc provides a testable replacement for filepath.Glob.
	globFunc func(string) ([]string, error)

	// readFileFunc provides a testable replacement for os.ReadFile.
	readFileFunc func(string) ([]byte, error)

	// chmodFunc provides a testable replacement for os.Chmod.
	chmodFunc func(string, os.FileMode) error

	// chownFunc provides a testable replacement for os.Chown.
	chownFunc func(string, int, int) error
)

// InstallBackint has args for installbackint subcommands.
type InstallBackint struct {
	SID, logLevel, logPath string
	help                   bool

	mkdir     mkdirFunc
	writeFile writeFileFunc
	symlink   symlinkFunc
	stat      statFunc
	rename    renameFunc
	glob      globFunc
	readFile  readFileFunc
	chmod            chmodFunc
	chown            chownFunc
	defaultOTELogDir func(string) string
	exec             commandlineexecutor.Execute
	oteLogger        *onetime.OTELogger
}

// Name implements the subcommand interface for installbackint.
func (*InstallBackint) Name() string { return "installbackint" }

// Synopsis implements the subcommand interface for installbackint.
func (*InstallBackint) Synopsis() string {
	return "install Backint and migrate from Backint agent for SAP HANA"
}

// Usage implements the subcommand interface for installbackint.
func (*InstallBackint) Usage() string {
	return `Usage: installbackint [-sid=<sap-system-identification>]
	[-h] [-loglevel=<debug|info|warn|error>] [-log-path=<log-path>]` + "\n"
}

// SetFlags implements the subcommand interface for installbackint.
func (b *InstallBackint) SetFlags(fs *flag.FlagSet) {
	fs.StringVar(&b.SID, "sid", "", "SAP System Identification, defaults to $SAPSYSTEMNAME")
	fs.StringVar(&b.logPath, "log-path", "", "The log path to write the log file (optional), defaults to /var/log/google-cloud-sap-agent/installbackint.log for root or ~/.local/state/google-cloud-sap-agent/installbackint.log for non-root users")
	fs.BoolVar(&b.help, "h", false, "Displays help")
	fs.StringVar(&b.logLevel, "loglevel", "info", "Sets the logging level")
}

// Execute implements the subcommand interface for installbackint.
func (b *InstallBackint) Execute(ctx context.Context, f *flag.FlagSet, args ...any) subcommands.ExitStatus {
	_, _, exitStatus, completed := onetime.Init(ctx, onetime.InitOptions{
		Name:     b.Name(),
		Help:     b.help,
		LogLevel: b.logLevel,
		LogPath:  b.logPath,
		Fs:       f,
	}, args...)
	if !completed {
		return exitStatus
	}

	return b.Run(ctx, onetime.CreateRunOptions(nil, false))
}

// Run performs the functionality specified by the installbackint subcommand.
func (b *InstallBackint) Run(ctx context.Context, runOpts *onetime.RunOptions) subcommands.ExitStatus {
	b.oteLogger = onetime.CreateOTELogger(runOpts.DaemonMode)
	if b.SID == "" {
		b.SID = os.Getenv("SAPSYSTEMNAME")
		log.CtxLogger(ctx).Warnf("sid defaulted to $SAPSYSTEMNAME: %q", b.SID)
		if b.SID == "" {
			b.oteLogger.LogErrorToFileAndConsole(ctx, "Backint installation: FAILED", fmt.Errorf("%s", "sid is not defined. Set the sid command line argument, or ensure $SAPSYSTEMNAME is set. Usage:"+b.Usage()))
			return subcommands.ExitUsageError
		}
	}
	if !sidRegex.MatchString(b.SID) {
		b.oteLogger.LogErrorToFileAndConsole(ctx, "Backint installation: FAILED", fmt.Errorf("%q is not a valid sid, it must be three letters or digits and start with a letter\n%s", b.SID, b.Usage()))
		return subcommands.ExitUsageError
	}

	b.mkdir = os.MkdirAll
	b.writeFile = os.WriteFile
	b.symlink = os.Symlink
	b.stat = unix.Stat
	b.rename = os.Rename
	b.glob = filepath.Glob
	b.readFile = os.ReadFile
	b.chmod = os.Chmod
	// Lchown works similar to chown except it can change
	// the uid and gid of symbolic links as well.
	b.chown = os.Lchown
	b.exec = commandlineexecutor.ExecuteCommand

	// installbackint only changes files that <sid>adm owns, so it never needs
	// root. Root must not operate on paths that <sid>adm controls, so a root
	// run hands the installation over to <sid>adm.
	if os.Geteuid() == 0 {
		exitStatus, err := b.runAsSIDAdm(ctx)
		if err != nil {
			b.oteLogger.LogErrorToFileAndConsole(ctx, "Backint installation: FAILED", err)
			b.oteLogger.LogUsageError(usagemetrics.InstallBackintFailure)
		}
		return exitStatus
	}
	if err := b.installBackintHandler(ctx, fmt.Sprintf("/usr/sap/%s/SYS/global/hdb/opt", b.SID)); err != nil {
		b.oteLogger.LogErrorToFileAndConsole(ctx, "Backint installation: FAILED", err)
		b.oteLogger.LogUsageError(usagemetrics.InstallBackintFailure)
		return subcommands.ExitFailure
	}
	return subcommands.ExitSuccess
}

// runAsSIDAdm runs installbackint again as the <sid>adm user, which is the
// user that the public documentation says to run it as. It reports the output
// of that run and returns its exit status.
//
// runAsSIDAdm returns an error if it could not run installbackint as <sid>adm.
// A run that started and then failed is not an error: that run reports its own
// failure, and runAsSIDAdm returns its exit status.
func (b *InstallBackint) runAsSIDAdm(ctx context.Context) (subcommands.ExitStatus, error) {
	user := strings.ToLower(b.SID) + "adm"
	if os.Getenv(sidAdmMarkerEnv) != "" {
		// This is already the run as <sid>adm, and it is still root.
		return subcommands.ExitFailure, fmt.Errorf("installbackint is still root after switching to user %s, run installbackint as user %s", user, user)
	}
	args := []string{b.Name(), "-sid=" + b.SID}
	if b.logLevel != "" {
		args = append(args, "-loglevel="+b.logLevel)
	}
	if b.logPath != "" {
		args = append(args, "-log-path="+b.logPath)
	}

	b.oteLogger.LogMessageToFileAndConsole(ctx, fmt.Sprintf("installbackint does not need root, running it as user %s.", user))
	result := b.exec(ctx, commandlineexecutor.Params{
		Executable: agentBinary,
		Args:       args,
		User:       user,
		Env:        []string{sidAdmMarkerEnv + "=true"},
		Timeout:    sidAdmTimeoutSec,
	})
	for _, output := range []string{result.StdOut, result.StdErr} {
		if output = strings.TrimSpace(output); output != "" {
			b.oteLogger.LogMessageToFileAndConsole(ctx, output)
		}
	}
	if result.Error != nil && !result.ExitStatusParsed {
		return subcommands.ExitFailure, fmt.Errorf("running installbackint as user %s, ensure the sid is correct or run it as that user: %v", user, result.Error)
	}
	// installbackint ran as <sid>adm. If it failed, it reported that itself.
	return subcommands.ExitStatus(result.ExitCode), nil
}

// installBackintHandler creates directories, files, and symlinks
// in order to execute Backint from SAP HANA for the specified sid.
func (b *InstallBackint) installBackintHandler(ctx context.Context, baseInstallDir string) error {
	log.CtxLogger(ctx).Info("InstallBackint starting")
	b.oteLogger.LogUsageAction(usagemetrics.InstallBackintStarted)
	var stat unix.Stat_t
	if err := b.stat(baseInstallDir, &stat); err != nil {
		return fmt.Errorf("unable to stat base install directory: %s, ensure the sid is correct. err: %v", baseInstallDir, err)
	}
	log.CtxLogger(ctx).Infow("Base directory info", "baseInstallDir", baseInstallDir, "uid", stat.Uid, "gid", stat.Gid)
	if err := b.migrateOldAgent(ctx, baseInstallDir, int(stat.Uid), int(stat.Gid)); err != nil {
		return fmt.Errorf("unable to migrate old agent. err: %v", err)
	}

	// Ensure we don't trip the Kokoro replace_func by separating the strings.
	backintInstallDir := baseInstallDir + "/backint" + "/backint-gcs"
	log.CtxLogger(ctx).Infow("Creating Backint directories", "backintInstallDir", backintInstallDir, "hdbconfigDir", baseInstallDir+"/hdbconfig")
	// Create /backint first so permissions are set for the /backint-gcs subdir.
	if err := b.createAndChownDir(ctx, baseInstallDir+"/backint", int(stat.Uid), int(stat.Gid)); err != nil {
		return err
	}
	if err := b.createAndChownDir(ctx, backintInstallDir, int(stat.Uid), int(stat.Gid)); err != nil {
		return err
	}
	if err := b.createAndChownDir(ctx, baseInstallDir+"/hdbconfig", int(stat.Uid), int(stat.Gid)); err != nil {
		return err
	}

	backintPath := backintInstallDir + "/backint"
	parameterPath := backintInstallDir + "/parameters.json"
	log.CtxLogger(ctx).Infow("Creating Backint files", "backintPath", backintPath, "parameterPath", parameterPath)
	if err := b.createAndChownFile(ctx, backintPath, hdbbackintScript, 0750, int(stat.Uid), int(stat.Gid)); err != nil {
		return err
	}
	config := &bpb.BackintConfiguration{Bucket: "<GCS Bucket Name>", LogToCloud: wpb.Bool(true)}
	configData, err := protojson.MarshalOptions{Indent: "  ", UseProtoNames: true}.Marshal(config)
	if err != nil {
		return fmt.Errorf("unable to marshal config, err: %v", err)
	}
	if err := b.createAndChownFile(ctx, parameterPath, configData, 0640, int(stat.Uid), int(stat.Gid)); err != nil {
		return err
	}

	backintSymlink := baseInstallDir + "/hdbbackint"
	parameterSymlink := baseInstallDir + "/hdbconfig/parameters.json"
	logSymlink := backintInstallDir + "/logs"
	defaultLogDir := b.defaultOTELogDir
	if defaultLogDir == nil {
		defaultLogDir = onetime.DefaultOTELogDir
	}
	logPath := defaultLogDir("linux")
	log.CtxLogger(ctx).Infow("Creating Backint symlinks", "backintSymlink", backintSymlink, "parameterSymlink", parameterSymlink, "logSymlink", logSymlink, "logPath", logPath)
	os.Remove(backintSymlink)
	os.Remove(parameterSymlink)
	if err := b.createAndChownSymlink(ctx, backintPath, backintSymlink, int(stat.Uid), int(stat.Gid)); err != nil {
		return err
	}
	if err := b.createAndChownSymlink(ctx, parameterPath, parameterSymlink, int(stat.Uid), int(stat.Gid)); err != nil {
		return err
	}
	if logPath != "" {
		os.Remove(logSymlink)
		if err := b.createAndChownSymlink(ctx, logPath, logSymlink, int(stat.Uid), int(stat.Gid)); err != nil {
			return err
		}
	} else {
		log.CtxLogger(ctx).Warnw("Skipping Backint logs symlink because default OTE log directory could not be resolved", "logSymlink", logSymlink)
	}

	logMsg := "Backint installation: SUCCESS, detailed logs were written to console"
	if logFile := log.GetLogFile(); logFile != "" {
		logMsg = fmt.Sprintf("Backint installation: SUCCESS, detailed logs are at %s", logFile)
	}
	b.oteLogger.LogMessageToFileAndConsole(ctx, logMsg+"\n\nNote: The default parameter values are optimized for performance for most systems.\nFor more information: https://cloud.google.com/solutions/sap/docs/agent-for-sap/latest/configure-backint-backup-recovery")
	b.oteLogger.LogUsageAction(usagemetrics.InstallBackintFinished)
	return nil
}

// migrateOldAgent moves the backint-gcs folder to backint-gcs-old-<timestamp>
// if it contains the old agent code (a jre directory is present).If migrating,
// all parameter.txt files are then copied to the backint-gcs folder.
func (b *InstallBackint) migrateOldAgent(ctx context.Context, baseInstallDir string, uid, gid int) error {
	// Ensure we don't trip the Kokoro replace_func by separating the strings.
	backintInstallDir := baseInstallDir + "/backint" + "/backint-gcs"
	backintOldDir := baseInstallDir + "/backint" + "/backint-gcs-old-" + time.Now().Format(DateTimeMinutes)
	jreInstallDir := backintOldDir + "/jre"

	if err := b.stat(backintInstallDir, &unix.Stat_t{}); os.IsNotExist(err) {
		log.CtxLogger(ctx).Infow("Backint installation files not found, skipping backup", "backintInstallDir", backintInstallDir)
		return nil
	} else if err != nil {
		return fmt.Errorf("unable to stat backint install directory: %s, err: %v", backintInstallDir, err)
	}

	log.CtxLogger(ctx).Infow("Creating backup folder for Backint installation files", "oldpath", backintInstallDir, "newpath", backintOldDir)
	if err := b.rename(backintInstallDir, backintOldDir); err != nil {
		return fmt.Errorf("unable to move old backint install directory, oldpath: %s newpath: %s, err: %v", backintInstallDir, backintOldDir, err)
	}

	if err := b.stat(jreInstallDir, &unix.Stat_t{}); os.IsNotExist(err) {
		log.CtxLogger(ctx).Infow("Old Backint agent not found, skipping migration", "jreInstallDir", jreInstallDir)
		return nil
	} else if err != nil {
		return fmt.Errorf("unable to stat jre install directory: %s, err: %v", jreInstallDir, err)
	}

	log.CtxLogger(ctx).Infow("Old Backint agent found, migrating files", "oldpath", backintInstallDir, "newpath", backintOldDir)
	// Create /backint first so permissions are set for the /backint-gcs subdir.
	if err := b.createAndChownDir(ctx, baseInstallDir+"/backint", uid, gid); err != nil {
		return err
	}
	if err := b.createAndChownDir(ctx, backintInstallDir, uid, gid); err != nil {
		return err
	}
	if err := b.createAndChownDir(ctx, backintOldDir, uid, gid); err != nil {
		return err
	}

	txtFiles, err := b.glob(backintOldDir + "/*.txt")
	if err != nil {
		return fmt.Errorf("unable to glob .txt files: %s, err: %v", backintOldDir+"/*.txt", err)
	}
	for _, fileName := range txtFiles {
		if strings.HasSuffix(fileName, "VERSION.txt") {
			continue
		}
		data, err := b.readFile(fileName)
		if err != nil {
			return fmt.Errorf("unable to read parameter file: %s, err: %v", fileName, err)
		}
		destination := backintInstallDir + "/" + filepath.Base(fileName)
		if err := b.createAndChownFile(ctx, destination, data, 0640, uid, gid); err != nil {
			return err
		}
	}
	log.CtxLogger(ctx).Infow("Successfully migrated old agent")
	return nil
}

// createAndChownDir creates the directory if it does not exist
// and chowns to the user and group.
func (b *InstallBackint) createAndChownDir(ctx context.Context, dir string, uid, gid int) error {
	if err := b.mkdir(dir, os.ModePerm); err != nil {
		return fmt.Errorf("unable to create directory: %s. err: %v", dir, err)
	}
	if err := b.chown(dir, uid, gid); err != nil {
		return fmt.Errorf("unable to chown directory: %s, uid: %d, gid: %d, err: %v", dir, uid, gid, err)
	}
	return nil
}

// createAndChownFile creates the file if it does not exist,
// updates permissions, and chowns to the user and group.
func (b *InstallBackint) createAndChownFile(ctx context.Context, file string, data []byte, permissions os.FileMode, uid, gid int) error {
	if err := b.writeFile(file, data, permissions); err != nil {
		return fmt.Errorf("unable to write file: %s, err: %v", file, err)
	}
	if err := b.chmod(file, permissions); err != nil {
		return fmt.Errorf("unable to chmod file: %s. err: %v", file, err)
	}
	if err := b.chown(file, uid, gid); err != nil {
		return fmt.Errorf("unable to chown file: %s, uid: %d, gid: %d, err: %v", file, uid, gid, err)
	}
	return nil
}

// createAndChownSymlink creates the symlink if it does not exist
// and chowns to the user and group.
func (b *InstallBackint) createAndChownSymlink(ctx context.Context, oldname, newname string, uid, gid int) error {
	if err := b.symlink(oldname, newname); err != nil {
		return fmt.Errorf("unable to create symlink: %s for: %s. err: %v", newname, oldname, err)
	}
	if err := b.chown(newname, uid, gid); err != nil {
		return fmt.Errorf("unable to chown symlink: %s, uid: %d, gid: %d, err: %v", newname, uid, gid, err)
	}
	return nil
}
