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
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCloneProcPreflight(t *testing.T) {
	for _, existing := range []bool{false, true} {
		for _, directoryOnly := range []bool{false, true} {
			for _, invalid := range []string{"missing", "nonproc", "attr", "fdinfo"} {
				t.Run(fmt.Sprintf("existing=%t/directory-only=%t/%s", existing, directoryOnly, invalid), func(t *testing.T) {
					mount := t.TempDir()
					if err := os.Mkdir(filepath.Join(mount, "src"), 0755); err != nil {
						t.Fatal(err)
					}
					if !directoryOnly {
						cloneTestWrite(t, filepath.Join(mount, "src", "file"), "source")
					}
					dst := filepath.Join(mount, "dst")
					if existing {
						cloneTestWrite(t, filepath.Join(dst, "retained"), "keep")
						if err := os.Chmod(dst, 0751); err != nil {
							t.Fatal(err)
						}
					}
					procPath := filepath.Join(mount, "missing")
					switch invalid {
					case "nonproc":
						procPath = mount
					case "attr", "fdinfo":
						procPath = filepath.Join("/proc/self", invalid)
					}
					var before unix.Stat_t
					if existing {
						if err := unix.Stat(dst, &before); err != nil {
							t.Fatal(err)
						}
					}
					if err := cloneVolumeFromProc(context.Background(), mount, "src", mount, "dst", cloneTestOptions(), procPath); err == nil {
						t.Fatal("clone succeeded without procfs")
					}
					st, err := os.Stat(dst)
					if !existing {
						if !errors.Is(err, os.ErrNotExist) {
							t.Fatalf("destination created: %v", err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					if st.Mode().Perm() != 0751 {
						t.Fatalf("existing root mode changed: %v", st.Mode())
					}
					var after unix.Stat_t
					if err := unix.Stat(dst, &after); err != nil {
						t.Fatal(err)
					}
					if before.Dev != after.Dev || before.Ino != after.Ino || before.Mode != after.Mode || before.Uid != after.Uid || before.Gid != after.Gid || before.Mtim != after.Mtim || before.Ctim != after.Ctim {
						t.Fatalf("existing root metadata changed: before=%+v after=%+v", before, after)
					}
					cloneTestRead(t, filepath.Join(dst, "retained"), "keep")
					entries, err := os.ReadDir(dst)
					if err != nil || len(entries) != 1 {
						t.Fatalf("destination entries changed: %v, %v", entries, err)
					}
				})
			}
		}
	}
}

// The first Err call precedes preflight; the second is inside directory copying,
// after the verified proc directory was opened. No mutable global hooks needed.
type cloneReplaceProcContext struct {
	context.Context
	calls   int
	replace func()
}

func (ctx *cloneReplaceProcContext) Err() error {
	ctx.calls++
	if ctx.calls == 2 {
		ctx.replace()
	}
	return nil
}

func TestCloneRetainsProcDescriptor(t *testing.T) {
	mount := t.TempDir()
	cloneTestWrite(t, filepath.Join(mount, "src", "file"), "first")
	cloneTestWrite(t, filepath.Join(mount, "src", "nested", "file"), "second")
	procPath := filepath.Join(mount, "proc")
	if err := os.Symlink("/proc/self/fd", procPath); err != nil {
		t.Fatal(err)
	}
	replaced := false
	ctx := &cloneReplaceProcContext{Context: context.Background(), replace: func() {
		if err := os.Remove(procPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(procPath, 0700); err != nil {
			t.Fatal(err)
		}
		replaced = true
	}}
	if err := cloneVolumeFromProc(ctx, mount, "src", mount, "dst", cloneTestOptions(), procPath); err != nil {
		t.Fatal(err)
	}
	if !replaced {
		t.Fatal("proc path was not replaced during clone")
	}
	cloneTestRead(t, filepath.Join(mount, "dst", "file"), "first")
	cloneTestRead(t, filepath.Join(mount, "dst", "nested", "file"), "second")
	if fd, err := openCloneProc(procPath); err == nil {
		unix.Close(fd)
		t.Fatal("replacement proc path unexpectedly accepted")
	}
}
