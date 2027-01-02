/*
Copyright 2017 The Kubernetes Authors.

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

package main

import (
	"flag"
	"os"

	"github.com/kubernetes-csi/csi-driver-nfs/v4/pkg/nfs"

	"k8s.io/klog/v2"
)

var (
	endpoint                     = flag.String("endpoint", "unix://tmp/csi.sock", "CSI endpoint")
	nodeID                       = flag.String("nodeid", "", "node id")
	mountPermissions             = flag.Uint64("mount-permissions", 0, "mounted folder permissions")
	driverName                   = flag.String("drivername", nfs.DefaultDriverName, "name of the driver")
	workingMountDir              = flag.String("working-mount-dir", "/tmp", "working directory for provisioner to mount nfs shares temporarily")
	defaultOnDeletePolicy        = flag.String("default-ondelete-policy", "", "default policy for deleting subdirectory when deleting a volume")
	volStatsCacheExpireInMinutes = flag.Int("vol-stats-cache-expire-in-minutes", 10, "The cache expire time in minutes for volume stats cache")
	removeArchivedVolumePath     = flag.Bool("remove-archived-volume-path", false, "remove archived volume path in DeleteVolume")
	useTarCommandInSnapshot      = flag.Bool("use-tar-command-in-snapshot", false, "use tar command to pack and unpack snapshot data")
	enableSnapshotCompression    = flag.Bool("enable-snapshot-compression", true, "enable compression when creating volume snapshots")
	maxSnapshotArchiveSize       = flag.Int64("max-snapshot-archive-size", 0, "maximum snapshot archive file size in bytes (0 = unlimited)")
	maxSnapshotFileSize          = flag.Int64("max-snapshot-file-size", 0, "maximum uncompressed size in bytes of any file in a snapshot archive (0 = unlimited)")
	maxSnapshotFiles             = flag.Int64("max-snapshot-files", 0, "maximum number of entries in a snapshot archive (0 = unlimited)")
	sidecarGID                   = flag.Int("sidecar-gid", 0, "group that can connect to the CSI socket and write to registration-dir, so that the sidecars can run as non-root (0 = root only)")
	registrationDir              = flag.String("registration-dir", "", "directory where node-driver-registrar creates its socket, given to sidecar-gid")
)

func main() {
	klog.InitFlags(nil)
	_ = flag.Set("logtostderr", "true")
	// Opt into the new klog behavior where -stderrthreshold is honored even
	// when -logtostderr=true (see kubernetes/klog#212, kubernetes/klog#432).
	_ = flag.Set("legacy_stderr_threshold_behavior", "false")
	_ = flag.Set("stderrthreshold", "INFO")
	flag.Parse()
	if *nodeID == "" {
		klog.Warning("nodeid is empty")
	}

	handle()
	os.Exit(0)
}

func handle() {
	driverOptions := nfs.DriverOptions{
		NodeID:                       *nodeID,
		DriverName:                   *driverName,
		Endpoint:                     *endpoint,
		MountPermissions:             *mountPermissions,
		WorkingMountDir:              *workingMountDir,
		DefaultOnDeletePolicy:        *defaultOnDeletePolicy,
		VolStatsCacheExpireInMinutes: *volStatsCacheExpireInMinutes,
		RemoveArchivedVolumePath:     *removeArchivedVolumePath,
		UseTarCommandInSnapshot:      *useTarCommandInSnapshot,
		EnableSnapshotCompression:    *enableSnapshotCompression,
		MaxSnapshotArchiveSize:       *maxSnapshotArchiveSize,
		MaxSnapshotFileSize:          *maxSnapshotFileSize,
		MaxSnapshotFiles:             *maxSnapshotFiles,
		SidecarGID:                   *sidecarGID,
		RegistrationDir:              *registrationDir,
	}
	d := nfs.NewDriver(&driverOptions)
	d.Run(false)
}
