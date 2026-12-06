/*
Copyright 2024 Red Hat, Inc.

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
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	cerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	awsv1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	configv1 "github.com/openshift/api/config/v1"
	mapiv1beta1 "github.com/openshift/api/machine/v1beta1"
)

var (
	// ErrNoControlPlaneLoadBalancerConfigured indicates there is no control plane load balancer configuration present.
	ErrNoControlPlaneLoadBalancerConfigured = errors.New("no control plane load balancer configured")
	// ErrNilProviderSpec indicates a nil provider spec raw extension.
	ErrNilProviderSpec = errors.New("provider spec is nil")
	// ErrInvalidNumberOfControlPlaneLoadBalancers indicates an invalid number of control plane load balancers has been configured.
	ErrInvalidNumberOfControlPlaneLoadBalancers = errors.New("invalid number of control plane load balancers")
	// ErrUnsupportedLoadBalancerType indicates an unsupported load balancer type.
	ErrUnsupportedLoadBalancerType = errors.New("unsupported load balancer type")
)

// ensureAWSCluster ensures the AWSCluster cluster object exists.
func (r *InfraClusterController) ensureAWSCluster(ctx context.Context, log logr.Logger) (client.Object, error) {
	awsCluster := &awsv1.AWSCluster{ObjectMeta: metav1.ObjectMeta{
		Name:      r.Infra.Status.InfrastructureName,
		Namespace: r.CAPINamespace,
	}}

	// Checking whether InfraCluster object exists. If it doesn't, create it.
	if err := r.Get(ctx, client.ObjectKeyFromObject(awsCluster), awsCluster); err != nil && !cerrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get InfraCluster: %w", err)
	} else if err == nil {
		if err := r.ensureAWSClusterPublicSubnets(ctx, log, awsCluster); err != nil {
			return nil, fmt.Errorf("failed to ensure AWSCluster public subnets: %w", err)
		}

		return awsCluster, nil
	}

	log = log.WithValues("AWSCluster", klog.KObj(awsCluster))
	log.Info("AWSCluster does not exist, creating it")

	apiURL, err := url.Parse(r.Infra.Status.APIServerInternalURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse apiURL: %w", err)
	}

	port, err := strconv.ParseInt(apiURL.Port(), 10, 32)
	if err != nil {
		return nil, fmt.Errorf("failed to parse apiURL port: %w", err)
	}

	if r.Infra.Status.PlatformStatus == nil {
		return nil, fmt.Errorf("infrastructure PlatformStatus should not be nil: %w", err)
	}

	providerSpec, err := r.getAWSMAPIProviderSpec(ctx, r.Client)
	if err != nil {
		return nil, fmt.Errorf("unable to obtain MAPI ProviderSpec: %w", err)
	}

	awsCluster, err = r.newAWSCluster(providerSpec, apiURL, int32(port), r.Infra.Status.PlatformStatus.AWS.IPFamily)
	if err != nil {
		return nil, fmt.Errorf("failed to get AWSCluster: %w", err)
	}

	publicSubnetIDs, err := r.collectAWSPublicSubnetIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to collect public subnet IDs: %w", err)
	}

	mergePublicSubnetsIntoAWSCluster(awsCluster, publicSubnetIDs)

	if err := r.Create(ctx, awsCluster); err != nil {
		return nil, fmt.Errorf("failed to create AWSCluster: %w", err)
	}

	log.Info("AWSCluster successfully created")

	return awsCluster, nil
}

func (r *InfraClusterController) newAWSCluster(providerSpec *mapiv1beta1.AWSMachineProviderConfig, apiURL *url.URL, port int32, ipFamily configv1.IPFamilyType) (*awsv1.AWSCluster, error) {
	controlPlaneLoadBalancer, secondaryControlPlaneLoadBalancer, err := extractLoadBalancerConfigFromMAPIAWSProviderSpec(providerSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to extract control plane load balancer configuration: %w", err)
	}

	target := &awsv1.AWSCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      r.Infra.Status.InfrastructureName,
			Namespace: r.CAPINamespace,
			// The ManagedBy Annotation is set so CAPI infra providers ignore the InfraCluster object,
			// as that's managed externally, in this case by this controller.
			Annotations: map[string]string{
				clusterv1.ManagedByAnnotation: managedByAnnotationValueClusterCAPIOperatorInfraClusterController,
			},
		},
		Spec: awsv1.AWSClusterSpec{
			Region: r.Infra.Status.PlatformStatus.AWS.Region,
			ControlPlaneEndpoint: clusterv1beta1.APIEndpoint{
				Host: apiURL.Hostname(),
				Port: port,
			},
			// This default IdentityRef will be created by the controlleridentitycreator controller.
			// Leaving it as nil works the same as this value, but fills the log with log messages
			// about the field being nil. Setting it also makes it more obvious how CAPA's configured.
			// We also hard-code this to be the ControllerIdentity since that's the only Identity method we support right now.
			IdentityRef: &awsv1.AWSIdentityReference{
				Kind: awsv1.ControllerIdentityKind,
				Name: "default",
			},
			// Set control plane load balancer configuration extracted from MAPI machines
			ControlPlaneLoadBalancer:          controlPlaneLoadBalancer,
			SecondaryControlPlaneLoadBalancer: secondaryControlPlaneLoadBalancer,
		},
	}

	// CAPA requires the VPC IPv6 block to be set to assign primary IPv6 addresses to instances.
	// This is only applicable to IPv6 primary, but we set it for both dual-stack families
	// to indicate that the VPC has IPv6 addressing enabled.
	if ipFamily == configv1.DualStackIPv4Primary || ipFamily == configv1.DualStackIPv6Primary {
		target.Spec.NetworkSpec.VPC.IPv6 = &awsv1.IPv6{}
	}

	return target, nil
}

// ensureAWSClusterPublicSubnets ensures AWSCluster lists every subnet used by machines with
// publicIP: true as IsPublic. CAPA refuses to launch such instances unless the subnet is present
// on AWSCluster with IsPublic=true.
func (r *InfraClusterController) ensureAWSClusterPublicSubnets(ctx context.Context, log logr.Logger, awsCluster *awsv1.AWSCluster) error {
	// Only manage network.subnets when this controller owns the AWSCluster.
	if awsCluster.Annotations[clusterv1.ManagedByAnnotation] != managedByAnnotationValueClusterCAPIOperatorInfraClusterController {
		return nil
	}

	publicSubnetIDs, err := r.collectAWSPublicSubnetIDs(ctx)
	if err != nil {
		return err
	}

	if len(publicSubnetIDs) == 0 {
		return nil
	}

	awsClusterPatchBase := awsCluster.DeepCopy()
	if !mergePublicSubnetsIntoAWSCluster(awsCluster, publicSubnetIDs) {
		return nil
	}

	if err := r.Patch(ctx, awsCluster, client.MergeFrom(awsClusterPatchBase)); err != nil {
		return fmt.Errorf("failed to patch AWSCluster public subnets: %w", err)
	}

	log.Info("Updated AWSCluster with public subnets required by machines with publicIP", "subnets", publicSubnetIDs)

	return nil
}

// collectAWSPublicSubnetIDs returns the unique set of subnet IDs referenced by MAPI and CAPI
// machine configs that request a public IP.
func (r *InfraClusterController) collectAWSPublicSubnetIDs(ctx context.Context) ([]string, error) {
	subnetIDs := sets.New[string]()

	if err := r.collectPublicSubnetIDsFromMAPIMachines(ctx, subnetIDs); err != nil {
		return nil, err
	}

	if err := r.collectPublicSubnetIDsFromMAPIMachineSets(ctx, subnetIDs); err != nil {
		return nil, err
	}

	if err := r.collectPublicSubnetIDsFromAWSMachines(ctx, subnetIDs); err != nil {
		return nil, err
	}

	if err := r.collectPublicSubnetIDsFromAWSMachineTemplates(ctx, subnetIDs); err != nil {
		return nil, err
	}

	result := sets.List(subnetIDs)
	sort.Strings(result)

	return result, nil
}

func (r *InfraClusterController) collectPublicSubnetIDsFromMAPIMachines(ctx context.Context, subnetIDs sets.Set[string]) error {
	machineList := &mapiv1beta1.MachineList{}
	if err := r.List(ctx, machineList, client.InNamespace(r.MAPINamespace)); err != nil {
		return fmt.Errorf("failed to list Machine API machines: %w", err)
	}

	for i := range machineList.Items {
		providerSpec, err := unmarshalAWSMAPIProviderSpec(machineList.Items[i].Spec.ProviderSpec.Value)
		if err != nil {
			return fmt.Errorf("failed to unmarshal providerSpec for Machine API machine %q: %w", machineList.Items[i].Name, err)
		}

		addPublicSubnetIDFromMAPIProviderSpec(subnetIDs, providerSpec)
	}

	return nil
}

func (r *InfraClusterController) collectPublicSubnetIDsFromMAPIMachineSets(ctx context.Context, subnetIDs sets.Set[string]) error {
	machineSetList := &mapiv1beta1.MachineSetList{}
	if err := r.List(ctx, machineSetList, client.InNamespace(r.MAPINamespace)); err != nil {
		return fmt.Errorf("failed to list Machine API machinesets: %w", err)
	}

	for i := range machineSetList.Items {
		providerSpec, err := unmarshalAWSMAPIProviderSpec(machineSetList.Items[i].Spec.Template.Spec.ProviderSpec.Value)
		if err != nil {
			return fmt.Errorf("failed to unmarshal providerSpec for Machine API machineset %q: %w", machineSetList.Items[i].Name, err)
		}

		addPublicSubnetIDFromMAPIProviderSpec(subnetIDs, providerSpec)
	}

	return nil
}

func (r *InfraClusterController) collectPublicSubnetIDsFromAWSMachines(ctx context.Context, subnetIDs sets.Set[string]) error {
	awsMachineList := &awsv1.AWSMachineList{}
	if err := r.List(ctx, awsMachineList, client.InNamespace(r.CAPINamespace)); err != nil {
		return fmt.Errorf("failed to list Cluster API AWSMachines: %w", err)
	}

	for i := range awsMachineList.Items {
		addPublicSubnetIDFromCAPIMachineSpec(subnetIDs, &awsMachineList.Items[i].Spec)
	}

	return nil
}

func (r *InfraClusterController) collectPublicSubnetIDsFromAWSMachineTemplates(ctx context.Context, subnetIDs sets.Set[string]) error {
	awsMachineTemplateList := &awsv1.AWSMachineTemplateList{}
	if err := r.List(ctx, awsMachineTemplateList, client.InNamespace(r.CAPINamespace)); err != nil {
		return fmt.Errorf("failed to list Cluster API AWSMachineTemplates: %w", err)
	}

	for i := range awsMachineTemplateList.Items {
		addPublicSubnetIDFromCAPIMachineSpec(subnetIDs, &awsMachineTemplateList.Items[i].Spec.Template.Spec)
	}

	return nil
}

func unmarshalAWSMAPIProviderSpec(raw *runtime.RawExtension) (*mapiv1beta1.AWSMachineProviderConfig, error) {
	if raw == nil || len(raw.Raw) == 0 {
		return &mapiv1beta1.AWSMachineProviderConfig{}, nil
	}

	providerSpec := &mapiv1beta1.AWSMachineProviderConfig{}
	if err := yaml.Unmarshal(raw.Raw, providerSpec); err != nil {
		return nil, fmt.Errorf("unable to unmarshal AWS providerSpec: %w", err)
	}

	return providerSpec, nil
}

func addPublicSubnetIDFromMAPIProviderSpec(subnetIDs sets.Set[string], providerSpec *mapiv1beta1.AWSMachineProviderConfig) {
	if providerSpec == nil || !ptr.Deref(providerSpec.PublicIP, false) {
		return
	}

	if providerSpec.Subnet.ID == nil || *providerSpec.Subnet.ID == "" {
		return
	}

	subnetIDs.Insert(*providerSpec.Subnet.ID)
}

func addPublicSubnetIDFromCAPIMachineSpec(subnetIDs sets.Set[string], spec *awsv1.AWSMachineSpec) {
	if spec == nil || !ptr.Deref(spec.PublicIP, false) {
		return
	}

	if spec.Subnet == nil || spec.Subnet.ID == nil || *spec.Subnet.ID == "" {
		return
	}

	subnetIDs.Insert(*spec.Subnet.ID)
}

// mergePublicSubnetsIntoAWSCluster adds the given subnet IDs to awsCluster.Spec.NetworkSpec.Subnets
// with IsPublic=true. Existing entries are preserved; matching IDs are marked public.
// Returns true when the AWSCluster was modified.
func mergePublicSubnetsIntoAWSCluster(awsCluster *awsv1.AWSCluster, publicSubnetIDs []string) bool {
	if len(publicSubnetIDs) == 0 {
		return false
	}

	changed := false

	for _, subnetID := range publicSubnetIDs {
		if existing := awsCluster.Spec.NetworkSpec.Subnets.FindByID(subnetID); existing != nil {
			if !existing.IsPublic {
				existing.IsPublic = true
				changed = true
			}

			continue
		}

		awsCluster.Spec.NetworkSpec.Subnets = append(awsCluster.Spec.NetworkSpec.Subnets, awsv1.SubnetSpec{
			ID:       subnetID,
			IsPublic: true,
		})
		changed = true
	}

	return changed
}

func (r *InfraClusterController) getAWSMAPIProviderSpec(ctx context.Context, cl client.Client) (*mapiv1beta1.AWSMachineProviderConfig, error) {
	return getMAPIProviderSpec[mapiv1beta1.AWSMachineProviderConfig](ctx, cl, r.getRawMAPIProviderSpec)
}

// extractLoadBalancerConfigFromMAPIAWSProviderSpec extracts one or two control plane load balancers from a MAPI machine's provider spec.
// When two load balancers are present, the one whose name ends with "-int" is preferred as the primary (internal).
// The primary load balancer scheme is set to internal, secondary to internet-facing.
// Returns an error if zero or more than two load balancers are defined.
func extractLoadBalancerConfigFromMAPIAWSProviderSpec(providerSpec *mapiv1beta1.AWSMachineProviderConfig) (*awsv1.AWSLoadBalancerSpec, *awsv1.AWSLoadBalancerSpec, error) {
	if providerSpec == nil {
		return nil, nil, ErrNilProviderSpec
	}

	switch len(providerSpec.LoadBalancers) {
	case 0:
		return nil, nil, ErrNoControlPlaneLoadBalancerConfigured
	case 1:
		lbPrimary := providerSpec.LoadBalancers[0]

		lbType, err := convertMAPILoadBalancerTypeToCAPI(lbPrimary.Type)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to convert load balancer type: %w", err)
		}

		return &awsv1.AWSLoadBalancerSpec{
			Name:             &lbPrimary.Name,
			LoadBalancerType: lbType,
			Scheme:           &awsv1.ELBSchemeInternal,
		}, nil, nil
	case 2:
		lbFirst := providerSpec.LoadBalancers[0]
		lbSecond := providerSpec.LoadBalancers[1]
		// Prefer the load balancer with "-int" suffix as primary when two are present.
		if strings.HasSuffix(lbSecond.Name, "-int") && !strings.HasSuffix(lbFirst.Name, "-int") {
			lbFirst, lbSecond = lbSecond, lbFirst
		}

		lbTypeFirst, err := convertMAPILoadBalancerTypeToCAPI(lbFirst.Type)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to convert load balancer type: %w", err)
		}

		lbTypeSecond, err := convertMAPILoadBalancerTypeToCAPI(lbSecond.Type)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to convert load balancer type: %w", err)
		}

		return &awsv1.AWSLoadBalancerSpec{
				Name:             &lbFirst.Name,
				LoadBalancerType: lbTypeFirst,
				Scheme:           &awsv1.ELBSchemeInternal,
			}, &awsv1.AWSLoadBalancerSpec{
				Name:             &lbSecond.Name,
				LoadBalancerType: lbTypeSecond,
				Scheme:           &awsv1.ELBSchemeInternetFacing,
			}, nil
	default:
		return nil, nil, fmt.Errorf("%w: expected 1 or 2, got %d", ErrInvalidNumberOfControlPlaneLoadBalancers, len(providerSpec.LoadBalancers))
	}
}

// convertMAPILoadBalancerTypeToCAPI converts MAPI AWSLoadBalancerType to CAPI LoadBalancerType.
func convertMAPILoadBalancerTypeToCAPI(mapiType mapiv1beta1.AWSLoadBalancerType) (awsv1.LoadBalancerType, error) {
	switch mapiType {
	case mapiv1beta1.ClassicLoadBalancerType:
		return awsv1.LoadBalancerTypeClassic, nil
	case mapiv1beta1.NetworkLoadBalancerType:
		return awsv1.LoadBalancerTypeNLB, nil
	default:
		return "", fmt.Errorf("%w: unknown load balancer type: %s", ErrUnsupportedLoadBalancerType, mapiType)
	}
}
