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
	"path"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

// validateCloneMounts runs before mounting or creating destination directories.
// Inode checks cannot compare independent NFS superblocks, so refuse an explicit
// nosharecache request even when server aliases hide an overlapping export.
// Export-relative checks additionally catch overlap across separate mount paths
// and nested exports of the same server. Descriptor checks remain necessary for
// aliases which cannot be identified from the volume IDs alone.
func validateCloneMounts(src, dst *nfsVolume, capabilities []*csi.VolumeCapability) error {
	for _, capability := range capabilities {
		for _, flags := range capability.GetMount().GetMountFlags() {
			for _, flag := range strings.Split(flags, ",") {
				if strings.EqualFold(strings.TrimSpace(flag), "nosharecache") {
					return fmt.Errorf("volume cloning does not support nosharecache: source and destination identities cannot be compared safely")
				}
			}
		}
	}
	normalizeServer := func(server string) string {
		return strings.TrimSuffix(strings.ToLower(strings.Trim(server, "/")), ".")
	}
	if normalizeServer(src.server) != normalizeServer(dst.server) {
		return nil
	}
	srcPath := path.Join("/", src.baseDir, src.subDir)
	dstPath := path.Join("/", dst.baseDir, dst.subDir)
	contains := func(parent, child string) bool {
		return parent == child || strings.HasPrefix(child, strings.TrimSuffix(parent, "/")+"/")
	}
	if contains(srcPath, dstPath) || contains(dstPath, srcPath) {
		return fmt.Errorf("clone source and destination overlap")
	}
	return nil
}

// cloneOptions overrides the cloned root's metadata, not its children.
// A zero mode and unsetOwner leave the corresponding source metadata intact.
type cloneOptions struct {
	mode     uint32
	uid, gid int
}
