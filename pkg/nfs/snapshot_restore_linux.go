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
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"
)

// Roots are driver-controlled mount paths, never resolved tenant subdirectories.
// Restores merge and atomically replace individual leaves; unrelated entries are
// retained and an error may leave a partial restore. Reopened directories must
// match their recorded identities; replacement fails closed. This does not
// freeze an NFS namespace or protect against a hostile server/same-identity writer.
func restoreSnapshot(ctx context.Context, srcMount, srcSubdir, dstMount, dstSubdir string, snap *nfsSnapshot, limits TarLimits, options cloneOptions) error {
	src, err := openCloneRootWalkFlags(srcMount, srcSubdir, false, nil, nil, unix.O_PATH)
	if err != nil {
		return err
	}
	defer src.Close()
	compression := true
	archive, err := openRestoreArchive(src, snap.archiveName(true), limits)
	if errors.Is(err, os.ErrNotExist) {
		compression = false
		archive, err = openRestoreArchive(src, snap.archiveName(false), limits)
	}
	if err != nil {
		return err
	}
	defer archive.Close()
	return restoreArchiveToRoot(ctx, archive, dstMount, dstSubdir, compression, limits, options)
}

// The generic API has no separate mount root. Walk its absolute paths from /
// rather than promoting a resolved destination or source parent to a trust root.
func unpackArchive(srcPath, dstPath string, compression bool, limits TarLimits) error {
	if hasTraversalComponent(srcPath) || hasTraversalComponent(dstPath) {
		return tar.ErrInsecurePath
	}
	srcPath, err := filepath.Abs(srcPath)
	if err != nil {
		return err
	}
	dstPath, err = filepath.Abs(dstPath)
	if err != nil {
		return err
	}
	src, err := openCloneRootWalkFlags("/", restoreRelativePath(filepath.Dir(srcPath)), false, nil, nil, unix.O_PATH)
	if err != nil {
		return err
	}
	defer src.Close()
	archive, err := openRestoreArchive(src, filepath.Base(srcPath), limits)
	if err != nil {
		return err
	}
	defer archive.Close()
	return restoreArchiveToRoot(context.Background(), archive, "/", restoreRelativePath(dstPath), compression, limits, cloneOptions{uid: unsetOwner, gid: unsetOwner})
}

func restoreRelativePath(absolute string) string {
	relative := strings.TrimPrefix(absolute, "/")
	if relative == "" {
		return "."
	}
	return relative
}

func openRestoreArchive(parent *os.File, name string, limits TarLimits) (*os.File, error) {
	if name == "." || filepath.Base(name) != name || !filepath.IsLocal(name) {
		return nil, tar.ErrInsecurePath
	}
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	if err := checkArchiveFile(f, name, limits); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Bound implicit-parent expansion independently of archive entry limits. Each
// directory retains its full path for identity-checked reopening, so an entry
// otherwise costs quadratic memory in its depth (even with MaxFiles == 1).
// At most 256 prefixes retain at most 256 times the bounded header name bytes.
const maxRestoreDirectoryDepth = 256

type restoreDirectory struct {
	identity unix.Stat_t
	header   *tar.Header
	created  bool
}

// A private hardlink pins each fresh regular inode without retaining an fd.
// Multiple archive names can refer to the same staged inode (hardlink chains).
// Reference counts release superseded inodes as soon as no archive name uses them.
type restoreFile struct {
	name string
	refs int
}

type snapshotRestorer struct {
	ctx       context.Context
	proc      int
	root      *os.File
	stage     *os.File
	stageName string
	dirs      map[string]*restoreDirectory
	files     map[string]*restoreFile
	pins      map[string]bool
	skipped   tarSkippedOwners
}

// Staging lives on the destination filesystem, has mode 0700 and is never an
// archive path. Cleanup only unlinks the entries we created via its retained
// handle; it never recurses through a name in the destination namespace.
func (r *snapshotRestorer) cleanup() error {
	var result error
	for name, active := range r.pins {
		if !active {
			continue
		}
		if err := r.removePin(name); err != nil {
			result = errors.Join(result, err)
		}
	}
	if result != nil {
		return result
	}
	var actual, expected unix.Stat_t
	if err := unix.Fstat(int(r.stage.Fd()), &expected); err != nil {
		return err
	}
	if err := unix.Fstatat(int(r.root.Fd()), r.stageName, &actual, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if !sameCloneDirectory(&actual, &expected) {
		return fmt.Errorf("restore staging directory changed")
	}
	// Only remove an empty directory, never a substituted tree. Same-identity
	// writers and a hostile server are outside the restore trust boundary.
	return unix.Unlinkat(int(r.root.Fd()), r.stageName, unix.AT_REMOVEDIR)
}

func (r *snapshotRestorer) removePin(name string) error {
	if err := unix.Unlinkat(int(r.stage.Fd()), name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	r.pins[name] = false
	return nil
}

func (r *snapshotRestorer) setFile(name string, file *restoreFile) error {
	old := r.files[name]
	if file != nil {
		file.refs++
	}
	r.files[name] = file
	if old != nil {
		old.refs--
		if old.refs == 0 {
			return r.removePin(old.name)
		}
	}
	return nil
}

func restoreArchiveToRoot(ctx context.Context, archive *os.File, mount, subdir string, compression bool, limits TarLimits, options cloneOptions) (result error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	proc, err := openCloneProc("/proc/self/fd")
	if err != nil {
		return err
	}
	defer unix.Close(proc)
	var created bool
	pinned, err := openCloneRootWalkCreated(mount, subdir, true, nil, nil, unix.O_PATH, &created)
	if err != nil {
		return err
	}
	defer pinned.Close()
	// Pin even unreadable directories before recording their original metadata
	// and restricting them. Requested metadata is installed only on success.
	var original unix.Stat_t
	if err := unix.Fstat(int(pinned.Fd()), &original); err != nil {
		return err
	}
	root, err := openPrivateRestoreDir(pinned, proc)
	if err != nil {
		return err
	}
	defer root.Close()
	stageName := ".csi-restore-stage-" + rand.Text()
	if err := unix.Mkdirat(int(root.Fd()), stageName, 0700); err != nil {
		return err
	}
	stage, err := openCloneDir(int(root.Fd()), stageName, false)
	if err != nil {
		// Do not remove an unverified replacement by pathname.
		return err
	}
	defer stage.Close()
	r := &snapshotRestorer{ctx: ctx, proc: proc, root: root, stage: stage, stageName: stageName,
		dirs: map[string]*restoreDirectory{".": {identity: original, created: created}}, files: make(map[string]*restoreFile), pins: make(map[string]bool)}
	cleaned := false
	defer func() {
		if !cleaned {
			result = errors.Join(result, r.cleanup())
		}
	}()
	if err := stage.Chmod(0700); err != nil {
		return err
	}
	var reader io.Reader = &snapshotContextReader{ctx: ctx, reader: boundedArchiveReader(archive, limits.MaxArchiveSize)}
	if compression {
		gz, err := gzip.NewReader(reader)
		if err != nil {
			return err
		}
		defer gz.Close()
		reader = gz
	}
	// gzip can serve many reads from buffered input without consulting archive.
	// Check cancellation on decompressed data too, including hidden metadata.
	reader = &snapshotContextReader{ctx: ctx, reader: reader}
	headers := &archiveTailReader{reader: reader}
	tr := tar.NewReader(headers)
	for count := int64(0); ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Next consumes PAX/GNU records internally. Bound every call separately
		// from file payloads, as in validateCompletedArchive.
		headers.headerRemaining = maxSnapshotHeaderBytes
		headers.readingHeader = true
		h, err := tr.Next()
		headers.readingHeader = false
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if !filepath.IsLocal(h.Name) || hasTraversalComponent(h.Name) {
			return tar.ErrInsecurePath
		}
		count++
		if limits.MaxFiles > 0 && count > limits.MaxFiles {
			return ErrTooManyFiles
		}
		switch h.Typeflag {
		case tar.TypeReg, tar.TypeRegA:
			if h.Size < 0 || (limits.MaxFileSize > 0 && h.Size > limits.MaxFileSize) {
				return ErrFileTooLarge
			}
		case tar.TypeDir, tar.TypeSymlink, tar.TypeLink:
			if h.Size != 0 {
				return fmt.Errorf("non-regular entry %s declares payload", h.Name)
			}
		default:
			return fmt.Errorf("unsupported tar entry %s: type %q", h.Name, h.Typeflag)
		}
		if err := r.entry(tr, h); err != nil {
			return fmt.Errorf("restore %s: %w", h.Name, err)
		}
	}
	// Tar EOF may precede gzip's trailer. Validate it before reporting success
	// or exposing final directory permissions, allowing bounded zero padding
	// produced by external tar tools rather than blindly draining a gzip bomb.
	if err := validateRestoreTail(reader); err != nil {
		return err
	}
	// Remove private pins before root metadata (including its mtime) is applied.
	if err := r.cleanup(); err != nil {
		return err
	}
	cleaned = true
	// Children first, reopening only identity-checked rooted directories.
	// Only newly created implicit directories get default metadata. Preserve
	// existing directories' original mode and ownership unless the archive
	// explicitly supplies their metadata.
	names := make([]string, 0, len(r.dirs))
	for name := range r.dirs {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		// "." ties with one-character children by length but must always be
		// last: final root permissions may prevent reopening any descendant.
		if names[i] == "." || names[j] == "." {
			return names[j] == "." && names[i] != "."
		}
		return len(names[i]) > len(names[j])
	})
	for _, name := range names {
		d := r.dirs[name]
		h := d.header
		if h == nil {
			h = &tar.Header{Mode: 0755, Uid: os.Geteuid(), Gid: os.Getegid()}
			if !d.created {
				h.Mode = int64(d.identity.Mode & 07777)
				h.Uid = int(d.identity.Uid)
				h.Gid = int(d.identity.Gid)
			}
		}
		if name == "." {
			headerCopy := *h
			h = &headerCopy
			if options.mode != 0 {
				h.Mode = int64(options.mode)
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		dir, err := r.directory(name)
		if err != nil {
			return err
		}
		err = r.metadata(dir, h, false)
		dir.Close()
		if err != nil {
			return err
		}
	}
	// Explicit StorageClass owner changes are not best-effort archive ownership.
	if options.uid != unsetOwner || options.gid != unsetOwner {
		if err := root.Chown(options.uid, options.gid); err != nil {
			return err
		}
	}
	if r.skipped.count > 0 {
		klog.Warningf("could not restore owner of %d snapshot entries, first error: %v", r.skipped.count, r.skipped.firstErr)
	}
	return nil
}

// Follow only the verified procfs magic link for a live O_PATH directory fd.
// This lets its owner restore working permissions without first requiring read
// permission or resolving a replaceable destination name (including on retries).
func openPrivateRestoreDir(pinned *os.File, proc int) (*os.File, error) {
	if err := unix.Fchmodat(proc, strconv.Itoa(int(pinned.Fd())), 0700, 0); err != nil {
		return nil, err
	}
	return openCloneDir(int(pinned.Fd()), ".", false)
}

// Permit ordinary tar record padding, but bound decompressed trailing work even
// when the compressed input is tiny. The caller supplies a context-aware reader.
func validateRestoreTail(reader io.Reader) error {
	var buf [32 << 10]byte
	remaining := int64(maxSnapshotHeaderBytes)
	for {
		n, err := reader.Read(buf[:min(int64(len(buf)), remaining+1)])
		if int64(n) > remaining {
			return fmt.Errorf("snapshot tar trailing padding exceeds limit")
		}
		for _, b := range buf[:n] {
			if b != 0 {
				return fmt.Errorf("unexpected data after tar end blocks")
			}
		}
		remaining -= int64(n)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// Walk from the pinned root using at most two transient directory descriptors,
// independent of both tree depth and entry count. A caller owns the returned fd.
// Every previously visited component must still have its recorded identity;
// missing/replaced directories fail instead of redirecting writes or metadata.
// This is not a namespace freeze: an opened directory can still be renamed by
// another client, and device/inode checks do not defend against inode recycling
// by a same-identity writer or an untrustworthy NFS server.
func (r *snapshotRestorer) directory(name string) (*os.File, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	name = filepath.Clean(name)
	// Reject before opening, creating or changing any parent. Check before
	// splitting too, so a hostile name cannot allocate a huge component slice.
	if name != "." && strings.Count(name, string(filepath.Separator))+1 > maxRestoreDirectoryDepth {
		return nil, fmt.Errorf("snapshot directory depth exceeds limit of %d", maxRestoreDirectoryDepth)
	}
	dir, err := openCloneDir(int(r.root.Fd()), ".", false)
	if err != nil {
		return nil, err
	}
	if name == "." {
		return dir, nil
	}
	path := ""
	for _, part := range strings.Split(name, string(filepath.Separator)) {
		// Cancellation cannot interrupt an in-flight NFS syscall, but must
		// stop before starting another component and release the current fd.
		if err := r.ctx.Err(); err != nil {
			dir.Close()
			return nil, err
		}
		path = filepath.Join(path, part)
		known := r.dirs[path]
		var created bool
		next, err := openCloneDirFlagsCreated(int(dir.Fd()), part, known == nil, 0700, unix.O_PATH, &created)
		dir.Close()
		if err != nil {
			return nil, err
		}
		var identity unix.Stat_t
		if err := unix.Fstat(int(next.Fd()), &identity); err != nil {
			next.Close()
			return nil, err
		}
		if known != nil {
			if !sameCloneDirectory(&identity, &known.identity) {
				next.Close()
				return nil, fmt.Errorf("restore directory %q changed identity", path)
			}
		}
		var opened *os.File
		if known == nil {
			opened, err = openPrivateRestoreDir(next, r.proc)
		} else {
			opened, err = openCloneDir(int(next.Fd()), ".", false)
		}
		next.Close()
		if err != nil {
			return nil, err
		}
		if known == nil {
			r.dirs[path] = &restoreDirectory{identity: identity, created: created}
		}
		dir = opened
	}
	return dir, nil
}

func (r *snapshotRestorer) entry(reader io.Reader, h *tar.Header) error {
	name := filepath.Clean(h.Name)
	if name == r.stageName || strings.HasPrefix(name, r.stageName+"/") {
		return fmt.Errorf("archive entry conflicts with restore staging directory")
	}
	if h.Typeflag == tar.TypeDir {
		dir, err := r.directory(name)
		if err != nil {
			return err
		}
		dir.Close()
		headerCopy := *h
		r.dirs[name].header = &headerCopy
		return nil
	}
	if name == "." {
		return tar.ErrInsecurePath
	}
	parent, err := r.directory(filepath.Dir(name))
	if err != nil {
		return err
	}
	defer parent.Close()
	pfd, leaf := int(parent.Fd()), filepath.Base(name)
	tmp := ".csi-restore-" + rand.Text()
	defer cleanupCloneTemp(pfd, tmp)
	var retained *restoreFile
	switch h.Typeflag {
	case tar.TypeReg, tar.TypeRegA:
		pin := "file-" + rand.Text()
		// Create under the restricted destination parent so the inode inherits
		// that directory's default ACL, not the root staging directory's ACL.
		fd, err := unix.Openat(pfd, tmp, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
		if err != nil {
			return err
		}
		file := os.NewFile(uintptr(fd), tmp)
		defer file.Close()
		// Pin the opened inode, never a replaceable temporary pathname. The
		// verified procfs fd link supports unprivileged callers unlike
		// linkat(AT_EMPTY_PATH), which requires CAP_DAC_READ_SEARCH.
		if err := unix.Linkat(r.proc, strconv.Itoa(fd), int(r.stage.Fd()), pin, unix.AT_SYMLINK_FOLLOW); err != nil {
			return err
		}
		retained = &restoreFile{name: pin}
		// Track even unpublished/failed entries so deferred cleanup retries any
		// failed unlink and reports it instead of silently leaking pinned data.
		r.pins[pin] = true
		// Remove the public temporary name before writing or applying metadata.
		// Publication below links only from the private exact-inode pin.
		if err := unix.Unlinkat(pfd, tmp, 0); err != nil {
			return err
		}
		if _, err := io.CopyN(file, &snapshotContextReader{ctx: r.ctx, reader: reader}, h.Size); err != nil {
			return err
		}
		// Surface delayed write/close failures before publishing the fresh inode.
		if err := file.Sync(); err != nil {
			return err
		}
		if err := r.metadata(file, h, false); err != nil {
			return err
		}
		if err := file.Close(); err != nil {
			return err
		}
		if err := unix.Linkat(int(r.stage.Fd()), pin, pfd, tmp, 0); err != nil {
			return err
		}
	case tar.TypeSymlink:
		if err := unix.Symlinkat(h.Linkname, pfd, tmp); err != nil {
			return err
		}
		fd, err := unix.Openat(pfd, tmp, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		symlink := os.NewFile(uintptr(fd), tmp)
		defer symlink.Close()
		info, err := symlink.Stat()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("temporary symlink changed")
		}
		if err := r.metadata(symlink, h, true); err != nil {
			return err
		}
	case tar.TypeLink:
		if !filepath.IsLocal(h.Linkname) || hasTraversalComponent(h.Linkname) {
			return tar.ErrInsecurePath
		}
		target := r.files[filepath.Clean(h.Linkname)]
		if target == nil {
			return fmt.Errorf("hardlink target %q must be an earlier regular archive entry", h.Linkname)
		}
		// The source name is private driver-owned staging, never a destination
		// or archive-controlled pathname. No fd per target or chain is needed.
		if err := unix.Linkat(int(r.stage.Fd()), target.name, pfd, tmp, 0); err != nil {
			return err
		}
		retained = target
	}
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if err := unix.Renameat(pfd, tmp, pfd, leaf); err != nil {
		return err
	}
	return r.setFile(name, retained)
}

func (r *snapshotRestorer) metadata(file *os.File, h *tar.Header, symlink bool) error {
	if symlink {
		info, err := file.Stat()
		if err != nil {
			return err
		}
		if err := tarRestoreOwner(info, h, &r.skipped, func(uid, gid int) error {
			return unix.Fchownat(int(file.Fd()), "", uid, gid, unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW)
		}); err != nil {
			return err
		}
	} else {
		if err := tarRestoreFileOwner(file, h, &r.skipped); err != nil {
			return err
		}
	}
	if !h.ModTime.IsZero() {
		atime := h.AccessTime
		if atime.IsZero() {
			atime = h.ModTime
		}
		accessTime, err := unix.TimeToTimespec(atime)
		if err != nil {
			return fmt.Errorf("converting archive access time: %w", err)
		}
		modTime, err := unix.TimeToTimespec(h.ModTime)
		if err != nil {
			return fmt.Errorf("converting archive modification time: %w", err)
		}
		st := &unix.Stat_t{Atim: accessTime, Mtim: modTime}
		if err := cloneTimes(int(file.Fd()), st, symlink, unix.UtimesNanoAt); err != nil {
			return err
		}
	}
	// Open directory permissions only after all other metadata succeeds.
	if !symlink {
		return unix.Fchmod(int(file.Fd()), uint32(h.Mode)&07777)
	}
	return nil
}
