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
	"time"
)

var errSnapshotUnsupported = errors.New("snapshot creation requires Linux descriptor-relative filesystem operations")

var errSnapshotConflict = errors.New("snapshot already contains different or incomplete data")

const (
	snapshotSourceKey = "CSI.snapshot.source"
	snapshotIDKey     = "CSI.snapshot.id"
)

// snapshotMetadata describes the same validated archive for both new snapshots
// and idempotent retries. No process-local state is needed to recover it.
type snapshotMetadata struct {
	size         int64
	creationTime time.Time
}
