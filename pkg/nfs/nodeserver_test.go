/*
Copyright 2020 The Kubernetes Authors.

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
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/csi-driver-nfs/v4/test/utils/testutil"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	mount "k8s.io/mount-utils"
)

const (
	targetTest = "./target_test"
)

func TestNodePublishVolume(t *testing.T) {
	ns, err := getTestNodeServer()
	if err != nil {
		t.Fatalf("%v", err.Error())
	}

	params := map[string]string{
		"server":              "server",
		"share":               "share",
		mountPermissionsField: "0755",
	}
	paramsWithMetadata := map[string]string{
		"server":        "server",
		"share":         "share",
		pvcNameKey:      "pvcname",
		pvcNamespaceKey: "pvcnamespace",
		pvNameKey:       "pvname",
	}
	paramsWithZeroPermissions := map[string]string{
		"server":              "server",
		"share":               "share",
		mountPermissionsField: "0",
	}

	invalidParams := map[string]string{
		"server":              "server",
		"share":               "share",
		mountPermissionsField: "07ab",
	}

	paramsWithOwner := map[string]string{
		"server": "server",
		"share":  "share",
		paramUID: testOwnerUID(),
		paramGID: testOwnerGID(),
	}

	paramsWithOwnerDynamic := map[string]string{
		"server":                  "server",
		"share":                   "share",
		paramUID:                  testOwnerUID(),
		paramGID:                  testOwnerGID(),
		pvNameKey:                 "pvname",
		csiProvisionerIdentityKey: "nfs.csi.k8s.io",
	}

	paramsWithOwnerStaticPVName := map[string]string{
		"server":  "server",
		"share":   "share",
		paramUID:  testOwnerUID(),
		paramGID:  testOwnerGID(),
		pvNameKey: "pvname",
	}

	invalidUIDParams := map[string]string{
		"server": "server",
		"share":  "share",
		paramUID: "abc",
	}

	volumeCap := csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}
	alreadyMountedTarget := testutil.GetWorkDirPath("false_is_likely_exist_target", t)
	targetTest := testutil.GetWorkDirPath("target_test", t)
	lockKey := fmt.Sprintf("%s-%s", "vol_1", targetTest)

	tests := []struct {
		desc          string
		setup         func()
		req           *csi.NodePublishVolumeRequest
		skipOnWindows bool
		expectedErr   error
		cleanup       func()
	}{
		{
			desc:        "[Error] Volume capabilities missing",
			req:         &csi.NodePublishVolumeRequest{},
			expectedErr: status.Error(codes.InvalidArgument, "Volume capability missing in request"),
		},
		{
			desc:        "[Error] Volume ID missing",
			req:         &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap}},
			expectedErr: status.Error(codes.InvalidArgument, "Volume ID missing in request"),
		},
		{
			desc: "[Error] Target path missing",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId: "vol_1"},
			expectedErr: status.Error(codes.InvalidArgument, "Target path not provided"),
		},
		{
			desc: "[Error] Volume operation in progress",
			setup: func() {
				ns.Driver.volumeLocks.TryAcquire(lockKey)
			},
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:      "vol_1",
				VolumeContext: params,
				TargetPath:    targetTest},
			expectedErr: status.Error(codes.Aborted, fmt.Sprintf(volumeOperationAlreadyExistsFmt, "vol_1")),
			cleanup: func() {
				ns.Driver.volumeLocks.Release(lockKey)
			},
		},
		{
			desc: "[Success] Stage target path missing",
			req: &csi.NodePublishVolumeRequest{
				VolumeContext:    params,
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1",
				TargetPath:       targetTest},
			expectedErr: nil,
		},
		{
			desc: "[Success] Valid request read only",
			req: &csi.NodePublishVolumeRequest{
				VolumeContext:    params,
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1",
				TargetPath:       targetTest,
				Readonly:         true},
			expectedErr: nil,
		},
		{
			desc: "[Success] Valid request already mounted",
			req: &csi.NodePublishVolumeRequest{
				VolumeContext:    params,
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1",
				TargetPath:       alreadyMountedTarget,
				Readonly:         true},
			expectedErr: nil,
		},
		{
			desc: "[Success] Valid request",
			req: &csi.NodePublishVolumeRequest{
				VolumeContext:    params,
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1",
				TargetPath:       targetTest,
				Readonly:         true},
			expectedErr: nil,
		},
		{
			desc: "[Success] Valid request with pv/pvc metadata",
			req: &csi.NodePublishVolumeRequest{
				VolumeContext:    paramsWithMetadata,
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1",
				TargetPath:       targetTest,
				Readonly:         true},
			expectedErr: nil,
		},
		{
			desc: "[Success] Valid request with 0 mountPermissions",
			req: &csi.NodePublishVolumeRequest{
				VolumeContext:    paramsWithZeroPermissions,
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1",
				TargetPath:       targetTest,
				Readonly:         true},
			expectedErr: nil,
		},
		{
			desc: "[Error] invalid mountPermissions",
			req: &csi.NodePublishVolumeRequest{
				VolumeContext:    invalidParams,
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1",
				TargetPath:       targetTest,
				Readonly:         true},
			expectedErr: status.Error(codes.InvalidArgument, "invalid mountPermissions 07ab"),
		},
		{
			desc: "[Success] Valid request with uid and gid",
			req: &csi.NodePublishVolumeRequest{
				VolumeContext:    paramsWithOwner,
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1",
				TargetPath:       targetTest,
				Readonly:         true},
			expectedErr: nil,
		},
		{
			desc: "[Success] Already mounted static PV with uid and gid still applies owner",
			req: &csi.NodePublishVolumeRequest{
				VolumeContext:    paramsWithOwner,
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1",
				TargetPath:       alreadyMountedTarget},
			skipOnWindows: true,
			expectedErr:   nil,
		},
		{
			desc: "[Success] Valid request with uid and gid on dynamic volume skips node chown",
			setup: func() {
				// Force any owner-lookup or chown attempt to fail. This test
				// only passes if applyUIDGID returns via the dynamic-volume
				// short-circuit before reaching chownIfOwnerMismatch.
				fileOwnerFn = func(string) (int, int, error) {
					return 0, 0, fmt.Errorf("fileOwnerFn should not be called for dynamic volumes")
				}
				chownPathFn = func(string, int, int) error {
					return fmt.Errorf("chownPathFn should not be called for dynamic volumes")
				}
			},
			req: &csi.NodePublishVolumeRequest{
				VolumeContext:    paramsWithOwnerDynamic,
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1",
				TargetPath:       targetTest},
			skipOnWindows: true,
			expectedErr:   nil,
			cleanup: func() {
				fileOwnerFn = fileOwner
				chownPathFn = chownPath
			},
		},
		{
			desc: "[Success] Static PV with pv name metadata still applies uid and gid",
			req: &csi.NodePublishVolumeRequest{
				VolumeContext:    paramsWithOwnerStaticPVName,
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1",
				TargetPath:       alreadyMountedTarget},
			skipOnWindows: true,
			expectedErr:   nil,
		},
		{
			desc: "[Error] invalid uid",
			req: &csi.NodePublishVolumeRequest{
				VolumeContext:    invalidUIDParams,
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1",
				TargetPath:       targetTest,
				Readonly:         true},
			expectedErr: status.Error(codes.InvalidArgument, "invalid uid abc"),
		},
		{
			desc: "[Success] Stale mount detected and remounted",
			setup: func() {
				lstatFunc = func(name string) (os.FileInfo, error) {
					return nil, syscall.ESTALE
				}
			},
			req: &csi.NodePublishVolumeRequest{
				VolumeContext:    params,
				VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:         "vol_1",
				TargetPath:       alreadyMountedTarget,
				Readonly:         true},
			expectedErr: nil,
			cleanup: func() {
				lstatFunc = os.Lstat
			},
		},
	}

	// setup
	_ = makeDir(alreadyMountedTarget)
	_ = makeDir(targetTest)

	for _, tc := range tests {
		if runtime.GOOS == "windows" && tc.skipOnWindows {
			continue
		}
		if tc.setup != nil {
			tc.setup()
		}
		_, err := ns.NodePublishVolume(context.Background(), tc.req)
		if !reflect.DeepEqual(err, tc.expectedErr) {
			t.Errorf("Desc:%v\nUnexpected error: %v\nExpected: %v", tc.desc, err, tc.expectedErr)
		}
		if tc.cleanup != nil {
			tc.cleanup()
		}
	}

	// Clean up
	err = os.RemoveAll(targetTest)
	assert.NoError(t, err)
	err = os.RemoveAll(alreadyMountedTarget)
	assert.NoError(t, err)

}

func TestNodePublishVolumeMountPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix permission bits")
	}

	for _, tc := range []struct {
		name         string
		readonly     bool
		mountFlags   []string
		mountOptions string
		wantReadOnly bool
	}{
		{name: "writable"},
		{name: "read-only request", readonly: true, wantReadOnly: true},
		{name: "read-only request overrides inline rw", readonly: true, mountOptions: "vers=4.1,rw", wantReadOnly: true},
		{name: "ro mount flag", mountFlags: []string{"vers=4.1", "ro"}, wantReadOnly: true},
		{name: "inline ro overrides rw", mountFlags: []string{"rw"}, mountOptions: "ro,hard", wantReadOnly: true},
		{name: "last rw wins", mountFlags: []string{"ro,rw"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := t.TempDir()
			if err := os.Chmod(target, 0700); err != nil {
				t.Fatal(err)
			}
			mounter := mount.NewFakeMounter(nil)
			ns := NewNodeServer(NewDriver(&DriverOptions{}), mounter)
			req := &csi.NodePublishVolumeRequest{
				VolumeId:   "vol-1",
				TargetPath: target,
				Readonly:   tc.readonly,
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{MountFlags: tc.mountFlags},
					},
				},
				VolumeContext: map[string]string{
					paramServer:           "server",
					paramShare:            "/share",
					paramUID:              "1000",
					mountPermissionsField: "0750",
					mountOptionsField:     tc.mountOptions,
				},
			}

			oldOwner, oldChown := fileOwnerFn, chownPathFn
			defer func() { fileOwnerFn, chownPathFn = oldOwner, oldChown }()
			fileOwnerFn = func(string) (int, int, error) { return 0, 0, nil }
			chownCalls := 0
			chownPathFn = func(string, int, int) error {
				chownCalls++
				return nil
			}

			for _, step := range []string{"first publish", "already mounted"} {
				_, err := ns.NodePublishVolume(t.Context(), req)
				assert.NoError(t, err, step)
			}
			if assert.Len(t, mounter.MountPoints, 1) && tc.readonly {
				opts := mounter.MountPoints[0].Opts
				if len(opts) == 0 || opts[len(opts)-1] != "ro" {
					t.Errorf("expected ro as the last mount option, got %v", opts)
				}
			}
			info, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantReadOnly {
				assert.Equal(t, os.FileMode(0700), info.Mode().Perm())
				assert.Zero(t, chownCalls)
			} else {
				assert.Equal(t, os.FileMode(0750), info.Mode().Perm())
				assert.Equal(t, 2, chownCalls)
			}
		})
	}
}

type mountCheckErrorMounter struct {
	*mount.FakeMounter
	notMnt bool
	err    error
}

func (m *mountCheckErrorMounter) IsLikelyNotMountPoint(string) (bool, error) {
	return m.notMnt, m.err
}

func TestNodePublishVolumeMountPointCheckError(t *testing.T) {
	target, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const source = "server:/share"
	for _, tc := range []struct {
		name       string
		notMnt     bool
		checkErr   error
		lstatErr   error
		unmountErr error
		wantErr    string
		remount    bool
	}{
		// Linux mount-utils returns true alongside a statx error.
		{name: "stale statx", notMnt: true, checkErr: syscall.ESTALE, remount: true},
		{name: "wrapped stale error", checkErr: &os.PathError{Op: "stat", Path: target, Err: syscall.ESTALE}, remount: true},
		{name: "unmount fails", notMnt: true, checkErr: syscall.ESTALE, unmountErr: syscall.EBUSY, wantErr: "failed to unmount stale mount"},
		{name: "other check error", notMnt: true, checkErr: syscall.EIO, wantErr: syscall.EIO.Error()},
		{name: "stale lstat", lstatErr: syscall.ESTALE, remount: true},
		{name: "permission denied on lstat", lstatErr: syscall.EACCES},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mounter := &mountCheckErrorMounter{
				FakeMounter: mount.NewFakeMounter([]mount.MountPoint{{Device: source, Path: target, Type: "nfs"}}),
				notMnt:      tc.notMnt,
				err:         tc.checkErr,
			}
			mounter.UnmountFunc = func(string) error { return tc.unmountErr }
			oldLstat := lstatFunc
			t.Cleanup(func() { lstatFunc = oldLstat })
			lstatFunc = func(string) (os.FileInfo, error) {
				if tc.checkErr != nil {
					t.Fatal("unexpected Lstat after mount point check failed")
				}
				return nil, tc.lstatErr
			}
			ns := NewNodeServer(NewEmptyDriver(""), mounter)
			_, err := ns.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
				VolumeId:         "vol-stale",
				TargetPath:       target,
				VolumeContext:    map[string]string{"server": "server", "share": "/share"},
				VolumeCapability: &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}},
			})
			if tc.wantErr != "" {
				assert.Equal(t, codes.Internal, status.Code(err))
				assert.ErrorContains(t, err, tc.wantErr)
			} else {
				assert.NoError(t, err)
			}
			if !tc.remount {
				assert.Empty(t, mounter.GetLog())
				return
			}
			assert.Equal(t, []mount.FakeAction{
				{Action: mount.FakeActionUnmount, Target: target},
				{Action: mount.FakeActionMount, Target: target, Source: source, FSType: "nfs"},
			}, mounter.GetLog())
		})
	}
}

func TestNodePublishVolumeRejectsBlockVolumeCapability(t *testing.T) {
	ns, err := getTestNodeServer()
	if err != nil {
		t.Fatalf("%v", err.Error())
	}

	_, err = ns.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
		VolumeContext: map[string]string{
			"server": "server",
			"share":  "share",
		},
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Block{
				Block: &csi.VolumeCapability_BlockVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
			},
		},
		VolumeId:   "vol_1",
		TargetPath: targetTest,
	})
	expectedErr := status.Error(codes.InvalidArgument, "block volume capability not supported")
	if !reflect.DeepEqual(err, expectedErr) {
		t.Fatalf("unexpected error: %v, expected: %v", err, expectedErr)
	}
	t.Logf("NodePublishVolume returned: %v", err)
}

func TestNodePublishVolumeUsesMountTimeoutHelper(t *testing.T) {
	ns, err := getTestNodeServer()
	if err != nil {
		t.Fatalf("%v", err.Error())
	}

	targetPath := testutil.GetWorkDirPath("target_timeout_test", t)
	mountFlags := []string{"nolock", "nfsvers=4"}
	volumeCap := &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{
			Mount: &csi.VolumeCapability_MountVolume{MountFlags: mountFlags},
		},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
	}

	called := false
	oldFunc := mountNFSWithTimeoutFunc
	mountNFSWithTimeoutFunc = func(_ mount.Interface, source, gotTargetPath string, mountOptions []string, timeout time.Duration) error {
		called = true
		if source != "server:share" {
			t.Fatalf("unexpected source: %s", source)
		}
		if gotTargetPath != targetPath {
			t.Fatalf("unexpected target path: %s", gotTargetPath)
		}
		if len(mountOptions) != 2 || mountOptions[0] != mountFlags[0] || mountOptions[1] != mountFlags[1] {
			t.Fatalf("unexpected mount options: %v", mountOptions)
		}
		if timeout != mountTimeoutInSec*time.Second {
			t.Fatalf("unexpected timeout: %v", timeout)
		}
		return fmt.Errorf("mount volume %s to %s timeout after %ds", source, gotTargetPath, mountTimeoutInSec)
	}
	defer func() { mountNFSWithTimeoutFunc = oldFunc }()

	_, err = ns.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
		VolumeId:         "vol-timeout",
		TargetPath:       targetPath,
		VolumeContext:    map[string]string{"server": "server", "share": "share"},
		VolumeCapability: volumeCap,
	})
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if !called {
		t.Fatal("expected mount timeout helper to be used")
	}
	if status.Code(err) != codes.Internal {
		t.Fatalf("expected Internal error code, got: %v (%v)", status.Code(err), err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("timeout after %ds", mountTimeoutInSec)) {
		t.Fatalf("expected timeout error message, got: %v", err)
	}
}

func TestNodeUnpublishVolume(t *testing.T) {
	ns, err := getTestNodeServer()
	if err != nil {
		t.Fatalf("%v", err.Error())
	}

	errorTarget := testutil.GetWorkDirPath("error_is_likely_target", t)
	targetTest := testutil.GetWorkDirPath("target_test", t)
	targetFile := testutil.GetWorkDirPath("abc.go", t)
	lockKey := fmt.Sprintf("%s-%s", "vol_1", targetTest)

	tests := []struct {
		desc        string
		setup       func()
		req         *csi.NodeUnpublishVolumeRequest
		expectedErr error
		cleanup     func()
	}{
		{
			desc:        "[Error] Volume ID missing",
			req:         &csi.NodeUnpublishVolumeRequest{TargetPath: targetTest},
			expectedErr: status.Error(codes.InvalidArgument, "Volume ID missing in request"),
		},
		{
			desc:        "[Error] Target missing",
			req:         &csi.NodeUnpublishVolumeRequest{VolumeId: "vol_1"},
			expectedErr: status.Error(codes.InvalidArgument, "Target path missing in request"),
		},
		{
			desc: "[Success] Volume not mounted",
			req:  &csi.NodeUnpublishVolumeRequest{TargetPath: targetFile, VolumeId: "vol_1"},
		},
		{
			desc: "[Error] Volume operation in progress",
			setup: func() {
				ns.Driver.volumeLocks.TryAcquire(lockKey)
			},
			req:         &csi.NodeUnpublishVolumeRequest{TargetPath: targetTest, VolumeId: "vol_1"},
			expectedErr: status.Error(codes.Aborted, fmt.Sprintf(volumeOperationAlreadyExistsFmt, "vol_1")),
			cleanup: func() {
				ns.Driver.volumeLocks.Release(lockKey)
			},
		},
	}

	// Setup
	_ = makeDir(errorTarget)

	for _, tc := range tests {
		if tc.setup != nil {
			tc.setup()
		}
		_, err := ns.NodeUnpublishVolume(context.Background(), tc.req)
		if !reflect.DeepEqual(err, tc.expectedErr) {
			if err == nil || tc.expectedErr == nil || !strings.Contains(err.Error(), tc.expectedErr.Error()) {
				t.Errorf("Desc:%v\nUnexpected error: %v\nExpected: %v", tc.desc, err, tc.expectedErr)
			}
		}
		if tc.cleanup != nil {
			tc.cleanup()
		}
	}

	// Clean up
	err = os.RemoveAll(errorTarget)
	assert.NoError(t, err)
}

func TestNodeGetInfo(t *testing.T) {
	ns, err := getTestNodeServer()
	if err != nil {
		t.Fatalf("%v", err.Error())
	}

	// Test valid request
	req := csi.NodeGetInfoRequest{}
	resp, err := ns.NodeGetInfo(context.Background(), &req)
	assert.NoError(t, err)
	assert.Equal(t, resp.GetNodeId(), fakeNodeID)
}

func TestNodeGetCapabilities(t *testing.T) {
	ns, err := getTestNodeServer()
	if err != nil {
		t.Fatalf("%v", err.Error())
	}

	capType := &csi.NodeServiceCapability_Rpc{
		Rpc: &csi.NodeServiceCapability_RPC{
			Type: csi.NodeServiceCapability_RPC_UNKNOWN,
		},
	}

	capList := []*csi.NodeServiceCapability{{
		Type: capType,
	}}
	ns.Driver.nscap = capList

	// Test valid request
	req := csi.NodeGetCapabilitiesRequest{}
	resp, err := ns.NodeGetCapabilities(context.Background(), &req)
	assert.NotNil(t, resp)
	assert.Equal(t, resp.Capabilities[0].GetType(), capType)
	assert.NoError(t, err)
}

func getTestNodeServer() (NodeServer, error) {
	d := NewEmptyDriver("")
	mounter, err := NewFakeMounter()
	if err != nil {
		return NodeServer{}, errors.New("failed to get fake mounter")
	}
	return NodeServer{
		Driver:  d,
		mounter: mounter,
	}, nil
}

func TestNodeGetVolumeStats(t *testing.T) {
	nonexistedPath := "/not/a/real/directory"
	fakePath := "/tmp/fake-volume-path"

	tests := []struct {
		desc        string
		req         *csi.NodeGetVolumeStatsRequest
		expectedErr error
	}{
		{
			desc:        "[Error] Volume ID missing",
			req:         &csi.NodeGetVolumeStatsRequest{VolumePath: targetTest},
			expectedErr: status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume ID was empty"),
		},
		{
			desc:        "[Error] VolumePath missing",
			req:         &csi.NodeGetVolumeStatsRequest{VolumeId: "vol_1"},
			expectedErr: status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume path was empty"),
		},
		{
			desc:        "[Error] Incorrect volume path",
			req:         &csi.NodeGetVolumeStatsRequest{VolumePath: nonexistedPath, VolumeId: "vol_1"},
			expectedErr: status.Errorf(codes.NotFound, "path /not/a/real/directory does not exist"),
		},
		{
			desc:        "[Success] Standard success",
			req:         &csi.NodeGetVolumeStatsRequest{VolumePath: fakePath, VolumeId: "vol_1"},
			expectedErr: nil,
		},
	}

	// Setup
	_ = makeDir(fakePath)
	ns, err := getTestNodeServer()
	if err != nil {
		t.Fatalf("%v", err.Error())
	}

	for _, test := range tests {
		_, err := ns.NodeGetVolumeStats(context.Background(), test.req)
		if !reflect.DeepEqual(err, test.expectedErr) {
			t.Errorf("desc: %v, expected error: %v, actual error: %v", test.desc, test.expectedErr, err)
		}
	}

	// Clean up
	err = os.RemoveAll(fakePath)
	assert.NoError(t, err)
}

func TestIsStaleFileHandle(t *testing.T) {
	tests := []struct {
		desc     string
		err      error
		expected bool
	}{
		{"nil error", nil, false},
		{"ESTALE errno", syscall.ESTALE, true},
		{"other errno", syscall.ENOENT, false},
		{"stale NFS file handle string", fmt.Errorf("stale NFS file handle"), true},
		{"stale file handle string", fmt.Errorf("stale file handle"), true},
		{"unrelated error", fmt.Errorf("something else"), false},
		{"wrapped ESTALE", fmt.Errorf("wrap: %w", syscall.ESTALE), true},
	}
	for _, tc := range tests {
		result := isStaleFileHandle(tc.err)
		if result != tc.expected {
			t.Errorf("isStaleFileHandle(%v): got %v, want %v", tc.desc, result, tc.expected)
		}
	}
}
