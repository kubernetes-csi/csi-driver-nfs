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
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// This test only uses an explicitly supplied, already-mounted writable NFS
// directory. It never mounts anything and intentionally retains its unique
// scratch directory for inspection instead of recursively deleting NFS data.
func TestCloneNFSIntegration(t *testing.T) {
	mount := os.Getenv("CSI_NFS_CLONE_TEST_MOUNT")
	if mount == "" {
		t.Skip("set CSI_NFS_CLONE_TEST_MOUNT to an explicitly supplied writable NFS directory")
	}
	if !filepath.IsAbs(mount) {
		t.Fatal("CSI_NFS_CLONE_TEST_MOUNT must be absolute")
	}
	root, err := openCloneDirFlags(unix.AT_FDCWD, mount, false, 0, unix.O_PATH)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(root.Fd()), &fs); err != nil {
		t.Fatal(err)
	}
	if fs.Type != unix.NFS_SUPER_MAGIC {
		t.Fatalf("supplied directory is not NFS: filesystem magic %#x", fs.Type)
	}
	// MkdirTemp provides a unique mode-0700 namespace; no pre-existing files
	// are changed. The supplied mount and its ancestors must remain stable.
	scratch, err := os.MkdirTemp(mount, ".csi-clone-integration-")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("NFS integration artifacts retained for administrator inspection: %s", scratch)
	t.Run("merge-and-metadata", func(t *testing.T) {
		src := filepath.Join(scratch, "src")
		file := filepath.Join(src, "nested", "file")
		cloneTestWrite(t, file, "NFS payload")
		cloneTestWrite(t, filepath.Join(scratch, "existing", "retained"), "keep")
		cloneTestWrite(t, filepath.Join(scratch, "existing", "nested", "file"), "old")
		if err := os.Chmod(file, 0640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(src, 0750); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(1700000000, 0)
		if err := os.Chtimes(file, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("nested/file", filepath.Join(src, "link")); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(src, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		for _, target := range []string{"existing", "new"} {
			if err := cloneVolume(context.Background(), scratch, "src", scratch, target, cloneTestOptions()); err != nil {
				t.Fatalf("NFS clone to %s: %v", target, err)
			}
			cloneTestRead(t, filepath.Join(scratch, target, "nested", "file"), "NFS payload")
			link, err := os.Readlink(filepath.Join(scratch, target, "link"))
			if err != nil || link != "nested/file" {
				t.Fatalf("symlink: %q, %v", link, err)
			}
			for _, sub := range []string{"", "nested/file"} {
				var want, got unix.Stat_t
				if err := unix.Stat(filepath.Join(src, sub), &want); err != nil {
					t.Fatal(err)
				}
				if err := unix.Stat(filepath.Join(scratch, target, sub), &got); err != nil {
					t.Fatal(err)
				}
				if want.Mode != got.Mode || want.Uid != got.Uid || want.Gid != got.Gid || want.Mtim != got.Mtim {
					t.Fatalf("%s metadata mismatch: source mode/uid/gid/mtime=%o/%d/%d/%v destination=%o/%d/%d/%v",
						sub, want.Mode, want.Uid, want.Gid, want.Mtim, got.Mode, got.Uid, got.Gid, got.Mtim)
				}
			}
		}
		cloneTestRead(t, filepath.Join(scratch, "existing", "retained"), "keep")
	})
	t.Run("symlink-root", func(t *testing.T) {
		if err := os.Symlink("existing", filepath.Join(scratch, "alias")); err != nil {
			t.Fatal(err)
		}
		if err := cloneVolume(context.Background(), scratch, "src", scratch, "alias", cloneTestOptions()); err == nil {
			t.Fatal("symlink destination accepted")
		}
		cloneTestRead(t, filepath.Join(scratch, "existing", "retained"), "keep")
	})
	t.Run("overlap", func(t *testing.T) {
		if err := cloneVolume(context.Background(), scratch, "src", scratch, "src/child", cloneTestOptions()); err == nil {
			t.Fatal("overlapping destination accepted")
		}
		if _, err := os.Stat(filepath.Join(scratch, "src", "child")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("overlap created a child: %v", err)
		}
	})
	t.Run("failed-copy-keeps-root-private", func(t *testing.T) {
		// A regular source entry cannot replace a directory. This failure fixture
		// needs no server support for special files or privileged operations.
		cloneTestWrite(t, filepath.Join(scratch, "conflict-src", "entry"), "payload")
		dst := filepath.Join(scratch, "conflict-dst")
		if err := os.MkdirAll(filepath.Join(dst, "entry"), 0755); err != nil {
			t.Fatal(err)
		}
		cloneTestWrite(t, filepath.Join(dst, "entry", "retained"), "keep")
		if err := os.Chmod(dst, 0755); err != nil {
			t.Fatal(err)
		}
		if err := cloneVolume(context.Background(), scratch, "conflict-src", scratch, "conflict-dst", cloneTestOptions()); err == nil {
			t.Fatal("file/directory conflict succeeded")
		}
		st, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0700 {
			t.Fatalf("failed root not private: %v", st.Mode())
		}
		cloneTestRead(t, filepath.Join(dst, "entry", "retained"), "keep")
		entries, err := os.ReadDir(dst)
		if err != nil || len(entries) != 1 {
			t.Fatalf("temporary file not cleaned up: %v, %v", entries, err)
		}
	})
}
