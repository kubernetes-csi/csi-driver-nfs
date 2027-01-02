/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package nfs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func requireSnapshotPacking(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("snapshot creation requires Linux descriptor-relative operations")
	}
}

func TestSnapshotCreationUnsupportedPlatform(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("non-Linux unsupported-operation contract")
	}
	src, dst := t.TempDir(), t.TempDir()
	output := filepath.Join(dst, "archive")
	if err := TarPack(src, output, false, TarLimits{}); !errors.Is(err, errSnapshotUnsupported) {
		t.Fatalf("TarPack: %v", err)
	}
	if _, err := packSnapshot(src, ".", dst, "snapshot", &nfsSnapshot{}, "source", false, TarLimits{}); !errors.Is(err, errSnapshotUnsupported) {
		t.Fatalf("packSnapshot: %v", err)
	}
	if _, err := os.Stat(output); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected output: %v", err)
	}
}
