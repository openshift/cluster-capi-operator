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
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	awsv1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("mergePublicSubnetsIntoAWSCluster", func() {
	DescribeTable("should merge public subnet IDs into AWSCluster",
		func(existing awsv1.Subnets, publicSubnetIDs []string, expectChanged bool, expected awsv1.Subnets) {
			awsCluster := &awsv1.AWSCluster{}
			awsCluster.Spec.NetworkSpec.Subnets = existing

			changed := mergePublicSubnetsIntoAWSCluster(awsCluster, publicSubnetIDs)

			Expect(changed).To(Equal(expectChanged))
			Expect(awsCluster.Spec.NetworkSpec.Subnets).To(Equal(expected))
		},
		Entry("adds missing public subnets",
			awsv1.Subnets{},
			[]string{"subnet-public-a"},
			true,
			awsv1.Subnets{{ID: "subnet-public-a", IsPublic: true}},
		),
		Entry("marks an existing private subnet as public",
			awsv1.Subnets{{ID: "subnet-public-a", IsPublic: false}},
			[]string{"subnet-public-a"},
			true,
			awsv1.Subnets{{ID: "subnet-public-a", IsPublic: true}},
		),
		Entry("preserves unrelated subnets and skips already-public matches",
			awsv1.Subnets{
				{ID: "subnet-private-a", IsPublic: false},
				{ID: "subnet-public-a", IsPublic: true},
			},
			[]string{"subnet-public-a", "subnet-public-b"},
			true,
			awsv1.Subnets{
				{ID: "subnet-private-a", IsPublic: false},
				{ID: "subnet-public-a", IsPublic: true},
				{ID: "subnet-public-b", IsPublic: true},
			},
		),
		Entry("returns false when nothing needs changing",
			awsv1.Subnets{{ID: "subnet-public-a", IsPublic: true}},
			[]string{"subnet-public-a"},
			false,
			awsv1.Subnets{{ID: "subnet-public-a", IsPublic: true}},
		),
		Entry("returns false when no public subnet IDs are provided",
			awsv1.Subnets{{ID: "subnet-private-a", IsPublic: false}},
			nil,
			false,
			awsv1.Subnets{{ID: "subnet-private-a", IsPublic: false}},
		),
	)
})

var _ = Describe("addPublicSubnetID helpers", func() {
	It("should collect subnet IDs from Machine API provider specs with publicIp true", func() {
		subnetIDs := sets.New[string]()

		addPublicSubnetIDFromMAPIProviderSpec(subnetIDs, &mapiv1beta1.AWSMachineProviderConfig{
			PublicIP: ptr.To(true),
			Subnet:   mapiv1beta1.AWSResourceReference{ID: ptr.To("subnet-mapi")},
		})
		addPublicSubnetIDFromMAPIProviderSpec(subnetIDs, &mapiv1beta1.AWSMachineProviderConfig{
			PublicIP: ptr.To(false),
			Subnet:   mapiv1beta1.AWSResourceReference{ID: ptr.To("subnet-private")},
		})
		addPublicSubnetIDFromMAPIProviderSpec(subnetIDs, &mapiv1beta1.AWSMachineProviderConfig{
			PublicIP: ptr.To(true),
			Subnet:   mapiv1beta1.AWSResourceReference{Filters: []mapiv1beta1.Filter{{Name: "tag:Name", Values: []string{"ignored"}}}},
		})

		Expect(sets.List(subnetIDs)).To(Equal([]string{"subnet-mapi"}))
	})

	It("should collect subnet IDs from Cluster API machine specs with publicIP true", func() {
		subnetIDs := sets.New[string]()

		addPublicSubnetIDFromCAPIMachineSpec(subnetIDs, &awsv1.AWSMachineSpec{
			PublicIP: ptr.To(true),
			Subnet:   &awsv1.AWSResourceReference{ID: ptr.To("subnet-capi")},
		})
		addPublicSubnetIDFromCAPIMachineSpec(subnetIDs, &awsv1.AWSMachineSpec{
			PublicIP: ptr.To(true),
		})

		Expect(sets.List(subnetIDs)).To(Equal([]string{"subnet-capi"}))
	})
})

var _ = Describe("AWSCluster public subnet sync", func() {
	const (
		publicSubnetID = "subnet-0ee6178f764350927"
		ocpInfraName   = "test-aws-public-subnet-cluster"
	)

	var (
		mgrCtx        context.Context
		mgrCancel     context.CancelFunc
		mgrDone       chan struct{}
		capiNamespace *corev1.Namespace
		mapiNamespace *corev1.Namespace
		awsCluster    *awsv1.AWSCluster
	)

	BeforeEach(func() {
		ocpInfraAWS := configv1resourcebuilder.Infrastructure().AsAWS(ocpInfraName, awsTestRegion).Build()

		Expect(cl.Create(ctx, configv1resourcebuilder.ClusterOperator().WithName(controllers.ClusterOperatorName).Build())).To(Succeed())

		mapiNamespace = corev1resourcebuilder.Namespace().
			WithGenerateName("openshift-machine-api-").Build()
		Expect(cl.Create(ctx, mapiNamespace)).To(Succeed())

		capiNamespace = corev1resourcebuilder.Namespace().
			WithGenerateName("openshift-cluster-api-").Build()
		Expect(cl.Create(ctx, capiNamespace)).To(Succeed())

		awsCluster = &awsv1.AWSCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      ocpInfraName,
				Namespace: capiNamespace.Name,
				Annotations: map[string]string{
					clusterv1.ManagedByAnnotation: managedByAnnotationValueClusterCAPIOperatorInfraClusterController,
				},
			},
		}
		Expect(cl.Create(ctx, awsCluster)).To(Succeed())
		mustPatchAWSInfraClusterReadiness(awsCluster.DeepCopy(), true)

		// Ensure CPMS exists so reconciles that recreate AWSCluster can succeed if needed.
		machineTemplateBuilder := mapiv1resourcebuilder.OpenShiftMachineV1Beta1Template().WithProviderSpecBuilder(
			mapiv1beta1resourcebuilder.AWSProviderSpec().WithLoadBalancers([]mapiv1beta1.LoadBalancerReference{
				{Name: ocpInfraName + "-int", Type: mapiv1beta1.NetworkLoadBalancerType},
			}),
		)
		cpms := mapiv1resourcebuilder.ControlPlaneMachineSet().
			WithNamespace(mapiNamespace.Name).
			WithName("cluster").
			WithMachineTemplateBuilder(machineTemplateBuilder).
			Build()
		Expect(cl.Create(ctx, cpms)).To(Succeed())

		mgrCtx, mgrCancel = context.WithCancel(context.Background())
		mgrDone = make(chan struct{})
		startManager(mgrCtx, mgrDone, ocpInfraAWS, capiNamespace.Name, mapiNamespace.Name)
	})

	AfterEach(func() {
		stopManager(mgrCancel, mgrDone)
		testutils.CleanupResources(Default, ctx, cfg, cl, "", &configv1.ClusterOperator{})
		testutils.CleanupResources(Default, ctx, cfg, cl, capiNamespace.Name, &awsv1.AWSCluster{}, &awsv1.AWSMachineTemplate{})
		testutils.CleanupResources(Default, ctx, cfg, cl, mapiNamespace.Name, &mapiv1beta1.Machine{}, &mapiv1beta1.MachineSet{}, &mapiv1.ControlPlaneMachineSet{})
	})

	Context("when a Machine API machineset requests publicIp", func() {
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
			Expect(cl.Create(ctx, machineSet)).To(Succeed())
		})

		It("should add the subnet to AWSCluster with isPublic true", func() {
			Eventually(komega.Object(awsCluster)).Should(HaveField(
				"Spec.NetworkSpec.Subnets",
				ContainElement(SatisfyAll(
					HaveField("ID", Equal(publicSubnetID)),
					HaveField("IsPublic", BeTrue()),
				)),
			))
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
			Expect(cl.Create(ctx, template)).To(Succeed())
		})

		It("should add the subnet to AWSCluster with isPublic true", func() {
			Eventually(komega.Object(awsCluster)).Should(HaveField(
				"Spec.NetworkSpec.Subnets",
				ContainElement(SatisfyAll(
					HaveField("ID", Equal(publicSubnetID)),
					HaveField("IsPublic", BeTrue()),
				)),
			))
		})
	})

	Context("when AWSCluster already lists the subnet as private", func() {
		BeforeEach(func() {
			Eventually(komega.Update(awsCluster, func() {
				awsCluster.Spec.NetworkSpec.Subnets = awsv1.Subnets{
					{ID: publicSubnetID, IsPublic: false},
				}
			})).Should(Succeed())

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
			Expect(cl.Create(ctx, machineSet)).To(Succeed())
		})

		It("should mark the existing subnet as public", func() {
			Eventually(komega.Object(awsCluster)).Should(HaveField(
				"Spec.NetworkSpec.Subnets",
				ConsistOf(SatisfyAll(
					HaveField("ID", Equal(publicSubnetID)),
					HaveField("IsPublic", BeTrue()),
				)),
			))
		})
	})
})
