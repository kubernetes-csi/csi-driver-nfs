//go:build linux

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
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

func restoreTestArchive(t *testing.T, path string, compression bool, headers ...*tar.Header) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	var out io.Writer = f
	var gz *gzip.Writer
	if compression {
		gz = gzip.NewWriter(f)
		out = gz
	}
	tw := tar.NewWriter(out)
	for _, h := range headers {
		h.Uid, h.Gid = os.Getuid(), os.Getgid()
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			if _, err := tw.Write([]byte("restored")[:h.Size]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if gz != nil {
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func restoreTestRead(t *testing.T, path, want string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil || string(b) != want {
		t.Fatalf("%s = %q, %v; want %q", path, b, err, want)
	}
}

func TestRestoreReplacesLeavesAndPreservesLinks(t *testing.T) {
	for _, compression := range []bool{false, true} {
		t.Run(fmt.Sprint(compression), func(t *testing.T) {
			root := t.TempDir()
			dst := filepath.Join(root, "dst")
			if err := os.Mkdir(dst, 0755); err != nil {
				t.Fatal(err)
			}
			neighbor := filepath.Join(root, "neighbor")
			if err := os.WriteFile(neighbor, []byte("unchanged"), 0640); err != nil {
				t.Fatal(err)
			}
			before, _ := os.Stat(neighbor)
			if err := os.Link(neighbor, filepath.Join(dst, "file")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dst, "unrelated"), []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			stamp := time.Unix(1500000000, 0)
			archive := filepath.Join(root, "archive")
			restoreTestArchive(t, archive, compression,
				&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0750, ModTime: stamp},
				&tar.Header{Name: "file", Typeflag: tar.TypeReg, Mode: 0644, Size: 8, ModTime: stamp},
				&tar.Header{Name: "hard", Typeflag: tar.TypeLink, Linkname: "file"},
				&tar.Header{Name: "hard2", Typeflag: tar.TypeLink, Linkname: "hard"},
				&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "file"})
			for retry := 0; retry < 2; retry++ {
				if err := TarUnpack(archive, dst, compression, TarLimits{}); err != nil {
					t.Fatal(err)
				}
				restoreTestRead(t, neighbor, "unchanged")
				restoreTestRead(t, filepath.Join(dst, "unrelated"), "keep")
				after, _ := os.Stat(neighbor)
				if !os.SameFile(before, after) || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) {
					t.Fatal("neighbor metadata changed")
				}
				fi, _ := os.Stat(filepath.Join(dst, "file"))
				for _, n := range []string{"hard", "hard2"} {
					restoreTestRead(t, filepath.Join(dst, n), "restored")
					hi, _ := os.Stat(filepath.Join(dst, n))
					if !os.SameFile(fi, hi) {
						t.Fatal("hardlink identity lost")
					}
				}
				if uid, gid, err := fileOwner(filepath.Join(dst, "file")); err != nil || uid != os.Getuid() || gid != os.Getgid() {
					t.Fatalf("file owner = %d:%d, %v", uid, gid, err)
				}
				if !fi.ModTime().Equal(stamp) {
					t.Fatal("file timestamp lost")
				}
				if link, err := os.Readlink(filepath.Join(dst, "link")); err != nil || link != "file" {
					t.Fatalf("symlink = %q, %v", link, err)
				}
			}
		})
	}
}

func TestRestoreRejectsRootAndAncestorSymlinks(t *testing.T) {
	for _, kind := range []string{"destination", "source", "destination-parent"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			source, dst, outside := filepath.Join(root, "source"), filepath.Join(root, "dst"), filepath.Join(root, "neighbor")
			for _, p := range []string{source, outside} {
				if err := os.Mkdir(p, 0750); err != nil {
					t.Fatal(err)
				}
			}
			archive := filepath.Join(source, "archive")
			restoreTestArchive(t, archive, false, &tar.Header{Name: "file", Typeflag: tar.TypeReg, Mode: 0600, Size: 8})
			before, _ := os.Stat(outside)
			switch kind {
			case "source":
				link := filepath.Join(root, "source-link")
				if err := os.Symlink(source, link); err != nil {
					t.Fatal(err)
				}
				archive = filepath.Join(link, "archive")
			case "destination":
				if err := os.Symlink(outside, dst); err != nil {
					t.Fatal(err)
				}
			case "destination-parent":
				if err := os.Symlink(outside, dst); err != nil {
					t.Fatal(err)
				}
				dst = filepath.Join(dst, "child")
			}
			if err := TarUnpack(archive, dst, false, TarLimits{}); err == nil {
				t.Fatal("expected symlink rejection")
			}
			after, _ := os.Stat(outside)
			if before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) {
				t.Fatal("neighbor metadata changed")
			}
		})
	}
}

func TestRestoreHardlinkRequiresArchiveTarget(t *testing.T) {
	root := t.TempDir()
	dst := filepath.Join(root, "dst")
	if err := os.Mkdir(dst, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "old"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(root, "archive")
	restoreTestArchive(t, archive, false, &tar.Header{Name: "new", Typeflag: tar.TypeLink, Linkname: "old"})
	if err := TarUnpack(archive, dst, false, TarLimits{}); err == nil {
		t.Fatal("expected target rejection")
	}
	restoreTestRead(t, filepath.Join(dst, "old"), "keep")
}

// Force a directory rename between entries. Metadata and writes remain on the
// pinned original directory and do not follow its replacement symlink.
func TestRestorePinnedDirectoryAfterRename(t *testing.T) {
	root := t.TempDir()
	dst := filepath.Join(root, "dst")
	outside := filepath.Join(root, "neighbor")
	if err := os.Mkdir(outside, 0750); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(root, "archive")
	restoreTestArchive(t, archive, false, &tar.Header{Name: "dir", Typeflag: tar.TypeDir, Mode: 0755}, &tar.Header{Name: "dir/file", Typeflag: tar.TypeReg, Mode: 0600, Size: 8})
	ctx := &restoreRenameContext{Context: context.Background(), t: t, dst: dst, outside: outside}
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := restoreArchiveToRoot(ctx, f, root, "dst", false, TarLimits{}, cloneOptions{uid: unsetOwner, gid: unsetOwner}); err != nil {
		t.Fatal(err)
	}
	restoreTestRead(t, filepath.Join(dst, "moved", "file"), "restored")
	if _, err := os.Stat(filepath.Join(outside, "file")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("replacement directory used")
	}
	fi, _ := os.Stat(outside)
	if fi.Mode().Perm() != 0750 {
		t.Fatal("replacement metadata changed")
	}
}

type restoreRenameContext struct {
	context.Context
	t            *testing.T
	dst, outside string
	done         bool
}

func (c *restoreRenameContext) Err() error {
	if !c.done {
		dir := filepath.Join(c.dst, "dir")
		if _, err := os.Stat(dir); err == nil {
			c.done = true
			if err := os.Rename(dir, filepath.Join(c.dst, "moved")); err != nil {
				c.t.Fatal(err)
			}
			if err := os.Symlink(c.outside, dir); err != nil {
				c.t.Fatal(err)
			}
		}
	}
	return nil
}

func TestCreateVolumeRootedSnapshotRestore(t *testing.T) {
	for _, external := range []bool{false, true} {
		for _, kind := range []string{"hardlink", "root-symlink", "source-symlink"} {
			t.Run(fmt.Sprintf("%v/%s", external, kind), func(t *testing.T) {
				root := t.TempDir()
				cs := initTestController(t)
				cs.Driver.workingMountDir = filepath.Join(root, "mounts")
				cs.Driver.useTarCommandInSnapshot = external
				snapDir := filepath.Join(cs.Driver.workingMountDir, "snapshot-name", "snapshot-name")
				if err := os.MkdirAll(snapDir, 0700); err != nil {
					t.Fatal(err)
				}
				restoreTestArchive(t, filepath.Join(snapDir, "src-pv-name.tar"), false, &tar.Header{Name: "data", Typeflag: tar.TypeReg, Mode: 0600, Size: 8})
				dst := filepath.Join(cs.Driver.workingMountDir, "restored-volume", "restored-volume")
				outside := filepath.Join(root, "neighbor")
				if err := os.Mkdir(outside, 0750); err != nil {
					t.Fatal(err)
				}
				neighbor := filepath.Join(outside, "data")
				if err := os.WriteFile(neighbor, []byte("unchanged"), 0640); err != nil {
					t.Fatal(err)
				}
				before, _ := os.Stat(outside)
				if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
					t.Fatal(err)
				}
				if kind == "root-symlink" {
					if err := os.Symlink(outside, dst); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.Mkdir(dst, 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.Link(neighbor, filepath.Join(dst, "data")); err != nil {
						t.Fatal(err)
					}
				}
				if kind == "source-symlink" {
					moved := filepath.Join(root, "source")
					if err := os.Rename(snapDir, moved); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(moved, snapDir); err != nil {
						t.Fatal(err)
					}
				}
				req := &csi.CreateVolumeRequest{Name: "restored-volume", Parameters: map[string]string{paramServer: "fixture.invalid", paramShare: "share", mountPermissionsField: "0751", paramUID: fmt.Sprint(os.Getuid()), paramGID: fmt.Sprint(os.Getgid())}, VolumeCapabilities: []*csi.VolumeCapability{{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}, AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}}}, VolumeContentSource: &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Snapshot{Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: "fixture.invalid#share#snapshot-name#snapshot-name#src-pv-name"}}}}
				_, err := cs.CreateVolume(context.Background(), req)
				if kind == "hardlink" {
					if err != nil {
						t.Fatal(err)
					}
					restoreTestRead(t, filepath.Join(dst, "data"), "restored")
					fi, _ := os.Stat(dst)
					if fi.Mode().Perm() != 0751 {
						t.Fatalf("root mode=%v", fi.Mode())
					}
					uid, gid, e := fileOwner(dst)
					if e != nil || uid != os.Getuid() || gid != os.Getgid() {
						t.Fatalf("root owner=%d:%d %v", uid, gid, e)
					}
				} else if err == nil {
					t.Fatal("expected symlink rejection")
				}
				restoreTestRead(t, neighbor, "unchanged")
				after, _ := os.Stat(outside)
				if before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) {
					t.Fatal("neighbor metadata changed")
				}
			})
		}
	}
}

func TestRestoreDuplicateEntries(t *testing.T) {
	root := t.TempDir()
	archive, dst := filepath.Join(root, "archive"), filepath.Join(root, "dst")
	restoreTestArchive(t, archive, false,
		&tar.Header{Name: "file", Typeflag: tar.TypeReg, Mode: 0644, Size: 8},
		&tar.Header{Name: "hard", Typeflag: tar.TypeLink, Linkname: "file"},
		&tar.Header{Name: "file", Typeflag: tar.TypeReg, Mode: 0644, Size: 4},
		&tar.Header{Name: "newhard", Typeflag: tar.TypeLink, Linkname: "file"},
		&tar.Header{Name: "leaf", Typeflag: tar.TypeReg, Mode: 0600, Size: 8},
		&tar.Header{Name: "leaf", Typeflag: tar.TypeSymlink, Linkname: "file"})
	if err := TarUnpack(archive, dst, false, TarLimits{}); err != nil {
		t.Fatal(err)
	}
	restoreTestRead(t, filepath.Join(dst, "hard"), "restored")
	restoreTestRead(t, filepath.Join(dst, "newhard"), "rest")
	restoreTestRead(t, filepath.Join(dst, "leaf"), "rest")
	old, _ := os.Stat(filepath.Join(dst, "hard"))
	newFile, _ := os.Stat(filepath.Join(dst, "file"))
	if os.SameFile(old, newFile) {
		t.Fatal("duplicate regular entry rewrote earlier hardlink")
	}
}
