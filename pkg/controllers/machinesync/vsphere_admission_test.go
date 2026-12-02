/*
Copyright 2026 Red Hat, Inc.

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

package machinesync

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissiontestutils "github.com/openshift/cluster-capi-operator/pkg/admissionpolicy/testutils"
	"github.com/openshift/cluster-capi-operator/pkg/test"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

var _ = Describe("Unsupported vSphere fields admission", Ordered, func() {
	var (
		namespace                *corev1.Namespace
		legacyObjects            []*unstructured.Unstructured
		legacyUnsupportedObjects []*unstructured.Unstructured
	)

	newObject := func(kind string) *unstructured.Unstructured {
		spec := map[string]interface{}{"template": "test-template", "cloneMode": "fullClone", "network": map[string]interface{}{"devices": []interface{}{}}}
		if kind == "VSphereMachineTemplate" {
			spec = map[string]interface{}{"template": map[string]interface{}{"spec": spec}}
		}

		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "infrastructure.cluster.x-k8s.io/v1beta1", "kind": kind,
			"metadata": map[string]interface{}{"generateName": "vsphere-admission-", "namespace": namespace.Name},
			"spec":     spec,
		}}
	}

	BeforeAll(func() {
		_, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{
			test.GenerateSchemalessSpecStatusCRD(schema.GroupVersionKind{Group: "infrastructure.cluster.x-k8s.io", Version: "v1beta1", Kind: "VSphereMachine"}),
			test.GenerateSchemalessSpecStatusCRD(schema.GroupVersionKind{Group: "infrastructure.cluster.x-k8s.io", Version: "v1beta1", Kind: "VSphereMachineTemplate"}),
		}})
		Expect(err).NotTo(HaveOccurred())

		namespace = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "vsphere-admission-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, namespace)).To(Succeed()) })

		for _, kind := range []string{"VSphereMachine", "VSphereMachineTemplate"} {
			obj := newObject(kind)

			path := []string{"spec", "cloneMode"}
			if kind == "VSphereMachineTemplate" {
				path = []string{"spec", "template", "spec", "cloneMode"}
			}

			unstructured.RemoveNestedField(obj.Object, path...)
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, obj)).To(Succeed()) })

			legacyObjects = append(legacyObjects, obj)
		}

		for _, kind := range []string{"VSphereMachine", "VSphereMachineTemplate"} {
			obj := newObject(kind)

			path := []string{"spec", "storagePolicyName"}
			if kind == "VSphereMachineTemplate" {
				path = []string{"spec", "template", "spec", "storagePolicyName"}
			}

			Expect(unstructured.SetNestedField(obj.Object, "gold", path...)).To(Succeed(), "failed to configure legacy %s storage policy", kind)
			obj.SetFinalizers([]string{"test.openshift.io/legacy-cleanup"})
			Expect(k8sClient.Create(ctx, obj)).To(Succeed(), "failed to create legacy unsupported %s before installing admission policies", kind)
			DeferCleanup(func() {
				Eventually(func() error {
					if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
						return err
					}

					obj.SetFinalizers(nil)

					return k8sClient.Update(ctx, obj)
				}, setupTimeout).Should(Succeed(), "failed to clear legacy %s test finalizer", kind)
				Expect(k8sClient.Delete(ctx, obj)).To(Succeed(), "failed to delete legacy unsupported %s", kind)
			})

			legacyUnsupportedObjects = append(legacyUnsupportedObjects, obj)
		}

		data, err := os.ReadFile("../../../capi-operator-manifests/vsphere/manifests.yaml")
		Expect(err).NotTo(HaveOccurred())

		decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)

		for {
			var raw runtime.RawExtension

			err := decoder.Decode(&raw)
			if errors.Is(err, io.EOF) {
				break
			}

			Expect(err).NotTo(HaveOccurred())
			decoded, _, err := unstructured.UnstructuredJSONScheme.Decode(raw.Raw, nil, nil)
			Expect(err).NotTo(HaveOccurred())

			u := decoded.(*unstructured.Unstructured)

			var policy client.Object

			if u.GetKind() == "ValidatingAdmissionPolicyBinding" {
				binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
				Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, binding)).To(Succeed())
				binding.Spec.MatchResources.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": namespace.Name}}
				policy = binding
			} else if u.GetKind() == "ValidatingAdmissionPolicy" {
				vap := &admissionv1.ValidatingAdmissionPolicy{}
				Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, vap)).To(Succeed())
				policy = vap
			} else {
				continue
			}

			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, policy)).To(Succeed()) })
		}

		sentinel := newObject("VSphereMachine")
		Expect(unstructured.SetNestedField(sentinel.Object, "unsupported", "spec", "thumbprint")).To(Succeed())
		Eventually(func() error { return k8sClient.Create(ctx, sentinel, client.DryRunAll) }, setupTimeout).
			Should(MatchError(ContainSubstring("thumbprint is not supported")))
	})

	DescribeTable("should allow legacy clone-mode finalizer-only updates", func(index int) {
		original := legacyObjects[index]
		obj := original.DeepCopy()
		obj.SetFinalizers([]string{"test.openshift.io/legacy-cleanup"})
		Expect(k8sClient.Update(ctx, obj, client.DryRunAll)).To(Succeed(), "finalizer-only dry-run update of legacy %s must succeed", obj.GetKind())

		Expect(k8sClient.Update(ctx, obj)).To(Succeed(), "failed to add a test finalizer to legacy %s", obj.GetKind())
		DeferCleanup(func() {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(original), obj)).To(Succeed(), "failed to read legacy %s for cleanup", obj.GetKind())
			obj.SetFinalizers(nil)
			Expect(k8sClient.Update(ctx, obj)).To(Succeed(), "failed to clean up legacy %s test finalizer", obj.GetKind())
		})
		obj.SetFinalizers(nil)
		Expect(k8sClient.Update(ctx, obj)).To(Succeed(), "finalizer removal from legacy %s must succeed without cloneMode", obj.GetKind())
	},
		Entry("Machine", 0),
		Entry("MachineTemplate", 1),
	)

	DescribeTable("should deny spec changes with legacy clone-mode omission", func(index int) {
		original := legacyObjects[index]
		obj := original.DeepCopy()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(original), obj)).To(Succeed(), "failed to read legacy %s before changing its spec", obj.GetKind())

		path := []string{"spec", "numCPUs"}
		if obj.GetKind() == "VSphereMachineTemplate" {
			path = []string{"spec", "template", "spec", "numCPUs"}
		}

		Expect(unstructured.SetNestedField(obj.Object, int64(4), path...)).To(Succeed(), "failed to change legacy %s CPU count", obj.GetKind())
		Expect(k8sClient.Update(ctx, obj, client.DryRunAll)).To(MatchError(ContainSubstring("cloneMode is not supported")), "spec-changing update of legacy %s must still require cloneMode", obj.GetKind())
	},
		Entry("Machine", 0),
		Entry("MachineTemplate", 1),
	)

	DescribeTable("should allow finalizer removal from legacy unsupported specs", func(index int) {
		obj := legacyUnsupportedObjects[index].DeepCopy()
		obj.SetFinalizers(nil)
		Expect(k8sClient.Update(ctx, obj)).To(Succeed(), "finalizer-only update of legacy %s with explicit fullClone and storagePolicyName must succeed", obj.GetKind())
	},
		Entry("Machine", 0),
		Entry("MachineTemplate", 1),
	)

	DescribeTable("should deny spec changes to legacy unsupported specs", func(index int) {
		obj := legacyUnsupportedObjects[index].DeepCopy()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed(), "failed to read legacy %s", obj.GetKind())

		path := []string{"spec", "numCPUs"}
		if obj.GetKind() == "VSphereMachineTemplate" {
			path = []string{"spec", "template", "spec", "numCPUs"}
		}

		Expect(unstructured.SetNestedField(obj.Object, int64(4), path...)).To(Succeed(), "failed to change legacy %s CPU count", obj.GetKind())
		Expect(k8sClient.Update(ctx, obj, client.DryRunAll)).To(MatchError(ContainSubstring("storagePolicyName is not supported")), "spec-changing update must still reject unsupported storage policy")
	},
		Entry("Machine", 0),
		Entry("MachineTemplate", 1),
	)

	It("should ship the vSphere admission profile", func() {
		Expect(admissiontestutils.LoadAdmissionPolicyProfiles()).To(HaveKey("vsphere"))

		warningClient, warnings, err := admissiontestutils.SetupClientWithWarningCollector(cfg, k8sClient.Scheme())
		Expect(err).NotTo(HaveOccurred())

		for _, kind := range []string{"VSphereMachine", "VSphereMachineTemplate"} {
			obj := newObject(kind)

			path := []string{"spec", "network", "devices"}
			if kind == "VSphereMachineTemplate" {
				path = []string{"spec", "template", "spec", "network", "devices"}
			}

			Expect(unstructured.SetNestedSlice(obj.Object, []interface{}{map[string]interface{}{"networkName": "test-network", "dhcp4": true, "macAddr": "02:00:00:00:00:01"}}, path...)).To(Succeed())
			warnings.Reset()
			Eventually(func(g Gomega) {
				g.Expect(warningClient.Create(ctx, obj, client.DryRunAll)).To(Succeed())
				g.Expect(warnings.Messages()).To(ContainElement(ContainSubstring("macAddr is not yet supported")))
			}, setupTimeout).Should(Succeed())
		}
	})

	DescribeTableSubtree("should validate Machines and MachineTemplates", func(kind string) {
		DescribeTable("should validate create and update", func(field string, value interface{}, denied bool) {
			obj := newObject(kind)
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			stored := obj.DeepCopy()

			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, stored)).To(Succeed()) })

			path := []string{"spec"}
			if kind == "VSphereMachineTemplate" {
				path = append(path, "template", "spec")
			}

			if field != "" {
				if value == nil {
					unstructured.RemoveNestedField(obj.Object, append(path, field)...)
				} else {
					Expect(unstructured.SetNestedField(obj.Object, value, append(path, field)...)).To(Succeed())
				}
			}

			err := k8sClient.Update(ctx, obj, client.DryRunAll)
			if denied {
				Expect(err).To(MatchError(ContainSubstring(field + " is not supported")))
			} else {
				Expect(err).NotTo(HaveOccurred())
			}

			obj.SetResourceVersion("")
			obj.SetName("")

			err = k8sClient.Create(ctx, obj, client.DryRunAll)
			if denied {
				Expect(err).To(MatchError(ContainSubstring(field + " is not supported")))
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
		},
			Entry("omitted unsupported fields", "", nil, false),
			Entry("omitted clone mode", "cloneMode", nil, true),
			Entry("empty clone mode", "cloneMode", "", true),
			Entry("explicit linked clone", "cloneMode", "linkedClone", false),
			Entry("unknown IPAM group", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"addressesFromPools": []interface{}{map[string]interface{}{"apiGroup": "custom.io", "kind": "InClusterIPPool", "name": "pool"}}}}}, true),
			Entry("unknown IPAM kind", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"addressesFromPools": []interface{}{map[string]interface{}{"apiGroup": "ipam.cluster.x-k8s.io", "kind": "CustomPool", "name": "pool"}}}}}, true),
			Entry("missing IPAM group", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"addressesFromPools": []interface{}{map[string]interface{}{"kind": "InClusterIPPool", "name": "pool"}}}}}, true),
			Entry("namespaced IPAM pool", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"addressesFromPools": []interface{}{map[string]interface{}{"apiGroup": "ipam.cluster.x-k8s.io", "kind": "InClusterIPPool", "name": "pool"}}}}}, false),
			Entry("global IPAM pool", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"addressesFromPools": []interface{}{map[string]interface{}{"apiGroup": "ipam.cluster.x-k8s.io", "kind": "GlobalInClusterIPPool", "name": "pool"}}}}}, false),
			Entry("nestedHV true", "nestedHV", true, true),
			Entry("nestedHV false", "nestedHV", false, true),
			Entry("fault tolerance encryption", "ftEncryptionMode", "ftEncryptionRequired", true),
			Entry("migration encryption", "migrateEncryption", "required", true),
			Entry("crypto key", "cryptoKeyID", "key", true),
			Entry("crypto profile", "cryptoProfile", "profile", true),
			Entry("storage policy", "storagePolicyName", "gold", true),
			Entry("hardware version", "hardwareVersion", "vmx-19", true),
			Entry("PCI devices", "pciDevices", []interface{}{map[string]interface{}{"deviceId": int64(1), "vendorId": int64(1)}}, true),
			Entry("empty fault tolerance encryption", "ftEncryptionMode", "", false),
			Entry("empty migration encryption", "migrateEncryption", "", false),
			Entry("empty crypto key", "cryptoKeyID", "", false),
			Entry("empty crypto profile", "cryptoProfile", "", false),
			Entry("empty storage policy", "storagePolicyName", "", false),
			Entry("empty hardware version", "hardwareVersion", "", false),
			Entry("empty PCI devices", "pciDevices", []interface{}{}, false),
		)
	}, Entry("Machine", "VSphereMachine"), Entry("MachineTemplate", "VSphereMachineTemplate"))

	Context("with upstream CAPV CRDs", func() {
		BeforeAll(func() {
			_, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{Paths: []string{"testdata/vsphere"}, ErrorIfPathMissing: true})
			Expect(err).NotTo(HaveOccurred())
		})

		DescribeTableSubtree("should match both served versions", func(version, kind string) {
			DescribeTable("should enforce generated policy on create", func(field string, value interface{}, denied bool) {
				obj := newObject(kind)
				obj.SetAPIVersion("infrastructure.cluster.x-k8s.io/" + version)

				path := []string{"spec"}
				if kind == "VSphereMachineTemplate" {
					path = append(path, "template", "spec")
				}

				if field != "" {
					if value == nil {
						unstructured.RemoveNestedField(obj.Object, append(path, field)...)
					} else {
						Expect(unstructured.SetNestedField(obj.Object, value, append(path, field)...)).To(Succeed())
					}
				}

				err := k8sClient.Create(ctx, obj, client.DryRunAll)
				if version == "v1beta2" && field == "cloneMode" && value == "" {
					// v1beta2 rejects empty enum values before admission; omission still exercises CEL.
					Expect(apierrors.IsInvalid(err)).To(BeTrue())
					Expect(err).To(MatchError(ContainSubstring("cloneMode: Unsupported value")))

					return
				}

				if denied {
					Expect(err).To(MatchError(ContainSubstring("denied request: " + strings.Join(path, ".") + "." + field + " is not supported")))
				} else {
					Expect(err).NotTo(HaveOccurred())
				}
			},
				Entry("control", "", nil, false),
				Entry("omitted clone mode", "cloneMode", nil, true),
				Entry("empty clone mode", "cloneMode", "", true),
				Entry("explicit linked clone", "cloneMode", "linkedClone", false),
				Entry("nested virtualization", "nestedHV", true, true),
				Entry("explicit false nested virtualization", "nestedHV", false, true),
				Entry("fault tolerance encryption", "ftEncryptionMode", "ftEncryptionRequired", true),
				Entry("migration encryption", "migrateEncryption", "required", true),
				Entry("crypto profile", "cryptoProfile", "profile", true),
				Entry("PCI devices", "pciDevices", []interface{}{map[string]interface{}{"deviceId": int64(1), "vendorId": int64(1)}}, true),
				Entry("crypto key", "cryptoKeyID", "key", true),
				Entry("storage policy", "storagePolicyName", "gold", true),
				Entry("hardware version", "hardwareVersion", "vmx-19", true),
				Entry("unknown IPAM", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"networkName": "test-network", "addressesFromPools": []interface{}{map[string]interface{}{"apiGroup": "custom.io", "kind": "CustomPool", "name": "pool"}}}}}, true),
				Entry("supported IPAM", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"networkName": "test-network", "addressesFromPools": []interface{}{map[string]interface{}{"apiGroup": "ipam.cluster.x-k8s.io", "kind": "InClusterIPPool", "name": "pool"}}}}}, false),
			)

			It("should accept unchanged updates", func() {
				obj := newObject(kind)
				obj.SetAPIVersion("infrastructure.cluster.x-k8s.io/" + version)
				Expect(k8sClient.Create(ctx, obj)).To(Succeed())
				DeferCleanup(func() { Expect(k8sClient.Delete(ctx, obj)).To(Succeed()) })
				Expect(k8sClient.Update(ctx, obj, client.DryRunAll)).To(Succeed())
			})
		},
			Entry("v1beta1 Machine", "v1beta1", "VSphereMachine"),
			Entry("v1beta1 Template", "v1beta1", "VSphereMachineTemplate"),
			Entry("v1beta2 Machine", "v1beta2", "VSphereMachine"),
			Entry("v1beta2 Template", "v1beta2", "VSphereMachineTemplate"),
		)
	})
})
