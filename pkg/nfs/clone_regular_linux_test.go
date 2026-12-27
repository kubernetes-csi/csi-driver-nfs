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
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func cloneTestPin(t *testing.T, path string) (int, *unix.Stat_t) {
	t.Helper()
	fd, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatal(err)
	}
	return fd, &st
}

func TestCloneRegularSubstitution(t *testing.T) {
	for _, kind := range []string{"missing", "unlinked", "fifo", "symlink", "regular", "device"} {
		t.Run(kind, func(t *testing.T) {
			mount := t.TempDir()
			path := filepath.Join(mount, "source")
			cloneTestWrite(t, path, "original")
			pinned, expected := cloneTestPin(t, path)
			if err := os.Rename(path, filepath.Join(mount, "old")); err != nil {
				t.Fatal(err)
			}
			var err error
			switch kind {
			case "unlinked":
				err = os.Remove(filepath.Join(mount, "old"))
			case "fifo":
				err = unix.Mkfifo(path, 0600)
			case "symlink":
				outside := filepath.Join(t.TempDir(), "sentinel")
				cloneTestWrite(t, outside, "outside")
				err = os.Symlink(outside, path)
			case "regular":
				err = os.WriteFile(path, []byte("replacement"), 0600)
			case "device":
				// Creating devices needs CAP_MKNOD; all other cases are unprivileged.
				err = unix.Mknod(path, unix.S_IFCHR|0600, int(unix.Mkdev(1, 3)))
				if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) || errors.Is(err, unix.EOPNOTSUPP) {
					t.Skipf("device creation unavailable: %v", err)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			// Watch the original directory: reopening a substituted entry would
			// generate IN_OPEN even if its type/identity were rejected afterwards.
			watch, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(watch)
			if _, err := unix.InotifyAddWatch(watch, mount, unix.IN_OPEN); err != nil {
				t.Fatal(err)
			}
			src, opened, err := openCloneRegular(pinned, expected)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			data, err := io.ReadAll(src)
			if err != nil || string(data) != "original" {
				t.Fatalf("pinned contents: %q, %v", data, err)
			}
			if opened.Dev != expected.Dev || opened.Ino != expected.Ino {
				t.Fatal("opened replacement inode")
			}
			if _, err := src.Seek(0, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			dstPath := t.TempDir()
			dst, err := os.Open(dstPath)
			if err != nil {
				t.Fatal(err)
			}
			defer dst.Close()
			if err := cloneRegular(context.Background(), src, dst, "copy", opened); err != nil {
				t.Fatal(err)
			}
			cloneTestRead(t, filepath.Join(dstPath, "copy"), "original")
			buf := make([]byte, 4096)
			n, err := unix.Read(watch, buf)
			if err != nil && !errors.Is(err, unix.EAGAIN) {
				t.Fatal(err)
			}
			// Event names are NUL-terminated and padded. "old" is allowed;
			// "source" must never have been opened.
			if n > 0 && strings.Contains(string(buf[:n]), "source\x00") {
				t.Fatal("opened substituted source pathname")
			}
		})
	}
}

func TestCloneRegularRejectsNonRegularHandlesBeforeOpen(t *testing.T) {
	for _, kind := range []string{"symlink", "fifo", "device", "directory"} {
		t.Run(kind, func(t *testing.T) {
			mount := t.TempDir()
			path := filepath.Join(mount, "source")
			var err error
			switch kind {
			case "symlink":
				cloneTestWrite(t, filepath.Join(mount, "target"), "outside")
				err = os.Symlink("target", path)
			case "fifo":
				err = unix.Mkfifo(path, 0600)
			case "device":
				// O_PATH does not invoke the device's open operation and needs
				// no privilege. Never open /dev/null for I/O in this test.
				path = "/dev/null"
			case "directory":
				err = os.Mkdir(path, 0700)
			}
			if err != nil {
				t.Fatal(err)
			}
			pinned, st := cloneTestPin(t, path)
			if st.Mode&unix.S_IFMT == unix.S_IFREG {
				t.Fatal("test requires a non-regular inode")
			}
			// A bogus expected type must not bypass the actual fstat check.
			st.Mode = unix.S_IFREG | 0600
			done := make(chan error, 1)
			go func() {
				// An absent proc path proves validation happens before even
				// accessing procfs, and therefore before any I/O open.
				f, _, err := openCloneRegularFromProc(pinned, st, filepath.Join(mount, "missing"))
				if f != nil {
					f.Close()
				}
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), "source changed before opening") {
					t.Fatalf("expected pre-open rejection, got %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("non-regular handle blocked open")
			}
		})
	}
}

func TestCloneRegularProcErrors(t *testing.T) {
	mount := t.TempDir()
	path := filepath.Join(mount, "source")
	cloneTestWrite(t, path, "original")
	pinned, expected := cloneTestPin(t, path)
	for _, kind := range []string{"missing", "not-directory", "not-procfs", "missing-fd", "wrong-inode"} {
		t.Run(kind, func(t *testing.T) {
			procPath := t.TempDir()
			var want error
			switch kind {
			case "missing":
				procPath = filepath.Join(procPath, "missing")
				want = unix.ENOENT
			case "not-directory":
				procPath = path
				want = unix.ENOTDIR
			case "not-procfs":
				// This fake fd directory would open a real file if the fs
				// validation were absent. Never trust ordinary symlinks.
				if err := os.Symlink(path, filepath.Join(procPath, strconv.Itoa(pinned))); err != nil {
					t.Fatal(err)
				}
			case "missing-fd":
				procPath = "/proc/self/attr"
				want = unix.ENOENT
			case "wrong-inode":
				procPath = "/proc/self/fdinfo"
				// fdinfo is procfs, but preflight must reject it before
				// trying to reopen the pinned regular source.
				want = unix.ENOTDIR
			}
			f, _, err := openCloneRegularFromProc(pinned, expected, procPath)
			if f != nil {
				f.Close()
				t.Fatal("procfs failure returned a readable file")
			}
			if err == nil || (want != nil && !errors.Is(err, want)) {
				t.Fatalf("expected fail-closed error %v, got %v", want, err)
			}
			if kind == "not-procfs" && !strings.Contains(err.Error(), "require procfs") {
				t.Fatalf("missing filesystem validation: %v", err)
			}
			if (kind == "missing-fd" || kind == "wrong-inode") && !strings.Contains(err.Error(), "procfs descriptor lookup unavailable") {
				t.Fatalf("unsuitable procfs directory was not rejected during preflight: %v", err)
			}
		})
	}
}

// Keep post-open identity checks as defense in depth even though preflight now
// rejects fdinfo. Bypass preflight only in this test to exercise that check.
func TestCloneRegularRejectsReopenedIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source")
	cloneTestWrite(t, path, "original")
	pinned, expected := cloneTestPin(t, path)
	proc, err := unix.Open("/proc/self/fdinfo", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(proc)
	f, _, err := openCloneRegularAt(pinned, expected, proc)
	if f != nil {
		f.Close()
		t.Fatal("mismatched identity returned a readable file")
	}
	if err == nil || !strings.Contains(err.Error(), "source changed while opening") {
		t.Fatalf("missing post-open identity validation: %v", err)
	}
}

func TestCloneRegularRejectsInvalidIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source")
	cloneTestWrite(t, path, "original")
	pinned, st := cloneTestPin(t, path)
	st.Ino++
	f, _, err := openCloneRegular(pinned, st)
	if f != nil {
		f.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "source changed before opening") {
		t.Fatalf("accepted mismatched identity: %v", err)
	}
	if _, _, err := openCloneRegular(-1, st); !errors.Is(err, unix.EBADF) {
		t.Fatalf("invalid fd: %v", err)
	}
}
