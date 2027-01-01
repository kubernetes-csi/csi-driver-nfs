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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func snapshotWrite(t *testing.T, name, data string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func snapshotRoot(t *testing.T, name string) *os.File {
	t.Helper()
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func snapshotProc(t *testing.T) int {
	t.Helper()
	fd, err := openCloneProc("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	return fd
}

func TestSnapshotPinnedEntries(t *testing.T) {
	for _, kind := range []string{"regular", "directory", "symlink", "fifo", "regular-to-fifo", "regular-to-symlink"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			entry := filepath.Join(root, "entry")
			replacement := filepath.Join(root, "replacement")
			switch kind {
			case "regular-to-fifo":
				snapshotWrite(t, entry, "original")
				if err := unix.Mkfifo(replacement, 0600); err != nil {
					t.Fatal(err)
				}
			case "regular-to-symlink":
				snapshotWrite(t, entry, "original")
				if err := os.Symlink("unused", replacement); err != nil {
					t.Fatal(err)
				}
			case "regular":
				snapshotWrite(t, entry, "original")
				snapshotWrite(t, replacement, "replacement")
			case "directory":
				if err := os.Mkdir(entry, 0700); err != nil {
					t.Fatal(err)
				}
				snapshotWrite(t, filepath.Join(entry, "data"), "original")
				if err := os.Mkdir(replacement, 0700); err != nil {
					t.Fatal(err)
				}
				snapshotWrite(t, filepath.Join(replacement, "data"), "replacement")
			case "symlink":
				if err := os.Symlink("original", entry); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("replacement", replacement); err != nil {
					t.Fatal(err)
				}
			case "fifo":
				if err := unix.Mkfifo(entry, 0600); err != nil {
					t.Fatal(err)
				}
				snapshotWrite(t, replacement, "replacement")
			}
			p := snapshotPacker{proc: snapshotProc(t), afterPin: func(name string) {
				if name != "entry" {
					return
				}
				if err := os.Rename(entry, entry+"-old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(replacement, entry); err != nil {
					t.Fatal(err)
				}
			}}
			var out bytes.Buffer
			err := writeTarArchive(&out, false, TarLimits{}, func(tw *tar.Writer) error { return p.entry(tw, snapshotRoot(t, root), "entry", "entry", nil) })
			if kind == "fifo" {
				if err == nil {
					t.Fatal("special entry accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			tr := tar.NewReader(&out)
			for {
				h, err := tr.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if h.Typeflag == tar.TypeSymlink && h.Linkname != "original" {
					t.Fatalf("link = %q", h.Linkname)
				}
				if h.Typeflag == tar.TypeReg {
					data, err := io.ReadAll(tr)
					if err != nil || string(data) != "original" {
						t.Fatalf("data = %q, err = %v", data, err)
					}
				}
			}
		})
	}
}

func TestSnapshotRootReplacement(t *testing.T) {
	mount := t.TempDir()
	outside := t.TempDir()
	snapshotWrite(t, filepath.Join(outside, "data"), "outside sentinel")
	root := filepath.Join(mount, "source")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	snapshotWrite(t, filepath.Join(root, "data"), "original")
	src, err := openCloneRoot(mount, "source", false)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	p := snapshotPacker{proc: snapshotProc(t), afterPin: func(name string) {
		if name != "." {
			return
		}
		if err := os.Rename(root, root+"-old"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, root); err != nil {
			t.Fatal(err)
		}
	}}
	var out bytes.Buffer
	if err := writeTarArchive(&out, false, TarLimits{}, func(tw *tar.Writer) error { return p.entry(tw, src, ".", ".", nil) }); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&out)
	if _, err := tr.Next(); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Next(); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(tr)
	if err != nil || string(data) != "original" {
		t.Fatalf("data = %q, err = %v", data, err)
	}
}

func TestSnapshotDestinationComponents(t *testing.T) {
	src, dst, other := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Symlink(other, filepath.Join(dst, "parent")); err != nil {
		t.Fatal(err)
	}
	snap := &nfsSnapshot{id: "snapshot", src: "source"}
	if _, err := packSnapshot(src, ".", dst, "parent/child", snap, "source-id", false, TarLimits{}); err == nil {
		t.Fatal("symlink parent accepted")
	}
	entries, err := os.ReadDir(other)
	if err != nil || len(entries) != 0 {
		t.Fatalf("other directory modified: %v, %v", entries, err)
	}
	if err := os.Symlink(other, filepath.Join(src, "parent")); err != nil {
		t.Fatal(err)
	}
	if _, err := packSnapshot(src, "parent", dst, "snapshot", snap, "source-id", false, TarLimits{}); err == nil {
		t.Fatal("symlink source root accepted")
	}
}

func TestSnapshotFreshPublication(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	snapshotWrite(t, filepath.Join(src, "data"), "new")
	original := filepath.Join(dst, "original")
	snapshotWrite(t, original, "unchanged")
	for _, kind := range []string{"hardlink", "symlink", "regular"} {
		t.Run(kind, func(t *testing.T) {
			archive := filepath.Join(dst, kind)
			var err error
			switch kind {
			case "hardlink":
				err = os.Link(original, archive)
			case "symlink":
				err = os.Symlink(original, archive)
			case "regular":
				snapshotWrite(t, archive, "unchanged")
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := TarPack(src, archive, false, TarLimits{}); err == nil {
				t.Fatal("existing destination accepted")
			}
			data, err := os.ReadFile(archive)
			if err != nil || string(data) != "unchanged" {
				t.Fatalf("existing content = %q, %v", data, err)
			}
		})
	}
}

func TestSnapshotRetryAndConflict(t *testing.T) {
	for _, compression := range []bool{false, true} {
		t.Run(fmt.Sprint(compression), func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			snapshotWrite(t, filepath.Join(src, "data"), "original")
			snap := &nfsSnapshot{id: "snapshot-id", src: "source"}
			create := func(source string, compress bool) (snapshotMetadata, error) {
				return packSnapshot(src, ".", dst, "snapshot", snap, source, compress, TarLimits{})
			}
			size, err := create("source-id", compression)
			if err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(dst, "snapshot", snap.archiveName(compression))
			first, err := os.Stat(archive)
			if err != nil {
				t.Fatal(err)
			}
			snapshotWrite(t, filepath.Join(src, "data"), "changed")
			again, err := create("source-id", !compression)
			if err != nil || size != again {
				t.Fatalf("retry: metadata %+v/%+v, %v", size, again, err)
			}
			second, err := os.Stat(archive)
			if err != nil || !os.SameFile(first, second) {
				t.Fatalf("archive replaced: %v", err)
			}
			if _, err := create("different-source-id", compression); !errors.Is(err, errSnapshotConflict) {
				t.Fatalf("different source: %v", err)
			}
			if err := os.Remove(archive); err != nil {
				t.Fatal(err)
			}
			if _, err := create("source-id", compression); err != nil {
				t.Fatalf("recreate removed snapshot: %v", err)
			}
			snapshotWrite(t, archive, "incomplete")
			if _, err := create("source-id", compression); !errors.Is(err, errSnapshotConflict) {
				t.Fatalf("incomplete: %v", err)
			}
		})
	}
}

func TestSnapshotExistingDataConflict(t *testing.T) {
	for _, name := range []string{"source.tar", "source.tar.gz", "unexpected"} {
		t.Run(name, func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			if err := os.Mkdir(filepath.Join(dst, "snapshot"), 0700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dst, "snapshot", name)
			snapshotWrite(t, file, "existing")
			_, err := packSnapshot(src, ".", dst, "snapshot", &nfsSnapshot{id: "id", src: "source"}, "source", false, TarLimits{})
			if !errors.Is(err, errSnapshotConflict) {
				t.Fatalf("expected conflict, got %v", err)
			}
			data, err := os.ReadFile(file)
			if err != nil || string(data) != "existing" {
				t.Fatalf("existing entry changed: %q, %v", data, err)
			}
		})
	}
}

func TestSnapshotConcurrentPublication(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	snapshotWrite(t, filepath.Join(src, "data"), "data")
	snap := &nfsSnapshot{id: "snapshot-id", src: "source"}
	var wg sync.WaitGroup
	results := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := packSnapshot(src, ".", dst, "snapshot", snap, "source-id", false, TarLimits{})
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Errorf("concurrent create: %v", err)
		}
	}
}

type snapshotFailWriter struct {
	remaining int
	err       error
}

func (w *snapshotFailWriter) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		n := w.remaining
		w.remaining = 0
		return n, w.err
	}
	w.remaining -= len(p)
	return len(p), nil
}

func TestSnapshotWriterCloseErrors(t *testing.T) {
	failure := errors.New("write failed")
	for _, compression := range []bool{false, true} {
		w := &snapshotFailWriter{remaining: 0, err: failure}
		err := writeTarArchive(w, compression, TarLimits{}, func(_ *tar.Writer) error { return nil })
		if !errors.Is(err, failure) {
			t.Fatalf("compression %v: lost close error: %v", compression, err)
		}
	}
	// Even an empty archive must account for format-writer close bytes.
	err := writeTarArchive(io.Discard, false, TarLimits{MaxArchiveSize: 512}, func(_ *tar.Writer) error { return nil })
	if !errors.Is(err, ErrArchiveTooLarge) {
		t.Fatalf("close limit: %v", err)
	}
}

func TestSnapshotLimitsAndCompletion(t *testing.T) {
	for _, compression := range []bool{false, true} {
		for _, limits := range []TarLimits{{MaxFiles: 1}, {MaxFileSize: 2}, {MaxArchiveSize: 10}} {
			src, dst := t.TempDir(), t.TempDir()
			snapshotWrite(t, filepath.Join(src, "data"), "contents")
			snap := &nfsSnapshot{id: "id", src: "source"}
			_, err := packSnapshot(src, ".", dst, "snapshot", snap, "source", compression, limits)
			if err == nil {
				t.Fatalf("compression %v, limits %+v accepted", compression, limits)
			}
			entries, err := os.ReadDir(filepath.Join(dst, "snapshot"))
			if (err != nil && !errors.Is(err, os.ErrNotExist)) || len(entries) != 0 {
				t.Fatalf("failed output retained: %v, %v", entries, err)
			}
		}
	}
}

func TestSnapshotCompletionValidation(t *testing.T) {
	for _, compression := range []bool{false, true} {
		var out bytes.Buffer
		err := writeTarArchive(&out, compression, TarLimits{}, func(tw *tar.Writer) error {
			return tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0700, Format: tar.FormatPAX, PAXRecords: map[string]string{snapshotIDKey: "id", snapshotSourceKey: "source"}})
		})
		if err != nil {
			t.Fatal(err)
		}
		data := out.Bytes()
		if _, err := validateCompletedArchive(context.Background(), bytes.NewReader(data), "id", "source", TarLimits{}); err != nil {
			t.Fatal(err)
		}
		for _, cut := range []int{1, 10, len(data) / 2} {
			if _, err := validateCompletedArchive(context.Background(), bytes.NewReader(data[:len(data)-cut]), "id", "source", TarLimits{}); err == nil {
				t.Fatalf("compression %v: accepted truncation by %d", compression, cut)
			}
		}
		if _, err := validateCompletedArchive(context.Background(), bytes.NewReader(data), "id", "different", TarLimits{}); err == nil {
			t.Fatal("different identity accepted")
		}
	}
}

func TestSnapshotCreationIgnoresExternalTar(t *testing.T) {
	cs := initTestController(t)
	cs.Driver.workingMountDir = t.TempDir()
	cs.Driver.useTarCommandInSnapshot = true
	source := filepath.Join(cs.Driver.workingMountDir, "source-volume", "data")
	if err := os.MkdirAll(source, 0700); err != nil {
		t.Fatal(err)
	}
	snapshotWrite(t, filepath.Join(source, "file"), "contents")
	bin := t.TempDir()
	tarPath := filepath.Join(bin, "tar")
	snapshotWrite(t, tarPath, "#!/bin/sh\nexit 99\n")
	if err := os.Chmod(tarPath, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	req := &csi.CreateSnapshotRequest{Name: "snapshot", SourceVolumeId: "server#share#data#source-volume"}
	response, err := cs.CreateSnapshot(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !response.Snapshot.ReadyToUse || response.Snapshot.SizeBytes <= 0 {
		t.Fatalf("response: %+v", response)
	}
	marker := filepath.Join(cs.Driver.workingMountDir, "snapshot", "snapshot", "source-volume.tar.gz")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("missing Go completion record: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(cs.Driver.workingMountDir, "source-volume")); err != nil {
		t.Fatal(err)
	}
	cs.Driver.enableSnapshotCompression = !cs.Driver.enableSnapshotCompression
	retry, err := cs.CreateSnapshot(context.Background(), req)
	if err != nil || retry.GetSnapshot().GetSizeBytes() != response.Snapshot.SizeBytes {
		t.Fatalf("source-unavailable retry: %+v, %v", retry, err)
	}
	if _, err := os.Stat(filepath.Join(cs.Driver.workingMountDir, "source-volume")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retry mounted source: %v", err)
	}
}

// A fresh controller must recover the exact original response from the archive,
// without consulting the source or generating a new creation timestamp.
func TestSnapshotCreationTimeSurvivesRetry(t *testing.T) {
	for _, compression := range []bool{false, true} {
		t.Run(fmt.Sprint(compression), func(t *testing.T) {
			cs := initTestController(t)
			cs.Driver.workingMountDir = t.TempDir()
			cs.Driver.enableSnapshotCompression = compression
			source := filepath.Join(cs.Driver.workingMountDir, "source-volume", "data")
			if err := os.MkdirAll(source, 0700); err != nil {
				t.Fatal(err)
			}
			snapshotWrite(t, filepath.Join(source, "file"), "original")
			req := &csi.CreateSnapshotRequest{Name: "snapshot", SourceVolumeId: "server#share#data#source-volume"}
			first, err := cs.CreateSnapshot(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(cs.Driver.workingMountDir, "snapshot", "snapshot", (&nfsSnapshot{src: "source-volume"}).archiveName(compression))
			info, err := os.Stat(archive)
			if err != nil {
				t.Fatal(err)
			}
			if ts := first.Snapshot.CreationTime; ts == nil || !ts.IsValid() || !ts.AsTime().Equal(info.ModTime()) {
				t.Fatalf("creation time %v does not match completed archive time %v", ts, info.ModTime())
			}

			// Changed source data and compression settings must not affect retries.
			snapshotWrite(t, filepath.Join(source, "file"), "changed")
			cs.Driver.enableSnapshotCompression = !compression
			again, err := cs.CreateSnapshot(context.Background(), req)
			if err != nil || !proto.Equal(first, again) {
				t.Fatalf("retry response changed: first=%v, retry=%v, err=%v", first, again, err)
			}

			// Simulate a restart with no source available or cached metadata.
			if err := os.RemoveAll(filepath.Dir(source)); err != nil {
				t.Fatal(err)
			}
			restarted := initTestController(t)
			restarted.Driver.workingMountDir = cs.Driver.workingMountDir
			restarted.Driver.enableSnapshotCompression = !compression
			again, err = restarted.CreateSnapshot(context.Background(), req)
			if err != nil || !proto.Equal(first, again) {
				t.Fatalf("restart response changed: first=%v, retry=%v, err=%v", first, again, err)
			}
			if _, err := os.Stat(filepath.Dir(source)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("retry mounted source: %v", err)
			}
		})
	}
}

func TestSnapshotConcurrentDifferentSources(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	snapshotWrite(t, filepath.Join(src, "data"), "data")
	type result struct {
		source string
		err    error
	}
	results := make(chan result, 12)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		source := fmt.Sprintf("source-%d", i%2)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := packSnapshot(src, ".", dst, "snapshot", &nfsSnapshot{id: "id", src: source}, source, false, TarLimits{})
			results <- result{source, err}
		}()
	}
	wg.Wait()
	close(results)
	winner := ""
	for r := range results {
		if r.err != nil {
			if !errors.Is(r.err, errSnapshotConflict) {
				t.Errorf("unexpected failure: %v", r.err)
			}
			continue
		}
		if winner == "" {
			winner = r.source
		}
		if winner != r.source {
			t.Errorf("two source identities succeeded: %s, %s", winner, r.source)
		}
	}
	if winner == "" {
		t.Fatal("no publication succeeded")
	}
}

func TestSnapshotAlternateNameConflict(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	snap := &nfsSnapshot{id: "id", src: "source"}
	if _, err := packSnapshot(src, ".", dst, "snapshot", snap, "source", false, TarLimits{}); err != nil {
		t.Fatal(err)
	}
	alternate := filepath.Join(dst, "snapshot", snap.archiveName(true))
	snapshotWrite(t, alternate, "different")
	if _, err := packSnapshot(src, ".", dst, "snapshot", snap, "source", false, TarLimits{}); !errors.Is(err, errSnapshotConflict) {
		t.Fatalf("alternate accepted: %v", err)
	}
}

func TestSnapshotArchiveCompatibility(t *testing.T) {
	for _, compression := range []bool{false, true} {
		t.Run(fmt.Sprint(compression), func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			dataFile := filepath.Join(src, "data")
			snapshotWrite(t, dataFile, "contents")
			if err := os.Chmod(dataFile, 0640); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("data", filepath.Join(src, "link")); err != nil {
				t.Fatal(err)
			}
			snap := &nfsSnapshot{id: "id", src: "source"}
			if _, err := packSnapshot(src, ".", dst, "snapshot", snap, "source", compression, TarLimits{MaxFiles: 3, MaxFileSize: 8}); err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(dst, "snapshot", snap.archiveName(compression))
			restored := t.TempDir()
			if err := TarUnpack(archive, restored, compression, TarLimits{MaxFiles: 3, MaxFileSize: 8}); err != nil {
				t.Fatal(err)
			}
			verify := func(root string) {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(root, "data"))
				if err != nil || string(data) != "contents" {
					t.Fatalf("restore content %q, %v", data, err)
				}
				info, err := os.Stat(filepath.Join(root, "data"))
				if err != nil || info.Mode().Perm() != 0640 {
					t.Fatalf("restore mode %v, %v", info, err)
				}
				link, err := os.Readlink(filepath.Join(root, "link"))
				if err != nil || link != "data" {
					t.Fatalf("restore link %q, %v", link, err)
				}
			}
			verify(restored)
			if _, err := exec.LookPath("tar"); err != nil {
				t.Log("external tar unavailable; Go round trip passed")
				return
			}
			cliRestore := t.TempDir()
			args := []string{"-xf", archive, "-C", cliRestore}
			if compression {
				args[0] = "-xzf"
			}
			if out, err := exec.Command("tar", args...).CombinedOutput(); err != nil {
				t.Fatalf("tar: %s: %v", out, err)
			}
			verify(cliRestore)
		})
	}
}

func TestSnapshotSourceSizeChanges(t *testing.T) {
	for _, growth := range []bool{false, true} {
		t.Run(fmt.Sprint(growth), func(t *testing.T) {
			root := t.TempDir()
			file := filepath.Join(root, "data")
			snapshotWrite(t, file, "original")
			p := snapshotPacker{proc: snapshotProc(t), beforeRead: func(_ string) {
				if growth {
					snapshotWrite(t, file, "original-extra-bytes")
				} else if err := os.Truncate(file, 1); err != nil {
					t.Fatal(err)
				}
			}}
			var out bytes.Buffer
			err := writeTarArchive(&out, false, TarLimits{}, func(tw *tar.Writer) error { return p.entry(tw, snapshotRoot(t, root), "data", "data", nil) })
			if err == nil {
				t.Fatal("source size change accepted")
			}
			if bytes.Contains(out.Bytes(), []byte("extra-bytes")) {
				t.Fatal("read beyond observed source size")
			}
		})
	}
}

func TestSnapshotLimitsAtFormatClose(t *testing.T) {
	for _, compression := range []bool{false, true} {
		var reference bytes.Buffer
		empty := func(_ *tar.Writer) error { return nil }
		if err := writeTarArchive(&reference, compression, TarLimits{}, empty); err != nil {
			t.Fatal(err)
		}
		if err := writeTarArchive(io.Discard, compression, TarLimits{MaxArchiveSize: int64(reference.Len() - 1)}, empty); !errors.Is(err, ErrArchiveTooLarge) {
			t.Fatalf("compression %v close limit: %v", compression, err)
		}
	}
}

func TestSnapshotStaleStage(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	stale := filepath.Join(dst, "snapshot", ".csi-snapshot-stage-interrupted")
	if err := os.MkdirAll(stale, 0700); err != nil {
		t.Fatal(err)
	}
	snapshotWrite(t, filepath.Join(stale, "archive"), "partial")
	if _, err := packSnapshot(src, ".", dst, "snapshot", &nfsSnapshot{id: "id", src: "source"}, "source", false, TarLimits{}); !errors.Is(err, errSnapshotConflict) {
		t.Fatalf("expected conflict: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(stale, "archive"))
	if err != nil || string(data) != "partial" {
		t.Fatalf("removed another request's stage: %q, %v", data, err)
	}
}

func TestSnapshotDirectoryPublication(t *testing.T) {
	for _, kind := range []string{"absent", "empty", "nonempty", "regular", "symlink", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			snapshotWrite(t, filepath.Join(src, "data"), "contents")
			final := filepath.Join(dst, "snapshot")
			outside := filepath.Join(t.TempDir(), "sentinel")
			snapshotWrite(t, outside, "untouched")
			var old os.FileInfo
			switch kind {
			case "empty", "nonempty":
				if err := os.Mkdir(final, 0755); err != nil {
					t.Fatal(err)
				}
				old, _ = os.Stat(final)
				if kind == "nonempty" {
					snapshotWrite(t, filepath.Join(final, "sentinel"), "untouched")
				}
			case "regular":
				snapshotWrite(t, final, "untouched")
			case "symlink":
				if err := os.Symlink(outside, final); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(outside, final); err != nil {
					t.Skipf("fixture requires hardlinks: %v", err)
				}
			}
			_, err := packSnapshot(src, ".", dst, "snapshot", &nfsSnapshot{id: "id", src: "source"}, "source", false, TarLimits{})
			if kind == "absent" || kind == "empty" {
				if err != nil {
					t.Fatal(err)
				}
				now, err := os.Stat(final)
				if err != nil {
					t.Fatal(err)
				}
				if old != nil && os.SameFile(old, now) {
					t.Fatal("empty placeholder was not replaced")
				}
			} else if !errors.Is(err, errSnapshotConflict) {
				t.Fatalf("expected conflict: %v", err)
			}
			data, err := os.ReadFile(outside)
			if err != nil || string(data) != "untouched" {
				t.Fatalf("sentinel: %q %v", data, err)
			}
		})
	}
}

func TestSnapshotDirectoryPublicationLostReply(t *testing.T) {
	for _, scenario := range []string{"lost-reply", "lost-reply-collision", "collision", "outer-swap", "parent-swap", "foreign-after-commit"} {
		t.Run(scenario, func(t *testing.T) {
			base := t.TempDir()
			dstPath := filepath.Join(base, "parent")
			if err := os.Mkdir(dstPath, 0700); err != nil {
				t.Fatal(err)
			}
			dst := snapshotRoot(t, dstPath)
			proc := snapshotProc(t)
			snap := &nfsSnapshot{id: "id", src: "source"}
			stage, err := newArchiveStage(dst, snap.archiveName(false))
			if err != nil {
				t.Fatal(err)
			}
			defer stage.cleanup()
			err = writeTarArchive(stage.file, false, TarLimits{}, func(tw *tar.Writer) error {
				return tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0755, Format: tar.FormatPAX, PAXRecords: map[string]string{snapshotIDKey: "id", snapshotSourceKey: "source"}})
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = finishArchive(stage.file); err != nil {
				t.Fatal(err)
			}
			stage.file = nil
			rename := func(a int, b string, c int, d string) error {
				if scenario == "collision" {
					if err := os.Mkdir(filepath.Join(dstPath, "snapshot"), 0700); err != nil {
						t.Fatal(err)
					}
					snapshotWrite(t, filepath.Join(dstPath, "snapshot", "winner"), "untouched")
				}
				if scenario == "outer-swap" {
					names, err := os.ReadDir(dstPath)
					if err != nil {
						t.Fatal(err)
					}
					for _, name := range names {
						if strings.HasPrefix(name.Name(), ".csi-snapshot-stage-") {
							old := filepath.Join(dstPath, name.Name())
							if err := os.Rename(old, old+"-moved"); err != nil {
								t.Fatal(err)
							}
							if err := os.Mkdir(old, 0700); err != nil {
								t.Fatal(err)
							}
							snapshotWrite(t, filepath.Join(old, "replacement"), "untouched")
						}
					}
				}
				if scenario == "parent-swap" {
					if err := os.Rename(dstPath, dstPath+"-moved"); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(t.TempDir(), dstPath); err != nil {
						t.Fatal(err)
					}
					dstPath += "-moved"
				}
				err := unix.Renameat(a, b, c, d)
				if err != nil {
					return err
				}
				if scenario == "foreign-after-commit" {
					if err := os.Rename(filepath.Join(dstPath, "snapshot"), filepath.Join(dstPath, "published")); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(filepath.Join(dstPath, "snapshot"), 0700); err != nil {
						t.Fatal(err)
					}
					snapshotWrite(t, filepath.Join(dstPath, "snapshot", "foreign"), "untouched")
				}
				if scenario == "lost-reply-collision" {
					return unix.ENOTEMPTY
				}
				return unix.EIO // model a lost successful NFS reply
			}
			_, err = stage.publish(context.Background(), proc, dst, "snapshot", snap, "source", TarLimits{}, rename)
			if scenario == "collision" || scenario == "foreign-after-commit" {
				if !errors.Is(err, errSnapshotConflict) {
					t.Fatalf("conflict: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			stage.cleanup()
			stage.dir = nil
			stage.output = nil
			switch scenario {
			case "collision":
				data, err := os.ReadFile(filepath.Join(dstPath, "snapshot", "winner"))
				if err != nil || string(data) != "untouched" {
					t.Fatalf("winner modified: %q %v", data, err)
				}
			case "foreign-after-commit":
				if _, err := os.Stat(filepath.Join(dstPath, "published", snap.archiveName(false))); err != nil {
					t.Fatalf("ambiguous cleanup removed published archive: %v", err)
				}
			default:
				if _, err := existingSnapshot(context.Background(), dstPath, "snapshot", snap, "source", TarLimits{}); err != nil {
					t.Fatalf("published archive removed: %v", err)
				}
			}
		})
	}
}

func TestSnapshotCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dst := t.TempDir()
	_, err := packSnapshotContext(ctx, t.TempDir(), ".", dst, "snapshot", &nfsSnapshot{id: "id", src: "source"}, "source", false, TarLimits{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
	entries, err := os.ReadDir(dst)
	if err != nil || len(entries) != 0 {
		t.Fatalf("canceled request modified destination: %v %v", entries, err)
	}
}

// This opt-in integration test retains its fixtures for inspection. The workspace
// NFS service can return ESTALE from Go's recursive TempDir cleanup after a
// successful directory rename; do not conflate that with publication success.
func TestSnapshotNFSDirectoryPublication(t *testing.T) {
	root := os.Getenv("CSI_SNAPSHOT_NFS_TEST_ROOT")
	if root == "" {
		t.Skip("set CSI_SNAPSHOT_NFS_TEST_ROOT to an existing writable NFS directory")
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(root, &fs); err != nil {
		t.Fatal(err)
	}
	if fs.Type != unix.NFS_SUPER_MAGIC {
		t.Fatalf("not NFS: %#x", fs.Type)
	}
	base, err := os.MkdirTemp(root, "directory-publication-")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("retained NFS fixture: %s; fs=%#x uid=%d", base, fs.Type, os.Geteuid())
	src := filepath.Join(base, "src")
	dst := filepath.Join(base, "dst")
	for _, dir := range []string{src, dst} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	snapshotWrite(t, filepath.Join(src, "data"), "original")
	// Document the server's actual hardlink capability, without requiring it.
	err = os.Link(filepath.Join(src, "data"), filepath.Join(base, "link-probe"))
	t.Logf("ordinary hardlink probe: %v", err)
	for _, compression := range []bool{false, true} {
		leaf := fmt.Sprintf("snapshot-%v", compression)
		snap := &nfsSnapshot{id: leaf, src: "source"}
		size, err := packSnapshot(src, ".", dst, leaf, snap, "source", compression, TarLimits{})
		if err != nil {
			t.Fatal(err)
		}
		archive := filepath.Join(dst, leaf, snap.archiveName(compression))
		before, err := os.ReadFile(archive)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := validateCompletedArchive(context.Background(), bytes.NewReader(before), leaf, "source", TarLimits{}); err != nil {
			t.Fatal(err)
		}
		restored := filepath.Join(base, fmt.Sprintf("restored-%v", compression))
		if err := os.Mkdir(restored, 0700); err != nil {
			t.Fatal(err)
		}
		if err := TarUnpack(archive, restored, compression, TarLimits{}); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(restored, "data"))
		if err != nil || string(data) != "original" {
			t.Fatalf("restore: %q %v", data, err)
		}
		again, err := packSnapshot(src, ".", dst, leaf, snap, "source", !compression, TarLimits{})
		if err != nil || size != again {
			t.Fatalf("retry: metadata %+v/%+v %v", size, again, err)
		}
		if _, err := packSnapshot(src, ".", dst, leaf, snap, "other", compression, TarLimits{}); !errors.Is(err, errSnapshotConflict) {
			t.Fatalf("different identity: %v", err)
		}
		after, err := os.ReadFile(archive)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("archive changed: %v", err)
		}
	}
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			source := fmt.Sprintf("source-%d", i%2)
			_, err := packSnapshot(src, ".", dst, "concurrent", &nfsSnapshot{id: "concurrent", src: source}, source, i%2 == 0, TarLimits{})
			results <- err
		}(i)
	}
	wg.Wait()
	close(results)
	success, conflict := 0, 0
	for err := range results {
		if err == nil {
			success++
		} else if errors.Is(err, errSnapshotConflict) {
			conflict++
		} else {
			t.Fatal(err)
		}
	}
	if success == 0 || conflict == 0 {
		t.Fatalf("concurrent success/conflict: %d/%d", success, conflict)
	}
	names, err := os.ReadDir(filepath.Join(dst, "concurrent"))
	if err != nil || len(names) != 1 {
		t.Fatalf("winner layout: %v %v", names, err)
	}
	// Simulate a successful NFS rename whose reply is lost.
	parent := snapshotRoot(t, dst)
	proc := snapshotProc(t)
	snap := &nfsSnapshot{id: "lost", src: "source"}
	stage, err := newArchiveStage(parent, snap.archiveName(false))
	if err != nil {
		t.Fatal(err)
	}
	err = writeTarArchive(stage.file, false, TarLimits{}, func(tw *tar.Writer) error {
		return tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0755, Format: tar.FormatPAX, PAXRecords: map[string]string{snapshotIDKey: "lost", snapshotSourceKey: "source"}})
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := finishArchive(stage.file); err != nil {
		t.Fatal(err)
	}
	stage.file = nil
	_, err = stage.publish(context.Background(), proc, parent, "lost", snap, "source", TarLimits{}, func(a int, b string, c int, d string) error {
		if err := unix.Renameat(a, b, c, d); err != nil {
			return err
		}
		return unix.EIO
	})
	stage.cleanup()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := existingSnapshot(context.Background(), dst, "lost", snap, "source", TarLimits{}); err != nil {
		t.Fatal(err)
	}
	// Successful and ordinary losing publishers leave only empty outer stages.
	// Ambiguous publication/claim failures are tested separately and retain data.
	entries, err := os.ReadDir(dst)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".csi-snapshot-stage-") {
			children, err := os.ReadDir(filepath.Join(dst, entry.Name()))
			if err != nil || len(children) != 0 {
				t.Fatalf("retained ordinary stage candidate: %s %v %v", entry.Name(), children, err)
			}
		}
	}
	if err := os.Rename(src, src+"-unavailable"); err != nil {
		t.Fatal(err)
	}
	if _, err := existingSnapshot(context.Background(), dst, "snapshot-false", &nfsSnapshot{id: "snapshot-false", src: "source"}, "source", TarLimits{}); err != nil {
		t.Fatalf("source-unavailable retry: %v", err)
	}
}

// Cancel at a deterministic validation read/check boundary rather than racing a
// wall-clock timer. Done and Err remain backed by a real cancellable context.
type validationCancelContext struct {
	context.Context
	cancel context.CancelFunc
	checks int
	after  int
}

func (c *validationCancelContext) Err() error {
	c.checks++
	if c.checks == c.after {
		c.cancel()
	}
	return c.Context.Err()
}

func newValidationCancelContext(t *testing.T) *validationCancelContext {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &validationCancelContext{Context: ctx, cancel: cancel, after: 12}
}

func TestSnapshotValidationCancellation(t *testing.T) {
	for _, compression := range []bool{false, true} {
		t.Run(fmt.Sprint(compression), func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			snap := &nfsSnapshot{id: "id", src: "source"}
			if err := os.WriteFile(filepath.Join(src, "large"), bytes.Repeat([]byte("source payload"), 1<<18), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := packSnapshot(src, ".", dst, "snapshot", snap, "source", compression, TarLimits{}); err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(dst, "snapshot", snap.archiveName(compression))
			before, err := os.ReadFile(archive)
			if err != nil {
				t.Fatal(err)
			}
			ctx := newValidationCancelContext(t)
			_, err = existingSnapshot(ctx, dst, "snapshot", snap, "source", TarLimits{})
			if !errors.Is(err, context.Canceled) || errors.Is(err, errSnapshotConflict) {
				t.Fatalf("retry cancellation was not preserved: %v", err)
			}
			if ctx.checks < ctx.after {
				t.Fatalf("validation did not reach cancellation boundary: %d", ctx.checks)
			}
			after, err := os.ReadFile(archive)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("retry modified archive: %v", err)
			}

			// Cancellation starts only in post-rename validation, not in packing.
			publishRoot := t.TempDir()
			parent := snapshotRoot(t, publishRoot)
			proc := snapshotProc(t)
			stage, err := newArchiveStage(parent, snap.archiveName(compression))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := stage.file.Write(before); err != nil {
				t.Fatal(err)
			}
			if _, err := finishArchive(stage.file); err != nil {
				t.Fatal(err)
			}
			stage.file = nil
			publishCtx := newValidationCancelContext(t)
			_, err = stage.publish(publishCtx, proc, parent, "snapshot", snap, "source", TarLimits{}, unix.Renameat)
			stage.cleanup()
			if !errors.Is(err, context.Canceled) || errors.Is(err, errSnapshotConflict) {
				t.Fatalf("post-publication cancellation was not preserved: %v", err)
			}
			after, err = os.ReadFile(filepath.Join(publishRoot, "snapshot", snap.archiveName(compression)))
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("cancellation removed published archive: %v", err)
			}
			if _, err := existingSnapshot(context.Background(), publishRoot, "snapshot", snap, "source", TarLimits{}); err != nil {
				t.Fatalf("retry after canceled publication: %v", err)
			}
		})
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	if _, err := existingSnapshot(ctx, t.TempDir(), "snapshot", &nfsSnapshot{}, "source", TarLimits{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline was not preserved: %v", err)
	}
}

func TestSnapshotLosingCandidateReclamation(t *testing.T) {
	for _, ambiguousClaim := range []bool{false, true} {
		t.Run(fmt.Sprint(ambiguousClaim), func(t *testing.T) {
			dst := t.TempDir()
			parent := snapshotRoot(t, dst)
			proc := snapshotProc(t)
			snap := &nfsSnapshot{id: "id", src: "source"}
			prepare := func() *archiveStage {
				stage, err := newArchiveStage(parent, snap.archiveName(false))
				if err != nil {
					t.Fatal(err)
				}
				err = writeTarArchive(stage.file, false, TarLimits{}, func(tw *tar.Writer) error {
					return tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0755, Format: tar.FormatPAX, PAXRecords: map[string]string{snapshotIDKey: "id", snapshotSourceKey: "source"}})
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := finishArchive(stage.file); err != nil {
					t.Fatal(err)
				}
				stage.file = nil
				return stage
			}
			winner, loser := prepare(), prepare()
			if _, err := winner.publish(context.Background(), proc, parent, "snapshot", snap, "source", TarLimits{}, unix.Renameat); err != nil {
				t.Fatal(err)
			}
			winner.cleanup()
			if ambiguousClaim {
				// A cleanup-claim reply can itself be lost. Never clean via the candidate
				// fd unless the private claim was acknowledged and its inode verified.
				loser.published = true
				loser.reclaimUnpublished(func(a int, b string, c int, d string) error {
					if err := unix.Renameat(a, b, c, d); err != nil {
						return err
					}
					return unix.EIO
				})
				if !loser.published {
					t.Fatal("ambiguous cleanup claim made candidate deletable")
				}
			} else {
				if _, err := loser.publish(context.Background(), proc, parent, "snapshot", snap, "source", TarLimits{}, unix.Renameat); err != nil {
					t.Fatal(err)
				}
				if loser.published {
					t.Fatal("known attached losing candidate not reclaimed")
				}
			}
			loser.cleanup()
			archives := 0
			err := filepath.WalkDir(dst, func(_ string, entry os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !entry.IsDir() && entry.Name() == snap.archiveName(false) {
					archives++
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if ambiguousClaim {
				want = 2
			}
			if archives != want {
				t.Fatalf("archive copies: %d, want %d", archives, want)
			}
			if _, err := existingSnapshot(context.Background(), dst, "snapshot", snap, "source", TarLimits{}); err != nil {
				t.Fatalf("winner changed: %v", err)
			}
		})
	}
}

func TestSnapshotCompletionReadLimit(t *testing.T) {
	for _, compression := range []bool{false, true} {
		t.Run(fmt.Sprint(compression), func(t *testing.T) {
			var out bytes.Buffer
			if err := writeTarArchive(&out, compression, TarLimits{}, func(tw *tar.Writer) error {
				return tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0700, Format: tar.FormatPAX, PAXRecords: map[string]string{snapshotIDKey: "id", snapshotSourceKey: "source"}})
			}); err != nil {
				t.Fatal(err)
			}
			original := append([]byte(nil), out.Bytes()...)
			for _, limit := range []int64{int64(len(original) / 2), int64(len(original))} {
				data := append(append([]byte(nil), original...), make([]byte, 65536)...)
				reader := bytes.NewReader(data)
				_, err := validateCompletedArchive(context.Background(), reader, "id", "source", TarLimits{MaxArchiveSize: limit})
				if consumed := int64(len(data) - reader.Len()); consumed > limit {
					t.Fatalf("read %d bytes beyond configured cap %d", consumed, limit)
				}
				if limit < int64(len(original)) && err == nil {
					t.Fatal("accepted truncated archive")
				}
			}
		})
	}
}

func TestSnapshotStaticExportRoot(t *testing.T) {
	cs := initTestController(t)
	cs.Driver.workingMountDir = t.TempDir()
	source := filepath.Join(cs.Driver.workingMountDir, "source-uuid")
	if err := os.MkdirAll(source, 0700); err != nil {
		t.Fatal(err)
	}
	snapshotWrite(t, filepath.Join(source, "file"), "export root contents")
	req := &csi.CreateSnapshotRequest{Name: "snapshot", SourceVolumeId: "server#share##source-uuid", Parameters: map[string]string{"share": "other-share"}}
	response, err := cs.CreateSnapshot(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !response.Snapshot.ReadyToUse || response.Snapshot.SizeBytes <= 0 {
		t.Fatalf("response: %+v", response)
	}
	archive := filepath.Join(cs.Driver.workingMountDir, "snapshot", "snapshot", "source-uuid.tar.gz")
	restored := t.TempDir()
	if err := TarUnpack(archive, restored, true, TarLimits{}); err != nil {
		t.Fatal(err)
	}
	cloneTestRead(t, filepath.Join(restored, "file"), "export root contents")
}

func TestSnapshotDestinationCollisionStatus(t *testing.T) {
	for _, kind := range []string{"file", "symlink", "dangling-symlink"} {
		t.Run(kind, func(t *testing.T) {
			cs := initTestController(t)
			cs.Driver.workingMountDir = t.TempDir()
			mount := filepath.Join(cs.Driver.workingMountDir, "snapshot")
			if err := os.MkdirAll(mount, 0700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(mount, "snapshot")
			switch kind {
			case "file":
				snapshotWrite(t, target, "do not replace")
			case "symlink":
				if err := os.Symlink(t.TempDir(), target); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.Symlink(filepath.Join(mount, "missing"), target); err != nil {
					t.Fatal(err)
				}
			}
			req := &csi.CreateSnapshotRequest{Name: "snapshot", SourceVolumeId: "server#share#data#source-volume"}
			_, err := cs.CreateSnapshot(context.Background(), req)
			if status.Code(err) != codes.AlreadyExists {
				t.Fatalf("got %v, want AlreadyExists", err)
			}
			if kind == "file" {
				cloneTestRead(t, target, "do not replace")
			} else if _, err := os.Readlink(target); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(cs.Driver.workingMountDir, "source-volume")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("conflict mounted source: %v", err)
			}
		})
	}
}

func TestSnapshotLookupPreservesErrors(t *testing.T) {
	mount := t.TempDir()
	snap := &nfsSnapshot{id: "id", src: "source"}
	_, err := existingSnapshot(context.Background(), mount, "missing", snap, "source", TarLimits{})
	if !errors.Is(err, os.ErrNotExist) || errors.Is(err, errSnapshotConflict) {
		t.Fatalf("missing path: %v", err)
	}
	file := filepath.Join(mount, "file")
	snapshotWrite(t, file, "not a mount")
	_, err = existingSnapshot(context.Background(), file, "snapshot", snap, "source", TarLimits{})
	if !errors.Is(err, unix.ENOTDIR) || errors.Is(err, errSnapshotConflict) {
		t.Fatalf("invalid mount: %v", err)
	}
	_, err = existingSnapshot(context.Background(), mount, strings.Repeat("x", 256), snap, "source", TarLimits{})
	if !errors.Is(err, unix.ENAMETOOLONG) || errors.Is(err, errSnapshotConflict) {
		t.Fatalf("invalid name: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = existingSnapshot(ctx, mount, "missing", snap, "source", TarLimits{})
	if !errors.Is(err, context.Canceled) || errors.Is(err, errSnapshotConflict) {
		t.Fatalf("cancellation: %v", err)
	}
}

// Retry validation accepts exactly the tar end blocks, not additional padding.
func TestSnapshotCompletionTrailingPadding(t *testing.T) {
	var archive bytes.Buffer
	if err := writeTarArchive(&archive, false, TarLimits{}, func(tw *tar.Writer) error {
		return tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0700, Format: tar.FormatPAX, PAXRecords: map[string]string{snapshotIDKey: "id", snapshotSourceKey: "source"}})
	}); err != nil {
		t.Fatal(err)
	}
	for _, compression := range []bool{false, true} {
		for _, padding := range []int{0, 1, 16 << 20} {
			t.Run(fmt.Sprintf("gzip=%v/padding=%d", compression, padding), func(t *testing.T) {
				data := append(append([]byte(nil), archive.Bytes()...), make([]byte, padding)...)
				if compression {
					var out bytes.Buffer
					gz := gzip.NewWriter(&out)
					if _, err := gz.Write(data); err != nil {
						t.Fatal(err)
					}
					if err := gz.Close(); err != nil {
						t.Fatal(err)
					}
					data = out.Bytes()
				}
				reader := bytes.NewReader(data)
				got, err := validateCompletedArchive(context.Background(), reader, "id", "source", TarLimits{MaxFiles: 1, MaxFileSize: 1, MaxArchiveSize: int64(len(data))})
				if padding == 0 {
					if err != nil || got != compression {
						t.Fatalf("valid archive: compression=%v err=%v", got, err)
					}
				} else {
					if err == nil {
						t.Error("accepted trailing zero padding")
					}
					if padding > 1 && reader.Len() == 0 {
						t.Error("drained entire padded archive")
					}
				}
			})
		}
	}
	// Check the gzip footer even when tar has already found its end blocks.
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := gz.Write(archive.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	original := compressed.Bytes()
	for _, kind := range []string{"checksum", "size", "truncated"} {
		t.Run(kind, func(t *testing.T) {
			data := append([]byte(nil), original...)
			switch kind {
			case "checksum":
				data[len(data)-8] ^= 1
			case "size":
				data[len(data)-4] ^= 1
			case "truncated":
				data = data[:len(data)-1]
			}
			_, err := validateCompletedArchive(context.Background(), bytes.NewReader(data), "id", "source", TarLimits{})
			want := error(gzip.ErrChecksum)
			if kind == "truncated" {
				want = io.ErrUnexpectedEOF
			}
			if !errors.Is(err, want) {
				t.Fatalf("footer error: %v, want %v", err, want)
			}
		})
	}
}

func TestArchiveTailReadBound(t *testing.T) {
	reader := bytes.NewReader(make([]byte, 65536))
	tail := &archiveTailReader{reader: reader, trailing: true}
	if _, err := io.Copy(io.Discard, tail); err == nil {
		t.Error("accepted trailing zeros")
	}
	if got := 65536 - reader.Len(); got != 1 {
		t.Fatalf("read %d trailing bytes, want 1", got)
	}
}

func TestSnapshotAtPreservesLookupErrors(t *testing.T) {
	root := t.TempDir()
	parent := snapshotRoot(t, root)
	proc := snapshotProc(t)
	snap := &nfsSnapshot{id: "id", src: "source"}
	for _, tc := range []struct {
		name, leaf string
		want       error
		conflict   bool
	}{
		{"missing", "missing", unix.ENOENT, false},
		{"long-name", strings.Repeat("x", 256), unix.ENAMETOOLONG, false},
		{"file", "file", unix.ENOTDIR, true},
		{"symlink", "symlink", unix.ENOTDIR, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "file" {
				snapshotWrite(t, filepath.Join(root, tc.leaf), "untouched")
			}
			if tc.name == "symlink" {
				if err := os.Symlink("missing", filepath.Join(root, tc.leaf)); err != nil {
					t.Fatal(err)
				}
			}
			_, err := snapshotAt(context.Background(), proc, parent, tc.leaf, snap, "source", TarLimits{})
			if !errors.Is(err, tc.want) || errors.Is(err, errSnapshotConflict) != tc.conflict {
				t.Fatalf("lookup: %v, want %v conflict=%v", err, tc.want, tc.conflict)
			}
		})
	}
	if os.Geteuid() != 0 {
		if err := os.Mkdir(filepath.Join(root, "denied"), 0000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(filepath.Join(root, "denied"), 0700); err != nil {
				t.Error(err)
			}
		})
		_, err := snapshotAt(context.Background(), proc, parent, "denied", snap, "source", TarLimits{})
		if err != unix.EACCES {
			t.Fatalf("permission lookup: %v, want unchanged EACCES", err)
		}
	}
	closed, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = snapshotAt(context.Background(), proc, closed, "missing", snap, "source", TarLimits{})
	if err != unix.EBADF {
		t.Fatalf("closed parent: %v, want unchanged EBADF", err)
	}
}

type snapshotReadFailure struct{ err error }

func (r snapshotReadFailure) Read([]byte) (int, error) { return 0, r.err }

func TestSnapshotValidationPreservesReadErrors(t *testing.T) {
	for _, compression := range []bool{false, true} {
		var archive bytes.Buffer
		if err := writeTarArchive(&archive, compression, TarLimits{}, func(tw *tar.Writer) error {
			if err := tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0700, Format: tar.FormatPAX, PAXRecords: map[string]string{snapshotIDKey: "id", snapshotSourceKey: "source"}}); err != nil {
				return err
			}
			data := make([]byte, 65536)
			for i := range data {
				data[i] = byte(i*17 + i/251)
			}
			if err := tw.WriteHeader(&tar.Header{Name: "data", Typeflag: tar.TypeReg, Size: int64(len(data)), Mode: 0600}); err != nil {
				return err
			}
			_, err := tw.Write(data)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for _, cause := range []error{unix.EIO, unix.ESTALE, unix.EACCES} {
			for _, offset := range []int{0, 2, archive.Len() / 2, archive.Len() - 1, archive.Len()} {
				t.Run(fmt.Sprintf("gzip=%v/%v/offset=%d", compression, cause, offset), func(t *testing.T) {
					want := &os.PathError{Op: "read", Path: "snapshot/archive", Err: cause}
					reader := io.MultiReader(bytes.NewReader(archive.Bytes()[:offset]), snapshotReadFailure{want})
					_, err := validateSnapshotArchive(context.Background(), reader, "id", "source", TarLimits{})
					if err != want {
						t.Fatalf("read error = %v, want identical PathError %v", err, want)
					}
					if errors.Is(err, errSnapshotConflict) {
						t.Fatalf("read failure classified as conflict: %v", err)
					}
				})
			}
		}
		for _, source := range []string{"source", "other"} {
			data := archive.Bytes()
			if source == "source" {
				data = data[:len(data)-1]
			}
			_, err := validateSnapshotArchive(context.Background(), bytes.NewReader(data), "id", source, TarLimits{})
			if !errors.Is(err, errSnapshotConflict) {
				t.Fatalf("invalid contents/identity: %v", err)
			}
		}
	}
}

func TestSnapshotPublicationLookupPermission(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires unprivileged permissions")
	}
	root := t.TempDir()
	parent := snapshotRoot(t, root)
	proc := snapshotProc(t)
	snap := &nfsSnapshot{id: "id", src: "source"}
	stage, err := newArchiveStage(parent, snap.archiveName(false))
	if err != nil {
		t.Fatal(err)
	}
	defer stage.cleanup()
	if err := stage.file.Close(); err != nil {
		t.Fatal(err)
	}
	stage.file = nil
	_, err = stage.publish(context.Background(), proc, parent, "snapshot", snap, "source", TarLimits{}, func(a int, b string, c int, d string) error {
		if err := unix.Renameat(a, b, c, d); err != nil {
			return err
		}
		return os.Chmod(filepath.Join(root, "snapshot"), 0000)
	})
	if chmodErr := os.Chmod(filepath.Join(root, "snapshot"), 0700); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	if err != unix.EACCES {
		t.Fatalf("post-publication lookup: %v, want unchanged EACCES", err)
	}
}

func TestSnapshotFilesystemFailureStatus(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires unprivileged permissions")
	}
	cs := initTestController(t)
	cs.Driver.workingMountDir = t.TempDir()
	dir := filepath.Join(cs.Driver.workingMountDir, "snapshot", "snapshot")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "source-volume.tar.gz")
	snapshotWrite(t, archive, "not an archive")
	req := &csi.CreateSnapshotRequest{Name: "snapshot", SourceVolumeId: "server#share#data#source-volume"}
	for _, path := range []string{dir, archive} {
		if err := os.Chmod(path, 0000); err != nil {
			t.Fatal(err)
		}
		_, err := cs.CreateSnapshot(context.Background(), req)
		if chmodErr := os.Chmod(path, 0700); chmodErr != nil {
			t.Fatal(chmodErr)
		}
		if status.Code(err) != codes.Internal {
			t.Fatalf("filesystem failure: %v, want Internal", err)
		}
	}
	_, err := cs.CreateSnapshot(context.Background(), req)
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("invalid contents: %v, want AlreadyExists", err)
	}
}

// Extended tar records are hidden by tar.Reader.Next. Their decompressed bytes
// must be bounded even if the only visible entry is an empty matching root.
func TestSnapshotCompletionHiddenMetadata(t *testing.T) {
	var root bytes.Buffer
	if err := writeTarArchive(&root, false, TarLimits{}, func(tw *tar.Writer) error {
		return tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0700, Format: tar.FormatPAX, PAXRecords: map[string]string{snapshotIDKey: "id", snapshotSourceKey: "source"}})
	}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []byte{tar.TypeXHeader, tar.TypeGNULongName, tar.TypeGNULongLink} {
		var payload string
		if kind == tar.TypeXHeader {
			value := "comment=" + strings.Repeat("x", 64<<10) + "\n"
			size := len(value) + 2
			for {
				payload = fmt.Sprintf("%d %s", size, value)
				if len(payload) == size {
					break
				}
				size = len(payload)
			}
		} else {
			payload = "." + strings.Repeat("\x00", 64<<10)
		}
		// tar.Writer intentionally disallows explicit special headers. Build a
		// regular USTAR header, then set its type and recompute the checksum.
		var record bytes.Buffer
		tw := tar.NewWriter(&record)
		if err := tw.WriteHeader(&tar.Header{Name: "metadata", Mode: 0600, Size: int64(len(payload)), Format: tar.FormatUSTAR}); err != nil {
			t.Fatal(err)
		}
		header := append([]byte(nil), record.Bytes()...)
		header[156] = kind
		copy(header[148:156], "        ")
		var sum int
		for _, b := range header {
			sum += int(b)
		}
		copy(header[148:156], fmt.Sprintf("%06o\x00 ", sum))
		special := append(header, []byte(payload)...)
		special = append(special, make([]byte, (512-len(payload)%512)%512)...)
		for _, records := range []int{1, 256} {
			for _, compression := range []bool{false, true} {
				t.Run(fmt.Sprintf("type=%c/records=%d/gzip=%v", kind, records, compression), func(t *testing.T) {
					data := append(bytes.Repeat(special, records), root.Bytes()...)
					// Confirm this is syntactically valid tar, not a malformed
					// fixture rejected before exercising the metadata budget.
					tr := tar.NewReader(bytes.NewReader(data))
					h, err := tr.Next()
					if err != nil || h.Name != "." || h.PAXRecords[snapshotIDKey] != "id" {
						t.Fatalf("fixture root: %v, %v", h, err)
					}
					if _, err := tr.Next(); err != io.EOF {
						t.Fatalf("fixture end: %v", err)
					}
					if compression {
						var out bytes.Buffer
						gz := gzip.NewWriter(&out)
						if _, err := gz.Write(data); err != nil {
							t.Fatal(err)
						}
						if err := gz.Close(); err != nil {
							t.Fatal(err)
						}
						data = out.Bytes()
					}
					reader := bytes.NewReader(data)
					got, err := validateCompletedArchive(context.Background(), reader, "id", "source", TarLimits{MaxFiles: 1, MaxFileSize: 1, MaxArchiveSize: int64(len(data))})
					if records == 1 {
						if err != nil || got != compression {
							t.Fatalf("valid metadata: compression=%v err=%v", got, err)
						}
					} else {
						if !errors.Is(err, errSnapshotMetadataTooLarge) {
							t.Fatalf("metadata chain: %v", err)
						}
						if reader.Len() == 0 {
							t.Error("drained entire metadata chain")
						}
					}
				})
			}
		}
	}
}

func TestArchiveHeaderReadBound(t *testing.T) {
	reader := bytes.NewReader(make([]byte, 2*maxSnapshotHeaderBytes))
	tail := &archiveTailReader{reader: reader, readingHeader: true, headerRemaining: maxSnapshotHeaderBytes}
	if _, err := io.Copy(io.Discard, tail); !errors.Is(err, errSnapshotMetadataTooLarge) {
		t.Fatalf("header bound: %v", err)
	}
	if tail.bytes != maxSnapshotHeaderBytes || reader.Len() != maxSnapshotHeaderBytes {
		t.Fatalf("header read exceeded budget: bytes=%d remaining=%d", tail.bytes, reader.Len())
	}
}

func TestSnapshotCompletionHeaderBudgetResets(t *testing.T) {
	for _, compression := range []bool{false, true} {
		var archive bytes.Buffer
		payload := bytes.Repeat([]byte("x"), 2*maxSnapshotHeaderBytes)
		if err := writeTarArchive(&archive, compression, TarLimits{}, func(tw *tar.Writer) error {
			if err := tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0700, Format: tar.FormatPAX, PAXRecords: map[string]string{snapshotIDKey: "id", snapshotSourceKey: "source"}}); err != nil {
				return err
			}
			for _, name := range []string{"first", "second", "third"} {
				if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(payload)), Format: tar.FormatPAX, PAXRecords: map[string]string{"comment": strings.Repeat("x", maxSnapshotHeaderBytes/2)}}); err != nil {
					return err
				}
				if _, err := tw.Write(payload); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		got, err := validateCompletedArchive(context.Background(), bytes.NewReader(archive.Bytes()), "id", "source", TarLimits{MaxFiles: 4, MaxFileSize: int64(len(payload)), MaxArchiveSize: int64(archive.Len())})
		if err != nil || got != compression {
			t.Fatalf("per-entry metadata budget or independent payload: compression=%v err=%v", got, err)
		}
	}
}
