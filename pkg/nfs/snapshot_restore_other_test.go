//go:build !linux

/*
Copyright 2027 The Kubernetes Authors.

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
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSnapshotRestoreUnsupportedNoMutation(t *testing.T) {
	root := t.TempDir()
	archive := filepath.Join(root, "snapshot.tar")
	original := []byte("archive sentinel")
	if err := os.WriteFile(archive, original, 0600); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "destination")
	if err := os.Mkdir(destination, 0750); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(destination, "existing")
	if err := os.WriteFile(sentinel, original, 0600); err != nil {
		t.Fatal(err)
	}
	for _, restore := range []struct {
		name string
		run  func() error
	}{
		{"TarUnpack", func() error { return TarUnpack(archive, destination, false, TarLimits{}) }},
		{"restoreSnapshot", func() error {
			return restoreSnapshot(context.Background(), root, ".", root, "destination", &nfsSnapshot{}, TarLimits{}, cloneOptions{uid: unsetOwner, gid: unsetOwner})
		}},
	} {
		t.Run(restore.name, func(t *testing.T) {
			if err := restore.run(); !errors.Is(err, errRestoreUnsupported) {
				t.Fatalf("expected unsupported restore, got %v", err)
			}
			for _, path := range []string{archive, sentinel} {
				data, err := os.ReadFile(path)
				if err != nil || string(data) != string(original) {
					t.Fatalf("file changed: %s: %q, %v", path, data, err)
				}
			}
			entries, err := os.ReadDir(destination)
			if err != nil || len(entries) != 1 || entries[0].Name() != "existing" {
				t.Fatalf("destination changed: %v, %v", entries, err)
			}
		})
	}
}
