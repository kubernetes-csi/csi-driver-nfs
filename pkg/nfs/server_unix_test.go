//go:build !windows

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
	"fmt"
	"io/fs"
	"os"
	"syscall"
	"testing"
)

func modeAndGroup(t *testing.T, path string) (fs.FileMode, int) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm(), int(info.Sys().(*syscall.Stat_t).Gid)
}

// otherGroup returns a group that the test can give files to and that they don't have yet.
func otherGroup(t *testing.T, current int) int {
	t.Helper()
	if os.Getuid() == 0 {
		return current + 1
	}
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, gid := range groups {
		if gid != current && gid != 0 {
			return gid
		}
	}
	t.Skip("needs root or a second group")
	return 0
}

func TestListenSidecarGID(t *testing.T) {
	for _, shared := range []bool{true, false} {
		t.Run(fmt.Sprintf("shared=%v", shared), func(t *testing.T) {
			// The paths are relative because t.TempDir can exceed the length limit of a unix socket path.
			t.Chdir(t.TempDir())
			socket, registrationDir := "csi.sock", "registration"
			if err := os.Mkdir(registrationDir, 0755); err != nil {
				t.Fatal(err)
			}

			wantMode, wantGroup := modeAndGroup(t, registrationDir)
			gid := 0
			if shared {
				gid = otherGroup(t, wantGroup)
				wantMode, wantGroup = 0770, gid
			}

			s := &nonBlockingGRPCServer{sidecarGID: gid, registrationDir: registrationDir}
			listener, err := s.listen("unix", socket)
			if err != nil {
				t.Fatalf("listen failed: %v", err)
			}
			defer listener.Close()

			if mode, group := modeAndGroup(t, registrationDir); mode != wantMode || group != wantGroup {
				t.Errorf("registration directory: got %v with group %d, want %v with group %d", mode, group, wantMode, wantGroup)
			}
			mode, group := modeAndGroup(t, socket)
			if isShared := mode == 0660 && group == gid; isShared != shared {
				t.Errorf("socket: got %v with group %d", mode, group)
			}
		})
	}
}
