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
	"fmt"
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
		spec := map[string]interface{}{"template": "test-template", "cloneMode": "fullClone", "network": map[string]interface{}{"devices": []interface{}{map[string]interface{}{"networkName": "net", "dhcp4": true}}}}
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
		Expect(err).NotTo(HaveOccurred(), "the vSphere CRDs must install")

		namespace = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "vsphere-admission-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed(), "the test namespace must be created")
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, namespace)).To(Succeed(), "the test namespace must be deleted") })

		for _, kind := range []string{"VSphereMachine", "VSphereMachineTemplate"} {
			obj := newObject(kind)

			path := []string{"spec", "cloneMode"}
			if kind == "VSphereMachineTemplate" {
				path = []string{"spec", "template", "spec", "cloneMode"}
			}

			unstructured.RemoveNestedField(obj.Object, path...)

			devicesPath := append(path[:len(path)-1], "network", "devices")
			Expect(unstructured.SetNestedField(obj.Object, []interface{}{}, devicesPath...)).To(Succeed(), "legacy %s fixture must exercise empty-network cleanup", kind)
			Expect(k8sClient.Create(ctx, obj)).To(Succeed(), "a legacy %s without cloneMode must be created", kind)
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, obj)).To(Succeed(), "the legacy %s must be deleted", kind) })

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
		Expect(err).NotTo(HaveOccurred(), "the vSphere manifests must be readable")

		decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)

		for {
			var raw runtime.RawExtension

			err := decoder.Decode(&raw)
			if errors.Is(err, io.EOF) {
				break
			}

			Expect(err).NotTo(HaveOccurred(), "the manifests must decode")
			decoded, _, err := unstructured.UnstructuredJSONScheme.Decode(raw.Raw, nil, nil)
			Expect(err).NotTo(HaveOccurred(), "each manifest must decode to an unstructured object")

			u := decoded.(*unstructured.Unstructured)

			var policy client.Object

			if u.GetKind() == "ValidatingAdmissionPolicyBinding" {
				binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
				Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, binding)).To(Succeed(), "the binding manifest must decode")
				binding.Spec.MatchResources.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": namespace.Name}}
				policy = binding
			} else if u.GetKind() == "ValidatingAdmissionPolicy" {
				vap := &admissionv1.ValidatingAdmissionPolicy{}
				Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, vap)).To(Succeed(), "the policy manifest must decode")
				policy = vap
			} else {
				continue
			}

			Expect(k8sClient.Create(ctx, policy)).To(Succeed(), "the shipped admission policy must be created")
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, policy)).To(Succeed(), "the admission policy must be deleted") })
		}

		sentinel := newObject("VSphereMachine")
		Expect(unstructured.SetNestedField(sentinel.Object, "unsupported", "spec", "thumbprint")).To(Succeed(), "the unsupported-field sentinel must be built")
		Eventually(func() error { return k8sClient.Create(ctx, sentinel, client.DryRunAll) }, setupTimeout).
			Should(MatchError(ContainSubstring("thumbprint is not supported")), "installed policies must deny unsupported fields")
	})

	DescribeTable("should allow legacy clone-mode and empty-network finalizer-only updates", func(index int) {
		original := legacyObjects[index]
		obj := original.DeepCopy()
		obj.SetFinalizers([]string{"test.openshift.io/legacy-cleanup"})
		Expect(k8sClient.Update(ctx, obj, client.DryRunAll)).To(Succeed(), "finalizer-only dry-run update of legacy %s must succeed", obj.GetKind())

		DeferCleanup(func() {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(original), obj)).To(Succeed(), "failed to read legacy %s for cleanup", obj.GetKind())
			obj.SetFinalizers(nil)
			Expect(k8sClient.Update(ctx, obj)).To(Succeed(), "failed to clean up legacy %s test finalizer", obj.GetKind())
		})
		Expect(k8sClient.Update(ctx, obj)).To(Succeed(), "failed to add a test finalizer to legacy %s", obj.GetKind())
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
		path[len(path)-1] = "network"
		Expect(unstructured.SetNestedMap(obj.Object, map[string]interface{}{"devices": []interface{}{map[string]interface{}{"networkName": "net", "dhcp4": true}}}, path...)).To(Succeed(), "failed to isolate missing cloneMode with a supported network")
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
		Expect(admissiontestutils.LoadAdmissionPolicyProfiles()).To(HaveKey("vsphere"), "the operator must ship a vSphere admission profile")
	})

	It("should warn that macAddr is not yet honored", func() {
		warningClient, warnings, err := admissiontestutils.SetupClientWithWarningCollector(cfg, k8sClient.Scheme())
		Expect(err).NotTo(HaveOccurred(), "the warning collector client must be created")

		for _, kind := range []string{"VSphereMachine", "VSphereMachineTemplate"} {
			obj := newObject(kind)

			path := []string{"spec", "network", "devices"}
			if kind == "VSphereMachineTemplate" {
				path = []string{"spec", "template", "spec", "network", "devices"}
			}

			Expect(unstructured.SetNestedSlice(obj.Object, []interface{}{map[string]interface{}{"networkName": "test-network", "dhcp4": true, "macAddr": "02:00:00:00:00:01"}}, path...)).To(Succeed(), "the macAddr fixture must be built for %s", kind)
			warnings.Reset()
			Eventually(func(g Gomega) {
				g.Expect(warningClient.Create(ctx, obj, client.DryRunAll)).To(Succeed(), "a supported macAddr field must be admitted")
				g.Expect(warnings.Messages()).To(ContainElement(ContainSubstring("macAddr is not yet supported")), "an accepted macAddr must warn that it is not yet honored")
			}, setupTimeout).Should(Succeed(), "the warning recorder must observe the accepted macAddr")
		}
	})

	DescribeTable("should validate child template metadata", func(field string, values map[string]interface{}, denied bool) {
		obj := newObject("VSphereMachineTemplate")
		Expect(k8sClient.Create(ctx, obj)).To(Succeed(), "the template fixture must be created")
		stored := obj.DeepCopy()

		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, stored)).To(Succeed(), "the template fixture must be deleted") })
		Expect(unstructured.SetNestedField(obj.Object, values, "spec", "template", "metadata", field)).To(Succeed(), "the %s fixture must be built", field)

		expected := Succeed()

		if denied {
			expected = MatchError(ContainSubstring("spec.template.metadata is not supported"))
		}

		Expect(k8sClient.Update(ctx, obj, client.DryRunAll)).To(expected, "template metadata update must not lose child metadata")
		obj.SetResourceVersion("")
		obj.SetName("")
		Expect(k8sClient.Create(ctx, obj, client.DryRunAll)).To(expected, "template metadata create must not lose child metadata")
	},
		Entry("child labels", "labels", map[string]interface{}{"example.com/child": "value"}, true),
		Entry("child annotations", "annotations", map[string]interface{}{"example.com/child": "value"}, true),
		Entry("empty child labels", "labels", map[string]interface{}{}, false),
		Entry("empty child annotations", "annotations", map[string]interface{}{}, false),
	)

	DescribeTableSubtree("should validate Machines and MachineTemplates", func(kind string) {
		networkDevices := func(count int) map[string]interface{} {
			devices := make([]interface{}, count)
			for i := range devices {
				devices[i] = map[string]interface{}{"networkName": fmt.Sprintf("net-%d", i), "dhcp4": true}
			}

			return map[string]interface{}{"devices": devices}
		}

		tagIDs := func(count int) []interface{} {
			tags := make([]interface{}, count)
			for i := range tags {
				tags[i] = fmt.Sprintf("urn:vmomi:InventoryServiceTag:00000000-0000-0000-0000-%012d:GLOBAL", i)
			}

			return tags
		}

		It("should allow a compatible absolute folder", func() {
			obj := newObject(kind)
			path := []string{"spec"}

			if kind == "VSphereMachineTemplate" {
				path = append(path, "template", "spec")
			}

			Expect(unstructured.SetNestedField(obj.Object, "DC", append(path, "datacenter")...)).To(Succeed(), "failed to configure %s datacenter", kind)
			Expect(unstructured.SetNestedField(obj.Object, "/DC/vm/workers", append(path, "folder")...)).To(Succeed(), "failed to configure %s absolute folder", kind)
			Expect(k8sClient.Create(ctx, obj, client.DryRunAll)).To(Succeed(), "%s admission must allow a compatible absolute folder", kind)
		})

		DescribeTable("should limit named disks and reject legacy resizes on create and update", func(namedCount, legacyCount int, denied bool) {
			obj := newObject(kind)
			Expect(k8sClient.Create(ctx, obj)).To(Succeed(), "failed to create %s disk-count fixture", kind)
			stored := obj.DeepCopy()

			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, stored)).To(Succeed(), "failed to delete %s disk-count fixture", kind)
			})

			path := []string{"spec"}
			if kind == "VSphereMachineTemplate" {
				path = append(path, "template", "spec")
			}

			disks := []interface{}{}
			for i := 0; i < namedCount; i++ {
				disks = append(disks, map[string]interface{}{"name": fmt.Sprintf("disk-%d", i), "sizeGiB": int64(20)})
			}

			legacy := []interface{}{}
			for i := 0; i < legacyCount; i++ {
				legacy = append(legacy, int64(20))
			}

			Expect(unstructured.SetNestedSlice(obj.Object, disks, append(path, "dataDisks")...)).To(Succeed(), "failed to set %s named disks", kind)
			Expect(unstructured.SetNestedSlice(obj.Object, legacy, append(path, "additionalDisksGiB")...)).To(Succeed(), "failed to set %s legacy disks", kind)
			expected := Succeed()

			if legacyCount > 0 {
				expected = MatchError(ContainSubstring("additionalDisksGiB is not supported"))
			} else if denied {
				expected = MatchError(ContainSubstring("data disk count must not exceed 29"))
			}

			Expect(k8sClient.Update(ctx, obj, client.DryRunAll)).To(expected, "%s update must enforce merged count %d", kind, namedCount+legacyCount)
			obj.SetName("")
			obj.SetResourceVersion("")
			Expect(k8sClient.Create(ctx, obj, client.DryRunAll)).To(expected, "%s create must enforce merged count %d", kind, namedCount+legacyCount)
		},
			Entry("named at combined limit", 29, 0, false),
			Entry("named above combined limit", 30, 0, true),
			Entry("legacy at named disk limit is unsupported", 0, 29, true),
			Entry("legacy above combined limit", 0, 30, true),
			Entry("mixed at named disk limit is unsupported", 28, 1, true),
			Entry("mixed above combined limit", 29, 1, true),
		)

		DescribeTable("should validate create and update", func(field string, value interface{}, denied bool, messages ...string) {
			obj := newObject(kind)
			Expect(k8sClient.Create(ctx, obj)).To(Succeed(), "the %s fixture must be created", kind)
			stored := obj.DeepCopy()

			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, stored)).To(Succeed(), "the %s fixture must be deleted", kind) })

			path := []string{"spec"}
			if kind == "VSphereMachineTemplate" {
				path = append(path, "template", "spec")
			}

			if field != "" {
				if value == nil {
					unstructured.RemoveNestedField(obj.Object, append(path, field)...)
				} else {
					Expect(unstructured.SetNestedField(obj.Object, value, append(path, field)...)).To(Succeed(), "the %s fixture must be built", field)
				}
			}

			message := field + " is not supported"
			if len(messages) > 0 {
				message = messages[0]
			}

			err := k8sClient.Update(ctx, obj, client.DryRunAll)
			if denied {
				Expect(err).To(MatchError(ContainSubstring(message)), "an update must be denied with %q", message)
			} else {
				Expect(err).NotTo(HaveOccurred(), "a supported update must be admitted")
			}

			obj.SetResourceVersion("")
			obj.SetName("")

			err = k8sClient.Create(ctx, obj, client.DryRunAll)
			if denied {
				Expect(err).To(MatchError(ContainSubstring(message)), "a create must be denied with %q", message)
			} else {
				Expect(err).NotTo(HaveOccurred(), "a supported create must be admitted")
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
			Entry("DHCP4 with static IPv6", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"dhcp4": true, "ipAddrs": []interface{}{"2001:db8::10/64"}}}}, true),
			Entry("DHCP4 with IPAM", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"dhcp4": true, "addressesFromPools": []interface{}{map[string]interface{}{"apiGroup": "ipam.cluster.x-k8s.io", "kind": "InClusterIPPool", "name": "pool"}}}}}, true),
			Entry("network devices above limit", "network", networkDevices(11), true),
			Entry("network devices at limit", "network", networkDevices(10), false),
			Entry("DHCP4 disabled without addresses", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"dhcp4": false}}}, true),
			Entry("DHCP4 omitted without addresses", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{}}}, true),
			Entry("omitted network", "network", nil, true),
			Entry("omitted network devices", "network", map[string]interface{}{}, true),
			Entry("empty network devices", "network", networkDevices(0), true),
			Entry("explicit DHCP6 false", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"dhcp4": true, "dhcp6": false}}}, false),
			Entry("explicit DHCP6 true", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"dhcp4": true, "dhcp6": true}}}, true, "dhcp6 is not supported"),
			Entry("explicit skip IP allocation false", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"dhcp4": true, "skipIPAllocation": false}}}, false),
			Entry("explicit skip IP allocation true", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"dhcp4": true, "skipIPAllocation": true}}}, true, "skipIPAllocation is not supported"),
			Entry("DHCP4 only", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"dhcp4": true}}}, false),
			Entry("static IPv6 only", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"ipAddrs": []interface{}{"2001:db8::10/64"}}}}, false),
			Entry("preferred API server CIDR", "network", map[string]interface{}{"preferredAPIServerCidr": "10.0.0.0/24", "devices": []interface{}{map[string]interface{}{"dhcp4": true}}}, true, "preferredAPIServerCidr must be empty"),
			Entry("empty preferred API server CIDR", "network", map[string]interface{}{"preferredAPIServerCidr": "", "devices": []interface{}{map[string]interface{}{"dhcp4": true}}}, false),
			Entry("IPv6 gateway", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"gateway6": "2001:db8::1", "ipAddrs": []interface{}{"2001:db8::10/64"}}}}, false),
			Entry("both gateway families", "network", map[string]interface{}{"devices": []interface{}{map[string]interface{}{"gateway4": "192.0.2.1", "gateway6": "2001:db8::1", "ipAddrs": []interface{}{"2001:db8::10/64"}}}}, true, "simultaneous IPv4 and IPv6 gateways"),
			Entry("tag is not a URN", "tagIDs", []interface{}{"worker"}, true),
			Entry("tag UUID is invalid", "tagIDs", []interface{}{"urn:vmomi:InventoryServiceTag:invalid:GLOBAL"}, true),
			Entry("tag name is empty", "tagIDs", []interface{}{"urn:vmomi:InventoryServiceTag:00000000-0000-0000-0000-000000000001:"}, true),
			Entry("tag name is custom", "tagIDs", []interface{}{"urn:vmomi:InventoryServiceTag:ABCDEF00-0000-0000-0000-000000000001:custom"}, false),
			Entry("omitted tags", "tagIDs", nil, false),
			Entry("empty tags", "tagIDs", []interface{}{}, false),
			Entry("tags above limit", "tagIDs", tagIDs(11), true),
			Entry("tags at limit", "tagIDs", tagIDs(10), false),
			Entry("legacy disk above size limit", "additionalDisksGiB", []interface{}{int64(16385)}, true),
			Entry("legacy disk at size limit", "additionalDisksGiB", []interface{}{int64(16384)}, true),
			Entry("legacy disk with zero size", "additionalDisksGiB", []interface{}{int64(0)}, true),
			Entry("legacy disk with negative size", "additionalDisksGiB", []interface{}{int64(-1)}, true),
			Entry("omitted legacy disks", "additionalDisksGiB", nil, false),
			Entry("empty legacy disks", "additionalDisksGiB", []interface{}{}, false),
			Entry("relative folder", "folder", "workers", true),
			Entry("absolute folder without matching datacenter", "folder", "/DC/vm/workers", true),
			Entry("empty folder", "folder", "", false),
			Entry("disk with zero size", "dataDisks", []interface{}{map[string]interface{}{"name": "disk-1", "sizeGiB": int64(0)}}, true),
			Entry("disk with negative size", "dataDisks", []interface{}{map[string]interface{}{"name": "disk-1", "sizeGiB": int64(-1)}}, true),
			Entry("disk above limit", "dataDisks", []interface{}{map[string]interface{}{"name": "disk-1", "sizeGiB": int64(16385)}}, true),
			Entry("disk at limit", "dataDisks", []interface{}{map[string]interface{}{"name": "disk-1", "sizeGiB": int64(16384)}}, false),
			Entry("overlong disk name", "dataDisks", []interface{}{map[string]interface{}{"name": strings.Repeat("d", 81), "sizeGiB": int64(10)}}, true),
			Entry("maximum disk name length", "dataDisks", []interface{}{map[string]interface{}{"name": strings.Repeat("d", 80), "sizeGiB": int64(10)}}, false),
			Entry("dotted disk name", "dataDisks", []interface{}{map[string]interface{}{"name": "disk.1", "sizeGiB": int64(10)}}, true),
			Entry("leading disk hyphen", "dataDisks", []interface{}{map[string]interface{}{"name": "-disk", "sizeGiB": int64(10)}}, true),
			Entry("trailing disk underscore", "dataDisks", []interface{}{map[string]interface{}{"name": "disk_", "sizeGiB": int64(10)}}, true),
			Entry("hyphenated disk name", "dataDisks", []interface{}{map[string]interface{}{"name": "disk-1", "sizeGiB": int64(10)}}, false),
			Entry("underscored disk name", "dataDisks", []interface{}{map[string]interface{}{"name": "Disk_1", "sizeGiB": int64(10)}}, false),
			Entry("single-character disk name", "dataDisks", []interface{}{map[string]interface{}{"name": "1", "sizeGiB": int64(10)}}, false),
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
			Expect(err).NotTo(HaveOccurred(), "the upstream CAPV CRDs must install")
		})

		DescribeTable("should allow legacy finalizer removal across version defaults", func(kind string) {
			legacyNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "vsphere-legacy-"}}
			Expect(k8sClient.Create(ctx, legacyNamespace)).To(Succeed(), "the legacy namespace must be created")
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, legacyNamespace)).To(Succeed(), "the legacy namespace must be deleted")
			})

			obj := newObject(kind)
			obj.SetNamespace(legacyNamespace.Name)
			obj.SetAPIVersion("infrastructure.cluster.x-k8s.io/v1beta2")

			specPath := []string{"spec"}
			if kind == "VSphereMachineTemplate" {
				specPath = append(specPath, "template", "spec")
			}

			Expect(unstructured.SetNestedField(obj.Object, "gold", append(specPath, "storagePolicyName")...)).To(Succeed(), "failed to seed unsupported storage policy")
			obj.SetFinalizers([]string{"test.openshift.io/legacy-cleanup"})
			Expect(k8sClient.Create(ctx, obj)).To(Succeed(), "failed to seed unsupported Machine before enabling policy for its namespace")
			DeferCleanup(func() {
				Eventually(func() error {
					if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
						return err
					}

					obj.SetFinalizers(nil)

					return k8sClient.Update(ctx, obj)
				}, setupTimeout).Should(Succeed(), "the legacy %s finalizer must be removable", kind)
				Expect(k8sClient.Delete(ctx, obj)).To(Succeed(), "the legacy %s must be deleted", kind)
			})

			binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "openshift-cluster-api-unsupported-vsphere-spec-fields"}, binding)).To(Succeed(), "the shipped policy binding must exist")
			originalSelector := binding.Spec.MatchResources.NamespaceSelector.DeepCopy()
			binding.Spec.MatchResources.NamespaceSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "kubernetes.io/metadata.name", Operator: metav1.LabelSelectorOpIn, Values: []string{namespace.Name, legacyNamespace.Name}}}}
			Expect(k8sClient.Update(ctx, binding)).To(Succeed(), "the binding must be widened to the legacy namespace")
			DeferCleanup(func() {
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(binding), binding)).To(Succeed(), "the binding must be readable for restore")
				binding.Spec.MatchResources.NamespaceSelector = originalSelector
				Expect(k8sClient.Update(ctx, binding)).To(Succeed(), "the binding must be restored")
			})

			sentinel := obj.DeepCopy()
			sentinel.SetName("")
			sentinel.SetResourceVersion("")
			Eventually(func() error { return k8sClient.Create(ctx, sentinel, client.DryRunAll) }, setupTimeout).Should(MatchError(ContainSubstring("storagePolicyName is not supported")), "the policy must deny new unsupported specs")

			obj.SetAPIVersion("infrastructure.cluster.x-k8s.io/v1beta1")
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed(), "failed to read legacy Machine as v1beta1")
			changed := obj.DeepCopy()
			Expect(unstructured.SetNestedField(changed.Object, int64(4), append(specPath, "numCPUs")...)).To(Succeed(), "failed to change CPU count")
			Expect(k8sClient.Update(ctx, changed, client.DryRunAll)).To(MatchError(ContainSubstring("storagePolicyName is not supported")), "actual spec changes must remain denied despite version defaults")

			obj.SetFinalizers(nil)
			Expect(k8sClient.Update(ctx, obj)).To(Succeed(), "%s finalizer removal must tolerate API-version defaults", kind)
		},
			Entry("Machine", "VSphereMachine"),
			Entry("MachineTemplate", "VSphereMachineTemplate"),
		)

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
						Expect(unstructured.SetNestedField(obj.Object, value, append(path, field)...)).To(Succeed(), "the %s fixture must be built", field)
					}
				}

				err := k8sClient.Create(ctx, obj, client.DryRunAll)
				if version == "v1beta2" && field == "cloneMode" && value == "" {
					// v1beta2 rejects empty enum values before admission; omission still exercises CEL.
					Expect(apierrors.IsInvalid(err)).To(BeTrue(), "the API server must reject the value as invalid")
					Expect(err).To(MatchError(ContainSubstring("cloneMode: Unsupported value")), "v1beta2 must reject an empty clone mode before admission")

					return
				}

				if denied {
					Expect(err).To(MatchError(ContainSubstring("denied request: "+strings.Join(path, ".")+"."+field+" is not supported")), "the generated %s policy must deny the field", version)
				} else {
					Expect(err).NotTo(HaveOccurred(), "the generated %s policy must admit the field", version)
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
				Expect(k8sClient.Create(ctx, obj)).To(Succeed(), "the unchanged %s fixture must be created", kind)
				DeferCleanup(func() {
					Expect(k8sClient.Delete(ctx, obj)).To(Succeed(), "the unchanged %s fixture must be deleted", kind)
				})
				Expect(k8sClient.Update(ctx, obj, client.DryRunAll)).To(Succeed(), "an unchanged update must be admitted")
			})
		},
			Entry("v1beta1 Machine", "v1beta1", "VSphereMachine"),
			Entry("v1beta1 Template", "v1beta1", "VSphereMachineTemplate"),
			Entry("v1beta2 Machine", "v1beta2", "VSphereMachine"),
			Entry("v1beta2 Template", "v1beta2", "VSphereMachineTemplate"),
		)
	})
})
