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
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

// readRegularFileNoFollow opens filePath component-by-component with O_NOFOLLOW
// (refusing symlinks on any ancestor directory or the target leaf), verifies
// that the opened descriptor is a regular file (rejecting FIFOs, devices, and
// directories without blocking), and reads at most maxBytes.
func readRegularFileNoFollow(filePath string, maxBytes int64) ([]byte, error) {
	if !filepath.IsAbs(filePath) {
		return nil, fmt.Errorf("path %q must be absolute", filePath)
	}
	for _, seg := range strings.Split(filePath, "/") {
		if seg == ".." {
			return nil, fmt.Errorf("path %q must not contain parent traversal segments", filePath)
		}
	}
	cleanPath := filepath.Clean(filePath)
	if runtime.GOOS == "darwin" {
		switch {
		case strings.HasPrefix(cleanPath, "/var/"):
			cleanPath = "/private" + cleanPath
		case strings.HasPrefix(cleanPath, "/tmp/"):
			cleanPath = "/private" + cleanPath
		}
	}
	trimmed := strings.TrimPrefix(cleanPath, "/")
	if trimmed == "" {
		return nil, fmt.Errorf("path %q is not a regular file", filePath)
	}
	components := strings.Split(trimmed, "/")

	dirFD, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("opening root directory: %w", err)
	}
	for _, comp := range components[:len(components)-1] {
		nextFD, err := unix.Openat(dirFD, comp, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = unix.Close(dirFD)
		if err != nil {
			return nil, fmt.Errorf("traversing directory component %q in %q: %w", comp, filePath, err)
		}
		dirFD = nextFD
	}

	leaf := components[len(components)-1]
	fd, err := unix.Openat(dirFD, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	_ = unix.Close(dirFD)
	if err != nil {
		return nil, fmt.Errorf("opening %q without following symlinks: %w", filePath, err)
	}

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("stating %q: %w", filePath, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("path %q is not a regular file", filePath)
	}

	f := os.NewFile(uintptr(fd), cleanPath)
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %q exceeds maximum allowed size of %d bytes", filePath, maxBytes)
	}
	return data, nil
}
