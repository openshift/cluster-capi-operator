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
package capi2mapi

import (
	"encoding/json"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	configv1 "github.com/openshift/api/config/v1"
	mapiv1beta1 "github.com/openshift/api/machine/v1beta1"
	"github.com/openshift/cluster-capi-operator/pkg/conversion/consts"
	"github.com/openshift/cluster-capi-operator/pkg/conversion/mapi2capi"
	"github.com/openshift/cluster-capi-operator/pkg/conversion/test/matchers"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	vspherev1 "sigs.k8s.io/cluster-api-provider-vsphere/api/govmomi/v1beta1"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

var _ = Describe("capi2mapi vSphere conversion", func() {
	var (
		vsphereCAPIMachineBase = &clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "test-namespace",
			},
			Spec: clusterv1.MachineSpec{
				Bootstrap: clusterv1.Bootstrap{
					DataSecretName: ptr.To("test-bootstrap-secret"),
				},
			},
		}

		vsphereCAPIVSphereMachineBase = &vspherev1.VSphereMachine{
			Spec: vspherev1.VSphereMachineSpec{
				VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{
					CloneMode:  vspherev1.FullClone,
					Template:   "test-template",
					Server:     "vcenter.example.com",
					Datacenter: "test-datacenter",
					Folder:     "/test-datacenter/vm/test-folder",
					Datastore:  "test-datastore",
					NumCPUs:    4,
					MemoryMiB:  8192,
					DiskGiB:    120,
					Network:    vspherev1.NetworkSpec{Devices: []vspherev1.NetworkDeviceSpec{{NetworkName: "net", DHCP4: true}}},
				},
			},
		}

		vsphereCAPIVSphereClusterBase = &vspherev1.VSphereCluster{
			Spec: vspherev1.VSphereClusterSpec{
				Server: "vcenter.example.com",
			},
		}
	)

	type vsphereCAPI2MAPIMachineConversionInput struct {
		machine          *clusterv1.Machine
		vsphereMachine   *vspherev1.VSphereMachine
		vsphereCluster   *vspherev1.VSphereCluster
		expectedErrors   []string
		expectedWarnings []string
	}

	type vsphereCAPI2MAPIMachinesetConversionInput struct {
		machineSet             *clusterv1.MachineSet
		vsphereMachineTemplate *vspherev1.VSphereMachineTemplate
		vsphereCluster         *vspherev1.VSphereCluster
		expectedErrors         []string
		expectedWarnings       []string
	}

	var _ = DescribeTable("capi2mapi vSphere convert CAPI Machine/VSphereMachine/VSphereCluster to a MAPI Machine",
		func(in vsphereCAPI2MAPIMachineConversionInput) {
			vm := in.vsphereMachine.DeepCopy()
			if vm.Spec.CloneMode == "" {
				vm.Spec.CloneMode = vspherev1.FullClone
			}

			if len(vm.Spec.Network.Devices) == 0 {
				vm.Spec.Network.Devices = []vspherev1.NetworkDeviceSpec{{NetworkName: "net", DHCP4: true}}
			}

			_, warns, err := FromMachineAndVSphereMachineAndVSphereCluster(
				in.machine,
				vm,
				in.vsphereCluster,
			).ToMachine()
			Expect(err).To(matchers.ConsistOfMatchErrorSubstrings(in.expectedErrors),
				"should match expected errors while converting vSphere CAPI resources to MAPI Machine")
			Expect(warns).To(matchers.ConsistOfSubstrings(in.expectedWarnings),
				"should match expected warnings while converting vSphere CAPI resources to MAPI Machine")
		},

		// Base Case.
		Entry("With a Base configuration", vsphereCAPI2MAPIMachineConversionInput{
			machine:          vsphereCAPIMachineBase,
			vsphereMachine:   vsphereCAPIVSphereMachineBase,
			vsphereCluster:   vsphereCAPIVSphereClusterBase,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		// Clone Mode Tests.
		Entry("With full clone mode", vsphereCAPI2MAPIMachineConversionInput{
			machine: vsphereCAPIMachineBase,
			vsphereMachine: &vspherev1.VSphereMachine{
				Spec: vspherev1.VSphereMachineSpec{
					VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{
						Template:  "test-template",
						CloneMode: vspherev1.FullClone,
					},
				},
			},
			vsphereCluster:   vsphereCAPIVSphereClusterBase,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With linked clone mode", vsphereCAPI2MAPIMachineConversionInput{
			machine: vsphereCAPIMachineBase,
			vsphereMachine: &vspherev1.VSphereMachine{
				Spec: vspherev1.VSphereMachineSpec{
					VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{
						Template:  "test-template",
						CloneMode: vspherev1.LinkedClone,
					},
				},
			},
			vsphereCluster:   vsphereCAPIVSphereClusterBase,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With unsupported clone mode", vsphereCAPI2MAPIMachineConversionInput{
			machine: vsphereCAPIMachineBase,
			vsphereMachine: &vspherev1.VSphereMachine{
				Spec: vspherev1.VSphereMachineSpec{
					VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{
						Template:  "test-template",
						CloneMode: "unsupported-mode",
					},
				},
			},
			vsphereCluster: vsphereCAPIVSphereClusterBase,
			expectedErrors: []string{
				"spec.cloneMode: Invalid value: \"unsupported-mode\": unable to convert clone mode, unknown value",
			},
			expectedWarnings: []string{},
		}),

		// Data Disk Tests.
		Entry("With data disk - thin provisioning", vsphereCAPI2MAPIMachineConversionInput{
			machine: vsphereCAPIMachineBase,
			vsphereMachine: &vspherev1.VSphereMachine{
				Spec: vspherev1.VSphereMachineSpec{
					VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{
						Template: "test-template",
						DataDisks: []vspherev1.VSphereDisk{
							{
								Name:             "disk1",
								SizeGiB:          100,
								ProvisioningMode: vspherev1.ThinProvisioningMode,
							},
						},
					},
				},
			},
			vsphereCluster:   vsphereCAPIVSphereClusterBase,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With data disk - thick provisioning", vsphereCAPI2MAPIMachineConversionInput{
			machine: vsphereCAPIMachineBase,
			vsphereMachine: &vspherev1.VSphereMachine{
				Spec: vspherev1.VSphereMachineSpec{
					VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{
						Template: "test-template",
						DataDisks: []vspherev1.VSphereDisk{
							{
								Name:             "disk1",
								SizeGiB:          100,
								ProvisioningMode: vspherev1.ThickProvisioningMode,
							},
						},
					},
				},
			},
			vsphereCluster:   vsphereCAPIVSphereClusterBase,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With data disk - eagerly zeroed provisioning", vsphereCAPI2MAPIMachineConversionInput{
			machine: vsphereCAPIMachineBase,
			vsphereMachine: &vspherev1.VSphereMachine{
				Spec: vspherev1.VSphereMachineSpec{
					VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{
						Template: "test-template",
						DataDisks: []vspherev1.VSphereDisk{
							{
								Name:             "disk1",
								SizeGiB:          100,
								ProvisioningMode: vspherev1.EagerlyZeroedProvisioningMode,
							},
						},
					},
				},
			},
			vsphereCluster:   vsphereCAPIVSphereClusterBase,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With unsupported provisioning mode in data disk", vsphereCAPI2MAPIMachineConversionInput{
			machine: vsphereCAPIMachineBase,
			vsphereMachine: &vspherev1.VSphereMachine{
				Spec: vspherev1.VSphereMachineSpec{
					VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{
						Template: "test-template",
						DataDisks: []vspherev1.VSphereDisk{
							{
								Name:             "disk1",
								SizeGiB:          100,
								ProvisioningMode: "invalid-mode",
							},
						},
					},
				},
			},
			vsphereCluster: vsphereCAPIVSphereClusterBase,
			expectedErrors: []string{
				"spec.dataDisks[0].provisioningMode: Invalid value: \"invalid-mode\": unable to convert provisioning mode, unknown value",
			},
			expectedWarnings: []string{},
		}),

		Entry("With multiple data disks", vsphereCAPI2MAPIMachineConversionInput{
			machine: vsphereCAPIMachineBase,
			vsphereMachine: &vspherev1.VSphereMachine{
				Spec: vspherev1.VSphereMachineSpec{
					VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{
						Template: "test-template",
						DataDisks: []vspherev1.VSphereDisk{
							{Name: "disk1", SizeGiB: 100, ProvisioningMode: vspherev1.ThinProvisioningMode},
							{Name: "disk2", SizeGiB: 200, ProvisioningMode: vspherev1.ThickProvisioningMode},
							{Name: "disk3", SizeGiB: 50},
						},
					},
				},
			},
			vsphereCluster:   vsphereCAPIVSphereClusterBase,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		// Network Tests.
		Entry("With network devices", vsphereCAPI2MAPIMachineConversionInput{
			machine: vsphereCAPIMachineBase,
			vsphereMachine: &vspherev1.VSphereMachine{
				Spec: vspherev1.VSphereMachineSpec{
					VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{
						Template: "test-template",
						Network: vspherev1.NetworkSpec{
							Devices: []vspherev1.NetworkDeviceSpec{
								{
									NetworkName: "VM Network",
									Gateway4:    "192.168.1.1",
									IPAddrs:     []string{"192.168.1.100/24"},
									Nameservers: []string{"8.8.8.8"},
								},
							},
						},
					},
				},
			},
			vsphereCluster:   vsphereCAPIVSphereClusterBase,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With DHCP network configuration", vsphereCAPI2MAPIMachineConversionInput{
			machine: vsphereCAPIMachineBase,
			vsphereMachine: &vspherev1.VSphereMachine{
				Spec: vspherev1.VSphereMachineSpec{
					VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{
						Template: "test-template",
						Network: vspherev1.NetworkSpec{
							Devices: []vspherev1.NetworkDeviceSpec{
								{
									NetworkName: "VM Network",
									DHCP4:       true,
								},
							},
						},
					},
				},
			},
			vsphereCluster:   vsphereCAPIVSphereClusterBase,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With both DHCP and static IPs (unsupported)", vsphereCAPI2MAPIMachineConversionInput{
			machine: vsphereCAPIMachineBase,
			vsphereMachine: &vspherev1.VSphereMachine{
				Spec: vspherev1.VSphereMachineSpec{
					VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{
						Template: "test-template",
						Network: vspherev1.NetworkSpec{
							Devices: []vspherev1.NetworkDeviceSpec{
								{
									NetworkName: "VM Network",
									DHCP4:       true,
									IPAddrs:     []string{"192.168.1.100/24"},
								},
							},
						},
					},
				},
			},
			vsphereCluster:   vsphereCAPIVSphereClusterBase,
			expectedErrors:   []string{"Machine API requires DHCP4 exactly when neither static addresses nor IPAM pools are configured"},
			expectedWarnings: []string{},
		}),

		// Tags Test.
		Entry("With tags", vsphereCAPI2MAPIMachineConversionInput{
			machine: vsphereCAPIMachineBase,
			vsphereMachine: &vspherev1.VSphereMachine{
				Spec: vspherev1.VSphereMachineSpec{
					VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{
						Template: "test-template",
						TagIDs: []string{
							"urn:vmomi:InventoryServiceTag:5736bf56-49f5-4667-b38c-b97e09dc9578:GLOBAL",
						},
					},
				},
			},
			vsphereCluster:   vsphereCAPIVSphereClusterBase,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),
	)

	var _ = DescribeTable("capi2mapi vSphere convert CAPI MachineSet/VSphereMachineTemplate/VSphereCluster to a MAPI MachineSet",
		func(in vsphereCAPI2MAPIMachinesetConversionInput) {
			vmTemplate := in.vsphereMachineTemplate.DeepCopy()
			vmTemplate.Spec.Template.Spec.CloneMode = vspherev1.FullClone
			vmTemplate.Spec.Template.Spec.Network.Devices = []vspherev1.NetworkDeviceSpec{{NetworkName: "net", DHCP4: true}}

			_, warns, err := FromMachineSetAndVSphereMachineTemplateAndVSphereCluster(
				in.machineSet,
				vmTemplate,
				in.vsphereCluster,
			).ToMachineSet()
			Expect(err).To(matchers.ConsistOfMatchErrorSubstrings(in.expectedErrors),
				"should match expected errors while converting vSphere CAPI resources to MAPI MachineSet")
			Expect(warns).To(matchers.ConsistOfSubstrings(in.expectedWarnings),
				"should match expected warnings while converting vSphere CAPI resources to MAPI MachineSet")
		},

		// Base Case.
		Entry("With a Base configuration", vsphereCAPI2MAPIMachinesetConversionInput{
			machineSet: &clusterv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-machineset",
					Namespace: "test-namespace",
				},
				Spec: clusterv1.MachineSetSpec{
					Replicas: ptr.To(int32(3)),
					Template: clusterv1.MachineTemplateSpec{
						Spec: clusterv1.MachineSpec{
							Bootstrap: clusterv1.Bootstrap{
								DataSecretName: ptr.To("test-bootstrap-secret"),
							},
						},
					},
				},
			},
			vsphereMachineTemplate: &vspherev1.VSphereMachineTemplate{
				Spec: vspherev1.VSphereMachineTemplateSpec{
					Template: vspherev1.VSphereMachineTemplateResource{
						Spec: vspherev1.VSphereMachineSpec{
							VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{
								Template:   "test-template",
								Server:     "vcenter.example.com",
								Datacenter: "test-datacenter",
								NumCPUs:    4,
								MemoryMiB:  8192,
								DiskGiB:    120,
							},
						},
					},
				},
			},
			vsphereCluster:   vsphereCAPIVSphereClusterBase,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),
	)

	// ProviderStatus on the MAPI Machine is populated during CAPI→MAPI conversion (see ToMachine / toProviderStatus).
	// Full infra status round-trip requires MAPI→CAPI to read ProviderStatus into VSphereMachine.Status (AWS does this;
	// vSphere does not yet). These tests lock in the CAPI→MAPI propagation contract.
	DescribeTable("ToMachine sets status.providerStatus from VSphereMachine.Status",
		func(vmStatus vspherev1.VSphereMachineStatus, wantInstanceState string, wantCreationStatus metav1.ConditionStatus, wantMessage string) {
			vm := vsphereCAPIVSphereMachineBase.DeepCopy()
			vm.Status = vmStatus

			mapiMachine, warns, err := FromMachineAndVSphereMachineAndVSphereCluster(vsphereCAPIMachineBase, vm, vsphereCAPIVSphereClusterBase).ToMachine()
			Expect(err).NotTo(HaveOccurred(), "the Machine must convert")
			Expect(warns).To(BeEmpty(), "the Machine conversion must not warn")
			Expect(mapiMachine.Status.ProviderStatus).NotTo(BeNil(), "the Machine must report a provider status")

			var got mapiv1beta1.VSphereMachineProviderStatus
			Expect(json.Unmarshal(mapiMachine.Status.ProviderStatus.Raw, &got)).To(Succeed(), "the provider status must decode")
			Expect(ptr.Deref(got.InstanceState, "<nil>")).To(Equal(wantInstanceState), "the instance state must not be derived from the provisioning signal")
			Expect(got.Conditions).To(HaveLen(1), "the provider status must report only the MachineCreation condition")
			Expect(got.Conditions[0].Type).To(Equal(string(mapiv1beta1.MachineCreation)), "the reported condition must be MachineCreation")
			Expect(got.Conditions[0].Status).To(Equal(wantCreationStatus), "the MachineCreation status must follow the provisioning signal")
			Expect(got.Conditions[0].Message).To(Equal(wantMessage), "the MachineCreation message must describe the provisioning signal")

			switch wantCreationStatus {
			case metav1.ConditionTrue:
				Expect(got.Conditions[0].Reason).To(Equal(mapiv1beta1.MachineCreationSucceededConditionReason), "ready machines must report creation success")
			case metav1.ConditionUnknown:
				Expect(got.Conditions[0].Reason).To(Equal("MachineCreationPending"), "waiting must not be reported as creation failure")
			default:
				Expect(got.Conditions[0].Reason).To(Equal(mapiv1beta1.MachineCreationFailedConditionReason), "not ready machines must report creation failure")
			}
		},
		Entry("legacy provisioning wait is pending",
			vspherev1.VSphereMachineStatus{Conditions: clusterv1beta1.Conditions{{Type: "Ready", Status: corev1.ConditionFalse, Severity: clusterv1beta1.ConditionSeverityInfo}}},
			"", metav1.ConditionUnknown, "See VSphereMachine conditions.",
		),
		Entry("legacy provisioning failure is failed",
			vspherev1.VSphereMachineStatus{Conditions: clusterv1beta1.Conditions{{Type: "Ready", Status: corev1.ConditionFalse, Severity: clusterv1beta1.ConditionSeverityError}}},
			"", metav1.ConditionFalse, "See VSphereMachine conditions.",
		),
		Entry("terminal failure is reported as failed",
			vspherev1.VSphereMachineStatus{FailureMessage: ptr.To("terminal provisioning failure")},
			"", metav1.ConditionFalse, "terminal provisioning failure",
		),
		Entry("no addresses: empty instance state, creation not succeeded",
			vspherev1.VSphereMachineStatus{Ready: false, Addresses: nil},
			"",
			metav1.ConditionUnknown,
			"See VSphereMachine conditions.",
		),
		Entry("provisioned but not ready: empty instance state, creation not succeeded",
			vspherev1.VSphereMachineStatus{
				Ready: false,
				Addresses: []clusterv1beta1.MachineAddress{
					{Type: clusterv1beta1.MachineHostName, Address: "vm-1"},
				},
			},
			"",
			metav1.ConditionUnknown,
			"See VSphereMachine conditions.",
		),
		Entry("provisioned and ready: ready, creation succeeded",
			vspherev1.VSphereMachineStatus{
				Ready: true,
				Addresses: []clusterv1beta1.MachineAddress{
					{Type: clusterv1beta1.MachineInternalIP, Address: "10.0.0.1"},
				},
			},
			"ready",
			metav1.ConditionTrue,
			"Machine successfully created",
		),
		Entry("ready with v1beta2 VirtualMachineProvisioned message",
			vspherev1.VSphereMachineStatus{
				Ready: true,
				Addresses: []clusterv1beta1.MachineAddress{
					{Type: clusterv1beta1.MachineInternalIP, Address: "10.0.0.1"},
				},
				V1Beta2: &vspherev1.VSphereMachineV1Beta2Status{
					Conditions: []metav1.Condition{
						{
							Type:    vspherev1.VSphereMachineVirtualMachineProvisionedV1Beta2Condition,
							Status:  metav1.ConditionTrue,
							Message: "Virtual machine is provisioned",
						},
					},
				},
			},
			"ready",
			metav1.ConditionTrue,
			"Virtual machine is provisioned",
		),
		Entry("ready with v1beta2 Ready message (VirtualMachineProvisioned fallback)",
			vspherev1.VSphereMachineStatus{
				Ready: true,
				Addresses: []clusterv1beta1.MachineAddress{
					{Type: clusterv1beta1.MachineInternalIP, Address: "10.0.0.1"},
				},
				V1Beta2: &vspherev1.VSphereMachineV1Beta2Status{
					Conditions: []metav1.Condition{
						{
							Type:    vspherev1.VSphereMachineReadyV1Beta2Condition,
							Status:  metav1.ConditionTrue,
							Message: "Machine is ready",
						},
					},
				},
			},
			"ready",
			metav1.ConditionTrue,
			"Machine is ready",
		),
		Entry("not ready with v1beta2 VirtualMachineProvisioned error message",
			vspherev1.VSphereMachineStatus{
				Ready: false,
				Addresses: []clusterv1beta1.MachineAddress{
					{Type: clusterv1beta1.MachineHostName, Address: "vm-1"},
				},
				V1Beta2: &vspherev1.VSphereMachineV1Beta2Status{
					Conditions: []metav1.Condition{
						{
							Type:    vspherev1.VSphereMachineVirtualMachineProvisionedV1Beta2Condition,
							Status:  metav1.ConditionFalse,
							Message: "VM configuration failed: network error",
							Reason:  vspherev1.CloningFailedReason,
						},
					},
				},
			},
			"",
			metav1.ConditionFalse,
			"VM configuration failed: network error",
		),
		Entry("not ready with v1beta2 Ready error message (fallback)",
			vspherev1.VSphereMachineStatus{
				Ready: false,
				Addresses: []clusterv1beta1.MachineAddress{
					{Type: clusterv1beta1.MachineHostName, Address: "vm-1"},
				},
				V1Beta2: &vspherev1.VSphereMachineV1Beta2Status{
					Conditions: []metav1.Condition{
						{
							Type:    vspherev1.VSphereMachineReadyV1Beta2Condition,
							Status:  metav1.ConditionFalse,
							Message: "Waiting for cluster infrastructure",
						},
					},
				},
			},
			"",
			metav1.ConditionUnknown,
			"Waiting for cluster infrastructure",
		),
	)

	Describe("Unsupported vSphere fields", func() {
		DescribeTable("should reject unsupported fields in Machines and MachineSets",
			func(rawSpec, fieldName string) {
				spec := vspherev1.VSphereMachineSpec{}
				Expect(json.Unmarshal([]byte(rawSpec), &spec)).To(Succeed(), "the test input must be a valid VSphereMachineSpec")
				spec.Template = "test-template"
				spec.CloneMode = vspherev1.FullClone

				if spec.Network.Devices == nil && !strings.Contains(rawSpec, `"devices"`) && fieldName != "network.devices" {
					spec.Network.Devices = []vspherev1.NetworkDeviceSpec{{NetworkName: "net", DHCP4: true}}
				}

				cluster := &vspherev1.VSphereCluster{}

				_, _, err := FromMachineAndVSphereMachineAndVSphereCluster(
					&clusterv1.Machine{}, &vspherev1.VSphereMachine{Spec: spec}, cluster).ToMachine()
				if fieldName == "" {
					Expect(err).NotTo(HaveOccurred(), "a supported Machine field must convert")
				} else {
					Expect(err).To(MatchError(ContainSubstring("spec."+fieldName)), "the unsupported Machine field must be reported")
				}

				template := &vspherev1.VSphereMachineTemplate{Spec: vspherev1.VSphereMachineTemplateSpec{
					Template: vspherev1.VSphereMachineTemplateResource{Spec: spec},
				}}
				machineSet := &clusterv1.MachineSet{ObjectMeta: metav1.ObjectMeta{Name: "test-machineset"}}

				_, _, err = FromMachineSetAndVSphereMachineTemplateAndVSphereCluster(machineSet, template, cluster).ToMachineSet()
				if fieldName == "" {
					Expect(err).NotTo(HaveOccurred(), "a supported MachineSet field must convert")
				} else {
					Expect(err).To(MatchError(ContainSubstring("spec."+fieldName)), "the unsupported MachineSet field must be reported")
				}
			},
			Entry("when network devices exceed the Machine API limit", `{"network":{"devices":[`+strings.TrimSuffix(strings.Repeat(`{"networkName":"net","dhcp4":true},`, 11), ",")+`]}}`, "network.devices"),
			Entry("when network devices are at the Machine API limit", `{"network":{"devices":[`+strings.TrimSuffix(strings.Repeat(`{"networkName":"net","dhcp4":true},`, 10), ",")+`]}}`, ""),
			Entry("when DHCP4 is disabled without address sources", `{"network":{"devices":[{"dhcp4":false}]}}`, "network.devices[0].dhcp4"),
			Entry("when DHCP4 is omitted without address sources", `{"network":{"devices":[{}]}}`, "network.devices[0].dhcp4"),
			Entry("when network is omitted", `{}`, "network.devices"),
			Entry("when devices are omitted", `{"network":{}}`, "network.devices"),
			Entry("when devices are empty", `{"network":{"devices":[]}}`, "network.devices"),
			Entry("when tag is not a URN", `{"tagIDs":["worker"]}`, "tagIDs[0]"),
			Entry("when tag UUID is invalid", `{"tagIDs":["urn:vmomi:InventoryServiceTag:invalid:GLOBAL"]}`, "tagIDs[0]"),
			Entry("when tag name is empty", `{"tagIDs":["urn:vmomi:InventoryServiceTag:00000000-0000-0000-0000-000000000001:"]}`, "tagIDs[0]"),
			Entry("when tag name is custom", `{"tagIDs":["urn:vmomi:InventoryServiceTag:ABCDEF00-0000-0000-0000-000000000001:custom"]}`, ""),
			Entry("when fields are omitted", `{}`, ""),
			Entry("when strings and lists are empty", `{"ftEncryptionMode":"","migrateEncryption":"","cryptoKeyID":"","cryptoProfile":"","storagePolicyName":"","hardwareVersion":"","pciDevices":[]}`, ""),
			Entry("when guest device name is configured", `{"network":{"devices":[{"deviceName":"eth1"}]}}`, "network.devices[0].deviceName"),
			Entry("when tags exceed the Machine API limit", `{"tagIDs":[`+strings.TrimSuffix(strings.Repeat(`"urn:vmomi:InventoryServiceTag:00000000-0000-0000-0000-000000000001:GLOBAL",`, 11), ",")+`]}`, "tagIDs"),
			Entry("when tags are at the Machine API limit", `{"tagIDs":[`+strings.TrimSuffix(strings.Repeat(`"urn:vmomi:InventoryServiceTag:00000000-0000-0000-0000-000000000001:GLOBAL",`, 10), ",")+`]}`, ""),
			Entry("when a legacy disk exceeds the size limit", `{"additionalDisksGiB":[16385]}`, "additionalDisksGiB"),
			Entry("when a legacy disk has zero size", `{"additionalDisksGiB":[0]}`, "additionalDisksGiB"),
			Entry("when a legacy disk has negative size", `{"additionalDisksGiB":[-1]}`, "additionalDisksGiB"),
			Entry("when a legacy disk is at the size limit", `{"additionalDisksGiB":[16384]}`, "additionalDisksGiB"),
			Entry("when legacy disks are empty", `{"additionalDisksGiB":[]}`, ""),
			Entry("when DHCP4 overrides are configured", `{"network":{"devices":[{"dhcp4":true,"dhcp4Overrides":{"routeMetric":50}}]}}`, "network.devices[0].dhcp4Overrides"),
			Entry("when DHCP6 overrides are configured", `{"network":{"devices":[{"dhcp4":true,"dhcp6Overrides":{"routeMetric":50}}]}}`, "network.devices[0].dhcp6Overrides"),
			Entry("when empty DHCP4 overrides are configured", `{"network":{"devices":[{"dhcp4":true,"dhcp4Overrides":{}}]}}`, "network.devices[0].dhcp4Overrides"),
			Entry("when empty DHCP6 overrides are configured", `{"network":{"devices":[{"dhcp4":true,"dhcp6Overrides":{}}]}}`, "network.devices[0].dhcp6Overrides"),
			Entry("when folder is relative", `{"datacenter":"DC","folder":"workers"}`, "folder"),
			Entry("when wildcard datacenter cannot identify the folder", `{"datacenter":"*","folder":"/DC/vm/workers"}`, "folder"),
			Entry("when folder belongs to another datacenter", `{"datacenter":"DC","folder":"/other/vm/workers"}`, "folder"),
			Entry("when folder has a compatible absolute path", `{"datacenter":"DC","folder":"/DC/vm/workers"}`, ""),
			Entry("when folder is omitted for wildcard datacenter", `{"datacenter":"*"}`, ""),
			Entry("when a disk has zero size", `{"dataDisks":[{"name":"disk-1","sizeGiB":0}]}`, "dataDisks[0].sizeGiB"),
			Entry("when a disk has negative size", `{"dataDisks":[{"name":"disk-1","sizeGiB":-1}]}`, "dataDisks[0].sizeGiB"),
			Entry("when a disk exceeds the maximum size", `{"dataDisks":[{"name":"disk-1","sizeGiB":16385}]}`, "dataDisks[0].sizeGiB"),
			Entry("when a disk is at the maximum size", `{"dataDisks":[{"name":"disk-1","sizeGiB":16384}]}`, ""),
			Entry("when preferred API server CIDR is configured", `{"network":{"preferredAPIServerCidr":"10.0.0.0/24"}}`, "network.preferredAPIServerCidr"),
			Entry("when preferred API server CIDR is empty", `{"network":{"preferredAPIServerCidr":""}}`, ""),
			Entry("when a disk name exceeds the maximum length", `{"dataDisks":[{"name":"`+strings.Repeat("d", 81)+`","sizeGiB":10}]}`, "dataDisks[0].name"),
			Entry("when a disk name is at the maximum length", `{"dataDisks":[{"name":"`+strings.Repeat("d", 80)+`","sizeGiB":10}]}`, ""),
			Entry("when a disk name contains a dot", `{"dataDisks":[{"name":"disk.1","sizeGiB":10}]}`, "dataDisks[0].name"),
			Entry("when a disk name begins with a hyphen", `{"dataDisks":[{"name":"-disk","sizeGiB":10}]}`, "dataDisks[0].name"),
			Entry("when a disk name ends with an underscore", `{"dataDisks":[{"name":"disk_","sizeGiB":10}]}`, "dataDisks[0].name"),
			Entry("when a disk name is valid", `{"dataDisks":[{"name":"disk-1","sizeGiB":10}]}`, ""),
			Entry("when a disk name has an underscore", `{"dataDisks":[{"name":"Disk_1","sizeGiB":10}]}`, ""),
			Entry("when a disk name is one character", `{"dataDisks":[{"name":"1","sizeGiB":10}]}`, ""),
			Entry("when network-wide routes are configured", `{"network":{"routes":[{"to":"10.0.0.0/8","via":"192.168.1.1"}]}}`, "network.routes"),
			Entry("when network-wide routes are empty", `{"network":{"routes":[]}}`, ""),
			Entry("when DHCP4 coexists with static IPv6", `{"network":{"devices":[{"dhcp4":true,"ipAddrs":["2001:db8::10/64"]}]}}`, "network.devices[0].dhcp4"),
			Entry("when DHCP4 coexists with IPAM", `{"network":{"devices":[{"dhcp4":true,"addressesFromPools":[{"apiGroup":"ipam.cluster.x-k8s.io","kind":"InClusterIPPool","name":"pool"}]}]}}`, "network.devices[0].dhcp4"),
			Entry("when DHCP4 alone is configured", `{"network":{"devices":[{"networkName":"net","dhcp4":true}]}}`, ""),
			Entry("when static IPv6 alone is configured", `{"network":{"devices":[{"networkName":"net","ipAddrs":["2001:db8::10/64"]}]}}`, ""),
			Entry("when DHCPv6 is enabled", `{"network":{"devices":[{"dhcp6":true}]}}`, "network.devices[0].dhcp6"),
			Entry("when IP allocation is skipped", `{"network":{"devices":[{"skipIPAllocation":true}]}}`, "network.devices[0].skipIPAllocation"),
			Entry("when network flags are false", `{"network":{"devices":[{"networkName":"net","deviceName":"","dhcp4":true,"dhcp6":false,"skipIPAllocation":false}]}}`, ""),
			Entry("when both gateway families are configured", `{"network":{"devices":[{"gateway4":"192.0.2.1","gateway6":"2001:db8::1"}]}}`, "network.devices[0].gateway6"),
			Entry("when only IPv6 gateway is configured", `{"network":{"devices":[{"networkName":"net","gateway6":"2001:db8::1","ipAddrs":["2001:db8::10/64"]}]}}`, ""),
			Entry("when MTU is configured", `{"network":{"devices":[{"mtu":1500}]}}`, "network.devices[0].mtu"),
			Entry("when device routes are configured", `{"network":{"devices":[{"routes":[{"to":"192.0.2.0/24","via":"192.0.2.1"}]}]}}`, "network.devices[0].routes"),
			Entry("when search domains are configured", `{"network":{"devices":[{"searchDomains":["example.com"]}]}}`, "network.devices[0].searchDomains"),
			Entry("when unsupported network fields are empty", `{"network":{"devices":[{"networkName":"net","dhcp4":true,"gateway6":"","routes":[],"searchDomains":[]}]}}`, ""),
			Entry("when a network device has no name", `{"network":{"devices":[{"dhcp4":true}]}}`, "network.devices[0].networkName"),
			Entry("when nestedHV is true", `{"nestedHV":true}`, "nestedHV"),
			Entry("when nestedHV is false", `{"nestedHV":false}`, "nestedHV"),
			Entry("when ftEncryptionMode is configured", `{"ftEncryptionMode":"ftEncryptionRequired"}`, "ftEncryptionMode"),
			Entry("when migrateEncryption is configured", `{"migrateEncryption":"required"}`, "migrateEncryption"),
			Entry("when cryptoKeyID is configured", `{"cryptoKeyID":"key"}`, "cryptoKeyID"),
			Entry("when cryptoProfile is configured", `{"cryptoProfile":"profile"}`, "cryptoProfile"),
			Entry("when storagePolicyName is configured", `{"storagePolicyName":"gold"}`, "storagePolicyName"),
			Entry("when hardwareVersion is configured", `{"hardwareVersion":"vmx-19"}`, "hardwareVersion"),
			Entry("when pciDevices is configured", `{"pciDevices":[{"deviceId":1,"vendorId":1}]}`, "pciDevices"),
		)
	})

	Describe("vSphere disk names and inventory metadata", func() {
		DescribeTable("should limit named disks and reject legacy resizes", func(namedCount, legacyCount int, denied bool) {
			vm := &vspherev1.VSphereMachine{}
			vm.Spec.CloneMode = vspherev1.FullClone
			vm.Spec.Network.Devices = []vspherev1.NetworkDeviceSpec{{NetworkName: "net", DHCP4: true}}

			for i := 0; i < namedCount; i++ {
				vm.Spec.DataDisks = append(vm.Spec.DataDisks, vspherev1.VSphereDisk{Name: fmt.Sprintf("disk-%d", i), SizeGiB: 20})
			}

			for i := 0; i < legacyCount; i++ {
				vm.Spec.AdditionalDisksGiB = append(vm.Spec.AdditionalDisksGiB, 20)
			}

			original := vm.DeepCopy()
			expected := Succeed()

			if legacyCount > 0 {
				expected = MatchError(ContainSubstring("additionalDisksGiB"))
			} else if denied {
				expected = MatchError(ContainSubstring("data disk count must not exceed 29"))
			}

			_, _, err := FromMachineAndVSphereMachineAndVSphereCluster(&clusterv1.Machine{}, vm, &vspherev1.VSphereCluster{}).ToMachine()
			Expect(err).To(expected, "Machine conversion must enforce merged disk count %d", namedCount+legacyCount)

			template := &vspherev1.VSphereMachineTemplate{Spec: vspherev1.VSphereMachineTemplateSpec{Template: vspherev1.VSphereMachineTemplateResource{Spec: vm.Spec}}}
			_, _, err = FromMachineSetAndVSphereMachineTemplateAndVSphereCluster(&clusterv1.MachineSet{}, template, &vspherev1.VSphereCluster{}).ToMachineSet()
			Expect(err).To(expected, "MachineSet conversion must enforce merged disk count %d", namedCount+legacyCount)
			Expect(vm).To(Equal(original), "disk validation must not mutate the input Machine")
		},
			Entry("named at combined limit", 29, 0, false),
			Entry("named above combined limit", 30, 0, true),
			Entry("legacy at named disk limit is unsupported", 0, 29, true),
			Entry("legacy above combined limit", 0, 30, true),
			Entry("mixed at named disk limit is unsupported", 28, 1, true),
			Entry("mixed above combined limit", 29, 1, true),
		)

		DescribeTable("should omit invalid derived labels while preserving inventory values",
			func(template, datacenter string, expectedLabels map[string]string) {
				converter := machineAndVSphereMachineAndVSphereCluster{
					machine: &clusterv1.Machine{},
					vSphereMachine: &vspherev1.VSphereMachine{Spec: vspherev1.VSphereMachineSpec{
						VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{Template: template, Datacenter: datacenter, CloneMode: vspherev1.FullClone, Network: vspherev1.NetworkSpec{Devices: []vspherev1.NetworkDeviceSpec{{NetworkName: "net", DHCP4: true}}}},
					}},
					vSphereCluster: &vspherev1.VSphereCluster{},
				}
				labels, _ := converter.buildAdditionalMetadata()
				Expect(labels).To(Equal(expectedLabels), "unexpected labels, expected expectedLabels")

				spec, _, errs := converter.toProviderSpec()
				Expect(errs).To(BeEmpty(), "errs must be empty")
				Expect(spec.Template).To(Equal(template), "unexpected spec.Template, expected template")
				Expect(spec.Workspace).To(HaveField("Datacenter", datacenter), "unexpected spec.Workspace")
			},
			Entry("valid names", "worker-template", "DC", map[string]string{consts.MAPIMachineMetadataLabelInstanceType: "worker-template", consts.MAPIMachineMetadataLabelRegion: "DC"}),
			Entry("template path", "/DC/vm/worker-template", "DC", map[string]string{consts.MAPIMachineMetadataLabelRegion: "DC"}),
			Entry("datacenter path", "worker-template", "/DC", map[string]string{consts.MAPIMachineMetadataLabelInstanceType: "worker-template"}),
			Entry("wildcard datacenter", "worker-template", "*", map[string]string{consts.MAPIMachineMetadataLabelInstanceType: "worker-template"}),
			Entry("overlong names", strings.Repeat("t", 64), strings.Repeat("d", 64), map[string]string{}),
		)
	})

	Describe("vSphere conversion guards", func() {
		DescribeTable("should reject nil MachineSet constructor inputs without panicking", func(ms *clusterv1.MachineSet, template *vspherev1.VSphereMachineTemplate, cluster *vspherev1.VSphereCluster) {
			_, _, err := FromMachineSetAndVSphereMachineTemplateAndVSphereCluster(ms, template, cluster).ToMachineSet()
			Expect(err).To(MatchError(errCAPIMachineSetVSphereMachineTemplateVSphereClusterCannotBeNil), "nil MachineSet conversion inputs must return the declared error")
		},
			Entry("missing MachineSet", nil, &vspherev1.VSphereMachineTemplate{}, &vspherev1.VSphereCluster{}),
			Entry("missing template", &clusterv1.MachineSet{}, nil, &vspherev1.VSphereCluster{}),
			Entry("missing cluster", &clusterv1.MachineSet{}, &vspherev1.VSphereMachineTemplate{}, nil),
		)

		DescribeTable("should reject unrepresentable child template metadata", func(field string, values map[string]string, denied bool) {
			template := &vspherev1.VSphereMachineTemplate{}
			template.Spec.Template.Spec.CloneMode = vspherev1.FullClone
			template.Spec.Template.Spec.Network.Devices = []vspherev1.NetworkDeviceSpec{{NetworkName: "net", DHCP4: true}}

			if field == "labels" {
				template.Spec.Template.ObjectMeta.Labels = values
			} else {
				template.Spec.Template.ObjectMeta.Annotations = values
			}

			_, _, err := FromMachineSetAndVSphereMachineTemplateAndVSphereCluster(&clusterv1.MachineSet{}, template, &vspherev1.VSphereCluster{}).ToMachineSet()
			if denied {
				Expect(err).To(MatchError(ContainSubstring("spec.template.metadata."+field)), "child metadata must not be silently dropped")
			} else {
				Expect(err).NotTo(HaveOccurred(), "empty child metadata remains supported")
			}
		},
			Entry("child labels", "labels", map[string]string{"example.com/child": "value"}, true),
			Entry("child annotations", "annotations", map[string]string{"example.com/child": "value"}, true),
			Entry("omitted child metadata", "labels", nil, false),
			Entry("empty child metadata", "annotations", map[string]string{}, false),
		)

		DescribeTable("should require resolved bootstrap data for a configured provider", func(configured bool, secret string, denied bool) {
			machine := &clusterv1.Machine{}
			if configured {
				machine.Spec.Bootstrap.ConfigRef = clusterv1.ContractVersionedObjectReference{APIGroup: "bootstrap.cluster.x-k8s.io", Kind: "KubeadmConfig", Name: "worker"}
			}

			if secret != "" {
				machine.Spec.Bootstrap.DataSecretName = ptr.To(secret)
			}

			vm := &vspherev1.VSphereMachine{}
			vm.Spec.CloneMode = vspherev1.FullClone
			vm.Spec.Network.Devices = []vspherev1.NetworkDeviceSpec{{NetworkName: "net", DHCP4: true}}
			expected := Succeed()

			if denied {
				expected = MatchError(ContainSubstring("bootstrap.dataSecretName"))
			}

			_, _, err := FromMachineAndVSphereMachineAndVSphereCluster(machine, vm, &vspherev1.VSphereCluster{}).ToMachine()
			Expect(err).To(expected, "Machine bootstrap conversion must not substitute default data for a configured provider")

			ms := &clusterv1.MachineSet{Spec: clusterv1.MachineSetSpec{Template: clusterv1.MachineTemplateSpec{Spec: machine.Spec}}}
			template := &vspherev1.VSphereMachineTemplate{Spec: vspherev1.VSphereMachineTemplateSpec{Template: vspherev1.VSphereMachineTemplateResource{Spec: vm.Spec}}}
			_, _, err = FromMachineSetAndVSphereMachineTemplateAndVSphereCluster(ms, template, &vspherev1.VSphereCluster{}).ToMachineSet()
			Expect(err).To(expected, "MachineSet bootstrap conversion must not substitute default data for a configured provider")
		},
			Entry("unresolved bootstrap provider", true, "", true),
			Entry("resolved bootstrap provider", true, "worker-data", false),
			Entry("explicit data only", false, "worker-data", false),
			Entry("neither bootstrap source", false, "", false),
		)
	})

	Describe("vSphere IPAM mappings", func() {
		It("should reject a nil API group", func() {
			network := vspherev1.NetworkSpec{Devices: []vspherev1.NetworkDeviceSpec{{NetworkName: "net", AddressesFromPools: []corev1.TypedLocalObjectReference{{Kind: "InClusterIPPool", Name: "pool"}}}}}
			_, errs := convertCAPVNetworkSpecToMAPI(field.NewPath("spec", "network"), network)
			Expect(errs).To(HaveLen(1), "a nil pool API group must be rejected")
			Expect(errs[0].Field).To(Equal("spec.network.devices[0].addressesFromPools[0]"), "the pool reference field must be reported")
		})

		DescribeTable("should validate pool references", func(group, kind, resource string) {
			network := vspherev1.NetworkSpec{Devices: []vspherev1.NetworkDeviceSpec{{NetworkName: "net", AddressesFromPools: []corev1.TypedLocalObjectReference{{APIGroup: ptr.To(group), Kind: kind, Name: "pool"}}}}}

			converted, errs := convertCAPVNetworkSpecToMAPI(field.NewPath("spec", "network"), network)
			if resource == "" {
				Expect(errs).To(HaveLen(1), "an unresolvable pool reference must be rejected")
				Expect(errs[0].Field).To(Equal("spec.network.devices[0].addressesFromPools[0]"), "the pool reference field must be reported")

				return
			}

			Expect(errs).To(BeEmpty(), "a resolvable pool reference must not report errors")
			Expect(converted.Devices[0].AddressesFromPools[0].Resource).To(Equal(resource), "the pool resource must be mapped from the CAPV kind")
		},
			Entry("namespaced pool", "ipam.cluster.x-k8s.io", "InClusterIPPool", "inclusterippools"),
			Entry("global pool", "ipam.cluster.x-k8s.io", "GlobalInClusterIPPool", "globalinclusterippools"),
			Entry("unknown group", "custom.io", "InClusterIPPool", ""),
			Entry("unknown kind", "ipam.cluster.x-k8s.io", "CustomPool", ""),
			Entry("missing group", "", "InClusterIPPool", ""),
		)
	})

	Describe("vSphere explicit defaults", func() {
		DescribeTable("should compare supported round-trip specs independently", func(mode vspherev1.CloneMode, powerOffMode vspherev1.VirtualMachinePowerOpMode, addresses []string, pools []corev1.TypedLocalObjectReference) {
			machine := &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "openshift-cluster-api"}, Spec: clusterv1.MachineSpec{ClusterName: "test-cluster", Bootstrap: clusterv1.Bootstrap{DataSecretName: ptr.To("worker-user-data")}}}
			vm := &vspherev1.VSphereMachine{Spec: vspherev1.VSphereMachineSpec{VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{Template: "worker-template", Server: "vcenter.example.com", Datacenter: "dc", CloneMode: mode, Network: vspherev1.NetworkSpec{Devices: []vspherev1.NetworkDeviceSpec{{NetworkName: "worker-network", DHCP4: len(addresses) == 0 && len(pools) == 0, IPAddrs: addresses, AddressesFromPools: pools}}}}, PowerOffMode: powerOffMode}}
			original := vm.DeepCopy()
			converted, warnings, err := FromMachineAndVSphereMachineAndVSphereCluster(machine, vm, &vspherev1.VSphereCluster{}).ToMachine()
			Expect(err).NotTo(HaveOccurred(), "the Machine must convert to Machine API")
			Expect(warnings).To(BeEmpty(), "the Machine conversion must not warn")

			_, object, warnings, err := mapi2capi.FromVSphereMachineAndInfra(converted, &configv1.Infrastructure{Status: configv1.InfrastructureStatus{InfrastructureName: "test-cluster"}}).ToMachineAndInfrastructureMachine()
			Expect(err).NotTo(HaveOccurred(), "the Machine must convert back to Cluster API")
			Expect(warnings).To(BeEmpty(), "the reverse conversion must not warn")

			expected := original.DeepCopy()
			expected.Spec.PowerOffMode = vspherev1.VirtualMachinePowerOpModeHard
			Expect(object).To(HaveField("Spec", Equal(expected.Spec)), "the supported spec must survive the round trip")
			Expect(vm).To(Equal(original), "conversion must not mutate the source VSphereMachine")

			machineSet := &clusterv1.MachineSet{ObjectMeta: machine.ObjectMeta, Spec: clusterv1.MachineSetSpec{Template: clusterv1.MachineTemplateSpec{Spec: machine.Spec}}}
			template := &vspherev1.VSphereMachineTemplate{Spec: vspherev1.VSphereMachineTemplateSpec{Template: vspherev1.VSphereMachineTemplateResource{Spec: original.Spec}}}
			originalTemplate := template.DeepCopy()
			convertedSet, warnings, err := FromMachineSetAndVSphereMachineTemplateAndVSphereCluster(machineSet, template, &vspherev1.VSphereCluster{}).ToMachineSet()
			Expect(err).NotTo(HaveOccurred(), "the MachineSet must convert to Machine API")
			Expect(warnings).To(BeEmpty(), "the MachineSet conversion must not warn")
			_, returnedTemplate, warnings, err := mapi2capi.FromVSphereMachineSetAndInfra(convertedSet, &configv1.Infrastructure{Status: configv1.InfrastructureStatus{InfrastructureName: "test-cluster"}}).ToMachineSetAndMachineTemplate()
			Expect(err).NotTo(HaveOccurred(), "the MachineSet must convert back to Cluster API")
			Expect(warnings).To(BeEmpty(), "the reverse MachineSet conversion must not warn")
			Expect(returnedTemplate).To(HaveField("Spec.Template.Spec", Equal(expected.Spec)), "the supported template spec must survive the round trip")
			Expect(template).To(Equal(originalTemplate), "conversion must not mutate the source VSphereMachineTemplate")

			By("Keeping the Machine API omitted-clone-mode default as explicit fullClone")

			var providerSpec mapiv1beta1.VSphereMachineProviderSpec
			Expect(json.Unmarshal(converted.Spec.ProviderSpec.Value.Raw, &providerSpec)).To(Succeed(), "the converted provider spec must decode")
			providerSpec.CloneMode = ""
			converted.Spec.ProviderSpec.Value.Raw, err = json.Marshal(providerSpec)
			Expect(err).NotTo(HaveOccurred(), "the trimmed provider spec must encode")
			_, defaulted, _, err := mapi2capi.FromVSphereMachineAndInfra(converted, &configv1.Infrastructure{Status: configv1.InfrastructureStatus{InfrastructureName: "test-cluster"}}).ToMachineAndInfrastructureMachine()
			Expect(err).NotTo(HaveOccurred(), "an omitted clone mode must still convert")
			Expect(defaulted).To(HaveField("Spec.CloneMode", Equal(vspherev1.FullClone)), "an omitted clone mode must default to fullClone")
		},
			Entry("full clone with omitted power-off mode and DHCP enabled", vspherev1.FullClone, vspherev1.VirtualMachinePowerOpMode(""), []string(nil), []corev1.TypedLocalObjectReference(nil)),
			Entry("linked clone with hard power-off and static address", vspherev1.LinkedClone, vspherev1.VirtualMachinePowerOpModeHard, []string{"192.0.2.10"}, []corev1.TypedLocalObjectReference(nil)),
			Entry("IPAM pool disables DHCP", vspherev1.FullClone, vspherev1.VirtualMachinePowerOpModeHard, []string(nil), []corev1.TypedLocalObjectReference{{APIGroup: ptr.To("ipam.cluster.x-k8s.io"), Kind: "InClusterIPPool", Name: "worker-pool"}}),
		)

		DescribeTable("should preserve gateway address families", func(gateway4, gateway6, expected string) {
			vm := &vspherev1.VSphereMachine{Spec: vspherev1.VSphereMachineSpec{VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{CloneMode: vspherev1.FullClone, Network: vspherev1.NetworkSpec{Devices: []vspherev1.NetworkDeviceSpec{{NetworkName: "net", Gateway4: gateway4, Gateway6: gateway6, IPAddrs: []string{"192.0.2.10/24", "2001:db8::10/64"}}}}}}}
			converted, _, err := FromMachineAndVSphereMachineAndVSphereCluster(&clusterv1.Machine{}, vm, &vspherev1.VSphereCluster{}).ToMachine()
			Expect(err).NotTo(HaveOccurred(), "single-family gateway must convert")

			var provider mapiv1beta1.VSphereMachineProviderSpec
			Expect(json.Unmarshal(converted.Spec.ProviderSpec.Value.Raw, &provider)).To(Succeed(), "failed to decode gateway provider spec")
			Expect(provider.Network.Devices[0].Gateway).To(Equal(expected), "Machine API gateway must be preserved")

			infra := &configv1.Infrastructure{Status: configv1.InfrastructureStatus{InfrastructureName: "test-cluster"}}
			_, returned, _, err := mapi2capi.FromVSphereMachineAndInfra(converted, infra).ToMachineAndInfrastructureMachine()
			Expect(err).NotTo(HaveOccurred(), "gateway must reverse-convert")
			Expect(returned).To(HaveField("Spec.Network.Devices", ConsistOf(SatisfyAll(HaveField("Gateway4", Equal(gateway4)), HaveField("Gateway6", Equal(gateway6))))), "gateway must retain its address family")
		},
			Entry("IPv4", "192.0.2.1", "", "192.0.2.1"),
			Entry("IPv6", "", "2001:db8::1", "2001:db8::1"),
			Entry("omitted", "", "", ""),
		)

		DescribeTable("should resolve the effective vSphere server", func(machineServer, clusterServer, expected string) {
			machine := &clusterv1.Machine{}
			vm := &vspherev1.VSphereMachine{Spec: vspherev1.VSphereMachineSpec{VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{CloneMode: vspherev1.FullClone, Server: machineServer, Network: vspherev1.NetworkSpec{Devices: []vspherev1.NetworkDeviceSpec{{NetworkName: "net", DHCP4: true}}}}}}
			cluster := &vspherev1.VSphereCluster{Spec: vspherev1.VSphereClusterSpec{Server: clusterServer}}
			converted, _, err := FromMachineAndVSphereMachineAndVSphereCluster(machine, vm, cluster).ToMachine()
			Expect(err).NotTo(HaveOccurred(), "failed to convert Machine with server %q", machineServer)

			var provider mapiv1beta1.VSphereMachineProviderSpec
			Expect(json.Unmarshal(converted.Spec.ProviderSpec.Value.Raw, &provider)).To(Succeed(), "failed to decode Machine provider spec")
			Expect(provider.Workspace).NotTo(BeNil(), "effective Machine server requires a workspace")
			Expect(provider.Workspace.Server).To(Equal(expected), "Machine workspace must use effective server")

			template := &vspherev1.VSphereMachineTemplate{Spec: vspherev1.VSphereMachineTemplateSpec{Template: vspherev1.VSphereMachineTemplateResource{Spec: vm.Spec}}}
			convertedSet, _, err := FromMachineSetAndVSphereMachineTemplateAndVSphereCluster(&clusterv1.MachineSet{}, template, cluster).ToMachineSet()
			Expect(err).NotTo(HaveOccurred(), "failed to convert MachineSet with server %q", machineServer)

			var setProvider mapiv1beta1.VSphereMachineProviderSpec
			Expect(json.Unmarshal(convertedSet.Spec.Template.Spec.ProviderSpec.Value.Raw, &setProvider)).To(Succeed(), "failed to decode MachineSet provider spec")
			Expect(setProvider.Workspace).NotTo(BeNil(), "effective MachineSet server requires a workspace")
			Expect(setProvider.Workspace.Server).To(Equal(expected), "MachineSet workspace must use effective server")
		},
			Entry("cluster fallback", "", "cluster.example.com", "cluster.example.com"),
			Entry("explicit Machine server wins", "machine.example.com", "cluster.example.com", "machine.example.com"),
			Entry("explicit Machine server without cluster server", "machine.example.com", "", "machine.example.com"),
		)

		DescribeTable("should preserve failure domains without invalid labels", func(failureDomain string, staleAnnotation bool) {
			machine := &clusterv1.Machine{Spec: clusterv1.MachineSpec{FailureDomain: failureDomain}}
			if staleAnnotation {
				machine.Annotations = map[string]string{"machine.openshift.io/vsphere-failure-domain": "old-zone", "keep": "value"}
				machine.Labels = map[string]string{"machine.openshift.io/zone": "old-zone", "keep": "value"}
			}

			vm := &vspherev1.VSphereMachine{Spec: vspherev1.VSphereMachineSpec{VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{CloneMode: vspherev1.FullClone, Network: vspherev1.NetworkSpec{Devices: []vspherev1.NetworkDeviceSpec{{NetworkName: "net", DHCP4: true}}}}}}
			cluster := &vspherev1.VSphereCluster{}
			infra := &configv1.Infrastructure{Status: configv1.InfrastructureStatus{InfrastructureName: "test-cluster"}}

			converted, _, err := FromMachineAndVSphereMachineAndVSphereCluster(machine, vm, cluster).ToMachine()
			Expect(err).NotTo(HaveOccurred(), "failed to convert failure domain %q", failureDomain)
			Expect(validation.IsValidLabelValue(converted.Labels["machine.openshift.io/zone"])).To(BeEmpty(), "zone label must be valid")
			Expect(converted.Spec.Annotations).NotTo(HaveKey("machine.openshift.io/vsphere-failure-domain"), "reserved placement metadata must not leak into embedded Machine spec")

			if staleAnnotation {
				Expect(converted.Annotations).To(HaveKeyWithValue("keep", "value"), "unrelated source annotations must survive conversion")
				Expect(machine.Annotations).To(HaveKeyWithValue("machine.openshift.io/vsphere-failure-domain", "old-zone"), "conversion must not mutate source annotations")
				Expect(converted.Labels).To(HaveKeyWithValue("machine.openshift.io/zone", "old-zone"), "selector-bound zone label must survive conversion")
				Expect(converted.Annotations).To(HaveKeyWithValue("machine.openshift.io/vsphere-failure-domain", failureDomain), "placement must travel in the annotation, including an explicit empty value")
			}

			if !staleAnnotation && len(validation.IsValidLabelValue(failureDomain)) == 0 {
				Expect(converted.Annotations).NotTo(HaveKey("machine.openshift.io/vsphere-failure-domain"), "label-compatible or empty domains must not retain an annotation override")
			}

			returned, _, _, err := mapi2capi.FromVSphereMachineAndInfra(converted, infra).ToMachineAndInfrastructureMachine()
			Expect(err).NotTo(HaveOccurred(), "failed to reverse-convert failure domain %q", failureDomain)
			Expect(returned.Spec.FailureDomain).To(Equal(failureDomain), "Machine failure domain must survive conversion")

			machineSet := &clusterv1.MachineSet{Spec: clusterv1.MachineSetSpec{Template: clusterv1.MachineTemplateSpec{Spec: machine.Spec}}}
			machineSet.Spec.Template.ObjectMeta.Annotations = machine.Annotations //nolint:staticcheck // ObjectMeta is a field, not embedded
			machineSet.Spec.Template.ObjectMeta.Labels = machine.Labels           //nolint:staticcheck // ObjectMeta is a field, not embedded
			template := &vspherev1.VSphereMachineTemplate{Spec: vspherev1.VSphereMachineTemplateSpec{Template: vspherev1.VSphereMachineTemplateResource{Spec: vm.Spec}}}
			convertedSet, _, err := FromMachineSetAndVSphereMachineTemplateAndVSphereCluster(machineSet, template, cluster).ToMachineSet()
			Expect(err).NotTo(HaveOccurred(), "failed to convert MachineSet failure domain %q", failureDomain)
			Expect(validation.IsValidLabelValue(convertedSet.Spec.Template.Labels["machine.openshift.io/zone"])).To(BeEmpty(), "template zone label must be valid")
			Expect(convertedSet.Spec.Template.Spec.Annotations).NotTo(HaveKey("machine.openshift.io/vsphere-failure-domain"), "reserved placement metadata must not leak into embedded template spec")
			returnedSet, _, _, err := mapi2capi.FromVSphereMachineSetAndInfra(convertedSet, infra).ToMachineSetAndMachineTemplate()
			Expect(err).NotTo(HaveOccurred(), "failed to reverse-convert MachineSet failure domain %q", failureDomain)
			Expect(returnedSet.Spec.Template.Spec.FailureDomain).To(Equal(failureDomain), "MachineSet failure domain must survive conversion")
		},
			Entry("empty", "", false),
			Entry("label-compatible", "zone-1", false),
			Entry("maximum label length", strings.Repeat("z", 63), false),
			Entry("longer than a label", strings.Repeat("z", 64), false),
			Entry("maximum failure-domain length", strings.Repeat("z", 256), false),
			Entry("non-label characters", "zone/east", false),
			Entry("stale annotation with empty domain", "", true),
			Entry("stale annotation with label-compatible domain", "zone-1", true),
			Entry("stale annotation with annotation-backed domain", strings.Repeat("z", 64), true),
		)

		DescribeTable("should preserve selector identity separately from placement", func(failureDomain string, expression bool) {
			machineSet := &clusterv1.MachineSet{Spec: clusterv1.MachineSetSpec{
				Selector: metav1.LabelSelector{MatchLabels: map[string]string{"machine.openshift.io/zone": "old-zone"}},
				Template: clusterv1.MachineTemplateSpec{Spec: clusterv1.MachineSpec{FailureDomain: failureDomain}},
			}}

			machineSet.Spec.Template.Labels = map[string]string{"machine.openshift.io/zone": "old-zone"}
			if expression {
				machineSet.Spec.Selector = metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "machine.openshift.io/zone", Operator: metav1.LabelSelectorOpIn, Values: []string{"old-zone"}}}}
			}

			original := machineSet.DeepCopy()
			template := &vspherev1.VSphereMachineTemplate{Spec: vspherev1.VSphereMachineTemplateSpec{Template: vspherev1.VSphereMachineTemplateResource{Spec: vspherev1.VSphereMachineSpec{
				VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{CloneMode: vspherev1.FullClone, Network: vspherev1.NetworkSpec{Devices: []vspherev1.NetworkDeviceSpec{{NetworkName: "net", DHCP4: true}}}},
			}}}}
			converted, _, err := FromMachineSetAndVSphereMachineTemplateAndVSphereCluster(machineSet, template, &vspherev1.VSphereCluster{}).ToMachineSet()
			Expect(err).NotTo(HaveOccurred(), "failed to convert selector-bound MachineSet")
			selector, err := metav1.LabelSelectorAsSelector(&converted.Spec.Selector)
			Expect(err).NotTo(HaveOccurred(), "converted selector must remain valid")
			Expect(selector.Matches(labels.Set(converted.Spec.Template.Labels))).To(BeTrue(), "selector must match converted template labels")
			Expect(converted.Spec.Template.Annotations).To(HaveKeyWithValue("machine.openshift.io/vsphere-failure-domain", failureDomain), "annotation must carry authoritative placement, including explicit empty")
			returned, _, _, err := mapi2capi.FromVSphereMachineSetAndInfra(converted, &configv1.Infrastructure{Status: configv1.InfrastructureStatus{InfrastructureName: "test-cluster"}}).ToMachineSetAndMachineTemplate()
			Expect(err).NotTo(HaveOccurred(), "failed to reverse-convert selector-bound MachineSet")
			Expect(returned.Spec.Template.Spec.FailureDomain).To(Equal(failureDomain), "historical selector zone must not become placement")
			Expect(machineSet).To(Equal(original), "conversion must not mutate source selector or labels")
		},
			Entry("empty placement with MatchLabels", "", false),
			Entry("changed placement with MatchLabels", "new-zone", false),
			Entry("annotation placement with MatchLabels", "zone/east", false),
			Entry("empty placement with MatchExpressions", "", true),
			Entry("changed placement with MatchExpressions", "new-zone", true),
			Entry("annotation placement with MatchExpressions", "zone/east", true),
		)

		DescribeTable("should preserve the zone label of a Machine selected on by its MachineSet", func(failureDomain string) {
			machine := &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"machine.openshift.io/zone": "old-zone"}},
				Spec:       clusterv1.MachineSpec{FailureDomain: failureDomain},
			}
			vm := &vspherev1.VSphereMachine{Spec: vspherev1.VSphereMachineSpec{VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{CloneMode: vspherev1.FullClone, Network: vspherev1.NetworkSpec{Devices: []vspherev1.NetworkDeviceSpec{{NetworkName: "net", DHCP4: true}}}}}}

			converted, _, err := FromMachineAndVSphereMachineAndVSphereCluster(machine, vm, &vspherev1.VSphereCluster{}).ToMachine()
			Expect(err).NotTo(HaveOccurred(), "failed to convert child Machine with failure domain %q", failureDomain)
			Expect(converted.Labels).To(HaveKeyWithValue("machine.openshift.io/zone", "old-zone"), "child Machine must keep matching its parent selector")
			Expect(converted.Annotations).To(HaveKeyWithValue("machine.openshift.io/vsphere-failure-domain", failureDomain), "placement must travel in the annotation, including an explicit empty value")

			returned, _, _, err := mapi2capi.FromVSphereMachineAndInfra(converted, &configv1.Infrastructure{Status: configv1.InfrastructureStatus{InfrastructureName: "test-cluster"}}).ToMachineAndInfrastructureMachine()
			Expect(err).NotTo(HaveOccurred(), "failed to reverse-convert child Machine with failure domain %q", failureDomain)
			Expect(returned.Spec.FailureDomain).To(Equal(failureDomain), "historical selector zone must not become placement")
		},
			Entry("changed placement", "new-zone"),
			Entry("cleared placement", ""),
			Entry("annotation-backed placement", "zone/east"),
		)

		It("should reject omitted CAPV clone mode rather than guess snapshot availability", func() {
			_, _, err := FromMachineAndVSphereMachineAndVSphereCluster(&clusterv1.Machine{}, &vspherev1.VSphereMachine{}, &vspherev1.VSphereCluster{}).ToMachine()
			Expect(err).To(MatchError(ContainSubstring("cloneMode must be explicitly set")), "an omitted Machine clone mode must be rejected")
			_, _, err = FromMachineSetAndVSphereMachineTemplateAndVSphereCluster(&clusterv1.MachineSet{}, &vspherev1.VSphereMachineTemplate{}, &vspherev1.VSphereCluster{}).ToMachineSet()
			Expect(err).To(MatchError(ContainSubstring("cloneMode must be explicitly set")), "an omitted MachineSet clone mode must be rejected")
		})
	})
})
