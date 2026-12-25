//go:build linux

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
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestCloneRejectsDestinationAliasOfSourceAncestor(t *testing.T) {
	for _, destination := range []struct{ name, mount, subdir string }{
		{"mount root", "outer", "."},
		{"trailing dot", "", "outer/."},
		{"higher ancestor", "", "."},
	} {
		t.Run(destination.name, func(t *testing.T) {
			mount := t.TempDir()
			outer := filepath.Join(mount, "outer")
			source := filepath.Join(outer, "inner")
			cloneTestWrite(t, filepath.Join(source, "file"), "original source")
			cloneTestWrite(t, filepath.Join(source, "inner", "file"), "would overwrite source")
			cloneTestWrite(t, filepath.Join(outer, "retained"), "original destination")
			paths := []string{mount, outer, source, filepath.Join(source, "inner"), filepath.Join(source, "file"), filepath.Join(source, "inner", "file"), filepath.Join(outer, "retained")}
			before := make(map[string]unix.Stat_t)
			for _, path := range paths {
				stamp := time.Unix(1700000000, 123456789)
				if err := os.Chtimes(path, stamp, stamp); err != nil {
					t.Fatal(err)
				}
				var st unix.Stat_t
				if err := unix.Stat(path, &st); err != nil {
					t.Fatal(err)
				}
				before[path] = st
			}
			// Different mount spellings model aliases with comparable device/inode
			// identities; no lexical topology check runs in cloneVolume itself.
			err := cloneVolume(context.Background(), mount, "outer/inner", filepath.Join(mount, destination.mount), destination.subdir, cloneTestOptions())
			if err == nil || !strings.Contains(err.Error(), "overlap") {
				t.Fatalf("expected overlap error, got %v", err)
			}
			for _, path := range paths {
				var got unix.Stat_t
				if err := unix.Stat(path, &got); err != nil {
					t.Fatal(err)
				}
				want := before[path]
				if got.Dev != want.Dev || got.Ino != want.Ino || got.Mode != want.Mode || got.Uid != want.Uid || got.Gid != want.Gid || got.Size != want.Size || got.Atim != want.Atim || got.Mtim != want.Mtim || got.Ctim != want.Ctim {
					t.Errorf("metadata changed for %s: before=%+v after=%+v", path, want, got)
				}
			}
			cloneTestRead(t, filepath.Join(source, "file"), "original source")
			cloneTestRead(t, filepath.Join(source, "inner", "file"), "would overwrite source")
			cloneTestRead(t, filepath.Join(outer, "retained"), "original destination")
		})
	}
}
