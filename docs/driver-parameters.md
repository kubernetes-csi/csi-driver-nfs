## Driver Parameters
> This driver requires existing and already configured NFSv3 or NFSv4 server, it supports dynamic provisioning of Persistent Volumes via Persistent Volume Claims by creating a new sub directory under NFS server.

### storage class usage (dynamic provisioning)
> [`StorageClass` example](../deploy/example/storageclass-nfs.yaml)

Name | Meaning | Example Value | Mandatory | Default value
--- | --- | --- | --- | ---
server | NFS Server address | domain name `nfs-server.default.svc.cluster.local` <br>or IP address `127.0.0.1` | Yes |
share | NFS share path | `/` | Yes |
subDir | sub directory under nfs share |  | No | if sub directory does not exist, this driver would create a new one
mountPermissions | Permissions for the mounted directory. A nonzero value enables `chmod` after writable mounts. The default is `0` (no `chmod`). See [When to set `mountPermissions`](#when-to-set-mountpermissions) below. |  | No |
uid | numeric user ID to `chown` the newly created subdirectory to in `CreateVolume` (Linux only). Omit to leave ownership unchanged (typically root, subject to NFS squash). See [When to set `uid`/`gid`](#when-to-set-uidgid) below. | `"243"` | No |
gid | numeric group ID to `chown` the newly created subdirectory to in `CreateVolume` (Linux only). Omit to leave group unchanged. See [When to set `uid`/`gid`](#when-to-set-uidgid) below. Kubelet `fsGroup` overwrites this GID at mount if the pod sets it. | `"243"` | No |
onDelete | when volume is deleted, keep the directory if it's `retain` | `delete`(default), `retain`, `archive`  | No | `delete`

 - VolumeID(`volumeHandle`) is the identifier of the volume handled by the driver, format of VolumeID:
```
{nfs-server-address}#{share-name}#{sub-dir-name}
```
> example: `nfs-server.default.svc.cluster.local/share#subdir#`

### PV/PVC usage (static provisioning)
> [`PersistentVolume` example](../deploy/example/pv-nfs-csi.yaml)

Name | Meaning | Example Value | Mandatory | Default value
--- | --- | --- | --- | ---
volumeHandle | Specify a value the driver can use to uniquely identify the share in the cluster. | A recommended way to produce a unique value is to combine the nfs-server address, sub directory name and share name: `{nfs-server-address}#{share-name}#{sub-dir-name}`. | Yes |
volumeAttributes.server | NFS Server address | domain name `nfs-server.default.svc.cluster.local` <br>or IP address `127.0.0.1` | Yes |
volumeAttributes.share | NFS share path | `/` |  Yes  |
volumeAttributes.mountPermissions | Permissions for the mounted directory. A nonzero value enables `chmod` after writable mounts. The default is `0` (no `chmod`). See [When to set `mountPermissions`](#when-to-set-mountpermissions) below. |  | No |
volumeAttributes.uid | numeric user ID to `chown` the mount directory to in writable `NodePublishVolume` (static PVs have no `CreateVolume`; Linux only; read-only publishes skip `chown`). See [When to set `uid`/`gid`](#when-to-set-uidgid) below. | `"243"` | No |
volumeAttributes.gid | numeric group ID to `chown` the mount directory to in writable `NodePublishVolume` (Linux only; read-only publishes skip `chown`). See [When to set `uid`/`gid`](#when-to-set-uidgid) below. Kubelet `fsGroup` overwrites this GID at mount if the pod sets it. | `"243"` | No |

### `VolumeSnapshotClass`

Name | Meaning | Available Value | Mandatory | Default value
--- | --- | --- | --- | ---
server | NFS Server address | domain name `nfs-server.default.svc.cluster.local` <br>or IP address `127.0.0.1` |  No | use server from source volume by default
share | NFS share path | `/` | No | use share from source volume by default
mountOptions | mount options separated by comma during snapshot creation, e.g. `"nfsvers=4.1,sec=sys"` |  | No | ""

### Driver Deployment Parameters

The following parameters can be set when deploying the driver:

Name | Meaning | Available Value | Mandatory | Default value
--- | --- | --- | --- | ---
`--enable-snapshot-compression` | enable compression when creating volume snapshots | `true`, `false` | No | `true`
`--max-snapshot-archive-size` | maximum snapshot archive file size in bytes. `0` means unlimited. | integer | No | `0`
`--max-snapshot-file-size` | maximum uncompressed size in bytes of any file in a snapshot archive. `0` means unlimited. | integer | No | `0`
`--max-snapshot-files` | maximum number of entries (files, directories, and symlinks) in a snapshot archive. `0` means unlimited. | integer | No | `0`

> **Note:** When `--enable-snapshot-compression=false`, snapshots are stored without gzip compression (using `.tar` format instead of `.tar.gz`). This can significantly speed up snapshot creation and restoration for volumes containing already-compressed data. The driver automatically detects the archive format when restoring from a snapshot, ensuring backward compatibility with existing compressed snapshots.

> **Note:** Snapshot archives are stored on the NFS server. Path traversal in those archives is rejected, and the size limits above optionally bound restore (and create) against a replaced, corrupted, or very large tarball.
>
> - `--max-snapshot-archive-size` caps the on-disk `.tar` / `.tar.gz` length while packing, and rejects an oversized archive before restore. It does not cap how large files expand after decompression.
> - `--max-snapshot-file-size` caps the uncompressed size of any single regular file.
> - `--max-snapshot-files` caps the number of archive entries (files, directories, and symlinks). It does not cap extracted bytes: one entry can still be an arbitrarily large file.
>
> Bounding extracted regular-file bytes requires `--max-snapshot-file-size`. `--max-snapshot-files` limits archive entries, not their implicit parent directories. Linux restore independently limits directory depth below the destination root to 256 (including implicit parents), even when configured snapshot limits are unlimited. Over-depth entries are rejected before traversing their parents; earlier entries may already have been restored. Snapshot creation and restore always use the rooted Go tar implementation on Linux, including when `--use-tar-command-in-snapshot=true`; this deprecated flag is accepted but no longer selects external tar.
>
> Restore merges into existing directories, retains unrelated entries, and replaces file/symlink leaves rather than modifying existing file inodes. Destination and archive ancestor symlinks are rejected. Archive hardlinks must refer to an earlier regular entry in the same archive; forward links and links to preexisting destination files are rejected. Non-Linux snapshot restore is unsupported. Restore requires `/proc/self/fd` on procfs and hardlink support on the destination filesystem. Descriptor usage is bounded independently of entry count and tree depth. Fresh regular inodes are pinned by links in a private mode-0700 staging directory on that filesystem; staged links are removed on success and ordinary failure/cancellation. This does not duplicate file data. Superseded inodes are released when no archive name refers to them. A crash or server/cleanup error may leave staging links requiring administrative cleanup; automatic crash recovery is not provided. Reopened directories must match recorded device/inode identities; a missing or replaced directory causes restore to fail rather than continuing in its replacement. Symlink timestamps are omitted on kernels lacking the required handle-based timestamp operation.
>
> Restores are not transactions: errors may leave partial output and a restricted destination mode. Concurrent clients can still modify or rename opened objects; no point-in-time namespace, same-identity hostile-writer, inode-recycling, or hostile-server guarantee is provided.

### Tips
#### When to set `mountPermissions`
> By default (`mountPermissions: 0`) the driver does **not** run `chmod` on the mount root after mounting. For **dynamically provisioned** volumes the controller creates the sub-directory with `os.MkdirAll(..., 0777)`, which is then masked by the controller pod's umask (typically `022`), so the resulting mode is usually `0755`. For **statically provisioned** volumes no `MkdirAll` runs and the mount root keeps whatever mode the NFS server already has on the share. Either way, the driver leaves the mode to the underlying filesystem rather than forcing a permissive bit pattern.

If your pods run as **non-root** and get `Permission denied` when writing to the volume, you have three options, listed from most to least preferred:

1. **Use `securityContext.fsGroup` on the pod.** The kubelet's fsGroup logic changes ownership of the mounted volume so that the pod's group can write to it. No driver-side `chmod` needed. This is the standard Kubernetes pattern.
   ```yaml
   spec:
     securityContext:
       fsGroup: 2000
   ```
   > Prerequisites: the `CSIDriver` object must advertise `fsGroupPolicy: File` (the driver ships this by default — see [`deploy/example/fsgroup/README.md`](../deploy/example/fsgroup/README.md)), and the NFS export must allow the kubelet-issued `chown`/`chgrp` on the mount root (i.e. `no_root_squash`, or a `squash_uid` that owns the share). Root-squashed exports may reject the ownership change and surface as a mount failure instead of a write failure.
2. **Relax the umask on the CSI controller process** so newly created sub-directories are group-writable. Lower the umask of the CSI controller container (e.g. wrap the entrypoint with `umask 002` in the container `command`) so subsequent `MkdirAll(0777)` calls stay at `0775`/`0777`. This is a per-directory fix and only affects sub-directories created after the change.
3. **Set `mountPermissions` as a last resort.** The driver will `chmod` the mount root to the given mode after each writable mount. `NodePublishVolume` skips both `chmod` and `chown` for read-only mounts. A read-only CSI request takes precedence over `rw` in the mount options. Where to set `mountPermissions` depends on how the driver is deployed and how the volume is provisioned:
   - **Cluster-wide default** — set it once in the Helm chart. `driver.mountPermissions` in `values.yaml` is threaded into the `--mount-permissions` flag on both the controller and node DaemonSet (`charts/latest/csi-driver-nfs/templates/csi-nfs-{controller,node}.yaml`), so every volume served by that driver install picks it up:
     ```yaml
     driver:
       mountPermissions: "0775"
     ```
   - **Dynamic provisioning** — override per-StorageClass under `parameters`:
     ```yaml
     parameters:
       mountPermissions: "0777"
     ```
   - **Static provisioning** — set it under `spec.csi.volumeAttributes` on the PersistentVolume:
     ```yaml
     spec:
       csi:
         volumeAttributes:
           mountPermissions: "0777"
     ```
   > ⚠️ `mountPermissions: "0777"` makes the share world-writable and does not solve cross-GID isolation: any pod on the node can write. Do not use this on NFS servers shared across trust boundaries or multi-tenant clusters. Prefer option 1 (with a matching GID) or option 2 first.

#### When to set `uid`/`gid`
> Dynamically provisioned subdirectories are created by the controller as root. `mountPermissions` can change the mode, but not the owner. Optional `uid` / `gid` StorageClass parameters run `chown` on **that subdirectory only** (not the NFS share root) in `CreateVolume` after mkdir (and after clone/snapshot copy, so `cp -a` / tar cannot restore the source owner). `NodePublishVolume` does **not** repeat that `chown` for dynamic volumes. `uid`/`gid` are Linux-only: `CreateVolume` and writable static publishes return an error on Windows; read-only static publishes skip `chown` and succeed.

For **static PVs** there is no `CreateVolume`, so the same keys on `volumeAttributes` are applied in `NodePublishVolume` after mount (including retries when the target is already mounted). Read-only publishes skip `chown`.

This driver ships `fsGroupPolicy: File`. After `NodePublishVolume` returns, kubelet applies `pod.spec.securityContext.fsGroup` when it is set:

- kubelet runs `chown(-1, fsGroup)` recursively: **UID is left unchanged, GID is replaced**, and the setgid bit is set
- a pod `fsGroup` therefore **overwrites StorageClass/PV `gid`**. If you need the StorageClass `gid` to remain the group on disk, omit `fsGroup`, or set it to the same GID
- StorageClass `uid` is not overwritten by `fsGroup`

Use `uid`/`gid` when the volume directory should be owned at provision time (or at first mount for static PVs), including for pods that do not set `fsGroup`. Use `fsGroup` when kubelet should grant the pod's group write access at mount time. Do not combine them with **different** GIDs.

NFS has no portable `uid=` / `gid=` mount options (unlike SMB/CIFS). This is an explicit `chown`, so the NFS export must allow it (`no_root_squash`, or a squash uid that is allowed to own the path). Root-squashed exports typically leave the directory owned by `nobody` and provisioning or mount will fail if `uid`/`gid` cannot be applied.

```yaml
parameters:
  server: nfs-server.default.svc.cluster.local
  share: /
  mountPermissions: "0770"
  uid: "243"
  gid: "243"
```

Either parameter may be omitted to leave that ID unchanged. Values must be non-negative decimal integers in the range `0`–`2147483647` (the driver parses uid/gid as signed 32-bit ints; values above `math.MaxInt32` are rejected).

These are StorageClass (or static PV `volumeAttributes`) parameters. The PVC API has no owner fields; CSI only forwards StorageClass parameters. One StorageClass per tenant uid is the supported pattern today.

#### `subDir` parameter supports following pv/pvc metadata conversion
> if `subDir` value contains following strings, it would be converted into corresponding pv/pvc name or namespace
 - `${pvc.metadata.name}`
 - `${pvc.metadata.namespace}`
 - `${pv.metadata.name}`

#### provide `mountOptions` for `DeleteVolume` and `DeleteSnapshot`
> since `DeleteVolumeRequest` and `DeleteSnapshotRequest` does not provide `mountOptions`, following is the workaround to provide `mountOptions` for `DeleteVolume` and `DeleteSnapshot`, check details [here](https://github.com/kubernetes-csi/csi-driver-nfs/issues/260)
  - create a secret with `mountOptions`
```console
kubectl create secret generic mount-options --from-literal mountOptions="nfsvers=3,hard"
```
  - define a storage class with `csi.storage.k8s.io/provisioner-secret-name` and `csi.storage.k8s.io/provisioner-secret-namespace` setting:
```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: nfs-csi
provisioner: nfs.csi.k8s.io
parameters:
  server: nfs-server.default.svc.cluster.local
  share: /
  # csi.storage.k8s.io/provisioner-secret is only needed for providing mountOptions in DeleteVolume
  csi.storage.k8s.io/provisioner-secret-name: "mount-options"
  csi.storage.k8s.io/provisioner-secret-namespace: "default"
reclaimPolicy: Delete
volumeBindingMode: Immediate
allowVolumeExpansion: true
mountOptions:
  - nfsvers=4.1
```
  - define a storage class with `csi.storage.k8s.io/snapshotter-secret-name` and `csi.storage.k8s.io/snapshotter-secret-namespace` setting:
```yaml
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshotClass
metadata:
  name: csi-nfs-snapclass
driver: nfs.csi.k8s.io
deletionPolicy: Delete
parameters:
  # csi.storage.k8s.io/snapshotter-secret is only needed for providing mountOptions in DeleteSnapshot
  csi.storage.k8s.io/snapshotter-secret-name: "mount-options"
  csi.storage.k8s.io/snapshotter-secret-namespace: "default"
```

### Snapshot creation and retries

Snapshot creation on Linux uses descriptor-relative source traversal and destination operations. It requires accessible `/proc/self/fd`, but not hard links or `RENAME_NOREPLACE`. Source symlinks are archived as links; symlinks in the source-root or destination-directory path are not followed. Other operating systems return an unsupported-operation error for creation. Restore behavior is unchanged.

The driver completes and closes one archive in a private staging directory, then publishes the nonempty snapshot directory with ordinary directory rename. Existing nonempty directories, files and symlinks are not replaced. **Empty destination directories may be replaced**, including their inode, ownership, mode and ACLs. The conventional `.tar` or `.tar.gz` name and archive format remain compatible with restore. No completion marker or hard link is required.

The archive root's PAX metadata records the snapshot and full source volume IDs. Retries require exactly one conventional archive and validate its complete stream and identity, reusing the original compression format even after configuration changes. A different identity, unrelated entry, both archive formats, or incomplete output returns a conflict without overwriting it. Retry validation limits decompressed tar headers and extended PAX/GNU metadata to 1 MiB per entry, independently of file payload limits, to bound hidden metadata chains even in compressed archives. Destination validation precedes source mounting, so ready retries do not require the source to still exist. Legacy archives without full request identity remain restorable but cannot establish a matching create retry and return `AlreadyExists`.

The private outer staging directory must be inaccessible to untrusted export users. Mode 0700 does **not** isolate clients sharing the driver's effective NFS identity (including shared root-squash mappings), or protect against a privileged server. Those actors can modify staged and completed data; identity metadata is not authenticated provenance. Do not modify completed snapshots.

Cleanup never removes a final snapshot on failure. Empty `.csi-snapshot-stage-*` siblings are deliberately retained because their names can be replaced through a writable export parent. An ordinary losing publisher reclaims its own candidate only after an additional acknowledged rename inside its private stage and a matching inode check prove it is still unpublished. Failed or ambiguous publication/cleanup claims can leave a complete staging candidate; later requests do not inspect or delete these siblings. Administrative cleanup must exclude active requests and treat these names as untrusted. Directory fsync durability and automatic crash recovery are not promised. As before, tar creation is not a point-in-time filesystem snapshot: applications must coordinate source writes when consistency is required.
