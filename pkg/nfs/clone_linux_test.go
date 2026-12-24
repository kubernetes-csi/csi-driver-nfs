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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/sys/unix"
)

func cloneTestWrite(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0640); err != nil {
		t.Fatal(err)
	}
}

func cloneTestRead(t *testing.T, path, want string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil || string(b) != want {
		t.Fatalf("read %s: %q, %v; want %q", path, b, err, want)
	}
}

func cloneTestOptions() cloneOptions { return cloneOptions{uid: unsetOwner, gid: unsetOwner} }

func TestCloneMergeAndMetadata(t *testing.T) {
	mount := t.TempDir()
	src, dst := filepath.Join(mount, "src"), filepath.Join(mount, "dst")
	cloneTestWrite(t, filepath.Join(src, "nested", "file"), "payload")
	if err := os.Mkdir(filepath.Join(src, "empty"), 0751); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../nested/file", filepath.Join(src, "empty", "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/not/a/real/target", filepath.Join(src, "absolute")); err != nil {
		t.Fatal(err)
	}
	cloneTestWrite(t, filepath.Join(dst, "retained"), "do not remove")
	cloneTestWrite(t, filepath.Join(dst, "nested", "file"), "old")
	stamp := time.Unix(1700000000, 123456789)
	if err := os.Chtimes(filepath.Join(src, "nested", "file"), stamp, stamp); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := cloneVolume(context.Background(), mount, "src", mount, "dst", cloneOptions{mode: 0750, uid: os.Getuid(), gid: os.Getgid()}); err != nil {
			t.Fatal(err)
		}
		cloneTestRead(t, filepath.Join(dst, "nested", "file"), "payload")
		cloneTestRead(t, filepath.Join(dst, "retained"), "do not remove")
		for name, want := range map[string]string{"empty/link": "../nested/file", "absolute": "/not/a/real/target"} {
			got, err := os.Readlink(filepath.Join(dst, name))
			if err != nil || got != want {
				t.Fatalf("link: %q %v", got, err)
			}
		}
		info, err := os.Stat(filepath.Join(dst, "nested", "file"))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0640 || !info.ModTime().Equal(stamp) {
			t.Fatalf("metadata: %v %v", info.Mode(), info.ModTime())
		}
		info, err = os.Stat(dst)
		if err != nil || info.Mode().Perm() != 0750 {
			t.Fatalf("root mode: %v %v", info, err)
		}
	}
}

func TestCloneRejectsSymlinkComponents(t *testing.T) {
	for _, side := range []string{"source", "destination"} {
		for _, component := range []string{"root", "parent"} {
			t.Run(side+"/"+component, func(t *testing.T) {
				mount, outside := t.TempDir(), t.TempDir()
				cloneTestWrite(t, filepath.Join(outside, "file"), "outside")
				cloneTestWrite(t, filepath.Join(mount, "src", "file"), "inside")
				if err := os.Symlink(outside, filepath.Join(mount, "link")); err != nil {
					t.Fatal(err)
				}
				sub := "link"
				if component == "parent" {
					sub = "link/child"
				}
				s, d := "src", "dst"
				if side == "source" {
					s = sub
				} else {
					d = sub
				}
				if err := cloneVolume(context.Background(), mount, s, mount, d, cloneTestOptions()); err == nil {
					t.Fatal("accepted symlink directory")
				}
				cloneTestRead(t, filepath.Join(outside, "file"), "outside")
				if _, err := os.Stat(filepath.Join(outside, "child")); !os.IsNotExist(err) {
					t.Fatalf("created outside child: %v", err)
				}
			})
		}
	}
}

func TestCloneReplacesDestinationLinks(t *testing.T) {
	for _, hard := range []bool{false, true} {
		t.Run(map[bool]string{false: "symlink", true: "hardlink"}[hard], func(t *testing.T) {
			mount, outside := t.TempDir(), filepath.Join(t.TempDir(), "sentinel")
			cloneTestWrite(t, outside, "unchanged")
			cloneTestWrite(t, filepath.Join(mount, "src", "file"), "new")
			if err := os.Mkdir(filepath.Join(mount, "dst"), 0755); err != nil {
				t.Fatal(err)
			}
			link := os.Symlink
			if hard {
				link = os.Link
			}
			if err := link(outside, filepath.Join(mount, "dst", "file")); err != nil {
				t.Fatal(err)
			}
			if err := cloneVolume(context.Background(), mount, "src", mount, "dst", cloneTestOptions()); err != nil {
				t.Fatal(err)
			}
			cloneTestRead(t, outside, "unchanged")
			cloneTestRead(t, filepath.Join(mount, "dst", "file"), "new")
		})
	}
}

func TestCloneRejectsDestinationDirectorySymlink(t *testing.T) {
	mount, outside := t.TempDir(), t.TempDir()
	cloneTestWrite(t, filepath.Join(outside, "sentinel"), "untouched")
	cloneTestWrite(t, filepath.Join(mount, "src", "nested", "file"), "inside")
	if err := os.Mkdir(filepath.Join(mount, "dst"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(mount, "dst", "nested")); err != nil {
		t.Fatal(err)
	}
	if err := cloneVolume(context.Background(), mount, "src", mount, "dst", cloneTestOptions()); err == nil {
		t.Fatal("accepted destination directory symlink")
	}
	cloneTestRead(t, filepath.Join(outside, "sentinel"), "untouched")
	if _, err := os.Stat(filepath.Join(outside, "file")); !os.IsNotExist(err) {
		t.Fatalf("wrote outside: %v", err)
	}
}

func TestClonePinnedRootsSurviveSwaps(t *testing.T) {
	for _, side := range []string{"src", "dst"} {
		for _, component := range []string{"root", "parent"} {
			t.Run(side+"/"+component, func(t *testing.T) {
				mount, outside := t.TempDir(), t.TempDir()
				cloneTestWrite(t, filepath.Join(mount, "src", "child", "file"), "inside")
				cloneTestWrite(t, filepath.Join(outside, "child", "file"), "outside")
				cloneTestWrite(t, filepath.Join(outside, "file"), "outside")
				src, err := openCloneRoot(mount, "src/child", false)
				if err != nil {
					t.Fatal(err)
				}
				defer src.Close()
				dst, err := openCloneRoot(mount, "dst/child", true)
				if err != nil {
					t.Fatal(err)
				}
				defer dst.Close()
				path := filepath.Join(mount, side)
				if component == "root" {
					path = filepath.Join(path, "child")
				}
				if err := os.Rename(path, path+"-old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, path); err != nil {
					t.Fatal(err)
				}
				if err := cloneDirectory(context.Background(), src, dst, cloneTestOptions()); err != nil {
					t.Fatal(err)
				}
				cloneTestRead(t, filepath.Join(outside, "file"), "outside")
				cloneTestRead(t, filepath.Join(outside, "child", "file"), "outside")
				result := filepath.Join(mount, "dst", "child", "file")
				if side == "dst" {
					if component == "root" {
						result = filepath.Join(mount, "dst", "child-old", "file")
					} else {
						result = filepath.Join(mount, "dst-old", "child", "file")
					}
				}
				cloneTestRead(t, result, "inside")
			})
		}
	}
}

func TestCloneFIFOAndCancellation(t *testing.T) {
	mount := t.TempDir()
	if err := os.Mkdir(filepath.Join(mount, "src"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(mount, "src", "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	cloneTestWrite(t, filepath.Join(mount, "dst", "retained"), "keep")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- cloneVolume(ctx, mount, "src", mount, "dst", cloneTestOptions()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("accepted FIFO")
		}
	case <-ctx.Done():
		t.Fatal("FIFO blocked clone")
	}
	cloneTestRead(t, filepath.Join(mount, "dst", "retained"), "keep")
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	if err := cloneVolume(ctx, mount, "src", mount, "unused", cloneTestOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mount, "unused")); !os.IsNotExist(err) {
		t.Fatalf("created cancelled destination: %v", err)
	}
}

func TestCloneEmptyAndInvalidRoots(t *testing.T) {
	mount := t.TempDir()
	if err := os.Mkdir(filepath.Join(mount, "empty"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := cloneVolume(context.Background(), mount, "empty", mount, "new/empty", cloneTestOptions()); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"", "../escape", "a/../empty", "/empty"} {
		if f, err := openCloneRoot(mount, sub, true); err == nil {
			f.Close()
			t.Errorf("accepted %q", sub)
		}
	}
}

func TestCloneRegularSubstitution(t *testing.T) {
	for _, kind := range []string{"fifo", "symlink", "regular"} {
		t.Run(kind, func(t *testing.T) {
			mount := t.TempDir()
			cloneTestWrite(t, filepath.Join(mount, "source"), "original")
			dir, err := os.Open(mount)
			if err != nil {
				t.Fatal(err)
			}
			defer dir.Close()
			var expected unix.Stat_t
			if err := unix.Fstatat(int(dir.Fd()), "source", &expected, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(mount, "source"), filepath.Join(mount, "old")); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "fifo":
				err = unix.Mkfifo(filepath.Join(mount, "source"), 0600)
			case "symlink":
				outside := filepath.Join(t.TempDir(), "sentinel")
				cloneTestWrite(t, outside, "outside")
				err = os.Symlink(outside, filepath.Join(mount, "source"))
			case "regular":
				err = os.WriteFile(filepath.Join(mount, "source"), []byte("replacement"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				f, _, err := openCloneRegular(int(dir.Fd()), "source", &expected)
				if f != nil {
					f.Close()
				}
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("accepted substituted source")
				}
			case <-time.After(time.Second):
				t.Fatal("substitution blocked open")
			}
		})
	}
}

// Cancel immediately after the first copy chunk, without relying on timing.
type cloneCancelContext struct {
	context.Context
	checks int
}

func (c *cloneCancelContext) Err() error {
	c.checks++
	if c.checks > 1 {
		return context.Canceled
	}
	return nil
}

func TestCloneCancellationKeepsExistingFile(t *testing.T) {
	mount := t.TempDir()
	cloneTestWrite(t, filepath.Join(mount, "src", "file"), string(make([]byte, 256*1024)))
	cloneTestWrite(t, filepath.Join(mount, "dst", "file"), "retained")
	src, err := os.Open(filepath.Join(mount, "src", "file"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.Open(filepath.Join(mount, "dst"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(src.Fd()), &st); err != nil {
		t.Fatal(err)
	}
	ctx := &cloneCancelContext{Context: context.Background()}
	if err := cloneRegular(ctx, src, dst, "file", &st); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	cloneTestRead(t, filepath.Join(mount, "dst", "file"), "retained")
	entries, err := os.ReadDir(filepath.Join(mount, "dst"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary entries: %v %v", entries, err)
	}
}

func TestCreateVolumeCloneConfinedMetadata(t *testing.T) {
	for _, symlinkRoot := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal", true: "symlink-root"}[symlinkRoot], func(t *testing.T) {
			mount := t.TempDir()
			cs := initTestControllerWithOptions(&DriverOptions{WorkingMountDir: mount, MountPermissions: 0777})
			cloneTestWrite(t, filepath.Join(mount, "source-mount", "source", "file"), "inside")
			outside := t.TempDir()
			cloneTestWrite(t, filepath.Join(outside, "sentinel"), "outside")
			if err := os.Chmod(outside, 0700); err != nil {
				t.Fatal(err)
			}
			if symlinkRoot {
				if err := os.Mkdir(filepath.Join(mount, "clone-name"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(mount, "clone-name", "destination")); err != nil {
					t.Fatal(err)
				}
			}
			req := &csi.CreateVolumeRequest{
				Name:                "clone-name",
				VolumeCapabilities:  []*csi.VolumeCapability{{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}, AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}}},
				Parameters:          map[string]string{paramServer: "server", paramShare: "share", paramSubDir: "destination", mountPermissionsField: "0750", paramUID: strconv.Itoa(os.Getuid()), paramGID: strconv.Itoa(os.Getgid())},
				VolumeContentSource: &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Volume{Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: "server#share#source#source-mount"}}},
			}
			_, err := cs.CreateVolume(context.Background(), req)
			if symlinkRoot {
				if err == nil {
					t.Fatal("accepted destination symlink root")
				}
				info, statErr := os.Stat(outside)
				if statErr != nil || info.Mode().Perm() != 0700 {
					t.Fatalf("outside permissions changed: %v %v", info, statErr)
				}
				cloneTestRead(t, filepath.Join(outside, "sentinel"), "outside")
				if _, err := os.Stat(filepath.Join(outside, "file")); !os.IsNotExist(err) {
					t.Fatalf("outside file created: %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				root := filepath.Join(mount, "clone-name", "destination")
				cloneTestRead(t, filepath.Join(root, "file"), "inside")
				var st unix.Stat_t
				if err := unix.Stat(root, &st); err != nil {
					t.Fatal(err)
				}
				if st.Mode&07777 != 0750 || int(st.Uid) != os.Getuid() || int(st.Gid) != os.Getgid() {
					t.Fatalf("root metadata: %+v", st)
				}
			}
		})
	}
}

// A deterministic work budget bounds even a regressed recursive clone. Do not
// accept cancellation as overlap detection: the clone must reject it itself.
type cloneOverlapContext struct {
	context.Context
	checks int
}

func (c *cloneOverlapContext) Err() error {
	c.checks++
	if c.checks > 100 {
		return context.Canceled
	}
	return nil
}

func cloneTestOverlap(t *testing.T, srcMount, srcSubdir, dstMount, dstSubdir string) {
	t.Helper()
	ctx := &cloneOverlapContext{Context: context.Background()}
	err := cloneVolume(ctx, srcMount, srcSubdir, dstMount, dstSubdir, cloneTestOptions())
	if err == nil || !strings.Contains(err.Error(), "clone source and destination overlap") {
		t.Fatalf("expected overlap rejection before recursion budget, got %v (checks=%d)", err, ctx.checks)
	}
}

func TestCloneRejectsOverlappingRoots(t *testing.T) {
	for _, tc := range []struct {
		name, destination string
		existing          bool
	}{
		{"fresh", "src/dst", false},
		{"existing", "src/dst", true},
		{"deep-fresh", "src/a/b/c/dst", false},
		{"deep-existing", "src/a/b/c/dst", true},
		{"identical", "src", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mount := t.TempDir()
			cloneTestWrite(t, filepath.Join(mount, "src", "file"), "source")
			dst := filepath.Join(mount, tc.destination)
			if tc.existing {
				cloneTestWrite(t, filepath.Join(dst, "file"), "retained")
				cloneTestWrite(t, filepath.Join(dst, "unrelated"), "keep")
			}
			cloneTestOverlap(t, mount, "src", mount, tc.destination)
			if tc.existing {
				cloneTestRead(t, filepath.Join(dst, "file"), "retained")
				cloneTestRead(t, filepath.Join(dst, "unrelated"), "keep")
				entries, err := os.ReadDir(dst)
				if err != nil || len(entries) != 2 {
					t.Fatalf("destination changed: %v, %v", entries, err)
				}
			} else {
				entries, err := os.ReadDir(filepath.Join(mount, "src"))
				if err != nil || len(entries) != 1 {
					t.Fatalf("created nested destination: %v, %v", entries, err)
				}
			}
		})
	}
}

func TestCloneOverlapPathAliases(t *testing.T) {
	mount := t.TempDir()
	cloneTestWrite(t, filepath.Join(mount, "src", "file"), "source")
	// /proc/self/fd/<fd>/. names the same pinned directory without a lexical
	// relationship to mount. The final component is not a symlink.
	root, err := os.Open(mount)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	alias := "/proc/self/fd/" + strconv.Itoa(int(root.Fd())) + "/."
	cloneTestOverlap(t, mount, "src", alias, "src/a/dst")
	cloneTestOverlap(t, mount, "src", alias, "src")
	if err := cloneVolume(context.Background(), mount, "src", alias, "sibling", cloneTestOptions()); err != nil {
		t.Fatalf("rejected nonoverlapping alias siblings: %v", err)
	}
	cloneTestRead(t, filepath.Join(mount, "sibling", "file"), "source")
}

func TestCloneOverlapDestinationTraversalGuard(t *testing.T) {
	for _, sub := range []string{"src/dst", "src/a/b/dst"} {
		t.Run(sub, func(t *testing.T) {
			mount := t.TempDir()
			dstPath := filepath.Join(mount, sub)
			cloneTestWrite(t, filepath.Join(dstPath, "retained"), "keep")
			// Start the destination walk at its root, below the source. This
			// also models a separately mounted source descendant: opening the
			// destination cannot encounter the source-root identity.
			root, err := os.Open(dstPath)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			alias := "/proc/self/fd/" + strconv.Itoa(int(root.Fd())) + "/."
			cloneTestOverlap(t, mount, "src", alias, ".")
			cloneTestRead(t, filepath.Join(dstPath, "retained"), "keep")
			if _, err := os.Stat(filepath.Join(dstPath, strings.TrimPrefix(sub, "src/"))); !os.IsNotExist(err) {
				t.Fatalf("created a recursive copy of destination: %v", err)
			}
		})
	}
}

func TestCloneOverlapBindMounts(t *testing.T) {
	for _, tc := range []struct {
		name, bindSubdir, destination string
		wantOverlap                   bool
	}{
		{"same-export-nested-fresh", ".", "src/new/dst", true},
		{"same-export-nested-existing", ".", "src/a/dst", true},
		{"same-export-identical", ".", "src", true},
		{"source-root", "src", "new/dst", true},
		{"descendant-root", "src/a/dst", ".", true},
		{"descendant-parent", "src/a", "dst", true},
		{"same-export-siblings", ".", "sibling", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mount, alias := t.TempDir(), t.TempDir()
			cloneTestWrite(t, filepath.Join(mount, "src", "a", "dst", "retained"), "keep")
			if err := unix.Mount(filepath.Join(mount, tc.bindSubdir), alias, "", unix.MS_BIND, ""); err != nil {
				if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) || errors.Is(err, unix.ENOSYS) {
					t.Skipf("bind-mount regression requires mount permission/CAP_SYS_ADMIN: %v", err)
				}
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := unix.Unmount(alias, 0); err != nil {
					t.Errorf("unmount bind regression: %v", err)
				}
			})
			if tc.wantOverlap {
				cloneTestOverlap(t, mount, "src", alias, tc.destination)
			} else if err := cloneVolume(context.Background(), mount, "src", alias, tc.destination, cloneTestOptions()); err != nil {
				t.Fatalf("rejected sibling through separate mount: %v", err)
			}
			cloneTestRead(t, filepath.Join(mount, "src", "a", "dst", "retained"), "keep")
		})
	}
}
