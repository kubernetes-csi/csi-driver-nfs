# Volume clone behavior and validation

## Linux copy and merge semantics

A clone copies directly into its destination root. New roots are created with
mode `0700`; existing roots are restricted to `0700` during copying. Matching
entries are copied and unrelated destination entries are retained. Final root
owner, POSIX ACLs, permissions and timestamps are applied after the entries
succeed. Regular files and symlinks use temporary entries and ordinary rename;
existing regular-file inodes are never truncated in place.

This is **not a snapshot or a transaction**. Quiesce the source when a consistent
copy is required. Errors or cancellation can leave a newly created root and a
partial copy, or a partially updated existing destination. Successful entries
are not rolled back. A retry merges again; there is no durable completion marker,
crash-recovery journal or filesystem/server synchronization. An NFS rename error
can have an ambiguous server-side outcome.

There is deliberately no whole-directory staging/publication protocol here.
Linux NFS does not generally support `renameat2(RENAME_NOREPLACE)`; depending on
client/kernel support it can reject the operation with `EINVAL` or `EOPNOTSUPP`.
Ordinary rename is not an equivalent replacement: it can overwrite a concurrently
created empty directory. Checking for absence before rename introduces a race.
Generic atomic, no-replacement directory publication cannot be promised on NFS
using these operations, so clone retains its existing direct-copy semantics.

## Procfs preflight and confinement

Every Linux clone, **including a directory-only clone**, opens and verifies
`/proc/self/fd` as procfs before creating destination directories or changing an
existing destination root's mode. Preflight also reopens its own live directory
descriptor through the candidate proc directory and checks the reopened identity;
filesystem type alone is insufficient (`/proc/self/attr` and `/proc/self/fdinfo`
are also procfs). Missing, non-procfs, or unsuitable procfs directories fail closed
without those destination mutations. The verified directory descriptor is retained
for the entire clone and reused to reopen pinned regular source files. Each file's
type and device/inode identity are checked before and after reopening. There is
no source-path fallback. Preflight verifies this dependency, not every future
I/O operation: permissions, descriptor limits or later I/O can still cause a
partial-copy failure. On older kernels, timestamp operations also require
verified procfs access; their fallback still opens `/proc/self/fd` separately.

Symlink root/parent components are rejected. Directory walks are fd-relative and
use search-only handles for ancestors, preserving search-only export access.
Device/inode checks reject detectable source/destination overlap before writing
into the detected source. Separate NFS superblocks (for example `nosharecache`),
server-side aliases and changes by privileged actors are not necessarily
detectable. Mount paths and their namespace must remain driver-controlled;
these checks do not provide arbitrary NFS alias isolation.

POSIX access/default ACLs are preserved where supported; other extended
attributes and hardlink identity are not preserved. Special files are rejected.
Symlink timestamps may be omitted on kernels lacking the required fd-based
operation. Root-squash and export permissions can prevent ownership or metadata
operations; the driver does not bypass server permissions. Mode `0700` restricts
other users, not the same identity or privileged actors. Temporary-file cleanup
is best effort; the driver does not recursively clean up partial clone trees or
remove unrelated destination data.

## Opt-in real-NFS integration check

The default unit-test run does not create mounts, servers or cloud resources.
To exercise a deployment, explicitly supply an **already mounted, writable,
non-production NFS directory** whose namespace you control:

```sh
CSI_NFS_CLONE_TEST_MOUNT=/absolute/path/to/nfs/scratch \
  go test ./pkg/nfs -run '^TestCloneNFSIntegration$' -count=1 -v
```

The Linux-only test validates `NFS_SUPER_MAGIC` before writing. It creates a
unique mode-0700 `.csi-clone-integration-*` child and logs its path. It tests new
and existing-target copies, retained unrelated entries, replacement file
contents, basic owner/mode/mtime metadata, symlink copying and destination-root
rejection, detectable overlap rejection, and a deterministic file/directory
conflict that leaves the failed root private without deleting existing data.
The integration check skips when the environment variable is unset; a skip is
**not** evidence that cloning works on a real NFS deployment.

All integration artifacts are retained for administrator inspection; the harness
never mounts anything, provisions infrastructure or recursively removes NFS
data. Administrators should inspect the logged unique directory on a quiesced,
trusted export before removing it. The harness does not test POSIX ACL support,
server crashes, network partitions, independent clients, arbitrary aliases,
root-squash configurations other than the supplied mount, or source snapshot
consistency. Run it against each supported NFS version/client/server/export
configuration; local-filesystem unit tests do not establish NFS compatibility.
