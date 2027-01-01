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
)

// Publication needs write/search permission on its parent, not enumeration.
func TestSnapshotWriteSearchOnlyParents(t *testing.T) {
	const helperEnv = "CSI_NFS_SNAPSHOT_PERMISSIONS_HELPER"
	if os.Getenv(helperEnv) == "1" {
		if os.Geteuid() == 0 {
			t.Fatal("permission regression must not run as root")
		}
		for _, subdir := range []string{"snapshot", "parent/snapshot"} {
			t.Run(subdir, func(t *testing.T) {
				src, dst := t.TempDir(), t.TempDir()
				cloneTestWrite(t, filepath.Join(src, "file"), "payload")
				parent := filepath.Join(dst, filepath.Dir(subdir))
				if err := os.MkdirAll(parent, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(parent, 0300); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := os.Chmod(parent, 0700); err != nil {
						t.Error(err)
					}
				}()
				snap := &nfsSnapshot{id: "id", src: "source"}
				size, err := packSnapshotContext(context.Background(), src, ".", dst, subdir, snap, "source-id", true, TarLimits{})
				if err != nil {
					t.Fatal(err)
				}
				retry, err := existingSnapshot(context.Background(), dst, subdir, snap, "source-id", TarLimits{})
				if err != nil || retry != size {
					t.Fatalf("retry: %+v, %v; want %+v", retry, err, size)
				}
				info, err := os.Stat(parent)
				if err != nil || info.Mode().Perm() != 0300 {
					t.Fatalf("parent mode changed: %v, %v", info, err)
				}
			})
		}
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestSnapshotWriteSearchOnlyParents$", "-test.v")
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	if os.Geteuid() == 0 {
		// The go-test binary may live below root-only build/temp directories. Copy
		// it into a traversable directory instead of weakening those directories.
		dir, err := os.MkdirTemp("", "nfs-snapshot-permissions-")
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
		t.Fatalf("unprivileged snapshot: %v\n%s", err, output)
	}
}
