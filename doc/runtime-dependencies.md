# Runtime Dependencies

The SR-IOV Network Operator components call a small set of external binaries at runtime.
This page lists them, so you know what a custom container image must include and what is
expected to be available on the nodes.

Everything else the components do (sysfs reads and writes, netlink, OVSDB, talking to the
Kubernetes API server) happens in-process through Go libraries and requires no external
binaries.

## How the config daemon runs commands

In the default (container) mode the config daemon runs as a privileged DaemonSet pod with
the host filesystem mounted at `/host`. It executes external commands in two ways:

- **Inside the container**: the binary is looked up in the daemon container image. A custom
  daemon image **must ship these binaries**.
- **On the host, through a chroot**: the daemon either chroots its own process into `/host`
  or spawns `/bin/sh -c "chroot /host <command>"`. These binaries are taken from the
  **node's root filesystem** and must not be added to the container image.

To answer a question raised in [#961](https://github.com/k8snetworkplumbingwg/sriov-network-operator/issues/961):
the OpenStack helpers `blkid`, `mount` and `umount` run **inside the container** (see
`pkg/platform/openstack/helpers.go`). They are not chroot commands, which is why a custom
daemon image without `blkid` fails on OpenStack nodes.

In systemd mode (`SriovOperatorConfig` `spec.configurationMode: systemd`) the DaemonSet pod
stays deployed and runs the daemon with `--use-systemd-service`; its `sriov-service-copy`
init container copies the daemon binary and, when missing on the host, the `hwdata`
`pci.ids` file onto the node using `/bin/bash`, `cp`, `mkdir` and `mv` from the image. At
boot, the node's `sriov-config.service` then runs the copied binary directly on the node,
where every binary listed on this page is taken from the node.

## Config daemon: binaries required in the container image

| Binary | Package (CentOS Stream 9) | Used for |
|--------|---------------------------|----------|
| `/bin/sh` | bash | wrapper for kernel module operations and the kernel arguments script |
| `/bin/bash` | bash | runs `/bindata/scripts/udev-find-sriov-pf.sh` |
| `chroot` | coreutils | runs host commands through `chroot /host ...` |
| `grep` | grep | filters `lsmod` output (`chroot /host lsmod \| grep ...`) |
| `cat` | coreutils | reads the kernel lockdown state at `/host/sys/kernel/security/lockdown` |
| `sed` | sed | preStop cleanup (`/bindata/scripts/clean-k8s-services.sh`): removes `hw-offload` from the OVS unit on non-OpenShift clusters |
| `blkid` | util-linux | OpenStack platform: finds the config-drive device when `/dev/disk/by-label/config-2` does not exist |
| `mount`, `umount` | util-linux | OpenStack platform: mounts the config drive to read its metadata; falls back to the OpenStack metadata service |
| `mstconfig`, `mstfwreset` | mstflint | Mellanox plugin: reads and configures NIC firmware (`pciutils` is also required by `mstfwreset`) |

The stock daemon image (`Dockerfile.sriov-network-config-daemon`, based on
`quay.io/centos/centos:stream9`) already provides all of the above: the base image ships
bash, coreutils, grep and util-linux, and the Dockerfile additionally installs `hwdata`,
`pciutils`, `kmod` and `mstflint` (on s390x only `hwdata` and `pciutils`).

The daemon image also ships the scripts from `bindata/scripts/`; `kargs.sh` and
`udev-find-sriov-pf.sh` are executed from `/bindata` inside the container.

## Config daemon: binaries used from the host (via `chroot /host`)

| Binary | Used for |
|--------|----------|
| `modprobe`, `lsmod` | loading and checking kernel modules (`tun`, `vhost_net`, `vfio_pci`, the RDMA stack) |
| `udevadm` | reloads and re-triggers udev rules after VF configuration, waits for udev events to settle |
| `bash` | runs the udev helper scripts the daemon copies onto the host (`switchdev-vf-link-name.sh`, `disable-nm-sriov.sh`, which also uses `readlink`) |
| `systemctl` | checks and re-enables systemd services (OVS hardware offload, systemd mode) |
| `systemd-run`, `systemctl`, `reboot` | reboots the node through a transient systemd unit after a configuration that requires a reboot |
| `grubby` or `rpm-ostree` | persists kernel arguments (`kargs.sh`); on ostree-booted hosts `rpm-ostree` is required, elsewhere a missing `grubby` is logged and the kernel arguments are assumed to be set; on Ubuntu the script exits without changing anything, so kernel arguments must be managed separately |
| `cat`, `grep`, `test`, `which` | used by `kargs.sh` while inspecting the host |

## Operator, webhook and config cleanup

The operator, the webhook and the config cleanup job invoke no external binaries; they only
talk to the Kubernetes API server. Their stock images are plain
`quay.io/centos/centos:stream9` plus the component binary.
