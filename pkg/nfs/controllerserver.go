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
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"k8s.io/klog/v2"
)

// ControllerServer controller server setting
type ControllerServer struct {
	Driver *Driver
	csi.UnimplementedControllerServer
}

// nfsVolume is an internal representation of a volume
// created by the provisioner.
type nfsVolume struct {
	// Volume id
	id string
	// Address of the NFS server.
	// Matches paramServer.
	server string
	// Base directory of the NFS server to create volumes under
	// Matches paramShare.
	baseDir string
	// Subdirectory of the NFS server to create volumes under
	subDir string
	// size of volume
	size int64
	// pv name when subDir is not empty
	uuid string
	// on delete action
	onDelete string
}

// nfsSnapshot is an internal representation of a volume snapshot
// created by the provisioner.
type nfsSnapshot struct {
	// Snapshot id.
	id string
	// Address of the NFS server.
	// Matches paramServer.
	server string
	// Base directory of the NFS server to create snapshots under
	// Matches paramShare.
	baseDir string
	// Snapshot name.
	uuid string
	// Source volume.
	src string
}

func (snap nfsSnapshot) archiveName(enableCompression bool) string {
	if enableCompression {
		return fmt.Sprintf("%v.tar.gz", snap.src)
	}
	return fmt.Sprintf("%v.tar", snap.src)
}

// Ordering of elements in the CSI volume id.
// ID is of the form {server}/{baseDir}/{subDir}.
// TODO: This volume id format limits baseDir and
// subDir to only be one directory deep.
// Adding a new element should always go at the end
// before totalIDElements
const (
	idServer = iota
	idBaseDir
	idSubDir
	idUUID
	idOnDelete
	totalIDElements // Always last
)

// Ordering of elements in the CSI snapshot id.
// ID is of the form {server}/{baseDir}/{snapName}/{srcVolumeName}.
// Adding a new element should always go at the end
// before totalSnapIDElements
const (
	idSnapServer = iota
	idSnapBaseDir
	idSnapUUID
	idSnapArchivePath
	idSnapArchiveName
	totalIDSnapElements // Always last
)

// CreateVolume create a volume
func (cs *ControllerServer) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	name := req.GetName()
	if len(name) == 0 {
		return nil, status.Error(codes.InvalidArgument, "CreateVolume name must be provided")
	}

	if err := isValidVolumeCapabilities(req.GetVolumeCapabilities()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	mountPermissions := cs.Driver.mountPermissions
	uid, gid := unsetOwner, unsetOwner
	reqCapacity := req.GetCapacityRange().GetRequiredBytes()
	parameters := req.GetParameters()
	if parameters == nil {
		parameters = make(map[string]string)
	}
	// validate parameters (case-insensitive)
	for k, v := range parameters {
		switch strings.ToLower(k) {
		case paramServer:
		case paramShare:
		case paramSubDir:
		case paramOnDelete:
		case pvcNamespaceKey:
		case pvcNameKey:
		case pvNameKey:
			// no op
		case mountPermissionsField:
			if v != "" {
				var err error
				if mountPermissions, err = strconv.ParseUint(v, 8, 32); err != nil {
					return nil, status.Errorf(codes.InvalidArgument, "invalid mountPermissions %s in storage class", v)
				}
			}
		case paramUID:
			{
				var err error
				if uid, err = parseOwnerID(paramUID, v); err != nil {
					return nil, status.Error(codes.InvalidArgument, err.Error())
				}
			}
		case paramGID:
			{
				var err error
				if gid, err = parseOwnerID(paramGID, v); err != nil {
					return nil, status.Error(codes.InvalidArgument, err.Error())
				}
			}
		default:
			return nil, status.Errorf(codes.InvalidArgument, "invalid parameter %q in storage class", k)
		}
	}

	if acquired := cs.Driver.volumeLocks.TryAcquire(name); !acquired {
		return nil, status.Errorf(codes.Aborted, volumeOperationAlreadyExistsFmt, name)
	}
	defer cs.Driver.volumeLocks.Release(name)

	nfsVol, err := newNFSVolume(name, reqCapacity, parameters, cs.Driver.defaultOnDeletePolicy)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Validate clone topology before even mounting the destination export.
	isVolumeClone := req.GetVolumeContentSource().GetVolume() != nil
	if isVolumeClone {
		srcVol, err := getNfsVolFromID(req.GetVolumeContentSource().GetVolume().GetVolumeId())
		if err != nil {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		if err := validateCloneMounts(srcVol, nfsVol, req.GetVolumeCapabilities()); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid clone mounts: %v", err)
		}
	}

	volCap := getVolumeCapabilityFromSecret(name, req.GetSecrets())
	if len(req.GetVolumeCapabilities()) > 0 {
		volCap = req.GetVolumeCapabilities()[0]
	}
	// Mount nfs base share so we can create a subdirectory
	if err = cs.internalMount(ctx, nfsVol, parameters, volCap); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to mount nfs server: %v", err)
	}
	defer func() {
		if err = cs.internalUnmount(ctx, nfsVol); err != nil {
			klog.Warningf("failed to unmount nfs server: %v", err)
		}
	}()

	// Volume clones create and update directories through confined handles.
	// Create subdirectory under base-dir
	internalVolumePath, err := getInternalVolumePath(cs.Driver.workingMountDir, nfsVol)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if !isVolumeClone {
		if err = os.MkdirAll(internalVolumePath, 0777); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to make subdirectory: %v", err)
		}

		if mountPermissions > 0 {
			// Reset directory permissions because of umask problems
			if err := chmodIfPermissionMismatch(internalVolumePath, uint32(mountPermissions)); err != nil {
				klog.Warningf("failed to chmod subdirectory: %v", err)
			}
		}
	}
	if isVolumeClone {
		if err := cs.copyFromVolumeWithOptions(ctx, req, nfsVol, cloneOptions{mode: uint32(mountPermissions), uid: uid, gid: gid}); err != nil {
			return nil, err
		}
	} else if req.GetVolumeContentSource() != nil {
		if err := cs.copyVolume(ctx, req, nfsVol); err != nil {
			return nil, err
		}
	}

	// Apply after snapshot restore, which can overwrite the destination owner.
	// Volume clones apply requested ownership through the destination handle.
	if !isVolumeClone {
		if err := chownIfOwnerMismatch(internalVolumePath, uid, gid); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to chown subdirectory: %v", err)
		}
	}
	setKeyValueInMap(parameters, paramSubDir, nfsVol.subDir)
	return &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:      nfsVol.id,
			CapacityBytes: 0, // by setting it to zero, Provisioner will use PVC requested size as PV size
			VolumeContext: parameters,
			ContentSource: req.GetVolumeContentSource(),
		},
	}, nil
}

// DeleteVolume delete a volume
func (cs *ControllerServer) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id is empty")
	}
	nfsVol, err := getNfsVolFromID(volumeID)
	if err != nil {
		// An invalid ID should be treated as doesn't exist
		klog.Warningf("failed to get nfs volume for volume id %v deletion: %v", volumeID, err)
		return &csi.DeleteVolumeResponse{}, nil
	}

	if nfsVol.onDelete == "" {
		nfsVol.onDelete = cs.Driver.defaultOnDeletePolicy
	}

	if acquired := cs.Driver.volumeLocks.TryAcquire(volumeID); !acquired {
		return nil, status.Errorf(codes.Aborted, volumeOperationAlreadyExistsFmt, volumeID)
	}
	defer cs.Driver.volumeLocks.Release(volumeID)

	if !strings.EqualFold(nfsVol.onDelete, retain) {
		// check whether volumeID is in the cache
		cache, err := cs.Driver.volDeletionCache.Get(volumeID, CacheReadTypeDefault)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		if cache != nil {
			klog.V(2).Infof("DeleteVolume: volume %s is already deleted", volumeID)
			return &csi.DeleteVolumeResponse{}, nil
		}
		// mount nfs base share so we can delete the subdirectory
		volCap := getVolumeCapabilityFromSecret(volumeID, req.GetSecrets())
		if err = cs.internalMount(ctx, nfsVol, nil, volCap); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to mount nfs server: %v", err)
		}
		defer func() {
			if err = cs.internalUnmount(ctx, nfsVol); err != nil {
				klog.Warningf("failed to unmount nfs server: %v", err)
			}
		}()

		internalVolumePath, err := getInternalVolumePath(cs.Driver.workingMountDir, nfsVol)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		internalMountPath, err := getInternalMountPath(cs.Driver.workingMountDir, nfsVol)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "%v", err)
		}

		if strings.EqualFold(nfsVol.onDelete, archive) {
			// A retry can outlive the deletion cache. Check the source before
			// removing what may be the only remaining copy of the volume.
			if _, err := os.Lstat(internalVolumePath); err != nil {
				if os.IsNotExist(err) {
					cs.Driver.volDeletionCache.Set(volumeID, "")
					return &csi.DeleteVolumeResponse{}, nil
				}
				return nil, status.Errorf(codes.Internal, "failed to check subdirectory %s before archiving: %v", internalVolumePath, err)
			}

			archivedInternalVolumePath := filepath.Join(internalMountPath, "archived-"+nfsVol.subDir)
			if strings.Contains(nfsVol.subDir, "/") {
				parentDir := filepath.Dir(archivedInternalVolumePath)
				klog.V(2).Infof("DeleteVolume: subdirectory(%s) contains '/', make sure the parent directory(%s) exists", nfsVol.subDir, parentDir)
				if err = os.MkdirAll(parentDir, 0777); err != nil {
					return nil, status.Errorf(codes.Internal, "create parent directory(%s) of %s failed with %v", parentDir, archivedInternalVolumePath, err)
				}
			}

			// archive subdirectory under base-dir, remove stale archived copy if exists.
			klog.V(2).Infof("archiving subdirectory %s --> %s", internalVolumePath, archivedInternalVolumePath)
			if cs.Driver.removeArchivedVolumePath {
				klog.V(2).Infof("removing archived subdirectory at %v", archivedInternalVolumePath)
				if err = os.RemoveAll(archivedInternalVolumePath); err != nil {
					return nil, status.Errorf(codes.Internal, "failed to delete archived subdirectory %s: %v", archivedInternalVolumePath, err)
				}
				klog.V(2).Infof("removed archived subdirectory at %v", archivedInternalVolumePath)
			}
			if err = os.Rename(internalVolumePath, archivedInternalVolumePath); err != nil {
				return nil, status.Errorf(codes.Internal, "archive subdirectory(%s, %s) failed with %v", internalVolumePath, archivedInternalVolumePath, err)
			}
			// make sure internalVolumePath does not exist with 1 minute timeout
			if err = waitForPathNotExistWithTimeout(internalVolumePath, time.Minute); err != nil {
				return nil, status.Errorf(codes.Internal, "DeleteVolume: internalVolumePath(%s) still exists after 1 minute", internalVolumePath)
			}
			klog.V(2).Infof("archived subdirectory %s --> %s", internalVolumePath, archivedInternalVolumePath)
		} else {
			klog.V(2).Infof("removing subdirectory at %v", internalVolumePath)
			if err = os.RemoveAll(internalVolumePath); err != nil {
				return nil, status.Errorf(codes.Internal, "delete subdirectory(%s) failed with %v", internalVolumePath, err)
			}

			parentDir := filepath.Dir(internalVolumePath)
			klog.V(2).Infof("DeleteVolume: removing empty directories in %s", parentDir)
			if err = removeEmptyDirs(internalMountPath, parentDir); err != nil {
				return nil, status.Errorf(codes.Internal, "failed to remove empty directories: %v", err)
			}
		}
	} else {
		klog.V(2).Infof("DeleteVolume: volume(%s) is set to retain, not deleting/archiving subdirectory", volumeID)
	}

	cs.Driver.volDeletionCache.Set(volumeID, "")
	return &csi.DeleteVolumeResponse{}, nil
}

func (cs *ControllerServer) ControllerPublishVolume(_ context.Context, _ *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

func (cs *ControllerServer) ControllerUnpublishVolume(_ context.Context, _ *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

func (cs *ControllerServer) ControllerGetVolume(_ context.Context, _ *csi.ControllerGetVolumeRequest) (*csi.ControllerGetVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

func (cs *ControllerServer) ValidateVolumeCapabilities(_ context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	if err := isValidVolumeCapabilities(req.GetVolumeCapabilities()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	return &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
			VolumeCapabilities: req.GetVolumeCapabilities(),
		},
		Message: "",
	}, nil
}

func (cs *ControllerServer) ListVolumes(_ context.Context, _ *csi.ListVolumesRequest) (*csi.ListVolumesResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

func (cs *ControllerServer) GetCapacity(_ context.Context, _ *csi.GetCapacityRequest) (*csi.GetCapacityResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

func (d *Driver) ControllerModifyVolume(_ context.Context, _ *csi.ControllerModifyVolumeRequest) (*csi.ControllerModifyVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

// ControllerGetCapabilities implements the default GRPC callout.
// Default supports all capabilities
func (cs *ControllerServer) ControllerGetCapabilities(_ context.Context, _ *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	return &csi.ControllerGetCapabilitiesResponse{
		Capabilities: cs.Driver.cscap,
	}, nil
}

func (cs *ControllerServer) CreateSnapshot(ctx context.Context, req *csi.CreateSnapshotRequest) (*csi.CreateSnapshotResponse, error) {
	if len(req.GetName()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "CreateSnapshot name must be provided")
	}
	if len(req.GetSourceVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "CreateSnapshot source volume ID must be provided")
	}

	srcVol, err := getNfsVolFromID(req.GetSourceVolumeId())
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "failed to create source volume: %v", err)
	}
	snapshot, err := newNFSSnapshot(req.GetName(), req.GetParameters(), srcVol)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "failed to create nfsSnapshot: %v", err)
	}
	snapVol := volumeFromSnapshot(snapshot)
	volCap := getVolumeCapabilityFromSecret(req.GetSourceVolumeId(), req.GetSecrets())
	if err = cs.internalMount(ctx, snapVol, req.GetParameters(), volCap); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to mount snapshot nfs server: %v", err)
	}
	defer func() {
		if err = cs.internalUnmount(ctx, snapVol); err != nil {
			klog.Warningf("failed to unmount snapshot nfs server: %v", err)
		}
	}()
	snapInternalVolPath, err := getInternalVolumePath(cs.Driver.workingMountDir, snapVol)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if err = os.MkdirAll(snapInternalVolPath, 0777); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to make subdirectory: %v", err)
	}
	if err := validateSnapshot(snapInternalVolPath, snapshot, cs.Driver.enableSnapshotCompression); err != nil {
		return nil, err
	}

	if err = cs.internalMount(ctx, srcVol, req.GetParameters(), volCap); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to mount src nfs server: %v", err)
	}
	defer func() {
		if err = cs.internalUnmount(ctx, srcVol); err != nil {
			klog.Warningf("failed to unmount src nfs server: %v", err)
		}
	}()

	srcPath, err := getInternalVolumePath(cs.Driver.workingMountDir, srcVol)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	dstPath := filepath.Join(snapInternalVolPath, snapshot.archiveName(cs.Driver.enableSnapshotCompression))

	klog.V(2).Infof("tar %v -> %v", srcPath, dstPath)
	limits := cs.Driver.snapshotTarLimits()
	if cs.useTarCommandForSnapshot(limits) {
		var tarArgs []string
		if cs.Driver.enableSnapshotCompression {
			tarArgs = []string{"-C", srcPath, "-czvf", dstPath, "."}
		} else {
			tarArgs = []string{"-C", srcPath, "-cvf", dstPath, "."}
		}
		if out, err := exec.Command("tar", tarArgs...).CombinedOutput(); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to create archive for snapshot: %v: %v", err, string(out))
		}
	} else {
		if err := TarPack(srcPath, dstPath, cs.Driver.enableSnapshotCompression, limits); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to create archive for snapshot: %v", err)
		}
	}
	// Defense-in-depth: TarPack already enforces MaxArchiveSize on the Go path
	// via its deferred size check + cleanup, and useTarCommandForSnapshot disables
	// the external tar CLI whenever any limit is set. Keep this check so that if
	// either invariant is ever relaxed, limits still gate the CLI path here.
	if err := checkArchiveSize(dstPath, limits); err != nil {
		if rmErr := os.Remove(dstPath); rmErr != nil {
			klog.Warningf("failed to remove oversized snapshot archive %s: %v", dstPath, rmErr)
		}
		return nil, status.Errorf(codes.Internal, "failed to create archive for snapshot: %v", err)
	}
	klog.V(2).Infof("tar %s -> %s complete", srcPath, dstPath)

	var snapshotSize int64
	fi, err := os.Stat(dstPath)
	if err != nil {
		klog.Warningf("failed to determine snapshot size: %v", err)
	} else {
		snapshotSize = fi.Size()
	}
	return &csi.CreateSnapshotResponse{
		Snapshot: &csi.Snapshot{
			SnapshotId:     snapshot.id,
			SourceVolumeId: srcVol.id,
			SizeBytes:      snapshotSize,
			CreationTime:   timestamppb.Now(),
			ReadyToUse:     true,
		},
	}, nil
}

func (cs *ControllerServer) DeleteSnapshot(ctx context.Context, req *csi.DeleteSnapshotRequest) (*csi.DeleteSnapshotResponse, error) {
	if len(req.GetSnapshotId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Snapshot ID is required for deletion")
	}
	snap, err := getNfsSnapFromID(req.GetSnapshotId())
	if err != nil {
		// An invalid ID should be treated as doesn't exist
		klog.Warningf("failed to get nfs snapshot for id %v deletion: %v", req.GetSnapshotId(), err)
		return &csi.DeleteSnapshotResponse{}, nil
	}

	volCap := getVolumeCapabilityFromSecret(req.SnapshotId, req.GetSecrets())
	vol := volumeFromSnapshot(snap)
	if err = cs.internalMount(ctx, vol, nil, volCap); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to mount nfs server for snapshot deletion: %v", err)
	}
	defer func() {
		if err = cs.internalUnmount(ctx, vol); err != nil {
			klog.Warningf("failed to unmount nfs server after snapshot deletion: %v", err)
		}
	}()

	// delete snapshot archive
	internalVolumePath, err := getInternalVolumePath(cs.Driver.workingMountDir, vol)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	klog.V(2).Infof("Removing snapshot archive at %v", internalVolumePath)
	if err = os.RemoveAll(internalVolumePath); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to delete subdirectory: %v", err)
	}

	return &csi.DeleteSnapshotResponse{}, nil
}

func (cs *ControllerServer) ListSnapshots(_ context.Context, _ *csi.ListSnapshotsRequest) (*csi.ListSnapshotsResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

func (cs *ControllerServer) ControllerExpandVolume(_ context.Context, req *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) {
	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}

	if req.GetCapacityRange() == nil {
		return nil, status.Error(codes.InvalidArgument, "Capacity Range missing in request")
	}

	volSizeBytes := int64(req.GetCapacityRange().GetRequiredBytes())
	klog.V(2).Infof("ControllerExpandVolume(%s) successfully, currentQuota: %d bytes", req.VolumeId, volSizeBytes)

	return &csi.ControllerExpandVolumeResponse{CapacityBytes: req.GetCapacityRange().GetRequiredBytes()}, nil
}

// Mount nfs server at base-dir
func (cs *ControllerServer) internalMount(ctx context.Context, vol *nfsVolume, volumeContext map[string]string, volCap *csi.VolumeCapability) error {
	if volCap == nil {
		volCap = &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
		}
	}

	sharePath := filepath.Join(string(filepath.Separator) + vol.baseDir)
	targetPath, err := getInternalMountPath(cs.Driver.workingMountDir, vol)
	if err != nil {
		return err
	}

	volContext := map[string]string{
		paramServer: vol.server,
		paramShare:  sharePath,
	}
	for k, v := range volumeContext {
		// don't set subDir, server, or share fields: only nfs-server:/share
		// should be mounted via the volume's own values across all internal
		// mount callers (CreateVolume, DeleteVolume, CreateSnapshot, etc.).
		// uid/gid must also be omitted: NodePublishVolume still chowns
		// static PVs and would otherwise chown the NFS share root.
		switch strings.ToLower(k) {
		case paramSubDir, paramServer, paramShare, paramUID, paramGID:
			continue
		default:
			volContext[k] = v
		}
	}

	klog.V(2).Infof("internally mounting %s:%s at %s", vol.server, sharePath, targetPath)
	_, err = cs.Driver.ns.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
		TargetPath:       targetPath,
		VolumeContext:    volContext,
		VolumeCapability: volCap,
		VolumeId:         vol.id,
	})
	return err
}

// Unmount nfs server at base-dir
func (cs *ControllerServer) internalUnmount(ctx context.Context, vol *nfsVolume) error {
	targetPath, err := getInternalMountPath(cs.Driver.workingMountDir, vol)
	if err != nil {
		return err
	}

	// Unmount nfs server at base-dir
	klog.V(4).Infof("internally unmounting %v", targetPath)
	_, err = cs.Driver.ns.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{
		VolumeId:   vol.id,
		TargetPath: targetPath,
	})
	return err
}

// useTarCommandForSnapshot reports whether the external tar CLI should pack or
// unpack a snapshot. Size limits are only enforced by the Go tar implementation,
// so any configured limit disables the CLI path.
func (cs *ControllerServer) useTarCommandForSnapshot(limits TarLimits) bool {
	if !cs.Driver.useTarCommandInSnapshot {
		return false
	}
	if limits.hasLimits() {
		klog.V(2).Infof("ignoring --use-tar-command-in-snapshot because snapshot size limits are set")
		return false
	}
	return true
}

func (cs *ControllerServer) copyFromSnapshot(ctx context.Context, req *csi.CreateVolumeRequest, dstVol *nfsVolume) error {
	snap, err := getNfsSnapFromID(req.VolumeContentSource.GetSnapshot().GetSnapshotId())
	if err != nil {
		return status.Error(codes.NotFound, err.Error())
	}
	snapVol := volumeFromSnapshot(snap)

	var volCap *csi.VolumeCapability
	if len(req.GetVolumeCapabilities()) > 0 {
		volCap = req.GetVolumeCapabilities()[0]
	}

	if err = cs.internalMount(ctx, snapVol, nil, volCap); err != nil {
		return status.Errorf(codes.Internal, "failed to mount src nfs server for snapshot volume copy: %v", err)
	}
	defer func() {
		if err = cs.internalUnmount(ctx, snapVol); err != nil {
			klog.Warningf("failed to unmount src nfs server after snapshot volume copy: %v", err)
		}
	}()
	if err = cs.internalMount(ctx, dstVol, nil, volCap); err != nil {
		return status.Errorf(codes.Internal, "failed to mount dst nfs server for snapshot volume copy: %v", err)
	}
	defer func() {
		if err = cs.internalUnmount(ctx, dstVol); err != nil {
			klog.Warningf("failed to unmount dst nfs server after snapshot volume copy: %v", err)
		}
	}()

	// untar snapshot archive to dst path
	snapInternalVolPath, err := getInternalVolumePath(cs.Driver.workingMountDir, snapVol)
	if err != nil {
		return status.Errorf(codes.Internal, "%v", err)
	}
	// Try compressed archive first for backward compatibility, then uncompressed
	enableCompression := true
	snapPath := filepath.Join(snapInternalVolPath, snap.archiveName(true))
	if _, err := os.Stat(snapPath); os.IsNotExist(err) {
		// Try uncompressed archive
		snapPath = filepath.Join(snapInternalVolPath, snap.archiveName(false))
		enableCompression = false
	}
	dstPath, err := getInternalVolumePath(cs.Driver.workingMountDir, dstVol)
	if err != nil {
		return status.Errorf(codes.Internal, "%v", err)
	}
	klog.V(2).Infof("copy volume from snapshot %v -> %v", snapPath, dstPath)

	limits := cs.Driver.snapshotTarLimits()
	// Defense-in-depth: TarUnpack already enforces MaxArchiveSize on the Go path
	// (via checkArchiveFile), and useTarCommandForSnapshot disables the external
	// tar CLI whenever any limit is set. Keep this pre-check so that if either
	// invariant is ever relaxed, an oversized archive is still rejected before
	// the CLI path extracts it.
	if err := checkArchiveSize(snapPath, limits); err != nil {
		return status.Errorf(codes.Internal, "failed to copy volume for snapshot: %v", err)
	}
	if cs.useTarCommandForSnapshot(limits) {
		var tarArgs []string
		if enableCompression {
			tarArgs = []string{"-xzvf", snapPath, "-C", dstPath}
		} else {
			tarArgs = []string{"-xvf", snapPath, "-C", dstPath}
		}
		if out, err := exec.Command("tar", tarArgs...).CombinedOutput(); err != nil {
			return status.Errorf(codes.Internal, "failed to copy volume for snapshot: %v: %v", err, string(out))
		}
	} else {
		if err := TarUnpack(snapPath, dstPath, enableCompression, limits); err != nil {
			return status.Errorf(codes.Internal, "failed to copy volume for snapshot: %v", err)
		}
	}
	klog.V(2).Infof("volume copied from snapshot %v -> %v", snapPath, dstPath)
	return nil
}

func (cs *ControllerServer) copyFromVolume(ctx context.Context, req *csi.CreateVolumeRequest, dstVol *nfsVolume) error {
	return cs.copyFromVolumeWithOptions(ctx, req, dstVol, cloneOptions{uid: unsetOwner, gid: unsetOwner})
}

func (cs *ControllerServer) copyFromVolumeWithOptions(ctx context.Context, req *csi.CreateVolumeRequest, dstVol *nfsVolume, options cloneOptions) error {
	srcVol, err := getNfsVolFromID(req.GetVolumeContentSource().GetVolume().GetVolumeId())
	if err != nil {
		return status.Error(codes.NotFound, err.Error())
	}
	if err := validateCloneMounts(srcVol, dstVol, req.GetVolumeCapabilities()); err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid clone mounts: %v", err)
	}
	srcMount, err := getInternalMountPath(cs.Driver.workingMountDir, srcVol)
	if err != nil {
		return status.Errorf(codes.Internal, "%v", err)
	}
	dstMount, err := getInternalMountPath(cs.Driver.workingMountDir, dstVol)
	if err != nil {
		return status.Errorf(codes.Internal, "%v", err)
	}

	var volCap *csi.VolumeCapability
	if len(req.GetVolumeCapabilities()) > 0 {
		volCap = req.GetVolumeCapabilities()[0]
	}
	if err = cs.internalMount(ctx, srcVol, nil, volCap); err != nil {
		return status.Errorf(codes.Internal, "failed to mount src nfs server: %v", err)
	}
	defer func() {
		if err = cs.internalUnmount(ctx, srcVol); err != nil {
			klog.Warningf("failed to unmount nfs server: %v", err)
		}
	}()
	if err = cs.internalMount(ctx, dstVol, nil, volCap); err != nil {
		return status.Errorf(codes.Internal, "failed to mount dst nfs server: %v", err)
	}
	defer func() {
		if err = cs.internalUnmount(ctx, dstVol); err != nil {
			klog.Warningf("failed to unmount dst nfs server: %v", err)
		}
	}()

	// Static source volumes may refer to the export root with an empty
	// subdirectory. Keep cloneVolume's strict root validation and normalize
	// only the source; destination subdirectory semantics remain unchanged.
	srcSubDir := srcVol.subDir
	if srcSubDir == "" {
		srcSubDir = "."
	}
	if err := cloneVolume(ctx, srcMount, srcSubDir, dstMount, dstVol.subDir, options); err != nil {
		return status.Errorf(codes.Internal, "failed to copy volume: %v", err)
	}
	klog.V(2).Infof("copied volume %s -> %s", srcVol.id, dstVol.id)
	return nil
}

func (cs *ControllerServer) copyVolume(ctx context.Context, req *csi.CreateVolumeRequest, vol *nfsVolume) error {
	vs := req.VolumeContentSource
	switch vs.Type.(type) {
	case *csi.VolumeContentSource_Snapshot:
		return cs.copyFromSnapshot(ctx, req, vol)
	case *csi.VolumeContentSource_Volume:
		return cs.copyFromVolume(ctx, req, vol)
	default:
		return status.Errorf(codes.InvalidArgument, "%v not a proper volume source", vs)
	}
}

// newNFSSnapshot Convert VolumeSnapshot parameters to a nfsSnapshot
func newNFSSnapshot(name string, params map[string]string, vol *nfsVolume) (*nfsSnapshot, error) {
	server := vol.server
	baseDir := vol.baseDir
	for k, v := range params {
		switch strings.ToLower(k) {
		case paramServer:
			server = v
		case paramShare:
			baseDir = v
		case mountOptionsField:
			// no op
		default:
			return nil, status.Errorf(codes.InvalidArgument, "invalid parameter %q in snapshot storage class", k)
		}
	}

	if server == "" {
		return nil, fmt.Errorf("%v is a required parameter", paramServer)
	}
	// baseDir comes from the snapshot class "share" parameter and flows into the
	// internal mount path; validate it for parity with newNFSVolume.
	if err := validatePath(baseDir); err != nil {
		return nil, fmt.Errorf("invalid share %q: %v", baseDir, err)
	}
	snapshot := &nfsSnapshot{
		server:  server,
		baseDir: baseDir,
		uuid:    name,
	}
	if vol.subDir != "" {
		snapshot.src = vol.subDir
	}
	if vol.uuid != "" {
		snapshot.src = vol.uuid
	}
	if snapshot.src == "" {
		return nil, fmt.Errorf("missing required source volume name")
	}
	snapshot.id = getSnapshotIDFromNfsSnapshot(snapshot)
	return snapshot, nil
}

// newNFSVolume Convert VolumeCreate parameters to an nfsVolume
func newNFSVolume(name string, size int64, params map[string]string, defaultOnDeletePolicy string) (*nfsVolume, error) {
	var server, baseDir, subDir, onDelete string
	subDirReplaceMap := map[string]string{}

	// validate parameters (case-insensitive)
	for k, v := range params {
		switch strings.ToLower(k) {
		case paramServer:
			server = v
		case paramShare:
			baseDir = v
		case paramSubDir:
			subDir = v
		case paramOnDelete:
			onDelete = v
		case pvcNamespaceKey:
			subDirReplaceMap[pvcNamespaceMetadata] = v
		case pvcNameKey:
			subDirReplaceMap[pvcNameMetadata] = v
		case pvNameKey:
			subDirReplaceMap[pvNameMetadata] = v
		}
	}

	if server == "" {
		return nil, fmt.Errorf("%v is a required parameter", paramServer)
	}
	// Note: server is not run through validatePath; it is an NFS host, not a
	// path component. A caller who controls the server value can only redirect
	// the internal mount to an NFS server they already control, which is
	// inherent to how the server is encoded in the volume ID.

	if err := validatePath(baseDir); err != nil {
		return nil, fmt.Errorf("invalid share %q: %v", baseDir, err)
	}

	vol := &nfsVolume{
		server:  server,
		baseDir: baseDir,
		size:    size,
	}
	if subDir == "" {
		// use pv name by default if not specified
		vol.subDir = name
	} else {
		// replace pv/pvc name namespace metadata in subDir
		vol.subDir = replaceWithMap(subDir, subDirReplaceMap)
		// make volume id unique if subDir is provided
		vol.uuid = name
	}

	if err := validatePath(vol.subDir); err != nil {
		return nil, fmt.Errorf("invalid subDir %q: %v", vol.subDir, err)
	}

	if err := validateOnDeleteValue(onDelete); err != nil {
		return nil, err
	}

	vol.onDelete = defaultOnDeletePolicy
	if onDelete != "" {
		vol.onDelete = onDelete
	}

	vol.id = getVolumeIDFromNfsVol(vol)
	return vol, nil
}

// validatePathWithinBase reports an error if path does not resolve to a strict
// descendant of base. It is a defense-in-depth backstop for the internal
// mount/volume paths: even if a caller-supplied component slips past the
// validatePath checks performed when parsing volume/snapshot IDs, the
// destructive filesystem operations keyed off these paths (os.MkdirAll,
// os.RemoveAll, os.Rename) must never touch anything outside workingMountDir.
// It shares the lexical containment check (isPathWithinBase) used by TarUnpack,
// and additionally rejects path == base: an empty subDir/uuid component would
// otherwise collapse the internal path to workingMountDir itself, letting
// deletion run os.RemoveAll on the mounted share root. The equality check is
// kept here rather than in isPathWithinBase because TarUnpack legitimately
// resolves a "." archive entry to its destination root.
func validatePathWithinBase(base, path string) error {
	if !isPathWithinBase(base, path) {
		return fmt.Errorf("resolved path %q escapes base directory %q", path, base)
	}
	if filepath.Clean(path) == filepath.Clean(base) {
		return fmt.Errorf("resolved path %q must be a subdirectory of base directory %q", path, base)
	}
	return nil
}

// getInternalMountPath: get working directory for CreateVolume and DeleteVolume
func getInternalMountPath(workingMountDir string, vol *nfsVolume) (string, error) {
	if vol == nil {
		return "", nil
	}
	mountDir := vol.uuid
	if vol.uuid == "" {
		mountDir = vol.subDir
	}
	path := filepath.Join(workingMountDir, mountDir)
	if err := validatePathWithinBase(workingMountDir, path); err != nil {
		return "", err
	}
	return path, nil
}

// Get internal path where the volume is created
// The reason why the internal path is "workingDir/subDir/subDir" is because:
//   - the semantic is actually "workingDir/volId/subDir" and volId == subDir.
//   - we need a mount directory per volId because you can have multiple
//     CreateVolume calls in parallel and they may use the same underlying share.
//     Instead of refcounting how many CreateVolume calls are using the same
//     share, it's simpler to just do a mount per request.
func getInternalVolumePath(workingMountDir string, vol *nfsVolume) (string, error) {
	mountPath, err := getInternalMountPath(workingMountDir, vol)
	if err != nil {
		return "", err
	}
	path := filepath.Join(mountPath, vol.subDir)
	if err := validatePathWithinBase(workingMountDir, path); err != nil {
		return "", err
	}
	return path, nil
}

// Given a nfsVolume, return a CSI volume id
func getVolumeIDFromNfsVol(vol *nfsVolume) string {
	idElements := make([]string, totalIDElements)
	idElements[idServer] = strings.Trim(vol.server, "/")
	idElements[idBaseDir] = strings.Trim(vol.baseDir, "/")
	idElements[idSubDir] = strings.Trim(vol.subDir, "/")
	idElements[idUUID] = vol.uuid
	if strings.EqualFold(vol.onDelete, retain) || strings.EqualFold(vol.onDelete, archive) {
		idElements[idOnDelete] = vol.onDelete
	}

	return strings.Join(idElements, separator)
}

// Given a nfsSnapshot, return a CSI snapshot id.
func getSnapshotIDFromNfsSnapshot(snap *nfsSnapshot) string {
	idElements := make([]string, totalIDSnapElements)
	idElements[idSnapServer] = strings.Trim(snap.server, "/")
	idElements[idSnapBaseDir] = strings.Trim(snap.baseDir, "/")
	idElements[idSnapUUID] = snap.uuid
	idElements[idSnapArchivePath] = snap.uuid
	idElements[idSnapArchiveName] = snap.src
	return strings.Join(idElements, separator)
}

// Given a CSI volume id, return a nfsVolume
// sample volume Id:
//
//	  new volumeID:
//		    nfs-server.default.svc.cluster.local#share#pvc-4bcbf944-b6f7-4bd0-b50f-3c3dd00efc64
//		    nfs-server.default.svc.cluster.local#share#subdir#pvc-4bcbf944-b6f7-4bd0-b50f-3c3dd00efc64#retain
//	  old volumeID: nfs-server.default.svc.cluster.local/share/pvc-4bcbf944-b6f7-4bd0-b50f-3c3dd00efc64
func getNfsVolFromID(id string) (*nfsVolume, error) {
	var server, baseDir, subDir, uuid, onDelete string
	segments := strings.Split(id, separator)
	if len(segments) < 3 {
		klog.V(2).Infof("could not split %s into server, baseDir and subDir with separator(%s)", id, separator)
		// try with separator "/"
		volRegex := regexp.MustCompile("^([^/]+)/(.*)/([^/]+)$")
		tokens := volRegex.FindStringSubmatch(id)
		if len(tokens) < 4 {
			return nil, fmt.Errorf("could not split %s into server, baseDir and subDir with separator(%s)", id, "/")
		}
		server = tokens[1]
		baseDir = tokens[2]
		subDir = tokens[3]
	} else {
		server = segments[0]
		baseDir = segments[1]
		subDir = segments[2]
		if len(segments) >= 4 {
			uuid = segments[3]
		}
		if len(segments) >= 5 {
			onDelete = segments[4]
		}
	}

	if err := validatePath(subDir); err != nil {
		return nil, fmt.Errorf("invalid subDir %q: %v", subDir, err)
	}
	if err := validatePath(baseDir); err != nil {
		return nil, fmt.Errorf("invalid baseDir %q: %v", baseDir, err)
	}
	if err := validatePath(uuid); err != nil {
		return nil, fmt.Errorf("invalid uuid %q: %v", uuid, err)
	}

	return &nfsVolume{
		id:       id,
		server:   server,
		baseDir:  baseDir,
		subDir:   subDir,
		uuid:     uuid,
		onDelete: onDelete,
	}, nil
}

// Given a CSI snapshot ID, return a nfsSnapshot
// sample snapshot ID:
//
//	nfs-server.default.svc.cluster.local#share#snapshot-016f784f-56f4-44d1-9041-5f59e82dbce1#snapshot-016f784f-56f4-44d1-9041-5f59e82dbce1#pvc-4bcbf944-b6f7-4bd0-b50f-3c3dd00efc64
func getNfsSnapFromID(id string) (*nfsSnapshot, error) {
	segments := strings.Split(id, separator)
	if len(segments) != totalIDSnapElements {
		return &nfsSnapshot{}, fmt.Errorf("failed to create nfsSnapshot from snapshot ID")
	}

	baseDir := segments[idSnapBaseDir]
	uuid := segments[idSnapUUID]
	src := segments[idSnapArchiveName]

	// These fields flow into filesystem paths (mount targets, os.RemoveAll,
	// tar archive paths); reject directory traversal sequences.
	if err := validatePath(baseDir); err != nil {
		return nil, fmt.Errorf("invalid baseDir %q: %v", baseDir, err)
	}
	if err := validatePath(uuid); err != nil {
		return nil, fmt.Errorf("invalid uuid %q: %v", uuid, err)
	}
	if err := validatePath(src); err != nil {
		return nil, fmt.Errorf("invalid src %q: %v", src, err)
	}

	return &nfsSnapshot{
		id:      id,
		server:  segments[idSnapServer],
		baseDir: baseDir,
		src:     src,
		uuid:    uuid,
	}, nil
}

// isValidVolumeCapabilities validates the given VolumeCapability array is valid
func isValidVolumeCapabilities(volCaps []*csi.VolumeCapability) error {
	if len(volCaps) == 0 {
		return fmt.Errorf("volume capabilities missing in request")
	}
	for _, c := range volCaps {
		if c.GetBlock() != nil {
			return fmt.Errorf("block volume capability not supported")
		}
	}
	return nil
}

// Validate snapshot after internal mount
func validateSnapshot(snapInternalVolPath string, snap *nfsSnapshot, enableCompression bool) error {
	expectedArchiveName := snap.archiveName(enableCompression)
	return filepath.WalkDir(snapInternalVolPath, func(path string, d fs.DirEntry, err error) error {
		if path == snapInternalVolPath {
			// skip root
			return nil
		}
		if err != nil {
			return err
		}
		// Check if it's either compressed or uncompressed archive
		compressedName := snap.archiveName(true)
		uncompressedName := snap.archiveName(false)
		if d.Name() != compressedName && d.Name() != uncompressedName {
			// there should be just one archive in the snapshot path and archive name should match
			return status.Errorf(codes.AlreadyExists, "snapshot with the same name but different source volume ID already exists: found %q, desired %q", d.Name(), expectedArchiveName)
		}
		// If archive already exists (either compressed or uncompressed), snapshot was already created
		return nil
	})
}

// Volume for snapshot internal mount/unmount
func volumeFromSnapshot(snap *nfsSnapshot) *nfsVolume {
	return &nfsVolume{
		id:      snap.id,
		server:  snap.server,
		baseDir: snap.baseDir,
		subDir:  snap.uuid,
		uuid:    snap.uuid,
	}
}
