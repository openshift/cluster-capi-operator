/*
Copyright 2025 Red Hat, Inc.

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
package machinesetsync

import (
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	configv1 "github.com/openshift/api/config/v1"
	mapiv1beta1 "github.com/openshift/api/machine/v1beta1"
	"github.com/openshift/cluster-capi-operator/pkg/conversion/capi2mapi"
	"github.com/openshift/cluster-capi-operator/pkg/conversion/consts"
	"github.com/openshift/cluster-capi-operator/pkg/conversion/mapi2capi"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
	vspherev1 "sigs.k8s.io/cluster-api-provider-vsphere/api/govmomi/v1beta1"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

var _ = DescribeTable("should restore MachineSet labels without resurrecting vSphere zones", func(platform configv1.PlatformType, failureDomain, expectedZone string, selector metav1.LabelSelector) {
	existing := &mapiv1beta1.MachineSet{}
	existing.Spec.Selector = selector
	existing.Spec.Template.Labels = map[string]string{consts.MAPIMachineMetadataLabelZone: "zone-1", "keep": "template", "both": "shared"}
	existing.Spec.Template.Spec.Labels = map[string]string{consts.MAPIMachineMetadataLabelZone: "zone-1", "keep": "spec", "both": "shared"}
	original := existing.DeepCopy()
	source := &clusterv1.MachineSet{}
	source.Spec.Template.Spec.FailureDomain = failureDomain
	template := &vspherev1.VSphereMachineTemplate{}
	template.Spec.Template.Spec.CloneMode = vspherev1.FullClone
	template.Spec.Template.Spec.Network.Devices = []vspherev1.NetworkDeviceSpec{{NetworkName: "net", DHCP4: true}}
	converted, _, err := capi2mapi.FromMachineSetAndVSphereMachineTemplateAndVSphereCluster(source, template, &vspherev1.VSphereCluster{}).ToMachineSet()
	Expect(err).NotTo(HaveOccurred(), "failed to convert MachineSet failure domain %q", failureDomain)

	restoreMAPIFields(platform, existing, converted)

	Expect(converted.Spec.Template.Labels[consts.MAPIMachineMetadataLabelZone]).To(Equal(expectedZone), "template must reflect converted zone on %s", platform)
	Expect(converted.Spec.Template.Labels).To(HaveKeyWithValue("keep", "template"), "unrelated template labels must survive")
	Expect(converted.Spec.Template.Spec.Labels).To(HaveKeyWithValue("keep", "spec"), "unrelated spec labels must survive")
	Expect(existing).To(Equal(original), "restoring fields must not mutate existing MachineSet")

	parsed, err := metav1.LabelSelectorAsSelector(&converted.Spec.Selector)
	Expect(err).NotTo(HaveOccurred(), "restored selector must be valid")
	Expect(parsed.Matches(labels.Set(converted.Spec.Template.Labels))).To(BeTrue(), "immutable selector must still match template labels")

	if platform == configv1.VSpherePlatformType {
		Expect(converted.Spec.Template.Spec.Labels).NotTo(HaveKey(consts.MAPIMachineMetadataLabelZone), "obsolete spec zone must not be restored")

		infra := &configv1.Infrastructure{Status: configv1.InfrastructureStatus{InfrastructureName: "test-cluster"}}
		returned, _, _, err := mapi2capi.FromVSphereMachineSetAndInfra(converted, infra).ToMachineSetAndMachineTemplate()
		Expect(err).NotTo(HaveOccurred(), "failed to reverse-convert updated MachineSet")
		Expect(returned.Spec.Template.Spec.FailureDomain).To(Equal(failureDomain), "updated failure domain must survive controller metadata restoration")

		// The empty selector fixtures are not valid MachineSets, so only check the contract where a selector exists.
		if len(selector.MatchLabels)+len(selector.MatchExpressions) > 0 {
			Expect(returned.Validate()).To(BeEmpty(), "reverse-converted MachineSet must still satisfy its selector/template contract")
		}
	} else {
		Expect(converted.Spec.Template.Spec.Labels).To(HaveKeyWithValue(consts.MAPIMachineMetadataLabelZone, "zone-1"), "other platforms must keep existing restoration behavior")
	}
},
	Entry("vSphere zone removed", configv1.VSpherePlatformType, "", "", metav1.LabelSelector{}),
	Entry("vSphere zone changed", configv1.VSpherePlatformType, "zone-2", "zone-2", metav1.LabelSelector{}),
	Entry("vSphere zone moved to annotation", configv1.VSpherePlatformType, strings.Repeat("z", 64), "", metav1.LabelSelector{}),
	Entry("AWS labels preserved", configv1.AWSPlatformType, "", "zone-1", metav1.LabelSelector{}),
	Entry("OpenStack labels preserved", configv1.OpenStackPlatformType, "", "zone-1", metav1.LabelSelector{}),
	Entry("PowerVS labels preserved", configv1.PowerVSPlatformType, "", "zone-1", metav1.LabelSelector{}),
	Entry("selector zone retained when domain clears", configv1.VSpherePlatformType, "", "zone-1", metav1.LabelSelector{MatchLabels: map[string]string{"both": "shared", consts.MAPIMachineMetadataLabelZone: "zone-1"}}),
	Entry("selector zone retained when domain changes", configv1.VSpherePlatformType, "zone-2", "zone-1", metav1.LabelSelector{MatchLabels: map[string]string{"both": "shared", consts.MAPIMachineMetadataLabelZone: "zone-1"}}),
	Entry("selector zone retained with long domain", configv1.VSpherePlatformType, strings.Repeat("z", 64), "zone-1", metav1.LabelSelector{MatchLabels: map[string]string{"both": "shared", consts.MAPIMachineMetadataLabelZone: "zone-1"}}),
	Entry("expression selector zone retained", configv1.VSpherePlatformType, "", "zone-1", metav1.LabelSelector{
		MatchLabels:      map[string]string{"both": "shared"},
		MatchExpressions: []metav1.LabelSelectorRequirement{{Key: consts.MAPIMachineMetadataLabelZone, Operator: metav1.LabelSelectorOpIn, Values: []string{"zone-1"}}},
	}),
)

var _ = Describe("Unit tests for CAPIMachineSetStatusEqual", func() {
	now := metav1.Now()
	later := metav1.NewTime(now.Add(1 * time.Hour))

	type testInput struct {
		a           clusterv1.MachineSetStatus
		b           clusterv1.MachineSetStatus
		want        string
		wantChanges bool
	}

	DescribeTable("when comparing Cluster API MachineSets",
		func(tt testInput) {
			a := &clusterv1.MachineSet{
				Status: tt.a,
			}
			b := &clusterv1.MachineSet{
				Status: tt.b,
			}

			got, err := compareCAPIMachineSets(a, b)
			Expect(err).ToNot(HaveOccurred())

			Expect(got.HasChanges()).To(Equal(tt.wantChanges))

			if tt.wantChanges {
				Expect(got.String()).To(BeEquivalentTo(tt.want))
			}
		},
		Entry("no diff", testInput{
			a:           clusterv1.MachineSetStatus{},
			b:           clusterv1.MachineSetStatus{},
			want:        "",
			wantChanges: false,
		}),
		Entry("diff in ReadyReplicas", testInput{
			a: clusterv1.MachineSetStatus{
				ReadyReplicas: ptr.To[int32](3),
			},
			b: clusterv1.MachineSetStatus{
				ReadyReplicas: ptr.To[int32](5),
			},
			want:        ".[status].[readyReplicas]: 3 != 5",
			wantChanges: true,
		}),
		Entry("diff in AvailableReplicas", testInput{
			a: clusterv1.MachineSetStatus{
				AvailableReplicas: ptr.To[int32](2),
			},
			b: clusterv1.MachineSetStatus{
				AvailableReplicas: ptr.To[int32](4),
			},
			want:        ".[status].[availableReplicas]: 2 != 4",
			wantChanges: true,
		}),
		Entry("diff in ReadyReplicas and AvailableReplicas", testInput{
			a: clusterv1.MachineSetStatus{
				ReadyReplicas:     ptr.To[int32](3),
				AvailableReplicas: ptr.To[int32](2),
			},
			b: clusterv1.MachineSetStatus{
				ReadyReplicas:     ptr.To[int32](5),
				AvailableReplicas: ptr.To[int32](4),
			},
			want:        ".[status].[availableReplicas]: 2 != 4, .[status].[readyReplicas]: 3 != 5",
			wantChanges: true,
		}),
		Entry("same v1beta1 conditions", testInput{
			a: clusterv1.MachineSetStatus{
				Deprecated: &clusterv1.MachineSetDeprecatedStatus{
					V1Beta1: &clusterv1.MachineSetV1Beta1DeprecatedStatus{
						Conditions: []clusterv1.Condition{
							{
								Type:               clusterv1.ReadyCondition,
								Status:             corev1.ConditionTrue,
								LastTransitionTime: now,
							},
						},
					},
				},
			},
			b: clusterv1.MachineSetStatus{
				Deprecated: &clusterv1.MachineSetDeprecatedStatus{
					V1Beta1: &clusterv1.MachineSetV1Beta1DeprecatedStatus{
						Conditions: []clusterv1.Condition{
							{
								Type:               clusterv1.ReadyCondition,
								Status:             corev1.ConditionTrue,
								LastTransitionTime: now,
							},
						},
					},
				},
			},
			want:        "",
			wantChanges: false,
		}),
		Entry("changed v1beta1 condition Status", testInput{
			a: clusterv1.MachineSetStatus{
				Deprecated: &clusterv1.MachineSetDeprecatedStatus{
					V1Beta1: &clusterv1.MachineSetV1Beta1DeprecatedStatus{
						Conditions: []clusterv1.Condition{
							{
								Type:               clusterv1.ReadyCondition,
								Status:             corev1.ConditionTrue,
								LastTransitionTime: now,
							},
						},
					},
				},
			},
			b: clusterv1.MachineSetStatus{
				Deprecated: &clusterv1.MachineSetDeprecatedStatus{
					V1Beta1: &clusterv1.MachineSetV1Beta1DeprecatedStatus{
						Conditions: []clusterv1.Condition{
							{
								Type:               clusterv1.ReadyCondition,
								Status:             corev1.ConditionFalse,
								LastTransitionTime: now,
							},
						},
					},
				},
			},
			want:        ".[status].[deprecated].[v1beta1].[conditions].[type=Ready].[status]: True != False",
			wantChanges: true,
		}),
		Entry("v1beta1 condition LastTransitionTime ignored", testInput{
			a: clusterv1.MachineSetStatus{
				Deprecated: &clusterv1.MachineSetDeprecatedStatus{
					V1Beta1: &clusterv1.MachineSetV1Beta1DeprecatedStatus{
						Conditions: []clusterv1.Condition{
							{
								Type:               clusterv1.ReadyCondition,
								Status:             corev1.ConditionTrue,
								LastTransitionTime: now,
							},
						},
					},
				},
			},
			b: clusterv1.MachineSetStatus{
				Deprecated: &clusterv1.MachineSetDeprecatedStatus{
					V1Beta1: &clusterv1.MachineSetV1Beta1DeprecatedStatus{
						Conditions: []clusterv1.Condition{
							{
								Type:               clusterv1.ReadyCondition,
								Status:             corev1.ConditionTrue,
								LastTransitionTime: later,
							},
						},
					},
				},
			},
			want:        "",
			wantChanges: false,
		}),
		Entry("multiple v1beta1 conditions with one changed", testInput{
			a: clusterv1.MachineSetStatus{
				Deprecated: &clusterv1.MachineSetDeprecatedStatus{
					V1Beta1: &clusterv1.MachineSetV1Beta1DeprecatedStatus{
						Conditions: []clusterv1.Condition{
							{
								Type:               clusterv1.ReadyCondition,
								Status:             corev1.ConditionTrue,
								LastTransitionTime: now,
							},
							{
								Type:               clusterv1.MachinesReadyCondition,
								Status:             corev1.ConditionTrue,
								LastTransitionTime: now,
							},
						},
					},
				},
			},
			b: clusterv1.MachineSetStatus{
				Deprecated: &clusterv1.MachineSetDeprecatedStatus{
					V1Beta1: &clusterv1.MachineSetV1Beta1DeprecatedStatus{
						Conditions: []clusterv1.Condition{
							{
								Type:               clusterv1.ReadyCondition,
								Status:             corev1.ConditionTrue,
								LastTransitionTime: now,
							},
							{
								Type:               clusterv1.MachinesReadyCondition,
								Status:             corev1.ConditionFalse,
								LastTransitionTime: now,
							},
						},
					},
				},
			},
			want:        ".[status].[deprecated].[v1beta1].[conditions].[type=MachinesReady].[status]: True != False",
			wantChanges: true,
		}),
		Entry("same v1beta2 conditions", testInput{
			a: clusterv1.MachineSetStatus{
				Conditions: []metav1.Condition{
					{
						Type:               "Ready",
						Status:             metav1.ConditionTrue,
						LastTransitionTime: now,
						Reason:             "AllReady",
						Message:            "All machines are ready",
					},
				},
			},
			b: clusterv1.MachineSetStatus{
				Conditions: []metav1.Condition{
					{
						Type:               "Ready",
						Status:             metav1.ConditionTrue,
						LastTransitionTime: now,
						Reason:             "AllReady",
						Message:            "All machines are ready",
					},
				},
			},
			want:        "",
			wantChanges: false,
		}),
		Entry("changed v1beta2 condition Status", testInput{
			a: clusterv1.MachineSetStatus{
				Conditions: []metav1.Condition{
					{
						Type:               "Ready",
						Status:             metav1.ConditionTrue,
						LastTransitionTime: now,
					},
				},
			},
			b: clusterv1.MachineSetStatus{
				Conditions: []metav1.Condition{
					{
						Type:               "Ready",
						Status:             metav1.ConditionFalse,
						LastTransitionTime: now,
					},
				},
			},
			want:        ".[status].[conditions].[type=Ready].[status]: True != False",
			wantChanges: true,
		}),
		Entry("v1beta2 condition LastTransitionTime ignored", testInput{
			a: clusterv1.MachineSetStatus{
				Conditions: []metav1.Condition{
					{
						Type:               "Ready",
						Status:             metav1.ConditionTrue,
						LastTransitionTime: now,
						Reason:             "AllReady",
						Message:            "All machines are ready",
					},
				},
			},
			b: clusterv1.MachineSetStatus{
				Conditions: []metav1.Condition{
					{
						Type:               "Ready",
						Status:             metav1.ConditionTrue,
						LastTransitionTime: later,
						Reason:             "AllReady",
						Message:            "All machines are ready",
					},
				},
			},
			want:        "",
			wantChanges: false,
		}),
		Entry("multiple v1beta2 conditions with one changed", testInput{
			a: clusterv1.MachineSetStatus{
				Conditions: []metav1.Condition{
					{
						Type:               "Ready",
						Status:             metav1.ConditionTrue,
						LastTransitionTime: now,
					},
					{
						Type:               "Available",
						Status:             metav1.ConditionTrue,
						LastTransitionTime: now,
					},
				},
			},
			b: clusterv1.MachineSetStatus{
				Conditions: []metav1.Condition{
					{
						Type:               "Ready",
						Status:             metav1.ConditionTrue,
						LastTransitionTime: now,
					},
					{
						Type:               "Available",
						Status:             metav1.ConditionFalse,
						LastTransitionTime: now,
					},
				},
			},
			want:        ".[status].[conditions].[type=Available].[status]: True != False",
			wantChanges: true,
		}),
		Entry("Deprecated.v1beta1 nil vs non-nil", testInput{
			a: clusterv1.MachineSetStatus{
				Deprecated: nil,
				Replicas:   ptr.To[int32](3),
			},
			b: clusterv1.MachineSetStatus{
				Deprecated: &clusterv1.MachineSetDeprecatedStatus{
					V1Beta1: &clusterv1.MachineSetV1Beta1DeprecatedStatus{
						ReadyReplicas: 3,
					},
				},
				Replicas: ptr.To[int32](3),
			},
			want:        ".[status].[deprecated]: <does not have key> != [v1beta1:[availableReplicas:0 fullyLabeledReplicas:0 readyReplicas:3]]",
			wantChanges: true,
		}),
	)
})
