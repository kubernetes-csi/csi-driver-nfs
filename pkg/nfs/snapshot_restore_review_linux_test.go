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
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// Exercise real owner permission checks, not root's DAC override. This also
// models the permissions available to a root-squashed NFS client.
func TestRestoreReviewPermissions(t *testing.T) {
	const helperEnv = "CSI_NFS_RESTORE_REVIEW_PERMISSIONS_HELPER"
	if os.Getenv(helperEnv) == "1" {
		if os.Geteuid() == 0 {
			t.Fatal("permission regression must not run as root")
		}
		t.Run("search-only-source", testRestoreSearchOnlySource)
		t.Run("unreadable-destination-retry", testRestoreUnreadableDestination)
		t.Run("root-finalized-last", testRestoreRootFinalizedLast)
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestRestoreReviewPermissions$", "-test.v")
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	if os.Geteuid() == 0 {
		dir, err := os.MkdirTemp("", "nfs-restore-permissions-")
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
		executable = filepath.Join(dir, "restore.test")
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
		t.Fatalf("unprivileged restore: %v\n%s", err, output)
	}
}

func testRestoreSearchOnlySource(t *testing.T) {
	for _, compression := range []bool{false, true} {
		for _, api := range []string{"snapshot", "unpack"} {
			t.Run(fmt.Sprintf("%s/gzip=%v", api, compression), func(t *testing.T) {
				src, dst := t.TempDir(), t.TempDir()
				snap := &nfsSnapshot{id: "id", src: "source"}
				archive := filepath.Join(src, snap.archiveName(compression))
				restoreTestArchive(t, archive, compression, &tar.Header{Name: "file", Typeflag: tar.TypeReg, Mode: 0600, Size: 8})
				if err := os.Chmod(src, 0100); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.Chmod(src, 0700); err != nil {
						t.Error(err)
					}
				})
				if _, err := os.ReadDir(src); !os.IsPermission(err) {
					t.Fatalf("source must deny listing, got %v", err)
				}
				var err error
				if api == "snapshot" {
					err = restoreSnapshot(context.Background(), src, ".", dst, "volume", snap, TarLimits{}, cloneOptions{uid: unsetOwner, gid: unsetOwner})
				} else {
					err = TarUnpack(archive, filepath.Join(dst, "volume"), compression, TarLimits{})
				}
				if err != nil {
					t.Fatal(err)
				}
				restoreTestRead(t, filepath.Join(dst, "volume", "file"), "restored")
				info, err := os.Stat(src)
				if err != nil || info.Mode().Perm() != 0100 {
					t.Fatalf("source permissions changed: %v, %v", info, err)
				}
			})
		}
	}
}

func testRestoreUnreadableDestination(t *testing.T) {
	for _, rootMode := range []os.FileMode{0000, 0300} {
		for _, childMode := range []os.FileMode{0000, 0300} {
			for _, explicit := range []bool{false, true} {
				t.Run(fmt.Sprintf("root=%o/child=%o/explicit=%v", rootMode, childMode, explicit), func(t *testing.T) {
					mount := t.TempDir()
					dst := filepath.Join(mount, "dst")
					child := filepath.Join(dst, "child")
					if err := os.MkdirAll(child, 0700); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() {
						if err := os.Chmod(dst, 0700); err != nil {
							t.Error(err)
						}
						if err := os.Chmod(child, 0700); err != nil {
							t.Error(err)
						}
					})
					archive := filepath.Join(mount, "archive")
					var headers []*tar.Header
					if explicit {
						headers = append(headers, &tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: int64(rootMode)}, &tar.Header{Name: "child", Typeflag: tar.TypeDir, Mode: int64(childMode)})
					}
					headers = append(headers, &tar.Header{Name: "child/file", Typeflag: tar.TypeReg, Mode: 0600, Size: 8})
					restoreTestArchive(t, archive, false, headers...)
					if err := os.Chmod(child, childMode); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(dst, rootMode); err != nil {
						t.Fatal(err)
					}
					for retry := 0; retry < 2; retry++ {
						if _, err := os.Open(dst); !os.IsPermission(err) {
							t.Fatalf("destination must deny read, got %v", err)
						}
						if err := TarUnpack(archive, dst, false, TarLimits{}); err != nil {
							t.Fatalf("retry %d: %v", retry, err)
						}
						for _, path := range []string{dst, child} {
							want := rootMode
							if path == child {
								want = childMode
							}
							info, err := os.Stat(path)
							if err != nil || info.Mode().Perm() != want {
								t.Fatalf("%s mode = %v, %v; want %o", path, info, err, want)
							}
							if err := os.Chmod(path, 0700); err != nil {
								t.Fatal(err)
							}
						}
						restoreTestRead(t, filepath.Join(child, "file"), "restored")
						if err := os.Chmod(child, childMode); err != nil {
							t.Fatal(err)
						}
						if err := os.Chmod(dst, rootMode); err != nil {
							t.Fatal(err)
						}
					}
				})
			}
		}
	}
}

func restoreReviewGzip(t *testing.T, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	if _, err := gz.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func restoreReviewRoot(t *testing.T) []byte {
	t.Helper()
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	if err := tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0755, Uid: os.Getuid(), Gid: os.Getgid()}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func restoreReviewMetadata(t *testing.T, kind byte, records int) []byte {
	t.Helper()
	payload := "." + strings.Repeat("\x00", 64<<10)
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
	}
	// tar.Writer rejects explicit special headers. Change a valid USTAR
	// regular header's type and checksum to make a valid hidden record.
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	if err := tw.WriteHeader(&tar.Header{Name: "metadata", Mode: 0600, Size: int64(len(payload)), Format: tar.FormatUSTAR}); err != nil {
		t.Fatal(err)
	}
	header := append([]byte(nil), out.Bytes()...)
	header[156] = kind
	copy(header[148:156], "        ")
	var sum int
	for _, b := range header {
		sum += int(b)
	}
	copy(header[148:156], fmt.Sprintf("%06o\x00 ", sum))
	record := append(header, []byte(payload)...)
	record = append(record, make([]byte, (512-len(payload)%512)%512)...)
	data := append(bytes.Repeat(record, records), restoreReviewRoot(t)...)
	tr := tar.NewReader(bytes.NewReader(data))
	if h, err := tr.Next(); err != nil || h.Name != "." {
		t.Fatalf("invalid metadata fixture: %v, %v", h, err)
	}
	return data
}

func TestRestoreReviewHiddenMetadata(t *testing.T) {
	for _, kind := range []byte{tar.TypeXHeader, tar.TypeGNULongName, tar.TypeGNULongLink} {
		for _, records := range []int{1, 32} {
			for _, compression := range []bool{false, true} {
				t.Run(fmt.Sprintf("type=%c/records=%d/gzip=%v", kind, records, compression), func(t *testing.T) {
					data := restoreReviewMetadata(t, kind, records)
					if compression {
						data = restoreReviewGzip(t, data)
					}
					root := t.TempDir()
					archive := filepath.Join(root, "archive")
					if err := os.WriteFile(archive, data, 0600); err != nil {
						t.Fatal(err)
					}
					err := TarUnpack(archive, filepath.Join(root, "dst"), compression, TarLimits{MaxFiles: 1, MaxFileSize: 1, MaxArchiveSize: int64(len(data))})
					if records == 1 && err != nil {
						t.Fatalf("valid metadata rejected: %v", err)
					}
					if records > 1 && !errors.Is(err, errSnapshotMetadataTooLarge) {
						t.Fatalf("metadata chain: %v, want metadata limit", err)
					}
				})
			}
		}
	}
}

// A deterministic cancellation point: the old path only checked context before
// Next and could finish all hidden records without consulting it again.
type restoreReviewContext struct {
	context.Context
	checks int
}

func (c *restoreReviewContext) Err() error {
	c.checks++
	if c.checks >= 8 {
		return context.Canceled
	}
	return nil
}

func TestRestoreReviewHiddenMetadataCancellation(t *testing.T) {
	root := t.TempDir()
	archive := filepath.Join(root, "archive")
	data := restoreReviewGzip(t, restoreReviewMetadata(t, tar.TypeXHeader, 8))
	if err := os.WriteFile(archive, data, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ctx := &restoreReviewContext{Context: context.Background()}
	err = restoreArchiveToRoot(ctx, f, root, "dst", true, TarLimits{}, cloneOptions{uid: unsetOwner, gid: unsetOwner})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("hidden metadata cancellation: %v", err)
	}
	restoreTestNoTemps(t, filepath.Join(root, "dst"))
}

func TestRestoreReviewGzipFooter(t *testing.T) {
	for _, kind := range []string{"valid", "truncated", "crc", "size", "nonzero", "too-much-padding", "exact-padding-limit", "multistream-truncated"} {
		t.Run(kind, func(t *testing.T) {
			padding := 8192
			if kind == "too-much-padding" {
				padding = maxSnapshotHeaderBytes + 1
			} else if kind == "exact-padding-limit" {
				padding = maxSnapshotHeaderBytes
			}
			raw := append(restoreReviewRoot(t), make([]byte, padding)...)
			if kind == "nonzero" {
				raw[len(raw)-1] = 'x'
			}
			data := restoreReviewGzip(t, raw)
			switch kind {
			case "truncated":
				data = data[:len(data)-8]
			case "crc":
				data[len(data)-8] ^= 1
			case "size":
				data[len(data)-4] ^= 1
			case "multistream-truncated":
				next := restoreReviewGzip(t, make([]byte, 8192))
				data = append(data, next[:len(next)-8]...)
			}
			root := t.TempDir()
			archive, dst := filepath.Join(root, "archive"), filepath.Join(root, "dst")
			if err := os.WriteFile(archive, data, 0600); err != nil {
				t.Fatal(err)
			}
			err := TarUnpack(archive, dst, true, TarLimits{})
			wantSuccess := kind == "valid" || kind == "exact-padding-limit"
			if wantSuccess && err != nil {
				t.Fatalf("valid padded gzip: %v", err)
			}
			if !wantSuccess && err == nil {
				t.Fatal("invalid gzip or trailing padding accepted")
			}
			wantMode := os.FileMode(0700)
			if wantSuccess {
				wantMode = 0755
			}
			info, statErr := os.Stat(dst)
			if statErr != nil || info.Mode().Perm() != wantMode {
				t.Fatalf("directory finalized before stream validation: %v, %v", info, statErr)
			}
			restoreTestNoTemps(t, dst)
		})
	}
}

type restoreReviewPaddingReader struct {
	restoreCancelReader
}

func (r *restoreReviewPaddingReader) Read(p []byte) (int, error) {
	n, err := r.restoreCancelReader.Read(p)
	clear(p[:n])
	return n, err
}

func TestRestoreReviewTailCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reader := &restoreReviewPaddingReader{restoreCancelReader{cancel: cancel}}
	err := validateRestoreTail(&snapshotContextReader{ctx: ctx, reader: reader})
	if !errors.Is(err, context.Canceled) || reader.reads != 1 {
		t.Fatalf("trailing padding cancellation: reads=%d, error=%v", reader.reads, err)
	}
}

// A single PAX name must not create an unbounded implicit-parent chain, even
// when it is the only archive entry and no user-configured limits are enabled.
func TestRestoreReviewDirectoryDepth(t *testing.T) {
	for _, compression := range []bool{false, true} {
		for _, maxFiles := range []int64{0, 1} {
			for _, tc := range []struct {
				name      string
				depth     int
				kind      byte
				wantError bool
			}{
				{"file-at-boundary", 256, tar.TypeReg, false},
				{"directory-at-boundary", 256, tar.TypeDir, false},
				{"file-over-boundary", 257, tar.TypeReg, true},
				{"directory-over-boundary", 257, tar.TypeDir, true},
				{"deep-pax-file", 16384, tar.TypeReg, true},
			} {
				t.Run(fmt.Sprintf("%s/gzip=%v/maxFiles=%d", tc.name, compression, maxFiles), func(t *testing.T) {
					root := t.TempDir()
					archive, dst := filepath.Join(root, "archive"), filepath.Join(root, "dst")
					name := strings.TrimSuffix(strings.Repeat("a/", tc.depth), "/")
					if tc.kind == tar.TypeReg {
						name += "/file"
					}
					restoreTestArchive(t, archive, compression, &tar.Header{Name: name, Typeflag: tc.kind, Mode: 0755, Format: tar.FormatPAX})
					err := TarUnpack(archive, dst, compression, TarLimits{MaxFiles: maxFiles})
					if tc.wantError {
						if err == nil || !strings.Contains(err.Error(), "directory depth exceeds limit") {
							t.Fatalf("restore error = %v, want directory depth limit", err)
						}
						if _, err := os.Stat(filepath.Join(dst, "a")); !os.IsNotExist(err) {
							t.Fatalf("over-depth entry traversed its first parent: %v", err)
						}
					} else if err != nil {
						t.Fatal(err)
					} else if _, err := os.Stat(filepath.Join(dst, name)); err != nil {
						t.Fatal(err)
					}
				})
			}
		}
	}
}

// Repeat to exercise both map iteration orders: "." and "a" have equal length.
func testRestoreRootFinalizedLast(t *testing.T) {
	for _, mode := range []os.FileMode{0000, 0300} {
		for _, compression := range []bool{false, true} {
			t.Run(fmt.Sprintf("mode=%o/gzip=%v", mode, compression), func(t *testing.T) {
				root := t.TempDir()
				archive := filepath.Join(root, "archive")
				restoreTestArchive(t, archive, compression,
					&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: int64(mode)},
					&tar.Header{Name: "a", Typeflag: tar.TypeDir, Mode: 0511},
					&tar.Header{Name: "a/file", Typeflag: tar.TypeReg, Mode: 0600, Size: 8})
				for attempt := 0; attempt < 32; attempt++ {
					dst := filepath.Join(root, fmt.Sprint(attempt))
					err := TarUnpack(archive, dst, compression, TarLimits{})
					info, statErr := os.Stat(dst)
					// Restore traversal permissions even on failure so test cleanup
					// does not mask the original assertion with an EACCES.
					if chmodErr := os.Chmod(dst, 0700); chmodErr != nil {
						t.Fatal(chmodErr)
					}
					childInfo, childErr := os.Stat(filepath.Join(dst, "a"))
					if chmodErr := os.Chmod(filepath.Join(dst, "a"), 0700); chmodErr != nil {
						t.Fatal(chmodErr)
					}
					if err != nil {
						t.Fatalf("attempt %d: %v", attempt, err)
					}
					if statErr != nil || info.Mode().Perm() != mode {
						t.Fatalf("root mode = %v, %v; want %o", info, statErr, mode)
					}
					if childErr != nil || childInfo.Mode().Perm() != 0511 {
						t.Fatalf("child mode = %v, %v; want 0511", childInfo, childErr)
					}
					restoreTestRead(t, filepath.Join(dst, "a/file"), "restored")
				}
			})
		}
	}
}

// Cancel once the first component exists, without timing-dependent goroutines.
// The second component must never be created, and the current fd must close.
func TestRestoreReviewDirectoryCancellation(t *testing.T) {
	root := t.TempDir()
	rootFD, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer rootFD.Close()
	proc, err := openCloneProc("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(proc)
	r := &snapshotRestorer{
		ctx:  &restoreCancelContext{Context: context.Background(), path: filepath.Join(root, "a")},
		proc: proc, root: rootFD, dirs: make(map[string]*restoreDirectory),
	}
	before, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 32; attempt++ {
		dir, err := r.directory("a/b/c")
		if dir != nil {
			dir.Close()
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("directory error = %v, want context.Canceled", err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "a")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "a/b")); !os.IsNotExist(err) {
		t.Fatalf("traversal continued after cancellation: %v", err)
	}
	after, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("directory descriptors leaked: before=%d after=%d", len(before), len(after))
	}
}
