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
// retained and an error may leave a partial restore. Pinned directories remain
// the objects being operated on if another client renames them. This does not
// freeze an NFS namespace or protect against a hostile server/same-identity writer.
func restoreSnapshot(ctx context.Context, srcMount, srcSubdir, dstMount, dstSubdir string, snap *nfsSnapshot, limits TarLimits, options cloneOptions) error {
	src, err := openCloneRoot(srcMount, srcSubdir, false)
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
	src, err := openCloneRoot("/", restoreRelativePath(filepath.Dir(srcPath)), false)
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

type restoreDirectory struct {
	file   *os.File
	header *tar.Header
}

type snapshotRestorer struct {
	ctx  context.Context
	proc int
	dirs map[string]*restoreDirectory
	// Only fresh regular inodes produced by this archive may be hardlink targets.
	// Retained descriptors avoid re-resolving a potentially replaced target name.
	files   map[string]*os.File
	skipped tarSkippedOwners
}

func restoreArchiveToRoot(ctx context.Context, archive *os.File, mount, subdir string, compression bool, limits TarLimits, options cloneOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	proc, err := openCloneProc("/proc/self/fd")
	if err != nil {
		return err
	}
	defer unix.Close(proc)
	root, err := openCloneRoot(mount, subdir, true)
	if err != nil {
		return err
	}
	defer root.Close()
	// Restrict the destination before writing, including retries into an existing
	// directory. Its requested mode/owner is installed only after successful restore.
	var original unix.Stat_t
	if err := unix.Fstat(int(root.Fd()), &original); err != nil {
		return err
	}
	if err := root.Chmod(0700); err != nil {
		return err
	}
	r := &snapshotRestorer{ctx: ctx, proc: proc, dirs: map[string]*restoreDirectory{".": {file: root}}, files: make(map[string]*os.File)}
	defer func() {
		for name, d := range r.dirs {
			if name != "." {
				d.file.Close()
			}
		}
		for _, f := range r.files {
			if f != nil {
				f.Close()
			}
		}
	}()
	var reader io.Reader = boundedArchiveReader(archive, limits.MaxArchiveSize)
	if compression {
		gz, err := gzip.NewReader(reader)
		if err != nil {
			return err
		}
		defer gz.Close()
		reader = gz
	}
	tr := tar.NewReader(reader)
	for count := int64(0); ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := tr.Next()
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
	// Children first, on the same handles used during extraction, not names that
	// may now designate a different directory. Implicit parents get mode 0755.
	names := make([]string, 0, len(r.dirs))
	for name := range r.dirs {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool { return len(names[i]) > len(names[j]) })
	for _, name := range names {
		d := r.dirs[name]
		h := d.header
		if h == nil {
			h = &tar.Header{Mode: 0755, Uid: os.Geteuid(), Gid: os.Getegid()}
		}
		if name == "." {
			copy := *h
			h = &copy
			if d.header == nil {
				h.Mode = int64(original.Mode & 07777)
				h.Uid = int(original.Uid)
				h.Gid = int(original.Gid)
			}
			if options.mode != 0 {
				h.Mode = int64(options.mode)
			}
		}
		if err := r.metadata(d.file, h, false); err != nil {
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

// Cache pinned directory handles, including implicit parents, so metadata and
// subsequent entries never switch to an unrelated replacement directory.
func (r *snapshotRestorer) directory(name string) (*os.File, error) {
	name = filepath.Clean(name)
	if d := r.dirs[name]; d != nil {
		return d.file, nil
	}
	parent, err := r.directory(filepath.Dir(name))
	if err != nil {
		return nil, err
	}
	dir, err := openCloneDirMode(int(parent.Fd()), filepath.Base(name), true, 0700)
	if err != nil {
		return nil, err
	}
	if err := dir.Chmod(0700); err != nil {
		dir.Close()
		return nil, err
	}
	r.dirs[name] = &restoreDirectory{file: dir}
	return dir, nil
}

func (r *snapshotRestorer) entry(reader io.Reader, h *tar.Header) error {
	name := filepath.Clean(h.Name)
	if h.Typeflag == tar.TypeDir {
		if _, err := r.directory(name); err != nil {
			return err
		}
		copy := *h
		r.dirs[name].header = &copy
		return nil
	}
	if name == "." {
		return tar.ErrInsecurePath
	}
	parent, err := r.directory(filepath.Dir(name))
	if err != nil {
		return err
	}
	pfd, leaf := int(parent.Fd()), filepath.Base(name)
	tmp := ".csi-restore-" + rand.Text()
	defer cleanupCloneTemp(pfd, tmp)
	var file *os.File
	switch h.Typeflag {
	case tar.TypeReg, tar.TypeRegA:
		fd, err := unix.Openat(pfd, tmp, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
		if err != nil {
			return err
		}
		file = os.NewFile(uintptr(fd), tmp)
		defer func() {
			if file != nil {
				file.Close()
			}
		}()
		if _, err := io.CopyN(file, reader, h.Size); err != nil {
			return err
		}
		// Surface delayed write failures before publication. Keep a duplicate
		// handle for later archive hardlinks, but close the writer as with clone.
		if err := file.Sync(); err != nil {
			return err
		}
		if err := r.metadata(file, h, false); err != nil {
			return err
		}
		retainedFD, err := unix.Dup(int(file.Fd()))
		if err != nil {
			return err
		}
		unix.CloseOnExec(retainedFD)
		retained := os.NewFile(uintptr(retainedFD), tmp)
		if err := file.Close(); err != nil {
			retained.Close()
			return err
		}
		file = retained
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
		// procfs provides a link to the pinned inode without CAP_DAC_READ_SEARCH,
		// unlike linkat(AT_EMPTY_PATH), and never follows an archive pathname.
		if err := unix.Linkat(r.proc, strconv.Itoa(int(target.Fd())), pfd, tmp, unix.AT_SYMLINK_FOLLOW); err != nil {
			return err
		}
		fd, err := unix.Dup(int(target.Fd()))
		if err != nil {
			return err
		}
		unix.CloseOnExec(fd)
		file = os.NewFile(uintptr(fd), tmp)
		defer func() {
			if file != nil {
				file.Close()
			}
		}()
	}
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if err := unix.Renameat(pfd, tmp, pfd, leaf); err != nil {
		return err
	}
	if old := r.files[name]; old != nil {
		old.Close()
		r.files[name] = nil
	}
	if file != nil {
		r.files[name] = file
		file = nil
	}
	return nil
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
		st := &unix.Stat_t{Atim: unix.NsecToTimespec(atime.UnixNano()), Mtim: unix.NsecToTimespec(h.ModTime.UnixNano())}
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
