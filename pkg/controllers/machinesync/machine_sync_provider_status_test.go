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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	configv1 "github.com/openshift/api/config/v1"
	mapiv1beta1 "github.com/openshift/api/machine/v1beta1"
	"github.com/openshift/cluster-capi-operator/pkg/conversion/mapi2capi"
	"github.com/openshift/cluster-capi-operator/pkg/util"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	vspherev1 "sigs.k8s.io/cluster-api-provider-vsphere/api/govmomi/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("Machine API provider status synchronization", func() {
	DescribeTable("should persist phase-derived vSphere readiness through infrastructure status synchronization", func(phase, powerState string, expected bool) {
		machine := &mapiv1beta1.Machine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "openshift-machine-api"},
			Spec:       mapiv1beta1.MachineSpec{ProviderSpec: mapiv1beta1.ProviderSpec{Value: &runtime.RawExtension{Raw: []byte(`{"template":"worker-template","workspace":{"datacenter":"dc"}}`)}}},
			Status:     mapiv1beta1.MachineStatus{Phase: ptr.To(phase), ProviderStatus: &runtime.RawExtension{Raw: []byte(`{"instanceState":"` + powerState + `"}`)}},
		}
		_, object, _, err := mapi2capi.FromVSphereMachineAndInfra(machine, &configv1.Infrastructure{Status: configv1.InfrastructureStatus{InfrastructureName: "test"}}).ToMachineAndInfrastructureMachine()
		Expect(err).NotTo(HaveOccurred(), "the Machine must convert to Cluster API")

		converted, ok := object.(*vspherev1.VSphereMachine)
		Expect(ok).To(BeTrue(), "the conversion must return a VSphereMachine")
		Expect(converted.Status.Ready).To(Equal(expected), "readiness must follow the Machine phase, not the power state")
		existing := converted.DeepCopy()
		existing.Status.Ready = !expected

		scheme := runtime.NewScheme()
		Expect(vspherev1.AddToScheme(scheme)).To(Succeed(), "the vSphere types must register in the test scheme")
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(existing).WithObjects(existing).Build()
		reconciler := &MachineSyncReconciler{Client: fakeClient, Platform: configv1.VSpherePlatformType}
		diff, err := util.NewDefaultDiffer().Diff(existing, converted)
		Expect(err).NotTo(HaveOccurred(), "the status diff must be computed")
		updated, err := reconciler.ensureCAPIInfraMachineStatusUpdated(ctx, machine, existing, converted, diff, false)
		Expect(err).NotTo(HaveOccurred(), "the infrastructure status must synchronize")
		Expect(updated).To(BeTrue(), "a stale readiness value must be updated")

		stored := &vspherev1.VSphereMachine{}
		Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(existing), stored)).To(Succeed(), "the VSphereMachine must be readable")
		Expect(stored.Status.Ready).To(Equal(expected), "the stored readiness must match the Machine phase")
	},
		Entry("provisioned powered-off Machine", mapiv1beta1.PhaseProvisioned, "poweredOff", true),
		Entry("still-provisioning powered-on Machine", mapiv1beta1.PhaseProvisioning, "poweredOn", false),
	)

	DescribeTable("should preserve vSphere provider status through the status update",
		func(existingRaw string, convertedRaw string, expectedInstanceID string, expectedTaskRef string, preserveCondition bool) {
			machine := &mapiv1beta1.Machine{
				ObjectMeta: metav1.ObjectMeta{Name: "test-machine", Namespace: "openshift-machine-api"},
				Spec:       mapiv1beta1.MachineSpec{ProviderSpec: mapiv1beta1.ProviderSpec{Value: &runtime.RawExtension{Raw: []byte(`{"apiVersion":"machine.openshift.io/v1beta1","kind":"VSphereMachineProviderSpec","template":"worker-template"}`)}}},
			}
			if existingRaw != "" {
				machine.Status.ProviderStatus = &runtime.RawExtension{Raw: []byte(existingRaw)}
			}

			converted := machine.DeepCopy()
			converted.Status.ProviderStatus = &runtime.RawExtension{Raw: []byte(convertedRaw)}

			fakeClient := fake.NewClientBuilder().
				WithScheme(testEnv.Scheme).
				WithStatusSubresource(machine).
				WithObjects(machine).
				Build()
			reconciler := &MachineSyncReconciler{Client: fakeClient, Platform: configv1.VSpherePlatformType}

			By("Updating status through the controller's provider-status merge path")

			diff, err := compareMAPIMachines(configv1.VSpherePlatformType, machine, converted)
			Expect(err).NotTo(HaveOccurred(), "the Machine diff must be computed")
			Expect(diff.HasStatusChanges()).To(BeFalse(), "observing the instance state is not a status change")
			updated, err := reconciler.ensureMAPIMachineStatusUpdated(ctx, machine, converted, diff, false)
			Expect(err).NotTo(HaveOccurred(), "the Machine status must synchronize")
			Expect(updated).To(BeTrue(), "the merged provider status must be written")

			stored := &mapiv1beta1.Machine{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(machine), stored)).To(Succeed(), "the Machine must be readable")
			status, err := mapi2capi.VSphereProviderStatusFromRawExtension(stored.Status.ProviderStatus)
			Expect(err).NotTo(HaveOccurred(), "the stored provider status must decode")
			Expect(ptr.Deref(status.InstanceID, "")).To(Equal(expectedInstanceID), "the instance ID must survive the merge")
			Expect(status.TaskRef).To(Equal(expectedTaskRef), "the task reference must survive the merge")
			Expect(status.Conditions).To(ContainElement(SatisfyAll(
				HaveField("Type", Equal("MachineCreation")),
				HaveField("Status", Equal(metav1.ConditionTrue)),
			)), "the converted creation condition must supersede the stale one")

			expectedStatus, err := mapi2capi.VSphereProviderStatusFromRawExtension(converted.Status.ProviderStatus)
			Expect(err).NotTo(HaveOccurred(), "the converted provider status must decode")
			Expect(status.InstanceState).To(Equal(expectedStatus.InstanceState), "the observed power state must be preserved on the Machine")

			By("Avoiding another patch after the merged status has converged")

			diff, err = compareMAPIMachines(configv1.VSpherePlatformType, stored, converted)
			Expect(err).NotTo(HaveOccurred(), "the converged Machine diff must be computed")
			updated, err = reconciler.ensureMAPIMachineStatusUpdated(ctx, stored, converted, diff, false)
			Expect(err).NotTo(HaveOccurred(), "a converged Machine must not fail synchronization")
			Expect(updated).To(BeFalse(), "a converged Machine must not be patched again")

			if preserveCondition {
				Expect(status.Conditions).To(ContainElement(SatisfyAll(
					HaveField("Type", Equal("ActuatorCondition")),
					HaveField("Status", Equal(metav1.ConditionTrue)),
				)), "actuator-populated conditions must be preserved by the merge")
			}
		},
		Entry("when actuator-populated fields and conditions already exist",
			`{"instanceId":"vm-uuid","taskRef":"task-123","conditions":[{"type":"ActuatorCondition","status":"True","reason":"Observed","lastTransitionTime":"2026-01-01T00:00:00Z"},{"type":"MachineCreation","status":"False","reason":"Pending","lastTransitionTime":"2026-01-01T00:00:00Z"}]}`,
			`{"instanceState":"ready","conditions":[{"type":"MachineCreation","status":"True","reason":"MachineCreationSucceeded"}]}`,
			"vm-uuid", "task-123", true),
		Entry("when only observed power changes",
			`{"instanceId":"vm-uuid","taskRef":"task-123","instanceState":"poweredOn","conditions":[{"type":"MachineCreation","status":"True","reason":"MachineCreationSucceeded","lastTransitionTime":"2026-01-01T00:00:00Z"}]}`,
			`{"instanceState":"poweredOff","conditions":[{"type":"MachineCreation","status":"True","reason":"MachineCreationSucceeded"}]}`,
			"vm-uuid", "task-123", false),
		Entry("when the existing provider status is nil",
			"",
			`{"instanceState":"ready","conditions":[{"type":"MachineCreation","status":"True","reason":"MachineCreationSucceeded"}]}`,
			"", "", false),
		Entry("when converted fields supersede actuator-populated fields",
			`{"instanceId":"old-uuid","taskRef":"old-task"}`,
			`{"instanceId":"new-uuid","taskRef":"new-task","conditions":[{"type":"MachineCreation","status":"True","reason":"MachineCreationSucceeded"}]}`,
			"new-uuid", "new-task", false),
	)
})
