//go:build !windows

/*
Copyright 2024 The Kubernetes Authors.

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
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestTarUnpackRejectsSymlinkArchive(t *testing.T) {
	requireSnapshotRestore(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "real.tar")
	if err := os.WriteFile(target, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "snap.tar")
	if err := os.Symlink(target, archive); err != nil {
		t.Fatal(err)
	}
	err := TarUnpack(archive, t.TempDir(), false, TarLimits{MaxArchiveSize: 1 << 20})
	if err == nil {
		t.Fatal("expected error opening symlinked archive under O_NOFOLLOW, got nil")
	}
}

func TestTarUnpackRejectsFIFOArchive(t *testing.T) {
	requireSnapshotRestore(t)
	dir := t.TempDir()
	archive := filepath.Join(dir, "snap.tar")
	if err := syscall.Mkfifo(archive, 0o644); err != nil {
		t.Skipf("cannot create FIFO in test tmpdir: %v", err)
	}
	err := TarUnpack(archive, t.TempDir(), false, TarLimits{MaxArchiveSize: 1 << 20})
	if err == nil {
		t.Fatal("expected error unpacking FIFO archive, got nil")
	}
	// The error should not be io.EOF (which would indicate we hung reading
	// an empty pipe until close). Both O_NONBLOCK-open failure and the
	// non-regular-file mode gate produce non-nil errors quickly.
	if errors.Is(err, io.EOF) {
		t.Fatalf("expected non-EOF error rejecting FIFO, got: %v", err)
	}
	// When the descriptor-mode gate fires (rather than an O_NONBLOCK-open
	// failure at a lower layer), the returned error must be the distinct
	// invalid-type sentinel, not the size-limit sentinel — they mean
	// different things and callers may react differently.
	if errors.Is(err, ErrArchiveTooLarge) {
		t.Fatalf("FIFO rejection should not surface as ErrArchiveTooLarge, got: %v", err)
	}
}

// TestTarUnpackRejectsFIFOArchiveWithoutMaxArchiveSize covers the case where
// only MaxFileSize / MaxFiles are configured (MaxArchiveSize left at zero).
// The previous checkArchiveFile fast-returned in that shape and never stat'd
// the descriptor, so a FIFO opened with O_NONBLOCK could be observed as EOF
// and accepted as an "empty archive". The regular-file gate now fires
// regardless of MaxArchiveSize.
func TestTarUnpackRejectsFIFOArchiveWithoutMaxArchiveSize(t *testing.T) {
	requireSnapshotRestore(t)
	dir := t.TempDir()
	archive := filepath.Join(dir, "snap.tar")
	if err := syscall.Mkfifo(archive, 0o644); err != nil {
		t.Skipf("cannot create FIFO in test tmpdir: %v", err)
	}
	err := TarUnpack(archive, t.TempDir(), false, TarLimits{MaxFileSize: 1 << 20, MaxFiles: 100})
	if err == nil {
		t.Fatal("expected error unpacking FIFO archive (no MaxArchiveSize), got nil")
	}
	if errors.Is(err, io.EOF) {
		t.Fatalf("expected non-EOF error rejecting FIFO with no MaxArchiveSize, got: %v", err)
	}
	if errors.Is(err, ErrArchiveTooLarge) {
		t.Fatalf("FIFO rejection should not surface as ErrArchiveTooLarge, got: %v", err)
	}
}

// TestTarPackRejectsFIFOSource proves that CreateSnapshot fails loudly at
// pack time when the source volume contains a mode the extractor cannot
// safely materialize (FIFO / device / socket). Without this gate
// tar.FileInfoHeader would happily serialize a FIFO header, ship a
// snapshot that TarUnpack later refuses, and only surface the problem at
// restore time.
func TestTarPackRejectsFIFOSource(t *testing.T) {
	requireSnapshotPacking(t)
	src := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(src, "weird"), 0o644); err != nil {
		t.Skipf("cannot create FIFO in test tmpdir: %v", err)
	}
	archive := filepath.Join(t.TempDir(), "snap.tar")
	err := TarPack(src, archive, false, TarLimits{})
	if err == nil {
		t.Fatal("expected TarPack to reject FIFO source entry, got nil")
	}
}

func TestTarUnpackPreservesOwnership(t *testing.T) {
	requireSnapshotRestore(t)
	if os.Geteuid() != 0 {
		t.Skip("changing file ownership requires root")
	}
	owners := map[string][2]int{
		".":        {1001, 2001},
		"dir":      {1002, 2002},
		"dir/file": {1003, 2003},
		"rootfile": {0, 0},
		"link":     {1004, 2004},
		"dangling": {1005, 2005},
	}

	src := t.TempDir()
	if err := os.Mkdir(filepath.Join(src, "dir"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"dir/file", "rootfile"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Chowning through this link would change the owner of rootfile.
	if err := os.Symlink("rootfile", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(src, "dangling")); err != nil {
		t.Fatal(err)
	}
	for name, owner := range owners {
		if err := os.Lchown(filepath.Join(src, name), owner[0], owner[1]); err != nil {
			t.Fatal(err)
		}
	}

	for _, compression := range []bool{true, false} {
		archive := filepath.Join(t.TempDir(), "snap")
		if err := TarPack(src, archive, compression, TarLimits{}); err != nil {
			t.Fatal(err)
		}
		dst := t.TempDir()
		if err := TarUnpack(archive, dst, compression, TarLimits{}); err != nil {
			t.Fatal(err)
		}
		for name, want := range owners {
			uid, gid, err := fileOwner(filepath.Join(dst, name))
			if err != nil {
				t.Fatal(err)
			}
			if uid != want[0] || gid != want[1] {
				t.Errorf("compression=%v: %s is owned by %d:%d, want %d:%d", compression, name, uid, gid, want[0], want[1])
			}
		}
	}
}

// The restored owner must not get access to a directory while entries are still
// being written to it.
func TestTarUnpackRestoresDirectoryOwnerLast(t *testing.T) {
	requireSnapshotRestore(t)
	if os.Geteuid() != 0 {
		t.Skip("changing file ownership requires root")
	}
	archive := filepath.Join(t.TempDir(), "snap.tar")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	for _, h := range []*tar.Header{
		{Name: "dir", Typeflag: tar.TypeDir, Mode: 0755, Uid: 1001, Gid: 2001},
		// Unsupported, so the restore stops after the directory was created.
		{Name: "dir/fifo", Typeflag: tar.TypeFifo, Mode: 0644, Uid: 1001, Gid: 2001},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}

	dst := t.TempDir()
	if err := TarUnpack(archive, dst, false, TarLimits{}); err == nil {
		t.Fatal("expected an error for the FIFO entry")
	}
	uid, gid, err := fileOwner(filepath.Join(dst, "dir"))
	if err != nil {
		t.Fatal(err)
	}
	if uid != 0 || gid != 0 {
		t.Fatalf("directory is owned by %d:%d before the restore finished", uid, gid)
	}
}

// A restore must still succeed when the driver may not change ownership, for
// example on an export with root_squash.
func TestTarUnpackWithoutChownPermission(t *testing.T) {
	requireSnapshotRestore(t)
	if os.Geteuid() == 0 {
		t.Skip("root may change file ownership")
	}
	archive := filepath.Join(t.TempDir(), "snap.tar")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	other := os.Getuid() + 1
	tw := tar.NewWriter(f)
	for _, h := range []*tar.Header{
		{Name: "dir", Typeflag: tar.TypeDir, Mode: 0755, Uid: other, Gid: other},
		{Name: "dir/file", Typeflag: tar.TypeReg, Mode: 0644, Uid: other, Gid: other, Size: 4},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "dir/file", Mode: 0777, Uid: other, Gid: other},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte("data")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := errors.Join(tw.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}

	dst := t.TempDir()
	if err := TarUnpack(archive, dst, false, TarLimits{}); err != nil {
		t.Fatalf("restore without permission to chown: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "link")); err != nil || string(got) != "data" {
		t.Fatalf("restored content = %q, %v", got, err)
	}
}
