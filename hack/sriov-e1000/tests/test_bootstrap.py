#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Exercise worker network identity independently of virtio enumeration order."""
import importlib.util
import pathlib
import sys
import unittest

import yaml

sys.dont_write_bytecode = True
spec = importlib.util.spec_from_file_location(
    "bootstrap", pathlib.Path(__file__).resolve().parents[1] / "kcli-bootstrap.py"
)
bootstrap = importlib.util.module_from_spec(spec)
spec.loader.exec_module(bootstrap)


class BootstrapTests(unittest.TestCase):
    def test_real_kcli_networks_match_macs_and_preserve_dhcp_roles(self):
        from kvirt import common

        nets = [
            {"name": "k8s", "type": "virtio", "numa": 0,
             "nic": "sriovmgmt0", "mac": "52:54:00:fa:00:01"},
            {"name": "test", "type": "virtio", "numa": 1, "noconf": True,
             "nic": "sriovext0", "mac": "52:54:00:fa:00:02"},
        ]
        original = common.cloudinit
        wrapped = bootstrap.wrap_cloudinit(original)
        args = {"name": "test-worker", "image": "centos9stream", "nets": nets,
                "keys": ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAItest test"],
                "storemetadata": False, "overrides": {"software_sriov_bootstrap": True}}
        userdata, metadata, netdata = wrapped(**args)
        expected_userdata, expected_metadata, _ = original(**args)
        self.assertEqual((userdata, metadata), (expected_userdata, expected_metadata))
        interfaces = yaml.safe_load(netdata)["ethernets"]
        # Simulate the failed CI enumeration: eth0 is the test wire, eth1 is management.
        observed = {"eth0": nets[1]["mac"], "eth1": nets[0]["mac"]}
        for name, dhcp, kernel_name in [("sriovmgmt0", True, "eth1"), ("sriovext0", False, "eth0")]:
            interface = interfaces[name]
            self.assertEqual(interface["dhcp4"], dhcp)
            self.assertEqual(interface["match"]["macaddress"], observed[kernel_name])
            self.assertEqual(interface["set-name"], name)

    def test_other_cloudinit_calls_are_unchanged(self):
        expected = ("userdata", "metadata", "unmodified networking")
        wrapped = bootstrap.wrap_cloudinit(lambda **kwargs: expected)
        self.assertEqual(wrapped(nets=["k8s"], overrides={}), expected)


if __name__ == "__main__":
    unittest.main()
