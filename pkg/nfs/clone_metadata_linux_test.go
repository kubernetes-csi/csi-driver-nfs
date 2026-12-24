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
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// The owning group has no access despite the group-read bit reported by stat
// (which represents the mask). Dropping this ACL would grant that group read.
func cloneTestACL() []byte {
	acl := make([]byte, 4+5*8)
	binary.LittleEndian.PutUint32(acl, 2)
	for i, entry := range []struct {
		tag, perm uint16
		id        uint32
	}{{1, 7, ^uint32(0)}, {2, 4, uint32(os.Getuid() + 1)}, {4, 0, ^uint32(0)}, {16, 4, ^uint32(0)}, {32, 0, ^uint32(0)}} {
		b := acl[4+i*8:]
		binary.LittleEndian.PutUint16(b, entry.tag)
		binary.LittleEndian.PutUint16(b[2:], entry.perm)
		binary.LittleEndian.PutUint32(b[4:], entry.id)
	}
	return acl
}

func cloneTestSetACL(t *testing.T, path, name string, acl []byte) {
	t.Helper()
	if err := unix.Setxattr(path, name, acl, 0); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) {
			t.Skip("test filesystem does not support POSIX ACLs")
		}
		t.Fatal(err)
	}
}

func cloneTestGetACL(t *testing.T, path, name string) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	acl, err := readCloneACL(int(f.Fd()), name)
	if err != nil {
		t.Fatal(err)
	}
	return acl
}

func TestClonePreservesACLRestrictions(t *testing.T) {
	for _, override := range []uint32{0, 0700} {
		t.Run(map[uint32]string{0: "preserve", 0700: "root-mode-override"}[override], func(t *testing.T) {
			mount := t.TempDir()
			src, dst := filepath.Join(mount, "src"), filepath.Join(mount, "dst")
			cloneTestWrite(t, filepath.Join(src, "nested", "file"), "payload")
			acl := cloneTestACL()
			for _, path := range []string{src, filepath.Join(src, "nested"), filepath.Join(src, "nested", "file")} {
				cloneTestSetACL(t, path, cloneAccessACL, acl)
			}
			for _, path := range []string{src, filepath.Join(src, "nested")} {
				cloneTestSetACL(t, path, cloneDefaultACL, acl)
			}
			options := cloneTestOptions()
			options.mode = override
			if err := cloneVolume(context.Background(), mount, "src", mount, "dst", options); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{dst, filepath.Join(dst, "nested"), filepath.Join(dst, "nested", "file")} {
				want := append([]byte(nil), acl...)
				if path == dst && override != 0 {
					// chmod changes the mask, not the owning group's ACL entry.
					binary.LittleEndian.PutUint16(want[4+3*8+2:], 0)
				}
				if got := cloneTestGetACL(t, path, cloneAccessACL); !bytes.Equal(got, want) {
					t.Fatalf("access ACL %s: got %x, want %x", path, got, want)
				}
			}
			for _, path := range []string{dst, filepath.Join(dst, "nested")} {
				if got := cloneTestGetACL(t, path, cloneDefaultACL); !bytes.Equal(got, acl) {
					t.Fatalf("default ACL %s: got %x, want %x", path, got, acl)
				}
			}
		})
	}
}

func TestCloneRemovesDestinationACLsAbsentFromSource(t *testing.T) {
	mount := t.TempDir()
	cloneTestWrite(t, filepath.Join(mount, "src", "file"), "payload")
	cloneTestWrite(t, filepath.Join(mount, "dst", "retained"), "retained")
	for _, name := range []string{cloneAccessACL, cloneDefaultACL} {
		cloneTestSetACL(t, filepath.Join(mount, "dst"), name, cloneTestACL())
	}
	if err := cloneVolume(context.Background(), mount, "src", mount, "dst", cloneTestOptions()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{cloneAccessACL, cloneDefaultACL} {
		if got := cloneTestGetACL(t, filepath.Join(mount, "dst"), name); got != nil {
			t.Fatalf("retained destination ACL %s: %x", name, got)
		}
	}
	if got := cloneTestGetACL(t, filepath.Join(mount, "dst", "file"), cloneAccessACL); got != nil {
		t.Fatalf("retained inherited file ACL: %x", got)
	}
}

func TestCloneRootPrivateUntilSuccess(t *testing.T) {
	for _, existing := range []bool{false, true} {
		for _, subdir := range []string{"parent/root", "parent/./root/./"} {
			t.Run(subdir+map[bool]string{true: "existing", false: "new"}[existing], func(t *testing.T) {
				mount := t.TempDir()
				cloneTestWrite(t, filepath.Join(mount, "src", "file"), "payload")
				if err := unix.Mkfifo(filepath.Join(mount, "src", "fifo"), 0600); err != nil {
					t.Fatal(err)
				}
				if existing {
					cloneTestWrite(t, filepath.Join(mount, subdir, "retained"), "retained")
				}
				if err := cloneVolume(context.Background(), mount, "src", mount, subdir, cloneTestOptions()); err == nil {
					t.Fatal("expected unsupported-file failure")
				}
				info, err := os.Stat(filepath.Join(mount, subdir))
				if err != nil || info.Mode().Perm() != 0700 {
					t.Fatalf("failed clone root not private: %v, %v", info, err)
				}
				info, err = os.Stat(filepath.Join(mount, "parent"))
				if err != nil || info.Mode().Perm()&0111 != 0111 {
					t.Fatalf("generated parent not traversable: %v, %v", info, err)
				}
			})
		}
	}
}

func TestCloneNewRootPrivateFromCreation(t *testing.T) {
	mount := t.TempDir()
	for _, subdir := range []string{"parent/root/./", "other/./root"} {
		root, err := openCloneRoot(mount, subdir, true)
		if err != nil {
			t.Fatal(err)
		}
		info, err := root.Stat()
		root.Close()
		if err != nil || info.Mode().Perm() != 0700 {
			t.Fatalf("new root not private: %v, %v", info, err)
		}
	}
}

func TestCloneDotRootDoesNotRestrictAncestor(t *testing.T) {
	srcMount, dstMount := t.TempDir(), t.TempDir()
	cloneTestWrite(t, filepath.Join(srcMount, "src", "file"), "payload")
	if err := os.Chmod(dstMount, 0755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(srcMount, "src", "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Dir(dstMount)
	before, err := os.Stat(parent)
	if err != nil {
		t.Fatal(err)
	}
	if err := cloneVolume(context.Background(), srcMount, "src", dstMount, "././", cloneTestOptions()); err == nil {
		t.Fatal("expected failure")
	}
	after, err := os.Stat(parent)
	if err != nil || before.Mode() != after.Mode() {
		t.Fatalf("ancestor mode changed: %v, %v", after, err)
	}
	info, err := os.Stat(dstMount)
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("dot root not restricted: %v, %v", info, err)
	}
}

func TestCloneACLWriteFailsClosed(t *testing.T) {
	// procfs does not support POSIX ACLs. Unlike /dev/null (which may live
	// on ACL-capable tmpfs), this must reject a valid ACL even as root.
	// A source ACL must not become mode-only destination permissions.
	dst, err := os.Open("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	for _, name := range []string{cloneAccessACL, cloneDefaultACL} {
		t.Run(name, func(t *testing.T) {
			acl := cloneTestACL()
			// Verify the fixture exercises unsupported ACL writes, rather
			// than merely failing due to permissions or malformed input.
			if err := unix.Fsetxattr(int(dst.Fd()), name, acl, 0); !errors.Is(err, unix.EOPNOTSUPP) {
				t.Fatalf("fixture must reject ACL with EOPNOTSUPP, got %v", err)
			}
			if err := writeCloneACL(int(dst.Fd()), name, acl); !errors.Is(err, unix.EOPNOTSUPP) {
				t.Fatalf("must propagate unsupported ACL write, got %v", err)
			}
			if err := writeCloneACL(int(dst.Fd()), name, nil); err != nil {
				t.Fatalf("absent source ACL must not require destination ACL support: %v", err)
			}
		})
	}
	if _, err := readCloneACL(-1, cloneAccessACL); !errors.Is(err, unix.EBADF) {
		t.Fatalf("must propagate ACL read error, got %v", err)
	}
}

// Observe the root when the copy loop first checks cancellation: root setup is
// already complete, but no entry can have been copied yet.
type cloneObserveRootContext struct {
	context.Context
	observe func()
}

func (ctx cloneObserveRootContext) Err() error {
	ctx.observe()
	return context.Canceled
}

func TestCloneExistingRootRestrictedBeforeCopy(t *testing.T) {
	mount := t.TempDir()
	cloneTestWrite(t, filepath.Join(mount, "src", "file"), "payload")
	cloneTestWrite(t, filepath.Join(mount, "dst", "retained"), "retained")
	dstPath := filepath.Join(mount, "dst")
	cloneTestSetACL(t, dstPath, cloneAccessACL, cloneTestACL())
	src, err := openCloneRoot(mount, "src", false)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := openCloneRoot(mount, "dst", false)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	observed := false
	ctx := cloneObserveRootContext{Context: context.Background(), observe: func() {
		observed = true
		info, err := dst.Stat()
		if err != nil || info.Mode().Perm() != 0700 {
			t.Fatalf("root not restricted before copying: %v, %v", info, err)
		}
		acl := cloneTestGetACL(t, dstPath, cloneAccessACL)
		if binary.LittleEndian.Uint16(acl[4+3*8+2:]) != 0 {
			t.Fatal("named ACL entries not masked before copying")
		}
	}}
	if err := cloneDirectory(ctx, src, dst, cloneTestOptions()); !errors.Is(err, context.Canceled) || !observed {
		t.Fatalf("did not inspect copy boundary: observed=%v, err=%v", observed, err)
	}
	if _, err := os.Stat(filepath.Join(dstPath, "file")); !os.IsNotExist(err) {
		t.Fatalf("published contents before cancellation: %v", err)
	}
}

// Inspect immediately after Fsetxattr, before any final chmod can hide an
// over-permissive ACL. Source named entries must remain intact but masked.
func TestCloneACLModeNeverBroadensRootOverride(t *testing.T) {
	for _, mode := range []uint32{0700, 0750, 0770} {
		path := filepath.Join(t.TempDir(), "root")
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		acl := cloneTestACL()
		original := append([]byte(nil), acl...)
		if err := cloneACLMode(acl, mode); err != nil {
			t.Fatal(err)
		}
		cloneTestSetACL(t, path, cloneAccessACL, acl)
		info, err := os.Stat(path)
		if err != nil || uint32(info.Mode().Perm()) != mode {
			t.Fatalf("interim ACL permissions: %v, %v; want %o", info, err, mode)
		}
		// Named user and owning group permissions are not replaced by mode bits.
		for _, index := range []int{1, 2} {
			off := 4 + index*8
			if !bytes.Equal(acl[off:off+8], original[off:off+8]) {
				t.Fatal("ACL entry restriction changed")
			}
		}
	}
	if err := cloneACLMode([]byte{1}, 0700); err == nil {
		t.Fatal("accepted malformed ACL")
	}
	if err := cloneACLMode(nil, 0700); err != nil {
		t.Fatal(err)
	}
}
