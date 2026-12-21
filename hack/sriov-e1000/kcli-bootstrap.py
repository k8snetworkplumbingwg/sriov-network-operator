#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Run kcli with MAC-bound cloud-init networking for software SR-IOV workers.

Virtio probe order can differ from the NUMA-pinned NIC order in a kcli plan.
Keep this adjustment local to this invocation and explicitly opted-in workers.
"""
import sys

import yaml


def bind_networks(netdata, nets):
    config = yaml.safe_load(netdata)
    if config.get("version") != 2:
        raise ValueError("Software SR-IOV workers require cloud-init networking v2")
    interfaces = config["ethernets"]
    macs = set()
    for net in nets:
        name, mac = net["nic"], net["mac"].lower()
        if mac in macs:
            raise ValueError("Worker NIC MAC addresses must be unique")
        macs.add(mac)
        interface = interfaces[name]
        interface["match"] = {"macaddress": mac}
        interface["set-name"] = name
    return yaml.safe_dump(config)


def wrap_cloudinit(original):
    def cloudinit(*args, **kwargs):
        userdata, metadata, netdata = original(*args, **kwargs)
        if kwargs.get("overrides", {}).get("software_sriov_bootstrap"):
            netdata = bind_networks(netdata, kwargs["nets"])
        return userdata, metadata, netdata
    return cloudinit


def main():
    from kvirt import common
    from kvirt.cli import cli

    common.cloudinit = wrap_cloudinit(common.cloudinit)
    return cli()


if __name__ == "__main__":
    sys.exit(main())
