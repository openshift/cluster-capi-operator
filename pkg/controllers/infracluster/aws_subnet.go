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
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/ec2/ec2iface"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	awsv1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mapiv1beta1 "github.com/openshift/api/machine/v1beta1"
)

const (
	awsCloudCredentialsSecretName      = "aws-cloud-credentials"
	capaBootstrapCredentialsSecretName = "capa-manager-bootstrap-credentials"
	awsAccessKeyIDSecretKey            = "aws_access_key_id"
	awsSecretAccessKeySecretKey        = "aws_secret_access_key"
	awsSessionTokenSecretKey           = "aws_session_token"

	eventReasonAWSClusterSubnetConflict   = "AWSClusterSubnetConflict"
	eventReasonAWSClusterSubnetUnresolved = "AWSClusterSubnetUnresolved"
	eventReasonAWSClusterSubnetNotPublic  = "AWSClusterSubnetNotPublic"
)

var (
	errAWSSubnetNotFound              = errors.New("no AWS subnets matched the selector")
	errAWSSubnetAmbiguous             = errors.New("multiple AWS subnets matched the selector")
	errAWSSubnetNotPublic             = errors.New("subnet is not public")
	errAWSSubnetConflict              = errors.New("AWSCluster already lists the subnet as private")
	errAWSTrustedVPCUnknown           = errors.New("unable to determine the trusted cluster VPC")
	errAWSCredentialsSecretIncomplete = errors.New("AWS credentials secret is missing required keys")
)

// awsEC2Client is the EC2 surface needed to resolve and verify public subnets.
type awsEC2Client interface {
	DescribeSubnets(ctx context.Context, filters []awsEC2Filter) ([]awsSubnetInfo, error)
	DescribeRouteTables(ctx context.Context, vpcID string) ([]awsRouteTable, error)
}

type awsEC2Filter struct {
	Name   string
	Values []string
}

type awsSubnetInfo struct {
	ID               string
	VPCID            string
	AvailabilityZone string
}

type awsRouteTable struct {
	ID        string
	IsMain    bool
	SubnetIDs []string
	Routes    []awsRoute
}

type awsRoute struct {
	DestinationCIDR string
	GatewayID       string
	State           string
}

// awsSubnetSelector is an ID and/or filter-based subnet reference from a machine config.
type awsSubnetSelector struct {
	ID               string
	Filters          []awsEC2Filter
	AvailabilityZone string
}

type publicSubnetRequest struct {
	Selector awsSubnetSelector
	Sources  []client.Object
}

type publicSubnetMergeResult struct {
	Changed   bool
	Conflicts []string
}

type sdkEC2Client struct {
	client ec2iface.EC2API
}

func (c *sdkEC2Client) DescribeSubnets(ctx context.Context, filters []awsEC2Filter) ([]awsSubnetInfo, error) {
	input := &ec2.DescribeSubnetsInput{}
	for _, filter := range filters {
		input.Filters = append(input.Filters, &ec2.Filter{
			Name:   aws.String(filter.Name),
			Values: aws.StringSlice(filter.Values),
		})
	}

	out, err := c.client.DescribeSubnetsWithContext(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("DescribeSubnets failed: %w", err)
	}

	subnets := make([]awsSubnetInfo, 0, len(out.Subnets))
	for _, subnet := range out.Subnets {
		subnets = append(subnets, awsSubnetInfo{
			ID:               aws.StringValue(subnet.SubnetId),
			VPCID:            aws.StringValue(subnet.VpcId),
			AvailabilityZone: aws.StringValue(subnet.AvailabilityZone),
		})
	}

	return subnets, nil
}

func (c *sdkEC2Client) DescribeRouteTables(ctx context.Context, vpcID string) ([]awsRouteTable, error) {
	out, err := c.client.DescribeRouteTablesWithContext(ctx, &ec2.DescribeRouteTablesInput{
		Filters: []*ec2.Filter{{
			Name:   aws.String("vpc-id"),
			Values: aws.StringSlice([]string{vpcID}),
		}},
	})
	if err != nil {
		return nil, fmt.Errorf("DescribeRouteTables failed: %w", err)
	}

	tables := make([]awsRouteTable, 0, len(out.RouteTables))
	for _, table := range out.RouteTables {
		converted := awsRouteTable{
			ID: aws.StringValue(table.RouteTableId),
		}
		for _, assoc := range table.Associations {
			if aws.BoolValue(assoc.Main) {
				converted.IsMain = true
			}
			if subnetID := aws.StringValue(assoc.SubnetId); subnetID != "" {
				converted.SubnetIDs = append(converted.SubnetIDs, subnetID)
			}
		}
		for _, route := range table.Routes {
			converted.Routes = append(converted.Routes, awsRoute{
				DestinationCIDR: aws.StringValue(route.DestinationCidrBlock),
				GatewayID:       aws.StringValue(route.GatewayId),
				State:           aws.StringValue(route.State),
			})
		}
		tables = append(tables, converted)
	}

	return tables, nil
}

func newAWSEC2ClientFromSecret(region string, secret *corev1.Secret) (awsEC2Client, error) {
	accessKeyID := string(secret.Data[awsAccessKeyIDSecretKey])
	secretAccessKey := string(secret.Data[awsSecretAccessKeySecretKey])
	if accessKeyID == "" || secretAccessKey == "" {
		return nil, fmt.Errorf("%w: %q and %q", errAWSCredentialsSecretIncomplete, awsAccessKeyIDSecretKey, awsSecretAccessKeySecretKey)
	}

	creds := credentials.NewStaticCredentials(accessKeyID, secretAccessKey, string(secret.Data[awsSessionTokenSecretKey]))
	sess, err := session.NewSession(&aws.Config{
		Region:      aws.String(region),
		Credentials: creds,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create AWS session: %w", err)
	}

	return &sdkEC2Client{client: ec2.New(sess)}, nil
}

func (r *InfraClusterController) getOrCreateAWSEC2Client(ctx context.Context) (awsEC2Client, error) {
	if r.AWSEC2Client != nil {
		return r.AWSEC2Client, nil
	}

	if r.Infra.Status.PlatformStatus == nil || r.Infra.Status.PlatformStatus.AWS == nil {
		return nil, fmt.Errorf("infrastructure AWS platform status is required to create an EC2 client")
	}

	region := r.Infra.Status.PlatformStatus.AWS.Region
	secret, err := r.getAWSCredentialsSecret(ctx)
	if err != nil {
		return nil, err
	}

	return newAWSEC2ClientFromSecret(region, secret)
}

func (r *InfraClusterController) getAWSCredentialsSecret(ctx context.Context) (*corev1.Secret, error) {
	// Prefer the Machine API credentials secret: capi-controllers already has get access
	// in the Machine API namespace, and that identity is approved for EC2 describe calls.
	secret := &corev1.Secret{}
	mapiKey := client.ObjectKey{Namespace: r.MAPINamespace, Name: awsCloudCredentialsSecretName}
	if err := r.Get(ctx, mapiKey, secret); err == nil {
		return secret, nil
	} else if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get Machine API AWS credentials secret: %w", err)
	}

	capaKey := client.ObjectKey{Namespace: r.CAPINamespace, Name: capaBootstrapCredentialsSecretName}
	if err := r.Get(ctx, capaKey, secret); err != nil {
		return nil, fmt.Errorf("failed to get AWS credentials secret %q or %q: %w", mapiKey, capaKey, err)
	}

	return secret, nil
}

// ensureAWSClusterPublicSubnets ensures AWSCluster lists every verified-public subnet used by
// machines with publicIP: true. CAPA refuses to launch such instances unless the subnet is present
// on AWSCluster with IsPublic=true.
//
// When awsCluster has not been persisted yet (empty ResourceVersion), the object is only mutated
// in memory so the caller can Create it with the subnets already set.
func (r *InfraClusterController) ensureAWSClusterPublicSubnets(ctx context.Context, log logr.Logger, awsCluster *awsv1.AWSCluster) error {
	if awsCluster.Annotations[clusterv1.ManagedByAnnotation] != managedByAnnotationValueClusterCAPIOperatorInfraClusterController {
		return nil
	}

	requests, err := r.collectPublicSubnetRequests(ctx)
	if err != nil {
		return err
	}
	if len(requests) == 0 {
		return nil
	}

	ec2Client, err := r.getOrCreateAWSEC2Client(ctx)
	if err != nil {
		return fmt.Errorf("failed to create AWS EC2 client: %w", err)
	}

	verifiedIDs, unresolved, err := r.resolveAndVerifyPublicSubnets(ctx, log, ec2Client, requests)
	if err != nil {
		return err
	}
	r.emitPublicSubnetSourceEvents(unresolved)

	if len(verifiedIDs) == 0 {
		return nil
	}

	awsClusterPatchBase := awsCluster.DeepCopy()
	mergeResult := mergeVerifiedPublicSubnetsIntoAWSCluster(awsCluster, verifiedIDs)
	r.emitPublicSubnetConflictEvents(awsCluster, mergeResult.Conflicts)

	if !mergeResult.Changed {
		return nil
	}

	// New objects are created by the caller after this mutation.
	if awsCluster.ResourceVersion == "" {
		log.Info("Prepared AWSCluster with verified public subnets required by machines with publicIP", "subnets", verifiedIDs)
		return nil
	}

	if err := r.Patch(ctx, awsCluster, client.MergeFrom(awsClusterPatchBase)); err != nil {
		return fmt.Errorf("failed to patch AWSCluster public subnets: %w", err)
	}

	log.Info("Updated AWSCluster with verified public subnets required by machines with publicIP", "subnets", verifiedIDs)

	return nil
}

func (r *InfraClusterController) collectPublicSubnetRequests(ctx context.Context) ([]publicSubnetRequest, error) {
	requestsByKey := map[string]*publicSubnetRequest{}

	machineList := &mapiv1beta1.MachineList{}
	if err := r.List(ctx, machineList, client.InNamespace(r.MAPINamespace)); err != nil {
		return nil, fmt.Errorf("failed to list Machine API machines: %w", err)
	}
	for i := range machineList.Items {
		machine := &machineList.Items[i]
		providerSpec, err := unmarshalAWSMAPIProviderSpec(machine.Spec.ProviderSpec.Value)
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal providerSpec for Machine API machine %q: %w", machine.Name, err)
		}
		addPublicSubnetRequest(requestsByKey, selectorFromMAPIProviderSpec(providerSpec), machine)
	}

	machineSetList := &mapiv1beta1.MachineSetList{}
	if err := r.List(ctx, machineSetList, client.InNamespace(r.MAPINamespace)); err != nil {
		return nil, fmt.Errorf("failed to list Machine API machinesets: %w", err)
	}
	for i := range machineSetList.Items {
		machineSet := &machineSetList.Items[i]
		providerSpec, err := unmarshalAWSMAPIProviderSpec(machineSet.Spec.Template.Spec.ProviderSpec.Value)
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal providerSpec for Machine API machineset %q: %w", machineSet.Name, err)
		}
		addPublicSubnetRequest(requestsByKey, selectorFromMAPIProviderSpec(providerSpec), machineSet)
	}

	awsMachineList := &awsv1.AWSMachineList{}
	if err := r.List(ctx, awsMachineList, client.InNamespace(r.CAPINamespace)); err != nil {
		return nil, fmt.Errorf("failed to list Cluster API AWSMachines: %w", err)
	}
	for i := range awsMachineList.Items {
		awsMachine := &awsMachineList.Items[i]
		addPublicSubnetRequest(requestsByKey, selectorFromCAPIMachineSpec(&awsMachine.Spec), awsMachine)
	}

	awsMachineTemplateList := &awsv1.AWSMachineTemplateList{}
	if err := r.List(ctx, awsMachineTemplateList, client.InNamespace(r.CAPINamespace)); err != nil {
		return nil, fmt.Errorf("failed to list Cluster API AWSMachineTemplates: %w", err)
	}
	for i := range awsMachineTemplateList.Items {
		template := &awsMachineTemplateList.Items[i]
		addPublicSubnetRequest(requestsByKey, selectorFromCAPIMachineSpec(&template.Spec.Template.Spec), template)
	}

	requests := make([]publicSubnetRequest, 0, len(requestsByKey))
	for _, request := range requestsByKey {
		requests = append(requests, *request)
	}
	sort.Slice(requests, func(i, j int) bool {
		return subnetSelectorKey(requests[i].Selector) < subnetSelectorKey(requests[j].Selector)
	})

	return requests, nil
}

func addPublicSubnetRequest(requestsByKey map[string]*publicSubnetRequest, selector *awsSubnetSelector, source client.Object) {
	if selector == nil {
		return
	}

	key := subnetSelectorKey(*selector)
	if existing, ok := requestsByKey[key]; ok {
		existing.Sources = append(existing.Sources, source)
		return
	}

	requestsByKey[key] = &publicSubnetRequest{
		Selector: *selector,
		Sources:  []client.Object{source},
	}
}

func selectorFromMAPIProviderSpec(providerSpec *mapiv1beta1.AWSMachineProviderConfig) *awsSubnetSelector {
	if providerSpec == nil || !ptr.Deref(providerSpec.PublicIP, false) {
		return nil
	}

	selector := &awsSubnetSelector{
		AvailabilityZone: providerSpec.Placement.AvailabilityZone,
	}
	if providerSpec.Subnet.ID != nil {
		selector.ID = *providerSpec.Subnet.ID
	}
	for _, filter := range providerSpec.Subnet.Filters {
		selector.Filters = append(selector.Filters, awsEC2Filter{
			Name:   filter.Name,
			Values: append([]string(nil), filter.Values...),
		})
	}

	if selector.ID == "" && len(selector.Filters) == 0 {
		return nil
	}

	return selector
}

func selectorFromCAPIMachineSpec(spec *awsv1.AWSMachineSpec) *awsSubnetSelector {
	if spec == nil || !ptr.Deref(spec.PublicIP, false) || spec.Subnet == nil {
		return nil
	}

	selector := &awsSubnetSelector{}
	if spec.Subnet.ID != nil {
		selector.ID = *spec.Subnet.ID
	}
	for _, filter := range spec.Subnet.Filters {
		selector.Filters = append(selector.Filters, awsEC2Filter{
			Name:   filter.Name,
			Values: append([]string(nil), filter.Values...),
		})
	}

	if selector.ID == "" && len(selector.Filters) == 0 {
		return nil
	}

	return selector
}

func subnetSelectorKey(selector awsSubnetSelector) string {
	parts := []string{"id=" + selector.ID, "az=" + selector.AvailabilityZone}
	for _, filter := range selector.Filters {
		values := append([]string(nil), filter.Values...)
		sort.Strings(values)
		parts = append(parts, filter.Name+"="+strings.Join(values, ","))
	}
	sort.Strings(parts[2:])
	return strings.Join(parts, "|")
}

type unresolvedPublicSubnet struct {
	Request publicSubnetRequest
	Err     error
}

func (r *InfraClusterController) resolveAndVerifyPublicSubnets(ctx context.Context, log logr.Logger, ec2Client awsEC2Client, requests []publicSubnetRequest) ([]string, []unresolvedPublicSubnet, error) {
	trustedVPC, err := r.discoverTrustedVPCID(ctx, ec2Client)
	if err != nil {
		return nil, nil, err
	}

	routeTables, err := ec2Client.DescribeRouteTables(ctx, trustedVPC)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to describe route tables for VPC %q: %w", trustedVPC, err)
	}

	verified := sets.New[string]()
	var unresolved []unresolvedPublicSubnet

	for _, request := range requests {
		subnet, err := resolveSubnetSelector(ctx, ec2Client, trustedVPC, request.Selector)
		if err != nil {
			unresolved = append(unresolved, unresolvedPublicSubnet{Request: request, Err: err})
			log.Info("Unable to resolve publicIP subnet selector", "error", err, "selector", request.Selector)
			continue
		}

		if !isSubnetPublicByRouteTables(routeTables, subnet.ID) {
			unresolved = append(unresolved, unresolvedPublicSubnet{
				Request: request,
				Err:     fmt.Errorf("%w %q: no active 0.0.0.0/0 route to an internet gateway", errAWSSubnetNotPublic, subnet.ID),
			})
			log.Info("Resolved subnet for publicIP machine is not publicly routed", "subnet", subnet.ID)
			continue
		}

		verified.Insert(subnet.ID)
	}

	result := sets.List(verified)
	sort.Strings(result)

	return result, unresolved, nil
}

func (r *InfraClusterController) discoverTrustedVPCID(ctx context.Context, ec2Client awsEC2Client) (string, error) {
	machineList := &mapiv1beta1.MachineList{}
	if err := r.List(ctx, machineList, controlPlaneSelector(), client.InNamespace(r.MAPINamespace)); err != nil {
		return "", fmt.Errorf("failed to list control plane machines for VPC discovery: %w", err)
	}

	vpcIDs := sets.New[string]()
	for i := range machineList.Items {
		providerSpec, err := unmarshalAWSMAPIProviderSpec(machineList.Items[i].Spec.ProviderSpec.Value)
		if err != nil {
			return "", fmt.Errorf("failed to unmarshal control plane machine %q providerSpec: %w", machineList.Items[i].Name, err)
		}

		selector := subnetSelectorFromMAPISubnet(providerSpec)
		if selector == nil {
			continue
		}

		subnet, err := resolveSubnetSelector(ctx, ec2Client, "", *selector)
		if err != nil {
			continue
		}
		if subnet.VPCID != "" {
			vpcIDs.Insert(subnet.VPCID)
		}
	}

	if vpcIDs.Len() == 0 {
		cpms, err := r.getActiveCPMS(ctx, r.Client)
		if err != nil {
			return "", fmt.Errorf("failed to get active control plane machine set for VPC discovery: %w", err)
		}
		if cpms != nil {
			providerSpec, err := unmarshalAWSMAPIProviderSpec(cpms.Spec.Template.OpenShiftMachineV1Beta1Machine.Spec.ProviderSpec.Value)
			if err != nil {
				return "", fmt.Errorf("failed to unmarshal control plane machine set providerSpec: %w", err)
			}

			selector := subnetSelectorFromMAPISubnet(providerSpec)
			if selector != nil {
				subnet, err := resolveSubnetSelector(ctx, ec2Client, "", *selector)
				if err != nil {
					return "", fmt.Errorf("failed to resolve control plane machine set subnet for VPC discovery: %w", err)
				}
				if subnet.VPCID != "" {
					vpcIDs.Insert(subnet.VPCID)
				}
			}
		}
	}

	switch vpcIDs.Len() {
	case 0:
		return "", errAWSTrustedVPCUnknown
	case 1:
		return sets.List(vpcIDs)[0], nil
	default:
		return "", fmt.Errorf("%w: control plane machines resolved to multiple VPCs %v", errAWSTrustedVPCUnknown, sets.List(vpcIDs))
	}
}

func subnetSelectorFromMAPISubnet(providerSpec *mapiv1beta1.AWSMachineProviderConfig) *awsSubnetSelector {
	if providerSpec == nil {
		return nil
	}

	selector := &awsSubnetSelector{
		AvailabilityZone: providerSpec.Placement.AvailabilityZone,
	}
	if providerSpec.Subnet.ID != nil {
		selector.ID = *providerSpec.Subnet.ID
	}
	for _, filter := range providerSpec.Subnet.Filters {
		selector.Filters = append(selector.Filters, awsEC2Filter{
			Name:   filter.Name,
			Values: append([]string(nil), filter.Values...),
		})
	}
	if selector.ID == "" && len(selector.Filters) == 0 {
		return nil
	}

	return selector
}

func resolveSubnetSelector(ctx context.Context, ec2Client awsEC2Client, trustedVPC string, selector awsSubnetSelector) (*awsSubnetInfo, error) {
	filters := make([]awsEC2Filter, 0, len(selector.Filters)+3)
	if selector.ID != "" {
		filters = append(filters, awsEC2Filter{Name: "subnet-id", Values: []string{selector.ID}})
	}
	filters = append(filters, selector.Filters...)
	if trustedVPC != "" {
		filters = append(filters, awsEC2Filter{Name: "vpc-id", Values: []string{trustedVPC}})
	}
	if selector.AvailabilityZone != "" {
		filters = append(filters, awsEC2Filter{Name: "availability-zone", Values: []string{selector.AvailabilityZone}})
	}

	subnets, err := ec2Client.DescribeSubnets(ctx, filters)
	if err != nil {
		return nil, err
	}

	switch len(subnets) {
	case 0:
		return nil, fmt.Errorf("%w: %#v", errAWSSubnetNotFound, selector)
	case 1:
		return &subnets[0], nil
	default:
		return nil, fmt.Errorf("%w: %#v matched %d subnets", errAWSSubnetAmbiguous, selector, len(subnets))
	}
}

// isSubnetPublicByRouteTables reports whether the subnet has an active default IPv4 route to an IGW.
func isSubnetPublicByRouteTables(routeTables []awsRouteTable, subnetID string) bool {
	table := effectiveRouteTableForSubnet(routeTables, subnetID)
	if table == nil {
		return false
	}

	for _, route := range table.Routes {
		if route.DestinationCIDR != "0.0.0.0/0" {
			continue
		}
		if !strings.HasPrefix(route.GatewayID, "igw-") {
			continue
		}
		if route.State != "" && route.State != ec2.RouteStateActive {
			continue
		}
		return true
	}

	return false
}

func effectiveRouteTableForSubnet(routeTables []awsRouteTable, subnetID string) *awsRouteTable {
	var main *awsRouteTable
	for i := range routeTables {
		table := &routeTables[i]
		if table.IsMain {
			main = table
		}
		for _, associatedSubnetID := range table.SubnetIDs {
			if associatedSubnetID == subnetID {
				return table
			}
		}
	}

	return main
}

// mergeVerifiedPublicSubnetsIntoAWSCluster adds verified public subnet IDs.
// Existing entries with IsPublic=false are left unchanged and reported as conflicts.
func mergeVerifiedPublicSubnetsIntoAWSCluster(awsCluster *awsv1.AWSCluster, publicSubnetIDs []string) publicSubnetMergeResult {
	result := publicSubnetMergeResult{}
	if len(publicSubnetIDs) == 0 {
		return result
	}

	for _, subnetID := range publicSubnetIDs {
		if existing := awsCluster.Spec.NetworkSpec.Subnets.FindByID(subnetID); existing != nil {
			if !existing.IsPublic {
				result.Conflicts = append(result.Conflicts, subnetID)
			}
			continue
		}

		awsCluster.Spec.NetworkSpec.Subnets = append(awsCluster.Spec.NetworkSpec.Subnets, awsv1.SubnetSpec{
			ID:       subnetID,
			IsPublic: true,
		})
		result.Changed = true
	}

	return result
}

func (r *InfraClusterController) emitPublicSubnetSourceEvents(unresolved []unresolvedPublicSubnet) {
	if r.Recorder == nil {
		return
	}

	for _, item := range unresolved {
		reason := eventReasonAWSClusterSubnetUnresolved
		if errors.Is(item.Err, errAWSSubnetNotPublic) {
			reason = eventReasonAWSClusterSubnetNotPublic
		}
		message := fmt.Sprintf("Failed to ensure AWSCluster public subnet for publicIP machine config (%s): %v. Check the subnet selector, VPC, and that the subnet has an active 0.0.0.0/0 route to an internet gateway.", formatSubnetSelector(item.Request.Selector), item.Err)
		for _, source := range item.Request.Sources {
			r.Recorder.Event(source, corev1.EventTypeWarning, reason, message)
		}
	}
}

func (r *InfraClusterController) emitPublicSubnetConflictEvents(awsCluster *awsv1.AWSCluster, conflicts []string) {
	if r.Recorder == nil || len(conflicts) == 0 {
		return
	}

	for _, subnetID := range conflicts {
		r.Recorder.Event(awsCluster, corev1.EventTypeWarning, eventReasonAWSClusterSubnetConflict,
			fmt.Sprintf("AWSCluster already lists subnet %q with isPublic=false; leaving it unchanged. Update AWSCluster manually if this subnet should be public.", subnetID))
	}
}

func formatSubnetSelector(selector awsSubnetSelector) string {
	if selector.ID != "" {
		return "id=" + selector.ID
	}
	parts := make([]string, 0, len(selector.Filters))
	for _, filter := range selector.Filters {
		parts = append(parts, fmt.Sprintf("%s=%s", filter.Name, strings.Join(filter.Values, ",")))
	}
	if selector.AvailabilityZone != "" {
		parts = append(parts, "availability-zone="+selector.AvailabilityZone)
	}
	return strings.Join(parts, ",")
}
