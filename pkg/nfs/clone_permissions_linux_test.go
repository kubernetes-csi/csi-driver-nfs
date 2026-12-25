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
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Run without DAC override even in root CI: root-squashed NFS clients cannot
// list write/search-only export ancestors, but can traverse them and clone.
func TestCloneWriteSearchOnlyAncestors(t *testing.T) {
	const helperEnv = "CSI_NFS_CLONE_PERMISSIONS_HELPER"
	if os.Getenv(helperEnv) == "1" {
		if os.Geteuid() == 0 {
			t.Fatal("permission regression must not run as root")
		}
		for _, destination := range []string{"existing", "generated/volume", "."} {
			t.Run(destination, func(t *testing.T) {
				srcMount, dstMount := t.TempDir(), t.TempDir()
				srcParent, dstParent := filepath.Join(srcMount, "source-parent"), filepath.Join(dstMount, "destination-parent")
				source := filepath.Join(srcParent, "volume")
				cloneTestWrite(t, filepath.Join(source, "nested", "file"), "payload")
				if err := os.MkdirAll(filepath.Join(dstParent, "existing"), 0750); err != nil {
					t.Fatal(err)
				}
				stamp := time.Unix(1700000000, 123456789)
				if err := os.Chtimes(filepath.Join(source, "nested", "file"), stamp, stamp); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(source, 0750); err != nil {
					t.Fatal(err)
				}
				ancestors := []string{srcMount, srcParent, dstMount}
				if destination != "." {
					ancestors = append(ancestors, dstParent)
				}
				for _, path := range ancestors {
					if err := os.Chmod(path, 0300); err != nil {
						t.Fatal(err)
					}
					defer func() {
						if err := os.Chmod(path, 0700); err != nil {
							t.Error(err)
						}
					}()
					if _, err := os.ReadDir(path); !os.IsPermission(err) {
						t.Fatalf("ancestor %s must deny listing, got %v", path, err)
					}
				}
				var pinned []*os.File
				root, err := openCloneRootWalk(srcMount, "source-parent/volume", false, nil, &pinned)
				defer func() {
					for _, ancestor := range pinned {
						ancestor.Close()
					}
				}()
				if err != nil {
					t.Fatal(err)
				}
				defer root.Close()
				for _, ancestor := range pinned {
					flags, err := unix.FcntlInt(ancestor.Fd(), unix.F_GETFL, 0)
					if err != nil || flags&unix.O_PATH == 0 {
						t.Fatalf("ancestor is not O_PATH: flags=%x, error=%v", flags, err)
					}
				}
				flags, err := unix.FcntlInt(root.Fd(), unix.F_GETFL, 0)
				if err != nil || flags&unix.O_PATH != 0 {
					t.Fatalf("volume root must support enumeration and metadata: flags=%x, error=%v", flags, err)
				}
				var srcBefore unix.Stat_t
				if err := unix.Stat(filepath.Join(source, "nested", "file"), &srcBefore); err != nil {
					t.Fatal(err)
				}
				if err := cloneVolume(context.Background(), srcMount, "source-parent/volume", dstMount, "destination-parent/"+destination, cloneTestOptions()); err != nil {
					t.Fatal(err)
				}
				copied := filepath.Join(dstParent, destination, "nested", "file")
				cloneTestRead(t, copied, "payload")
				var got unix.Stat_t
				if err := unix.Stat(copied, &got); err != nil {
					t.Fatal(err)
				}
				if got.Mode != srcBefore.Mode || got.Uid != srcBefore.Uid || got.Gid != srcBefore.Gid || got.Mtim != srcBefore.Mtim {
					t.Fatalf("file metadata not preserved: %+v, want %+v", got, srcBefore)
				}
				info, err := os.Stat(filepath.Join(dstParent, destination))
				if err != nil || info.Mode().Perm() != 0750 {
					t.Fatalf("root mode not preserved: %v, %v", info, err)
				}
				for _, path := range ancestors {
					info, err := os.Stat(path)
					if err != nil || info.Mode().Perm() != 0300 {
						t.Fatalf("ancestor mode changed: %s: %v, %v", path, info, err)
					}
				}
			})
		}
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestCloneWriteSearchOnlyAncestors$", "-test.v")
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	if os.Geteuid() == 0 {
		// The go-test binary may live below root-only build/temp directories. Copy
		// it into a traversable directory instead of weakening those directories.
		dir, err := os.MkdirTemp("", "nfs-clone-permissions-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		if err := os.Chmod(dir, 0755); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(executable)
		if err != nil {
			t.Fatal(err)
		}
		executable = filepath.Join(dir, "clone.test")
		if err := os.WriteFile(executable, data, 0755); err != nil {
			t.Fatal(err)
		}
		scratch := filepath.Join(dir, "scratch")
		if err := os.Mkdir(scratch, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(scratch, 65534, 65534); err != nil {
			t.Fatal(err)
		}
		cmd.Path, cmd.Args[0] = executable, executable
		cmd.Dir = dir
		cmd.Env = append(cmd.Env, "TMPDIR="+scratch)
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("unprivileged clone: %v\n%s", err, output)
	}
}
