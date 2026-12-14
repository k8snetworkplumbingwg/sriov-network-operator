package tests

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	sriovv1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/consts"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/test/util/cluster"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/test/util/discovery"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/test/util/namespaces"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/test/util/pod"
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

const (
	draResourceName      = "draresource"
	initialVFs           = 2
	updatedVFs           = 4
	devicePluginDSName   = "sriov-device-plugin"
	draDriverAppLabel    = "app=sriov-dra-driver"
	devicePluginAppLabel = "app=sriov-device-plugin"
	// draClaimRefName is the pod-level claim reference name used by test pods.
	draClaimRefName = "claim-ref"
)

// isDeviceClassAPIAvailable reports whether resource.k8s.io/v1 is discoverable.
// It returns (false, nil) only when the API is conclusively unavailable (NotFound /
// NoMatch). Other discovery failures (auth, outage, etc.) are returned as errors.
func isDeviceClassAPIAvailable() (bool, error) {
	_, err := clients.ServerResourcesForGroupVersion(schema.GroupVersion{
		Group:   "resource.k8s.io",
		Version: "v1",
	}.String())
	if err == nil {
		return true, nil
	}
	if errors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return false, nil
	}
	return false, fmt.Errorf("discovering resource.k8s.io/v1 DeviceClass API: %w", err)
}

// draDriverInitContainersTerminated reports whether the pod has a wait-for-config
// init container and every init container has terminated successfully (exit code 0).
func draDriverInitContainersTerminated(pod *corev1.Pod) bool {
	statuses := make(map[string]corev1.ContainerStatus, len(pod.Status.InitContainerStatuses))
	for _, status := range pod.Status.InitContainerStatuses {
		statuses[status.Name] = status
	}

	hasWaitForConfig := false
	for _, initContainer := range pod.Spec.InitContainers {
		if slices.Contains(initContainer.Command, "wait-for-config") {
			hasWaitForConfig = true
		}

		status, found := statuses[initContainer.Name]
		if !found || status.State.Terminated == nil || status.State.Terminated.ExitCode != 0 {
			return false
		}
	}
	return hasWaitForConfig
}

func listDRADriverPods(ctx context.Context) []corev1.Pod {
	pods, err := clients.Pods(operatorNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: draDriverAppLabel,
	})
	Expect(err).ToNot(HaveOccurred())
	return pods.Items
}

// currentDRASlices lists the SR-IOV DRA driver's ResourceSlices. During a pool update the
// driver may publish the old and new generations together, so only the highest generation
// of each pool is returned.
func currentDRASlices(ctx context.Context) ([]*resourceapi.ResourceSlice, error) {
	list := &resourceapi.ResourceSliceList{}
	if err := clients.List(ctx, list); err != nil {
		return nil, err
	}

	generation := map[string]int64{}
	for i := range list.Items {
		slice := &list.Items[i]
		if slice.Spec.Driver == consts.DRADriverBaseDeviceClassName &&
			slice.Spec.Pool.Generation > generation[slice.Spec.Pool.Name] {
			generation[slice.Spec.Pool.Name] = slice.Spec.Pool.Generation
		}
	}

	var current []*resourceapi.ResourceSlice
	for i := range list.Items {
		slice := &list.Items[i]
		if slice.Spec.Driver == consts.DRADriverBaseDeviceClassName &&
			slice.Spec.Pool.Generation == generation[slice.Spec.Pool.Name] {
			current = append(current, slice)
		}
	}
	return current, nil
}

func countAdvertisedDRADevices(ctx context.Context, nodeName, resourceAttribute string) (int, error) {
	slices, err := currentDRASlices(ctx)
	if err != nil {
		return 0, err
	}

	count := 0
	attrKey := resourceapi.QualifiedName(consts.DRAResourceNameAttributeKey)
	for _, slice := range slices {
		if !draSliceForNode(slice, nodeName) {
			continue
		}
		for _, device := range slice.Spec.Devices {
			attr, ok := device.Attributes[attrKey]
			if !ok || attr.StringValue == nil || *attr.StringValue != resourceAttribute {
				continue
			}
			count++
		}
	}
	return count, nil
}

func draSliceForNode(slice *resourceapi.ResourceSlice, nodeName string) bool {
	return slice.Spec.Driver == consts.DRADriverBaseDeviceClassName &&
		slice.Spec.NodeName != nil &&
		*slice.Spec.NodeName == nodeName
}

// waitForDRAProviderSwitch performs the user-managed checks required before
// creating policies after a feature-gate change, including during suite cleanup.
func waitForDRAProviderSwitch(ctx context.Context, draEnabled bool) {
	selected, previous := devicePluginDSName, consts.DRADriverDaemonSetName
	if draEnabled {
		selected, previous = previous, selected
	}
	By(fmt.Sprintf("Waiting for %s removal and %s rollout before creating policies", previous, selected))
	Eventually(ctx, func(g Gomega) {
		err := clients.Get(ctx, runtimeclient.ObjectKey{Namespace: operatorNamespace, Name: previous}, &appsv1.DaemonSet{})
		g.Expect(errors.IsNotFound(err)).To(BeTrue(), "previous provider DaemonSet still exists: %v", err)
		oldPods, err := clients.Pods(operatorNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + previous})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(oldPods.Items).To(BeEmpty())

		ds := &appsv1.DaemonSet{}
		g.Expect(clients.Get(ctx, runtimeclient.ObjectKey{Namespace: operatorNamespace, Name: selected}, ds)).To(Succeed())
		g.Expect(ds.DeletionTimestamp.IsZero()).To(BeTrue())
		g.Expect(ds.Status.ObservedGeneration).To(BeNumerically(">=", ds.Generation))
		g.Expect(ds.Status.UpdatedNumberScheduled).To(Equal(ds.Status.DesiredNumberScheduled))
		g.Expect(ds.Status.NumberAvailable).To(Equal(ds.Status.DesiredNumberScheduled))
		g.Expect(ds.Status.NumberReady).To(Equal(ds.Status.DesiredNumberScheduled))
		// The device plugin may have no eligible nodes until policies exist.
		if draEnabled {
			g.Expect(ds.Status.DesiredNumberScheduled).To(BeNumerically(">", 0))
		}
		pods, err := clients.Pods(operatorNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + selected})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(pods.Items).To(HaveLen(int(ds.Status.DesiredNumberScheduled)))
		for _, p := range pods.Items {
			g.Expect(p.DeletionTimestamp.IsZero()).To(BeTrue())
			g.Expect(p.Status.Phase).To(Equal(corev1.PodRunning))
			g.Expect(pod.IsReady(&p)).To(BeTrue(), "provider pod %s is not Ready", p.Name)
			if draEnabled {
				g.Expect(draDriverInitContainersTerminated(&p)).To(BeTrue(), "DRA pod %s is still in Init", p.Name)
			}
		}
	}).WithTimeout(waitingTime).WithPolling(5 * time.Second).Should(Succeed())
}

// testDRAVFIOExtendedResource runs after the advertisement tests, before the
// ordered suite removes the policy and switches back to the device plugin.
func testDRAVFIOExtendedResource(ctx SpecContext, policyName string) {
	class := &resourceapi.DeviceClass{}
	Expect(clients.Get(ctx, runtimeclient.ObjectKey{Name: sriovv1.ResourceNameToDeviceClassName(draResourceName)}, class)).To(Succeed())
	if class.Spec.ExtendedResourceName == nil {
		Skip("DRAExtendedResource is not enabled in the API server")
	}
	extendedResource := *class.Spec.ExtendedResourceName
	infos, err := cluster.DiscoverSriov(clients, operatorNamespace)
	Expect(err).NotTo(HaveOccurred())
	worker, nic := infos.FindOneVfioSriovDevice()
	if worker == "" {
		Skip("no VFIO-capable SR-IOV device is available")
	}
	node, err := clients.Nodes().Get(ctx, worker, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	hostname := node.Labels[corev1.LabelHostname]
	Expect(hostname).NotTo(BeEmpty())

	By("Configuring a VFIO resource through the existing DRA policy")
	Eventually(ctx, func(g Gomega) {
		policy := &sriovv1.SriovNetworkNodePolicy{}
		g.Expect(clients.Get(ctx, runtimeclient.ObjectKey{Namespace: operatorNamespace, Name: policyName}, policy)).To(Succeed())
		policy.Spec.DeviceType = consts.DeviceTypeVfioPci
		policy.Spec.NumVfs = 1
		policy.Spec.NodeSelector = map[string]string{corev1.LabelHostname: hostname}
		policy.Spec.NicSelector = sriovv1.SriovNetworkNicSelector{PfNames: []string{nic.Name}}
		g.Expect(clients.Update(ctx, policy)).To(Succeed())
	}).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())
	WaitForSRIOVStable()
	Eventually(ctx, func(g Gomega) {
		g.Expect(clients.Get(ctx, runtimeclient.ObjectKey{Name: class.Name}, class)).To(Succeed())
		g.Expect(class.Spec.Config).To(HaveLen(1))
		g.Expect(class.Spec.Config[0].Opaque).NotTo(BeNil())
		decoded, err := runtime.Decode(configapi.Decoder, class.Spec.Config[0].Opaque.Parameters.Raw)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(decoded.(*configapi.VfConfig).Driver).To(Equal(consts.DeviceTypeVfioPci))
		count, err := countAdvertisedDRADevices(ctx, worker, extendedResource)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(count).To(Equal(1))
	}).WithTimeout(waitingTime).WithPolling(5 * time.Second).Should(Succeed())

	By("Requesting a VF through limits without an explicit claim or privileged access")
	consumer := pod.GetDefinition()
	consumer.Spec.NodeSelector = map[string]string{corev1.LabelHostname: hostname}
	consumer.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{Privileged: ptr.To(false)}
	consumer.Spec.Containers[0].Resources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceName(extendedResource): resource.MustParse("1")},
		Limits:   corev1.ResourceList{corev1.ResourceName(extendedResource): resource.MustParse("1")},
	}
	Expect(clients.Create(ctx, consumer)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) {
		Expect(clients.Delete(ctx, consumer)).To(Succeed())
		Eventually(ctx, func() bool {
			return errors.IsNotFound(clients.Get(ctx, runtimeclient.ObjectKeyFromObject(consumer), &corev1.Pod{}))
		}).WithTimeout(waitingTime).WithPolling(time.Second).Should(BeTrue())
	})
	Eventually(ctx, func(g Gomega) {
		g.Expect(clients.Get(ctx, runtimeclient.ObjectKeyFromObject(consumer), consumer)).To(Succeed())
		g.Expect(pod.AssertContainerReady(*consumer, consumer.Spec.Containers[0].Name)).To(Succeed())
		g.Expect(consumer.Status.ExtendedResourceClaimStatus).NotTo(BeNil())
	}).WithTimeout(waitingTime).WithPolling(5 * time.Second).Should(Succeed())
	claim := &resourceapi.ResourceClaim{}
	Expect(clients.Get(ctx, runtimeclient.ObjectKey{Namespace: namespaces.Test,
		Name: consumer.Status.ExtendedResourceClaimStatus.ResourceClaimName}, claim)).To(Succeed())
	Expect(claim.Status.Allocation).NotTo(BeNil())
	Expect(claim.Status.Allocation.Devices.Results).To(HaveLen(1))
	Expect(claim.Status.Allocation.Devices.Config).To(ContainElement(SatisfyAll(
		HaveField("Source", resourceapi.AllocationConfigSourceClass),
		HaveField("DeviceConfiguration.Opaque.Driver", consts.DRADriverBaseDeviceClassName),
	)))

	By("Checking the claim CDI specification includes both VFIO character devices")
	cdiRoot := ""
	for _, driverPod := range listDRADriverPods(ctx) {
		if driverPod.Spec.NodeName != worker {
			continue
		}
		for _, volume := range driverPod.Spec.Volumes {
			if volume.Name == "cdi-root" && volume.HostPath != nil {
				cdiRoot = volume.HostPath.Path
			}
		}
	}
	Expect(cdiRoot).NotTo(BeEmpty())
	execCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	// Read from the config daemon's host mount, without exposing host /dev to
	// the consumer. Pass paths as shell arguments rather than interpolating them.
	contents, stderr, err := runCommandOnConfigDaemonWithContext(execCtx, worker, "sh", "-c",
		`for f in "$1"/*"$2"*; do if [ -f "$f" ]; then cat "$f"; exit; fi; done; exit 1`,
		"read-cdi", filepath.Join("/host", cdiRoot), string(claim.UID))
	Expect(err).NotTo(HaveOccurred(), stderr)
	var spec struct {
		Devices []struct {
			ContainerEdits struct {
				DeviceNodes []struct {
					Path string `json:"path"`
					Type string `json:"type"`
				} `json:"deviceNodes"`
			} `json:"containerEdits"`
		} `json:"devices"`
	}
	Expect(yaml.Unmarshal([]byte(contents), &spec)).To(Succeed())
	Expect(spec.Devices).To(HaveLen(1))
	paths := []string{}
	groupPath := ""
	for _, device := range spec.Devices[0].ContainerEdits.DeviceNodes {
		if strings.HasPrefix(device.Path, "/dev/vfio/") {
			Expect(device.Type).To(Equal("c"))
			paths = append(paths, device.Path)
			if device.Path != "/dev/vfio/vfio" && !strings.Contains(strings.TrimPrefix(device.Path, "/dev/vfio/"), "/") {
				groupPath = device.Path
			}
		}
	}
	Expect(paths).To(ContainElement("/dev/vfio/vfio"))
	Expect(groupPath).NotTo(BeEmpty())
	_, stderr, err = pod.ExecCommandWithContext(execCtx, clients, consumer, "sh", "-c",
		`test -c /dev/vfio/vfio && test -c "$1" && exec 3<>/dev/vfio/vfio && exec 4<>"$1"`, "check-vfio", groupPath)
	Expect(err).NotTo(HaveOccurred(), fmt.Sprintf("VFIO device access failed: %s", stderr))
}

// cleanDRAClaims deletes the ResourceClaims and ResourceClaimTemplates of the namespace.
// Callers remove the pods consuming them first.
func cleanDRAClaims(ctx context.Context, namespace string) {
	// Best effort: this runs during teardown, so failures are logged rather than asserted.
	logErr := func(action string, err error) {
		if err != nil && !errors.IsNotFound(err) {
			GinkgoWriter.Printf("DRA cleanup: %s in namespace %s failed: %v\n", action, namespace, err)
		}
	}

	claimList := &resourceapi.ResourceClaimList{}
	err := clients.List(ctx, claimList, runtimeclient.InNamespace(namespace))
	logErr("listing ResourceClaims", err)
	for i := range claimList.Items {
		logErr("deleting ResourceClaim "+claimList.Items[i].Name, clients.Delete(ctx, &claimList.Items[i]))
	}

	templateList := &resourceapi.ResourceClaimTemplateList{}
	err = clients.List(ctx, templateList, runtimeclient.InNamespace(namespace))
	logErr("listing ResourceClaimTemplates", err)
	for i := range templateList.Items {
		logErr("deleting ResourceClaimTemplate "+templateList.Items[i].Name, clients.Delete(ctx, &templateList.Items[i]))
	}
}

// deleteAndWait deletes obj (identified by its name and namespace) and waits until it is gone.
// A missing object is not an error.
func deleteAndWait(ctx context.Context, obj runtimeclient.Object, opts ...runtimeclient.DeleteOption) {
	key := runtimeclient.ObjectKeyFromObject(obj)
	Expect(runtimeclient.IgnoreNotFound(clients.Delete(ctx, obj, opts...))).To(Succeed())
	Eventually(ctx, func(g Gomega) {
		err := clients.Get(ctx, key, obj)
		g.Expect(errors.IsNotFound(err)).To(BeTrue(), "%T %s still exists (err: %v)", obj, key, err)
	}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
}

// deletePodSync deletes the pod gracefully: a forced deletion removes the object without
// waiting for the kubelet, which would release its claims while the container may still run.
func deletePodSync(ctx context.Context, namespace, name string) {
	// The test pods have a zero termination grace period, which also means a forced deletion.
	deleteAndWait(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}},
		runtimeclient.GracePeriodSeconds(1))
}

func deleteClaimSync(ctx context.Context, namespace, name string) {
	deleteAndWait(ctx, &resourceapi.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}})
}

func deleteClaimTemplateSync(ctx context.Context, namespace, name string) {
	deleteAndWait(ctx, &resourceapi.ResourceClaimTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}})
}

func deletePolicySync(ctx context.Context, name string) {
	deleteAndWait(ctx, &sriovv1.SriovNetworkNodePolicy{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace, Name: name}})
}

func isOperatorWebhookEnabled(ctx context.Context) bool {
	cfg := &sriovv1.SriovOperatorConfig{}
	Expect(clients.Get(ctx, runtimeclient.ObjectKey{Name: "default", Namespace: operatorNamespace}, cfg)).To(Succeed())
	return cfg.Spec.EnableOperatorWebhook
}

// draResourceNameSelector returns a CEL expression selecting devices by SR-IOV resource name.
// The has() guard keeps a device without the attribute from aborting the allocation, so
// "no device matches" is not confused with an evaluation error.
func draResourceNameSelector(resourceName string) string {
	domain, name, _ := strings.Cut(consts.DRAResourceNameAttributeKey, "/")
	return fmt.Sprintf(`has(device.attributes["%s"].%s) && device.attributes["%s"].%s == "%s"`,
		domain, name, domain, name, resourceName)
}

// newDRAClaimSpec builds a ResourceClaimSpec with a single request for count devices of
// deviceClassName, optionally narrowed by a CEL expression.
func newDRAClaimSpec(deviceClassName string, count int64, celExpression string) resourceapi.ResourceClaimSpec {
	request := &resourceapi.ExactDeviceRequest{
		DeviceClassName: deviceClassName,
		Count:           count,
	}
	if celExpression != "" {
		request.Selectors = []resourceapi.DeviceSelector{
			{CEL: &resourceapi.CELDeviceSelector{Expression: celExpression}},
		}
	}
	return resourceapi.ResourceClaimSpec{
		Devices: resourceapi.DeviceClaim{
			Requests: []resourceapi.DeviceRequest{{Name: "req-device", Exactly: request}},
		},
	}
}

func createDRAClaim(ctx context.Context, name, deviceClassName string, count int64, celExpression string) {
	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespaces.Test},
		Spec:       newDRAClaimSpec(deviceClassName, count, celExpression),
	}
	Expect(clients.Create(ctx, claim)).To(Succeed())
}

// createDRAPod creates a test pod pinned to node whose container consumes the given claim
// source (a ResourceClaim or a ResourceClaimTemplate) under the draClaimRefName reference.
func createDRAPod(ctx context.Context, name, node string, claimSource corev1.PodResourceClaim) *corev1.Pod {
	claimSource.Name = draClaimRefName
	podObj := pod.GetDefinition()
	podObj.Name = name
	podObj.GenerateName = ""
	podObj.Namespace = namespaces.Test
	podObj.Spec.NodeSelector = map[string]string{"kubernetes.io/hostname": node}
	podObj.Spec.ResourceClaims = []corev1.PodResourceClaim{claimSource}
	podObj.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{{Name: draClaimRefName}}
	created, err := clients.Pods(namespaces.Test).Create(ctx, podObj, metav1.CreateOptions{})
	Expect(err).ToNot(HaveOccurred())
	return created
}

func isClaimReservedFor(claim *resourceapi.ResourceClaim, uid types.UID) bool {
	for _, res := range claim.Status.ReservedFor {
		if res.UID == uid {
			return true
		}
	}
	return false
}

// waitForDRAClaimAllocated waits until the claim is allocated count distinct devices from the
// SR-IOV DRA driver.
func waitForDRAClaimAllocated(ctx context.Context, name string, count int) {
	Eventually(ctx, func(g Gomega) {
		c := &resourceapi.ResourceClaim{}
		g.Expect(clients.Get(ctx, runtimeclient.ObjectKey{Namespace: namespaces.Test, Name: name}, c)).To(Succeed())
		g.Expect(c.Status.Allocation).ToNot(BeNil())
		g.Expect(c.Status.Allocation.Devices.Results).To(HaveLen(count))
		devices := map[string]struct{}{}
		for _, result := range c.Status.Allocation.Devices.Results {
			g.Expect(result.Driver).To(Equal(consts.DRADriverBaseDeviceClassName))
			g.Expect(result.Device).ToNot(BeEmpty())
			g.Expect(result.Pool).ToNot(BeEmpty())
			devices[result.Pool+"/"+result.Device] = struct{}{}
		}
		g.Expect(devices).To(HaveLen(count), "Allocated devices must be distinct")
	}).WithTimeout(waitingTime).WithPolling(5 * time.Second).Should(Succeed())
}

func waitForDRAClaimReservedFor(ctx context.Context, name string, podUID types.UID) {
	Eventually(ctx, func(g Gomega) {
		c := &resourceapi.ResourceClaim{}
		g.Expect(clients.Get(ctx, runtimeclient.ObjectKey{Namespace: namespaces.Test, Name: name}, c)).To(Succeed())
		g.Expect(isClaimReservedFor(c, podUID)).To(BeTrue(), "ResourceClaim %s not reserved for pod %s", name, podUID)
	}).WithTimeout(1 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
}

func waitForPodRunningOnNode(ctx context.Context, name, node string) *corev1.Pod {
	var running *corev1.Pod
	Eventually(ctx, func(g Gomega) {
		p, err := clients.Pods(namespaces.Test).Get(ctx, name, metav1.GetOptions{})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(p.Spec.NodeName).To(Equal(node))
		g.Expect(p.Status.Phase).To(Equal(corev1.PodRunning))
		// Callers exec into the container, so Running alone is not enough.
		g.Expect(pod.AssertContainerReady(*p, p.Spec.Containers[0].Name)).To(Succeed())
		running = p
	}).WithTimeout(waitingTime).WithPolling(5 * time.Second).Should(Succeed())
	return running
}

// expectDRADevicesInPod verifies that every device allocated to the claim is published by the
// driver with the expected SR-IOV resource name, and that the driver exposed it to the pod's
// container through the SRIOVNETWORK_VF_DEVICE_<device> variable set by its CDI edits.
func expectDRADevicesInPod(ctx context.Context, p *corev1.Pod, claimName, resourceName string) {
	claim := &resourceapi.ResourceClaim{}
	Expect(clients.Get(ctx, runtimeclient.ObjectKey{Namespace: namespaces.Test, Name: claimName}, claim)).To(Succeed())
	Expect(claim.Status.Allocation).ToNot(BeNil())

	slices, err := currentDRASlices(ctx)
	Expect(err).ToNot(HaveOccurred())
	published := map[string]string{}
	attrKey := resourceapi.QualifiedName(consts.DRAResourceNameAttributeKey)
	for _, slice := range slices {
		for _, device := range slice.Spec.Devices {
			if attr, ok := device.Attributes[attrKey]; ok && attr.StringValue != nil {
				published[slice.Spec.Pool.Name+"/"+device.Name] = *attr.StringValue
			}
		}
	}

	stdout, stderr, err := pod.ExecCommandWithContext(ctx, clients, p, "env")
	Expect(err).ToNot(HaveOccurred(), stderr)
	env := map[string]string{}
	for _, line := range strings.Split(stdout, "\n") {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			env[key] = value
		}
	}

	for _, result := range claim.Status.Allocation.Devices.Results {
		Expect(published).To(HaveKeyWithValue(result.Pool+"/"+result.Device, resourceName),
			"device %s/%s allocated to ResourceClaim %s is not published as %s", result.Pool, result.Device, claimName, resourceName)
		Expect(env).To(HaveKeyWithValue("SRIOVNETWORK_VF_DEVICE_"+strings.ReplaceAll(result.Device, "-", "_"), Not(BeEmpty())),
			"device %s allocated to ResourceClaim %s is not exposed to pod %s", result.Device, claimName, p.Name)
	}
}

// newDRATestPolicy returns a policy selecting the given PF on node, to be customized by the
// admission webhook specs.
func newDRATestPolicy(name, node, pfName, resourceName string) *sriovv1.SriovNetworkNodePolicy {
	return &sriovv1.SriovNetworkNodePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: operatorNamespace},
		Spec: sriovv1.SriovNetworkNodePolicySpec{
			NodeSelector: map[string]string{"kubernetes.io/hostname": node},
			NumVfs:       initialVFs,
			ResourceName: resourceName,
			Priority:     99,
			NicSelector:  sriovv1.SriovNetworkNicSelector{PfNames: []string{pfName}},
			DeviceType:   consts.DeviceTypeNetDevice,
		},
	}
}

// expectDRAPolicyRejected creates the policy and expects the admission webhook to reject it
// with a message containing reason.
func expectDRAPolicyRejected(ctx context.Context, policy *sriovv1.SriovNetworkNodePolicy, reason string) {
	DeferCleanup(func(cleanupCtx context.Context) {
		// Only reached with an existing policy when the webhook wrongly admitted it:
		// remove it and let the nodes settle before the next spec.
		err := clients.Delete(cleanupCtx, policy)
		if err == nil {
			WaitForSRIOVStable()
			return
		}
		Expect(runtimeclient.IgnoreNotFound(err)).To(Succeed())
	})

	err := clients.Create(ctx, policy)
	Expect(err).To(HaveOccurred(), "Admission webhook must reject policy %s", policy.Name)
	Expect(err.Error()).To(ContainSubstring(reason))
}

// expectDRAPodUnschedulable waits until the scheduler has reported the pod as not schedulable
// (so the check below is not trivially true for a pod it has not looked at yet), then verifies
// the pod stays Pending and its claim stays unallocated.
func expectDRAPodUnschedulable(ctx context.Context, podName, claimName string) {
	Eventually(ctx, func(g Gomega) {
		p, err := clients.Pods(namespaces.Test).Get(ctx, podName, metav1.GetOptions{})
		g.Expect(err).ToNot(HaveOccurred())
		rejected := false
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable {
				rejected = true
			}
		}
		g.Expect(rejected).To(BeTrue(), "scheduler has not reported pod %s as unschedulable: %v", podName, p.Status.Conditions)
	}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())

	Consistently(ctx, func(g Gomega) {
		c := &resourceapi.ResourceClaim{}
		g.Expect(clients.Get(ctx, runtimeclient.ObjectKey{Namespace: namespaces.Test, Name: claimName}, c)).To(Succeed())
		g.Expect(c.Status.Allocation).To(BeNil())

		p, err := clients.Pods(namespaces.Test).Get(ctx, podName, metav1.GetOptions{})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(p.Spec.NodeName).To(BeEmpty())
		g.Expect(p.Status.Phase).To(Equal(corev1.PodPending))
	}).WithTimeout(15 * time.Second).WithPolling(2 * time.Second).Should(Succeed())
}
