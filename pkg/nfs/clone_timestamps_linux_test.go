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
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCloneTimesOldKernelPinnedDescriptors(t *testing.T) {
	for _, directory := range []bool{false, true} {
		t.Run(map[bool]string{false: "file", true: "directory"}[directory], func(t *testing.T) {
			mount := t.TempDir()
			path, outside := filepath.Join(mount, "original"), filepath.Join(mount, "outside")
			cloneTestWrite(t, outside, "sentinel")
			if directory {
				if err := os.Mkdir(path, 0755); err != nil {
					t.Fatal(err)
				}
			} else {
				cloneTestWrite(t, path, "payload")
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if err := os.Rename(path, path+"-old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, path); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(outside)
			if err != nil {
				t.Fatal(err)
			}
			stamp := unix.Timespec{Sec: 1700000000, Nsec: 123456789}
			calls := 0
			oldKernel := func(fd int, name string, times []unix.Timespec, flags int) error {
				calls++
				if flags&unix.AT_EMPTY_PATH != 0 {
					return unix.EINVAL
				}
				return unix.UtimesNanoAt(fd, name, times, flags)
			}
			if err := cloneTimes(int(f.Fd()), &unix.Stat_t{Atim: stamp, Mtim: stamp}, false, oldKernel); err != nil {
				t.Fatal(err)
			}
			var st unix.Stat_t
			if err := unix.Fstat(int(f.Fd()), &st); err != nil || st.Mtim != stamp || calls != 2 {
				t.Fatalf("pinned timestamps: %v, calls=%d, err=%v", st.Mtim, calls, err)
			}
			after, err := os.Stat(outside)
			if err != nil || !before.ModTime().Equal(after.ModTime()) {
				t.Fatalf("substituted target timestamp changed: %v", err)
			}
		})
	}
}

func TestCloneSymlinkTimesOldKernelNeverFollowsTarget(t *testing.T) {
	for _, unsupported := range []error{unix.EINVAL, unix.ENOSYS, unix.EOPNOTSUPP} {
		calls := 0
		err := cloneTimes(-1, &unix.Stat_t{}, true, func(_ int, name string, _ []unix.Timespec, flags int) error {
			calls++
			if name != "" || flags != unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW {
				t.Fatal("attempted pathname timestamp fallback for symlink")
			}
			return unsupported
		})
		if err != nil || calls != 1 {
			t.Fatalf("symlink fallback: calls=%d, err=%v", calls, err)
		}
	}
	if err := cloneTimes(-1, &unix.Stat_t{}, true, func(int, string, []unix.Timespec, int) error { return unix.EACCES }); !errors.Is(err, unix.EACCES) {
		t.Fatalf("ignored real timestamp failure: %v", err)
	}
}
