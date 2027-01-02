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
	"encoding/binary"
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
// POSIX access/default ACLs are preserved; other xattrs and hardlink identity
// are not. Symlink timestamps are omitted on kernels lacking AT_EMPTY_PATH
// timestamp support. Every clone requires /proc/self/fd on procfs, verified before destination
// creation or permission changes and retained for regular-file reopening.
// Special files are rejected. No old destination data is cleaned up.
func cloneVolume(ctx context.Context, srcMount, srcSubdir, dstMount, dstSubdir string, options cloneOptions) error {
	return cloneVolumeFromProc(ctx, srcMount, srcSubdir, dstMount, dstSubdir, options, "/proc/self/fd")
}

func cloneVolumeFromProc(ctx context.Context, srcMount, srcSubdir, dstMount, dstSubdir string, options cloneOptions, procPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	proc, err := openCloneProc(procPath)
	if err != nil {
		return fmt.Errorf("preflight clone procfs: %w", err)
	}
	defer unix.Close(proc)
	var sourceAncestors []*os.File
	defer func() {
		for _, ancestor := range sourceAncestors {
			ancestor.Close()
		}
	}()
	src, err := openCloneRootWalk(srcMount, srcSubdir, false, nil, &sourceAncestors)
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
	// Keep source ancestors pinned until copying finishes so their inode
	// identities cannot be recycled. Carry their identities through recursion:
	// a destination child can alias an ancestor even when the roots are disjoint.
	ancestorStats := make([]unix.Stat_t, 0, len(sourceAncestors))
	for _, ancestor := range sourceAncestors {
		var st unix.Stat_t
		if err := unix.Fstat(int(ancestor.Fd()), &st); err != nil {
			return err
		}
		ancestorStats = append(ancestorStats, st)
	}
	return cloneDirectoryFromProc(ctx, src, dst, options, proc, ancestorStats...)
}

func openCloneDir(parent int, name string, create bool) (*os.File, error) {
	return openCloneDirMode(parent, name, create, 0777)
}

func openCloneDirMode(parent int, name string, create bool, mode uint32) (*os.File, error) {
	return openCloneDirFlags(parent, name, create, mode, unix.O_RDONLY)
}

func openCloneDirFlags(parent int, name string, create bool, mode uint32, flags int) (*os.File, error) {
	return openCloneDirFlagsCreated(parent, name, create, mode, flags, nil)
}

// created reports the mkdir result, not a separate pathname existence check.
func openCloneDirFlagsCreated(parent int, name string, create bool, mode uint32, flags int, created *bool) (*os.File, error) {
	if created != nil {
		*created = false
	}
	if create {
		err := unix.Mkdirat(parent, name, mode)
		if err != nil && !errors.Is(err, unix.EEXIST) {
			return nil, err
		}
		if created != nil {
			*created = err == nil
		}
	}
	fd, err := unix.Openat(parent, name, flags|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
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
	return openCloneRootWalk(mount, subdir, create, source, nil)
}

// ancestors, when supplied, owns each traversed ancestor descriptor, including
// on error. Only ancestors within the trusted mount are collected: never walk
// upwards through ".." beyond that confinement boundary.
func openCloneRootWalk(mount, subdir string, create bool, source *unix.Stat_t, ancestors *[]*os.File) (*os.File, error) {
	return openCloneRootWalkFlags(mount, subdir, create, source, ancestors, unix.O_RDONLY)
}

// Publication parents need only write/search access; traversal roots still need
// readable descriptors for enumeration, ACLs, and metadata operations.
func openCloneRootWalkFlags(mount, subdir string, create bool, source *unix.Stat_t, ancestors *[]*os.File, flags int) (*os.File, error) {
	return openCloneRootWalkCreated(mount, subdir, create, source, ancestors, flags, nil)
}

func openCloneRootWalkCreated(mount, subdir string, create bool, source *unix.Stat_t, ancestors *[]*os.File, flags int, created *bool) (*os.File, error) {
	if created != nil {
		*created = false
	}
	// Do not clean away dot-dot before validation. Absolute subdirectories and
	// traversal are never valid even if the final result would be inside mount.
	if subdir == "" || strings.HasPrefix(subdir, "/") {
		return nil, fmt.Errorf("invalid clone subdirectory %q", subdir)
	}
	var parts []string
	for _, part := range strings.Split(subdir, "/") {
		if part == ".." {
			return nil, fmt.Errorf("invalid clone subdirectory %q", subdir)
		}
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	// Traversal needs search permission, not permission to list the export.
	// Keep O_PATH ancestors; obtain a normal fd only for the volume root,
	// whose enumeration/ACL and metadata operations require one.
	dir, err := openCloneDirFlags(unix.AT_FDCWD, mount, false, 0, unix.O_PATH)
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
	for i, part := range parts {
		mode := uint32(0777)
		if i == len(parts)-1 {
			// The volume root is private from creation, even under a default ACL.
			// Generated parents must remain traversable for other volumes.
			mode = 0700
		}
		var rootCreated *bool
		if i == len(parts)-1 {
			rootCreated = created
		}
		next, err := openCloneDirFlagsCreated(int(dir.Fd()), part, create, mode, unix.O_PATH, rootCreated)
		if ancestors != nil {
			*ancestors = append(*ancestors, dir)
		} else {
			dir.Close()
		}
		if err != nil {
			return nil, err
		}
		dir = next
		if err := check(); err != nil {
			dir.Close()
			return nil, err
		}
	}
	if flags == unix.O_PATH {
		return dir, nil
	}
	// Reopen the pinned directory itself, never its replaceable pathname.
	// fchmod and the fd-based ACL calls do not work on an O_PATH handle.
	root, err := openCloneDir(int(dir.Fd()), ".", false)
	dir.Close()
	return root, err
}

func sameCloneDirectory(a, b *unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino
}

func cloneDirectory(ctx context.Context, src, dst *os.File, options cloneOptions, sourceAncestors ...unix.Stat_t) error {
	proc, err := openCloneProc("/proc/self/fd")
	if err != nil {
		return err
	}
	defer unix.Close(proc)
	return cloneDirectoryFromProc(ctx, src, dst, options, proc, sourceAncestors...)
}

func cloneDirectoryFromProc(ctx context.Context, src, dst *os.File, options cloneOptions, proc int, sourceAncestors ...unix.Stat_t) error {
	var dstRoot unix.Stat_t
	if err := unix.Fstat(int(dst.Fd()), &dstRoot); err != nil {
		return err
	}
	var srcRoot unix.Stat_t
	if err := unix.Fstat(int(src.Fd()), &srcRoot); err != nil {
		return err
	}
	if sameCloneDirectory(&srcRoot, &dstRoot) {
		return fmt.Errorf("clone source and destination overlap")
	}
	for _, ancestor := range sourceAncestors {
		if sameCloneDirectory(&ancestor, &dstRoot) {
			return fmt.Errorf("clone source and destination overlap")
		}
	}
	// Restrict existing roots too, before publishing any entries. chmod masks
	// named ACL entries as well. On failure, keep the root private; the final
	// owner, ACL and mode are applied only after every entry has succeeded.
	if err := unix.Fchmod(int(dst.Fd()), 0700); err != nil {
		return err
	}
	return cloneDirectoryAvoiding(ctx, src, dst, options, proc, &dstRoot, sourceAncestors)
}

// Keep the original destination identity throughout recursion. The destination
// walk may start below the source (e.g. a bind mount of a source descendant),
// so it cannot always see the source root. Never traverse the destination as
// source, even when reached under a different name or mount path. Its root fd
// remains open for the entire copy, keeping this identity pinned. Also retain
// the source ancestor chain (including the export walk) and reject destination
// directories aliasing it before copying or applying metadata. Each recursive
// caller keeps its source fd open until its descendants have finished.
func cloneDirectoryAvoiding(ctx context.Context, src, dst *os.File, options cloneOptions, proc int, dstRoot *unix.Stat_t, sourceAncestors []unix.Stat_t) error {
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
	for _, ancestor := range sourceAncestors {
		if sameCloneDirectory(&ancestor, &dstStat) {
			return fmt.Errorf("clone source and destination overlap")
		}
	}
	sourceAncestors = append(sourceAncestors, st)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		names, err := src.Readdirnames(128)
		if err != nil && err != io.EOF {
			return err
		}
		for _, name := range names {
			if err := cloneEntry(ctx, src, dst, name, proc, dstRoot, sourceAncestors); err != nil {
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
	return cloneMetadataFrom(src, dst, &st)
}

func cloneEntry(ctx context.Context, srcDir, dstDir *os.File, name string, proc int, dstRoot *unix.Stat_t, sourceAncestors []unix.Stat_t) error {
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
		return cloneDirectoryAvoiding(ctx, src, dst, cloneOptions{uid: unsetOwner, gid: unsetOwner}, proc, dstRoot, sourceAncestors)
	case unix.S_IFREG:
		// Reopen the pinned inode, never the replaceable directory entry:
		// even a nonblocking open of a substituted device can have side effects.
		src, opened, err := openCloneRegularAt(fd, &st, proc)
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

// openCloneRegular validates the pinned descriptor before opening it for I/O.
// Only verified procfs magic links can reopen an O_PATH fd without consulting
// the source pathname. Fail closed if procfs is unavailable; O_NONBLOCK alone
// cannot prevent side effects from opening a substituted device.
func openCloneRegular(pinned int, expected *unix.Stat_t) (*os.File, *unix.Stat_t, error) {
	return openCloneRegularFromProc(pinned, expected, "/proc/self/fd")
}

// openCloneProc pins and verifies procfs before any destination changes. Keep
// this descriptor until the clone finishes rather than resolving procPath for
// each regular file. There is deliberately no source-path fallback.
func openCloneProc(procPath string) (int, error) {
	proc, err := unix.Open(procPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(proc, &fs); err != nil {
		unix.Close(proc)
		return -1, err
	}
	if fs.Type != unix.PROC_SUPER_MAGIC {
		unix.Close(proc)
		return -1, fmt.Errorf("clones require procfs")
	}
	// Other procfs directories (for example attr and fdinfo) have the same
	// filesystem type but cannot reopen descriptors. Probe our own live fd:
	// a real fd directory must reopen this exact directory, not a proc entry
	// with a coincidentally matching numeric name.
	probe, err := unix.Openat(proc, strconv.Itoa(proc), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		unix.Close(proc)
		return -1, fmt.Errorf("procfs descriptor lookup unavailable: %w", err)
	}
	defer unix.Close(probe)
	var expected, reopened unix.Stat_t
	if err := unix.Fstat(proc, &expected); err != nil {
		unix.Close(proc)
		return -1, err
	}
	if err := unix.Fstat(probe, &reopened); err != nil {
		unix.Close(proc)
		return -1, err
	}
	if !sameCloneDirectory(&expected, &reopened) {
		unix.Close(proc)
		return -1, fmt.Errorf("procfs descriptor lookup returned a different directory")
	}
	return proc, nil
}

func checkCloneRegular(pinned int, expected *unix.Stat_t) error {
	var current unix.Stat_t
	if err := unix.Fstat(pinned, &current); err != nil {
		return err
	}
	if current.Mode&unix.S_IFMT != unix.S_IFREG || expected.Dev != current.Dev || expected.Ino != current.Ino {
		return fmt.Errorf("source changed before opening regular file")
	}
	return nil
}

func openCloneRegularFromProc(pinned int, expected *unix.Stat_t, procPath string) (*os.File, *unix.Stat_t, error) {
	// Reject nonregular objects before even accessing the supplied proc path.
	if err := checkCloneRegular(pinned, expected); err != nil {
		return nil, nil, err
	}
	proc, err := openCloneProc(procPath)
	if err != nil {
		return nil, nil, err
	}
	defer unix.Close(proc)
	return openCloneRegularAt(pinned, expected, proc)
}

func openCloneRegularAt(pinned int, expected *unix.Stat_t, proc int) (*os.File, *unix.Stat_t, error) {
	if err := checkCloneRegular(pinned, expected); err != nil {
		return nil, nil, err
	}
	// Follow only the kernel-generated magic link for our still-open fd.
	// The pinned descriptor cannot be substituted by a source rename/unlink.
	name := strconv.Itoa(pinned)
	fd, err := unix.Openat(proc, name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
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
	if err := cloneMetadataFrom(src, dst, st); err != nil {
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

const (
	cloneAccessACL  = "system.posix_acl_access"
	cloneDefaultACL = "system.posix_acl_default"
)

// Read through the same descriptor used to copy data. No pathname lookup can
// substitute an inode between the permission check and the ACL read. Linux's
// xattr maximum also bounds memory if the source changes concurrently.
func readCloneACL(fd int, name string) ([]byte, error) {
	buf := make([]byte, 65536)
	n, err := unix.Fgetxattr(fd, name, buf)
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.EOPNOTSUPP) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	return buf[:n], nil
}

func writeCloneACL(fd int, name string, acl []byte) error {
	if acl != nil {
		// Do not ignore EOPNOTSUPP when the source actually has an ACL.
		if err := unix.Fsetxattr(fd, name, acl, 0); err != nil {
			return fmt.Errorf("preserve %s: %w", name, err)
		}
		return nil
	}
	// Remove inherited or pre-existing ACLs when the source has none.
	err := unix.Fremovexattr(fd, name)
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.EOPNOTSUPP) {
		return nil
	}
	return err
}

// Restrict the ACL before installing it: Fsetxattr changes permissions
// immediately, so installing the original ACL and chmodding afterwards could
// briefly exceed a requested root-mode override. Match chmod's ACL semantics:
// update owner/mask/other, but retain named entries and the owning-group entry
// whenever a mask is present.
func cloneACLMode(acl []byte, mode uint32) error {
	if acl == nil {
		return nil
	}
	if len(acl) < 4 || (len(acl)-4)%8 != 0 || binary.LittleEndian.Uint32(acl[:4]) != 2 {
		return fmt.Errorf("invalid POSIX access ACL")
	}
	hasMask := false
	for i := 4; i < len(acl); i += 8 {
		if binary.LittleEndian.Uint16(acl[i:]) == 0x10 {
			hasMask = true
		}
	}
	for i := 4; i < len(acl); i += 8 {
		var perm uint32
		switch binary.LittleEndian.Uint16(acl[i:]) {
		case 0x01:
			perm = mode >> 6
		case 0x04:
			if hasMask {
				continue
			}
			perm = mode >> 3
		case 0x10:
			perm = mode >> 3
		case 0x20:
			perm = mode
		default:
			continue
		}
		binary.LittleEndian.PutUint16(acl[i+2:], uint16(perm&7))
	}
	return nil
}

func cloneMetadataFrom(src, dst *os.File, st *unix.Stat_t) (retErr error) {
	access, err := readCloneACL(int(src.Fd()), cloneAccessACL)
	if err != nil {
		return err
	}
	if err := cloneACLMode(access, st.Mode); err != nil {
		return err
	}
	var defaultACL []byte
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		defaultACL, err = readCloneACL(int(src.Fd()), cloneDefaultACL)
		if err != nil {
			return err
		}
	}
	fd := int(dst.Fd())
	// Applying an ACL can change mode bits. If any final metadata operation
	// fails, mask access again rather than leaving a partially opened root.
	defer func() {
		if retErr != nil && st.Mode&unix.S_IFMT == unix.S_IFDIR {
			if err := unix.Fchmod(fd, 0700); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("restrict failed clone: %w", err))
			}
		}
	}()
	var current unix.Stat_t
	if err := unix.Fstat(fd, &current); err != nil {
		return err
	}
	if current.Uid != st.Uid || current.Gid != st.Gid {
		if err := unix.Fchown(fd, int(st.Uid), int(st.Gid)); err != nil {
			return err
		}
	}
	// Timestamps come before permissions, so a failed timestamp operation
	// cannot leave a destination root with its final public mode.
	if err := cloneTimes(fd, st, false, unix.UtimesNanoAt); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		if err := writeCloneACL(fd, cloneDefaultACL, defaultACL); err != nil {
			return err
		}
	}
	if err := writeCloneACL(fd, cloneAccessACL, access); err != nil {
		return err
	}
	// The ACL already has the final permission mask. Apply special mode bits
	// and handle files with no extended ACL without any broader interim mode.
	return unix.Fchmod(fd, st.Mode&07777)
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
