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

package startdaemon

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestEnsureOTELogDir(t *testing.T) {
	tmpDir := t.TempDir()
	oteDir := filepath.Join(tmpDir, "google-cloud-sap-agent")

	// Pre-create with overly permissive 0770 to verify upgrade tightening.
	if err := os.MkdirAll(oteDir, 0770); err != nil {
		t.Fatalf("os.MkdirAll(%q) failed: %v", oteDir, err)
	}
	if err := os.Chmod(oteDir, 0770); err != nil {
		t.Fatalf("os.Chmod(%q) failed: %v", oteDir, err)
	}

	ensureOTELogDir(oteDir, "linux")

	if runtime.GOOS != "windows" {
		fi, err := os.Stat(oteDir)
		if err != nil {
			t.Fatalf("os.Stat(%q) failed: %v", oteDir, err)
		}
		if got := fi.Mode().Perm(); got != 0750 {
			t.Errorf("os.Stat(%q).Mode().Perm() = %04o, want 0750", oteDir, got)
		}

		// Symlinked directory must be rejected without changing target permissions.
		targetDir := filepath.Join(tmpDir, "target-dir")
		if err := os.Mkdir(targetDir, 0755); err != nil {
			t.Fatalf("os.Mkdir(%q) failed: %v", targetDir, err)
		}
		if err := os.Chmod(targetDir, 0755); err != nil {
			t.Fatalf("os.Chmod(%q, 0755) failed: %v", targetDir, err)
		}
		symlinkDir := filepath.Join(tmpDir, "symlink-dir")
		if err := os.Symlink(targetDir, symlinkDir); err != nil {
			t.Fatalf("os.Symlink(%q, %q) failed: %v", targetDir, symlinkDir, err)
		}
		ensureOTELogDir(symlinkDir, "linux")
		targetInfo, err := os.Stat(targetDir)
		if err != nil {
			t.Fatalf("os.Stat(%q) failed: %v", targetDir, err)
		}
		if got := targetInfo.Mode().Perm(); got != 0755 {
			t.Errorf("os.Stat(%q).Mode().Perm() = %04o, want unchanged 0755", targetDir, got)
		}
	}
}

func TestValidBetaServiceEndpointOverride(t *testing.T) {
	tests := []struct {
		name           string
		universeDomain string
		endpoint       string
		wantOK         bool
	}{
		{
			name:     "ValidGoogleAPIsBeta",
			endpoint: "https://compute.googleapis.com/compute/beta/",
			wantOK:   true,
		},
		{
			name:     "ValidWWWGoogleAPIsBeta",
			endpoint: "https://www.googleapis.com/compute/beta/",
			wantOK:   true,
		},
		{
			name:           "ValidTPCBeta",
			universeDomain: "apis-berlin-build0.goog",
			endpoint:       "https://compute.apis-berlin-build0.goog/compute/beta/",
			wantOK:         true,
		},
		{
			name:     "WithoutTrailingSlashRejected",
			endpoint: "https://compute.googleapis.com/compute/beta",
			wantOK:   false,
		},
		{
			name:     "NonBetaIgnored",
			endpoint: "https://compute.googleapis.com/compute/v1/",
			wantOK:   false,
		},
		{
			name:     "NonComputeGoogleAPIsHostRejected",
			endpoint: "https://storage.googleapis.com/compute/beta/",
			wantOK:   false,
		},
		{
			name:     "UnexpectedBetaPathRejected",
			endpoint: "https://compute.googleapis.com/other/beta/",
			wantOK:   false,
		},
		{
			name:     "PathTraversalBetaRejected",
			endpoint: "https://compute.googleapis.com/compute/beta/../v1/",
			wantOK:   false,
		},
		{
			name:     "ExternalBetaRejected",
			endpoint: "https://example.com/compute/beta/",
			wantOK:   false,
		},
		{
			name:     "HTTPBetaRejected",
			endpoint: "http://compute.googleapis.com/compute/beta/",
			wantOK:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", tc.universeDomain)
			got, ok := validBetaServiceEndpointOverride(tc.endpoint)
			if ok != tc.wantOK {
				t.Errorf("validBetaServiceEndpointOverride(%q) ok = %v, want %v", tc.endpoint, ok, tc.wantOK)
			}
			if tc.wantOK && got != tc.endpoint {
				t.Errorf("validBetaServiceEndpointOverride(%q) = %q, want %q", tc.endpoint, got, tc.endpoint)
			}
		})
	}
}
