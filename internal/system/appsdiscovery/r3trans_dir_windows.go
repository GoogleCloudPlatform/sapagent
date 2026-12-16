//go:build windows

/*
Copyright 2026 Google LLC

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

package appsdiscovery

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/commandlineexecutor"
)

type windowsR3transWorkspace struct {
	workDir         string
	controlFilePath string
	tmpLogPath      string
	dataFilePath    string
	outputPath      string
}

func (w *windowsR3transWorkspace) ControlFilePath() string { return w.controlFilePath }
func (w *windowsR3transWorkspace) TmpLogPath() string      { return w.tmpLogPath }
func (w *windowsR3transWorkspace) DataFilePath() string    { return w.dataFilePath }
func (w *windowsR3transWorkspace) OutputPath() string      { return w.outputPath }

func (w *windowsR3transWorkspace) WriteControlFile(contents string) (retErr error) {
	f, err := os.OpenFile(w.controlFilePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("creating control file %q: %w", w.controlFilePath, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil && retErr == nil {
			retErr = fmt.Errorf("closing control file %q: %w", w.controlFilePath, closeErr)
		}
	}()
	if _, err := f.WriteString(contents); err != nil {
		return fmt.Errorf("writing control file %q: %w", w.controlFilePath, err)
	}
	return nil
}

func (w *windowsR3transWorkspace) ReadOutput() ([]byte, error) {
	return readRegularFileNoFollow(w.outputPath, maxR3transOutputBytes)
}

func (w *windowsR3transWorkspace) Cleanup() error {
	return os.RemoveAll(w.workDir)
}

func newRealR3transWorkspace(ctx context.Context, baseDir, sidAdm string, execFn commandlineexecutor.Execute) (r3transWorkspace, error) {
	if strings.ContainsAny(baseDir, "'\n\r") {
		return nil, fmt.Errorf("r3trans base directory %q contains disallowed characters", baseDir)
	}
	if err := os.MkdirAll(baseDir, 0700); err != nil {
		return nil, fmt.Errorf("creating r3trans base directory %q: %w", baseDir, err)
	}
	workDir, err := os.MkdirTemp(baseDir, "r3trans-*")
	if err != nil {
		return nil, fmt.Errorf("creating per-run r3trans directory in %q: %w", baseDir, err)
	}
	outDir := filepath.Join(workDir, r3transOutSubdir)
	if err := os.Mkdir(outDir, 0700); err != nil {
		_ = os.RemoveAll(workDir)
		return nil, fmt.Errorf("creating r3trans output directory in %q: %w", workDir, err)
	}
	dataFilePath := filepath.Join(outDir, r3transDataFile)
	return &windowsR3transWorkspace{
		workDir:         workDir,
		controlFilePath: filepath.Join(workDir, r3transControlFile),
		tmpLogPath:      filepath.Join(outDir, r3transTmpLogFile),
		dataFilePath:    dataFilePath,
		outputPath:      filepath.Join(outDir, r3transOutputFile),
	}, nil
}
