//go:build !linux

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
)

func TestCloneVolumeUnsupportedPlatform(t *testing.T) {
	root := t.TempDir()
	err := cloneVolume(context.Background(), root, "src", root, "dst", cloneOptions{uid: unsetOwner, gid: unsetOwner})
	if err == nil || !strings.Contains(err.Error(), "only supported on Linux") {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "dst")); !os.IsNotExist(err) {
		t.Fatalf("unsupported clone created destination: %v", err)
	}
}

func TestUnsupportedCloneCapabilityNotAdvertised(t *testing.T) {
	cs := initTestController(t)
	response, err := cs.ControllerGetCapabilities(context.Background(), &csi.ControllerGetCapabilitiesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, capability := range response.GetCapabilities() {
		if capability.GetRpc().GetType() == csi.ControllerServiceCapability_RPC_CLONE_VOLUME {
			t.Fatal("unsupported platform advertised CLONE_VOLUME")
		}
	}
}
