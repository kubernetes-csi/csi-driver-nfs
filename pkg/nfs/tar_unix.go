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
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// openArchiveForRead opens path for reading without following symlinks and
// without blocking on FIFOs. Under an attacker-controlled path (the snapshot
// archive lives on NFS), symlink replacement is refused by the kernel
// (O_NOFOLLOW → ELOOP) and FIFO replacement returns ENXIO instead of
// blocking os.Open forever (O_NONBLOCK). Regular-file I/O with O_NONBLOCK is
// a no-op on Linux, so no extra fcntl is needed after the mode check in
// checkArchiveFile confirms the descriptor is a regular file.
func openArchiveForRead(path string) (*os.File, error) {
	flag := os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	f, err := os.OpenFile(path, flag, 0)
	if err != nil {
		return nil, fmt.Errorf("opening archive %s: %w", path, err)
	}
	return f, nil
}

// tarRestoreFileOwner gives an extracted file the owner recorded in the
// archive. It works on the open file, so replacing the path with a symlink
// cannot redirect the change to another file.
func tarRestoreFileOwner(f *os.File, header *tar.Header, skipped *tarSkippedOwners) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	return tarRestoreOwner(info, header, skipped, f.Chown)
}

// tarRestorePathOwner does the same for directories and symlinks, without
// following a symlink at path.
func tarRestorePathOwner(path string, header *tar.Header, skipped *tarSkippedOwners) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	return tarRestoreOwner(info, header, skipped, func(uid, gid int) error {
		return os.Lchown(path, uid, gid)
	})
}

// tarRestoreOwner uses only the numeric IDs, because user names in the archive
// have no meaning in the driver container. Exports with root_squash, and some
// NFSv4 servers, refuse the change. The entry then keeps the owner it was
// created with, so that the data can still be restored.
func tarRestoreOwner(info fs.FileInfo, header *tar.Header, skipped *tarSkippedOwners, chown func(uid, gid int) error) error {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) == header.Uid && int(stat.Gid) == header.Gid {
		return nil
	}
	err := chown(header.Uid, header.Gid)
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.EINVAL) {
		skipped.add(err)
		return nil
	}
	return err
}
