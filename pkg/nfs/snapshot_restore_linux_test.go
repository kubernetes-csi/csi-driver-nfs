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
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/sys/unix"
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

// Force a directory rename between entries. Reopening fails closed rather than
// following the replacement or claiming continuity on the renamed original.
func TestRestoreRejectsDirectoryAfterRename(t *testing.T) {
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
	if err := restoreArchiveToRoot(ctx, f, root, "dst", false, TarLimits{}, cloneOptions{uid: unsetOwner, gid: unsetOwner}); err == nil {
		t.Fatal("expected changed directory rejection")
	}
	if _, err := os.Stat(filepath.Join(dst, "moved", "file")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected continued write after rename")
	}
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

// Run with a low limit in a child process so parallel tests cannot observe the
// process-wide rlimit. Both data and directory counts exceed the fd allowance.
func TestRestoreBoundedDescriptors(t *testing.T) {
	if os.Getenv("CSI_RESTORE_LOW_FD_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRestoreBoundedDescriptors$", "-test.v")
		cmd.Env = append(os.Environ(), "CSI_RESTORE_LOW_FD_CHILD=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("low fd subprocess: %v\n%s", err, out)
		}
		t.Log(string(out))
		return
	}
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	if limit.Max < 256 {
		t.Fatalf("need hard fd limit >=256, got %d", limit.Max)
	}
	limit.Cur = 256
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	fdCount := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	for _, compressed := range []bool{false, true} {
		t.Run(fmt.Sprint(compressed), func(t *testing.T) {
			root := t.TempDir()
			archive := filepath.Join(root, "archive")
			stamp := time.Unix(1700000000, 0)
			headers := []*tar.Header{{Name: ".", Typeflag: tar.TypeDir, Mode: 0750, ModTime: stamp}}
			for i := 0; i < 512; i++ {
				headers = append(headers,
					&tar.Header{Name: fmt.Sprintf("file-%04d", i), Mode: 0640, Typeflag: tar.TypeReg, Size: 8, ModTime: stamp},
					&tar.Header{Name: fmt.Sprintf("tree/dir-%04d", i), Mode: 0751, Typeflag: tar.TypeDir, ModTime: stamp},
					&tar.Header{Name: fmt.Sprintf("tree/dir-%04d/child", i), Mode: 0700, Typeflag: tar.TypeDir, ModTime: stamp})
			}
			// A long chain refers to one inode, not one open descriptor per alias.
			previous := "file-0000"
			for i := 0; i < 512; i++ {
				name := fmt.Sprintf("tree/dir-%04d/child/link", i)
				headers = append(headers, &tar.Header{Name: name, Typeflag: tar.TypeLink, Linkname: previous})
				previous = name
			}
			// Duplicate content must not alter the old inode retained by the chain.
			headers = append(headers, &tar.Header{Name: "file-0000", Typeflag: tar.TypeReg, Mode: 0600, Size: 4})
			restoreTestArchive(t, archive, compressed, headers...)
			before := fdCount()
			dst := filepath.Join(root, "dst")
			for retry := 0; retry < 2; retry++ {
				if err := TarUnpack(archive, dst, compressed, TarLimits{}); err != nil {
					t.Fatal(err)
				}
				if after := fdCount(); after != before {
					t.Fatalf("fd leak: before=%d after=%d", before, after)
				}
				restoreTestNoTemps(t, dst)
			}
			restoreTestRead(t, filepath.Join(dst, "file-0000"), "rest")
			first, err := os.Stat(filepath.Join(dst, "tree/dir-0000/child/link"))
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 512; i++ {
				link := filepath.Join(dst, fmt.Sprintf("tree/dir-%04d/child/link", i))
				restoreTestRead(t, link, "restored")
				info, err := os.Stat(link)
				if err != nil {
					t.Fatal(err)
				}
				if !os.SameFile(first, info) || info.Mode().Perm() != 0640 || !info.ModTime().Equal(stamp) {
					t.Fatalf("hardlink metadata/identity: %s", link)
				}
				dir, err := os.Stat(filepath.Join(dst, fmt.Sprintf("tree/dir-%04d", i)))
				if err != nil {
					t.Fatal(err)
				}
				if dir.Mode().Perm() != 0751 || !dir.ModTime().Equal(stamp) {
					t.Fatal("directory metadata changed")
				}
			}
			info, err := os.Stat(dst)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0750 || !info.ModTime().Equal(stamp) {
				t.Fatal("root metadata changed by staging cleanup")
			}
		})
	}
}

func restoreTestNoTemps(t *testing.T, root string) {
	t.Helper()
	if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasPrefix(entry.Name(), ".csi-restore-") {
			t.Errorf("leftover temporary entry: %s", path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Cancellation occurs with populated staging, not only before extraction.
func TestRestoreCleansStagingOnError(t *testing.T) {
	for _, kind := range []string{"cancel", "bad-link", "size-limit", "truncated"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			archive := filepath.Join(root, "archive")
			headers := []*tar.Header{{Name: "data", Typeflag: tar.TypeReg, Mode: 0600, Size: 8}}
			if kind == "bad-link" {
				headers = append(headers, &tar.Header{Name: "link", Typeflag: tar.TypeLink, Linkname: "missing"})
			} else {
				headers = append(headers, &tar.Header{Name: "second", Typeflag: tar.TypeReg, Mode: 0600, Size: 8})
			}
			restoreTestArchive(t, archive, false, headers...)
			if kind == "truncated" {
				if err := os.Truncate(archive, 1538); err != nil {
					t.Fatal(err)
				}
			}
			dst := filepath.Join(root, "dst")
			var ctx context.Context = context.Background()
			if kind == "cancel" {
				ctx = &restoreCancelContext{Context: ctx, path: filepath.Join(dst, "data")}
			}
			var limits TarLimits
			if kind == "size-limit" {
				limits.MaxFiles = 1
			}
			f, err := os.Open(archive)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			err = restoreArchiveToRoot(ctx, f, root, "dst", false, limits, cloneOptions{uid: unsetOwner, gid: unsetOwner})
			if err == nil {
				t.Fatal("expected restore failure")
			}
			if kind == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatalf("unexpected cancellation: %v", err)
			}
			restoreTestRead(t, filepath.Join(dst, "data"), "restored")
			restoreTestNoTemps(t, dst)
		})
	}
}

type restoreCancelContext struct {
	context.Context
	path string
}

func (c *restoreCancelContext) Err() error {
	if _, err := os.Stat(c.path); err == nil {
		return context.Canceled
	}
	return nil
}

func TestRestoreRejectsDirectoryIdentityReplacement(t *testing.T) {
	root := t.TempDir()
	f, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	proc, err := openCloneProc("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(proc)
	r := &snapshotRestorer{ctx: context.Background(), proc: proc, root: f, dirs: make(map[string]*restoreDirectory)}
	dir, err := r.directory("a/b")
	if err != nil {
		t.Fatal(err)
	}
	dir.Close()
	if err := os.Rename(filepath.Join(root, "a"), filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "a/b"), 0751); err != nil {
		t.Fatal(err)
	}
	if dir, err := r.directory("a/b"); err == nil {
		dir.Close()
		t.Fatal("replacement directory accepted")
	}
	info, err := os.Stat(filepath.Join(root, "a"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0751 {
		t.Fatal("replacement permissions modified")
	}
}

func TestRestoreStagedPinsAndDuplicateNames(t *testing.T) {
	root := t.TempDir()
	dst := filepath.Join(root, "dst")
	if err := os.Mkdir(dst, 0700); err != nil {
		t.Fatal(err)
	}
	rootFD, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer rootFD.Close()
	stageName := ".csi-restore-stage-test"
	if err := unix.Mkdirat(int(rootFD.Fd()), stageName, 0700); err != nil {
		t.Fatal(err)
	}
	stage, err := openCloneDir(int(rootFD.Fd()), stageName, false)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()
	proc, err := openCloneProc("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(proc)
	r := &snapshotRestorer{ctx: context.Background(), proc: proc, root: rootFD, stage: stage, stageName: stageName,
		dirs: make(map[string]*restoreDirectory), files: make(map[string]*restoreFile), pins: make(map[string]bool)}
	entry := func(h *tar.Header, data string) {
		t.Helper()
		h.Uid, h.Gid = os.Getuid(), os.Getgid()
		if err := r.entry(strings.NewReader(data), h); err != nil {
			t.Fatal(err)
		}
	}
	entry(&tar.Header{Name: "file", Typeflag: tar.TypeReg, Mode: 0600, Size: 3}, "old")
	// Replacing the published name cannot redirect a subsequent archive link.
	if err := os.Rename(filepath.Join(dst, "file"), filepath.Join(dst, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "file"), []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	entry(&tar.Header{Name: "alias", Typeflag: tar.TypeLink, Linkname: "file"}, "")
	restoreTestRead(t, filepath.Join(dst, "alias"), "old")
	entry(&tar.Header{Name: "file", Typeflag: tar.TypeReg, Mode: 0600, Size: 3}, "new")
	// Self-link replacement must not prematurely unlink its sole private pin.
	entry(&tar.Header{Name: "file", Typeflag: tar.TypeLink, Linkname: "file"}, "")
	entry(&tar.Header{Name: "chain", Typeflag: tar.TypeLink, Linkname: "alias"}, "")
	entry(&tar.Header{Name: "alias", Typeflag: tar.TypeSymlink, Linkname: "file"}, "")
	entry(&tar.Header{Name: "chain", Typeflag: tar.TypeSymlink, Linkname: "file"}, "")
	activePins := 0
	for _, active := range r.pins {
		if active {
			activePins++
		}
	}
	if activePins != 1 {
		t.Fatalf("superseded inode retained: %d pins", activePins)
	}
	restoreTestRead(t, filepath.Join(dst, "file"), "new")
	if err := r.entry(strings.NewReader(""), &tar.Header{Name: "bad", Typeflag: tar.TypeLink, Linkname: "alias"}); err == nil {
		t.Fatal("symlink archive target accepted")
	}
	if err := r.entry(strings.NewReader(""), &tar.Header{Name: stageName + "/payload", Typeflag: tar.TypeReg}); err == nil {
		t.Fatal("archive allowed into private stage")
	}
	if err := r.cleanup(); err != nil {
		t.Fatal(err)
	}
	restoreTestNoTemps(t, dst)
}

func TestRestoreCleanupDoesNotFollowStageReplacement(t *testing.T) {
	root := t.TempDir()
	rootFD, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer rootFD.Close()
	stageName := ".csi-restore-stage-test"
	stagePath := filepath.Join(root, stageName)
	if err := os.Mkdir(stagePath, 0700); err != nil {
		t.Fatal(err)
	}
	stage, err := os.Open(stagePath)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()
	if err := os.WriteFile(filepath.Join(stagePath, "pin"), []byte("staged"), 0600); err != nil {
		t.Fatal(err)
	}
	r := &snapshotRestorer{root: rootFD, stage: stage, stageName: stageName, pins: map[string]bool{"pin": true}}
	moved := filepath.Join(root, "moved")
	if err := os.Rename(stagePath, moved); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "pin"), []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, stagePath); err != nil {
		t.Fatal(err)
	}
	if err := r.cleanup(); err == nil {
		t.Fatal("expected staging identity mismatch")
	}
	restoreTestRead(t, filepath.Join(outside, "pin"), "unchanged")
	entries, err := os.ReadDir(moved)
	if err != nil || len(entries) != 0 {
		t.Fatalf("original staging data not cleaned: %v, %v", entries, err)
	}
	if _, err := os.Readlink(stagePath); err != nil {
		t.Fatal("replacement unexpectedly removed")
	}
}

func TestRestoreImplicitDirectoryMetadata(t *testing.T) {
	for _, differentOwner := range []bool{false, true} {
		t.Run(fmt.Sprintf("different-owner=%v", differentOwner), func(t *testing.T) {
			if differentOwner && os.Geteuid() != 0 {
				t.Skip("changing directory ownership requires root")
			}
			root := t.TempDir()
			private := filepath.Join(root, "dst", "private")
			if err := os.MkdirAll(private, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(private, "unrelated"), []byte("secret"), 0600); err != nil {
				t.Fatal(err)
			}
			if differentOwner {
				if err := os.Chown(private, 12345, 23456); err != nil {
					t.Fatal(err)
				}
			}
			// Include special mode bits, which chmod(0700) temporarily removes.
			if err := unix.Chmod(private, 02700); err != nil {
				t.Fatal(err)
			}
			var before, after unix.Stat_t
			if err := unix.Stat(private, &before); err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(root, "archive")
			restoreTestArchive(t, archive, false,
				&tar.Header{Name: "private/newfile", Typeflag: tar.TypeReg, Mode: 0600, Size: 8},
				&tar.Header{Name: "new/parent/file", Typeflag: tar.TypeReg, Mode: 0600, Size: 8})
			if err := unpackArchive(archive, filepath.Join(root, "dst"), false, TarLimits{}); err != nil {
				t.Fatal(err)
			}
			if err := unix.Stat(private, &after); err != nil {
				t.Fatal(err)
			}
			if after.Mode != before.Mode || after.Uid != before.Uid || after.Gid != before.Gid {
				t.Fatalf("implicit directory metadata changed: mode/uid/gid %o/%d/%d -> %o/%d/%d", before.Mode, before.Uid, before.Gid, after.Mode, after.Uid, after.Gid)
			}
			restoreTestRead(t, filepath.Join(private, "unrelated"), "secret")
			restoreTestRead(t, filepath.Join(private, "newfile"), "restored")
			for _, path := range []string{"new", "new/parent"} {
				var st unix.Stat_t
				if err := unix.Stat(filepath.Join(root, "dst", path), &st); err != nil {
					t.Fatal(err)
				}
				if st.Mode&07777 != 0755 || st.Uid != uint32(os.Geteuid()) || st.Gid != uint32(os.Getegid()) {
					t.Fatalf("new implicit directory %s: mode/uid/gid %o/%d/%d", path, st.Mode, st.Uid, st.Gid)
				}
			}
		})
	}
}

func TestRestoreRootFinalMode(t *testing.T) {
	for _, existing := range []bool{false, true} {
		for _, headerMode := range []int64{0, 0711} {
			for _, explicitMode := range []uint32{0, 0750} {
				t.Run(fmt.Sprintf("existing=%v/header=%o/explicit=%o", existing, headerMode, explicitMode), func(t *testing.T) {
					root := t.TempDir()
					dst := filepath.Join(root, "parent", "dst")
					if existing {
						if err := os.MkdirAll(dst, 0700); err != nil {
							t.Fatal(err)
						}
						// Ignore inherited setgid when setting up this mode matrix.
						if err := unix.Chmod(dst, 0700); err != nil {
							t.Fatal(err)
						}
					}
					var headers []*tar.Header
					if headerMode != 0 {
						headers = append(headers, &tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: headerMode})
					}
					headers = append(headers, &tar.Header{Name: "file", Typeflag: tar.TypeReg, Mode: 0600, Size: 8})
					archive := filepath.Join(root, "archive")
					restoreTestArchive(t, archive, false, headers...)
					f, err := os.Open(archive)
					if err != nil {
						t.Fatal(err)
					}
					defer f.Close()
					if err := restoreArchiveToRoot(context.Background(), f, root, "parent/dst", false, TarLimits{}, cloneOptions{mode: explicitMode, uid: unsetOwner, gid: unsetOwner}); err != nil {
						t.Fatal(err)
					}
					want := uint32(0755)
					if existing {
						want = 0700
					}
					if headerMode != 0 {
						want = uint32(headerMode)
					}
					if explicitMode != 0 {
						want = explicitMode
					}
					var st unix.Stat_t
					if err := unix.Stat(dst, &st); err != nil {
						t.Fatal(err)
					}
					if st.Mode&07777 != want {
						t.Fatalf("root mode = %o, want %o", st.Mode&07777, want)
					}
					restoreTestRead(t, filepath.Join(dst, "file"), "restored")
				})
			}
		}
	}
}

// Cancel deterministically after one partial payload read, not between entries.
type restoreCancelReader struct {
	cancel     context.CancelFunc
	reads      int
	beforeRead func()
}

func (r *restoreCancelReader) Read(p []byte) (int, error) {
	if r.beforeRead != nil {
		r.beforeRead()
	}
	r.reads++
	if len(p) > 1024 {
		p = p[:1024]
	}
	for i := range p {
		p[i] = 'x'
	}
	r.cancel()
	return len(p), nil
}

func TestRestoreCancelsDuringFileCopy(t *testing.T) {
	root := t.TempDir()
	rootFD, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer rootFD.Close()
	stageName := ".csi-restore-stage-test"
	stage, err := openCloneDirMode(int(rootFD.Fd()), stageName, true, 0700)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	proc, err := openCloneProc("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(proc)
	r := &snapshotRestorer{ctx: ctx, proc: proc, root: rootFD, stage: stage, stageName: stageName,
		dirs: make(map[string]*restoreDirectory), files: make(map[string]*restoreFile), pins: make(map[string]bool)}
	payload := &restoreCancelReader{cancel: cancel, beforeRead: func() {
		// No destination temporary name may expose the inode during payload
		// copying; the exact fresh inode must already be pinned privately.
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".csi-restore-") && entry.Name() != stageName {
				t.Fatalf("temporary inode still visible during copy: %s", entry.Name())
			}
		}
		pins, err := os.ReadDir(filepath.Join(root, stageName))
		if err != nil || len(pins) != 1 {
			t.Fatalf("private pins during copy = %v, %v; want one", pins, err)
		}
	}}
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	err = r.entry(payload, &tar.Header{Name: "file", Typeflag: tar.TypeReg, Mode: 0600, Size: 1 << 20, Uid: os.Getuid(), Gid: os.Getgid()})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("entry error = %v, want context.Canceled", err)
	}
	if payload.reads != 1 {
		t.Fatalf("read payload %d times after cancellation; want one read", payload.reads)
	}
	restoreTestRead(t, filepath.Join(root, "file"), "original")
	if err := r.cleanup(); err != nil {
		t.Fatal(err)
	}
	restoreTestNoTemps(t, root)
}

func TestRestorePAXExtendedTimestamps(t *testing.T) {
	for _, year := range []int{1600, 2300} {
		for _, accessTimeSet := range []bool{false, true} {
			t.Run(fmt.Sprintf("year=%d/access-time=%v", year, accessTimeSet), func(t *testing.T) {
				root := t.TempDir()
				mtime := time.Date(year, time.January, 2, 3, 4, 5, 123456789, time.UTC)
				atime := mtime
				if accessTimeSet {
					atime = mtime.Add(2*time.Hour + 17*time.Nanosecond)
				}
				mt, modErr := unix.TimeToTimespec(mtime)
				at, accessErr := unix.TimeToTimespec(atime)
				if modErr == nil && accessErr == nil {
					// Some filesystems clamp old/future times even on 64-bit hosts.
					// Check support independently so clamps cannot hide conversion bugs.
					probe := filepath.Join(root, "probe")
					if err := os.WriteFile(probe, nil, 0600); err != nil {
						t.Fatal(err)
					}
					if err := unix.UtimesNanoAt(unix.AT_FDCWD, probe, []unix.Timespec{at, mt}, 0); err != nil {
						t.Skipf("filesystem does not support test timestamp: %v", err)
					}
					var st unix.Stat_t
					if err := unix.Stat(probe, &st); err != nil {
						t.Fatal(err)
					}
					if st.Atim != at || st.Mtim != mt {
						t.Skipf("filesystem clamps year %d timestamps", year)
					}
				}
				h := &tar.Header{Name: "file", Typeflag: tar.TypeReg, Format: tar.FormatPAX, Mode: 0600, Size: 8, ModTime: mtime}
				if accessTimeSet {
					h.AccessTime = atime
				}
				archive := filepath.Join(root, "archive")
				restoreTestArchive(t, archive, false, h)
				dst := filepath.Join(root, "dst")
				err := unpackArchive(archive, dst, false, TarLimits{})
				if modErr != nil || accessErr != nil {
					if !errors.Is(err, unix.ERANGE) {
						t.Fatalf("restore error = %v, want timestamp range error", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				var st unix.Stat_t
				if err := unix.Stat(filepath.Join(dst, "file"), &st); err != nil {
					t.Fatal(err)
				}
				if st.Atim != at || st.Mtim != mt {
					t.Fatalf("restored atime/mtime = %v/%v, want %v/%v", st.Atim, st.Mtim, at, mt)
				}
			})
		}
	}
}

// Linux POSIX ACL xattrs use a little-endian version followed by tag/perm/id
// entries. Exercise the real filesystem ACL inheritance without setfacl or root.
func restoreTestDefaultACL(t *testing.T, path string, uid uint32) {
	t.Helper()
	acl := binary.LittleEndian.AppendUint32(nil, 2)
	for _, entry := range []struct {
		tag, perm uint16
		id        uint32
	}{
		{1, 7, ^uint32(0)},  // owner
		{2, 4, uid},         // named user: read
		{4, 0, ^uint32(0)},  // group
		{16, 4, ^uint32(0)}, // mask
		{32, 0, ^uint32(0)}, // other
	} {
		acl = binary.LittleEndian.AppendUint16(acl, entry.tag)
		acl = binary.LittleEndian.AppendUint16(acl, entry.perm)
		acl = binary.LittleEndian.AppendUint32(acl, entry.id)
	}
	if err := unix.Setxattr(path, "system.posix_acl_default", acl, 0); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS) {
			t.Skipf("filesystem does not support POSIX ACLs: %v", err)
		}
		t.Fatal(err)
	}
}

func restoreTestAccessACL(t *testing.T, path string) string {
	t.Helper()
	buf := make([]byte, 4096)
	n, err := unix.Getxattr(path, "system.posix_acl_access", buf)
	if errors.Is(err, unix.ENODATA) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(buf[:n])
}

func TestRestoreRegularFileInheritsDestinationACL(t *testing.T) {
	for _, childACL := range []bool{false, true} {
		t.Run(fmt.Sprintf("child-acl=%v", childACL), func(t *testing.T) {
			root := t.TempDir()
			dst := filepath.Join(root, "dst")
			child := filepath.Join(dst, "child")
			// Create child before adding root's default ACL: it must not inherit
			// root's named-user grant unless explicitly configured below.
			if err := os.MkdirAll(child, 0700); err != nil {
				t.Fatal(err)
			}
			restoreTestDefaultACL(t, dst, 12345)
			if childACL {
				restoreTestDefaultACL(t, child, 12346)
			}
			// Model normal fresh-inode creation and final chmod in this parent.
			// Compare the entire real access ACL, including the effective mask.
			probe := filepath.Join(child, "probe")
			if err := os.WriteFile(probe, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(probe, 0640); err != nil {
				t.Fatal(err)
			}
			wantACL := restoreTestAccessACL(t, probe)
			if childACL && wantACL == "" {
				t.Fatal("probe failed to inherit destination default ACL")
			}
			archive := filepath.Join(root, "archive")
			restoreTestArchive(t, archive, false,
				&tar.Header{Name: "child/file", Typeflag: tar.TypeReg, Mode: 0640, Size: 8},
				&tar.Header{Name: "alias", Typeflag: tar.TypeLink, Linkname: "child/file"})
			if err := unpackArchive(archive, dst, false, TarLimits{}); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"child/file", "alias"} {
				path := filepath.Join(dst, name)
				restoreTestRead(t, path, "restored")
				if got := restoreTestAccessACL(t, path); got != wantACL {
					t.Errorf("%s ACL = %x, want destination-parent ACL %x", name, got, wantACL)
				}
				info, err := os.Stat(path)
				if err != nil || info.Mode().Perm() != 0640 {
					t.Fatalf("%s metadata = %v, %v; want mode 0640", name, info, err)
				}
			}
			restoreTestNoTemps(t, dst)
		})
	}
}
