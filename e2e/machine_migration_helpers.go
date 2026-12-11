// Copyright 2026 Red Hat, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// 	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package e2e

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"

	configv1 "github.com/openshift/api/config/v1"
	mapiv1beta1 "github.com/openshift/api/machine/v1beta1"
	mapiframework "github.com/openshift/cluster-api-actuator-pkg/pkg/framework"
	capiframework "github.com/openshift/cluster-capi-operator/e2e/framework"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	awsv1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	vspherev1 "sigs.k8s.io/cluster-api-provider-vsphere/api/govmomi/v1beta1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest/komega"
)

// getWorkerCAPIMachines returns all worker CAPI machines in the cluster.
func getWorkerCAPIMachines() []*clusterv1.Machine {
	workerLabelSelector := metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{
				Key:      clusterv1.NodeRoleLabelPrefix + "/worker",
				Operator: metav1.LabelSelectorOpExists,
			},
		},
	}

	return capiframework.GetMachines(&workerLabelSelector)
}

// skipIfNoWorkerCAPIMachines skips the test if no worker CAPI machines exist in the cluster.
func skipIfNoWorkerCAPIMachines() {
	GinkgoHelper()

	capiMachineList := getWorkerCAPIMachines()
	if len(capiMachineList) == 0 {
		Skip("No worker CAPI machines found in cluster. This test requires at least one existing worker CAPI machine as a reference.")
	}
}

func createCAPIMachine(ctx context.Context, cl client.Client, machineName string) *clusterv1.Machine {
	GinkgoHelper()

	Expect(machineName).NotTo(BeEmpty(), "Machine name cannot be empty")

	capiMachineList := getWorkerCAPIMachines()
	Expect(capiMachineList).NotTo(BeEmpty(),
		"Should have found at least one worker CAPI machine to use as reference for creating new machine")
	// Select the first machine from the list as our reference.
	referenceCapiMachine := capiMachineList[0]
	By(fmt.Sprintf("Using CAPI machine %s as a reference", referenceCapiMachine.Name))

	// Define the new machine based on the reference.
	newCapiMachine := &clusterv1.Machine{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Machine",
			APIVersion: clusterv1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      machineName,
			Namespace: referenceCapiMachine.Namespace,
		},
		Spec: *referenceCapiMachine.Spec.DeepCopy(),
	}

	// Clear status and other instance-specific fields that should not be copied.
	newCapiMachine.Spec.ProviderID = ""
	newCapiMachine.Spec.InfrastructureRef.Name = machineName
	newCapiMachine.Spec.Bootstrap.DataSecretName = ptr.To("worker-user-data")
	newCapiMachine.ObjectMeta.Labels = nil
	newCapiMachine.Status = clusterv1.MachineStatus{}

	By(fmt.Sprintf("Creating a new CAPI machine in namespace: %s", newCapiMachine.Namespace))
	Eventually(func() error {
		return cl.Create(ctx, newCapiMachine)
	}, capiframework.WaitMedium, capiframework.RetryMedium).Should(Succeed(), "Should have successfully created CAPI machine %s/%s", newCapiMachine.Namespace, newCapiMachine.Name)

	infraMachine := createInfraMachineFromReference(ctx, cl, referenceCapiMachine.Spec.InfrastructureRef.Name, machineName)

	trackResource(newCapiMachine)
	trackResource(infraMachine)
	// The sync controller will create a mirrored MAPI Machine with the same name.
	trackResource(&mapiv1beta1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      machineName,
			Namespace: capiframework.MAPINamespace,
		},
	})

	verifyMachineRunning(cl, newCapiMachine)

	return newCapiMachine
}

func createMAPIMachineWithAuthority(ctx context.Context, cl client.Client, machineName string, authority mapiv1beta1.MachineAuthority) *mapiv1beta1.Machine {
	GinkgoHelper()

	Expect(machineName).NotTo(BeEmpty(), "Machine name cannot be empty")

	// Use a sample worker MachineSet's Machine template as a reference for the new Machine's
	// spec. This prefers a real MAPI worker MachineSet, but falls back to one synthesized from a
	// real CAPI worker MachineSet on clusters where CAPI provisions workers and no MAPI worker
	// MachineSet exists.
	referenceMachineSet, err := mapiframework.GetSampleMAPIWorkerMachineSet(ctx, cl)
	Expect(err).ToNot(HaveOccurred(), "getting a sample worker MachineSet should not error")
	Expect(referenceMachineSet).ToNot(BeNil(), "expected to find a MAPI or CAPI worker MachineSet")
	By(fmt.Sprintf("Using worker MachineSet %s as a reference", referenceMachineSet.Name))

	// Define the new machine based on the reference MachineSet's Machine template.
	newMachine := &mapiv1beta1.Machine{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Machine",
			APIVersion: mapiv1beta1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      machineName,
			Namespace: capiframework.MAPINamespace,
		},
		Spec: *referenceMachineSet.Spec.Template.Spec.DeepCopy(),
	}

	// Clear status and other instance-specific fields that should not be copied.
	newMachine.Spec.ProviderID = nil
	newMachine.ObjectMeta.Labels = nil
	// Clear spec.metadata.labels to avoid MachineSet adoption via spec labels
	if newMachine.Spec.ObjectMeta.Labels != nil {
		// Remove machineset-related labels from spec.metadata
		delete(newMachine.Spec.ObjectMeta.Labels, "machine.openshift.io/cluster-api-machineset")
		delete(newMachine.Spec.ObjectMeta.Labels, "cluster.x-k8s.io/set-name")
	}
	newMachine.Status = mapiv1beta1.MachineStatus{}
	newMachine.Spec.AuthoritativeAPI = authority
	By(fmt.Sprintf("Creating a new MAPI machine with AuthoritativeAPI: %s in namespace: %s", authority, newMachine.Namespace))
	Eventually(func() error {
		return cl.Create(ctx, newMachine)
	}, capiframework.WaitMedium, capiframework.RetryMedium).Should(Succeed(), "Should have successfully created MAPI machine %s with AuthoritativeAPI: %s", newMachine.Name, authority)

	trackResource(newMachine)
	// The sync controller will create a mirrored CAPI Machine with the same name.
	trackResource(&clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      machineName,
			Namespace: capiframework.CAPINamespace,
		},
	})

	return newMachine
}

// verifyMachineRunning verifies that a machine reaches Running state using the machine object directly.
func verifyMachineRunning(cl client.Client, machine client.Object) {
	GinkgoHelper()

	Expect(machine).NotTo(BeNil(), "Machine parameter cannot be nil")
	Expect(machine.GetName()).NotTo(BeEmpty(), "Machine name cannot be empty")

	switch machine.(type) {
	case *clusterv1.Machine:
		By(fmt.Sprintf("Verifying CAPI Machine %s reaches Running phase", machine.GetName()))
	case *mapiv1beta1.Machine:
		By(fmt.Sprintf("Verifying MAPI Machine %s reaches Running phase", machine.GetName()))
	default:
		Fail(fmt.Sprintf("unknown machine type: %T", machine))
	}

	Eventually(func() error {
		switch m := machine.(type) {
		case *clusterv1.Machine:
			capiMachine, err := capiframework.GetMachine(m.GetName(), m.GetNamespace())
			if err != nil {
				return fmt.Errorf("get CAPI Machine %s: %w", m.GetName(), err)
			}
			if capiMachine.Status.Phase != string(clusterv1.MachinePhaseRunning) {
				return fmt.Errorf("CAPI Machine %s: phase %q, want Running (conditions: %v)",
					m.GetName(), capiMachine.Status.Phase, summarizeV1Beta2Conditions(capiMachine.Status.Conditions))
			}
		case *mapiv1beta1.Machine:
			mapiMachine, err := mapiframework.GetMachine(cl, m.GetName())
			if err != nil {
				return fmt.Errorf("get MAPI Machine %s: %w", m.GetName(), err)
			}
			phase := ptr.Deref(mapiMachine.Status.Phase, "")
			if phase != "Running" {
				return fmt.Errorf("MAPI Machine %s: phase %q, want Running (conditions: %v)",
					m.GetName(), phase, summarizeMAPIConditions(mapiMachine.Status.Conditions))
			}
		}

		return nil
	}, capiframework.WaitLong, capiframework.RetryLong).Should(Succeed(),
		"Machine %s should reach Running state", machine.GetName())
}

func verifyMachineAuthoritative(mapiMachine *mapiv1beta1.Machine, authority mapiv1beta1.MachineAuthority) {
	GinkgoHelper()

	By(fmt.Sprintf("Verify the Machine authority is %s", authority))

	Eventually(komega.Object(mapiMachine), capiframework.WaitMedium, capiframework.RetryMedium).Should(
		HaveField("Status.AuthoritativeAPI", Equal(authority)),
		"Machine %s: wanted AuthoritativeAPI %s", mapiMachine.Name, authority,
	)
}

func verifyMAPIMachineSynchronizedCondition(mapiMachine *mapiv1beta1.Machine, authority mapiv1beta1.MachineAuthority) {
	GinkgoHelper()

	By("Verify the MAPI Machine synchronized condition is True")

	var expectedMessage string
	switch authority {
	case mapiv1beta1.MachineAuthorityMachineAPI:
		expectedMessage = "Successfully synchronized MAPI Machine to CAPI"
	case mapiv1beta1.MachineAuthorityClusterAPI:
		expectedMessage = "Successfully synchronized CAPI Machine to MAPI"
	default:
		Fail(fmt.Sprintf("unknown authoritativeAPI type: %v", authority))
	}

	Eventually(func(g Gomega) {
		g.Expect(komega.Get(mapiMachine)()).To(Succeed())
		g.Expect(mapiMachine.Status.Conditions).To(
			ContainElement(SatisfyAll(
				HaveField("Type", Equal(SynchronizedCondition)),
				HaveField("Status", Equal(corev1.ConditionTrue)),
				HaveField("Reason", Equal("ResourceSynchronized")),
				HaveField("Message", Equal(expectedMessage)),
			)),
			"Machine %s: wanted Synchronized condition for authority %s, got conditions: %s",
			mapiMachine.Name, authority, summarizeMAPIConditions(mapiMachine.Status.Conditions),
		)
	}, capiframework.WaitMedium, capiframework.RetryMedium).Should(Succeed())
}

// verifyResourceRemoved verifies that a resource has been removed.
// This is a generic function that works with any client.Object type.
func verifyResourceRemoved(resource client.Object) {
	GinkgoHelper()

	Expect(resource).NotTo(BeNil(), "Resource parameter cannot be nil")
	Expect(resource.GetName()).NotTo(BeEmpty(), "Resource name cannot be empty")

	By(fmt.Sprintf("Verifying the %T %s is removed", resource, resource.GetName()))
	Eventually(komega.Get(resource), capiframework.WaitShort, capiframework.RetryShort).Should(WithTransform(apierrors.IsNotFound, BeTrue()), "Should have successfully removed %T %s", resource, resource.GetName())
}

// verifyMachinePausedCondition verifies the Paused condition for either MAPI or CAPI machines.
// This unified function determines the machine type and expected pause state based on the authority.
func verifyMachinePausedCondition(machine client.Object, authority mapiv1beta1.MachineAuthority) {
	GinkgoHelper()

	Expect(machine).NotTo(BeNil(), "Machine parameter cannot be nil")
	Expect(machine.GetName()).NotTo(BeEmpty(), "Machine name cannot be empty")

	var conditionMatcher types.GomegaMatcher

	switch m := machine.(type) {
	case *mapiv1beta1.Machine:
		// This is a MAPI Machine
		switch authority {
		case mapiv1beta1.MachineAuthorityMachineAPI:
			By("Verify the MAPI Machine is Unpaused")

			conditionMatcher = SatisfyAll(
				HaveField("Type", Equal(MAPIPausedCondition)),
				HaveField("Status", Equal(corev1.ConditionFalse)),
				HaveField("Reason", Equal("AuthoritativeAPIMachineAPI")),
				HaveField("Message", ContainSubstring("MachineAPI")),
			)
		case mapiv1beta1.MachineAuthorityClusterAPI:
			By("Verify the MAPI Machine is Paused")

			conditionMatcher = SatisfyAll(
				HaveField("Type", Equal(MAPIPausedCondition)),
				HaveField("Status", Equal(corev1.ConditionTrue)),
				HaveField("Reason", Equal("AuthoritativeAPINotMachineAPI")),
				HaveField("Message", ContainSubstring("ClusterAPI")),
			)
		default:
			Fail(fmt.Sprintf("unknown authoritativeAPI type: %v", authority))
		}

		Eventually(func(g Gomega) {
			g.Expect(komega.Get(m)()).To(Succeed())
			g.Expect(m.Status.Conditions).To(ContainElement(conditionMatcher),
				"MAPI Machine %s: wanted Paused condition for authority %s, got conditions: %s",
				m.Name, authority, summarizeMAPIConditions(m.Status.Conditions))
		}, capiframework.WaitMedium, capiframework.RetryMedium).Should(Succeed())

	case *clusterv1.Machine:
		// This is a CAPI Machine
		switch authority {
		case mapiv1beta1.MachineAuthorityClusterAPI:
			By("Verify the CAPI Machine is Unpaused")

			conditionMatcher = SatisfyAll(
				HaveField("Type", Equal(CAPIPausedCondition)),
				HaveField("Status", Equal(metav1.ConditionFalse)),
				HaveField("Reason", Equal("NotPaused")),
			)
		case mapiv1beta1.MachineAuthorityMachineAPI:
			By("Verify the CAPI Machine is Paused")

			conditionMatcher = SatisfyAll(
				HaveField("Type", Equal(CAPIPausedCondition)),
				HaveField("Status", Equal(metav1.ConditionTrue)),
				HaveField("Reason", Equal("Paused")),
			)
		default:
			Fail(fmt.Sprintf("unknown authoritativeAPI type: %v", authority))
		}

		Eventually(func(g Gomega) {
			g.Expect(komega.Get(m)()).To(Succeed())
			g.Expect(m.Status.Conditions).To(ContainElement(conditionMatcher),
				"CAPI Machine %s: wanted Paused condition for authority %s, got conditions: %s",
				m.Name, authority, summarizeV1Beta2Conditions(m.Status.Conditions))
		}, capiframework.WaitMedium, capiframework.RetryMedium).Should(Succeed())

	default:
		Fail(fmt.Sprintf("unknown machine type: %T", machine))
	}
}

func cleanupMachineResources(ctx context.Context, cl client.Client, capiMachines []*clusterv1.Machine, mapiMachines []*mapiv1beta1.Machine) {
	GinkgoHelper()

	cleanupCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	for _, m := range capiMachines {
		if m == nil {
			continue
		}

		By(fmt.Sprintf("Deleting CAPI Machine %s", m.Name))
		capiframework.DeleteMachines(cleanupCtx, cl, capiframework.CAPINamespace, m)
	}

	for _, m := range mapiMachines {
		if m == nil {
			continue
		}

		By(fmt.Sprintf("Deleting MAPI Machine %s", m.Name))

		var notFound bool

		Eventually(func() error {
			err := cl.Delete(cleanupCtx, m)
			if apierrors.IsNotFound(err) {
				notFound = true
				return nil
			}

			return err
		}, time.Minute, capiframework.RetryShort).Should(Succeed(),
			"cleanup: delete MAPI Machine %s", m.Name)

		if !notFound {
			mapiframework.WaitForMachinesDeleted(cl, m)
		}
	}
}

func updateMachineAuthoritativeAPI(mapiMachine *mapiv1beta1.Machine, newAuthority mapiv1beta1.MachineAuthority) {
	GinkgoHelper()

	Eventually(komega.Update(mapiMachine, func() {
		mapiMachine.Spec.AuthoritativeAPI = newAuthority
	}), capiframework.WaitShort, capiframework.RetryShort).Should(Succeed(), "Failed to update MAPI Machine AuthoritativeAPI to %s", newAuthority)
}

func summarizeV1Beta2Conditions(conditions []metav1.Condition) string {
	if len(conditions) == 0 {
		return "none"
	}

	var parts []string
	for _, c := range conditions {
		parts = append(parts, fmt.Sprintf("%s=%s", c.Type, c.Status))
	}

	return fmt.Sprintf("[%s]", strings.Join(parts, ", "))
}

func summarizeMAPIConditions(conditions []mapiv1beta1.Condition) string {
	if len(conditions) == 0 {
		return "none"
	}

	var parts []string
	for _, c := range conditions {
		parts = append(parts, fmt.Sprintf("%s=%s", c.Type, c.Status))
	}

	return fmt.Sprintf("[%s]", strings.Join(parts, ", "))
}

// createInfraMachineFromReference creates a platform-specific infrastructure
// machine by cloning the spec from an existing reference machine.
func createInfraMachineFromReference(ctx context.Context, cl client.Client, referenceName, newName string) client.Object {
	GinkgoHelper()

	switch platform {
	case configv1.AWSPlatformType:
		return createAWSInfraMachine(ctx, cl, referenceName, newName)
	case configv1.VSpherePlatformType:
		return createVSphereInfraMachine(ctx, cl, referenceName, newName)
	default:
		Fail(fmt.Sprintf("unsupported platform for infra machine creation: %s", platform))
		return nil
	}
}

func createAWSInfraMachine(ctx context.Context, cl client.Client, referenceName, machineName string) *awsv1.AWSMachine {
	GinkgoHelper()

	referenceAWSMachine := capiframework.GetAWSMachineWithRetry(referenceName, capiframework.CAPINamespace)

	newAWSMachine := &awsv1.AWSMachine{
		TypeMeta: metav1.TypeMeta{
			Kind:       "AWSMachine",
			APIVersion: awsv1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      machineName,
			Namespace: referenceAWSMachine.Namespace,
		},
		Spec: *referenceAWSMachine.Spec.DeepCopy(),
	}

	newAWSMachine.Spec.ProviderID = nil
	newAWSMachine.Spec.InstanceID = nil
	newAWSMachine.ObjectMeta.Labels = nil
	newAWSMachine.Status = awsv1.AWSMachineStatus{}

	By(fmt.Sprintf("Creating a new CAPI AWSMachine in namespace: %s", newAWSMachine.Namespace))
	Eventually(func() error {
		return cl.Create(ctx, newAWSMachine)
	}, capiframework.WaitMedium, capiframework.RetryMedium).Should(Succeed(), "Should have successfully created AWSMachine %s/%s", newAWSMachine.Namespace, newAWSMachine.Name)

	return newAWSMachine
}

func createVSphereInfraMachine(ctx context.Context, cl client.Client, referenceName, machineName string) *vspherev1.VSphereMachine {
	GinkgoHelper()

	referenceVSphereMachine := capiframework.GetVSphereMachineWithRetry(referenceName, capiframework.CAPINamespace)

	newVSphereMachine := &vspherev1.VSphereMachine{
		TypeMeta: metav1.TypeMeta{
			Kind:       "VSphereMachine",
			APIVersion: vspherev1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      machineName,
			Namespace: referenceVSphereMachine.Namespace,
		},
		Spec: *referenceVSphereMachine.Spec.DeepCopy(),
	}

	newVSphereMachine.Spec.ProviderID = nil
	newVSphereMachine.ObjectMeta.Labels = nil
	newVSphereMachine.Status = vspherev1.VSphereMachineStatus{}

	// The reference Machine already uses these network identities, so let CAPV assign fresh ones.
	for i := range newVSphereMachine.Spec.Network.Devices {
		device := &newVSphereMachine.Spec.Network.Devices[i]
		device.MACAddr = ""

		if len(device.IPAddrs) == 0 {
			continue
		}

		device.IPAddrs = nil
		if len(device.AddressesFromPools) == 0 {
			device.DHCP4 = true
		}
	}

	By(fmt.Sprintf("Creating a new CAPI VSphereMachine in namespace: %s", newVSphereMachine.Namespace))
	Eventually(func() error {
		return cl.Create(ctx, newVSphereMachine)
	}, capiframework.WaitMedium, capiframework.RetryMedium).Should(Succeed(), "Should have successfully created VSphereMachine %s/%s", newVSphereMachine.Namespace, newVSphereMachine.Name)

	return newVSphereMachine
}

// providerVMGVR returns the GroupVersionResource for the provider-level VM
// on the current platform. Used for unstructured list/get operations so we
// query the correct (non-deprecated) API version.
func providerVMGVR() (schema.GroupVersionResource, bool) {
	switch platform {
	case configv1.VSpherePlatformType:
		return schema.GroupVersionResource{
			Group:    "infrastructure.cluster.x-k8s.io",
			Version:  "v1beta2",
			Resource: "vspherevms",
		}, true
	default:
		return schema.GroupVersionResource{}, false
	}
}

// listProviderVMs lists provider-level VMs in the given namespace using
// unstructured objects to avoid depending on a specific API version.
func listProviderVMs(namespace string) ([]unstructured.Unstructured, error) {
	gvr, ok := providerVMGVR()
	if !ok {
		return nil, nil
	}

	vmList := &unstructured.UnstructuredList{}
	vmList.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   gvr.Group,
		Version: gvr.Version,
		Kind:    "VSphereVMList",
	})

	if err := cl.List(ctx, vmList, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list provider VMs: %w", err)
	}

	return vmList.Items, nil
}

// findProviderVM returns the provider-level VM object backing the given infra
// machine, if one exists. The VM is found via owner reference (UID match).
// Returns nil when no provider VM exists (valid for paused/non-authoritative
// machines) or on platforms without a sub-VM resource.
func findProviderVM(infraMachine client.Object) client.Object {
	GinkgoHelper()

	if _, ok := providerVMGVR(); !ok {
		return nil
	}

	vms, err := listProviderVMs(infraMachine.GetNamespace())
	Expect(err).NotTo(HaveOccurred(), "list provider VMs")

	var matches []unstructured.Unstructured
	for _, vm := range vms {
		for _, owner := range vm.GetOwnerReferences() {
			if owner.Kind == "VSphereMachine" && owner.UID == infraMachine.GetUID() {
				matches = append(matches, vm)

				break
			}
		}
	}

	switch len(matches) {
	case 0:
		return nil
	case 1:
		By(fmt.Sprintf("Found provider VM %s owned by infra machine UID %s", matches[0].GetName(), infraMachine.GetUID()))
		return &matches[0]
	default:
		names := make([]string, len(matches))
		for i := range matches {
			names[i] = matches[i].GetName()
		}

		Fail(fmt.Sprintf("found %d provider VMs owned by infra machine UID %s: %v", len(matches), infraMachine.GetUID(), names))
		return nil
	}
}

// verifyProviderVMRemoved checks that any provider-level VM backing the given
// infra machine has been cleaned up. The infra machine must have been fetched
// before deletion so its UID is available. No-op on platforms without a
// sub-VM resource.
func verifyProviderVMRemoved(infraMachine client.Object) {
	GinkgoHelper()

	if _, ok := providerVMGVR(); !ok {
		return
	}

	By(fmt.Sprintf("Verifying provider VM owned by %s (UID %s) is removed",
		infraMachine.GetName(), infraMachine.GetUID()))

	Eventually(func() bool {
		vms, err := listProviderVMs(infraMachine.GetNamespace())
		if err != nil {
			return false
		}

		for _, vm := range vms {
			for _, owner := range vm.GetOwnerReferences() {
				if owner.Kind == "VSphereMachine" && owner.UID == infraMachine.GetUID() {
					return false
				}
			}
		}

		return true
	}, capiframework.WaitMedium, capiframework.RetryMedium).Should(BeTrue(),
		"Provider VM owned by %s should be removed", infraMachine.GetName())
}

// verifyProviderVMStable checks that the provider-level VM has not been
// recreated and has no deletion timestamp (stuck finalizer). providerVM is
// the object returned by findProviderVM; if nil, no matching VM may appear.
// Designed for use inside Consistently blocks.
func verifyProviderVMStable(g Gomega, infraMachine, providerVM client.Object) {
	if providerVM == nil {
		vms, err := listProviderVMs(infraMachine.GetNamespace())
		g.Expect(err).NotTo(HaveOccurred(), "the call must succeed")

		for _, vm := range vms {
			g.Expect(vm.GetOwnerReferences()).NotTo(ContainElement(HaveField("UID", Equal(infraMachine.GetUID()))), "Provider VM %s appeared after an absent baseline", vm.GetName())
		}
		return
	}

	freshVM := &unstructured.Unstructured{}
	freshVM.SetGroupVersionKind(providerVM.GetObjectKind().GroupVersionKind())
	freshVM.SetName(providerVM.GetName())
	freshVM.SetNamespace(providerVM.GetNamespace())

	g.Expect(komega.Get(freshVM)()).To(Succeed(), "Provider VM %s should still exist", providerVM.GetName())
	g.Expect(freshVM.GetUID()).To(Equal(providerVM.GetUID()),
		"Provider VM UID changed — was deleted and recreated")
	g.Expect(freshVM.GetDeletionTimestamp().IsZero()).To(BeTrue(),
		"Provider VM %s has a deletion timestamp — stuck finalizer", providerVM.GetName())
}

func verifyMachineSynchronizedGeneration(mapiMachine *mapiv1beta1.Machine, authority mapiv1beta1.MachineAuthority) {
	GinkgoHelper()

	switch authority {
	case mapiv1beta1.MachineAuthorityMachineAPI:
		Eventually(func(g Gomega) {
			g.Expect(komega.Get(mapiMachine)()).To(Succeed())
			g.Expect(mapiMachine.Status.SynchronizedGeneration).NotTo(BeZero())
			g.Expect(mapiMachine.Status.SynchronizedGeneration).To(Equal(mapiMachine.Generation),
				"MAPI SynchronizedGeneration (%d) should equal MAPI Generation (%d)",
				mapiMachine.Status.SynchronizedGeneration, mapiMachine.Generation)
		}, capiframework.WaitMedium, capiframework.RetryMedium).Should(Succeed())
	case mapiv1beta1.MachineAuthorityClusterAPI:
		capiMachine := &clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{Name: mapiMachine.Name, Namespace: capiframework.CAPINamespace},
		}

		Eventually(func(g Gomega) {
			g.Expect(komega.Get(mapiMachine)()).To(Succeed())
			g.Expect(komega.Get(capiMachine)()).To(Succeed())
			g.Expect(mapiMachine.Status.SynchronizedGeneration).NotTo(BeZero())
			g.Expect(mapiMachine.Status.SynchronizedGeneration).To(Equal(capiMachine.Generation),
				"MAPI SynchronizedGeneration (%d) should equal CAPI Generation (%d)",
				mapiMachine.Status.SynchronizedGeneration, capiMachine.Generation)
		}, capiframework.WaitMedium, capiframework.RetryMedium).Should(Succeed())
	default:
		Fail(fmt.Sprintf("unknown authoritativeAPI type: %v", authority))
	}
}
