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
	"archive/tar"
	"compress/gzip"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"fmt"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	mount "k8s.io/mount-utils"
)

const (
	testServer                   = "test-server"
	testBaseDir                  = "test-base-dir"
	testBaseDirNested            = "test/base/dir"
	testCSIVolume                = "volume-name"
	testVolumeID                 = "test-server/test-base-dir/volume-name"
	newTestVolumeID              = "test-server#test-base-dir#volume-name##"
	newTestVolumeWithVolumeID    = "test-server#test-base-dir#volume-name#volume-name#"
	testVolumeIDNested           = "test-server/test/base/dir/volume-name"
	newTestVolumeIDNested        = "test-server#test/base/dir#volume-name#"
	newTestVolumeIDUUID          = "test-server#test-base-dir#volume-name#uuid"
	newTestVolumeOnDeleteRetain  = "test-server#test-base-dir#volume-name#uuid#retain"
	newTestVolumeOnDeleteDelete  = "test-server#test-base-dir#volume-name#uuid#delete"
	newTestVolumeOnDeleteArchive = "test-server#test-base-dir#volume-name##archive"
)

func initTestController(_ *testing.T) *ControllerServer {
	mounter := &mount.FakeMounter{MountPoints: []mount.MountPoint{}}
	driver := NewDriver(&DriverOptions{
		WorkingMountDir:           "/tmp",
		MountPermissions:          0777,
		EnableSnapshotCompression: true,
	})
	driver.ns = NewNodeServer(driver, mounter)
	cs := NewControllerServer(driver)
	return cs
}

//nolint:forbidigo
func teardown() {
	err := os.RemoveAll("/tmp/" + testCSIVolume)

	if err != nil {
		fmt.Print(err.Error())
		fmt.Printf("\n")
		fmt.Printf("\033[1;91m%s\033[0m\n", "> Teardown failed")
	} else {
		fmt.Printf("\033[1;36m%s\033[0m\n", "> Teardown completed")
	}
}

func TestMain(m *testing.M) {
	code := m.Run()
	teardown()
	os.Exit(code)
}

func TestCreateVolume(t *testing.T) {
	cases := []struct {
		name          string
		req           *csi.CreateVolumeRequest
		resp          *csi.CreateVolumeResponse
		expectErr     bool
		skipOnWindows bool
		windowsOnly   bool
	}{
		{
			name: "valid defaults",
			req: &csi.CreateVolumeRequest{
				Name: testCSIVolume,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					paramServer:           testServer,
					paramShare:            testBaseDir,
					mountPermissionsField: "0750",
				},
			},
			resp: &csi.CreateVolumeResponse{
				Volume: &csi.Volume{
					VolumeId: newTestVolumeID,
					VolumeContext: map[string]string{
						paramServer:           testServer,
						paramShare:            testBaseDir,
						paramSubDir:           testCSIVolume,
						mountPermissionsField: "0750",
					},
				},
			},
		},
		{
			name: "valid defaults with newTestVolumeID",
			req: &csi.CreateVolumeRequest{
				Name: testCSIVolume,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					paramServer: testServer,
					paramShare:  testBaseDir,
					paramSubDir: testCSIVolume,
				},
			},
			resp: &csi.CreateVolumeResponse{
				Volume: &csi.Volume{
					VolumeId: newTestVolumeWithVolumeID,
					VolumeContext: map[string]string{
						paramServer: testServer,
						paramShare:  testBaseDir,
						paramSubDir: testCSIVolume,
					},
				},
			},
		},
		{
			name: "name empty",
			req: &csi.CreateVolumeRequest{
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					paramServer: testServer,
					paramShare:  testBaseDir,
				},
			},
			expectErr: true,
		},
		{
			name: "invalid create context",
			req: &csi.CreateVolumeRequest{
				Name: testCSIVolume,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					"unknown-parameter": "foo",
				},
			},
			expectErr: true,
		},
		{
			name: "[Error] invalid mountPermissions",
			req: &csi.CreateVolumeRequest{
				Name: testCSIVolume,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					paramServer:           testServer,
					paramShare:            testBaseDir,
					mountPermissionsField: "07ab",
				},
			},
			expectErr: true,
		},
		{
			name: "valid uid and gid",
			req: &csi.CreateVolumeRequest{
				Name: testCSIVolume,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					paramServer: testServer,
					paramShare:  testBaseDir,
					paramUID:    testOwnerUID(),
					paramGID:    testOwnerGID(),
				},
			},
			resp: &csi.CreateVolumeResponse{
				Volume: &csi.Volume{
					VolumeId: newTestVolumeID,
					VolumeContext: map[string]string{
						paramServer: testServer,
						paramShare:  testBaseDir,
						paramSubDir: testCSIVolume,
						paramUID:    testOwnerUID(),
						paramGID:    testOwnerGID(),
					},
				},
			},
			skipOnWindows: true,
		},
		{
			name: "[Error] uid/gid not supported on Windows",
			req: &csi.CreateVolumeRequest{
				Name: testCSIVolume,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					paramServer: testServer,
					paramShare:  testBaseDir,
					paramUID:    "243",
					paramGID:    "243",
				},
			},
			expectErr:   true,
			windowsOnly: true,
		},
		{
			name: "[Error] invalid uid",
			req: &csi.CreateVolumeRequest{
				Name: testCSIVolume,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					paramServer: testServer,
					paramShare:  testBaseDir,
					paramUID:    "abc",
				},
			},
			expectErr: true,
		},
		{
			name: "[Error] invalid gid",
			req: &csi.CreateVolumeRequest{
				Name: testCSIVolume,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					paramServer: testServer,
					paramShare:  testBaseDir,
					paramGID:    "-1",
				},
			},
			expectErr: true,
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && test.skipOnWindows {
				t.Skip("uid/gid chown is not supported on Windows")
			}
			if runtime.GOOS != "windows" && test.windowsOnly {
				t.Skip("Windows-only")
			}
			// Setup
			cs := initTestController(t)
			// Run
			resp, err := cs.CreateVolume(context.TODO(), test.req)

			// Verify
			if !test.expectErr && err != nil {
				t.Errorf("test %q failed: %v", test.name, err)
			}
			if test.expectErr && err == nil {
				t.Errorf("test %q failed; got success", test.name)
			}
			if !reflect.DeepEqual(resp, test.resp) {
				t.Errorf("test %q failed: got resp %+v, expected %+v", test.name, resp, test.resp)
			}
			if !test.expectErr {
				info, err := os.Stat(filepath.Join(cs.Driver.workingMountDir, test.req.Name, test.req.Name))
				if err != nil {
					t.Errorf("test %q failed: couldn't find volume subdirectory: %v", test.name, err)
				}
				if !info.IsDir() {
					t.Errorf("test %q failed: subfile not a directory", test.name)
				}
			}
		})
	}
}

func TestDeleteVolume(t *testing.T) {
	cases := []struct {
		desc                 string
		testOnWindows        bool
		req                  *csi.DeleteVolumeRequest
		resp                 *csi.DeleteVolumeResponse
		expectedDeleteSubDir bool
		expectedErr          error
	}{
		{
			desc:                 "Volume ID missing",
			testOnWindows:        true,
			req:                  &csi.DeleteVolumeRequest{},
			resp:                 nil,
			expectedErr:          status.Error(codes.InvalidArgument, "Volume ID missing in request"),
			expectedDeleteSubDir: false,
		},
		{
			desc:                 "Valid request",
			testOnWindows:        false,
			req:                  &csi.DeleteVolumeRequest{VolumeId: testVolumeID},
			resp:                 &csi.DeleteVolumeResponse{},
			expectedErr:          nil,
			expectedDeleteSubDir: true,
		},
		{
			desc:                 "Valid request with newTestVolumeID",
			testOnWindows:        true,
			req:                  &csi.DeleteVolumeRequest{VolumeId: newTestVolumeID},
			resp:                 &csi.DeleteVolumeResponse{},
			expectedErr:          nil,
			expectedDeleteSubDir: true,
		},
		{
			desc:                 "Valid request with onDelete:retain",
			testOnWindows:        true,
			req:                  &csi.DeleteVolumeRequest{VolumeId: newTestVolumeOnDeleteRetain},
			resp:                 &csi.DeleteVolumeResponse{},
			expectedErr:          nil,
			expectedDeleteSubDir: false,
		},
		{
			desc:                 "Valid request with onDelete:archive",
			testOnWindows:        false,
			req:                  &csi.DeleteVolumeRequest{VolumeId: newTestVolumeOnDeleteArchive},
			resp:                 &csi.DeleteVolumeResponse{},
			expectedErr:          nil,
			expectedDeleteSubDir: true,
		},
	}

	for _, test := range cases {
		if runtime.GOOS == "windows" && !test.testOnWindows {
			continue
		}
		t.Run(test.desc, func(t *testing.T) {
			cs := initTestController(t)
			_ = os.MkdirAll(filepath.Join(cs.Driver.workingMountDir, testCSIVolume), os.ModePerm)
			_, _ = os.Create(filepath.Join(cs.Driver.workingMountDir, testCSIVolume, testCSIVolume))

			resp, err := cs.DeleteVolume(context.TODO(), test.req)

			if test.expectedErr == nil && err != nil {
				t.Errorf("test %q failed: %v", test.desc, err)
			}
			if test.expectedErr != nil && err == nil {
				t.Errorf("test %q failed; expected error %v, got success", test.desc, test.expectedErr)
			}
			if !reflect.DeepEqual(resp, test.resp) {
				t.Errorf("test %q failed: got resp %+v, expected %+v", test.desc, resp, test.resp)
			}

			if _, err := os.Stat(filepath.Join(cs.Driver.workingMountDir, testCSIVolume, testCSIVolume)); test.expectedErr == nil {
				if !os.IsNotExist(err) && test.expectedDeleteSubDir {
					t.Errorf("test %q failed: expected volume subdirectory deleted, it still exists", test.desc)
				} else if os.IsNotExist(err) && !test.expectedDeleteSubDir {
					t.Errorf("test %q failed: expected volume subdirectory not deleted, it was deleted", test.desc)
				}
			}
		})
	}
}

func TestDeleteVolumeArchiveRetry(t *testing.T) {
	for _, removeArchived := range []bool{false, true} {
		t.Run(fmt.Sprintf("removeArchivedVolumePath=%t", removeArchived), func(t *testing.T) {
			opts := DriverOptions{WorkingMountDir: t.TempDir(), RemoveArchivedVolumePath: removeArchived}
			mountPath := filepath.Join(opts.WorkingMountDir, testCSIVolume)
			source := filepath.Join(mountPath, testCSIVolume)
			archived := filepath.Join(mountPath, "archived-"+testCSIVolume)
			if err := os.MkdirAll(source, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(source, "data"), []byte("keep me"), 0600); err != nil {
				t.Fatal(err)
			}
			if removeArchived {
				if err := os.MkdirAll(filepath.Join(archived, "stale"), 0755); err != nil {
					t.Fatal(err)
				}
			}

			req := &csi.DeleteVolumeRequest{VolumeId: newTestVolumeOnDeleteArchive}
			for _, step := range []string{"initial delete", "retry after controller restart"} {
				cs := initTestControllerWithOptions(&opts)
				resp, err := cs.DeleteVolume(t.Context(), req)
				assert.NoError(t, err, step)
				assert.NotNil(t, resp, step)
				assert.NoDirExists(t, source, step)
				assert.NoDirExists(t, filepath.Join(archived, "stale"), step)
				data, err := os.ReadFile(filepath.Join(archived, "data"))
				assert.NoError(t, err, step)
				assert.Equal(t, "keep me", string(data), step)
			}
		})
	}
}

func TestDeleteVolumeArchiveSourceLookupError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows reports a non-directory parent as a missing path")
	}
	cs := initTestControllerWithOptions(&DriverOptions{WorkingMountDir: t.TempDir(), RemoveArchivedVolumePath: true})
	mountPath := filepath.Join(cs.Driver.workingMountDir, "uuid")
	archived := filepath.Join(mountPath, "archived-namespace", "volume")
	if err := os.MkdirAll(archived, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mountPath, "namespace"), nil, 0600); err != nil {
		t.Fatal(err)
	}

	req := &csi.DeleteVolumeRequest{VolumeId: "test-server#test-base-dir#namespace/volume#uuid#archive"}
	_, err := cs.DeleteVolume(t.Context(), req)
	assert.Equal(t, codes.Internal, status.Code(err))
	assert.DirExists(t, archived)
}

func TestControllerGetCapabilities(t *testing.T) {
	cases := []struct {
		desc        string
		req         *csi.ControllerGetCapabilitiesRequest
		resp        *csi.ControllerGetCapabilitiesResponse
		expectedErr error
	}{
		{
			desc: "valid request",
			req:  &csi.ControllerGetCapabilitiesRequest{},
			resp: &csi.ControllerGetCapabilitiesResponse{
				Capabilities: []*csi.ControllerServiceCapability{
					{
						Type: &csi.ControllerServiceCapability_Rpc{
							Rpc: &csi.ControllerServiceCapability_RPC{
								Type: csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
							},
						},
					},
					{
						Type: &csi.ControllerServiceCapability_Rpc{
							Rpc: &csi.ControllerServiceCapability_RPC{
								Type: csi.ControllerServiceCapability_RPC_SINGLE_NODE_MULTI_WRITER,
							},
						},
					},
					{
						Type: &csi.ControllerServiceCapability_Rpc{
							Rpc: &csi.ControllerServiceCapability_RPC{
								Type: csi.ControllerServiceCapability_RPC_CLONE_VOLUME,
							},
						},
					},
					{
						Type: &csi.ControllerServiceCapability_Rpc{
							Rpc: &csi.ControllerServiceCapability_RPC{
								Type: csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
							},
						},
					},
					{
						Type: &csi.ControllerServiceCapability_Rpc{
							Rpc: &csi.ControllerServiceCapability_RPC{
								Type: csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
							},
						},
					},
				},
			},
			expectedErr: nil,
		},
	}

	for _, test := range cases {
		if runtime.GOOS != "linux" {
			var capabilities []*csi.ControllerServiceCapability
			for _, capability := range test.resp.Capabilities {
				if capability.GetRpc().GetType() != csi.ControllerServiceCapability_RPC_CLONE_VOLUME {
					capabilities = append(capabilities, capability)
				}
			}
			test.resp.Capabilities = capabilities
		}
		t.Run(test.desc, func(t *testing.T) {
			// Setup
			cs := initTestController(t)

			// Run
			resp, err := cs.ControllerGetCapabilities(context.TODO(), test.req)

			// Verify
			if test.expectedErr == nil && err != nil {
				t.Errorf("test %q failed: %v", test.desc, err)
			}
			if test.expectedErr != nil && err == nil {
				t.Errorf("test %q failed; expected error %v, got success", test.desc, test.expectedErr)
			}
			if !reflect.DeepEqual(resp, test.resp) {
				t.Errorf("test %q failed: got resp %+v, expected %+v", test.desc, resp, test.resp)
			}
		})
	}
}

func TestNfsVolFromId(t *testing.T) {
	cases := []struct {
		name      string
		volumeID  string
		resp      *nfsVolume
		expectErr bool
	}{
		{
			name:      "ID only server",
			volumeID:  testServer,
			resp:      nil,
			expectErr: true,
		},
		{
			name:      "ID missing subDir",
			volumeID:  strings.Join([]string{testServer, testBaseDir}, "/"),
			resp:      nil,
			expectErr: true,
		},
		{
			name:     "valid request single baseDir",
			volumeID: testVolumeID,
			resp: &nfsVolume{
				id:      testVolumeID,
				server:  testServer,
				baseDir: testBaseDir,
				subDir:  testCSIVolume,
			},
			expectErr: false,
		},
		{
			name:     "valid request single baseDir with newTestVolumeID",
			volumeID: newTestVolumeID,
			resp: &nfsVolume{
				id:       newTestVolumeID,
				server:   testServer,
				baseDir:  testBaseDir,
				subDir:   testCSIVolume,
				onDelete: "",
			},
			expectErr: false,
		},
		{
			name:     "valid request nested baseDir",
			volumeID: testVolumeIDNested,
			resp: &nfsVolume{
				id:      testVolumeIDNested,
				server:  testServer,
				baseDir: testBaseDirNested,
				subDir:  testCSIVolume,
			},
			expectErr: false,
		},
		{
			name:     "valid request nested baseDir with newTestVolumeIDNested",
			volumeID: newTestVolumeIDNested,
			resp: &nfsVolume{
				id:      newTestVolumeIDNested,
				server:  testServer,
				baseDir: testBaseDirNested,
				subDir:  testCSIVolume,
			},
			expectErr: false,
		},
		{
			name:     "valid request nested baseDir with newTestVolumeIDNested",
			volumeID: newTestVolumeIDUUID,
			resp: &nfsVolume{
				id:      newTestVolumeIDUUID,
				server:  testServer,
				baseDir: testBaseDir,
				subDir:  testCSIVolume,
				uuid:    "uuid",
			},
			expectErr: false,
		},
		{
			name:     "valid request nested ondelete retain",
			volumeID: newTestVolumeOnDeleteRetain,
			resp: &nfsVolume{
				id:       newTestVolumeOnDeleteRetain,
				server:   testServer,
				baseDir:  testBaseDir,
				subDir:   testCSIVolume,
				uuid:     "uuid",
				onDelete: "retain",
			},
			expectErr: false,
		},
		{
			name:     "valid request nested ondelete delete",
			volumeID: newTestVolumeOnDeleteDelete,
			resp: &nfsVolume{
				id:       newTestVolumeOnDeleteDelete,
				server:   testServer,
				baseDir:  testBaseDir,
				subDir:   testCSIVolume,
				uuid:     "uuid",
				onDelete: "delete",
			},
			expectErr: false,
		},
		{
			name:     "valid request nested ondelete archive",
			volumeID: newTestVolumeOnDeleteArchive,
			resp: &nfsVolume{
				id:       newTestVolumeOnDeleteArchive,
				server:   testServer,
				baseDir:  testBaseDir,
				subDir:   testCSIVolume,
				uuid:     "",
				onDelete: "archive",
			},
			expectErr: false,
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			resp, err := getNfsVolFromID(test.volumeID)

			if !test.expectErr && err != nil {
				t.Errorf("test %q failed: %v", test.name, err)
			}
			if test.expectErr && err == nil {
				t.Errorf("test %q failed; got success", test.name)
			}
			if !reflect.DeepEqual(resp, test.resp) {
				t.Errorf("test %q failed: got resp %+v, expected %+v", test.name, resp, test.resp)
			}
		})
	}
}

func TestIsValidVolumeCapabilities(t *testing.T) {
	mountVolumeCapabilities := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
		},
	}
	blockVolumeCapabilities := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Block{
				Block: &csi.VolumeCapability_BlockVolume{},
			},
		},
	}

	cases := []struct {
		desc      string
		volCaps   []*csi.VolumeCapability
		expectErr error
	}{
		{
			volCaps:   mountVolumeCapabilities,
			expectErr: nil,
		},
		{
			volCaps:   blockVolumeCapabilities,
			expectErr: fmt.Errorf("block volume capability not supported"),
		},
		{
			volCaps:   []*csi.VolumeCapability{},
			expectErr: fmt.Errorf("volume capabilities missing in request"),
		},
	}

	for _, test := range cases {
		err := isValidVolumeCapabilities(test.volCaps)
		if !reflect.DeepEqual(err, test.expectErr) {
			t.Errorf("[test: %s] Unexpected error: %v, expected error: %v", test.desc, err, test.expectErr)
		}
	}
}

func TestGetInternalMountPath(t *testing.T) {
	cases := []struct {
		desc            string
		workingMountDir string
		vol             *nfsVolume
		result          string
	}{
		{
			desc:            "nil volume",
			workingMountDir: "/tmp",
			result:          "",
		},
		{
			desc:            "uuid not empty",
			workingMountDir: "/tmp",
			vol: &nfsVolume{
				subDir: "subdir",
				uuid:   "uuid",
			},
			result: filepath.Join("/tmp", "uuid"),
		},
		{
			desc:            "uuid empty",
			workingMountDir: "/tmp",
			vol: &nfsVolume{
				subDir: "subdir",
				uuid:   "",
			},
			result: filepath.Join("/tmp", "subdir"),
		},
	}

	for _, test := range cases {
		path, err := getInternalMountPath(test.workingMountDir, test.vol)
		assert.NoError(t, err)
		assert.Equal(t, path, test.result)
	}
}

// TestInternalPathContainment is a defense-in-depth check: even if a traversal
// sequence slips past the ID/parameter validation, the internal path builders
// must refuse to resolve a path outside workingMountDir.
func TestInternalPathContainment(t *testing.T) {
	cases := []struct {
		desc      string
		vol       *nfsVolume
		expectErr bool
	}{
		{
			desc: "clean subDir/uuid stays within base",
			vol:  &nfsVolume{subDir: "subdir", uuid: "uuid"},
		},
		{
			desc:      "uuid escapes base",
			vol:       &nfsVolume{subDir: "subdir", uuid: "../../../etc"},
			expectErr: true,
		},
		{
			desc:      "subDir escapes base (empty uuid)",
			vol:       &nfsVolume{subDir: "../../../etc"},
			expectErr: true,
		},
		{
			desc:      "subDir escapes base via nested traversal",
			vol:       &nfsVolume{subDir: "a/../../../etc", uuid: "uuid"},
			expectErr: true,
		},
		{
			// A malformed ID with empty subDir and uuid would collapse the
			// internal path to workingMountDir itself; deletion must not run
			// os.RemoveAll on the mounted share root.
			desc:      "empty subDir and uuid must not resolve to base",
			vol:       &nfsVolume{},
			expectErr: true,
		},
	}

	for _, test := range cases {
		t.Run(test.desc, func(t *testing.T) {
			_, mErr := getInternalMountPath("/tmp", test.vol)
			_, vErr := getInternalVolumePath("/tmp", test.vol)
			if test.expectErr {
				// At least one builder must reject; the escaping component may be
				// subDir (only caught by getInternalVolumePath) or uuid (caught
				// by both).
				assert.True(t, mErr != nil || vErr != nil, "expected containment error")
			} else {
				assert.NoError(t, mErr)
				assert.NoError(t, vErr)
			}
		})
	}
}

func TestNewNFSSnapshot(t *testing.T) {
	validVol := &nfsVolume{server: "nfs-server", baseDir: "share", subDir: "subdir", uuid: "vol-uuid"}
	cases := []struct {
		desc      string
		name      string
		params    map[string]string
		vol       *nfsVolume
		expectErr bool
	}{
		{
			desc:   "valid snapshot",
			name:   "snap-name",
			params: map[string]string{paramServer: "nfs-server", paramShare: "share"},
			vol:    validVol,
		},
		{
			desc:      "share with path traversal should be rejected",
			name:      "snap-name",
			params:    map[string]string{paramServer: "nfs-server", paramShare: "/exports/../../../etc"},
			vol:       validVol,
			expectErr: true,
		},
	}

	for _, test := range cases {
		t.Run(test.desc, func(t *testing.T) {
			_, err := newNFSSnapshot(test.name, test.params, test.vol)
			if test.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestNewNFSVolume(t *testing.T) {
	cases := []struct {
		desc      string
		name      string
		size      int64
		params    map[string]string
		expectVol *nfsVolume
		expectErr error
	}{
		{
			desc: "subDir is specified",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				paramServer: "//nfs-server.default.svc.cluster.local",
				paramShare:  "share",
				paramSubDir: "subdir",
			},
			expectVol: &nfsVolume{
				id:       "nfs-server.default.svc.cluster.local#share#subdir#pv-name#",
				server:   "//nfs-server.default.svc.cluster.local",
				baseDir:  "share",
				subDir:   "subdir",
				size:     100,
				uuid:     "pv-name",
				onDelete: "delete",
			},
		},
		{
			desc: "subDir with pv/pvc metadata is specified",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				paramServer:     "//nfs-server.default.svc.cluster.local",
				paramShare:      "share",
				paramSubDir:     fmt.Sprintf("subdir-%s-%s-%s", pvcNameMetadata, pvcNamespaceMetadata, pvNameMetadata),
				pvcNameKey:      "pvcname",
				pvcNamespaceKey: "pvcnamespace",
				pvNameKey:       "pvname",
			},
			expectVol: &nfsVolume{
				id:       "nfs-server.default.svc.cluster.local#share#subdir-pvcname-pvcnamespace-pvname#pv-name#",
				server:   "//nfs-server.default.svc.cluster.local",
				baseDir:  "share",
				subDir:   "subdir-pvcname-pvcnamespace-pvname",
				size:     100,
				uuid:     "pv-name",
				onDelete: "delete",
			},
		},
		{
			desc: "subDir not specified",
			name: "pv-name",
			size: 200,
			params: map[string]string{
				paramServer: "//nfs-server.default.svc.cluster.local",
				paramShare:  "share",
			},
			expectVol: &nfsVolume{
				id:       "nfs-server.default.svc.cluster.local#share#pv-name##",
				server:   "//nfs-server.default.svc.cluster.local",
				baseDir:  "share",
				subDir:   "pv-name",
				size:     200,
				uuid:     "",
				onDelete: "delete",
			},
		},
		{
			desc:      "server value is empty",
			params:    map[string]string{},
			expectVol: nil,
			expectErr: fmt.Errorf("%s is a required parameter", paramServer),
		},
		{
			desc: "invalid onDelete value",
			params: map[string]string{
				paramServer:   "//nfs-server.default.svc.cluster.local",
				paramShare:    "share",
				paramOnDelete: "invalid",
			},
			expectVol: nil,
			expectErr: fmt.Errorf("invalid value %s for OnDelete, supported values are %v", "invalid", supportedOnDeleteValues),
		},
		{
			desc: "subDir with path traversal should be rejected",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				paramServer: "//nfs-server.default.svc.cluster.local",
				paramShare:  "share",
				paramSubDir: "../../etc/shadow",
			},
			expectVol: nil,
			expectErr: fmt.Errorf("invalid subDir %q: path contains directory traversal sequence", "../../etc/shadow"),
		},
		{
			desc: "share with path traversal should be rejected",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				paramServer: "//nfs-server.default.svc.cluster.local",
				paramShare:  "/exports/../../../etc",
				paramSubDir: "data",
			},
			expectVol: nil,
			expectErr: fmt.Errorf("invalid share %q: path contains directory traversal sequence", "/exports/../../../etc"),
		},
		{
			// The raw subDir template contains no "..": the traversal only
			// appears after pvc metadata substitution, so validation must run
			// against the expanded value.
			desc: "subDir traversal injected via metadata substitution should be rejected",
			name: "pv-name",
			size: 100,
			params: map[string]string{
				paramServer: "//nfs-server.default.svc.cluster.local",
				paramShare:  "share",
				paramSubDir: fmt.Sprintf("%s/data", pvcNameMetadata),
				pvcNameKey:  "..",
			},
			expectVol: nil,
			expectErr: fmt.Errorf("invalid subDir %q: path contains directory traversal sequence", "../data"),
		},
	}

	for _, test := range cases {
		vol, err := newNFSVolume(test.name, test.size, test.params, "delete")
		if !reflect.DeepEqual(err, test.expectErr) {
			t.Errorf("[test: %s] Unexpected error: %v, expected error: %v", test.desc, err, test.expectErr)
		}
		if !reflect.DeepEqual(vol, test.expectVol) {
			t.Errorf("[test: %s] Unexpected vol: %v, expected vol: %v", test.desc, vol, test.expectVol)
		}
	}
}

func TestCreateVolumeCloneFromExportRoot(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("volume cloning requires Linux")
	}
	workingDir := t.TempDir()
	cs := initTestControllerWithOptions(&DriverOptions{WorkingMountDir: workingDir, MountPermissions: 0755})

	// The fake mounter leaves local directories in place, so populate the
	// source export at its internal mount path before issuing the request.
	const sourceID = "test-server#source-export##source-uuid"
	sourceRoot := filepath.Join(workingDir, "source-uuid")
	if err := os.MkdirAll(filepath.Join(sourceRoot, "nested"), 0755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"root-file":                     "data at the export root",
		filepath.Join("nested", "file"): "nested source data",
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(sourceRoot, name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	req := &csi.CreateVolumeRequest{
		Name: "destination-volume",
		VolumeCapabilities: []*csi.VolumeCapability{{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
		}},
		Parameters: map[string]string{
			paramServer: testServer,
			paramShare:  "destination-export",
		},
		VolumeContentSource: &csi.VolumeContentSource{
			Type: &csi.VolumeContentSource_Volume{
				Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: sourceID},
			},
		},
	}
	resp, err := cs.CreateVolume(context.Background(), req)
	if err != nil {
		t.Fatalf("CreateVolume from export root failed: %v", err)
	}
	if resp.GetVolume().GetContentSource().GetVolume().GetVolumeId() != sourceID {
		t.Fatalf("unexpected clone content source: %v", resp)
	}
	if got := resp.GetVolume().GetVolumeContext()[paramSubDir]; got != req.Name {
		t.Fatalf("destination subdirectory = %q, want %q", got, req.Name)
	}
	// An omitted destination subdirectory must still default to the volume
	// name; only the empty SOURCE subdirectory denotes the export root.
	destinationRoot := filepath.Join(workingDir, req.Name, req.Name)
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(destinationRoot, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("cloned %s = %q, want %q", name, got, want)
		}
	}
	var mountedSources []string
	for _, action := range cs.Driver.ns.mounter.(*mount.FakeMounter).GetLog() {
		if action.Action == "mount" {
			mountedSources = append(mountedSources, action.Source)
		}
	}
	assert.Contains(t, mountedSources, "test-server:/source-export")
	assert.Contains(t, mountedSources, "test-server:/destination-export")
}

func TestCopyVolume(t *testing.T) {
	cases := []struct {
		desc      string
		req       *csi.CreateVolumeRequest
		dstVol    *nfsVolume
		expectErr bool
		prepare   func() error
		cleanup   func() error
	}{
		{
			desc:      "copy volume from valid volume",
			expectErr: runtime.GOOS != "linux",
			req: &csi.CreateVolumeRequest{
				Name: "snapshot-name",
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Volume{
						Volume: &csi.VolumeContentSource_VolumeSource{
							VolumeId: "nfs-server.default.svc.cluster.local#share#source-subdir#src-pv-name",
						},
					},
				},
			},
			dstVol: &nfsVolume{
				id:      "nfs-server.default.svc.cluster.local#share#subdir#dst-pv-name",
				server:  "//nfs-server.default.svc.cluster.local",
				baseDir: "share",
				subDir:  "subdir",
				uuid:    "dst-pv-name",
			},
			prepare: func() error { return os.MkdirAll("/tmp/src-pv-name/source-subdir", 0777) },
			cleanup: func() error { return os.RemoveAll("/tmp/src-pv-name") },
		},
		{
			desc:      "copy volume from valid snapshot",
			expectErr: runtime.GOOS != "linux",
			req: &csi.CreateVolumeRequest{
				Name: "snapshot-name",
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Snapshot{
						Snapshot: &csi.VolumeContentSource_SnapshotSource{
							SnapshotId: "nfs-server.default.svc.cluster.local#share#snapshot-name#snapshot-name#src-pv-name",
						},
					},
				},
			},
			dstVol: &nfsVolume{
				id:      "nfs-server.default.svc.cluster.local#share#subdir#dst-pv-name",
				server:  "//nfs-server.default.svc.cluster.local",
				baseDir: "share",
				subDir:  "subdir",
				uuid:    "dst-pv-name",
			},
			prepare: func() error {
				if err := os.MkdirAll("/tmp/snapshot-name/snapshot-name", 0777); err != nil {
					return err
				}
				file, err := os.Create("/tmp/snapshot-name/snapshot-name/src-pv-name.tar.gz")
				if err != nil {
					return err
				}
				defer file.Close()
				gzipWriter := gzip.NewWriter(file)
				defer gzipWriter.Close()
				tarWriter := tar.NewWriter(gzipWriter)
				defer tarWriter.Close()
				body := "test file"
				hdr := &tar.Header{
					Name: "test.txt",
					Mode: 0777,
					Size: int64(len(body)),
				}
				if err := tarWriter.WriteHeader(hdr); err != nil {
					return err
				}
				if _, err := tarWriter.Write([]byte(body)); err != nil {
					return err
				}
				return nil
			},
			cleanup: func() error { return os.RemoveAll("/tmp/snapshot-name") },
		},
		{
			desc: "copy volume missing source id",
			req: &csi.CreateVolumeRequest{
				Name: "snapshot-name",
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Volume{
						Volume: &csi.VolumeContentSource_VolumeSource{
							VolumeId: "nfs-server.default.svc.cluster.local#share#subdir#src-pv-name",
						},
					},
				},
			},
			dstVol: &nfsVolume{
				server:  "//nfs-server.default.svc.cluster.local",
				baseDir: "share",
				subDir:  "subdir",
				uuid:    "dst-pv-name",
			},
			expectErr: true,
		},
		{
			desc: "copy volume missing dst",
			req: &csi.CreateVolumeRequest{
				Name: "snapshot-name",
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Volume{
						Volume: &csi.VolumeContentSource_VolumeSource{},
					},
				},
			},
			dstVol: &nfsVolume{
				id:      "nfs-server.default.svc.cluster.local#share#subdir#dst-pv-name",
				server:  "//nfs-server.default.svc.cluster.local",
				baseDir: "share",
				subDir:  "subdir",
				uuid:    "dst-pv-name",
			},
			expectErr: true,
		},
		{
			desc: "copy volume from broken snapshot",
			req: &csi.CreateVolumeRequest{
				Name: "snapshot-name",
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Snapshot{
						Snapshot: &csi.VolumeContentSource_SnapshotSource{
							SnapshotId: "nfs-server.default.svc.cluster.local#share#snapshot-name#snapshot-name#src-pv-name",
						},
					},
				},
			},
			dstVol: &nfsVolume{
				id:      "nfs-server.default.svc.cluster.local#share#subdir#dst-pv-name",
				server:  "//nfs-server.default.svc.cluster.local",
				baseDir: "share",
				subDir:  "subdir",
				uuid:    "dst-pv-name",
			},
			expectErr: true,
		},
		{
			desc: "copy volume from missing snapshot",
			req: &csi.CreateVolumeRequest{
				Name: "snapshot-name",
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Snapshot{
						Snapshot: &csi.VolumeContentSource_SnapshotSource{},
					},
				},
			},
			dstVol: &nfsVolume{
				id:      "nfs-server.default.svc.cluster.local#share#subdir#dst-pv-name",
				server:  "//nfs-server.default.svc.cluster.local",
				baseDir: "share",
				subDir:  "subdir",
				uuid:    "dst-pv-name",
			},
			expectErr: true,
		},
		{
			desc: "copy volume from snapshot into missing dst volume",
			req: &csi.CreateVolumeRequest{
				Name: "snapshot-name",
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Snapshot{
						Snapshot: &csi.VolumeContentSource_SnapshotSource{},
					},
				},
			},
			dstVol: &nfsVolume{
				server:  "//nfs-server.default.svc.cluster.local",
				baseDir: "share",
				subDir:  "subdir",
				uuid:    "dst-pv-name",
			},
			expectErr: true,
		},
	}
	for _, test := range cases {
		t.Run(test.desc, func(t *testing.T) {
			if test.prepare != nil {
				if err := test.prepare(); err != nil {
					t.Errorf(`[test: %s] prepare failed: "%v"`, test.desc, err)
				}
			}
			cs := initTestController(t)
			err := cs.copyVolume(context.TODO(), test.req, test.dstVol)
			if (err == nil) == test.expectErr {
				t.Errorf(`[test: %s] Error expectation mismatch, expected error: "%v", received: %q`, test.desc, test.expectErr, err)
			}
			if test.desc == "copy volume from valid snapshot" && runtime.GOOS != "linux" {
				if err == nil || !strings.Contains(err.Error(), "confined snapshot restore is supported only on Linux") {
					t.Errorf("expected unsupported restore error, got: %v", err)
				}
			}
			if test.cleanup != nil {
				if err := test.cleanup(); err != nil {
					t.Errorf(`[test: %s] cleanup failed: "%v"`, test.desc, err)
				}
			}
		})
	}
}

func TestCreateSnapshot(t *testing.T) {
	requireSnapshotPacking(t)
	cases := []struct {
		desc      string
		req       *csi.CreateSnapshotRequest
		expResp   *csi.CreateSnapshotResponse
		expectErr bool
		prepare   func() error
		cleanup   func() error
	}{
		{
			desc: "create snapshot with valid request",
			req: &csi.CreateSnapshotRequest{
				SourceVolumeId: "nfs-server.default.svc.cluster.local#share#subdir#src-pv-name",
				Name:           "snapshot-name",
				Parameters:     map[string]string{"mountOptions": "nfsvers=4.1,sec=sys"},
			},
			expResp: &csi.CreateSnapshotResponse{
				Snapshot: &csi.Snapshot{
					SnapshotId:     "nfs-server.default.svc.cluster.local#share#snapshot-name#snapshot-name#src-pv-name",
					SourceVolumeId: "nfs-server.default.svc.cluster.local#share#subdir#src-pv-name",
					ReadyToUse:     true,
					SizeBytes:      1,                 // doesn't match exact size, just denotes non-zero size expected
					CreationTime:   timestamppb.Now(), // doesn't match exact timestamp, just denotes non-zero ts expected
				},
			},
			prepare: func() error { return os.MkdirAll("/tmp/src-pv-name/subdir", 0777) },
			cleanup: func() error { return os.RemoveAll("/tmp/src-pv-name") },
		},
		{
			desc: "create snapshot from nonexisting volume",
			req: &csi.CreateSnapshotRequest{
				SourceVolumeId: "nfs-server.default.svc.cluster.local#share#subdir#src-pv-name",
				Name:           "snapshot-nonexisting",
			},
			expectErr: true,
		},
		{
			desc: "create snapshot with non supported parameters",
			req: &csi.CreateSnapshotRequest{
				SourceVolumeId: "nfs-server.default.svc.cluster.local#share#subdir#src-pv-name",
				Name:           "snapshot-name",
				Parameters:     map[string]string{"unknown": "value"},
			},
			expectErr: true,
		},
	}
	for _, test := range cases {
		t.Run(test.desc, func(t *testing.T) {
			if test.prepare != nil {
				if err := test.prepare(); err != nil {
					t.Errorf(`[test: %s] prepare failed: "%v"`, test.desc, err)
				}
			}
			cs := initTestController(t)
			resp, err := cs.CreateSnapshot(context.TODO(), test.req)
			if (err == nil) == test.expectErr {
				t.Errorf(`[test: %s] Error expectation mismatch, expected error: "%v", received: %q`, test.desc, test.expectErr, err)
			}
			if err := matchCreateSnapshotResponse(test.expResp, resp); err != nil {
				t.Errorf("[test: %s] failed %q: got resp %+v, expected %+v", test.desc, err, resp, test.expResp)
			}
			if test.cleanup != nil {
				if err := test.cleanup(); err != nil {
					t.Errorf(`[test: %s] cleanup failed: "%v"`, test.desc, err)
				}
			}
		})
	}
}

func TestDeleteSnapshot(t *testing.T) {
	cases := []struct {
		desc      string
		req       *csi.DeleteSnapshotRequest
		expResp   *csi.DeleteSnapshotResponse
		expectErr bool
		prepare   func() error
		cleanup   func() error
	}{
		{
			desc: "delete valid snapshot",
			req: &csi.DeleteSnapshotRequest{
				SnapshotId: "nfs-server.default.svc.cluster.local#share#snapshot-name#snapshot-name#src-pv-name",
			},
			expResp: &csi.DeleteSnapshotResponse{},
			prepare: func() error {
				if err := os.MkdirAll("/tmp/snapshot-name/snapshot-name/", 0777); err != nil {
					return err
				}
				f, err := os.OpenFile("/tmp/snapshot-name/snapshot-name/src-pv-name.tar.gz", os.O_CREATE, 0777)
				if err != nil {
					return err
				}
				return f.Close()
			},
			cleanup: func() error { return os.RemoveAll("/tmp/snapshot-name") },
		},
		{
			desc: "delete nonexisting snapshot",
			req: &csi.DeleteSnapshotRequest{
				SnapshotId: "nfs-server.default.svc.cluster.local#share#snapshot-name#snapshot-name#src-pv-name",
			},
			expResp: &csi.DeleteSnapshotResponse{},
		},
		{
			desc: "delete snapshot with improper id",
			req: &csi.DeleteSnapshotRequest{
				SnapshotId: "incorrect-snap-id",
			},
			expResp: &csi.DeleteSnapshotResponse{},
		},
		{
			desc: "delete valid snapshot with mount options",
			req: &csi.DeleteSnapshotRequest{
				SnapshotId: "nfs-server.default.svc.cluster.local#share#snapshot-name#snapshot-name#src-pv-name",
				Secrets:    map[string]string{"mountoptions": "nfsvers=4.1"},
			},
			expResp: &csi.DeleteSnapshotResponse{},
			prepare: func() error {
				if err := os.MkdirAll("/tmp/snapshot-name/snapshot-name/", 0777); err != nil {
					return err
				}
				f, err := os.OpenFile("/tmp/snapshot-name/snapshot-name/src-pv-name.tar.gz", os.O_CREATE, 0777)
				if err != nil {
					return err
				}
				return f.Close()
			},
			cleanup: func() error { return os.RemoveAll("/tmp/snapshot-name") },
		},
	}
	for _, test := range cases {
		t.Run(test.desc, func(t *testing.T) {
			if test.prepare != nil {
				if err := test.prepare(); err != nil {
					t.Errorf(`[test: %s] prepare failed: "%v"`, test.desc, err)
				}
			}
			cs := initTestController(t)
			resp, err := cs.DeleteSnapshot(context.TODO(), test.req)
			if (err == nil) == test.expectErr {
				t.Errorf(`[test: %s] Error expectation mismatch, expected error: "%v", received: %q`, test.desc, test.expectErr, err)
			}
			if !reflect.DeepEqual(test.expResp, resp) {
				t.Errorf("[test: %s] got resp %+v, expected %+v", test.desc, resp, test.expResp)
			}
			if test.cleanup != nil {
				if err := test.cleanup(); err != nil {
					t.Errorf(`[test: %s] cleanup failed: "%v"`, test.desc, err)
				}
			}
		})
	}
}

func TestControllerExpandVolume(t *testing.T) {
	testCases := []struct {
		name     string
		testFunc func(t *testing.T)
	}{
		{
			name: "volume ID missing",
			testFunc: func(t *testing.T) {
				d := initTestController(t)
				req := &csi.ControllerExpandVolumeRequest{}
				_, err := d.ControllerExpandVolume(context.Background(), req)
				expectedErr := status.Error(codes.InvalidArgument, "Volume ID missing in request")
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
		{
			name: "Capacity Range missing",
			testFunc: func(t *testing.T) {
				d := initTestController(t)
				req := &csi.ControllerExpandVolumeRequest{
					VolumeId: "unit-test",
				}
				_, err := d.ControllerExpandVolume(context.Background(), req)
				expectedErr := status.Error(codes.InvalidArgument, "Capacity Range missing in request")
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
		{
			name: "Error = nil",
			testFunc: func(t *testing.T) {
				d := initTestController(t)
				req := &csi.ControllerExpandVolumeRequest{
					VolumeId: "unit-test",
					CapacityRange: &csi.CapacityRange{
						RequiredBytes: 10000,
					},
				}
				_, err := d.ControllerExpandVolume(context.Background(), req)
				if !reflect.DeepEqual(err, nil) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, nil)
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, tc.testFunc)
	}
}

func matchCreateSnapshotResponse(e, r *csi.CreateSnapshotResponse) error {
	if e == nil && r == nil {
		return nil
	}
	if e == nil || e.Snapshot == nil {
		return fmt.Errorf("expected nil response")
	}
	if r == nil || r.Snapshot == nil {
		return fmt.Errorf("unexpected nil response")
	}
	es, rs := e.Snapshot, r.Snapshot

	var errs []string
	// comparing ts and size just for presence, not the exact value
	if es.CreationTime.IsValid() != rs.CreationTime.IsValid() {
		errs = append(errs, "CreationTime")
	}
	if (es.SizeBytes == 0) != (rs.SizeBytes == 0) {
		errs = append(errs, "SizeBytes")
	}
	// comparing remaining fields for exact match
	if es.ReadyToUse != rs.ReadyToUse {
		errs = append(errs, "ReadyToUse")
	}
	if es.SnapshotId != rs.SnapshotId {
		errs = append(errs, "SnapshotId")
	}
	if es.SourceVolumeId != rs.SourceVolumeId {
		errs = append(errs, "SourceVolumeId")
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("mismatch CreateSnapshotResponse in fields: %v", strings.Join(errs, ", "))
}

func initTestControllerWithOptions(opts *DriverOptions) *ControllerServer {
	mounter := &mount.FakeMounter{MountPoints: []mount.MountPoint{}}
	if opts.WorkingMountDir == "" {
		opts.WorkingMountDir = "/tmp"
	}
	driver := NewDriver(opts)
	driver.ns = NewNodeServer(driver, mounter)
	cs := NewControllerServer(driver)
	return cs
}

func TestCreateSnapshotWithoutCompression(t *testing.T) {
	requireSnapshotPacking(t)
	// Test creating a snapshot without compression
	cs := initTestControllerWithOptions(&DriverOptions{
		WorkingMountDir:           "/tmp",
		MountPermissions:          0777,
		EnableSnapshotCompression: false,
	})

	// Setup: create source directory
	srcPath := "/tmp/src-pv-name-no-compress/subdir"
	if err := os.MkdirAll(srcPath, 0777); err != nil {
		t.Fatalf("failed to create source directory: %v", err)
	}
	defer func() { _ = os.RemoveAll("/tmp/src-pv-name-no-compress") }()

	req := &csi.CreateSnapshotRequest{
		SourceVolumeId: "nfs-server.default.svc.cluster.local#share#subdir#src-pv-name-no-compress",
		Name:           "snapshot-name-no-compress",
	}

	resp, err := cs.CreateSnapshot(context.TODO(), req)
	if err != nil {
		t.Fatalf("CreateSnapshot failed: %v", err)
	}

	if resp == nil || resp.Snapshot == nil {
		t.Fatalf("CreateSnapshot returned nil response")
	}

	// Check that the snapshot was created with .tar extension (not .tar.gz)
	snapPath := "/tmp/snapshot-name-no-compress/snapshot-name-no-compress/src-pv-name-no-compress.tar"
	if _, err := os.Stat(snapPath); os.IsNotExist(err) {
		t.Errorf("expected uncompressed snapshot archive at %s, but it does not exist", snapPath)
	}

	// Cleanup
	_ = os.RemoveAll("/tmp/snapshot-name-no-compress")
}

func TestCreateSnapshotWithDifferentShareInSnapshotClass(t *testing.T) {
	requireSnapshotPacking(t)
	// Test that CreateSnapshot succeeds when VolumeSnapshotClass specifies
	// a different server/share than the source volume. This verifies that
	// the source volume mount uses server/share from the volumeHandle,
	// not from the snapshot class parameters.
	cs := initTestController(t)

	// Setup: create source directory matching the source volume path
	srcPath := "/tmp/src-pv-cross-share/subdir"
	if err := os.MkdirAll(srcPath, 0777); err != nil {
		t.Fatalf("failed to create source directory: %v", err)
	}
	defer func() { _ = os.RemoveAll("/tmp/src-pv-cross-share") }()
	defer func() { _ = os.RemoveAll("/tmp/snapshot-cross-share") }()

	// Snapshot class parameters specify a DIFFERENT server/share than the source volume.
	// Note: share value omits leading '/' consistent with paramShare convention in this repo.
	req := &csi.CreateSnapshotRequest{
		SourceVolumeId: "nfs-server.default.svc.cluster.local#share#subdir#src-pv-cross-share",
		Name:           "snapshot-cross-share",
		Parameters: map[string]string{
			paramServer: "other-nfs-server.default.svc.cluster.local",
			paramShare:  "different-share",
		},
	}

	resp, err := cs.CreateSnapshot(context.TODO(), req)
	if err != nil {
		t.Fatalf("CreateSnapshot failed with cross-share snapshot class: %v", err)
	}

	if resp == nil || resp.Snapshot == nil {
		t.Fatalf("CreateSnapshot returned nil response")
	}

	// Verify the snapshot was created successfully
	expectedSourceVolumeID := "nfs-server.default.svc.cluster.local#share#subdir#src-pv-cross-share"
	if resp.Snapshot.SourceVolumeId != expectedSourceVolumeID {
		t.Errorf("expected SourceVolumeId %q, got %q", expectedSourceVolumeID, resp.Snapshot.SourceVolumeId)
	}

	// Verify that the FakeMounter was called with the correct mount sources:
	// - source volume mount should use the source volume's server/share
	// - snapshot volume mount should use the snapshot class's server/share
	fakeMounter := cs.Driver.ns.mounter.(*mount.FakeMounter)
	mountLog := fakeMounter.GetLog()

	var foundSourceMount, foundSnapMount bool
	for _, action := range mountLog {
		if action.Action != "mount" {
			continue
		}
		// Source volume mount: server from volumeHandle, share from volumeHandle
		// Use filepath.ToSlash to normalize Windows backslash separators
		normalizedSource := filepath.ToSlash(action.Source)
		if normalizedSource == "nfs-server.default.svc.cluster.local:/share" {
			foundSourceMount = true
		}
		// Snapshot destination mount: server/share from snapshot class parameters
		if normalizedSource == "other-nfs-server.default.svc.cluster.local:/different-share" {
			foundSnapMount = true
		}
	}
	if !foundSourceMount {
		t.Errorf("expected source volume mount with source %q, mount log: %+v",
			"nfs-server.default.svc.cluster.local:/share", mountLog)
	}
	if !foundSnapMount {
		t.Errorf("expected snapshot destination mount with source %q, mount log: %+v",
			"other-nfs-server.default.svc.cluster.local:/different-share", mountLog)
	}

	// Verify the snapshot archive file was created
	archivePath := "/tmp/snapshot-cross-share/snapshot-cross-share/src-pv-cross-share.tar.gz"
	if _, err := os.Stat(archivePath); os.IsNotExist(err) {
		t.Errorf("expected snapshot archive at %s, but it does not exist", archivePath)
	}
}

func TestCopyVolumeFromUncompressedSnapshot(t *testing.T) {
	requireSnapshotRestore(t)
	// Create an uncompressed snapshot archive and test restoration
	srcPath := "/tmp/uncompressed-snapshot-test/uncompressed-snapshot-test"
	if err := os.MkdirAll(srcPath, 0777); err != nil {
		t.Fatalf("failed to create snapshot directory: %v", err)
	}
	defer func() { _ = os.RemoveAll("/tmp/uncompressed-snapshot-test") }()

	// Create an uncompressed tar archive
	archivePath := filepath.Join(srcPath, "src-vol.tar")
	file, err := os.Create(archivePath)
	if err != nil {
		t.Fatalf("failed to create tar archive: %v", err)
	}
	defer file.Close()

	tarWriter := tar.NewWriter(file)
	body := "test content for uncompressed snapshot"
	hdr := &tar.Header{
		Name: "test.txt",
		Mode: 0644,
		Size: int64(len(body)),
	}
	if err := tarWriter.WriteHeader(hdr); err != nil {
		t.Fatalf("failed to write tar header: %v", err)
	}
	if _, err := tarWriter.Write([]byte(body)); err != nil {
		t.Fatalf("failed to write tar content: %v", err)
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatalf("failed to close tar writer: %v", err)
	}
	file.Close()

	// Test copying from uncompressed snapshot
	cs := initTestController(t)

	req := &csi.CreateVolumeRequest{
		Name: "restored-volume",
		VolumeContentSource: &csi.VolumeContentSource{
			Type: &csi.VolumeContentSource_Snapshot{
				Snapshot: &csi.VolumeContentSource_SnapshotSource{
					SnapshotId: "nfs-server.default.svc.cluster.local#share#uncompressed-snapshot-test#uncompressed-snapshot-test#src-vol",
				},
			},
		},
	}

	dstVol := &nfsVolume{
		id:      "nfs-server.default.svc.cluster.local#share#subdir#dst-pv-name-restored",
		server:  "//nfs-server.default.svc.cluster.local",
		baseDir: "share",
		subDir:  "subdir",
		uuid:    "dst-pv-name-restored",
	}

	// Create destination directory
	dstPath := filepath.Join("/tmp", dstVol.uuid, dstVol.subDir)
	if err := os.MkdirAll(dstPath, 0777); err != nil {
		t.Fatalf("failed to create destination directory: %v", err)
	}
	defer func() { _ = os.RemoveAll("/tmp/dst-pv-name-restored") }()

	err = cs.copyFromSnapshot(context.TODO(), req, dstVol)
	if err != nil {
		t.Fatalf("copyFromSnapshot failed for uncompressed archive: %v", err)
	}

	// Verify file was restored
	restoredFile := filepath.Join(dstPath, "test.txt")
	content, err := os.ReadFile(restoredFile)
	if err != nil {
		t.Fatalf("failed to read restored file: %v", err)
	}
	if string(content) != body {
		t.Errorf("restored content mismatch: got %q, expected %q", string(content), body)
	}
}

// Restore applies ownership through the destination handle before unmounting.
func TestCreateVolumeFromSnapshotWithOwner(t *testing.T) {
	requireSnapshotRestore(t)
	workDir := t.TempDir()
	mounter := &mount.FakeMounter{}
	driver := NewDriver(&DriverOptions{WorkingMountDir: workDir, MountPermissions: 0777})
	driver.ns = NewNodeServer(driver, mounter)
	cs := NewControllerServer(driver)

	snapDir := filepath.Join(workDir, "snap", "snap")
	if err := os.MkdirAll(snapDir, 0755); err != nil {
		t.Fatal(err)
	}
	// Build the archive fixture directly so this restore test does not depend on TarPack.
	archive, err := os.Create(filepath.Join(snapDir, "src-vol.tar"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = archive.Close() })
	tw := tar.NewWriter(archive)
	const content = "data"
	if err := tw.WriteHeader(&tar.Header{Name: "file", Mode: 0600, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}

	uid, gid := os.Getuid(), os.Getgid()
	dstMount := filepath.Join(workDir, testCSIVolume)
	dstPath := filepath.Join(dstMount, testCSIVolume)
	checkedOwner := false
	mounter.UnmountFunc = func(path string) error {
		if path != dstMount {
			return nil
		}
		checkedOwner = true
		gotUID, gotGID, err := fileOwner(dstPath)
		if err != nil || gotUID != uid || gotGID != gid {
			t.Errorf("owner before unmount = %d:%d (err: %v), want %d:%d", gotUID, gotGID, err, uid, gid)
		}
		data, err := os.ReadFile(filepath.Join(dstPath, "file"))
		if err != nil || string(data) != content {
			t.Errorf("restored content before unmount = %q (err: %v), want %q", data, err, content)
		}
		return nil
	}

	_, err = cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name: testCSIVolume,
		VolumeCapabilities: []*csi.VolumeCapability{{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
		}},
		Parameters: map[string]string{paramServer: testServer, paramShare: testBaseDir, paramUID: fmt.Sprint(uid), paramGID: fmt.Sprint(gid)},
		VolumeContentSource: &csi.VolumeContentSource{
			Type: &csi.VolumeContentSource_Snapshot{
				Snapshot: &csi.VolumeContentSource_SnapshotSource{
					SnapshotId: testServer + "#" + testBaseDir + "#snap#snap#src-vol",
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !checkedOwner {
		t.Error("destination ownership was not checked before unmount")
	}
	mounts, unmounts := 0, 0
	for _, action := range mounter.GetLog() {
		if action.Target == dstMount {
			switch action.Action {
			case mount.FakeActionMount:
				mounts++
			case mount.FakeActionUnmount:
				unmounts++
			}
		}
	}
	if mounts != 1 || unmounts != 1 {
		t.Errorf("destination mount/unmount count = %d/%d, want 1/1", mounts, unmounts)
	}
	if len(mounter.MountPoints) != 0 {
		t.Errorf("volumes are still mounted after CreateVolume: %v", mounter.MountPoints)
	}
}

func TestCopyFromSnapshotEnforcesFileSizeLimit(t *testing.T) {
	requireSnapshotRestore(t)
	srcPath := "/tmp/snapshot-limit-test/snapshot-limit-test"
	if err := os.MkdirAll(srcPath, 0777); err != nil {
		t.Fatalf("failed to create snapshot directory: %v", err)
	}
	defer func() { _ = os.RemoveAll("/tmp/snapshot-limit-test") }()

	archivePath := filepath.Join(srcPath, "src-vol.tar")
	file, err := os.Create(archivePath)
	if err != nil {
		t.Fatalf("failed to create tar archive: %v", err)
	}

	tarWriter := tar.NewWriter(file)
	body := "test content for snapshot limit"
	hdr := &tar.Header{
		Name: "test.txt",
		Mode: 0644,
		Size: int64(len(body)),
	}
	if err := tarWriter.WriteHeader(hdr); err != nil {
		t.Fatalf("failed to write tar header: %v", err)
	}
	if _, err := tarWriter.Write([]byte(body)); err != nil {
		t.Fatalf("failed to write tar content: %v", err)
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatalf("failed to close tar writer: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("failed to close archive: %v", err)
	}

	cs := initTestControllerWithOptions(&DriverOptions{
		WorkingMountDir:     "/tmp",
		MountPermissions:    0777,
		MaxSnapshotFileSize: 4,
	})

	req := &csi.CreateVolumeRequest{
		Name: "restored-volume-limit",
		VolumeContentSource: &csi.VolumeContentSource{
			Type: &csi.VolumeContentSource_Snapshot{
				Snapshot: &csi.VolumeContentSource_SnapshotSource{
					SnapshotId: "nfs-server.default.svc.cluster.local#share#snapshot-limit-test#snapshot-limit-test#src-vol",
				},
			},
		},
	}

	dstVol := &nfsVolume{
		id:      "nfs-server.default.svc.cluster.local#share#subdir#dst-pv-limit",
		server:  "//nfs-server.default.svc.cluster.local",
		baseDir: "share",
		subDir:  "subdir",
		uuid:    "dst-pv-limit",
	}

	dstPath := filepath.Join("/tmp", dstVol.uuid, dstVol.subDir)
	if err := os.MkdirAll(dstPath, 0777); err != nil {
		t.Fatalf("failed to create destination directory: %v", err)
	}
	defer func() { _ = os.RemoveAll("/tmp/dst-pv-limit") }()

	err = cs.copyFromSnapshot(context.TODO(), req, dstVol)
	if err == nil {
		t.Fatal("expected copyFromSnapshot to fail when file exceeds max size")
	}
	if !strings.Contains(err.Error(), "exceeds max size") {
		t.Fatalf("expected max size error, got: %v", err)
	}
}

func TestUseTarCommandForSnapshot(t *testing.T) {
	tests := []struct {
		name                    string
		useTarCommandInSnapshot bool
		limits                  TarLimits
		want                    bool
	}{
		{
			name: "cli disabled, no limits -> false",
			want: false,
		},
		{
			name:                    "cli enabled, no limits -> false",
			useTarCommandInSnapshot: true,
			want:                    false,
		},
		{
			name:                    "cli enabled, archive size limit -> false (limits force Go tar)",
			useTarCommandInSnapshot: true,
			limits:                  TarLimits{MaxArchiveSize: 1024},
			want:                    false,
		},
		{
			name:                    "cli enabled, file size limit -> false",
			useTarCommandInSnapshot: true,
			limits:                  TarLimits{MaxFileSize: 512},
			want:                    false,
		},
		{
			name:                    "cli enabled, file count limit -> false",
			useTarCommandInSnapshot: true,
			limits:                  TarLimits{MaxFiles: 8},
			want:                    false,
		},
		{
			name:   "cli disabled, limits set -> false",
			limits: TarLimits{MaxFiles: 8},
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := initTestControllerWithOptions(&DriverOptions{
				WorkingMountDir:         "/tmp",
				UseTarCommandInSnapshot: tt.useTarCommandInSnapshot,
			})
			if got := cs.useTarCommandForSnapshot(tt.limits); got != tt.want {
				t.Fatalf("useTarCommandForSnapshot(%+v) with UseTarCommandInSnapshot=%v = %v, want %v",
					tt.limits, tt.useTarCommandInSnapshot, got, tt.want)
			}
		})
	}
}

func TestArchiveNameWithCompression(t *testing.T) {
	snap := nfsSnapshot{
		src: "test-volume",
	}

	// Test with compression enabled
	nameWithCompression := snap.archiveName(true)
	if nameWithCompression != "test-volume.tar.gz" {
		t.Errorf("expected 'test-volume.tar.gz', got %q", nameWithCompression)
	}

	// Test with compression disabled
	nameWithoutCompression := snap.archiveName(false)
	if nameWithoutCompression != "test-volume.tar" {
		t.Errorf("expected 'test-volume.tar', got %q", nameWithoutCompression)
	}
}

func TestGetNfsVolFromID(t *testing.T) {
	cases := []struct {
		name      string
		volumeID  string
		expected  *nfsVolume
		expectErr bool
	}{
		{
			name:      "empty volume ID",
			volumeID:  "",
			expected:  nil,
			expectErr: true,
		},
		{
			name:      "only server",
			volumeID:  "test-server",
			expected:  nil,
			expectErr: true,
		},
		{
			name:      "missing subDir with slash separator",
			volumeID:  "test-server/test-base-dir",
			expected:  nil,
			expectErr: true,
		},
		{
			name:      "missing subDir with hash separator",
			volumeID:  "test-server#test-base-dir",
			expected:  nil,
			expectErr: true,
		},
		{
			name:      "invalid subDir with directory traversal using slash separator",
			volumeID:  "test-server/test-base-dir/../passwd",
			expected:  nil,
			expectErr: true,
		},
		{
			name:     "valid subDir with directory using slash separator",
			volumeID: "test-server/test-base-dir/foo..bar/passwd",
			expected: &nfsVolume{
				id:      "test-server/test-base-dir/foo..bar/passwd",
				server:  "test-server",
				baseDir: "test-base-dir/foo..bar",
				subDir:  "passwd",
			},
			expectErr: false,
		},
		{
			name:     "valid old format with slash separator",
			volumeID: "test-server/test-base-dir/volume-name",
			expected: &nfsVolume{
				id:      "test-server/test-base-dir/volume-name",
				server:  "test-server",
				baseDir: "test-base-dir",
				subDir:  "volume-name",
			},
			expectErr: false,
		},
		{
			name:     "valid old format with nested baseDir",
			volumeID: "test-server/test/base/dir/volume-name",
			expected: &nfsVolume{
				id:      "test-server/test/base/dir/volume-name",
				server:  "test-server",
				baseDir: "test/base/dir",
				subDir:  "volume-name",
			},
			expectErr: false,
		},
		{
			name:     "valid new format with hash separator - minimal",
			volumeID: "test-server#test-base-dir#volume-name",
			expected: &nfsVolume{
				id:      "test-server#test-base-dir#volume-name",
				server:  "test-server",
				baseDir: "test-base-dir",
				subDir:  "volume-name",
			},
			expectErr: false,
		},
		{
			name:     "valid new format with uuid",
			volumeID: "test-server#test-base-dir#volume-name#uuid-value",
			expected: &nfsVolume{
				id:      "test-server#test-base-dir#volume-name#uuid-value",
				server:  "test-server",
				baseDir: "test-base-dir",
				subDir:  "volume-name",
				uuid:    "uuid-value",
			},
			expectErr: false,
		},
		{
			name:     "valid new format with uuid and onDelete retain",
			volumeID: "test-server#test-base-dir#volume-name#uuid-value#retain",
			expected: &nfsVolume{
				id:       "test-server#test-base-dir#volume-name#uuid-value#retain",
				server:   "test-server",
				baseDir:  "test-base-dir",
				subDir:   "volume-name",
				uuid:     "uuid-value",
				onDelete: "retain",
			},
			expectErr: false,
		},
		{
			name:     "valid new format with uuid and onDelete delete",
			volumeID: "test-server#test-base-dir#volume-name#uuid-value#delete",
			expected: &nfsVolume{
				id:       "test-server#test-base-dir#volume-name#uuid-value#delete",
				server:   "test-server",
				baseDir:  "test-base-dir",
				subDir:   "volume-name",
				uuid:     "uuid-value",
				onDelete: "delete",
			},
			expectErr: false,
		},
		{
			name:     "valid new format with uuid and onDelete archive",
			volumeID: "test-server#test-base-dir#volume-name#uuid-value#archive",
			expected: &nfsVolume{
				id:       "test-server#test-base-dir#volume-name#uuid-value#archive",
				server:   "test-server",
				baseDir:  "test-base-dir",
				subDir:   "volume-name",
				uuid:     "uuid-value",
				onDelete: "archive",
			},
			expectErr: false,
		},
		{
			name:     "valid new format with empty uuid",
			volumeID: "test-server#test-base-dir#volume-name##archive",
			expected: &nfsVolume{
				id:       "test-server#test-base-dir#volume-name##archive",
				server:   "test-server",
				baseDir:  "test-base-dir",
				subDir:   "volume-name",
				uuid:     "",
				onDelete: "archive",
			},
			expectErr: false,
		},
		{
			name:     "valid new format with nested baseDir",
			volumeID: "test-server#test/base/dir#volume-name#uuid",
			expected: &nfsVolume{
				id:      "test-server#test/base/dir#volume-name#uuid",
				server:  "test-server",
				baseDir: "test/base/dir",
				subDir:  "volume-name",
				uuid:    "uuid",
			},
			expectErr: false,
		},
		{
			name:     "valid new format with FQDN server",
			volumeID: "nfs-server.default.svc.cluster.local#share#pvc-12345##",
			expected: &nfsVolume{
				id:       "nfs-server.default.svc.cluster.local#share#pvc-12345##",
				server:   "nfs-server.default.svc.cluster.local",
				baseDir:  "share",
				subDir:   "pvc-12345",
				uuid:     "",
				onDelete: "",
			},
			expectErr: false,
		},
		{
			name:     "valid new format with IP address server",
			volumeID: "192.168.1.100#exports#volume-name#uuid#retain",
			expected: &nfsVolume{
				id:       "192.168.1.100#exports#volume-name#uuid#retain",
				server:   "192.168.1.100",
				baseDir:  "exports",
				subDir:   "volume-name",
				uuid:     "uuid",
				onDelete: "retain",
			},
			expectErr: false,
		},
		{
			name:     "valid format with extra segments",
			volumeID: "test-server#test-base-dir#volume-name#uuid#retain#extra",
			expected: &nfsVolume{
				id:       "test-server#test-base-dir#volume-name#uuid#retain#extra",
				server:   "test-server",
				baseDir:  "test-base-dir",
				subDir:   "volume-name",
				uuid:     "uuid",
				onDelete: "retain",
			},
			expectErr: false,
		},
		{
			name:      "uuid with path traversal should be rejected",
			volumeID:  "test-server#base#subdir#../../etc/shadow#delete",
			expected:  nil,
			expectErr: true,
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			result, err := getNfsVolFromID(test.volumeID)

			if test.expectErr && err == nil {
				t.Errorf("expected error but got nil")
			}
			if !test.expectErr && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(result, test.expected) {
				t.Errorf("got %+v, expected %+v", result, test.expected)
			}
		})
	}
}

func TestGetNfsSnapFromID(t *testing.T) {
	cases := []struct {
		name       string
		snapshotID string
		expected   *nfsSnapshot
		expectErr  bool
	}{
		{
			name:       "empty snapshot ID",
			snapshotID: "",
			expected:   &nfsSnapshot{},
			expectErr:  true,
		},
		{
			name:       "too few segments",
			snapshotID: "test-server#base-dir#snap-uuid",
			expected:   &nfsSnapshot{},
			expectErr:  true,
		},
		{
			name:       "too many segments",
			snapshotID: "test-server#base-dir#snap-uuid#archive-path#archive-name#extra",
			expected:   &nfsSnapshot{},
			expectErr:  true,
		},
		{
			name:       "valid snapshot ID",
			snapshotID: "nfs-server.default.svc.cluster.local#share#snapshot-016f#snapshot-016f#pvc-4bcb",
			expected: &nfsSnapshot{
				id:      "nfs-server.default.svc.cluster.local#share#snapshot-016f#snapshot-016f#pvc-4bcb",
				server:  "nfs-server.default.svc.cluster.local",
				baseDir: "share",
				uuid:    "snapshot-016f",
				src:     "pvc-4bcb",
			},
			expectErr: false,
		},
		{
			name:       "valid snapshot ID with nested baseDir",
			snapshotID: "test-server#test/base/dir#snap-uuid#archive-path#archive-name",
			expected: &nfsSnapshot{
				id:      "test-server#test/base/dir#snap-uuid#archive-path#archive-name",
				server:  "test-server",
				baseDir: "test/base/dir",
				uuid:    "snap-uuid",
				src:     "archive-name",
			},
			expectErr: false,
		},
		{
			name:       "baseDir with path traversal should be rejected",
			snapshotID: "test-server#../../etc#snap-uuid#archive-path#archive-name",
			expected:   nil,
			expectErr:  true,
		},
		{
			name:       "uuid with path traversal should be rejected",
			snapshotID: "test-server#base-dir#../../etc/shadow#archive-path#archive-name",
			expected:   nil,
			expectErr:  true,
		},
		{
			name:       "src with path traversal should be rejected",
			snapshotID: "test-server#base-dir#snap-uuid#archive-path#../../etc/passwd",
			expected:   nil,
			expectErr:  true,
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			result, err := getNfsSnapFromID(test.snapshotID)

			if test.expectErr && err == nil {
				t.Errorf("expected error but got nil")
			}
			if !test.expectErr && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(result, test.expected) {
				t.Errorf("got %+v, expected %+v", result, test.expected)
			}
		})
	}
}
