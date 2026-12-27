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
	"errors"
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

// Exercise the recursive guard with the descriptors that a nested destination
// bind mount would produce. This coverage does not require CAP_SYS_ADMIN.
func TestCloneRejectsNestedDestinationAncestorDescriptors(t *testing.T) {
	for _, alias := range []string{"export", "source", "recursive parent"} {
		t.Run(alias, func(t *testing.T) {
			mount := t.TempDir()
			source := filepath.Join(mount, "src")
			parent := filepath.Join(source, "parent")
			child := filepath.Join(parent, "nested")
			destination := filepath.Join(mount, "dst")
			cloneTestWrite(t, filepath.Join(child, "file"), "would overwrite source")
			cloneTestWrite(t, filepath.Join(destination, "retained"), "keep")
			for _, path := range []string{mount, source, parent} {
				cloneTestWrite(t, filepath.Join(path, "file"), "original source")
			}
			open := func(path string) *os.File {
				t.Helper()
				f, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { f.Close() })
				return f
			}
			stat := func(f *os.File) unix.Stat_t {
				t.Helper()
				var st unix.Stat_t
				if err := unix.Fstat(int(f.Fd()), &st); err != nil {
					t.Fatal(err)
				}
				return st
			}
			// Keep every source ancestor pinned, just as the volume walk and
			// recursive callers do in production.
			ancestors := []*os.File{open(mount), open(source), open(parent)}
			var ancestorStats []unix.Stat_t
			for _, f := range ancestors {
				ancestorStats = append(ancestorStats, stat(f))
			}
			index := map[string]int{"export": 0, "source": 1, "recursive parent": 2}[alias]
			dst := ancestors[index]
			before := stat(dst)
			dstRoot := stat(open(destination))
			proc, err := openCloneProc("/proc/self/fd")
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(proc)
			err = cloneDirectoryAvoiding(context.Background(), open(child), dst, cloneTestOptions(), proc, &dstRoot, ancestorStats)
			if err == nil || !strings.Contains(err.Error(), "overlap") {
				t.Fatalf("expected nested destination overlap error, got %v", err)
			}
			if after := stat(dst); before != after {
				t.Errorf("aliased ancestor metadata changed: before=%+v after=%+v", before, after)
			}
			for _, path := range []string{mount, source, parent} {
				cloneTestRead(t, filepath.Join(path, "file"), "original source")
			}
			cloneTestRead(t, filepath.Join(child, "file"), "would overwrite source")
			cloneTestRead(t, filepath.Join(destination, "retained"), "keep")
		})
	}
}

func TestCloneNestedDestinationBindMounts(t *testing.T) {
	for _, tc := range []struct {
		name, sourceSubdir, aliasSubdir, nested string
		wantOverlap                             bool
	}{
		{"source root", "src", "src", "nested", true},
		{"export ancestor", "src", ".", "nested", true},
		{"recursive ancestor", "src", "src/parent", "parent/nested", true},
		{"unrelated directory", "src", "unrelated", "nested", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mount := t.TempDir()
			source := filepath.Join(mount, tc.sourceSubdir)
			destination := filepath.Join(mount, "dst")
			alias := filepath.Join(mount, tc.aliasSubdir)
			cloneTestWrite(t, filepath.Join(source, tc.nested, "file"), "nested data")
			cloneTestWrite(t, filepath.Join(alias, "file"), "original alias data")
			cloneTestWrite(t, filepath.Join(destination, "retained"), "keep")
			mountpoint := filepath.Join(destination, tc.nested)
			if err := os.MkdirAll(mountpoint, 0755); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mount(alias, mountpoint, "", unix.MS_BIND, ""); err != nil {
				if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) || errors.Is(err, unix.ENOSYS) {
					t.Skipf("nested bind-mount regression requires mount permission/CAP_SYS_ADMIN: %v", err)
				}
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := unix.Unmount(mountpoint, 0); err != nil {
					t.Errorf("unmount nested bind regression: %v", err)
				}
			})
			var before unix.Stat_t
			if err := unix.Stat(alias, &before); err != nil {
				t.Fatal(err)
			}
			err := cloneVolume(context.Background(), mount, tc.sourceSubdir, mount, "dst", cloneTestOptions())
			if tc.wantOverlap {
				if err == nil || !strings.Contains(err.Error(), "overlap") {
					t.Fatalf("expected nested destination overlap error, got %v", err)
				}
				var after unix.Stat_t
				if err := unix.Stat(alias, &after); err != nil {
					t.Fatal(err)
				}
				// Source enumeration may update atime; contents and write-related
				// metadata of the aliased source directory must not change.
				if before.Mode != after.Mode || before.Uid != after.Uid || before.Gid != after.Gid || before.Mtim != after.Mtim || before.Ctim != after.Ctim {
					t.Errorf("aliased source metadata changed: before=%+v after=%+v", before, after)
				}
				cloneTestRead(t, filepath.Join(alias, "file"), "original alias data")
			} else {
				if err != nil {
					t.Fatalf("unrelated destination submount rejected: %v", err)
				}
				cloneTestRead(t, filepath.Join(alias, "file"), "nested data")
			}
			cloneTestRead(t, filepath.Join(source, tc.nested, "file"), "nested data")
			cloneTestRead(t, filepath.Join(destination, "retained"), "keep")
		})
	}
}

// A rename after the roots are pinned produces the same descriptor identities
// as a destination submount alias, without needing mount privileges. This also
// verifies that cloneVolume carries its source stack through cloneEntry.
func TestCloneRejectsNestedDestinationRenamedSource(t *testing.T) {
	mount := t.TempDir()
	source, destination := filepath.Join(mount, "src"), filepath.Join(mount, "dst")
	cloneTestWrite(t, filepath.Join(source, "file"), "original source")
	cloneTestWrite(t, filepath.Join(source, "nested", "file"), "would overwrite source")
	cloneTestWrite(t, filepath.Join(destination, "retained"), "keep")
	alias := filepath.Join(destination, "nested")
	ctx := &cloneRenameSourceContext{Context: context.Background(), rename: func() {
		if err := os.Rename(source, alias); err != nil {
			t.Fatal(err)
		}
	}}
	err := cloneVolume(ctx, mount, "src", mount, "dst", cloneTestOptions())
	if err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("expected renamed source overlap error, got %v", err)
	}
	cloneTestRead(t, filepath.Join(alias, "file"), "original source")
	cloneTestRead(t, filepath.Join(alias, "nested", "file"), "would overwrite source")
	cloneTestRead(t, filepath.Join(destination, "retained"), "keep")
}

type cloneRenameSourceContext struct {
	context.Context
	checks int
	rename func()
}

func (c *cloneRenameSourceContext) Err() error {
	c.checks++
	// Initial cloneVolume check, first directory read, then first entry:
	// both roots are already open, but no destination child is open yet.
	if c.checks == 3 {
		c.rename()
	}
	return nil
}
