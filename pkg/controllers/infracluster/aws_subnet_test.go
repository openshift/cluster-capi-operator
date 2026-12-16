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
	"encoding/json"
	"errors"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	awsv1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"

	configv1 "github.com/openshift/api/config/v1"
	mapiv1 "github.com/openshift/api/machine/v1"
	mapiv1beta1 "github.com/openshift/api/machine/v1beta1"
)

type fakeEC2Client struct {
	subnets                []awsSubnetInfo
	routeTables            []awsRouteTable
	describeRouteTablesErr error
}

func (f *fakeEC2Client) DescribeSubnets(_ context.Context, filters []awsEC2Filter) ([]awsSubnetInfo, error) {
	var matches []awsSubnetInfo

	for _, subnet := range f.subnets {
		if subnetMatchesFilters(subnet, filters) {
			matches = append(matches, subnet)
		}
	}

	return matches, nil
}

func (f *fakeEC2Client) DescribeRouteTables(_ context.Context, _ string) ([]awsRouteTable, error) {
	if f.describeRouteTablesErr != nil {
		return nil, f.describeRouteTablesErr
	}

	matches := make([]awsRouteTable, 0, len(f.routeTables))
	matches = append(matches, f.routeTables...)

	return matches, nil
}

func subnetMatchesFilters(subnet awsSubnetInfo, filters []awsEC2Filter) bool {
	for _, filter := range filters {
		switch {
		case filter.Name == "subnet-id":
			if !containsString(filter.Values, subnet.ID) {
				return false
			}
		case filter.Name == "vpc-id":
			if !containsString(filter.Values, subnet.VPCID) {
				return false
			}
		case filter.Name == "availability-zone":
			if !containsString(filter.Values, subnet.AvailabilityZone) {
				return false
			}
		case strings.HasPrefix(filter.Name, "tag:"):
			tagKey := strings.TrimPrefix(filter.Name, "tag:")

			tagValue, ok := subnet.Tags[tagKey]
			if !ok || !containsString(filter.Values, tagValue) {
				return false
			}
		default:
			// Unknown filters are ignored by the fake unless they clearly cannot match.
		}
	}

	return true
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}

	return false
}

var _ = Describe("public subnet merge and verification helpers", func() {
	DescribeTable("mergeVerifiedPublicSubnetsIntoAWSCluster",
		func(existing awsv1.Subnets, publicSubnets []verifiedPublicSubnet, expectChanged bool, expectConflicts []string, expected awsv1.Subnets) {
			awsCluster := &awsv1.AWSCluster{}
			awsCluster.Spec.NetworkSpec.Subnets = existing

			result := mergeVerifiedPublicSubnetsIntoAWSCluster(awsCluster, publicSubnets)

			Expect(result.Changed).To(Equal(expectChanged), "merge Changed flag should match expectation")
			Expect(result.Conflicts).To(Equal(expectConflicts), "merge Conflicts should match expectation")
			Expect(awsCluster.Spec.NetworkSpec.Subnets).To(Equal(expected), "AWSCluster subnets after merge should match expectation")
		},
		Entry("adds missing public subnets with AZ and IPv6 metadata",
			awsv1.Subnets{},
			[]verifiedPublicSubnet{{ID: "subnet-public-a", AvailabilityZone: "us-east-1a", IsIPv6: true}},
			true,
			nil,
			awsv1.Subnets{{ID: "subnet-public-a", AvailabilityZone: "us-east-1a", IsPublic: true, IsIPv6: true}},
		),
		Entry("preserves existing private entries as conflicts",
			awsv1.Subnets{{ID: "subnet-public-a", IsPublic: false}},
			[]verifiedPublicSubnet{{ID: "subnet-public-a"}},
			false,
			[]string{"subnet-public-a"},
			awsv1.Subnets{{ID: "subnet-public-a", IsPublic: false}},
		),
		Entry("preserves unrelated subnets and skips already-public matches",
			awsv1.Subnets{
				{ID: "subnet-private-a", IsPublic: false},
				{ID: "subnet-public-a", IsPublic: true},
			},
			[]verifiedPublicSubnet{{ID: "subnet-public-a"}, {ID: "subnet-public-b", AvailabilityZone: "us-east-1b"}},
			true,
			nil,
			awsv1.Subnets{
				{ID: "subnet-private-a", IsPublic: false},
				{ID: "subnet-public-a", IsPublic: true},
				{ID: "subnet-public-b", AvailabilityZone: "us-east-1b", IsPublic: true},
			},
		),
	)

	DescribeTable("isSubnetPublicByRouteTables",
		func(tables []awsRouteTable, subnetID string, expected bool) {
			Expect(isSubnetPublicByRouteTables(tables, subnetID)).To(Equal(expected), "public route-table check should match expectation")
		},
		Entry("explicit association with active default IGW route",
			[]awsRouteTable{{
				ID:        "rtb-public",
				SubnetIDs: []string{"subnet-a"},
				Routes:    []awsRoute{{DestinationCIDR: "0.0.0.0/0", GatewayID: "igw-123", State: "active"}},
			}},
			"subnet-a",
			true,
		),
		Entry("falls back to VPC main route table",
			[]awsRouteTable{{
				ID:     "rtb-main",
				IsMain: true,
				Routes: []awsRoute{{DestinationCIDR: "0.0.0.0/0", GatewayID: "igw-123", State: "active"}},
			}},
			"subnet-b",
			true,
		),
		Entry("rejects IGW route that is not the IPv4 default",
			[]awsRouteTable{{
				ID:        "rtb-public",
				SubnetIDs: []string{"subnet-a"},
				Routes:    []awsRoute{{DestinationCIDR: "10.0.0.0/8", GatewayID: "igw-123", State: "active"}},
			}},
			"subnet-a",
			false,
		),
		Entry("rejects blackhole default IGW route",
			[]awsRouteTable{{
				ID:        "rtb-public",
				SubnetIDs: []string{"subnet-a"},
				Routes:    []awsRoute{{DestinationCIDR: "0.0.0.0/0", GatewayID: "igw-123", State: "blackhole"}},
			}},
			"subnet-a",
			false,
		),
		Entry("rejects NAT gateway default route",
			[]awsRouteTable{{
				ID:        "rtb-private",
				SubnetIDs: []string{"subnet-a"},
				Routes:    []awsRoute{{DestinationCIDR: "0.0.0.0/0", GatewayID: "nat-123", State: "active"}},
			}},
			"subnet-a",
			false,
		),
	)

	It("should skip CNI/secondary-tagged subnets when recording verified public candidates", func() {
		routeTables := []awsRouteTable{{
			ID:        "rtb-public",
			SubnetIDs: []string{"subnet-public", "subnet-secondary"},
			Routes:    []awsRoute{{DestinationCIDR: "0.0.0.0/0", GatewayID: "igw-123", State: "active"}},
		}}
		candidates := []awsSubnetInfo{
			{ID: "subnet-public", AvailabilityZone: "us-east-1a"},
			{
				ID:               "subnet-secondary",
				AvailabilityZone: "us-east-1a",
				Tags:             map[string]string{awsv1.NameAWSSubnetAssociation: awsv1.SecondarySubnetTagValue},
			},
		}

		verifiedByID := map[string]verifiedPublicSubnet{}
		matched := recordVerifiedPublicCandidates(verifiedByID, routeTables, candidates)

		Expect(matched).To(BeTrue(), "a non-secondary public subnet should count as a match")
		Expect(verifiedByID).To(HaveKey("subnet-public"), "ordinary public subnet should be recorded")
		Expect(verifiedByID).NotTo(HaveKey("subnet-secondary"), "CNI/secondary-tagged subnet must be skipped")
	})

	It("should build an ID selector from a Machine API provider spec with publicIP", func() {
		idSelector := selectorFromMAPIProviderSpec(&mapiv1beta1.AWSMachineProviderConfig{
			PublicIP: ptr.To(true),
			Subnet:   mapiv1beta1.AWSResourceReference{ID: ptr.To("subnet-mapi")},
		})
		Expect(idSelector).To(Equal(&awsSubnetSelector{ID: "subnet-mapi"}), "expected subnet ID selector for publicIP Machine API providerSpec")
	})

	It("should build a filter selector from a Machine API provider spec with publicIP", func() {
		filterSelector := selectorFromMAPIProviderSpec(&mapiv1beta1.AWSMachineProviderConfig{
			PublicIP: ptr.To(true),
			Placement: mapiv1beta1.Placement{
				AvailabilityZone: "us-east-1a",
			},
			Subnet: mapiv1beta1.AWSResourceReference{
				Filters: []mapiv1beta1.Filter{{Name: "tag:Name", Values: []string{"cluster-subnet-public-us-east-1a"}}},
			},
		})
		Expect(filterSelector).To(Equal(&awsSubnetSelector{
			AvailabilityZone: "us-east-1a",
			Filters:          []awsEC2Filter{{Name: "tag:Name", Values: []string{"cluster-subnet-public-us-east-1a"}}},
		}), "expected filter selector for publicIP Machine API providerSpec")
	})

	It("should return nil when Machine API providerSpec has publicIP false", func() {
		Expect(selectorFromMAPIProviderSpec(&mapiv1beta1.AWSMachineProviderConfig{
			PublicIP: ptr.To(false),
			Subnet:   mapiv1beta1.AWSResourceReference{ID: ptr.To("subnet-private")},
		})).To(BeNil(), "expected nil selector when publicIP is false")
	})

	It("should distinguish selectors whose filter values differ only by separators", func() {
		keyA := subnetSelectorKey(awsSubnetSelector{
			Filters: []awsEC2Filter{{Name: "tag:Name", Values: []string{"blue,green"}}},
		})
		keyB := subnetSelectorKey(awsSubnetSelector{
			Filters: []awsEC2Filter{{Name: "tag:Name", Values: []string{"blue", "green"}}},
		})
		Expect(keyA).NotTo(Equal(keyB), "filter value separators must not collide in selector keys")
	})

	It("should resolve filter-only selectors within the trusted VPC", func() {
		ec2Client := &fakeEC2Client{
			subnets: []awsSubnetInfo{{
				ID:               "subnet-trusted-public",
				VPCID:            "vpc-trusted",
				AvailabilityZone: "us-east-1a",
				Tags:             map[string]string{"Name": "cluster-subnet-public"},
			}, {
				ID:               "subnet-other-public",
				VPCID:            "vpc-other",
				AvailabilityZone: "us-east-1a",
				Tags:             map[string]string{"Name": "cluster-subnet-public"},
			}},
		}

		candidates, err := resolveSubnetSelectorCandidates(context.Background(), ec2Client, "vpc-trusted", awsSubnetSelector{
			AvailabilityZone: "us-east-1a",
			Filters:          []awsEC2Filter{{Name: "tag:Name", Values: []string{"cluster-subnet-public"}}},
		})
		Expect(err).NotTo(HaveOccurred(), "failed to resolve filter-only subnet selector in trusted VPC")
		Expect(candidates).To(HaveLen(1), "expected exactly one subnet in the trusted VPC")
		Expect(candidates[0].ID).To(Equal("subnet-trusted-public"), "resolved subnet ID should be the trusted VPC match")
		Expect(candidates[0].VPCID).To(Equal("vpc-trusted"), "resolved subnet should stay in the trusted VPC")
	})

	It("should keep multiple filter matches that CAPA can later filter by failure domain", func() {
		ec2Client := &fakeEC2Client{
			subnets: []awsSubnetInfo{{
				ID:               "subnet-public-a",
				VPCID:            "vpc-trusted",
				AvailabilityZone: "us-east-1a",
				Tags:             map[string]string{"Name": "cluster-subnet-public"},
			}, {
				ID:               "subnet-public-b",
				VPCID:            "vpc-trusted",
				AvailabilityZone: "us-east-1b",
				Tags:             map[string]string{"Name": "cluster-subnet-public"},
			}},
		}

		candidates, err := resolveSubnetSelectorCandidates(context.Background(), ec2Client, "vpc-trusted", awsSubnetSelector{
			Filters: []awsEC2Filter{{Name: "tag:Name", Values: []string{"cluster-subnet-public"}}},
		})
		Expect(err).NotTo(HaveOccurred(), "failed to resolve multi-AZ filter selector")
		Expect(candidates).To(ConsistOf(
			HaveField("ID", Equal("subnet-public-a")),
			HaveField("ID", Equal("subnet-public-b")),
		), "filter-only selectors may match multiple AZs")
	})

	It("should accept multiple subnets in the same VPC when discovering trusted VPC IDs", func() {
		ec2Client := &fakeEC2Client{
			subnets: []awsSubnetInfo{{
				ID:               "subnet-control-a",
				VPCID:            "vpc-trusted",
				AvailabilityZone: "us-east-1a",
				Tags:             map[string]string{"Name": "control-plane"},
			}, {
				ID:               "subnet-control-b",
				VPCID:            "vpc-trusted",
				AvailabilityZone: "us-east-1a",
				Tags:             map[string]string{"Name": "control-plane"},
			}},
		}

		vpcIDs, err := resolveSelectorVPCIds(context.Background(), ec2Client, awsSubnetSelector{
			Filters: []awsEC2Filter{{Name: "tag:Name", Values: []string{"control-plane"}}},
		})
		Expect(err).NotTo(HaveOccurred(), "same-VPC multi-subnet matches should be accepted for VPC discovery")
		Expect(vpcIDs.UnsortedList()).To(ConsistOf("vpc-trusted"), "expected a single trusted VPC")
	})

	It("should reject subnet selector matches that span multiple VPCs", func() {
		ec2Client := &fakeEC2Client{
			subnets: []awsSubnetInfo{{
				ID:    "subnet-a",
				VPCID: "vpc-a",
				Tags:  map[string]string{"Name": "shared-name"},
			}, {
				ID:    "subnet-b",
				VPCID: "vpc-b",
				Tags:  map[string]string{"Name": "shared-name"},
			}},
		}

		_, err := resolveSelectorVPCIds(context.Background(), ec2Client, awsSubnetSelector{
			Filters: []awsEC2Filter{{Name: "tag:Name", Values: []string{"shared-name"}}},
		})
		Expect(err).To(MatchError(errAWSTrustedVPCAmbiguous), "multi-VPC matches must fail VPC discovery")
	})

	It("should attach a shared failure to every public subnet request", func() {
		sharedErr := errors.New("describe route tables failed")
		requests := []publicSubnetRequest{
			{Selector: awsSubnetSelector{ID: "subnet-a"}},
			{Selector: awsSubnetSelector{ID: "subnet-b"}},
		}

		unresolved := unresolvedRequestsWithError(requests, sharedErr)
		Expect(unresolved).To(HaveLen(2), "shared failures should annotate every request")
		Expect(unresolved[0].Err).To(MatchError(sharedErr), "first request should carry the shared error")
		Expect(unresolved[1].Err).To(MatchError(sharedErr), "second request should carry the shared error")
	})

	It("should collect CPMS subnet selectors from AWS failure domains when the template omits subnet", func() {
		providerSpecRaw, err := json.Marshal(&mapiv1beta1.AWSMachineProviderConfig{
			LoadBalancers: []mapiv1beta1.LoadBalancerReference{{Name: "cluster-int"}},
		})
		Expect(err).NotTo(HaveOccurred(), "failed to marshal AWS providerSpec for CPMS test setup")

		cpms := &mapiv1.ControlPlaneMachineSet{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
			Spec: mapiv1.ControlPlaneMachineSetSpec{
				Template: mapiv1.ControlPlaneMachineSetTemplate{
					OpenShiftMachineV1Beta1Machine: &mapiv1.OpenShiftMachineV1Beta1MachineTemplate{
						FailureDomains: &mapiv1.FailureDomains{
							Platform: configv1.AWSPlatformType,
							AWS: &[]mapiv1.AWSFailureDomain{{
								Placement: mapiv1.AWSFailureDomainPlacement{AvailabilityZone: "us-east-1a"},
								Subnet: &mapiv1.AWSResourceReference{
									Type: mapiv1.AWSIDReferenceType,
									ID:   ptr.To("subnet-cpms-a"),
								},
							}, {
								Placement: mapiv1.AWSFailureDomainPlacement{AvailabilityZone: "us-east-1b"},
								Subnet: &mapiv1.AWSResourceReference{
									Type: mapiv1.AWSFiltersReferenceType,
									Filters: &[]mapiv1.AWSResourceFilter{{
										Name:   "tag:Name",
										Values: []string{"control-plane-subnet-b"},
									}},
								},
							}},
						},
						Spec: mapiv1beta1.MachineSpec{
							ProviderSpec: mapiv1beta1.ProviderSpec{
								Value: &runtime.RawExtension{Raw: providerSpecRaw},
							},
						},
					},
				},
			},
		}

		selectors, unsupported, err := subnetSelectorsFromCPMS(cpms)
		Expect(err).NotTo(HaveOccurred(), "failed to collect CPMS subnet selectors")
		Expect(unsupported).To(BeEmpty(), "convertible failure-domain subnets should not be reported as unsupported")
		Expect(selectors).To(ConsistOf(
			awsSubnetSelector{ID: "subnet-cpms-a", AvailabilityZone: "us-east-1a"},
			awsSubnetSelector{
				AvailabilityZone: "us-east-1b",
				Filters:          []awsEC2Filter{{Name: "tag:Name", Values: []string{"control-plane-subnet-b"}}},
			},
		), "expected failure-domain subnet selectors when template omits subnet")
	})

	It("should inherit the template subnet for failure domains that omit a subnet override", func() {
		providerSpecRaw, err := json.Marshal(&mapiv1beta1.AWSMachineProviderConfig{
			Subnet: mapiv1beta1.AWSResourceReference{
				Filters: []mapiv1beta1.Filter{{Name: "tag:Name", Values: []string{"cluster-control-plane"}}},
			},
		})
		Expect(err).NotTo(HaveOccurred(), "failed to marshal AWS providerSpec for CPMS inheritance test setup")

		cpms := &mapiv1.ControlPlaneMachineSet{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
			Spec: mapiv1.ControlPlaneMachineSetSpec{
				Template: mapiv1.ControlPlaneMachineSetTemplate{
					OpenShiftMachineV1Beta1Machine: &mapiv1.OpenShiftMachineV1Beta1MachineTemplate{
						FailureDomains: &mapiv1.FailureDomains{
							Platform: configv1.AWSPlatformType,
							AWS: &[]mapiv1.AWSFailureDomain{{
								Placement: mapiv1.AWSFailureDomainPlacement{AvailabilityZone: "us-east-1a"},
								Subnet: &mapiv1.AWSResourceReference{
									Type: mapiv1.AWSIDReferenceType,
									ID:   ptr.To("subnet-cpms-a"),
								},
							}, {
								Placement: mapiv1.AWSFailureDomainPlacement{AvailabilityZone: "us-east-1b"},
							}},
						},
						Spec: mapiv1beta1.MachineSpec{
							ProviderSpec: mapiv1beta1.ProviderSpec{
								Value: &runtime.RawExtension{Raw: providerSpecRaw},
							},
						},
					},
				},
			},
		}

		selectors, unsupported, err := subnetSelectorsFromCPMS(cpms)
		Expect(err).NotTo(HaveOccurred(), "failed to collect CPMS subnet selectors")
		Expect(unsupported).To(BeEmpty(), "omitting a subnet override should not be reported as unsupported")
		Expect(selectors).To(ConsistOf(
			awsSubnetSelector{ID: "subnet-cpms-a", AvailabilityZone: "us-east-1a"},
			awsSubnetSelector{
				AvailabilityZone: "us-east-1b",
				Filters:          []awsEC2Filter{{Name: "tag:Name", Values: []string{"cluster-control-plane"}}},
			},
		), "domain omitting a subnet should inherit the template subnet scoped to its availability zone")
	})

	It("should report ARN failure-domain subnets as unsupported instead of dropping them", func() {
		cpms := &mapiv1.ControlPlaneMachineSet{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
			Spec: mapiv1.ControlPlaneMachineSetSpec{
				Template: mapiv1.ControlPlaneMachineSetTemplate{
					OpenShiftMachineV1Beta1Machine: &mapiv1.OpenShiftMachineV1Beta1MachineTemplate{
						FailureDomains: &mapiv1.FailureDomains{
							Platform: configv1.AWSPlatformType,
							AWS: &[]mapiv1.AWSFailureDomain{{
								Placement: mapiv1.AWSFailureDomainPlacement{AvailabilityZone: "us-east-1a"},
								Subnet: &mapiv1.AWSResourceReference{
									Type: mapiv1.AWSIDReferenceType,
									ID:   ptr.To("subnet-cpms-a"),
								},
							}, {
								Placement: mapiv1.AWSFailureDomainPlacement{AvailabilityZone: "us-east-1b"},
								Subnet: &mapiv1.AWSResourceReference{
									Type: mapiv1.AWSARNReferenceType,
									ARN:  ptr.To("arn:aws:ec2:us-east-1:123456789012:subnet/subnet-arn-b"),
								},
							}},
						},
					},
				},
			},
		}

		selectors, unsupported, err := subnetSelectorsFromCPMS(cpms)
		Expect(err).NotTo(HaveOccurred(), "failed to collect CPMS subnet selectors")
		Expect(selectors).To(ConsistOf(
			awsSubnetSelector{ID: "subnet-cpms-a", AvailabilityZone: "us-east-1a"},
		), "convertible failure-domain subnets should still be collected")
		Expect(unsupported).To(ConsistOf(ContainSubstring("us-east-1b")), "ARN failure-domain subnets must be reported as unsupported")
	})
})
