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
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestValidateCloneMounts(t *testing.T) {
	for _, tc := range []struct {
		name, srcServer, srcBase, srcSub, dstServer, dstBase, dstSub string
		flags                                                        []string
		wantErr                                                      bool
	}{
		{name: "siblings", srcSub: "src", dstSub: "dst"},
		{name: "prefix is not ancestor", srcSub: "src", dstSub: "src-other"},
		{name: "identical", srcSub: "src", dstSub: "src", wantErr: true},
		{name: "descendant", srcSub: "src", dstSub: "src/dst", wantErr: true},
		{name: "ancestor", srcSub: "src/child", dstSub: "src", wantErr: true},
		{name: "normalized path", srcSub: "src/.", dstSub: "src//dst", wantErr: true},
		{name: "export root", srcSub: ".", dstSub: "dst", wantErr: true},
		{name: "normalized server", srcServer: "//NFS.EXAMPLE.", srcSub: "src", dstServer: "nfs.example", dstSub: "src/dst", wantErr: true},
		{name: "nested exports", srcBase: "export", srcSub: "src", dstBase: "/export/src", dstSub: "dst", wantErr: true},
		{name: "different exports", srcBase: "export1", srcSub: "src", dstBase: "export2", dstSub: "src"},
		{name: "different servers", srcServer: "one", srcSub: "src", dstServer: "two", dstSub: "src"},
		{name: "nosharecache aliases", srcServer: "one", srcSub: "src", dstServer: "alias", dstSub: "dst", flags: []string{"nosharecache"}, wantErr: true},
		{name: "combined mount flags", srcSub: "src", dstSub: "dst", flags: []string{"vers=4.1,nosharecache,hard"}, wantErr: true},
		{name: "conflicting mount flags", srcSub: "src", dstSub: "dst", flags: []string{"nosharecache", "sharecache"}, wantErr: true},
		{name: "safe mount flags", srcSub: "src", dstSub: "dst", flags: []string{"vers=4.1", "sharecache"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &nfsVolume{server: tc.srcServer, baseDir: tc.srcBase, subDir: tc.srcSub}
			dst := &nfsVolume{server: tc.dstServer, baseDir: tc.dstBase, subDir: tc.dstSub}
			caps := []*csi.VolumeCapability{nil, {AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{MountFlags: tc.flags}}}}
			err := validateCloneMounts(src, dst, caps)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateCloneMounts: %v, want error %v", err, tc.wantErr)
			}
		})
	}
}

func TestCopyFromVolumeRejectsUnsafeMountsBeforeCreation(t *testing.T) {
	for _, tc := range []struct {
		name, subdir, message string
		flags                 []string
	}{
		{name: "overlap", subdir: "src/dst", message: "overlap"},
		{name: "nosharecache", subdir: "dst", message: "nosharecache", flags: []string{"nosharecache"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cs := initTestControllerWithOptions(&DriverOptions{WorkingMountDir: root})
			req := &csi.CreateVolumeRequest{
				VolumeContentSource: &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Volume{Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: "server#share#src#source-mount"}}},
				VolumeCapabilities:  []*csi.VolumeCapability{{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{MountFlags: tc.flags}}}},
			}
			dst := &nfsVolume{id: "server#share#" + tc.subdir + "#destination-mount", server: "server", baseDir: "share", subDir: tc.subdir, uuid: "destination-mount"}
			err := cs.copyFromVolume(context.Background(), req, dst)
			if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("unexpected error: %v", err)
			}
			req.Name = "destination-mount"
			req.Parameters = map[string]string{paramServer: "server", paramShare: "share", paramSubDir: tc.subdir}
			req.VolumeCapabilities[0].AccessMode = &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}
			if _, err := cs.CreateVolume(context.Background(), req); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("CreateVolume did not reject unsafe mounts: %v", err)
			}
			for _, name := range []string{"source-mount", "destination-mount"} {
				if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
					t.Fatalf("mount path created before rejection: %s: %v", name, err)
				}
			}
		})
	}
}
