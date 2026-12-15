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
package mapi2capi

import (
	"encoding/base64"
	"encoding/json"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/openshift/cluster-capi-operator/pkg/conversion/capi2mapi"
	"github.com/openshift/cluster-capi-operator/pkg/conversion/consts"
	"github.com/openshift/cluster-capi-operator/pkg/conversion/test/matchers"

	configv1 "github.com/openshift/api/config/v1"
	mapiv1beta1 "github.com/openshift/api/machine/v1beta1"
	machinebuilder "github.com/openshift/cluster-api-actuator-pkg/testutils/resourcebuilder/machine/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	vspherev1 "sigs.k8s.io/cluster-api-provider-vsphere/api/govmomi/v1beta1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

var _ = Describe("mapi2capi vSphere conversion", func() {
	var (
		vsphereBaseProviderSpec   = machinebuilder.VSphereProviderSpec()
		vsphereMAPIMachineBase    = machinebuilder.Machine().WithProviderSpecBuilder(vsphereBaseProviderSpec)
		vsphereMAPIMachineSetBase = machinebuilder.MachineSet().WithProviderSpecBuilder(vsphereBaseProviderSpec)

		infra = &configv1.Infrastructure{
			Spec:   configv1.InfrastructureSpec{},
			Status: configv1.InfrastructureStatus{InfrastructureName: "sample-cluster-name"},
		}
	)

	type vsphereMAPI2CAPIConversionInput struct {
		machineBuilder   machinebuilder.MachineBuilder
		infra            *configv1.Infrastructure
		expectedErrors   []string
		expectedWarnings []string
	}

	type vsphereMAPI2CAPIMachinesetConversionInput struct {
		machineSetBuilder machinebuilder.MachineSetBuilder
		infra             *configv1.Infrastructure
		expectedErrors    []string
		expectedWarnings  []string
	}

	var mustConvertVSphereProviderSpecToRawExtension = func(spec *mapiv1beta1.VSphereMachineProviderSpec) *runtime.RawExtension {
		if spec == nil {
			return &runtime.RawExtension{}
		}

		rawBytes, err := json.Marshal(spec)
		if err != nil {
			panic(fmt.Sprintf("unable to convert (marshal) test VSphereMachineProviderSpec to runtime.RawExtension: %v", err))
		}

		return &runtime.RawExtension{
			Raw: rawBytes,
		}
	}

	DescribeTable("should match CAPV datacenter defaults", func(workspace *mapiv1beta1.Workspace, expectedDatacenter string) {
		providerSpec := mapiv1beta1.ProviderSpec{
			Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
				Template:  "test-template",
				Workspace: workspace,
			}),
		}

		_, machine, _, err := FromVSphereMachineAndInfra(vsphereMAPIMachineBase.WithProviderSpec(providerSpec).Build(), infra).ToMachineAndInfrastructureMachine()
		Expect(err).NotTo(HaveOccurred(), "failed to convert vSphere Machine with workspace %+v", workspace)
		Expect(machine).To(HaveField("Spec.Datacenter", Equal(expectedDatacenter)), "Machine datacenter must match CAPV defaulting")

		_, template, _, err := FromVSphereMachineSetAndInfra(vsphereMAPIMachineSetBase.WithProviderSpec(providerSpec).Build(), infra).ToMachineSetAndMachineTemplate()
		Expect(err).NotTo(HaveOccurred(), "failed to convert vSphere MachineSet with workspace %+v", workspace)
		Expect(template).To(HaveField("Spec.Template.Spec.Datacenter", Equal(expectedDatacenter)), "MachineTemplate datacenter must match converted Machine")
	},
		Entry("when workspace is omitted", nil, "*"),
		Entry("when datacenter is omitted", &mapiv1beta1.Workspace{Server: "vcenter.example.com"}, "*"),
		Entry("when datacenter is explicit", &mapiv1beta1.Workspace{Datacenter: "dc1"}, "dc1"),
		Entry("when datacenter is already wildcard", &mapiv1beta1.Workspace{Datacenter: "*"}, "*"),
	)

	DescribeTable("should reject a folder that needs a datacenter", func(workspace *mapiv1beta1.Workspace, expectedErrors []string) {
		providerSpec := mapiv1beta1.ProviderSpec{
			Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
				Template:  "test-template",
				Workspace: workspace,
			}),
		}

		_, machine, _, err := FromVSphereMachineAndInfra(vsphereMAPIMachineBase.WithProviderSpec(providerSpec).Build(), infra).ToMachineAndInfrastructureMachine()
		if len(expectedErrors) == 0 {
			Expect(err).NotTo(HaveOccurred(), "a folder under an addressed datacenter must convert")
			Expect(machine).To(HaveField("Spec.Folder", Equal(workspace.Folder)), "the folder must survive conversion")

			return
		}

		Expect(err).To(MatchError(ContainSubstring(expectedErrors[0])), "a folder without a datacenter cannot be honored by the policy")
	},
		Entry("when datacenter is omitted", &mapiv1beta1.Workspace{Server: "vcenter.example.com", Folder: "//vm/folder-1"}, []string{"a folder requires a datacenter"}),
		Entry("when datacenter is present", &mapiv1beta1.Workspace{Datacenter: "dc1", Folder: "/dc1/vm/folder-1"}, nil),
	)

	It("should reject more network devices than Machine API allows", func() {
		devices := make([]mapiv1beta1.NetworkDeviceSpec, 11)
		for i := range devices {
			devices[i] = mapiv1beta1.NetworkDeviceSpec{NetworkName: fmt.Sprintf("net-%d", i)}
		}

		providerSpec := mapiv1beta1.ProviderSpec{
			Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
				Template:  "test-template",
				Workspace: &mapiv1beta1.Workspace{Datacenter: "dc1"},
				Network:   mapiv1beta1.NetworkSpec{Devices: devices},
			}),
		}

		_, _, _, err := FromVSphereMachineAndInfra(vsphereMAPIMachineBase.WithProviderSpec(providerSpec).Build(), infra).ToMachineAndInfrastructureMachine()
		Expect(err).To(MatchError(ContainSubstring("devices: Too many: 11: must have at most 10 items")), "the converted object would be denied by the shipped policy")
	})

	var _ = DescribeTable("mapi2capi VSphere convert MAPI Machine",
		func(in vsphereMAPI2CAPIConversionInput) {
			_, _, warns, err := FromVSphereMachineAndInfra(in.machineBuilder.Build(), in.infra).ToMachineAndInfrastructureMachine()
			Expect(err).To(matchers.ConsistOfMatchErrorSubstrings(in.expectedErrors), "should match expected errors while converting a VSphere MAPI Machine to CAPI")
			Expect(warns).To(matchers.ConsistOfSubstrings(in.expectedWarnings), "should match expected warnings while converting a VSphere MAPI Machine to CAPI")
		},

		// Base Case.
		Entry("With a Base configuration", vsphereMAPI2CAPIConversionInput{
			machineBuilder:   vsphereMAPIMachineBase,
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With tags", vsphereMAPI2CAPIConversionInput{
			machineBuilder: vsphereMAPIMachineBase.WithProviderSpecBuilder(
				vsphereBaseProviderSpec.WithTags([]string{
					"urn:vmomi:InventoryServiceTag:5736bf56-49f5-4667-b38c-b97e09dc9578:GLOBAL",
				}),
			),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With IP pool", vsphereMAPI2CAPIConversionInput{
			machineBuilder: vsphereMAPIMachineBase.WithProviderSpecBuilder(
				vsphereBaseProviderSpec.WithIPPool(),
			),
			infra:          infra,
			expectedErrors: []string{"unsupported IPAM group and resource"},
		}),

		// Error Cases.
		Entry("With empty infrastructure name", vsphereMAPI2CAPIConversionInput{
			machineBuilder: vsphereMAPIMachineBase,
			infra: &configv1.Infrastructure{
				Status: configv1.InfrastructureStatus{InfrastructureName: ""},
			},
			expectedErrors: []string{
				"infrastructure.status.infrastructureName: Invalid value: \"\": infrastructure cannot be nil and infrastructure.Status.InfrastructureName cannot be empty",
			},
			expectedWarnings: []string{},
		}),

		Entry("With unsupported provisioning mode in data disk", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template: "test-template",
					DataDisks: []mapiv1beta1.VSphereDisk{
						{
							Name:             "disk1",
							SizeGiB:          100,
							ProvisioningMode: "invalid-mode",
						},
					},
				}),
			}),
			infra: infra,
			expectedErrors: []string{
				"spec.providerSpec.value.dataDisks[0].provisioningMode: Invalid value: \"invalid-mode\": unsupported provisioning mode",
			},
			expectedWarnings: []string{},
		}),

		Entry("With an out-of-range data disk size", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template:  "test-template",
					DataDisks: []mapiv1beta1.VSphereDisk{{Name: "disk1", SizeGiB: -1}},
				}),
			}),
			infra: infra,
			expectedErrors: []string{
				"spec.providerSpec.value.dataDisks[0].sizeGiB: Invalid value: -1: data disk size must be between 1 and 16384 GiB",
			},
			expectedWarnings: []string{},
		}),

		Entry("With duplicate data disk names", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template:  "test-template",
					DataDisks: []mapiv1beta1.VSphereDisk{{Name: "disk1", SizeGiB: 100}, {Name: "disk1", SizeGiB: 200}},
				}),
			}),
			infra: infra,
			expectedErrors: []string{
				"spec.providerSpec.value.dataDisks[1].name: Invalid value: \"disk1\": data disk name duplicates dataDisks[0]",
			},
			expectedWarnings: []string{},
		}),

		// Data Disk Tests.
		Entry("With data disk - thin provisioning", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template: "test-template",
					DataDisks: []mapiv1beta1.VSphereDisk{
						{
							Name:             "disk1",
							SizeGiB:          100,
							ProvisioningMode: mapiv1beta1.ProvisioningModeThin,
						},
					},
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With data disk - thick provisioning", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template: "test-template",
					DataDisks: []mapiv1beta1.VSphereDisk{
						{
							Name:             "disk1",
							SizeGiB:          100,
							ProvisioningMode: mapiv1beta1.ProvisioningModeThick,
						},
					},
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With data disk - eagerly zeroed provisioning", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template: "test-template",
					DataDisks: []mapiv1beta1.VSphereDisk{
						{
							Name:             "disk1",
							SizeGiB:          100,
							ProvisioningMode: mapiv1beta1.ProvisioningModeEagerlyZeroed,
						},
					},
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With data disk - no provisioning mode specified", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template: "test-template",
					DataDisks: []mapiv1beta1.VSphereDisk{
						{
							Name:    "disk1",
							SizeGiB: 100,
						},
					},
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With multiple data disks", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template: "test-template",
					DataDisks: []mapiv1beta1.VSphereDisk{
						{Name: "disk1", SizeGiB: 100, ProvisioningMode: mapiv1beta1.ProvisioningModeThin},
						{Name: "disk2", SizeGiB: 200, ProvisioningMode: mapiv1beta1.ProvisioningModeThick},
						{Name: "disk3", SizeGiB: 50},
					},
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		// Clone Mode Tests.
		Entry("With full clone mode", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template:  "test-template",
					CloneMode: mapiv1beta1.FullClone,
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With linked clone mode", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template:  "test-template",
					CloneMode: mapiv1beta1.LinkedClone,
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With linked clone mode and snapshot", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template:  "test-template",
					CloneMode: mapiv1beta1.LinkedClone,
					Snapshot:  "snapshot-1",
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		// Workspace Tests.
		Entry("With workspace configuration", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template: "test-template",
					Workspace: &mapiv1beta1.Workspace{
						Server:       "vcenter.example.com",
						Datacenter:   "dc1",
						Folder:       "/vm/folder",
						Datastore:    "datastore1",
						ResourcePool: "pool1",
					},
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		// VM Configuration Tests.
		Entry("With custom VM configuration", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template:          "test-template",
					NumCPUs:           8,
					NumCoresPerSocket: 4,
					MemoryMiB:         16384,
					DiskGiB:           120,
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		// Secret Tests.
		Entry("With custom credentials secret", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template: "test-template",
					CredentialsSecret: &corev1.LocalObjectReference{
						Name: "custom-vsphere-credentials",
					},
				}),
			}),
			infra: infra,
			expectedErrors: []string{
				"spec.providerSpec.value.credentialsSecret: Invalid value: \"custom-vsphere-credentials\": credentialsSecret does not match the default of \"vsphere-cloud-credentials\", credentials must be configured at the cluster level",
			},
			expectedWarnings: []string{},
		}),

		Entry("With user data secret", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template: "test-template",
					UserDataSecret: &corev1.LocalObjectReference{
						Name: "worker-user-data",
					},
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		// Network Configuration Tests.
		Entry("With network devices", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template: "test-template",
					Network: mapiv1beta1.NetworkSpec{
						Devices: []mapiv1beta1.NetworkDeviceSpec{
							{NetworkName: "network1"},
						},
					},
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With multiple network devices", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template: "test-template",
					Network: mapiv1beta1.NetworkSpec{
						Devices: []mapiv1beta1.NetworkDeviceSpec{
							{NetworkName: "network1"},
							{NetworkName: "network2"},
						},
					},
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With AddressesFromPools (known IPAM)", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template: "test-template",
					Workspace: &mapiv1beta1.Workspace{
						Server:     "vcenter.example.com",
						Datacenter: "dc1",
					},
					Network: mapiv1beta1.NetworkSpec{
						Devices: []mapiv1beta1.NetworkDeviceSpec{
							{
								NetworkName: "network1",
								AddressesFromPools: []mapiv1beta1.AddressesFromPool{
									{
										Group:    "ipam.cluster.x-k8s.io",
										Resource: "inclusterippools",
										Name:     "test-pool",
									},
								},
							},
						},
					},
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With AddressesFromPools (unknown IPAM group)", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template: "test-template",
					Workspace: &mapiv1beta1.Workspace{
						Server:     "vcenter.example.com",
						Datacenter: "dc1",
					},
					Network: mapiv1beta1.NetworkSpec{
						Devices: []mapiv1beta1.NetworkDeviceSpec{
							{
								NetworkName: "network1",
								AddressesFromPools: []mapiv1beta1.AddressesFromPool{
									{
										Group:    "custom.ipam.io",
										Resource: "custompools",
										Name:     "my-pool",
									},
								},
							},
						},
					},
				}),
			}),
			infra:          infra,
			expectedErrors: []string{"unsupported IPAM group and resource"},
		}),

		// Comprehensive Test.
		Entry("With comprehensive configuration", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template:          "test-template",
					CloneMode:         mapiv1beta1.FullClone,
					Snapshot:          "snapshot-1",
					NumCPUs:           8,
					NumCoresPerSocket: 4,
					MemoryMiB:         16384,
					DiskGiB:           120,
					TagIDs: []string{
						"urn:vmomi:InventoryServiceTag:5736bf56-49f5-4667-b38c-b97e09dc9578:GLOBAL",
					},
					Workspace: &mapiv1beta1.Workspace{
						Server:       "vcenter.example.com",
						Datacenter:   "dc1",
						Folder:       "/vm/folder",
						Datastore:    "datastore1",
						ResourcePool: "pool1",
					},
					Network: mapiv1beta1.NetworkSpec{
						Devices: []mapiv1beta1.NetworkDeviceSpec{
							{NetworkName: "network1"},
						},
					},
					DataDisks: []mapiv1beta1.VSphereDisk{
						{Name: "disk1", SizeGiB: 100, ProvisioningMode: mapiv1beta1.ProvisioningModeThin},
					},
					UserDataSecret: &corev1.LocalObjectReference{
						Name: "worker-user-data",
					},
					CredentialsSecret: &corev1.LocalObjectReference{
						Name: "vsphere-cloud-credentials",
					},
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With VMGroup in workspace", vsphereMAPI2CAPIConversionInput{
			machineBuilder: machinebuilder.Machine().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template: "test-template",
					Workspace: &mapiv1beta1.Workspace{
						Server:     "vcenter.example.com",
						Datacenter: "dc1",
						VMGroup:    "vm-group-1",
					},
				}),
			}),
			infra: infra,
			expectedErrors: []string{
				"spec.providerSpec.value.workspace.vmGroup: Invalid value: \"vm-group-1\": vmGroup is not supported in Cluster API",
			},
			expectedWarnings: []string{},
		}),
	)

	It("should return an error for an unparseable MachineSet provider spec", func() {
		machineSet := vsphereMAPIMachineSetBase.WithProviderSpec(mapiv1beta1.ProviderSpec{
			Value: &runtime.RawExtension{Raw: []byte("{")},
		}).Build()

		machine, template, _, err := FromVSphereMachineSetAndInfra(machineSet, infra).ToMachineSetAndMachineTemplate()
		Expect(err).To(MatchError(ContainSubstring("error unmarshalling providerSpec")), "an unparseable provider spec must be reported")
		Expect(machine).To(BeNil(), "no Machine must be returned for an unparseable provider spec")
		Expect(template).To(BeNil(), "no MachineTemplate must be returned for an unparseable provider spec")
	})

	It("should not echo the provider spec in the parse error", func() {
		raw := []byte("server: vcenter.example.com\nfolder: /dc1/vm/secret-path\n\t")
		machineSet := vsphereMAPIMachineSetBase.WithProviderSpec(mapiv1beta1.ProviderSpec{
			Value: &runtime.RawExtension{Raw: raw},
		}).Build()

		_, _, _, err := FromVSphereMachineSetAndInfra(machineSet, infra).ToMachineSetAndMachineTemplate()
		Expect(err).To(MatchError(ContainSubstring("Invalid value: error unmarshalling providerSpec")), "the parse error must not carry the provider spec as the invalid value")
		Expect(err.Error()).NotTo(ContainSubstring("vcenter.example.com"), "the vCenter address must not reach the error message")
		Expect(err.Error()).NotTo(ContainSubstring(base64.StdEncoding.EncodeToString(raw)), "the encoded provider spec must not reach the error message")
	})

	It("should not echo the provider status in the parse error", func() {
		raw := []byte("instanceState: vcenter.example.com\n\t")

		_, err := VSphereProviderStatusFromRawExtension(&runtime.RawExtension{Raw: raw})
		Expect(err).To(HaveOccurred(), "an unparseable provider status must be reported")
		Expect(err).To(MatchError(ContainSubstring("error unmarshalling providerStatus")), "the parse failure must be reported")
		Expect(err.Error()).NotTo(ContainSubstring("vcenter.example.com"), "the provider status must not reach the error message")
	})

	It("should keep an empty zone selector label", func() {
		machineSet := vsphereMAPIMachineSetBase.
			WithMachineSetSpecSelector(metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key:      consts.MAPIMachineMetadataLabelZone,
				Operator: metav1.LabelSelectorOpIn,
				Values:   []string{""},
			}}}).
			WithMachineTemplateLabels(map[string]string{consts.MAPIMachineMetadataLabelZone: ""}).
			Build()

		capiMachineSet, _, _, err := FromVSphereMachineSetAndInfra(machineSet, infra).ToMachineSetAndMachineTemplate()
		Expect(err).NotTo(HaveOccurred(), "a MachineSet selecting an empty zone must convert")
		Expect(capiMachineSet.Spec.Template.Labels).To(HaveKeyWithValue(consts.MAPIMachineMetadataLabelZone, ""), "empty zone label must survive conversion")
		Expect(capiMachineSet.Validate()).To(BeEmpty(), "converted MachineSet must satisfy its selector/template contract")
	})

	It("should keep the zone label selected on by a MachineSet", func() {
		machine := vsphereMAPIMachineBase.
			WithLabel(consts.MAPIMachineMetadataLabelZone, "zone-1").
			WithOwnerReferences([]metav1.OwnerReference{{Kind: "MachineSet", APIVersion: mapiv1beta1.GroupVersion.String(), Name: "zone-1"}}).
			Build()

		capiMachine, capvMachine, _, err := FromVSphereMachineAndInfra(machine, infra).ToMachineAndInfrastructureMachine()
		Expect(err).NotTo(HaveOccurred(), "a MachineSet owned Machine must convert")
		Expect(capiMachine.Labels).To(HaveKeyWithValue(consts.MAPIMachineMetadataLabelZone, "zone-1"), "child must match a MachineSet selecting on the zone")
		Expect(capvMachine.GetLabels()).To(HaveKeyWithValue(consts.MAPIMachineMetadataLabelZone, "zone-1"), "infra machine mirrors the machine labels")
	})

	var _ = DescribeTable("mapi2capi VSphere convert MAPI MachineSet",
		func(in vsphereMAPI2CAPIMachinesetConversionInput) {
			_, _, warns, err := FromVSphereMachineSetAndInfra(in.machineSetBuilder.Build(), in.infra).ToMachineSetAndMachineTemplate()
			Expect(err).To(matchers.ConsistOfMatchErrorSubstrings(in.expectedErrors), "should match expected errors while converting a VSphere MAPI MachineSet to CAPI")
			Expect(warns).To(matchers.ConsistOfSubstrings(in.expectedWarnings), "should match expected warnings while converting a VSphere MAPI MachineSet to CAPI")
		},

		Entry("With a Base configuration", vsphereMAPI2CAPIMachinesetConversionInput{
			machineSetBuilder: vsphereMAPIMachineSetBase,
			infra:             infra,
			expectedErrors:    []string{},
			expectedWarnings:  []string{},
		}),

		Entry("With tags", vsphereMAPI2CAPIMachinesetConversionInput{
			machineSetBuilder: vsphereMAPIMachineSetBase.WithProviderSpecBuilder(
				vsphereBaseProviderSpec.WithTags([]string{
					"urn:vmomi:InventoryServiceTag:5736bf56-49f5-4667-b38c-b97e09dc9578:GLOBAL",
				}),
			),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With data disks", vsphereMAPI2CAPIMachinesetConversionInput{
			machineSetBuilder: machinebuilder.MachineSet().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template: "test-template",
					DataDisks: []mapiv1beta1.VSphereDisk{
						{Name: "disk1", SizeGiB: 100, ProvisioningMode: mapiv1beta1.ProvisioningModeThin},
					},
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With workspace configuration", vsphereMAPI2CAPIMachinesetConversionInput{
			machineSetBuilder: machinebuilder.MachineSet().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template: "test-template",
					Workspace: &mapiv1beta1.Workspace{
						Server:       "vcenter.example.com",
						Datacenter:   "dc1",
						Folder:       "/vm/folder",
						Datastore:    "datastore1",
						ResourcePool: "pool1",
					},
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With custom VM configuration", vsphereMAPI2CAPIMachinesetConversionInput{
			machineSetBuilder: machinebuilder.MachineSet().WithProviderSpec(mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template:          "test-template",
					NumCPUs:           8,
					NumCoresPerSocket: 4,
					MemoryMiB:         16384,
					DiskGiB:           120,
				}),
			}),
			infra:            infra,
			expectedErrors:   []string{},
			expectedWarnings: []string{},
		}),

		Entry("With empty infrastructure name", vsphereMAPI2CAPIMachinesetConversionInput{
			machineSetBuilder: vsphereMAPIMachineSetBase,
			infra: &configv1.Infrastructure{
				Status: configv1.InfrastructureStatus{InfrastructureName: ""},
			},
			expectedErrors: []string{
				// Two errors: one from Machine conversion, one from MachineSet conversion
				"infrastructure.status.infrastructureName: Invalid value: \"\": infrastructure cannot be nil and infrastructure.Status.InfrastructureName cannot be empty",
				"infrastructure.status.infrastructureName: Invalid value: \"\": infrastructure cannot be nil and infrastructure.Status.InfrastructureName cannot be empty",
			},
			expectedWarnings: []string{},
		}),
	)

	It("should keep a zone selector expressed through matchLabels", func() {
		machineSet := vsphereMAPIMachineSetBase.
			WithMachineSetSpecSelector(metav1.LabelSelector{MatchLabels: map[string]string{consts.MAPIMachineMetadataLabelZone: "zone-1"}}).
			WithMachineTemplateLabels(map[string]string{consts.MAPIMachineMetadataLabelZone: "zone-1"}).
			Build()

		capiMachineSet, _, _, err := FromVSphereMachineSetAndInfra(machineSet, infra).ToMachineSetAndMachineTemplate()
		Expect(err).NotTo(HaveOccurred(), "a MachineSet selecting on the zone must convert")
		Expect(capiMachineSet.Spec.Selector.MatchLabels).To(HaveKeyWithValue(consts.MAPIMachineMetadataLabelZone, "zone-1"), "selector identity must survive conversion")
		Expect(capiMachineSet.Status.Selector).To(ContainSubstring(consts.MAPIMachineMetadataLabelZone), "status selector must match the spec selector")
		Expect(capiMachineSet.Validate()).To(BeEmpty(), "converted MachineSet must satisfy its selector/template contract")
	})

	It("should convert a Machine that matches the converted MachineSet selector", func() {
		machineSet := vsphereMAPIMachineSetBase.
			WithMachineSetSpecSelector(metav1.LabelSelector{MatchLabels: map[string]string{consts.MAPIMachineMetadataLabelZone: "zone-1"}}).
			WithMachineTemplateLabels(map[string]string{consts.MAPIMachineMetadataLabelZone: "zone-1"}).
			Build()
		machine := vsphereMAPIMachineBase.
			WithLabels(map[string]string{consts.MAPIMachineMetadataLabelZone: "zone-1"}).
			WithOwnerReferences([]metav1.OwnerReference{{Kind: "MachineSet", APIVersion: mapiv1beta1.GroupVersion.String(), Name: machineSet.Name}}).
			Build()

		capiMachineSet, _, _, err := FromVSphereMachineSetAndInfra(machineSet, infra).ToMachineSetAndMachineTemplate()
		Expect(err).NotTo(HaveOccurred(), "the MachineSet must convert")

		capiMachine, _, _, err := FromVSphereMachineAndInfra(machine, infra).ToMachineAndInfrastructureMachine()
		Expect(err).NotTo(HaveOccurred(), "the Machine must convert")

		selector, err := metav1.LabelSelectorAsSelector(&capiMachineSet.Spec.Selector)
		Expect(err).NotTo(HaveOccurred(), "the converted selector must remain valid")
		Expect(selector.Matches(labels.Set(capiMachine.Labels))).To(BeTrue(), "converted Machine must be selected by the converted MachineSet, or it is invisible to the Cluster API MachineSet controller")
	})

	It("should reject a node zone label that the MachineSet selector forbids", func() {
		machineSet := vsphereMAPIMachineSetBase.
			WithMachineSetSpecSelector(metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: consts.MAPIMachineMetadataLabelZone, Operator: metav1.LabelSelectorOpDoesNotExist}}}).
			Build()
		machineSet.Spec.Template.Spec.Labels = map[string]string{consts.MAPIMachineMetadataLabelZone: "zone-1"}

		_, _, _, err := FromVSphereMachineSetAndInfra(machineSet, infra).ToMachineSetAndMachineTemplate()
		Expect(err).To(MatchError(ContainSubstring("the zone label does not satisfy the MachineSet selector")), "a template zone label that the selector forbids must be rejected")
	})

	It("should reject a node zone label that conflicts with the MachineSet zone label", func() {
		machineSet := vsphereMAPIMachineSetBase.
			WithMachineSetSpecSelector(metav1.LabelSelector{MatchLabels: map[string]string{consts.MAPIMachineMetadataLabelZone: "zone-1"}}).
			WithMachineTemplateLabels(map[string]string{consts.MAPIMachineMetadataLabelZone: "zone-1"}).
			Build()
		machineSet.Spec.Template.Spec.Labels = map[string]string{consts.MAPIMachineMetadataLabelZone: "node-zone"}

		_, _, _, err := FromVSphereMachineSetAndInfra(machineSet, infra).ToMachineSetAndMachineTemplate()
		Expect(err).To(MatchError(ContainSubstring("the node zone label conflicts with the MachineSet zone label")), "a node zone label the conversion cannot carry must be rejected")
	})

	It("should convert an equal node label that the MachineSet selector accepts", func() {
		machineSet := vsphereMAPIMachineSetBase.
			WithMachineSetSpecSelector(metav1.LabelSelector{MatchLabels: map[string]string{"pool": "workers"}}).
			WithMachineTemplateLabels(map[string]string{"pool": "workers"}).
			Build()
		machineSet.Spec.Template.Spec.Labels = map[string]string{"pool": "workers"}

		capiMachineSet, _, _, err := FromVSphereMachineSetAndInfra(machineSet, infra).ToMachineSetAndMachineTemplate()
		Expect(err).NotTo(HaveOccurred(), "an equal node label must not be a conflict")
		Expect(capiMachineSet.Spec.Template.ObjectMeta.Labels).To(HaveKeyWithValue("pool", "workers"), "the selector identity must survive conversion")
	})

	It("should reject a node label that the MachineSet selector forbids", func() {
		machineSet := vsphereMAPIMachineSetBase.
			WithMachineSetSpecSelector(metav1.LabelSelector{MatchLabels: map[string]string{"pool": "workers"}}).
			WithMachineTemplateLabels(map[string]string{"pool": "workers"}).
			Build()
		machineSet.Spec.Template.Spec.Labels = map[string]string{"pool": "infra"}

		_, _, _, err := FromVSphereMachineSetAndInfra(machineSet, infra).ToMachineSetAndMachineTemplate()
		Expect(err).To(MatchError(ContainSubstring("the label does not satisfy the MachineSet selector")), "a node label the selector forbids must be rejected")
	})

	It("should reject a Machine node zone label that conflicts with its zone label", func() {
		machine := vsphereMAPIMachineBase.
			WithLabels(map[string]string{consts.MAPIMachineMetadataLabelZone: "zone-1"}).
			WithOwnerReferences([]metav1.OwnerReference{{Kind: "MachineSet", APIVersion: mapiv1beta1.GroupVersion.String(), Name: "zone-1"}}).
			Build()
		machine.Spec.Labels = map[string]string{consts.MAPIMachineMetadataLabelZone: "node-zone"}

		_, _, _, err := FromVSphereMachineAndInfra(machine, infra).ToMachineAndInfrastructureMachine()
		Expect(err).To(MatchError(ContainSubstring("the node zone label conflicts with the Machine zone label")), "a node zone label the conversion cannot carry must be rejected")
	})

	Describe("vSphere IPAM mappings", func() {
		DescribeTable("should validate pool references", func(group, resource, kind string) {
			network := mapiv1beta1.NetworkSpec{Devices: []mapiv1beta1.NetworkDeviceSpec{{AddressesFromPools: []mapiv1beta1.AddressesFromPool{{Group: group, Resource: resource, Name: "pool"}}}}}

			converted, _, errs := convertVSphereNetworkSpecMAPIToCAPI(field.NewPath("spec", "network"), network)
			if kind == "" {
				Expect(errs).To(HaveLen(1), "an unresolvable pool reference must be rejected")
				Expect(errs[0].Field).To(Equal("spec.network.devices[0].addressesFromPools[0]"), "the pool reference field must be reported")

				return
			}

			Expect(errs).To(BeEmpty(), "a resolvable pool reference must not report errors")
			Expect(converted.Devices[0].AddressesFromPools[0].Kind).To(Equal(kind), "the CAPV pool kind must be mapped from the Machine API resource")
		},
			Entry("namespaced pool", "ipam.cluster.x-k8s.io", "inclusterippools", "InClusterIPPool"),
			Entry("global pool", "ipam.cluster.x-k8s.io", "globalinclusterippools", "GlobalInClusterIPPool"),
			Entry("unknown group", "custom.io", "inclusterippools", ""),
			Entry("unknown resource", "ipam.cluster.x-k8s.io", "custompools", ""),
			Entry("missing group", "", "inclusterippools", ""),
		)
	})

	Describe("vSphere provisioning readiness", func() {
		DescribeTable("should derive readiness independently of power and early creation success", func(phase *string, powerState string, expected bool) {
			providerStatus := mapiv1beta1.VSphereMachineProviderStatus{InstanceState: ptr.To(powerState), Conditions: []metav1.Condition{{Type: string(mapiv1beta1.MachineCreation), Status: metav1.ConditionTrue, Reason: mapiv1beta1.MachineCreationSucceededConditionReason}}}
			raw, err := json.Marshal(providerStatus)
			Expect(err).NotTo(HaveOccurred(), "the provider status must encode")

			machine := &mapiv1beta1.Machine{Status: mapiv1beta1.MachineStatus{Phase: phase, ProviderStatus: &runtime.RawExtension{Raw: raw}}}
			status, errs := convertMAPIMachineStatusToVSphereMachineStatus(machine)
			Expect(errs).To(BeEmpty(), "the Machine status must convert")
			Expect(status.Ready).To(Equal(expected), "readiness must follow the Machine phase, not the power state")
		},
			Entry("running powered-on Machine", ptr.To(mapiv1beta1.PhaseRunning), "poweredOn", true),
			Entry("provisioned powered-off Machine", ptr.To(mapiv1beta1.PhaseProvisioned), "poweredOff", true),
			Entry("deleting provisioned phase follows the core CAPI rule", ptr.To(mapiv1beta1.PhaseDeleting), "poweredOff", true),
			Entry("asynchronous provisioning is not complete despite creation success", ptr.To(mapiv1beta1.PhaseProvisioning), "poweredOn", false),
			Entry("phase overrides stale synthetic ready", ptr.To(mapiv1beta1.PhaseProvisioning), "ready", false),
			Entry("failed Machine", ptr.To(mapiv1beta1.PhaseFailed), "poweredOn", false),
			Entry("phase-less provisioning follows creation success, not power", (*string)(nil), "poweredOff", true),
			Entry("legacy synthetic bridge without phase", (*string)(nil), "ready", true),
		)

		DescribeTable("should use synthetic readiness only when the creation condition is absent", func(creationStatus metav1.ConditionStatus, expected bool) {
			providerStatus := mapiv1beta1.VSphereMachineProviderStatus{
				InstanceState: ptr.To(consts.VSphereInstanceStateReady),
			}
			if creationStatus != "" {
				providerStatus.Conditions = []metav1.Condition{{Type: string(mapiv1beta1.MachineCreation), Status: creationStatus}}
			}

			raw, err := json.Marshal(providerStatus)
			Expect(err).NotTo(HaveOccurred(), "the provider status must encode")

			machine := &mapiv1beta1.Machine{Status: mapiv1beta1.MachineStatus{ProviderStatus: &runtime.RawExtension{Raw: raw}}}
			status, errs := convertMAPIMachineStatusToVSphereMachineStatus(machine)
			Expect(errs).To(BeEmpty(), "the Machine status must convert")
			Expect(status.Ready).To(Equal(expected), "readiness must use the creation condition when present and the legacy sentinel otherwise")
		},
			Entry("legacy synthetic bridge without phase or creation condition", metav1.ConditionStatus(""), true),
			Entry("successful creation condition is ready", metav1.ConditionTrue, true),
			Entry("failed creation condition is not ready", metav1.ConditionFalse, false),
			Entry("unknown creation condition is not ready", metav1.ConditionUnknown, false),
		)

		It("should treat an empty phase as an absent phase when deriving readiness", func() {
			providerStatus := mapiv1beta1.VSphereMachineProviderStatus{
				InstanceState: ptr.To("poweredOff"),
				Conditions:    []metav1.Condition{{Type: string(mapiv1beta1.MachineCreation), Status: metav1.ConditionTrue}},
			}

			raw, err := json.Marshal(providerStatus)
			Expect(err).NotTo(HaveOccurred(), "the provider status must encode")

			machine := &mapiv1beta1.Machine{Status: mapiv1beta1.MachineStatus{Phase: ptr.To(""), ProviderStatus: &runtime.RawExtension{Raw: raw}}}
			status, errs := convertMAPIMachineStatusToVSphereMachineStatus(machine)
			Expect(errs).To(BeEmpty(), "the Machine status must convert")
			Expect(status.Ready).To(BeTrue(), "an empty phase is absent, so the creation condition decides readiness")
		})

		DescribeTable("should warn when the workspace server is not the vCenter of the cluster identity", func(configuredServer string, expectWarning bool) {
			providerSpec := mapiv1beta1.ProviderSpec{
				Value: mustConvertVSphereProviderSpecToRawExtension(&mapiv1beta1.VSphereMachineProviderSpec{
					Template:  "test-template",
					Workspace: &mapiv1beta1.Workspace{Server: "vc-a.example.com", Datacenter: "dc1"},
				}),
			}

			clusterInfra := &configv1.Infrastructure{
				Spec: configv1.InfrastructureSpec{PlatformSpec: configv1.PlatformSpec{VSphere: &configv1.VSpherePlatformSpec{
					VCenters: []configv1.VSpherePlatformVCenterSpec{{Server: configuredServer}},
				}}},
				Status: configv1.InfrastructureStatus{InfrastructureName: "sample-cluster-name"},
			}

			_, _, warns, err := FromVSphereMachineAndInfra(vsphereMAPIMachineBase.WithProviderSpec(providerSpec).Build(), clusterInfra).ToMachineAndInfrastructureMachine()
			Expect(err).NotTo(HaveOccurred(), "the Machine must convert")

			if expectWarning {
				Expect(warns).To(HaveLen(1), "a workspace outside the configured vCenter must warn")
				Expect(warns[0]).To(ContainSubstring("the workspace server is not the vCenter"), "the warning must describe the mismatch")
				Expect(warns[0]).NotTo(ContainSubstring("vc-a.example.com"), "the warning must not expose the configured vCenter")
				Expect(warns[0]).NotTo(ContainSubstring("vc-b.example.com"), "the warning must not expose the workspace server")

				return
			}

			Expect(warns).To(BeEmpty(), "a workspace on the configured vCenter must not warn")
		},
			Entry("workspace server differs from the configured vCenter", "vc-b.example.com", true),
			Entry("workspace server matches the configured vCenter", "vc-a.example.com", false),
		)

		It("should not treat a power observation as provisioning evidence", func() {
			providerStatus := mapiv1beta1.VSphereMachineProviderStatus{InstanceState: ptr.To("poweredOn")}
			raw, err := json.Marshal(providerStatus)
			Expect(err).NotTo(HaveOccurred(), "the provider status must encode")

			machine := &mapiv1beta1.Machine{Status: mapiv1beta1.MachineStatus{ProviderStatus: &runtime.RawExtension{Raw: raw}}}
			status, errs := convertMAPIMachineStatusToVSphereMachineStatus(machine)
			Expect(errs).To(BeEmpty(), "the Machine status must convert")
			Expect(status.Ready).To(BeFalse(), "a running instance without creation evidence is not provisioned")
		})
	})

	Describe("vSphere status bridge characterization", func() {
		infra := &configv1.Infrastructure{Status: configv1.InfrastructureStatus{InfrastructureName: "test-cluster"}}
		infraCluster := &vspherev1.VSphereCluster{Spec: vspherev1.VSphereClusterSpec{Server: "vcenter.example.com"}}

		DescribeTable("should round-trip the existing synthetic readiness bridge", func(ready bool, observedState, instanceState string) {
			machine := &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "openshift-cluster-api", Annotations: map[string]string{consts.MAPIMachineMetadataAnnotationInstanceState: observedState}},
				Spec:       clusterv1.MachineSpec{ClusterName: "test-cluster", Bootstrap: clusterv1.Bootstrap{DataSecretName: ptr.To("worker-user-data")}},
			}
			infraMachine := &vspherev1.VSphereMachine{
				Spec: vspherev1.VSphereMachineSpec{VirtualMachineCloneSpec: vspherev1.VirtualMachineCloneSpec{
					Template: "worker-template", Server: "vcenter.example.com", Datacenter: "dc", CloneMode: vspherev1.FullClone,
					Network: vspherev1.NetworkSpec{Devices: []vspherev1.NetworkDeviceSpec{{NetworkName: "net", DHCP4: true}}},
				}},
				Status: vspherev1.VSphereMachineStatus{Ready: ready},
			}
			originalMachine, originalInfraMachine := machine.DeepCopy(), infraMachine.DeepCopy()

			By("Converting CAPV readiness to the current synthetic Machine API state")

			converted, warnings, err := capi2mapi.FromMachineAndVSphereMachineAndVSphereCluster(machine, infraMachine, infraCluster).ToMachine()
			Expect(err).NotTo(HaveOccurred(), "the Machine must convert to Machine API")
			Expect(warnings).To(BeEmpty(), "the Machine conversion must not warn")

			providerStatus, err := VSphereProviderStatusFromRawExtension(converted.Status.ProviderStatus)
			Expect(err).NotTo(HaveOccurred(), "the converted provider status must decode")
			Expect(providerStatus.InstanceState).To(HaveValue(Equal(instanceState)), "readiness must map to the synthetic instance state")

			By("Converting back without using the shared fuzz comparison")

			_, returnedObject, warnings, err := FromVSphereMachineAndInfra(converted, infra).ToMachineAndInfrastructureMachine()
			Expect(err).NotTo(HaveOccurred(), "the Machine must convert back to Cluster API")
			Expect(warnings).To(BeEmpty(), "the reverse conversion must not warn")
			Expect(returnedObject).To(BeAssignableToTypeOf(&vspherev1.VSphereMachine{}), "the reverse conversion must return a VSphereMachine")
			Expect(returnedObject.(*vspherev1.VSphereMachine).Status.Ready).To(Equal(ready), "readiness must round-trip independently of the observed power state")
			Expect(machine).To(Equal(originalMachine), "conversion must not mutate the source Machine")
			Expect(infraMachine).To(Equal(originalInfraMachine), "conversion must not mutate the source VSphereMachine")
		},
			Entry("ready becomes ready and returns true", true, "", "ready"),
			Entry("not ready becomes empty state and returns false", false, "", ""),
			Entry("powered-off snapshot does not override ready", true, "poweredOff", "poweredOff"),
			Entry("powered-on snapshot does not imply ready", false, "poweredOn", "poweredOn"),
			Entry("suspended snapshot does not override ready", true, "suspended", "suspended"),
			Entry("unknown annotation retains the ready fallback", true, "unknown", "ready"),
		)

		DescribeTable("should preserve observed power state and provisioned readiness independently", func(powerState, annotationState, expectedState string) {
			status := mapiv1beta1.VSphereMachineProviderStatus{
				InstanceState: ptr.To(powerState),
				Conditions:    []metav1.Condition{{Type: string(mapiv1beta1.MachineCreation), Status: metav1.ConditionTrue, Reason: mapiv1beta1.MachineCreationSucceededConditionReason}},
			}
			raw, err := json.Marshal(status)
			Expect(err).NotTo(HaveOccurred(), "the provider status must encode")

			machine := machinebuilder.Machine().
				WithProviderSpecBuilder(machinebuilder.VSphereProviderSpec()).
				WithProviderID(ptr.To("vsphere://42100000-0000-0000-0000-000000000001")).
				WithPhase("Running").
				WithAddresses([]corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.0.2.10"}}).
				WithProviderStatus(runtime.RawExtension{Raw: raw}).Build()
			machine.Annotations = map[string]string{consts.MAPIMachineMetadataAnnotationInstanceState: annotationState}
			original := machine.DeepCopy()

			By("Deriving provisioning readiness from the Running phase, independently of power")

			coreMachine, infraObject, warnings, err := FromVSphereMachineAndInfra(machine, infra).ToMachineAndInfrastructureMachine()
			Expect(err).NotTo(HaveOccurred(), "the Machine must convert to Cluster API")
			Expect(warnings).To(BeEmpty(), "the Machine conversion must not warn")
			Expect(infraObject).To(BeAssignableToTypeOf(&vspherev1.VSphereMachine{}), "the conversion must return a VSphereMachine")

			infraMachine := infraObject.(*vspherev1.VSphereMachine)

			Expect(coreMachine.Annotations).To(HaveKeyWithValue(consts.MAPIMachineMetadataAnnotationInstanceState, expectedState), "the Machine must record the observed instance state")
			Expect(infraMachine.Annotations).To(HaveKeyWithValue(consts.MAPIMachineMetadataAnnotationInstanceState, expectedState), "the VSphereMachine must record the observed instance state")
			Expect(infraMachine.Status.Ready).To(BeTrue(), "a Running Machine must be ready regardless of power state")
			Expect(infraMachine.Status.Addresses).NotTo(BeEmpty(), "the VSphereMachine must carry the Machine addresses")

			By("Preserving both the power observation and creation-success condition")

			returned, warnings, err := capi2mapi.FromMachineAndVSphereMachineAndVSphereCluster(coreMachine, infraMachine, infraCluster).ToMachine()
			Expect(err).NotTo(HaveOccurred(), "the Machine must convert back to Machine API")
			Expect(warnings).To(BeEmpty(), "the reverse conversion must not warn")

			returnedStatus, err := VSphereProviderStatusFromRawExtension(returned.Status.ProviderStatus)
			Expect(err).NotTo(HaveOccurred(), "the returned provider status must decode")
			Expect(returnedStatus.InstanceState).To(HaveValue(Equal(expectedState)), "the power observation must survive the round trip")
			Expect(returned.Annotations).To(HaveKeyWithValue(consts.MAPIMachineMetadataAnnotationInstanceState, expectedState), "the instance state annotation must survive the round trip")
			Expect(returnedStatus.Conditions).To(ContainElement(SatisfyAll(
				HaveField("Type", Equal(string(mapiv1beta1.MachineCreation))),
				HaveField("Status", Equal(metav1.ConditionTrue)),
			)), "the creation success condition must survive the round trip")
			Expect(machine).To(Equal(original), "conversion must not mutate the source Machine")
		},
			Entry("powered-on Machine without annotation", "poweredOn", "", "poweredOn"),
			Entry("powered-off Machine without annotation", "poweredOff", "", "poweredOff"),
			Entry("suspended Machine without annotation", "suspended", "", "suspended"),
			Entry("matching annotation", "poweredOn", "poweredOn", "poweredOn"),
			Entry("provider status wins over conflicting annotation", "poweredOn", "poweredOff", "poweredOn"),
			Entry("annotation-only power observation", "", "poweredOff", "poweredOff"),
			Entry("synthetic readiness does not replace a power observation", "ready", "poweredOff", "poweredOff"),
		)
	})
})
