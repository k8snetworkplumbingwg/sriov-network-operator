#!/bin/bash
# Collect cluster, guest and hypervisor diagnostics for a kcli-based virtual
# cluster into TEST_REPORT_PATH. Intended for CI: safe to run at any point of
# the deployment and never fails. Excludes credentials: only command outputs,
# resource states and logs are stored.
set -u

cluster_name=${CLUSTER_NAME:-virtual}
num_of_workers=${NUM_OF_WORKERS:-2}
operator_namespace=${OPERATOR_NAMESPACE:-sriov-network-operator}
report_path=${TEST_REPORT_PATH:?TEST_REPORT_PATH must be set}

here="$(dirname "$(readlink --canonicalize "${BASH_SOURCE[0]}")")"
root="$(readlink --canonicalize "$here/..")"
report_dir="${root}/${report_path}"
mkdir -p "$report_dir"

export KUBECONFIG=${KUBECONFIG:-"$HOME/.kcli/clusters/$cluster_name/auth/kubeconfig"}

# save <file> <command...>: run a command and store its combined output.
# COLLECT_CMD_TIMEOUT bounds each command so a wedged API server, libvirtd or
# guest cannot stall the whole collection; 0 disables the timeout.
save() {
  local file=$1
  shift
  echo "## collecting $file"
  if [[ ${COLLECT_CMD_TIMEOUT:-30} == 0 ]]; then
    "$@" >"$report_dir/$file" 2>&1 || true
  else
    timeout "${COLLECT_CMD_TIMEOUT:-30}" "$@" >"$report_dir/$file" 2>&1 || true
  fi
}

# Record the pinned environment and the resolved image digests of every pod.
{
  echo "collected at $(date -u +%Y-%m-%dT%H:%M:%SZ)"
  timeout 30 kcli version || true
  timeout 30 go version || true
  for var in CLUSTER_VERSION MOCK_SMARTNIC_REPO MOCK_SMARTNIC_REF OVS_CNI_IMAGE; do
    echo "$var=${!var:-}"
  done
} >"$report_dir/environment.txt" 2>&1 || true

if [[ -f "$KUBECONFIG" ]]; then
  timeout 120 kubectl cluster-info dump --namespaces "${operator_namespace},kube-system" \
    --output-directory "$report_dir/cluster-info" || true
  timeout 30 kubectl get pods -A -o \
    jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.spec.containers[*].image}{"\t"}{.status.containerStatuses[*].imageID}{"\n"}{end}' \
    >"$report_dir/resolved-image-digests.txt" 2>&1 || true
  save nodes.txt kubectl get nodes -o wide
  save pods.txt kubectl get pods -A -o wide
  save events.txt kubectl get events -A --sort-by=.lastTimestamp
  save sriov-operator-config.yaml kubectl -n "$operator_namespace" get sriovoperatorconfigs -o yaml
  save sriov-network-node-states.yaml kubectl -n "$operator_namespace" get sriovnetworknodestates -o yaml
  save sriov-network-node-policies.yaml kubectl -n "$operator_namespace" get sriovnetworknodepolicies -o yaml
  save sriov-network-pool-configs.yaml kubectl -n "$operator_namespace" get sriovnetworkpoolconfigs -o yaml
  save ovsnetworks.yaml kubectl -n "$operator_namespace" get ovsnetworks -o yaml
  save operator-logs.txt kubectl -n "$operator_namespace" logs deployment/sriov-network-operator --tail=300
  save config-daemon-logs.txt kubectl -n "$operator_namespace" logs daemonset/sriov-network-config-daemon --tail=300 --all-containers
  save operator-webhook-logs.txt kubectl -n "$operator_namespace" logs deployment/operator-webhook --tail=300
  save network-resources-injector-logs.txt kubectl -n "$operator_namespace" logs deployment/network-resources-injector --tail=300
fi

save kcli-list.txt kcli list
save virsh-list.txt virsh --connect qemu:///system list --all

guest_commands="hostname; uptime; ip -br link; \
lspci | grep -i -e ethernet -e mock; \
systemctl status mock-smartnic-lab.service --no-pager; \
journalctl -u mock-smartnic-lab.service --no-pager -n 200; \
journalctl -u sriov-config.service --no-pager; \
journalctl -u sriov-config-post-network.service --no-pager; \
journalctl -u sriov-external-test-vfs.service --no-pager; \
cat /var/lib/sriov/boot-debug.log; \
cat /etc/sriov-operator/sriov-interface-result.yaml; \
cat /etc/sriov-operator/sriov-interface-config.yaml; \
devlink dev eswitch show; \
ovs-vsctl --timeout=10 show; \
ls /sys/kernel/iommu_groups/ 2>/dev/null | tr '\n' ' '; echo; \
dmesg | grep -iE 'iommu|DMAR' | tail -20; \
ls /sys/bus/pci/devices/ 2>/dev/null | tr '\n' ' '; echo; \
ls /sys/bus/pci/drivers/ | grep -e igb -e mock"

vms=("$cluster_name-ctlplane-0")
for ((num = 0; num < num_of_workers; num++)); do
  vms+=("$cluster_name-worker-$num")
done

for vm in "${vms[@]}"; do
  save "qemu-${vm}.log" tail -n 300 "/var/log/libvirt/qemu/${vm}.log"
  save "libvirt-${vm}.xml" virsh --connect qemu:///system dumpxml "$vm"
  save "kcli-info-${vm}.txt" kcli info "$vm"
  # The guest probe chains several journal and sysfs dumps over one ssh session.
  COLLECT_CMD_TIMEOUT=60
  save "guest-${vm}.txt" kcli ssh "$vm" "$guest_commands"
  COLLECT_CMD_TIMEOUT=30
done

save "network-${cluster_name}.xml" virsh --connect qemu:///system net-dumpxml "$cluster_name"
save network-k8s.xml virsh --connect qemu:///system net-dumpxml k8s

exit 0
