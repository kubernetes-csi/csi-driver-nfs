//go:build linux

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
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCloneSparseFiles(t *testing.T) {
	mount := t.TempDir()
	for _, name := range []string{"all-hole", "mixed"} {
		path := filepath.Join(mount, "src", name)
		cloneTestWrite(t, path, "")
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if name == "mixed" {
			if _, err := f.WriteAt([]byte("payload"), 3*1024*1024); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.Truncate(8*1024*1024 + 7); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	if err := cloneVolume(context.Background(), mount, "src", mount, "dst", cloneTestOptions()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"all-hole", "mixed"} {
		src, err := os.ReadFile(filepath.Join(mount, "src", name))
		if err != nil {
			t.Fatal(err)
		}
		dst, err := os.ReadFile(filepath.Join(mount, "dst", name))
		if err != nil || !bytes.Equal(src, dst) {
			t.Fatalf("sparse contents/size differ: %v", err)
		}
		var sourceStat, destStat unix.Stat_t
		if err := unix.Stat(filepath.Join(mount, "src", name), &sourceStat); err != nil {
			t.Fatal(err)
		}
		if err := unix.Stat(filepath.Join(mount, "dst", name), &destStat); err != nil {
			t.Fatal(err)
		}
		if sourceStat.Blocks*512 < sourceStat.Size/2 && destStat.Blocks*512 >= destStat.Size/2 {
			t.Fatalf("materialized sparse file: %d blocks for %d bytes", destStat.Blocks, destStat.Size)
		}
	}
}
