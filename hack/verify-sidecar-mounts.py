#!/usr/bin/env python3

# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Check which containers can modify the driver's socket directory."""

from pathlib import Path
import subprocess
import unittest

import yaml


CHART = Path(__file__).resolve().parents[1] / "charts/latest/csi-driver-nfs"


class SidecarMountTest(unittest.TestCase):
    def test_socket_access(self):
        for shared in (False, True):
            with self.subTest(shared=shared):
                args = ["helm", "template", "test", str(CHART), "--set",
                        "controller.enableSnapshotter=true"]
                if shared:
                    args.extend(["--set", "sidecarSecurityContext.runAsGroup=65532"])
                output = subprocess.check_output(args, text=True)
                workloads = set()
                for doc in yaml.safe_load_all(output):
                    if not doc or doc["kind"] not in ("Deployment", "DaemonSet"):
                        continue
                    name = doc["metadata"]["name"]
                    if name not in ("csi-nfs-controller", "csi-nfs-node"):
                        continue
                    workloads.add(name)
                    containers = doc["spec"]["template"]["spec"]["containers"]
                    for container in containers:
                        mounts = {m["mountPath"]: m for m in container["volumeMounts"]}
                        driver = container["name"] == "nfs"
                        self.assertEqual(mounts["/csi"].get("readOnly", False),
                                         shared and not driver, container["name"])
                        if container["name"] == "node-driver-registrar":
                            self.assertFalse(mounts["/registration"].get("readOnly", False))
                self.assertEqual(workloads, {"csi-nfs-controller", "csi-nfs-node"})


if __name__ == "__main__":
    unittest.main()
