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
	"bufio"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// snapshotPacker keeps all pathname lookups relative to pinned directories.
// Hooks are per-operation and only used by deterministic replacement tests.
type snapshotPacker struct {
	ctx         context.Context
	proc        int
	limits      TarLimits
	count       int64
	destination unix.Stat_t
	pax         map[string]string
	afterPin    func(string)
	beforeRead  func(string)
}

func (p *snapshotPacker) entry(tw *tar.Writer, parent *os.File, name, archiveName string, ancestors []unix.Stat_t) (err error) {
	if p.ctx != nil {
		if err := p.ctx.Err(); err != nil {
			return err
		}
	}
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	pinned := os.NewFile(uintptr(fd), name)
	defer pinned.Close()
	if p.afterPin != nil {
		p.afterPin(archiveName)
	}
	info, err := pinned.Stat()
	if err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	mode := info.Mode()
	if !mode.IsRegular() && !mode.IsDir() && mode&os.ModeSymlink == 0 {
		return fmt.Errorf("unsupported source entry %s: mode %s", archiveName, mode)
	}
	p.count++
	if p.limits.MaxFiles > 0 && p.count > p.limits.MaxFiles {
		return ErrTooManyFiles
	}
	if mode.IsRegular() && p.limits.MaxFileSize > 0 && info.Size() > p.limits.MaxFileSize {
		return ErrFileTooLarge
	}
	var link string
	if mode&os.ModeSymlink != 0 {
		for size := 256; ; size *= 2 {
			buf := make([]byte, size)
			n, err := unix.Readlinkat(fd, "", buf)
			if err != nil {
				return err
			}
			if n < len(buf) {
				link = string(buf[:n])
				break
			}
		}
	}
	var file *os.File
	if mode.IsRegular() {
		file, _, err = openCloneRegularAt(fd, &st, p.proc)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, file.Close()) }()
		// Use metadata from the descriptor that supplies the bytes.
		info, err = file.Stat()
		if err != nil {
			return err
		}
		if p.limits.MaxFileSize > 0 && info.Size() > p.limits.MaxFileSize {
			return ErrFileTooLarge
		}
	}
	h, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return err
	}
	h.Name = archiveName
	if archiveName == "." && len(p.pax) != 0 {
		h.PAXRecords = p.pax
		h.Format = tar.FormatPAX
	}
	if err := tw.WriteHeader(h); err != nil {
		return err
	}
	if file != nil {
		if p.beforeRead != nil {
			p.beforeRead(archiveName)
		}
		if _, err := io.CopyN(tw, &snapshotContextReader{ctx: p.ctx, reader: file}, info.Size()); err != nil {
			return fmt.Errorf("pack %s: %w", archiveName, err)
		}
		// Do not read beyond the size in the header, even if the source grows.
		after, err := file.Stat()
		if err != nil {
			return err
		}
		if after.Size() != info.Size() {
			return fmt.Errorf("source size changed while packing %s", archiveName)
		}
	}
	if !mode.IsDir() {
		return nil
	}
	if sameCloneDirectory(&st, &p.destination) {
		return fmt.Errorf("snapshot source and destination overlap")
	}
	for _, ancestor := range ancestors {
		if sameCloneDirectory(&st, &ancestor) {
			return fmt.Errorf("recursive source directory %s", archiveName)
		}
	}
	dir, err := openCloneDir(fd, ".", false)
	if err != nil {
		return err
	}
	defer dir.Close()
	ancestors = append(ancestors, st)
	for {
		batch := 4096
		if p.limits.MaxFiles > 0 {
			// Include one extra name to detect excess work without allocating
			// an entire untrusted directory when a small entry limit is set.
			batch = int(min(p.limits.MaxFiles-p.count, 4095)) + 1
		}
		names, err := dir.Readdirnames(batch)
		if err != nil && err != io.EOF {
			return err
		}
		if p.limits.MaxFiles > 0 && int64(len(names)) > p.limits.MaxFiles-p.count {
			return ErrTooManyFiles
		}
		sort.Strings(names)
		for _, child := range names {
			if err := p.entry(tw, dir, child, path.Join(archiveName, child), ancestors); err != nil {
				return err
			}
		}
		if err == io.EOF {
			break
		}
	}

	return nil
}

type snapshotContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r *snapshotContextReader) Read(b []byte) (int, error) {
	if r.ctx != nil {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
	}
	return r.reader.Read(b)
}

// A staging parent is private to the driver identity. Its public name is
// deliberately never removed: the export parent may allow replacing that name.
// Only entries inside the pinned private directory are cleaned up.
type archiveStage struct {
	dir       *os.File
	output    *os.File
	file      *os.File
	leaf      string
	candidate string
	published bool
}

func newArchiveStage(parent *os.File, leaf string) (*archiveStage, error) {
	if leaf == "" || leaf == "." || leaf == ".." || filepath.Base(leaf) != leaf {
		return nil, fmt.Errorf("invalid archive name")
	}
	name := ".csi-snapshot-stage-" + rand.Text()
	if err := unix.Mkdirat(int(parent.Fd()), name, 0700); err != nil {
		return nil, err
	}
	dir, err := openCloneDir(int(parent.Fd()), name, false)
	if err != nil {
		return nil, err
	}
	stage := &archiveStage{dir: dir, leaf: leaf, candidate: "snapshot"}
	var st unix.Stat_t
	if err = unix.Fstat(int(dir.Fd()), &st); err != nil {
		stage.cleanup()
		return nil, err
	}
	// The server must preserve private staging permissions. Same-identity or
	// privileged server edits are outside this filesystem containment contract.
	if st.Mode&0077 != 0 {
		stage.cleanup()
		return nil, fmt.Errorf("staging directory is not private")
	}
	if err = unix.Mkdirat(int(dir.Fd()), "snapshot", 0700); err != nil {
		stage.cleanup()
		return nil, err
	}
	stage.output, err = openCloneDir(int(dir.Fd()), "snapshot", false)
	if err != nil {
		stage.cleanup()
		return nil, err
	}
	fd, err := unix.Openat(int(stage.output.Fd()), leaf, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		stage.cleanup()
		return nil, err
	}
	stage.file = os.NewFile(uintptr(fd), leaf)
	var file unix.Stat_t
	if err = unix.Fstat(fd, &file); err != nil || file.Uid != st.Uid {
		stage.cleanup()
		return nil, fmt.Errorf("staging ownership mismatch: %v", err)
	}
	return stage, nil
}

func (s *archiveStage) cleanup() {
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	if s.output != nil {
		if !s.published {
			_ = unix.Unlinkat(int(s.output.Fd()), s.leaf, 0)
		}
		_ = s.output.Close()
	}
	if s.dir != nil {
		if !s.published {
			_ = unix.Unlinkat(int(s.dir.Fd()), s.candidate, unix.AT_REMOVEDIR)
		}
		_ = s.dir.Close()
	}
}

// reclaimUnpublished claims an attached losing candidate by an additional
// atomic rename INSIDE the pinned private outer stage. Merely stat'ing its old
// name (or interpreting ENOTEMPTY) is insufficient after an ambiguous NFS reply:
// lookups may be cached. A successful claim proves the directory is still here,
// not published: directories cannot have two parent links. We additionally
// verify the claimed inode matches our pinned candidate. Any ambiguous claim or
// identity failure retains all data. Same-identity/server mutation is excluded
// by the private-stage contract, just as during initial publication.
func (s *archiveStage) reclaimUnpublished(rename func(int, string, int, string) error) {
	claim := "discard-" + rand.Text()
	if err := rename(int(s.dir.Fd()), "snapshot", int(s.dir.Fd()), claim); err != nil {
		return
	}
	var claimed, candidate unix.Stat_t
	if err := unix.Fstatat(int(s.dir.Fd()), claim, &claimed, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return
	}
	if err := unix.Fstat(int(s.output.Fd()), &candidate); err != nil {
		return
	}
	if claimed.Mode&unix.S_IFMT != unix.S_IFDIR || !sameCloneDirectory(&claimed, &candidate) {
		return
	}
	s.candidate = claim
	s.published = false
}

func finishArchive(file *os.File) (int64, error) {
	info, statErr := file.Stat()
	err := errors.Join(statErr, file.Sync(), file.Close())
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func openPackRoots(srcMount, srcSubdir, dstMount, dstSubdir string, limits TarLimits) (proc int, src, dst *os.File, p *snapshotPacker, err error) {
	proc, err = openCloneProc("/proc/self/fd")
	if err != nil {
		return
	}
	defer func() {
		if err != nil {
			unix.Close(proc)
			if src != nil {
				src.Close()
			}
			if dst != nil {
				dst.Close()
			}
		}
	}()
	src, err = openCloneRoot(srcMount, srcSubdir, false)
	if err != nil {
		return
	}
	var source unix.Stat_t
	if err = unix.Fstat(int(src.Fd()), &source); err != nil {
		return
	}
	dst, err = openCloneRootWalkFlags(dstMount, dstSubdir, true, &source, nil, unix.O_PATH)
	if err != nil {
		return
	}
	p = &snapshotPacker{proc: proc, limits: limits}
	err = unix.Fstat(int(dst.Fd()), &p.destination)
	return
}

func packArchive(srcPath, dstPath string, compression bool, limits TarLimits) error {
	srcPath, err := filepath.Abs(srcPath)
	if err != nil {
		return err
	}
	dstPath, err = filepath.Abs(dstPath)
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(srcPath, filepath.Dir(dstPath)); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
		return fmt.Errorf("destination cannot be under source directory")
	}
	parent, leaf := filepath.Dir(dstPath), filepath.Base(dstPath)
	proc, src, dst, p, err := openPackRoots(srcPath, ".", parent, ".", limits)
	if err != nil {
		return err
	}
	defer unix.Close(proc)
	defer src.Close()
	defer dst.Close()
	// The generic file API reserves an exclusive fresh inode. It cannot publish
	// atomically without hardlinks; a failed call leaves an incomplete file, and
	// never deletes a potentially replaced name. CSI uses directory publication.
	fd, err := unix.Openat(int(dst.Fd()), leaf, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		if errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("%w: destination exists: %v", ErrArchiveInvalidType, err)
		}
		return err
	}
	file := os.NewFile(uintptr(fd), leaf)
	err = writeTarArchive(file, compression, limits, func(tw *tar.Writer) error { return p.entry(tw, src, ".", ".", nil) })
	if err != nil {
		return errors.Join(err, file.Close())
	}
	_, err = finishArchive(file)
	return err
}

func packSnapshot(srcMount, srcSubdir, dstMount, dstSubdir string, snap *nfsSnapshot, sourceID string, compression bool, limits TarLimits) (snapshotMetadata, error) {
	return packSnapshotContext(context.Background(), srcMount, srcSubdir, dstMount, dstSubdir, snap, sourceID, compression, limits)
}

func packSnapshotContext(ctx context.Context, srcMount, srcSubdir, dstMount, dstSubdir string, snap *nfsSnapshot, sourceID string, compression bool, limits TarLimits) (snapshotMetadata, error) {
	if err := ctx.Err(); err != nil {
		return snapshotMetadata{}, err
	}
	clean := filepath.Clean(dstSubdir)
	if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return snapshotMetadata{}, fmt.Errorf("invalid snapshot directory")
	}
	parent, leaf := filepath.Dir(clean), filepath.Base(clean)
	proc, src, dst, p, err := openPackRoots(srcMount, srcSubdir, dstMount, parent, limits)
	if err != nil {
		return snapshotMetadata{}, err
	}
	defer unix.Close(proc)
	defer src.Close()
	defer dst.Close()
	if size, err := snapshotAt(ctx, proc, dst, leaf, snap, sourceID, limits); !errors.Is(err, os.ErrNotExist) {
		return size, err
	}
	p.pax = map[string]string{snapshotIDKey: snap.id, snapshotSourceKey: sourceID}
	p.ctx = ctx
	stage, err := newArchiveStage(dst, snap.archiveName(compression))
	if err != nil {
		return snapshotMetadata{}, err
	}
	defer stage.cleanup()
	if err := writeTarArchive(stage.file, compression, limits, func(tw *tar.Writer) error { return p.entry(tw, src, ".", ".", nil) }); err != nil {
		return snapshotMetadata{}, err
	}
	_, err = finishArchive(stage.file)
	stage.file = nil
	if err != nil {
		return snapshotMetadata{}, err
	}
	if err := ctx.Err(); err != nil {
		return snapshotMetadata{}, err
	}
	return stage.publish(ctx, proc, dst, leaf, snap, sourceID, limits, unix.Renameat)
}

// rename is injected per operation only for deterministic lost-reply tests.
func (s *archiveStage) publish(ctx context.Context, proc int, dst *os.File, leaf string, snap *nfsSnapshot, sourceID string, limits TarLimits, rename func(int, string, int, string) error) (snapshotMetadata, error) {
	// A completed nonempty directory cannot replace a nonempty destination.
	// On any attempted rename, the candidate fd might now be published: do not
	// remove its contents even after an ambiguous NFS error or validation failure.
	s.published = true
	err := rename(int(s.dir.Fd()), "snapshot", int(dst.Fd()), leaf)
	// Only try reclaiming ordinary collisions, never successful or ambiguous
	// publication results. The additional atomic claim—not the errno—is proof.
	if (errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST)) && ctx.Err() == nil {
		s.reclaimUnpublished(unix.Renameat)
	}
	existing, checkErr := snapshotAt(ctx, proc, dst, leaf, snap, sourceID, limits)
	if checkErr == nil {
		return existing, nil
	}
	if errors.Is(checkErr, context.Canceled) || errors.Is(checkErr, context.DeadlineExceeded) || errors.Is(checkErr, errSnapshotConflict) || err == nil {
		return snapshotMetadata{}, checkErr
	}
	return snapshotMetadata{}, err
}

func snapshotAt(ctx context.Context, proc int, parent *os.File, leaf string, snap *nfsSnapshot, sourceID string, limits TarLimits) (snapshotMetadata, error) {
	if err := ctx.Err(); err != nil {
		return snapshotMetadata{}, err
	}
	dir, err := openCloneDir(int(parent.Fd()), leaf, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return snapshotMetadata{}, err
		}
		if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
			return snapshotMetadata{}, fmt.Errorf("%w: snapshot directory: %w", errSnapshotConflict, err)
		}
		return snapshotMetadata{}, err
	}
	defer dir.Close()
	return completedSnapshot(ctx, proc, dir, snap, sourceID, limits)
}

func completedSnapshot(ctx context.Context, proc int, dst *os.File, snap *nfsSnapshot, sourceID string, limits TarLimits) (snapshotMetadata, error) {
	if err := ctx.Err(); err != nil {
		return snapshotMetadata{}, err
	}
	// No marker is trusted as provenance. Require exactly the expected archive,
	// then validate its pinned regular inode, complete format and request identity.
	names, err := dst.Readdirnames(2)
	if err != nil && err != io.EOF {
		return snapshotMetadata{}, err
	}
	if len(names) == 0 {
		return snapshotMetadata{}, os.ErrNotExist
	}
	if len(names) != 1 || (names[0] != snap.archiveName(false) && names[0] != snap.archiveName(true)) {
		return snapshotMetadata{}, fmt.Errorf("%w: unexpected snapshot entries", errSnapshotConflict)
	}
	pin, err := unix.Openat(int(dst.Fd()), names[0], unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return snapshotMetadata{}, err
	}
	defer unix.Close(pin)
	var st unix.Stat_t
	if err := unix.Fstat(pin, &st); err != nil {
		return snapshotMetadata{}, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return snapshotMetadata{}, fmt.Errorf("%w: archive is not regular", errSnapshotConflict)
	}
	if limits.MaxArchiveSize > 0 && st.Size > limits.MaxArchiveSize {
		return snapshotMetadata{}, ErrArchiveTooLarge
	}
	file, _, err := openCloneRegularAt(pin, &st, proc)
	if err != nil {
		return snapshotMetadata{}, err
	}
	defer file.Close()
	compression, err := validateSnapshotArchive(ctx, file, snap.id, sourceID, limits)
	if err != nil {
		return snapshotMetadata{}, err
	}
	var after, visible unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &after); err != nil {
		return snapshotMetadata{}, err
	}
	if st.Size != after.Size || st.Mtim != after.Mtim {
		return snapshotMetadata{}, fmt.Errorf("%w: archive changed while validating", errSnapshotConflict)
	}
	if err := unix.Fstatat(int(dst.Fd()), names[0], &visible, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return snapshotMetadata{}, err
	}
	if visible.Mode&unix.S_IFMT != unix.S_IFREG || !sameCloneDirectory(&st, &visible) {
		return snapshotMetadata{}, fmt.Errorf("%w: archive replaced while validating", errSnapshotConflict)
	}
	if names[0] != snap.archiveName(compression) {
		return snapshotMetadata{}, fmt.Errorf("%w: archive format differs from name", errSnapshotConflict)
	}
	// The final write time belongs to the validated archive inode, survives
	// directory publication and controller restarts, and is unchanged by reads.
	return snapshotMetadata{size: st.Size, creationTime: time.Unix(st.Mtim.Unix())}, nil
}

// validateSnapshotArchive distinguishes invalid contents from unavailable storage.
func validateSnapshotArchive(ctx context.Context, file io.Reader, snapshotID, sourceID string, limits TarLimits) (bool, error) {
	compression, err := validateCompletedArchive(ctx, file, snapshotID, sourceID, limits)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return false, pathErr
		}
		return false, fmt.Errorf("%w: %w", errSnapshotConflict, err)
	}
	return compression, nil
}

func validateCompletedArchive(ctx context.Context, file io.Reader, snapshotID, sourceID string, limits TarLimits) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	br := bufio.NewReader(&snapshotContextReader{ctx: ctx, reader: boundedArchiveReader(file, limits.MaxArchiveSize)})
	magic, err := br.Peek(2)
	if err != nil {
		return false, err
	}
	compression := magic[0] == 0x1f && magic[1] == 0x8b
	var reader io.Reader = br
	if compression {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return false, err
		}
		defer gz.Close()
		reader = gz
	}
	tail := &archiveTailReader{reader: &snapshotContextReader{ctx: ctx, reader: reader}}
	tr := tar.NewReader(tail)
	var count int64
	for {
		before := tail.bytes
		// Next consumes PAX/GNU records internally, so returned-header limits
		// alone do not bound compressed metadata chains. Cap decompressed
		// bytes during each Next call, including padding from the prior entry.
		tail.headerRemaining = maxSnapshotHeaderBytes
		tail.readingHeader = true
		h, err := tr.Next()
		tail.readingHeader = false
		if err == io.EOF {
			if tail.bytes-before < 1024 {
				return false, fmt.Errorf("incomplete tar end blocks")
			}
			break
		}
		if err != nil {
			return false, err
		}
		count++
		if count == 1 && (h.Name != "." || h.Typeflag != tar.TypeDir || h.PAXRecords[snapshotIDKey] != snapshotID || h.PAXRecords[snapshotSourceKey] != sourceID) {
			return false, fmt.Errorf("request identity does not match")
		}
		if limits.MaxFiles > 0 && count > limits.MaxFiles {
			return false, ErrTooManyFiles
		}
		if limits.MaxFileSize > 0 && h.Size > limits.MaxFileSize {
			return false, ErrFileTooLarge
		}
		if _, err := io.Copy(io.Discard, tr); err != nil {
			return false, err
		}
	}
	// Probe for EOF to verify gzip's footer without accepting extra tar padding.
	tail.trailing = true
	if _, err := io.Copy(io.Discard, tail); err != nil {
		return false, err
	}
	if count == 0 || tail.zeros < 1024 {
		return false, fmt.Errorf("incomplete tar end blocks")
	}
	return compression, ctx.Err()
}

// Snapshot headers need only filesystem names and the request identity. Allow
// up to 1 MiB of headers/extended metadata per entry, independently of payload
// limits; applying MaxFileSize here would reject valid tiny-file snapshots.
const maxSnapshotHeaderBytes = 1 << 20

var errSnapshotMetadataTooLarge = errors.New("snapshot tar metadata exceeds per-entry limit")

type archiveTailReader struct {
	reader          io.Reader
	zeros           int
	bytes           int64
	trailing        bool
	readingHeader   bool
	headerRemaining int64
}

func (r *archiveTailReader) Read(p []byte) (int, error) {
	if r.readingHeader {
		if r.headerRemaining == 0 {
			return 0, errSnapshotMetadataTooLarge
		}
		if int64(len(p)) > r.headerRemaining {
			p = p[:r.headerRemaining]
		}
	}
	if r.trailing && len(p) > 1 {
		p = p[:1]
	}
	n, err := r.reader.Read(p)
	r.bytes += int64(n)
	if r.readingHeader {
		r.headerRemaining -= int64(n)
	}
	if r.trailing && n > 0 {
		return n, fmt.Errorf("unexpected data after tar end blocks")
	}
	for _, b := range p[:n] {
		if b != 0 {
			r.zeros = 0
		} else if r.zeros < 1024 {
			r.zeros++
		}
	}
	return n, err
}

// A ready retry needs only the snapshot export, not a new source mount.
func existingSnapshot(ctx context.Context, dstMount, dstSubdir string, snap *nfsSnapshot, sourceID string, limits TarLimits) (snapshotMetadata, error) {
	if err := ctx.Err(); err != nil {
		return snapshotMetadata{}, err
	}
	proc, err := openCloneProc("/proc/self/fd")
	if err != nil {
		return snapshotMetadata{}, err
	}
	defer unix.Close(proc)
	dst, err := openCloneRoot(dstMount, dstSubdir, false)
	if err != nil {
		// A non-directory component inside the snapshot path is a collision,
		// not a missing snapshot. Do not classify a broken mount as a conflict.
		if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
			mount, mountErr := openCloneDirFlags(unix.AT_FDCWD, dstMount, false, 0, unix.O_PATH)
			if mountErr == nil {
				mount.Close()
				return snapshotMetadata{}, fmt.Errorf("%w: snapshot path is not a directory: %w", errSnapshotConflict, err)
			}
		}
		return snapshotMetadata{}, err
	}
	defer dst.Close()
	return completedSnapshot(ctx, proc, dst, snap, sourceID, limits)
}
