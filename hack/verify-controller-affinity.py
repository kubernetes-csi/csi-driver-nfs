#!/usr/bin/env python3

# Copyright 2027 The Kubernetes Authors.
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

"""Check controller affinity rendering (requires Helm and PyYAML, as does chart CI)."""

import json
from pathlib import Path
import subprocess
import unittest

import yaml


CHART = Path(__file__).resolve().parents[1] / "charts/latest/csi-driver-nfs"

POD_TERMS = {
    "requiredDuringSchedulingIgnoredDuringExecution": [
        {
            "topologyKey": "kubernetes.io/hostname",
            "labelSelector": {"matchLabels": {"app": "csi-nfs-controller"}},
        }
    ]
}
NODE_TERM = {"matchExpressions": [{"key": "example.com/nfs", "operator": "Exists"}]}
PREFERRED_NODE = {
    "preferredDuringSchedulingIgnoredDuringExecution": [
        {"weight": 1, "preference": NODE_TERM}
    ]
}
REQUIRED_NODE = {
    "requiredDuringSchedulingIgnoredDuringExecution": {"nodeSelectorTerms": [NODE_TERM]}
}


class ControllerAffinityTest(unittest.TestCase):
    def check_affinity(self, expected, **controller):
        values = {"controller": controller, "externalSnapshotter": {"enabled": True}}
        output = subprocess.check_output(
            ["helm", "template", "test", str(CHART), "--values", "-"],
            input=json.dumps(values),
            text=True,
        )
        actual = {
            doc["metadata"]["name"]: doc["spec"]["template"]["spec"].get("affinity")
            for doc in yaml.safe_load_all(output)
            if doc and doc.get("kind") == "Deployment"
        }
        self.assertEqual(
            actual, {"csi-nfs-controller": expected, "snapshot-controller": expected}
        )

    def test_empty_affinity(self):
        self.check_affinity(None)
        for affinity in ({}, None):
            with self.subTest(affinity=affinity):
                self.check_affinity(None, affinity=affinity)

    def test_explicit_affinity(self):
        cases = {
            "podAffinity": {"podAffinity": POD_TERMS},
            "podAntiAffinity": {"podAntiAffinity": POD_TERMS},
            "preferred nodeAffinity": {"nodeAffinity": PREFERRED_NODE},
            "required nodeAffinity": {"nodeAffinity": REQUIRED_NODE},
            "combined": {
                "nodeAffinity": PREFERRED_NODE,
                "podAffinity": POD_TERMS,
                "podAntiAffinity": POD_TERMS,
            },
        }
        for name, affinity in cases.items():
            # Explicit affinity takes precedence over the fallback flags.
            for flag in (False, True):
                with self.subTest(name, fallback_flags=flag):
                    self.check_affinity(
                        affinity,
                        affinity=affinity,
                        runOnControlPlane=flag,
                        runOnMaster=flag,
                    )

    def test_fallback_flags(self):
        cases = {
            ("runOnControlPlane",): ["node-role.kubernetes.io/control-plane"],
            ("runOnMaster",): ["node-role.kubernetes.io/master"],
            ("runOnControlPlane", "runOnMaster"): [
                "node-role.kubernetes.io/control-plane",
                "node-role.kubernetes.io/master",
            ],
        }
        for flags, keys in cases.items():
            expressions = [{"key": key, "operator": "Exists"} for key in keys]
            expected = {
                "nodeAffinity": {
                    "requiredDuringSchedulingIgnoredDuringExecution": {
                        "nodeSelectorTerms": [{"matchExpressions": expressions}]
                    }
                }
            }
            with self.subTest(flags=flags):
                self.check_affinity(expected, **dict.fromkeys(flags, True))


if __name__ == "__main__":
    unittest.main()
