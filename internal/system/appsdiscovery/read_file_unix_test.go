//go:build !windows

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
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"github.com/GoogleCloudPlatform/sapagent/internal/utils/filesystem"
	sappb "github.com/GoogleCloudPlatform/sapagent/protos/sapapp"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"
)

func TestReadRegularFileNoFollow(t *testing.T) {
	tmpDir := t.TempDir()

	regularFile := filepath.Join(tmpDir, "topology.json")
	wantContent := []byte(`{"topology":{"databases":{"1":{"name":"HDB"}}}}`)
	if err := os.WriteFile(regularFile, wantContent, 0600); err != nil {
		t.Fatalf("os.WriteFile() failed: %v", err)
	}

	got, err := readRegularFileNoFollow(regularFile, 1024)
	if err != nil {
		t.Fatalf("readRegularFileNoFollow(regularFile) returned unexpected error: %v", err)
	}
	if !bytes.Equal(got, wantContent) {
		t.Errorf("readRegularFileNoFollow(regularFile) = %q, want %q", got, wantContent)
	}

	// Reject leaf symlink.
	leafLink := filepath.Join(tmpDir, "leaf_link.json")
	if err := os.Symlink(regularFile, leafLink); err != nil {
		t.Fatalf("os.Symlink() failed: %v", err)
	}
	if _, err := readRegularFileNoFollow(leafLink, 1024); err == nil {
		t.Error("readRegularFileNoFollow(leafLink) succeeded, want error")
	}

	// Reject intermediate directory symlink.
	realDir := filepath.Join(tmpDir, "real_dir")
	if err := os.Mkdir(realDir, 0700); err != nil {
		t.Fatalf("os.Mkdir() failed: %v", err)
	}
	nestedFile := filepath.Join(realDir, "nested.json")
	if err := os.WriteFile(nestedFile, wantContent, 0600); err != nil {
		t.Fatalf("os.WriteFile() failed: %v", err)
	}
	dirLink := filepath.Join(tmpDir, "dir_link")
	if err := os.Symlink(realDir, dirLink); err != nil {
		t.Fatalf("os.Symlink() failed: %v", err)
	}
	if _, err := readRegularFileNoFollow(filepath.Join(dirLink, "nested.json"), 1024); err == nil {
		t.Error("readRegularFileNoFollow(dirLink/nested.json) succeeded, want error")
	}

	// Reject FIFO without blocking.
	fifoPath := filepath.Join(tmpDir, "named_pipe")
	if err := unix.Mkfifo(fifoPath, 0600); err != nil {
		t.Fatalf("unix.Mkfifo() failed: %v", err)
	}
	if _, err := readRegularFileNoFollow(fifoPath, 1024); err == nil {
		t.Error("readRegularFileNoFollow(fifoPath) succeeded, want error")
	}

	// Reject directory.
	if _, err := readRegularFileNoFollow(realDir, 1024); err == nil {
		t.Error("readRegularFileNoFollow(realDir) succeeded, want error")
	}

	// Reject oversized file.
	if _, err := readRegularFileNoFollow(regularFile, 4); err == nil {
		t.Error("readRegularFileNoFollow(regularFile, 4) succeeded, want error")
	}

	// Reject relative path and raw parent traversal segments.
	if _, err := readRegularFileNoFollow("relative/path.json", 1024); err == nil {
		t.Error("readRegularFileNoFollow(relative) succeeded, want error")
	}
	if _, err := readRegularFileNoFollow(filepath.Join(tmpDir, "real_dir")+"/../topology.json", 1024); err == nil {
		t.Error("readRegularFileNoFollow(raw .. traversal) succeeded, want error")
	}
}

func TestReadAndUnmarshalJson_DoesNotLogRawContents(t *testing.T) {
	tmpDir := t.TempDir()
	secretPayload := "SECRET_FILE_CONTENTS_DO_NOT_LOG_12345"
	badJSONFile := filepath.Join(tmpDir, "bad.json")
	if err := os.WriteFile(badJSONFile, []byte(secretPayload), 0600); err != nil {
		t.Fatalf("os.WriteFile() failed: %v", err)
	}

	var logBuf bytes.Buffer
	core := zapcore.NewCore(
		zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
		zapcore.AddSync(&logBuf),
		zapcore.DebugLevel,
	)
	origLogger := log.Logger
	log.Logger = zap.New(core).Sugar()
	t.Cleanup(func() { log.Logger = origLogger })

	d := SapDiscovery{FileSystem: filesystem.Helper{}}
	if _, err := d.readAndUnmarshalJson(t.Context(), badJSONFile); err == nil {
		t.Fatalf("readAndUnmarshalJson(ctx, %q) = nil, want error", badJSONFile)
	}
	if strings.Contains(logBuf.String(), secretPayload) {
		t.Errorf("readAndUnmarshalJson() leaked raw file contents in logs: %s", logBuf.String())
	}
}

func TestDiscoverHANATenantDBs_RejectsPathTraversal(t *testing.T) {
	tests := []struct {
		name   string
		app    *sappb.SAPInstance
		dbHost string
	}{
		{
			name:   "TraversalInSID",
			app:    &sappb.SAPInstance{Sapsid: "..", InstanceId: "HDB00"},
			dbHost: "host1",
		},
		{
			name:   "SlashInInstanceID",
			app:    &sappb.SAPInstance{Sapsid: "HDB", InstanceId: "../etc"},
			dbHost: "host1",
		},
		{
			name:   "TraversalInDBHost",
			app:    &sappb.SAPInstance{Sapsid: "HDB", InstanceId: "HDB00"},
			dbHost: "../../etc/shadow",
		},
	}

	d := SapDiscovery{FileSystem: filesystem.Helper{}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := d.discoverHANATenantDBs(t.Context(), tc.app, tc.dbHost); err == nil {
				t.Errorf("discoverHANATenantDBs(ctx, %+v, %q) = nil, want error", tc.app, tc.dbHost)
			}
		})
	}
}
