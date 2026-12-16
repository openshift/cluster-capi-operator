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
package infracluster

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	awsv1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest/komega"

	configv1 "github.com/openshift/api/config/v1"
	mapiv1 "github.com/openshift/api/machine/v1"
	mapiv1beta1 "github.com/openshift/api/machine/v1beta1"
	"github.com/openshift/cluster-api-actuator-pkg/testutils"
	awsv1resourcebuilder "github.com/openshift/cluster-api-actuator-pkg/testutils/resourcebuilder/cluster-api/infrastructure/aws/v1beta2"
	configv1resourcebuilder "github.com/openshift/cluster-api-actuator-pkg/testutils/resourcebuilder/config/v1"
	corev1resourcebuilder "github.com/openshift/cluster-api-actuator-pkg/testutils/resourcebuilder/core/v1"
	mapiv1resourcebuilder "github.com/openshift/cluster-api-actuator-pkg/testutils/resourcebuilder/machine/v1"
	mapiv1beta1resourcebuilder "github.com/openshift/cluster-api-actuator-pkg/testutils/resourcebuilder/machine/v1beta1"
	"github.com/openshift/cluster-capi-operator/pkg/controllers"
)

var _ = Describe("AWSCluster public subnet sync", func() {
	const (
		publicSubnetID         = "subnet-0ee6178f764350927"
		publicSubnetFilterName = "cluster-subnet-public-us-east-1a"
		publicSubnetFilterID   = "subnet-filter-resolved-aaaa"
		controlPlaneSubnetID   = "aws-subnet-12345678"
		controlPlaneSubnetName = "aws-subnet-12345678"
		trustedVPCID           = "vpc-trusted"
		ocpInfraName           = "test-aws-public-subnet-cluster"
	)

	var (
		mgrCtx        context.Context
		mgrCancel     context.CancelFunc
		mgrDone       chan struct{}
		capiNamespace *corev1.Namespace
		mapiNamespace *corev1.Namespace
		awsCluster    *awsv1.AWSCluster
		fakeEC2       *fakeEC2Client
	)

	BeforeEach(func() {
		ocpInfraAWS := configv1resourcebuilder.Infrastructure().AsAWS(ocpInfraName, awsTestRegion).Build()

		Expect(cl.Create(ctx, configv1resourcebuilder.ClusterOperator().WithName(controllers.ClusterOperatorName).Build())).To(Succeed(), "failed to create ClusterOperator")

		mapiNamespace = corev1resourcebuilder.Namespace().
			WithGenerateName("openshift-machine-api-").Build()
		Expect(cl.Create(ctx, mapiNamespace)).To(Succeed(), "failed to create Machine API namespace")

		capiNamespace = corev1resourcebuilder.Namespace().
			WithGenerateName("openshift-cluster-api-").Build()
		Expect(cl.Create(ctx, capiNamespace)).To(Succeed(), "failed to create Cluster API namespace")

		awsCluster = &awsv1.AWSCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      ocpInfraName,
				Namespace: capiNamespace.Name,
				Annotations: map[string]string{
					clusterv1.ManagedByAnnotation: managedByAnnotationValueClusterCAPIOperatorInfraClusterController,
				},
			},
		}
		Expect(cl.Create(ctx, awsCluster)).To(Succeed(), "failed to create AWSCluster")
		mustPatchAWSInfraClusterReadiness(awsCluster.DeepCopy(), true)

		// CPMS template omits subnet; AWS failure domains supply it (common OpenShift shape).
		machineTemplateBuilder := mapiv1resourcebuilder.OpenShiftMachineV1Beta1Template().
			WithProviderSpecBuilder(
				mapiv1beta1resourcebuilder.AWSProviderSpec().
					WithSubnet(mapiv1beta1.AWSResourceReference{}).
					WithLoadBalancers([]mapiv1beta1.LoadBalancerReference{
						{Name: ocpInfraName + "-int", Type: mapiv1beta1.NetworkLoadBalancerType},
					}),
			).
			WithFailureDomainsBuilder(
				mapiv1resourcebuilder.AWSFailureDomains().WithFailureDomainBuilders(
					mapiv1resourcebuilder.AWSFailureDomain().
						WithAvailabilityZone("us-east-1a").
						WithSubnet(mapiv1.AWSResourceReference{
							Type: mapiv1.AWSIDReferenceType,
							ID:   ptr.To(controlPlaneSubnetID),
						}),
				),
			)
		cpms := mapiv1resourcebuilder.ControlPlaneMachineSet().
			WithNamespace(mapiNamespace.Name).
			WithName("cluster").
			WithMachineTemplateBuilder(machineTemplateBuilder).
			Build()
		Expect(cl.Create(ctx, cpms)).To(Succeed(), "failed to create ControlPlaneMachineSet")

		fakeEC2 = &fakeEC2Client{
			subnets: []awsSubnetInfo{
				{
					ID:               controlPlaneSubnetID,
					VPCID:            trustedVPCID,
					AvailabilityZone: "us-east-1a",
					Tags:             map[string]string{"Name": controlPlaneSubnetName},
				},
				{
					ID:               publicSubnetID,
					VPCID:            trustedVPCID,
					AvailabilityZone: "us-east-1a",
					Tags:             map[string]string{"Name": "explicit-public-subnet"},
				},
				{
					ID:               publicSubnetFilterID,
					VPCID:            trustedVPCID,
					AvailabilityZone: "us-east-1a",
					Tags:             map[string]string{"Name": publicSubnetFilterName},
				},
			},
			routeTables: []awsRouteTable{
				{
					ID:        "rtb-public",
					SubnetIDs: []string{publicSubnetID, publicSubnetFilterID},
					Routes: []awsRoute{{
						DestinationCIDR: "0.0.0.0/0",
						GatewayID:       "igw-1234567890",
						State:           "active",
					}},
				},
				{
					ID:     "rtb-main",
					IsMain: true,
					Routes: []awsRoute{{
						DestinationCIDR: "0.0.0.0/0",
						GatewayID:       "nat-private",
						State:           "active",
					}},
				},
			},
		}

		mgrCtx, mgrCancel = context.WithCancel(context.Background())
		mgrDone = make(chan struct{})
		startManager(mgrCtx, mgrDone, ocpInfraAWS, capiNamespace.Name, mapiNamespace.Name, fakeEC2)
	})

	AfterEach(func() {
		// Teardown must survive a BeforeEach that failed before every handle was initialized:
		// stopManager is nil-safe and the namespace cleanups are skipped when their namespace
		// was never created, so cleanup of whatever was created still runs.
		stopManager(mgrCancel, mgrDone)
		testutils.CleanupResources(Default, ctx, cfg, cl, "", &configv1.ClusterOperator{})

		if capiNamespace != nil {
			testutils.CleanupResources(Default, ctx, cfg, cl, capiNamespace.Name, &awsv1.AWSCluster{}, &awsv1.AWSMachineTemplate{}, &corev1.Event{})
		}

		if mapiNamespace != nil {
			testutils.CleanupResources(Default, ctx, cfg, cl, mapiNamespace.Name, &mapiv1beta1.Machine{}, &mapiv1beta1.MachineSet{}, &mapiv1.ControlPlaneMachineSet{}, &corev1.Event{})
		}
	})

	Context("when a Machine API machineset requests publicIp with an explicit subnet ID", func() {
		BeforeEach(func() {
			machineSet := mapiv1beta1resourcebuilder.MachineSet().
				AsWorker().
				WithNamespace(mapiNamespace.Name).
				WithName("worker-public").
				WithProviderSpecBuilder(
					mapiv1beta1resourcebuilder.AWSProviderSpec().
						WithPublicIP(ptr.To(true)).
						WithSubnet(mapiv1beta1.AWSResourceReference{ID: ptr.To(publicSubnetID)}).
						WithLoadBalancers(nil),
				).
				Build()
			Expect(cl.Create(ctx, machineSet)).To(Succeed(), "failed to create publicIP MachineSet with subnet ID")
		})

		It("should add the verified public subnet to AWSCluster", func() {
			Eventually(komega.Object(awsCluster)).Should(HaveField(
				"Spec.NetworkSpec.Subnets",
				ContainElement(SatisfyAll(
					HaveField("ID", Equal(publicSubnetID)),
					HaveField("IsPublic", BeTrue()),
				)),
			), "AWSCluster should list the verified public subnet ID with isPublic=true")
		})
	})

	Context("when a Machine API machineset requests publicIp with subnet filters", func() {
		BeforeEach(func() {
			machineSet := mapiv1beta1resourcebuilder.MachineSet().
				AsWorker().
				WithNamespace(mapiNamespace.Name).
				WithName("worker-public-filter").
				WithProviderSpecBuilder(
					mapiv1beta1resourcebuilder.AWSProviderSpec().
						WithPublicIP(ptr.To(true)).
						WithAvailabilityZone("us-east-1a").
						WithSubnet(mapiv1beta1.AWSResourceReference{
							Filters: []mapiv1beta1.Filter{{
								Name:   "tag:Name",
								Values: []string{publicSubnetFilterName},
							}},
						}).
						WithLoadBalancers(nil),
				).
				Build()
			Expect(cl.Create(ctx, machineSet)).To(Succeed(), "failed to create publicIP MachineSet with subnet filters")
		})

		It("should resolve the filter to the subnet ID and add it to AWSCluster", func() {
			Eventually(komega.Object(awsCluster)).Should(HaveField(
				"Spec.NetworkSpec.Subnets",
				ContainElement(SatisfyAll(
					HaveField("ID", Equal(publicSubnetFilterID)),
					HaveField("IsPublic", BeTrue()),
				)),
			), "AWSCluster should list the filter-resolved public subnet with isPublic=true")
		})
	})

	Context("when a Cluster API AWSMachineTemplate requests publicIP", func() {
		BeforeEach(func() {
			template := awsv1resourcebuilder.AWSMachineTemplate().
				WithName("worker-public").
				WithNamespace(capiNamespace.Name).
				WithPublicIP(true).
				WithSubnet(&awsv1.AWSResourceReference{ID: ptr.To(publicSubnetID)}).
				Build()
			Expect(cl.Create(ctx, template)).To(Succeed(), "failed to create publicIP AWSMachineTemplate")
		})

		It("should add the verified public subnet to AWSCluster", func() {
			Eventually(komega.Object(awsCluster)).Should(HaveField(
				"Spec.NetworkSpec.Subnets",
				ContainElement(SatisfyAll(
					HaveField("ID", Equal(publicSubnetID)),
					HaveField("IsPublic", BeTrue()),
				)),
			), "AWSCluster should list the verified public subnet from AWSMachineTemplate")
		})
	})

	Context("when AWSCluster already lists the subnet as private", func() {
		BeforeEach(func() {
			Eventually(komega.Update(awsCluster, func() {
				awsCluster.Spec.NetworkSpec.Subnets = awsv1.Subnets{
					{ID: publicSubnetID, IsPublic: false},
				}
			})).Should(Succeed(), "failed to seed AWSCluster with private subnet entry")

			machineSet := mapiv1beta1resourcebuilder.MachineSet().
				AsWorker().
				WithNamespace(mapiNamespace.Name).
				WithName("worker-public").
				WithProviderSpecBuilder(
					mapiv1beta1resourcebuilder.AWSProviderSpec().
						WithPublicIP(ptr.To(true)).
						WithSubnet(mapiv1beta1.AWSResourceReference{ID: ptr.To(publicSubnetID)}).
						WithLoadBalancers(nil),
				).
				Build()
			Expect(cl.Create(ctx, machineSet)).To(Succeed(), "failed to create publicIP MachineSet for conflict case")
		})

		It("should leave the existing private entry unchanged after conflict processing", func() {
			Eventually(func(g Gomega) {
				events := &corev1.EventList{}
				g.Expect(cl.List(ctx, events, client.InNamespace(capiNamespace.Name))).To(Succeed(), "failed to list AWSCluster namespace events")
				g.Expect(events.Items).To(ContainElement(SatisfyAll(
					HaveField("InvolvedObject.Name", Equal(awsCluster.Name)),
					HaveField("Reason", Equal(eventReasonAWSClusterSubnetConflict)),
				)), "expected AWSClusterSubnetConflict warning event")
			}).Should(Succeed(), "conflict event was not emitted for private subnet entry")

			Consistently(komega.Object(awsCluster)).Should(HaveField(
				"Spec.NetworkSpec.Subnets",
				ConsistOf(SatisfyAll(
					HaveField("ID", Equal(publicSubnetID)),
					HaveField("IsPublic", BeFalse()),
				)),
			), "private AWSCluster subnet entry must not be flipped to public")
		})
	})
})
