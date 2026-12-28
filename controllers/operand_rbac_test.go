/*
Copyright 2026.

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

package controllers

import (
	"context"
	"io"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	sriovnetworkv1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/consts"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/featuregate"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/vars"
)

var _ = Describe("Installed operand RBAC", func() {
	It("switches providers and finalizes with no operator access to installation-owned identities or grants", func() {
		ctx := context.Background()
		namespace := "dra-installed-rbac"
		savedNamespace, savedGate := vars.Namespace, vars.FeatureGate
		vars.Namespace, vars.FeatureGate = namespace, featuregate.New()
		DeferCleanup(func() { vars.Namespace, vars.FeatureGate = savedNamespace, savedGate })
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, ns)).To(Succeed()) })

		// Use the actual installation declarations, not a permissive fake client.
		var installed []*unstructured.Unstructured
		for _, file := range []string{"role", "role_binding", "clusterrole", "clusterrolebinding", "operands_dra"} {
			raw, err := os.ReadFile("deploy/" + file + ".yaml")
			Expect(err).NotTo(HaveOccurred())
			rendered := strings.NewReplacer("${NAMESPACE}", namespace, "$NAMESPACE", namespace).Replace(string(raw))
			decoder := yamlutil.NewYAMLOrJSONDecoder(strings.NewReader(rendered), 4096)
			for {
				obj := &unstructured.Unstructured{}
				err := decoder.Decode(obj)
				if err == io.EOF {
					break
				}
				Expect(err).NotTo(HaveOccurred())
				if obj.Object == nil {
					continue
				}
				if obj.GetKind() != "ClusterRole" && obj.GetKind() != "ClusterRoleBinding" {
					obj.SetNamespace(namespace)
				}
				Expect(k8sClient.Create(ctx, obj)).To(Succeed())
				installed = append(installed, obj)
				DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed()) })
			}
		}
		operatorConfig := rest.CopyConfig(cfg)
		operatorConfig.Impersonate = rest.ImpersonationConfig{
			UserName: "system:serviceaccount:" + namespace + ":sriov-network-operator",
			Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + namespace, "system:authenticated"},
		}
		operator, err := client.New(operatorConfig, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		// Prove this test would reject the old runtime inventory even if the SA is absent.
		Expect(apierrors.IsForbidden(operator.Get(ctx, types.NamespacedName{Namespace: namespace, Name: consts.DRADriverServiceAccountName}, &corev1.ServiceAccount{}))).To(BeTrue())
		config := &sriovnetworkv1.SriovOperatorConfig{ObjectMeta: metav1.ObjectMeta{
			Name: consts.DefaultConfigName, Namespace: namespace,
			Finalizers: []string{sriovnetworkv1.OPERATORCONFIGFINALIZERNAME},
		}}
		Expect(k8sClient.Create(ctx, config)).To(Succeed())
		DeferCleanup(func() {
			config.Finalizers = nil
			Expect(client.IgnoreNotFound(k8sClient.Update(ctx, config))).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, config))).To(Succeed())
		})
		reconciler := &SriovOperatorConfigReconciler{Client: operator, Scheme: k8sClient.Scheme()}
		for _, enabled := range []bool{false, true, false, true} {
			vars.FeatureGate.Set(map[string]bool{consts.DynamicResourceAllocationFeatureGate: enabled})
			Eventually(func() error { return reconciler.syncResourceProvider(ctx, config) }, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		}
		// Exercise the same finalizer entry point used by standalone teardown.
		_, err = reconciler.handleSriovOperatorConfigDeletion(ctx, config, log.Log)
		Expect(err).NotTo(HaveOccurred())
		Expect(config.Finalizers).NotTo(ContainElement(sriovnetworkv1.OPERATORCONFIGFINALIZERNAME))
		for _, obj := range installed {
			if obj.GetName() == "sriov-network-operator" {
				continue
			}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj.DeepCopy())).To(Succeed())
		}
	})
})
