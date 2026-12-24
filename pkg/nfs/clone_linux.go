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
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"
)

// cloneVolume merges into an existing destination without removing unrelated
// entries. It is not a snapshot or a transaction: concurrent source changes and
// partial copies on failure remain possible. All traversal is relative to open
// directories, with symlink components refused, including the volume roots.
// Mount paths must be driver-controlled. Files are published by rename, never
// by truncating an existing inode (which could have hardlinks elsewhere).
// Unlike cp -a, hardlinks are copied independently and ACLs/xattrs are not
// preserved. Special files are rejected. No old destination data is cleaned up.
func cloneVolume(ctx context.Context, srcMount, srcSubdir, dstMount, dstSubdir string, options cloneOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	src, err := openCloneRoot(srcMount, srcSubdir, false)
	if err != nil {
		return fmt.Errorf("open clone source: %w", err)
	}
	defer src.Close()
	var srcStat unix.Stat_t
	if err := unix.Fstat(int(src.Fd()), &srcStat); err != nil {
		return err
	}
	dst, err := openCloneRootAvoiding(dstMount, dstSubdir, true, &srcStat)
	if err != nil {
		return fmt.Errorf("open clone destination: %w", err)
	}
	defer dst.Close()
	return cloneDirectory(ctx, src, dst, options)
}

func openCloneDir(parent int, name string, create bool) (*os.File, error) {
	if create {
		if err := unix.Mkdirat(parent, name, 0777); err != nil && !errors.Is(err, unix.EEXIST) {
			return nil, err
		}
	}
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func openCloneRoot(mount, subdir string, create bool) (*os.File, error) {
	return openCloneRootAvoiding(mount, subdir, create, nil)
}

// Reject the source root along the destination walk before creating anything
// beneath it. Device/inode identity also works through aliases and mounts that
// share a superblock; lexical path comparisons do not. Separate NFS superblocks
// (for example, with nosharecache) do not necessarily share this identity.
func openCloneRootAvoiding(mount, subdir string, create bool, source *unix.Stat_t) (*os.File, error) {
	// Do not clean away dot-dot before validation. Absolute subdirectories and
	// traversal are never valid even if the final result would be inside mount.
	if subdir == "" || strings.HasPrefix(subdir, "/") {
		return nil, fmt.Errorf("invalid clone subdirectory %q", subdir)
	}
	parts := strings.Split(subdir, "/")
	for _, part := range parts {
		if part == ".." {
			return nil, fmt.Errorf("invalid clone subdirectory %q", subdir)
		}
	}
	dir, err := openCloneDir(unix.AT_FDCWD, mount, false)
	if err != nil {
		return nil, err
	}
	check := func() error {
		if source == nil {
			return nil
		}
		var st unix.Stat_t
		if err := unix.Fstat(int(dir.Fd()), &st); err != nil {
			return err
		}
		if sameCloneDirectory(&st, source) {
			return fmt.Errorf("clone source and destination overlap")
		}
		return nil
	}
	if err := check(); err != nil {
		dir.Close()
		return nil, err
	}
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		next, err := openCloneDir(int(dir.Fd()), part, create)
		dir.Close()
		if err != nil {
			return nil, err
		}
		dir = next
		if err := check(); err != nil {
			dir.Close()
			return nil, err
		}
	}
	return dir, nil
}

func sameCloneDirectory(a, b *unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino
}

func cloneDirectory(ctx context.Context, src, dst *os.File, options cloneOptions) error {
	var dstRoot unix.Stat_t
	if err := unix.Fstat(int(dst.Fd()), &dstRoot); err != nil {
		return err
	}
	return cloneDirectoryAvoiding(ctx, src, dst, options, &dstRoot)
}

// Keep the original destination identity throughout recursion. The destination
// walk may start below the source (e.g. a bind mount of a source descendant),
// so it cannot always see the source root. Never traverse the destination as
// source, even when reached under a different name or mount path. Its root fd
// remains open for the entire copy, keeping this identity pinned.
func cloneDirectoryAvoiding(ctx context.Context, src, dst *os.File, options cloneOptions, dstRoot *unix.Stat_t) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(src.Fd()), &st); err != nil {
		return err
	}
	var dstStat unix.Stat_t
	if err := unix.Fstat(int(dst.Fd()), &dstStat); err != nil {
		return err
	}
	if sameCloneDirectory(&st, &dstStat) || sameCloneDirectory(&st, dstRoot) {
		return fmt.Errorf("clone source and destination overlap")
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		names, err := src.Readdirnames(128)
		if err != nil && err != io.EOF {
			return err
		}
		for _, name := range names {
			if err := cloneEntry(ctx, src, dst, name, dstRoot); err != nil {
				return fmt.Errorf("clone entry %q: %w", name, err)
			}
		}
		if err == io.EOF {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if options.mode != 0 {
		st.Mode = st.Mode&unix.S_IFMT | options.mode&07777
	}
	if options.uid != unsetOwner {
		st.Uid = uint32(options.uid)
	}
	if options.gid != unsetOwner {
		st.Gid = uint32(options.gid)
	}
	return cloneMetadata(dst, &st)
}

func cloneEntry(ctx context.Context, srcDir, dstDir *os.File, name string, dstRoot *unix.Stat_t) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Pin the object before determining its type. O_PATH never opens a device
	// or waits for a FIFO; readlinkat on this fd reads the pinned symlink itself.
	fd, err := unix.Openat(int(srcDir.Fd()), name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		// Check before creating the corresponding destination directory.
		if sameCloneDirectory(&st, dstRoot) {
			return fmt.Errorf("clone source and destination overlap")
		}
		src, err := openCloneDir(fd, ".", false)
		if err != nil {
			return err
		}
		defer src.Close()
		dst, err := openCloneDir(int(dstDir.Fd()), name, true)
		if err != nil {
			return err
		}
		defer dst.Close()
		return cloneDirectoryAvoiding(ctx, src, dst, cloneOptions{uid: unsetOwner, gid: unsetOwner}, dstRoot)
	case unix.S_IFREG:
		// A concurrent replacement must still be a regular file and the same
		// inode we inspected. NONBLOCK makes a substituted FIFO harmless.
		src, opened, err := openCloneRegular(int(srcDir.Fd()), name, &st)
		if err != nil {
			return err
		}
		defer src.Close()
		return cloneRegular(ctx, src, dstDir, name, opened)
	case unix.S_IFLNK:
		return cloneSymlink(ctx, fd, dstDir, name, &st)
	default:
		return fmt.Errorf("unsupported source file type %o", st.Mode&unix.S_IFMT)
	}
}

// openCloneRegular checks the descriptor, not a pathname stat followed by a read.
func openCloneRegular(parent int, name string, expected *unix.Stat_t) (*os.File, *unix.Stat_t, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	src := os.NewFile(uintptr(fd), name)
	var opened unix.Stat_t
	if err := unix.Fstat(fd, &opened); err != nil {
		src.Close()
		return nil, nil, err
	}
	if opened.Mode&unix.S_IFMT != unix.S_IFREG || expected.Dev != opened.Dev || expected.Ino != opened.Ino {
		src.Close()
		return nil, nil, fmt.Errorf("source changed while opening")
	}
	return src, &opened, nil
}

func cloneTempName() string { return ".csi-clone-" + rand.Text() }

func cloneRegular(ctx context.Context, src, dstDir *os.File, name string, st *unix.Stat_t) error {
	tmp := cloneTempName()
	parent := int(dstDir.Fd())
	fd, err := unix.Openat(parent, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	dst := os.NewFile(uintptr(fd), tmp)
	defer dst.Close()
	// Only this temporary directory entry is removed on failure; never recurse
	// or remove a pre-existing destination entry.
	defer cleanupCloneTemp(parent, tmp)
	buf := make([]byte, 128*1024)
	zero := make([]byte, len(buf))
	var size int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			// Seeking over zero blocks preserves holes without requiring NFS
			// SEEK_DATA/SEEK_HOLE support. Truncate below retains a trailing hole.
			if bytes.Equal(buf[:n], zero[:n]) {
				if _, err := dst.Seek(int64(n), io.SeekCurrent); err != nil {
					return err
				}
			} else if _, err := dst.Write(buf[:n]); err != nil {
				return err
			}
			size += int64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	if err := dst.Truncate(size); err != nil {
		return err
	}
	if err := cloneMetadata(dst, st); err != nil {
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return unix.Renameat(parent, tmp, parent, name)
}

// Cleanup is best effort and must not hide the copy error. A successful rename
// has already removed the temporary name, so ENOENT is expected in that case.
func cleanupCloneTemp(parent int, name string) {
	if err := unix.Unlinkat(parent, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		klog.Warningf("remove clone temporary entry: %v", err)
	}
}

func cloneMetadata(dst *os.File, st *unix.Stat_t) error {
	fd := int(dst.Fd())
	var current unix.Stat_t
	if err := unix.Fstat(fd, &current); err != nil {
		return err
	}
	if current.Uid != st.Uid || current.Gid != st.Gid {
		if err := unix.Fchown(fd, int(st.Uid), int(st.Gid)); err != nil {
			return err
		}
	}
	if err := unix.Fchmod(fd, st.Mode&07777); err != nil {
		return err
	}
	return cloneTimes(fd, st, false, unix.UtimesNanoAt)
}

// Linux before 5.8 rejects AT_EMPTY_PATH for utimensat. Regular-file and
// directory fds can instead be reached through the kernel's procfs magic link,
// which refers to the pinned inode even after rename/unlink. Never fall back to
// a volume pathname. Symlink O_PATH fds cannot safely use that technique: on
// old kernels omit only their timestamps, never follow the symlink's target.
func cloneTimes(fd int, st *unix.Stat_t, symlink bool, utimes func(int, string, []unix.Timespec, int) error) error {
	flags := unix.AT_EMPTY_PATH
	if symlink {
		flags |= unix.AT_SYMLINK_NOFOLLOW
	}
	times := []unix.Timespec{st.Atim, st.Mtim}
	err := utimes(fd, "", times, flags)
	if !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EOPNOTSUPP) {
		return err
	}
	if symlink {
		return nil
	}
	proc, err := unix.Open("/proc/self/fd", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(proc)
	var fs unix.Statfs_t
	if err := unix.Fstatfs(proc, &fs); err != nil {
		return err
	}
	if fs.Type != unix.PROC_SUPER_MAGIC {
		return fmt.Errorf("clone timestamps require procfs on this kernel")
	}
	return utimes(proc, strconv.Itoa(fd), times, 0)
}

func cloneSymlink(ctx context.Context, srcFD int, dstDir *os.File, name string, st *unix.Stat_t) error {
	var target string
	for size := 256; ; size *= 2 {
		buf := make([]byte, size)
		n, err := unix.Readlinkat(srcFD, "", buf)
		if err != nil {
			return err
		}
		if n < len(buf) {
			target = string(buf[:n])
			break
		}
	}
	parent := int(dstDir.Fd())
	tmp := cloneTempName()
	if err := unix.Symlinkat(target, parent, tmp); err != nil {
		return err
	}
	defer cleanupCloneTemp(parent, tmp)
	fd, err := unix.Openat(parent, tmp, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var current unix.Stat_t
	if err := unix.Fstat(fd, &current); err != nil {
		return err
	}
	if current.Mode&unix.S_IFMT != unix.S_IFLNK {
		return fmt.Errorf("destination symlink changed")
	}
	if current.Uid != st.Uid || current.Gid != st.Gid {
		if err := unix.Fchownat(fd, "", int(st.Uid), int(st.Gid), unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
	}
	if err := cloneTimes(fd, st, true, unix.UtimesNanoAt); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return unix.Renameat(parent, tmp, parent, name)
}
