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
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// TarLimits bounds snapshot archive packing and extraction.
// A zero or negative value for a field means that limit is not enforced.
type TarLimits struct {
	// MaxArchiveSize is the maximum size of the archive file on disk, in bytes.
	MaxArchiveSize int64
	// MaxFileSize is the maximum uncompressed size of any regular file, in bytes.
	MaxFileSize int64
	// MaxFiles is the maximum number of archive entries, including directories
	// and symlinks.
	MaxFiles int64
}

// hasTraversalComponent reports whether the archive entry name contains a
// literal ".." path component after normalizing backslashes to forward
// slashes. It matches validatePath's segment-based check (see utils.go): only
// entries whose path segments are exactly ".." are rejected, so legitimate
// names such as "report..txt" or "..." are preserved. Backslashes are
// normalized so Windows-style traversal (e.g. "..\\etc\\passwd") is caught
// on Linux too, matching the rationale documented on validatePath.
//
// Placed alongside the tar entry sanitizer (see TarUnpack) rather than in
// utils.go to keep the CodeQL go/zipslip sanitizer visible next to its
// consumer; the check runs immediately after tarReader.Next() before
// tarHeader.Name is passed to filepath.Join.
func hasTraversalComponent(name string) bool {
	normalized := strings.ReplaceAll(name, "\\", "/")
	for _, segment := range strings.Split(normalized, "/") {
		if segment == ".." {
			return true
		}
	}
	return false
}

func (l TarLimits) hasLimits() bool {
	return l.MaxArchiveSize > 0 || l.MaxFileSize > 0 || l.MaxFiles > 0
}

var (
	// ErrArchiveTooLarge is returned when a snapshot archive exceeds MaxArchiveSize.
	ErrArchiveTooLarge = errors.New("snapshot archive exceeds max size")
	// ErrArchiveInvalidType is returned when a snapshot archive path is not a
	// regular file (e.g. FIFO, device, symlink, directory). This is a
	// descriptor-mode validation failure, not a size violation — kept
	// distinct from ErrArchiveTooLarge so operators can tell the two apart
	// without parsing error text, and so callers can react differently
	// (e.g. surface a different Kubernetes Event).
	ErrArchiveInvalidType = errors.New("snapshot archive is not a regular file")
	// ErrFileTooLarge is returned when a file in a snapshot archive exceeds MaxFileSize.
	ErrFileTooLarge = errors.New("snapshot archive contains a file that exceeds max size")
	// ErrTooManyFiles is returned when a snapshot archive exceeds MaxFiles entries.
	ErrTooManyFiles = errors.New("snapshot archive exceeds max file count")
)

// limitedWriter stops writes once limit bytes have been written to the
// underlying archive file (the on-disk .tar / .tar.gz size).
type limitedWriter struct {
	w     io.Writer
	n     int64
	limit int64
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.limit <= 0 {
		return l.w.Write(p)
	}
	remaining := l.limit - l.n
	if remaining <= 0 {
		return 0, fmt.Errorf("%w: wrote %d bytes, max %d", ErrArchiveTooLarge, l.n, l.limit)
	}
	truncated := false
	if int64(len(p)) > remaining {
		p = p[:remaining]
		truncated = true
	}
	n, err := l.w.Write(p)
	l.n += int64(n)
	if err != nil {
		return n, err
	}
	if truncated {
		return n, fmt.Errorf("%w: wrote %d bytes, max %d", ErrArchiveTooLarge, l.n, l.limit)
	}
	return n, nil
}

// tarSkippedOwners counts the extracted entries whose owner could not be
// restored, so that a restore logs one message instead of one per entry.
type tarSkippedOwners struct {
	count    int64
	firstErr error
}

func (s *tarSkippedOwners) add(err error) {
	if s.count == 0 {
		s.firstErr = err
	}
	s.count++
}

// TarPack requires trusted source and destination directory paths. Controller
// callers use packSnapshot with separate mount roots and relative subdirectories.
// The destination must not exist. A failed call may retain its partial output;
// callers must not use it. Only CSI directory publication is atomically visible.
func TarPack(srcDirPath, dstPath string, enableCompression bool, limits TarLimits) error {
	return packArchive(srcDirPath, dstPath, enableCompression, limits)
}

// writeTarArchive closes both format writers before the caller publishes output.
func writeTarArchive(dst io.Writer, compression bool, limits TarLimits, visit func(*tar.Writer) error) (err error) {
	if limits.MaxArchiveSize > 0 {
		dst = &limitedWriter{w: dst, limit: limits.MaxArchiveSize}
	}
	if compression {
		gz := gzip.NewWriter(dst)
		defer func() { err = errors.Join(err, gz.Close()) }()
		dst = gz
	}
	tw := tar.NewWriter(dst)
	defer func() { err = errors.Join(err, tw.Close()) }()
	return visit(tw)
}

// TarUnpack extracts using descriptor-relative traversal on Linux. For controller
// operations, restoreSnapshot takes trusted mount roots separately from the
// relative archive and destination paths. Non-Linux extraction is unsupported.
func TarUnpack(srcPath, dstDirPath string, enableCompression bool, limits TarLimits) error {
	return unpackArchive(srcPath, dstDirPath, enableCompression, limits)
}

// boundedArchiveReader wraps the archive file with an io.LimitReader when a
// positive MaxArchiveSize is configured, otherwise returns the file directly.
// Exposed as a small helper so tests can exercise the exact cap that TarUnpack
// applies without having to stand up a whole tar archive and rely on the
// pre-read checkArchiveFile Stat pass (which would reject a grown file before
// this reader ever runs). A zero limit means "unbounded" and pre-existed the
// hardening.
func boundedArchiveReader(r io.Reader, maxArchiveSize int64) io.Reader {
	if maxArchiveSize <= 0 {
		return r
	}
	return io.LimitReader(r, maxArchiveSize)
}

func checkArchiveSize(path string, limits TarLimits) error {
	if limits.MaxArchiveSize <= 0 {
		return nil
	}
	f, err := openArchiveForRead(path)
	if err != nil {
		return err
	}
	defer func() {
		_ = f.Close()
	}()
	return checkArchiveFile(f, path, limits)
}

func checkArchiveFile(f *os.File, path string, limits TarLimits) error {
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat archive %s: %w", path, err)
	}
	// Reject non-regular files: FIFO / device / symlink / directory. On an
	// attacker-controlled NFS mount the archive path can be replaced between
	// TarPack finish and TarUnpack read; a FIFO would block os.Open forever
	// (or, opened O_NONBLOCK, report EOF and be accepted as an empty archive)
	// and a device / symlink can report Size()==0 which trivially bypasses
	// MaxArchiveSize while still streaming unbounded bytes to the reader.
	// This check runs regardless of MaxArchiveSize — configurations that only
	// set MaxFileSize / MaxFiles still need the descriptor to be a real file.
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: %s (mode=%s)", ErrArchiveInvalidType, path, fi.Mode())
	}
	if limits.MaxArchiveSize > 0 && fi.Size() > limits.MaxArchiveSize {
		return fmt.Errorf("%w: %s is %d bytes, max %d", ErrArchiveTooLarge, path, fi.Size(), limits.MaxArchiveSize)
	}
	return nil
}

// openArchiveForRead opens path for reading with defenses against
// attacker-controlled path replacement. Implementation is platform-specific
// (see tar_unix.go / tar_windows.go). Callers still validate mode/size via
// checkArchiveFile before trusting the returned descriptor.

func closeAndWrapErr(closer io.Closer, errFormat string, a ...any) error {
	if err := closer.Close(); err != nil {
		a = append(a, err)
		return fmt.Errorf(errFormat, a...)
	}
	return nil
}
