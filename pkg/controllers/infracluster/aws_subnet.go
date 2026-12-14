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
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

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

	mapiv1 "github.com/openshift/api/machine/v1"
	mapiv1beta1 "github.com/openshift/api/machine/v1beta1"
)

const (
	awsCloudCredentialsSecretName      = "aws-cloud-credentials"              //#nosec G101 -- secret name, not a credential.
	capaBootstrapCredentialsSecretName = "capa-manager-bootstrap-credentials" //#nosec G101 -- secret name, not a credential.
	awsAccessKeyIDSecretKey            = "aws_access_key_id"
	awsSecretAccessKeySecretKey        = "aws_secret_access_key" //#nosec G101 -- secret key name, not a credential.
	awsSessionTokenSecretKey           = "aws_session_token"

	eventReasonAWSClusterSubnetConflict   = "AWSClusterSubnetConflict"
	eventReasonAWSClusterSubnetUnresolved = "AWSClusterSubnetUnresolved"
	eventReasonAWSClusterSubnetNotPublic  = "AWSClusterSubnetNotPublic"

	awsClusterPublicSubnetPatchAttempts = 5
	awsEC2HTTPClientTimeout             = 30 * time.Second
	awsPublicSubnetRequeueAfter         = time.Minute
)

var (
	errAWSSubnetNotFound              = errors.New("no AWS subnets matched the selector")
	errAWSSubnetAmbiguous             = errors.New("multiple AWS subnets matched the selector")
	errAWSSubnetNotPublic             = errors.New("subnet is not public")
	errAWSTrustedVPCUnknown           = errors.New("unable to determine the trusted cluster VPC")
	errAWSTrustedVPCAmbiguous         = errors.New("control plane subnet selectors resolved to multiple VPCs")
	errAWSCredentialsSecretIncomplete = errors.New("AWS credentials secret is missing required keys")
	errAWSPublicSubnetPatchConflict   = errors.New("exhausted retries patching AWSCluster public subnets")
	errAWSPublicSubnetObjectReplaced  = errors.New("AWSCluster object was replaced during public subnet patch")
	errAWSPlatformStatusMissing       = errors.New("infrastructure AWS platform status is required to create an EC2 client")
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
	IsIPv6           bool
	Tags             map[string]string
}

// verifiedPublicSubnet is a subnet verified as publicly routed and ready to record on AWSCluster.
type verifiedPublicSubnet struct {
	ID               string
	AvailabilityZone string
	IsIPv6           bool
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

// DescribeSubnets lists EC2 subnets matching the provided filters.
func (c *sdkEC2Client) DescribeSubnets(ctx context.Context, filters []awsEC2Filter) ([]awsSubnetInfo, error) {
	input := &ec2.DescribeSubnetsInput{
		Filters: make([]*ec2.Filter, 0, len(filters)),
	}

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
		tags := make(map[string]string, len(subnet.Tags))

		for _, tag := range subnet.Tags {
			tags[aws.StringValue(tag.Key)] = aws.StringValue(tag.Value)
		}

		subnets = append(subnets, awsSubnetInfo{
			ID:               aws.StringValue(subnet.SubnetId),
			VPCID:            aws.StringValue(subnet.VpcId),
			AvailabilityZone: aws.StringValue(subnet.AvailabilityZone),
			IsIPv6:           subnetHasIPv6(subnet),
			Tags:             tags,
		})
	}

	return subnets, nil
}

// DescribeRouteTables lists route tables for a VPC.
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
		HTTPClient:  &http.Client{Timeout: awsEC2HTTPClientTimeout},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create AWS session: %w", err)
	}

	return &sdkEC2Client{client: ec2.New(sess)}, nil
}

func subnetHasIPv6(subnet *ec2.Subnet) bool {
	if subnet == nil {
		return false
	}

	for _, assoc := range subnet.Ipv6CidrBlockAssociationSet {
		if aws.StringValue(assoc.Ipv6CidrBlock) != "" {
			return true
		}
	}

	return false
}

func (r *InfraClusterController) getOrCreateAWSEC2Client(ctx context.Context) (awsEC2Client, error) {
	if r.AWSEC2Client != nil {
		return r.AWSEC2Client, nil
	}

	if r.Infra.Status.PlatformStatus == nil || r.Infra.Status.PlatformStatus.AWS == nil {
		return nil, errAWSPlatformStatusMissing
	}

	region := r.Infra.Status.PlatformStatus.AWS.Region

	secret, err := r.getAWSCredentialsSecret(ctx)
	if err != nil {
		return nil, err
	}

	return newAWSEC2ClientFromSecret(region, secret)
}

func (r *InfraClusterController) getAWSCredentialsSecret(ctx context.Context) (*corev1.Secret, error) {
	// Prefer CAPA bootstrap credentials: that CredentialsRequest includes
	// ec2:DescribeRouteTables needed for public-subnet verification.
	secret := &corev1.Secret{}
	capaKey := client.ObjectKey{Namespace: r.CAPINamespace, Name: capaBootstrapCredentialsSecretName}

	if err := r.Get(ctx, capaKey, secret); err == nil {
		return secret, nil
	} else if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get Cluster API AWS credentials secret: %w", err)
	}

	mapiKey := client.ObjectKey{Namespace: r.MAPINamespace, Name: awsCloudCredentialsSecretName}

	if err := r.Get(ctx, mapiKey, secret); err != nil {
		return nil, fmt.Errorf("failed to get AWS credentials secret %q or %q: %w", capaKey, mapiKey, err)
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

	verified, unresolved, transientErr := r.resolveAndVerifyPublicSubnets(ctx, log, ec2Client, requests)
	r.emitPublicSubnetSourceEvents(unresolved)

	if len(verified) > 0 {
		if err := r.applyVerifiedPublicSubnets(ctx, log, awsCluster, verified); err != nil {
			return err
		}
	}

	// Return transient EC2 failures so the caller can requeue without blocking readiness.
	if transientErr != nil {
		return transientErr
	}

	return nil
}

func (r *InfraClusterController) applyVerifiedPublicSubnets(ctx context.Context, log logr.Logger, awsCluster *awsv1.AWSCluster, verified []verifiedPublicSubnet) error {
	// New objects are mutated in memory; the caller creates them afterwards.
	if awsCluster.ResourceVersion == "" {
		mergeResult := mergeVerifiedPublicSubnetsIntoAWSCluster(awsCluster, verified)
		r.emitPublicSubnetConflictEvents(awsCluster, mergeResult.Conflicts)

		if mergeResult.Changed {
			log.Info("Prepared AWSCluster with verified public subnets required by machines with publicIP", "subnets", verifiedSubnetIDs(verified))
		}

		return nil
	}

	originalUID := awsCluster.UID

	for attempt := 0; attempt < awsClusterPublicSubnetPatchAttempts; attempt++ {
		if attempt > 0 {
			if err := r.Get(ctx, client.ObjectKeyFromObject(awsCluster), awsCluster); err != nil {
				return fmt.Errorf("failed to refresh AWSCluster before public subnet patch retry: %w", err)
			}

			if awsCluster.UID != originalUID {
				return fmt.Errorf("%w: expected UID %s, observed %s", errAWSPublicSubnetObjectReplaced, originalUID, awsCluster.UID)
			}
		}

		if awsCluster.Annotations[clusterv1.ManagedByAnnotation] != managedByAnnotationValueClusterCAPIOperatorInfraClusterController {
			log.Info("Skipping AWSCluster public subnet patch; managed-by annotation no longer owned by this controller")

			return nil
		}

		awsClusterPatchBase := awsCluster.DeepCopy()
		mergeResult := mergeVerifiedPublicSubnetsIntoAWSCluster(awsCluster, verified)
		r.emitPublicSubnetConflictEvents(awsCluster, mergeResult.Conflicts)

		if !mergeResult.Changed {
			return nil
		}

		err := r.Patch(ctx, awsCluster, client.MergeFromWithOptions(awsClusterPatchBase, client.MergeFromWithOptimisticLock{}))
		if err == nil {
			log.Info("Updated AWSCluster with verified public subnets required by machines with publicIP", "subnets", verifiedSubnetIDs(verified))

			return nil
		}

		if !apierrors.IsConflict(err) {
			return fmt.Errorf("failed to patch AWSCluster public subnets: %w", err)
		}
	}

	return errAWSPublicSubnetPatchConflict
}

func verifiedSubnetIDs(verified []verifiedPublicSubnet) []string {
	ids := make([]string, 0, len(verified))
	for _, subnet := range verified {
		ids = append(ids, subnet.ID)
	}

	return ids
}

func (r *InfraClusterController) collectPublicSubnetRequests(ctx context.Context) ([]publicSubnetRequest, error) {
	requestsByKey := map[string]*publicSubnetRequest{}

	if err := r.collectMAPIPublicSubnetRequests(ctx, requestsByKey); err != nil {
		return nil, err
	}

	if err := r.collectCAPIPublicSubnetRequests(ctx, requestsByKey); err != nil {
		return nil, err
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

func (r *InfraClusterController) collectMAPIPublicSubnetRequests(ctx context.Context, requestsByKey map[string]*publicSubnetRequest) error {
	machineList := &mapiv1beta1.MachineList{}
	if err := r.List(ctx, machineList, client.InNamespace(r.MAPINamespace)); err != nil {
		return fmt.Errorf("failed to list Machine API machines: %w", err)
	}

	for i := range machineList.Items {
		machine := &machineList.Items[i]

		providerSpec, err := unmarshalAWSMAPIProviderSpec(machine.Spec.ProviderSpec.Value)
		if err != nil {
			return fmt.Errorf("failed to unmarshal providerSpec for Machine API machine %q: %w", machine.Name, err)
		}

		addPublicSubnetRequest(requestsByKey, selectorFromMAPIProviderSpec(providerSpec), machine)
	}

	machineSetList := &mapiv1beta1.MachineSetList{}
	if err := r.List(ctx, machineSetList, client.InNamespace(r.MAPINamespace)); err != nil {
		return fmt.Errorf("failed to list Machine API machinesets: %w", err)
	}

	for i := range machineSetList.Items {
		machineSet := &machineSetList.Items[i]

		providerSpec, err := unmarshalAWSMAPIProviderSpec(machineSet.Spec.Template.Spec.ProviderSpec.Value)
		if err != nil {
			return fmt.Errorf("failed to unmarshal providerSpec for Machine API machineset %q: %w", machineSet.Name, err)
		}

		addPublicSubnetRequest(requestsByKey, selectorFromMAPIProviderSpec(providerSpec), machineSet)
	}

	return nil
}

func (r *InfraClusterController) collectCAPIPublicSubnetRequests(ctx context.Context, requestsByKey map[string]*publicSubnetRequest) error {
	awsMachineList := &awsv1.AWSMachineList{}
	if err := r.List(ctx, awsMachineList, client.InNamespace(r.CAPINamespace)); err != nil {
		return fmt.Errorf("failed to list Cluster API AWSMachines: %w", err)
	}

	for i := range awsMachineList.Items {
		awsMachine := &awsMachineList.Items[i]
		addPublicSubnetRequest(requestsByKey, selectorFromCAPIMachineSpec(&awsMachine.Spec), awsMachine)
	}

	awsMachineTemplateList := &awsv1.AWSMachineTemplateList{}
	if err := r.List(ctx, awsMachineTemplateList, client.InNamespace(r.CAPINamespace)); err != nil {
		return fmt.Errorf("failed to list Cluster API AWSMachineTemplates: %w", err)
	}

	for i := range awsMachineTemplateList.Items {
		template := &awsMachineTemplateList.Items[i]
		addPublicSubnetRequest(requestsByKey, selectorFromCAPIMachineSpec(&template.Spec.Template.Spec), template)
	}

	return nil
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
	normalized := awsSubnetSelector{
		ID:               selector.ID,
		AvailabilityZone: selector.AvailabilityZone,
		Filters:          append([]awsEC2Filter(nil), selector.Filters...),
	}

	sort.Slice(normalized.Filters, func(i, j int) bool {
		if normalized.Filters[i].Name != normalized.Filters[j].Name {
			return normalized.Filters[i].Name < normalized.Filters[j].Name
		}

		return strings.Join(normalized.Filters[i].Values, "\x00") < strings.Join(normalized.Filters[j].Values, "\x00")
	})

	for i := range normalized.Filters {
		normalized.Filters[i].Values = append([]string(nil), normalized.Filters[i].Values...)
		sort.Strings(normalized.Filters[i].Values)
	}

	encoded, err := json.Marshal(normalized)
	if err != nil {
		// Encoding only fails on unsupported types; keep a deterministic fallback.
		return fmt.Sprintf("%#v", normalized)
	}

	return string(encoded)
}

type unresolvedPublicSubnet struct {
	Request publicSubnetRequest
	Err     error
}

func (r *InfraClusterController) resolveAndVerifyPublicSubnets(ctx context.Context, log logr.Logger, ec2Client awsEC2Client, requests []publicSubnetRequest) ([]verifiedPublicSubnet, []unresolvedPublicSubnet, error) {
	trustedVPC, err := r.discoverTrustedVPCID(ctx, ec2Client)
	if err != nil {
		return nil, unresolvedRequestsWithError(requests, err), err
	}

	routeTables, err := ec2Client.DescribeRouteTables(ctx, trustedVPC)
	if err != nil {
		routeErr := fmt.Errorf("failed to describe route tables for VPC %q: %w", trustedVPC, err)

		return nil, unresolvedRequestsWithError(requests, routeErr), routeErr
	}

	verifiedByID := map[string]verifiedPublicSubnet{}

	var unresolved []unresolvedPublicSubnet

	var transientErrs []error

	for _, request := range requests {
		candidates, err := resolveSubnetSelectorCandidates(ctx, ec2Client, trustedVPC, request.Selector)
		if err != nil {
			if isTransientAWSSubnetError(err) {
				transientErrs = append(transientErrs, err)
			}

			unresolved = append(unresolved, unresolvedPublicSubnet{Request: request, Err: err})
			log.Info("Unable to resolve publicIP subnet selector", "error", err, "selector", request.Selector)

			continue
		}

		if !recordVerifiedPublicCandidates(verifiedByID, routeTables, candidates) {
			unresolved = append(unresolved, unresolvedPublicSubnet{
				Request: request,
				Err:     fmt.Errorf("%w for selector %s", errAWSSubnetNotPublic, formatSubnetSelector(request.Selector)),
			})
			log.Info("Resolved subnet(s) for publicIP machine are not publicly routed", "selector", request.Selector, "candidates", len(candidates))
		}
	}

	result := sortedVerifiedPublicSubnets(verifiedByID)

	if len(transientErrs) > 0 {
		return result, unresolved, errors.Join(transientErrs...)
	}

	return result, unresolved, nil
}

func recordVerifiedPublicCandidates(verifiedByID map[string]verifiedPublicSubnet, routeTables []awsRouteTable, candidates []awsSubnetInfo) bool {
	matchedPublic := false

	for _, subnet := range candidates {
		if !isSubnetPublicByRouteTables(routeTables, subnet.ID) {
			continue
		}

		verifiedByID[subnet.ID] = verifiedPublicSubnet{
			ID:               subnet.ID,
			AvailabilityZone: subnet.AvailabilityZone,
			IsIPv6:           subnet.IsIPv6,
		}
		matchedPublic = true
	}

	return matchedPublic
}

func sortedVerifiedPublicSubnets(verifiedByID map[string]verifiedPublicSubnet) []verifiedPublicSubnet {
	result := make([]verifiedPublicSubnet, 0, len(verifiedByID))
	for _, subnet := range verifiedByID {
		result = append(result, subnet)
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].ID < result[j].ID
	})

	return result
}

func unresolvedRequestsWithError(requests []publicSubnetRequest, err error) []unresolvedPublicSubnet {
	if len(requests) == 0 || err == nil {
		return nil
	}

	unresolved := make([]unresolvedPublicSubnet, 0, len(requests))
	for _, request := range requests {
		unresolved = append(unresolved, unresolvedPublicSubnet{Request: request, Err: err})
	}

	return unresolved
}

func isTransientAWSSubnetError(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, errAWSSubnetNotFound) ||
		errors.Is(err, errAWSSubnetAmbiguous) ||
		errors.Is(err, errAWSSubnetNotPublic) {
		return false
	}

	return true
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

		matchedVPCs, err := resolveSelectorVPCIds(ctx, ec2Client, *selector)
		if err != nil {
			if errors.Is(err, errAWSTrustedVPCAmbiguous) {
				return "", err
			}

			continue
		}

		vpcIDs = vpcIDs.Union(matchedVPCs)
	}

	if vpcIDs.Len() == 0 {
		matchedVPCs, err := r.discoverTrustedVPCIDsFromCPMS(ctx, ec2Client)
		if err != nil {
			return "", err
		}

		vpcIDs = vpcIDs.Union(matchedVPCs)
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

func (r *InfraClusterController) discoverTrustedVPCIDsFromCPMS(ctx context.Context, ec2Client awsEC2Client) (sets.Set[string], error) {
	cpms, err := r.getActiveCPMS(ctx, r.Client)
	if err != nil {
		return nil, fmt.Errorf("failed to get active control plane machine set for VPC discovery: %w", err)
	}

	if cpms == nil {
		return sets.New[string](), nil
	}

	selectors, err := subnetSelectorsFromCPMS(cpms)
	if err != nil {
		return nil, err
	}

	if len(selectors) == 0 {
		return sets.New[string](), nil
	}

	vpcIDs := sets.New[string]()

	var resolveErrs []error

	for _, selector := range selectors {
		matchedVPCs, resolveErr := resolveSelectorVPCIds(ctx, ec2Client, selector)
		if resolveErr != nil {
			if errors.Is(resolveErr, errAWSTrustedVPCAmbiguous) {
				return nil, resolveErr
			}

			resolveErrs = append(resolveErrs, resolveErr)

			continue
		}

		vpcIDs = vpcIDs.Union(matchedVPCs)
	}

	if vpcIDs.Len() == 0 && len(resolveErrs) > 0 {
		return nil, fmt.Errorf("failed to resolve control plane machine set subnet for VPC discovery: %w", errors.Join(resolveErrs...))
	}

	return vpcIDs, nil
}

// subnetSelectorsFromCPMS collects effective subnet selectors from CPMS.
// When AWS failure domains define subnets, those override the template ProviderSpec subnet.
func subnetSelectorsFromCPMS(cpms *mapiv1.ControlPlaneMachineSet) ([]awsSubnetSelector, error) {
	if cpms == nil || cpms.Spec.Template.OpenShiftMachineV1Beta1Machine == nil {
		return nil, nil
	}

	template := cpms.Spec.Template.OpenShiftMachineV1Beta1Machine
	selectorsByKey := map[string]awsSubnetSelector{}

	if template.FailureDomains != nil && template.FailureDomains.AWS != nil {
		for _, domain := range *template.FailureDomains.AWS {
			if selector := selectorFromCPMSAWSFailureDomain(domain); selector != nil {
				selectorsByKey[subnetSelectorKey(*selector)] = *selector
			}
		}
	}

	if len(selectorsByKey) == 0 {
		providerSpec, err := unmarshalAWSMAPIProviderSpec(template.Spec.ProviderSpec.Value)
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal control plane machine set providerSpec: %w", err)
		}

		if selector := subnetSelectorFromMAPISubnet(providerSpec); selector != nil {
			selectorsByKey[subnetSelectorKey(*selector)] = *selector
		}
	}

	selectors := make([]awsSubnetSelector, 0, len(selectorsByKey))
	for _, selector := range selectorsByKey {
		selectors = append(selectors, selector)
	}

	sort.Slice(selectors, func(i, j int) bool {
		return subnetSelectorKey(selectors[i]) < subnetSelectorKey(selectors[j])
	})

	return selectors, nil
}

func selectorFromCPMSAWSFailureDomain(domain mapiv1.AWSFailureDomain) *awsSubnetSelector {
	if domain.Subnet == nil {
		return nil
	}

	selector := &awsSubnetSelector{
		AvailabilityZone: domain.Placement.AvailabilityZone,
	}

	switch domain.Subnet.Type {
	case mapiv1.AWSIDReferenceType:
		if domain.Subnet.ID != nil {
			selector.ID = *domain.Subnet.ID
		}
	case mapiv1.AWSFiltersReferenceType:
		if domain.Subnet.Filters != nil {
			for _, filter := range *domain.Subnet.Filters {
				selector.Filters = append(selector.Filters, awsEC2Filter{
					Name:   filter.Name,
					Values: append([]string(nil), filter.Values...),
				})
			}
		}
	default:
		// ARN references are not usable with DescribeSubnets filters.
		return nil
	}

	if selector.ID == "" && len(selector.Filters) == 0 {
		return nil
	}

	return selector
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

func buildSubnetDescribeFilters(trustedVPC string, selector awsSubnetSelector) []awsEC2Filter {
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

	return filters
}

// resolveSubnetSelectorCandidates returns all subnets matching the selector in the trusted VPC.
// Filter-only CAPA selectors may match multiple AZs; CAPA later filters by failure domain.
func resolveSubnetSelectorCandidates(ctx context.Context, ec2Client awsEC2Client, trustedVPC string, selector awsSubnetSelector) ([]awsSubnetInfo, error) {
	subnets, err := ec2Client.DescribeSubnets(ctx, buildSubnetDescribeFilters(trustedVPC, selector))
	if err != nil {
		return nil, fmt.Errorf("failed to describe subnets for selector %s: %w", formatSubnetSelector(selector), err)
	}

	if len(subnets) == 0 {
		return nil, fmt.Errorf("%w: %#v", errAWSSubnetNotFound, selector)
	}

	// Explicit IDs must resolve uniquely.
	if selector.ID != "" && len(subnets) != 1 {
		return nil, fmt.Errorf("%w: %#v matched %d subnets", errAWSSubnetAmbiguous, selector, len(subnets))
	}

	return subnets, nil
}

// resolveSelectorVPCIds resolves a subnet selector to the distinct VPC IDs of matching subnets.
// Multiple subnets in the same VPC are accepted; matches that span multiple VPCs are rejected.
func resolveSelectorVPCIds(ctx context.Context, ec2Client awsEC2Client, selector awsSubnetSelector) (sets.Set[string], error) {
	subnets, err := resolveSubnetSelectorCandidates(ctx, ec2Client, "", selector)
	if err != nil {
		return nil, err
	}

	vpcIDs := sets.New[string]()

	for _, subnet := range subnets {
		if subnet.VPCID != "" {
			vpcIDs.Insert(subnet.VPCID)
		}
	}

	switch vpcIDs.Len() {
	case 0:
		return nil, fmt.Errorf("%w: %#v matched subnets without a VPC ID", errAWSTrustedVPCUnknown, selector)
	case 1:
		return vpcIDs, nil
	default:
		return nil, fmt.Errorf("%w: %#v matched multiple VPCs %v", errAWSTrustedVPCAmbiguous, selector, sets.List(vpcIDs))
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

// mergeVerifiedPublicSubnetsIntoAWSCluster adds verified public subnets.
// Existing entries with IsPublic=false are left unchanged and reported as conflicts.
func mergeVerifiedPublicSubnetsIntoAWSCluster(awsCluster *awsv1.AWSCluster, publicSubnets []verifiedPublicSubnet) publicSubnetMergeResult {
	result := publicSubnetMergeResult{}
	if len(publicSubnets) == 0 {
		return result
	}

	for _, subnet := range publicSubnets {
		if existing := awsCluster.Spec.NetworkSpec.Subnets.FindByID(subnet.ID); existing != nil {
			if !existing.IsPublic {
				result.Conflicts = append(result.Conflicts, subnet.ID)
			}

			continue
		}

		awsCluster.Spec.NetworkSpec.Subnets = append(awsCluster.Spec.NetworkSpec.Subnets, awsv1.SubnetSpec{
			ID:               subnet.ID,
			AvailabilityZone: subnet.AvailabilityZone,
			IsPublic:         true,
			IsIPv6:           subnet.IsIPv6,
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
		parts = append(parts, fmt.Sprintf("%s=%v", filter.Name, filter.Values))
	}

	if selector.AvailabilityZone != "" {
		parts = append(parts, "availability-zone="+selector.AvailabilityZone)
	}

	return strings.Join(parts, ",")
}
