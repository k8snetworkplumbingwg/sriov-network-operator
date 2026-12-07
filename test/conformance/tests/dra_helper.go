package tests

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/consts"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/test/util/discovery"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/test/util/namespaces"
)

// Helpers to run the operator specs with the DRA driver as well as the device plugin.

// enableDRA switches the operator to the DRA driver and switches back to the device
// plugin once the specs of the block are done.
func enableDRA(ctx SpecContext) {
	if discovery.Enabled() {
		Skip("Switching the resource provider is unsuitable for discovery mode")
	}
	if platformType != consts.Baremetal {
		Skip("Operator is not supported on non-baremetal platforms")
	}
	if isOpenShiftCluster() {
		Skip("Not validated on OpenShift, requires Multus with DRA support")
	}
	if draEnabled() {
		Skip("The operator specs already run with DRA")
	}
	available, err := isDeviceClassAPIAvailable()
	Expect(err).ToNot(HaveOccurred())
	if !available {
		Skip("resource.k8s.io/v1 DeviceClass API is not available on this cluster")
	}

	// Registered first so that the device plugin is restored even if enabling DRA fails.
	DeferCleanup(func(ctx SpecContext) {
		setDRA(ctx, false)
	})
	setDRA(ctx, true)
}

// setDRA sets the dynamicResourceAllocation feature gate. Policies are removed first,
// the operator refuses the switch otherwise.
func setDRA(ctx context.Context, enabled bool) {
	err := namespaces.Clean(operatorNamespace, namespaces.Test, clients, discovery.Enabled())
	Expect(err).ToNot(HaveOccurred())
	WaitForSRIOVStable()

	setFeatureFlag(consts.DynamicResourceAllocationFeatureGate, enabled)
	WaitForSRIOVStable()
	waitForDRAProviderSwitch(ctx, enabled)
}

func draEnabled() bool {
	return isFeatureFlagEnabled(consts.DynamicResourceAllocationFeatureGate)
}

// skipIfDRA skips a spec that cannot work with the DRA driver.
func skipIfDRA(reason string) {
	if draEnabled() {
		Skip("Not run with DRA: " + reason)
	}
}

// sriovResourceCount returns how many VFs of resourceName are available on node:
// node allocatable with the device plugin, ResourceSlice devices with the DRA driver.
func sriovResourceCount(node, resourceName string) int64 {
	name := "openshift.io/" + resourceName

	if draEnabled() {
		count, err := countAdvertisedDRADevices(context.Background(), node, name)
		Expect(err).ToNot(HaveOccurred())
		return int64(count)
	}

	n, err := clients.CoreV1Interface.Nodes().Get(context.Background(), node, metav1.GetOptions{})
	Expect(err).ToNot(HaveOccurred())
	quantity := n.Status.Allocatable[corev1.ResourceName(name)]
	count, _ := quantity.AsInt64()
	return count
}
