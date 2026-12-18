package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	draconsts "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	securityv1 "github.com/openshift/api/security/v1"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sriovv1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/consts"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/test/util/namespaces"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/test/util/pod"
)

func testDRAAutoAttach(ctx SpecContext, node, policyName, className, resource, refNamespace string, count int) {
	nadNamespace := refNamespace
	if nadNamespace == "" {
		nadNamespace = namespaces.Test
	}
	network := &sriovv1.SriovNetwork{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "test-dra-auto-", Namespace: operatorNamespace},
		Spec:       sriovv1.SriovNetworkSpec{ResourceName: draResourceName, NetworkNamespace: nadNamespace},
	}
	Expect(clients.Create(ctx, network)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) { Expect(clients.Delete(ctx, network)).To(Succeed()) })
	assertConditionWithContext(ctx, network, sriovv1.ConditionReady, metav1.ConditionTrue)

	policy := &sriovv1.SriovNetworkNodePolicy{}
	Expect(clients.Get(ctx, client.ObjectKey{Namespace: operatorNamespace, Name: policyName}, policy)).To(Succeed())
	original := policy.DeepCopy()
	policy.Spec.NetworkAttachmentDefinitionRef = &sriovv1.NetworkAttachmentDefinitionReference{Name: network.Name, Namespace: refNamespace}
	Expect(clients.Patch(ctx, policy, client.MergeFrom(original))).To(Succeed())
	DeferCleanup(func(ctx SpecContext) {
		restored := policy.DeepCopy()
		restored.Spec.NetworkAttachmentDefinitionRef = original.Spec.NetworkAttachmentDefinitionRef
		Expect(clients.Patch(ctx, restored, client.MergeFrom(policy))).To(Succeed())
	})

	// Allocation can start as soon as the Pod exists. Wait for the scheduler's
	// view of the pool to include the mapping before submitting the consumer.
	var devices map[string]resourceapi.Device
	sliceCtx, cancelSlices := context.WithTimeout(ctx, waitingTime)
	defer cancelSlices()
	Eventually(sliceCtx, func(g Gomega) {
		var err error
		devices, err = advertisedDRADevices(sliceCtx, node, resource)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(devices).To(HaveLen(initialVFs))
		for _, device := range devices {
			g.Expect(device.Attributes[draconsts.AttributeNetAttachDefName].StringValue).To(HaveValue(Equal(network.Name)))
			namespace, found := device.Attributes[draconsts.AttributeNetAttachDefNamespace]
			if refNamespace == "" {
				g.Expect(found).To(BeFalse(), "unexpected advertised NAD namespace")
			} else {
				g.Expect(namespace.StringValue).To(HaveValue(Equal(refNamespace)))
			}
		}
	}).WithPolling(time.Second).Should(Succeed())

	template := &resourceapi.ResourceClaimTemplate{ObjectMeta: metav1.ObjectMeta{GenerateName: "auto-vf-", Namespace: namespaces.Test}}
	template.Spec.Spec.Devices.Requests = []resourceapi.DeviceRequest{{
		Name: "vf", Exactly: &resourceapi.ExactDeviceRequest{DeviceClassName: className, Count: int64(count)},
	}}
	Expect(clients.Create(ctx, template)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) { Expect(clients.Delete(ctx, template)).To(Succeed()) })

	consumer := pod.RedefineWithNodeSelector(pod.GetDefinition(), node)
	// The attachment checks only read API objects and do not need NET_RAW.
	consumer.Spec.Containers[0].SecurityContext.Capabilities.Add = nil
	if isOpenShiftCluster(ctx) {
		// Admit the pod with the SCC available when the driver patches its
		// annotations. The test admin can otherwise get anyuid defaults.
		consumer.Annotations = map[string]string{securityv1.RequiredSCCAnnotation: "restricted-v2"}
	}
	// Allow kubelet to tear down the sandbox before the next spec reuses its VFs.
	consumer.Spec.TerminationGracePeriodSeconds = ptr.To[int64](30)
	consumer.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "vf", ResourceClaimTemplateName: ptr.To(template.Name)}}
	consumer.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{{Name: "vf"}}
	Expect(consumer.Annotations).NotTo(HaveKey(nadv1.NetworkAttachmentAnnot))
	Expect(clients.Create(ctx, consumer)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) {
		Expect(clients.Delete(ctx, consumer)).To(Succeed())
		cleanupCtx, cancel := context.WithTimeout(ctx, waitingTime)
		defer cancel()
		Eventually(cleanupCtx, func() (bool, error) {
			err := clients.Get(cleanupCtx, client.ObjectKeyFromObject(consumer), &corev1.Pod{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			if err != nil {
				return false, fmt.Errorf("wait for deletion of Pod %s/%s: %w", consumer.Namespace, consumer.Name, err)
			}
			return false, nil
		}).WithPolling(time.Second).Should(BeTrue())
	})
	readyCtx, cancelReady := context.WithTimeout(ctx, waitingTime)
	defer cancelReady()
	var denied bool
	Eventually(readyCtx, func(g Gomega) {
		g.Expect(clients.Get(readyCtx, client.ObjectKeyFromObject(consumer), consumer)).To(Succeed())
		readyErr := pod.AssertContainerReady(*consumer, consumer.Spec.Containers[0].Name)
		if readyErr != nil && consumer.Namespace != nadNamespace {
			var err error
			denied, err = multusNamespaceIsolationDenied(readyCtx, consumer, nadNamespace)
			g.Expect(err).NotTo(HaveOccurred())
			if denied {
				return
			}
		}
		g.Expect(readyErr).To(Succeed())
	}).WithPolling(time.Second).Should(Succeed())

	var selections []nadv1.NetworkSelectionElement
	Expect(json.Unmarshal([]byte(consumer.Annotations[nadv1.NetworkAttachmentAnnot]), &selections)).To(Succeed())
	Expect(selections).To(HaveLen(count))
	var interfaces []string
	for _, selection := range selections {
		Expect(selection.Name).To(Equal(network.Name))
		Expect(selection.Namespace).To(Equal(nadNamespace))
		Expect(selection.InterfaceRequest).NotTo(BeEmpty())
		Expect(interfaces).NotTo(ContainElement(selection.InterfaceRequest))
		interfaces = append(interfaces, selection.InterfaceRequest)
	}
	if denied {
		Skip(fmt.Sprintf("Multus namespace isolation blocks attachments from %s to %s", consumer.Namespace, nadNamespace))
	}

	Expect(consumer.Status.ResourceClaimStatuses).To(HaveLen(1))
	claimName := consumer.Status.ResourceClaimStatuses[0].ResourceClaimName
	Expect(claimName).NotTo(BeNil())
	claim := &resourceapi.ResourceClaim{}
	Expect(clients.Get(ctx, client.ObjectKey{Namespace: consumer.Namespace, Name: *claimName}, claim)).To(Succeed())
	Expect(claim.Status.Allocation).NotTo(BeNil())
	allocations := claim.Status.Allocation.Devices.Results
	Expect(allocations).To(HaveLen(count))
	var allocatedPCI []string
	for _, allocation := range allocations {
		Expect(allocation.Driver).To(Equal(consts.DRADriverBaseDeviceClassName))
		pci := devices[allocation.Pool+"/"+allocation.Device].Attributes["k8s.cni.cncf.io/deviceID"].StringValue
		Expect(pci).To(HaveValue(Not(BeEmpty())))
		allocatedPCI = append(allocatedPCI, *pci)
	}

	var statuses []nadv1.NetworkStatus
	Expect(json.Unmarshal([]byte(consumer.Annotations[nadv1.NetworkStatusAnnot]), &statuses)).To(Succeed())
	var attachedPCI, attachedInterfaces []string
	for _, status := range statuses {
		if status.Name == nadNamespace+"/"+network.Name {
			Expect(status.DeviceInfo).NotTo(BeNil(), "missing device-info for %s on %s", status.Interface, status.Name)
			Expect(status.DeviceInfo.Pci).NotTo(BeNil())
			attachedPCI = append(attachedPCI, status.DeviceInfo.Pci.PciAddress)
			attachedInterfaces = append(attachedInterfaces, status.Interface)
		}
	}
	Expect(attachedInterfaces).To(ConsistOf(interfaces))
	Expect(attachedPCI).To(ConsistOf(allocatedPCI))
}

func multusNamespaceIsolationDenied(ctx context.Context, consumer *corev1.Pod, nadNamespace string) (bool, error) {
	selector := fields.Set{"involvedObject.uid": string(consumer.UID), "reason": "FailedCreatePodSandBox"}
	events, err := clients.Events(consumer.Namespace).List(ctx, metav1.ListOptions{FieldSelector: selector.AsSelector().String()})
	if err != nil {
		return false, fmt.Errorf("list sandbox failure events for Pod %s/%s: %w", consumer.Namespace, consumer.Name, err)
	}
	message := fmt.Sprintf("namespace isolation enabled, annotation violates permission, pod is in namespace %s but refers to target namespace %s", consumer.Namespace, nadNamespace)
	denial := regexp.MustCompile(regexp.QuoteMeta(message) + `([^a-z0-9-]|$)`)
	for _, event := range events.Items {
		if denial.MatchString(event.Message) {
			return true, nil
		}
	}
	return false, nil
}
