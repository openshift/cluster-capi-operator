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
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"

	mapiv1beta1 "github.com/openshift/api/machine/v1beta1"
	"github.com/openshift/cluster-capi-operator/pkg/conversion/consts"
	"github.com/openshift/cluster-capi-operator/pkg/util"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	vspherev1 "sigs.k8s.io/cluster-api-provider-vsphere/api/govmomi/v1beta1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

var (
	vsphereDataDiskNamePattern = regexp.MustCompile(`^[a-zA-Z0-9]([-_a-zA-Z0-9]*[a-zA-Z0-9])?$`)
	vsphereTagIDPattern        = regexp.MustCompile(`^(urn):(vmomi):(InventoryServiceTag):([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}):([^:]+)$`)

	errCAPIMachineVSphereMachineVSphereClusterCannotBeNil            = errors.New("provided Machine, VSphereMachine and VSphereCluster can not be nil")
	errCAPIMachineSetVSphereMachineTemplateVSphereClusterCannotBeNil = errors.New("provided MachineSet, VSphereMachineTemplate and VSphereCluster can not be nil")
)

const (
	errUnsupportedCAPVProvisioningMode = "unable to convert provisioning mode, unknown value"
	errUnsupportedCAPVCloneMode        = "unable to convert clone mode, unknown value"
	vsphereCredentialsSecretName       = "vsphere-cloud-credentials" //#nosec G101 -- False positive, not actually a credential.
	// Matches validateVSphereNetwork in Machine API Operator pkg/webhooks/machine_webhook.go.
	maxMAPIVSphereNetworkDevices = 10
)

// ipamKindToResource maps IPAM API group and Kind names (singular) to resource names (plural).
// This is the reverse mapping of ipamResourceToKind (from mapi2capi), used for CAPI→MAPI conversion.
//
//nolint:gochecknoglobals // Lookup table for IPAM Kind name to resource name conversion
var ipamKindToResource = map[string]map[string]string{
	"ipam.cluster.x-k8s.io": {
		"InClusterIPPool":       "inclusterippools",
		"GlobalInClusterIPPool": "globalinclusterippools",
	},
	// Additional IPAM providers can be added here as needed
}

// machineAndVSphereMachineAndVSphereCluster stores the details of a Cluster API Machine and VSphereMachine and VSphereCluster.
type machineAndVSphereMachineAndVSphereCluster struct {
	machine                               *clusterv1.Machine
	vSphereMachine                        *vspherev1.VSphereMachine
	vSphereCluster                        *vspherev1.VSphereCluster
	excludeMachineAPILabelsAndAnnotations bool
}

// machineSetAndVSphereMachineTemplateAndVSphereCluster stores the details of a Cluster API MachineSet and VSphereMachineTemplate and VSphereCluster.
type machineSetAndVSphereMachineTemplateAndVSphereCluster struct {
	machineSet             *clusterv1.MachineSet
	vSphereMachineTemplate *vspherev1.VSphereMachineTemplate
	vSphereCluster         *vspherev1.VSphereCluster
	*machineAndVSphereMachineAndVSphereCluster
}

// FromMachineAndVSphereMachineAndVSphereCluster wraps a CAPI Machine and CAPV VSphereMachine and CAPV VSphereCluster into a capi2mapi MachineAndInfrastructureMachine.
func FromMachineAndVSphereMachineAndVSphereCluster(m *clusterv1.Machine, vm *vspherev1.VSphereMachine, vc *vspherev1.VSphereCluster) MachineAndInfrastructureMachine {
	return &machineAndVSphereMachineAndVSphereCluster{machine: m, vSphereMachine: vm, vSphereCluster: vc}
}

// FromMachineSetAndVSphereMachineTemplateAndVSphereCluster wraps a CAPI MachineSet and CAPV VSphereMachineTemplate and CAPV VSphereCluster into a capi2mapi MachineSetAndMachineTemplate.
func FromMachineSetAndVSphereMachineTemplateAndVSphereCluster(ms *clusterv1.MachineSet, vmt *vspherev1.VSphereMachineTemplate, vc *vspherev1.VSphereCluster) MachineSetAndMachineTemplate {
	if ms == nil || vmt == nil || vc == nil {
		return &machineSetAndVSphereMachineTemplateAndVSphereCluster{}
	}

	return &machineSetAndVSphereMachineTemplateAndVSphereCluster{
		machineSet:             ms,
		vSphereMachineTemplate: vmt,
		vSphereCluster:         vc,
		machineAndVSphereMachineAndVSphereCluster: &machineAndVSphereMachineAndVSphereCluster{
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      ms.Spec.Template.ObjectMeta.Labels,      //nolint:staticcheck // ObjectMeta is a field, not embedded
					Annotations: ms.Spec.Template.ObjectMeta.Annotations, //nolint:staticcheck // ObjectMeta is a field, not embedded
				},
				Spec: ms.Spec.Template.Spec,
			},
			vSphereMachine: &vspherev1.VSphereMachine{
				Spec: vmt.Spec.Template.Spec,
			},
			vSphereCluster:                        vc,
			excludeMachineAPILabelsAndAnnotations: true,
		},
	}
}

// toProviderSpec converts a capi2mapi MachineAndVSphereMachineTemplateAndVSphereCluster into a MAPI VSphereMachineProviderSpec.
//
//nolint:funlen
func (m machineAndVSphereMachineAndVSphereCluster) toProviderSpec() (*mapiv1beta1.VSphereMachineProviderSpec, []string, field.ErrorList) {
	var errs field.ErrorList

	fldPath := field.NewPath("spec")

	// Convert clone mode
	mapiCloneMode, err := convertCAPVCloneModeToMAPI(fldPath.Child("cloneMode"), m.vSphereMachine.Spec.CloneMode)
	if err != nil {
		errs = append(errs, err)
	}

	// Convert network configuration
	mapiNetworkSpec, networkErrors := convertCAPVNetworkSpecToMAPI(fldPath.Child("network"), m.vSphereMachine.Spec.Network)
	if len(networkErrors) > 0 {
		errs = append(errs, networkErrors...)
	}

	if len(m.vSphereMachine.Spec.AdditionalDisksGiB) > 0 {
		errs = append(errs, field.Invalid(fldPath.Child("additionalDisksGiB"), m.vSphereMachine.Spec.AdditionalDisksGiB, "template disk resize semantics cannot be represented by Machine API"))
	}

	mapiDataDisks, warnings, diskErrors := convertCAPVDataDisksToMAPI(fldPath.Child("dataDisks"), m.vSphereMachine.Spec.DataDisks)
	if len(diskErrors) > 0 {
		errs = append(errs, diskErrors...)
	}

	mapiProviderConfig := mapiv1beta1.VSphereMachineProviderSpec{
		TypeMeta: metav1.TypeMeta{
			Kind:       "VSphereMachineProviderSpec",
			APIVersion: "machine.openshift.io/v1beta1",
		},
		Template:          m.vSphereMachine.Spec.Template,
		NumCPUs:           m.vSphereMachine.Spec.NumCPUs,
		NumCoresPerSocket: m.vSphereMachine.Spec.NumCoresPerSocket,
		MemoryMiB:         m.vSphereMachine.Spec.MemoryMiB,
		DiskGiB:           m.vSphereMachine.Spec.DiskGiB,
		TagIDs:            m.vSphereMachine.Spec.TagIDs,
		Snapshot:          m.vSphereMachine.Spec.Snapshot,
		CloneMode:         mapiCloneMode,
		Network:           mapiNetworkSpec,
		DataDisks:         mapiDataDisks,
	}

	// Create workspace from the CAPV spec fields
	server := m.vSphereMachine.Spec.Server
	if server == "" {
		server = m.vSphereCluster.Spec.Server
	}

	workspace := &mapiv1beta1.Workspace{
		Server:       server,
		Datacenter:   m.vSphereMachine.Spec.Datacenter,
		Folder:       m.vSphereMachine.Spec.Folder,
		Datastore:    m.vSphereMachine.Spec.Datastore,
		ResourcePool: m.vSphereMachine.Spec.ResourcePool,
	}

	if prefix := fmt.Sprintf("/%s/vm/", workspace.Datacenter); workspace.Folder != "" && !strings.HasPrefix(workspace.Folder, prefix) {
		errs = append(errs, field.Invalid(fldPath.Child("folder"), workspace.Folder, fmt.Sprintf("folder must be absolute path: expected prefix %q", prefix)))
	}

	if len(m.vSphereMachine.Spec.TagIDs) > 10 {
		errs = append(errs, field.Invalid(fldPath.Child("tagIDs"), m.vSphereMachine.Spec.TagIDs, "a maximum of 10 tags are allowed"))
	}

	for i, tagID := range m.vSphereMachine.Spec.TagIDs {
		if !vsphereTagIDPattern.MatchString(tagID) {
			errs = append(errs, field.Invalid(fldPath.Child("tagIDs").Index(i), tagID, "tag ID must be in the format urn:vmomi:InventoryServiceTag:<UUID>:<name>"))
		}
	}

	userDataSecretName := ptr.Deref(m.machine.Spec.Bootstrap.DataSecretName, "")
	if m.machine.Spec.Bootstrap.ConfigRef.Name != "" && userDataSecretName == "" {
		errs = append(errs, field.Required(fldPath.Child("bootstrap", "dataSecretName"), "bootstrap.configRef requires resolved dataSecretName before Machine API conversion"))
	}

	if userDataSecretName != "" {
		mapiProviderConfig.UserDataSecret = &corev1.LocalObjectReference{
			Name: userDataSecretName,
		}
	}

	mapiProviderConfig.CredentialsSecret = &corev1.LocalObjectReference{
		Name: vsphereCredentialsSecretName,
	}

	// Only set workspace if any field is set
	if workspace.Server != "" || workspace.Datacenter != "" || workspace.Folder != "" ||
		workspace.Datastore != "" || workspace.ResourcePool != "" {
		mapiProviderConfig.Workspace = workspace
	}

	// Below this line are fields not converted from the CAPI VSphereMachine.

	// ProviderID - Populated at a different level.
	// FailureDomain - Handled via zone label in buildAdditionalMetadata.
	// PowerOffMode - Controls VM power operations (hard vs soft power off), not part of machine provisioning spec.
	// GuestSoftPowerOffTimeout - Timeout for soft power operations, not part of machine provisioning spec.
	// NamingStrategy - Controls VM naming behavior, not part of machine provisioning spec.
	// Thumbprint - Ignore - Not required, TLS validation handled by cluster-level configuration.
	// StoragePolicyName - Ignore - Not supported in MAPI VSphereMachineProviderSpec.
	// Resources - Ignore - CPU/memory reservations, limits, and shares not supported in MAPI.
	// AdditionalDisksGiB - Template disk resizes are rejected above.
	// CustomVMXKeys - Ignore - Not supported in MAPI VSphereMachineProviderSpec.
	// PciDevices - Ignore - Not supported in MAPI VSphereMachineProviderSpec.
	// OS - Ignore - Not supported in MAPI VSphereMachineProviderSpec.
	// HardwareVersion - Ignore - Not supported in MAPI VSphereMachineProviderSpec.

	// There are quite a few unsupported fields, so break them out for now.
	errs = append(errs, handleUnsupportedVSphereFields(fldPath, m.vSphereMachine.Spec)...)

	if len(errs) > 0 {
		return nil, warnings, errs
	}

	return &mapiProviderConfig, warnings, nil
}

func (m machineAndVSphereMachineAndVSphereCluster) toProviderStatus() *mapiv1beta1.VSphereMachineProviderStatus {
	return &mapiv1beta1.VSphereMachineProviderStatus{
		InstanceState: ptr.To(m.getInstanceState()),
		Conditions:    convertCAPVMachineConditionsToMAPIVSphereMachineProviderConditions(m.vSphereMachine),
	}
}

// ToMachine converts a capi2mapi MachineAndVSphereMachineTemplate into a MAPI Machine.
func (m machineAndVSphereMachineAndVSphereCluster) ToMachine() (*mapiv1beta1.Machine, []string, error) {
	if m.machine == nil || m.vSphereMachine == nil || m.vSphereCluster == nil {
		return nil, nil, errCAPIMachineVSphereMachineVSphereClusterCannotBeNil
	}

	var errs field.ErrorList

	mapaSpec, warning, err := m.toProviderSpec()
	if err != nil {
		errs = append(errs, err...)
	}

	vsphereSpecRawExt, errRaw := RawExtensionFromInterface(mapaSpec)
	if errRaw != nil {
		return nil, nil, fmt.Errorf("unable to convert vSphere providerSpec to raw extension: %w", errRaw)
	}

	// A zone label on the Machine is selected on by its MachineSet, so it cannot encode the failure domain.
	_, selectorBound := m.machine.Labels[consts.MAPIMachineMetadataLabelZone]

	additionalMachineAPIMetadataLabels, additionalMachineAPIMetadataAnnotations := m.buildAdditionalMetadata()
	mapiMachine, err := fromCAPIMachineToMAPIMachine(m.machine, additionalMachineAPIMetadataLabels, additionalMachineAPIMetadataAnnotations)

	if err != nil {
		errs = append(errs, err...)
	}

	delete(mapiMachine.Spec.Annotations, consts.VSphereFailureDomainAnnotation)

	// The reserved placement annotation is never source data, only additional metadata owns it.
	delete(mapiMachine.Annotations, consts.VSphereFailureDomainAnnotation)

	if failureDomain, annotated := additionalMachineAPIMetadataAnnotations[consts.VSphereFailureDomainAnnotation]; annotated {
		mapiMachine.Annotations = util.MergeMaps(mapiMachine.Annotations, map[string]string{consts.VSphereFailureDomainAnnotation: failureDomain})
	}

	if !selectorBound && additionalMachineAPIMetadataLabels[consts.MAPIMachineMetadataLabelZone] == "" {
		delete(mapiMachine.Labels, consts.MAPIMachineMetadataLabelZone)
	}

	mapiMachine.Spec.ProviderSpec.Value = vsphereSpecRawExt

	vsphereStatusRawExt, errRaw := RawExtensionFromInterface(m.toProviderStatus())
	if errRaw != nil {
		return nil, nil, fmt.Errorf("unable to convert vSphere providerStatus to raw extension: %w", errRaw)
	}

	mapiMachine.Status.ProviderStatus = vsphereStatusRawExt

	if len(errs) > 0 {
		return nil, warning, errs.ToAggregate()
	}

	return mapiMachine, warning, nil
}

// ToMachineSet converts a capi2mapi MachineSetAndVSphereMachineTemplate into a MAPI MachineSet.
func (m machineSetAndVSphereMachineTemplateAndVSphereCluster) ToMachineSet() (*mapiv1beta1.MachineSet, []string, error) {
	if m.machineSet == nil || m.vSphereMachineTemplate == nil || m.vSphereCluster == nil || m.machineAndVSphereMachineAndVSphereCluster == nil {
		return nil, nil, errCAPIMachineSetVSphereMachineTemplateVSphereClusterCannotBeNil
	}

	var errs []error

	metadata := m.vSphereMachineTemplate.Spec.Template.ObjectMeta
	if len(metadata.Labels) > 0 {
		errs = append(errs, field.Forbidden(field.NewPath("spec", "template", "metadata", "labels"), "child template labels cannot be preserved by Machine API"))
	}

	if len(metadata.Annotations) > 0 {
		errs = append(errs, field.Forbidden(field.NewPath("spec", "template", "metadata", "annotations"), "child template annotations cannot be preserved by Machine API"))
	}

	// Run the full ToMachine conversion so that we can check for
	// any Machine level conversion errs in the spec translation.
	mapiMachine, warning, err := m.ToMachine()
	if err != nil {
		errs = append(errs, err)
	}

	mapiMachineSet, err := fromCAPIMachineSetToMAPIMachineSet(m.machineSet)
	if err != nil {
		errs = append(errs, err)
	}

	if len(errs) > 0 {
		return nil, warning, utilerrors.NewAggregate(errs)
	}

	mapiMachineSet.Spec.Template.Spec = mapiMachine.Spec

	// Copy the labels and annotations from the Machine to the template.
	// Note: The fuzzer ensures template.spec.metadata and template.metadata have the same labels/annotations
	// because CAPI only has one metadata location (template.metadata), and during roundtrip conversion
	// both MAPI locations must match to preserve the original values.
	originalMachineSet := mapiMachineSet.DeepCopy()
	mapiMachineSet.Spec.Template.ObjectMeta.Annotations = mapiMachine.ObjectMeta.Annotations //nolint:staticcheck // ObjectMeta is a field, not embedded
	mapiMachineSet.Spec.Template.ObjectMeta.Labels = mapiMachine.ObjectMeta.Labels           //nolint:staticcheck // ObjectMeta is a field, not embedded

	PreserveVSphereSelectorZone(originalMachineSet, mapiMachineSet)

	return mapiMachineSet, warning, nil
}

// PreserveVSphereSelectorZone keeps immutable selector labels separate from the authoritative failure domain.
func PreserveVSphereSelectorZone(existing, converted *mapiv1beta1.MachineSet) {
	_, zoneSelected := existing.Spec.Selector.MatchLabels[consts.MAPIMachineMetadataLabelZone]
	for _, requirement := range existing.Spec.Selector.MatchExpressions {
		zoneSelected = zoneSelected || requirement.Key == consts.MAPIMachineMetadataLabelZone
	}

	if !zoneSelected {
		return
	}

	failureDomain, annotated := converted.Spec.Template.Annotations[consts.VSphereFailureDomainAnnotation]
	if !annotated {
		failureDomain = converted.Spec.Template.Labels[consts.MAPIMachineMetadataLabelZone]
	}

	// An explicit empty value suppresses fallback to the selector's historical zone.
	converted.Spec.Template.Annotations = util.MergeMaps(converted.Spec.Template.Annotations, map[string]string{consts.VSphereFailureDomainAnnotation: failureDomain})
	delete(converted.Spec.Template.Labels, consts.MAPIMachineMetadataLabelZone)

	if zone, ok := existing.Spec.Template.Labels[consts.MAPIMachineMetadataLabelZone]; ok {
		converted.Spec.Template.Labels = util.MergeMaps(converted.Spec.Template.Labels, map[string]string{consts.MAPIMachineMetadataLabelZone: zone})
	}
}

// Conversion helpers.

func handleUnsupportedVSphereVirtualizationFields(fldPath *field.Path, spec vspherev1.VSphereMachineSpec) field.ErrorList {
	errs := field.ErrorList{}

	if spec.NestedHV != nil {
		errs = append(errs, field.Invalid(fldPath.Child("nestedHV"), *spec.NestedHV, "nestedHV is not supported"))
	}

	if spec.FtEncryptionMode != "" {
		errs = append(errs, field.Invalid(fldPath.Child("ftEncryptionMode"), spec.FtEncryptionMode, "ftEncryptionMode is not supported"))
	}

	if spec.MigrateEncryption != "" {
		errs = append(errs, field.Invalid(fldPath.Child("migrateEncryption"), spec.MigrateEncryption, "migrateEncryption is not supported"))
	}

	if spec.CryptoKeyID != "" {
		errs = append(errs, field.Invalid(fldPath.Child("cryptoKeyID"), spec.CryptoKeyID, "cryptoKeyID is not supported"))
	}

	if spec.CryptoProfile != "" {
		errs = append(errs, field.Invalid(fldPath.Child("cryptoProfile"), spec.CryptoProfile, "cryptoProfile is not supported"))
	}

	return errs
}

// handleUnsupportedVSphereFields checks for CAPV fields that are not supported in MAPI and returns a list of errors.
// These are protected by VAPs so should never actually cause an error here.
func handleUnsupportedVSphereFields(fldPath *field.Path, spec vspherev1.VSphereMachineSpec) field.ErrorList {
	errs := handleUnsupportedVSphereVirtualizationFields(fldPath, spec)

	if spec.Thumbprint != "" {
		// TLS validation is handled at the cluster level, not per-machine.
		errs = append(errs, field.Invalid(fldPath.Child("thumbprint"), spec.Thumbprint, "thumbprint is not supported"))
	}

	if spec.StoragePolicyName != "" {
		// Not required for our use case.
		errs = append(errs, field.Invalid(fldPath.Child("storagePolicyName"), spec.StoragePolicyName, "storagePolicyName is not supported"))
	}

	if !reflect.DeepEqual(spec.Resources, vspherev1.VirtualMachineResources{}) {
		// CPU/memory reservations, limits, and shares are not supported in MAPI.
		errs = append(errs, field.Invalid(fldPath.Child("resources"), spec.Resources, "resources are not supported"))
	}

	// AdditionalDisksGiB is deprecated in CAPV in favor of DataDisks.
	// This field is handled during conversion by merging with DataDisks.

	if len(spec.CustomVMXKeys) > 0 {
		// Not required for our use case.
		errs = append(errs, field.Invalid(fldPath.Child("customVMXKeys"), spec.CustomVMXKeys, "customVMXKeys are not supported"))
	}

	if len(spec.PciDevices) > 0 {
		// Not required for our use case.
		errs = append(errs, field.Invalid(fldPath.Child("pciDevices"), spec.PciDevices, "pciDevices are not supported"))
	}

	if spec.OS != "" {
		// Not required for our use case.
		errs = append(errs, field.Invalid(fldPath.Child("os"), spec.OS, "os is not supported"))
	}

	if spec.HardwareVersion != "" {
		// Not required for our use case.
		errs = append(errs, field.Invalid(fldPath.Child("hardwareVersion"), spec.HardwareVersion, "hardwareVersion is not supported"))
	}

	if spec.PowerOffMode != "" && spec.PowerOffMode != vspherev1.VirtualMachinePowerOpModeHard {
		// We always use hard power off mode. Other modes are not supported in MAPI.
		errs = append(errs, field.Invalid(fldPath.Child("powerOffMode"), spec.PowerOffMode, "powerOffMode must be hard or unset"))
	}

	if spec.GuestSoftPowerOffTimeout != nil {
		// This is only used with soft power off modes, which we don't support.
		errs = append(errs, field.Invalid(fldPath.Child("guestSoftPowerOffTimeout"), spec.GuestSoftPowerOffTimeout, "guestSoftPowerOffTimeout is not supported"))
	}

	if spec.NamingStrategy != nil {
		// Not required for our use case.
		errs = append(errs, field.Invalid(fldPath.Child("namingStrategy"), spec.NamingStrategy, "namingStrategy is not supported"))
	}

	return errs
}

//////// Conversion helpers

// buildAdditionalMetadata constructs the additional labels and annotations for the MAPI machine.
func (m machineAndVSphereMachineAndVSphereCluster) buildAdditionalMetadata() (map[string]string, map[string]string) {
	var additionalMachineAPIMetadataLabels, additionalMachineAPIMetadataAnnotations map[string]string

	// vSphere has no provider-spec failure domain.
	if _, selectorBound := m.machine.Labels[consts.MAPIMachineMetadataLabelZone]; selectorBound {
		// The zone label is selected on by the MachineSet, so the annotation carries the placement,
		// including an explicit empty value that suppresses falling back to the stale zone label.
		additionalMachineAPIMetadataAnnotations = map[string]string{consts.VSphereFailureDomainAnnotation: m.machine.Spec.FailureDomain}
	} else if failureDomain := m.machine.Spec.FailureDomain; failureDomain != "" {
		// Preserve non-label-safe names in an annotation.
		if len(validation.IsValidLabelValue(failureDomain)) == 0 {
			additionalMachineAPIMetadataLabels = map[string]string{consts.MAPIMachineMetadataLabelZone: failureDomain}
		} else {
			additionalMachineAPIMetadataAnnotations = map[string]string{consts.VSphereFailureDomainAnnotation: failureDomain}
		}
	}

	//nolint:nestif // Nested logic is acceptable for conditionally building metadata maps
	if !m.excludeMachineAPILabelsAndAnnotations {
		// For vSphere, we use template name as instance type and datacenter as region
		// Only add these labels if they have non-empty values
		if m.vSphereMachine.Spec.Template != "" || m.vSphereMachine.Spec.Datacenter != "" {
			if additionalMachineAPIMetadataLabels == nil {
				additionalMachineAPIMetadataLabels = make(map[string]string)
			}

			if m.vSphereMachine.Spec.Template != "" && len(validation.IsValidLabelValue(m.vSphereMachine.Spec.Template)) == 0 {
				additionalMachineAPIMetadataLabels[consts.MAPIMachineMetadataLabelInstanceType] = m.vSphereMachine.Spec.Template
			}

			if m.vSphereMachine.Spec.Datacenter != "" && len(validation.IsValidLabelValue(m.vSphereMachine.Spec.Datacenter)) == 0 {
				additionalMachineAPIMetadataLabels[consts.MAPIMachineMetadataLabelRegion] = m.vSphereMachine.Spec.Datacenter
			}
		}

		// Get instance state from VM status and set annotation.
		// Always set the annotation to match AWS behavior.
		instanceState := m.getInstanceState()

		if additionalMachineAPIMetadataAnnotations == nil {
			additionalMachineAPIMetadataAnnotations = make(map[string]string)
		}

		additionalMachineAPIMetadataAnnotations[consts.MAPIMachineMetadataAnnotationInstanceState] = instanceState
	}

	return additionalMachineAPIMetadataLabels, additionalMachineAPIMetadataAnnotations
}

// getInstanceState preserves the last observed power state, falling back to the legacy readiness bridge.
// CAPV does not refresh this snapshot; it may be stale while Cluster API is authoritative.
// Power state is not provisioning readiness, and preserving it alone does not ensure safe authority handback.
func (m machineAndVSphereMachineAndVSphereCluster) getInstanceState() string {
	switch state := m.machine.Annotations[consts.MAPIMachineMetadataAnnotationInstanceState]; state {
	case "poweredOn", "poweredOff", "suspended":
		return state
	}

	if m.vSphereMachine.Status.Ready {
		return consts.VSphereInstanceStateReady
	}

	return ""
}

func convertCAPVMachineConditionsToMAPIVSphereMachineProviderConditions(vSphereMachine *vspherev1.VSphereMachine) []metav1.Condition {
	message := ptr.Deref(vSphereMachine.Status.FailureMessage, "")

	// Try to extract a meaningful message from v1beta2 conditions
	if vSphereMachine.Status.V1Beta2 != nil {
		// Prefer VirtualMachineProvisioned condition as it has more detailed status
		if cond := meta.FindStatusCondition(vSphereMachine.Status.V1Beta2.Conditions, vspherev1.VSphereMachineVirtualMachineProvisionedV1Beta2Condition); cond != nil && cond.Message != "" {
			message = cond.Message
		} else if cond := meta.FindStatusCondition(vSphereMachine.Status.V1Beta2.Conditions, vspherev1.VSphereMachineReadyV1Beta2Condition); cond != nil && cond.Message != "" {
			// Fall back to Ready condition if VirtualMachineProvisioned doesn't have a message
			message = cond.Message
		}
	}

	if vSphereMachine.Status.Ready {
		// Set conditionSuccess
		if message == "" {
			message = "Machine successfully created"
		}

		return []metav1.Condition{{
			Type:    string(mapiv1beta1.MachineCreation),
			Status:  metav1.ConditionTrue,
			Reason:  mapiv1beta1.MachineCreationSucceededConditionReason,
			Message: message,
			// LastTransitionTime will be set by the condition utilities.
		}}
	}

	status, reason := metav1.ConditionUnknown, "MachineCreationPending"
	if capvMachineHasFailure(vSphereMachine) {
		status, reason = metav1.ConditionFalse, mapiv1beta1.MachineCreationFailedConditionReason
	}

	if message == "" {
		message = "See VSphereMachine conditions."
	}

	return []metav1.Condition{{
		Type:    string(mapiv1beta1.MachineCreation),
		Status:  status,
		Reason:  reason,
		Message: message,
		// LastTransitionTime will be set by the condition utilities.
	}}
}

func capvMachineHasFailure(machine *vspherev1.VSphereMachine) bool {
	if ptr.Deref(machine.Status.FailureReason, "") != "" || ptr.Deref(machine.Status.FailureMessage, "") != "" {
		return true
	}

	for _, condition := range machine.Status.Conditions {
		if condition.Status == corev1.ConditionFalse && (condition.Severity == "Error" || condition.Severity == "Warning" || strings.HasSuffix(condition.Reason, "Failed")) {
			return true
		}
	}

	if machine.Status.V1Beta2 != nil {
		for _, condition := range machine.Status.V1Beta2.Conditions {
			if condition.Status == metav1.ConditionFalse && strings.HasSuffix(condition.Reason, "Failed") {
				return true
			}
		}
	}

	return false
}

// convertCAPVCloneModeToMAPI converts CAPV CloneMode to MAPI CloneMode.
func convertCAPVCloneModeToMAPI(fldPath *field.Path, capvMode vspherev1.CloneMode) (mapiv1beta1.CloneMode, *field.Error) {
	switch capvMode {
	case vspherev1.FullClone:
		return mapiv1beta1.FullClone, nil
	case vspherev1.LinkedClone:
		return mapiv1beta1.LinkedClone, nil
	case "":
		return "", field.Required(fldPath, "cloneMode must be explicitly set to fullClone or linkedClone")
	default:
		return "", field.Invalid(fldPath, capvMode, errUnsupportedCAPVCloneMode)
	}
}

func validateCAPVNetworkSpec(fldPath *field.Path, network vspherev1.NetworkSpec) field.ErrorList {
	var errs field.ErrorList

	if len(network.Devices) == 0 {
		errs = append(errs, field.Required(fldPath.Child("devices"), "at least 1 network device must be provided"))
	}

	if len(network.Devices) > maxMAPIVSphereNetworkDevices {
		errs = append(errs, field.TooMany(fldPath.Child("devices"), len(network.Devices), maxMAPIVSphereNetworkDevices))
	}

	for i, device := range network.Devices {
		if device.NetworkName == "" {
			errs = append(errs, field.Required(fldPath.Child("devices").Index(i).Child("networkName"), "networkName must be provided"))
		}
	}

	if network.PreferredAPIServerCIDR != "" {
		errs = append(errs, field.Invalid(fldPath.Child("preferredAPIServerCidr"), network.PreferredAPIServerCIDR, "preferredAPIServerCidr is not supported"))
	}

	if len(network.Routes) > 0 {
		errs = append(errs, field.Invalid(fldPath.Child("routes"), network.Routes, "routes are not supported"))
	}

	return errs
}

// convertCAPVNetworkSpecToMAPI converts CAPV NetworkSpec to MAPI NetworkSpec.
func convertCAPVNetworkSpecToMAPI(fldPath *field.Path, capvNetwork vspherev1.NetworkSpec) (mapiv1beta1.NetworkSpec, field.ErrorList) {
	errs := validateCAPVNetworkSpec(fldPath, capvNetwork)

	// Return nil devices slice if empty to match MAPI's JSON marshaling behavior
	// (produces "devices": null instead of "devices": [])
	var devices []mapiv1beta1.NetworkDeviceSpec
	if len(capvNetwork.Devices) > 0 {
		devices = make([]mapiv1beta1.NetworkDeviceSpec, len(capvNetwork.Devices))
	}

	for i, device := range capvNetwork.Devices {
		devicePath := fldPath.Child("devices").Index(i)

		if device.DeviceName != "" {
			errs = append(errs, field.Invalid(devicePath.Child("deviceName"), device.DeviceName, "deviceName is not supported"))
		}

		if requiresDHCP4 := len(device.IPAddrs) == 0 && len(device.AddressesFromPools) == 0; device.DHCP4 != requiresDHCP4 {
			errs = append(errs, field.Invalid(devicePath.Child("dhcp4"), device.DHCP4, "Machine API requires DHCP4 exactly when neither static addresses nor IPAM pools are configured"))
		}

		if device.DHCP4Overrides != nil {
			errs = append(errs, field.Invalid(devicePath.Child("dhcp4Overrides"), device.DHCP4Overrides, "dhcp4Overrides is not supported"))
		}

		if device.DHCP6Overrides != nil {
			errs = append(errs, field.Invalid(devicePath.Child("dhcp6Overrides"), device.DHCP6Overrides, "dhcp6Overrides is not supported"))
		}

		if device.DHCP6 {
			errs = append(errs, field.Invalid(devicePath.Child("dhcp6"), device.DHCP6, "dhcp6 is not supported"))
		}

		if device.SkipIPAllocation {
			errs = append(errs, field.Invalid(devicePath.Child("skipIPAllocation"), device.SkipIPAllocation, "skipIPAllocation is not supported"))
		}

		if device.Gateway4 != "" && device.Gateway6 != "" {
			errs = append(errs, field.Invalid(devicePath.Child("gateway6"), device.Gateway6, "simultaneous IPv4 and IPv6 gateways cannot be represented by Machine API"))
		}

		if device.MTU != nil {
			errs = append(errs, field.Invalid(devicePath.Child("mtu"), *device.MTU, "mtu is not supported"))
		}

		if len(device.Routes) > 0 {
			errs = append(errs, field.Invalid(devicePath.Child("routes"), device.Routes, "routes are not supported"))
		}

		if len(device.SearchDomains) > 0 {
			errs = append(errs, field.Invalid(devicePath.Child("searchDomains"), device.SearchDomains, "searchDomains are not supported"))
		}

		for j, pool := range device.AddressesFromPools {
			if ipamKindToResource[ptr.Deref(pool.APIGroup, "")][pool.Kind] == "" {
				errs = append(errs, field.Invalid(fldPath.Child("devices").Index(i).Child("addressesFromPools").Index(j), pool, "unsupported IPAM group and kind"))
			}
		}

		devices[i] = convertCAPVNetworkDevice(device)
	}

	return mapiv1beta1.NetworkSpec{Devices: devices}, errs
}

// convertCAPVNetworkDevice converts a single CAPV NetworkDeviceSpec to MAPI.
func convertCAPVNetworkDevice(device vspherev1.NetworkDeviceSpec) mapiv1beta1.NetworkDeviceSpec {
	mapiDevice := mapiv1beta1.NetworkDeviceSpec{
		NetworkName: device.NetworkName,
		Gateway:     device.Gateway4, // Map IPv4 gateway
		IPAddrs:     device.IPAddrs,
		Nameservers: device.Nameservers,
	}

	if device.Gateway6 != "" {
		mapiDevice.Gateway = device.Gateway6
	}

	mapiDevice.AddressesFromPools = convertCAPVAddressesFromPools(device.AddressesFromPools)

	return mapiDevice
}

// convertCAPVAddressesFromPools converts CAPV AddressesFromPools to MAPI.
func convertCAPVAddressesFromPools(capvPools []corev1.TypedLocalObjectReference) []mapiv1beta1.AddressesFromPool {
	if len(capvPools) == 0 {
		return nil
	}

	mapiPools := make([]mapiv1beta1.AddressesFromPool, len(capvPools))
	for i, pool := range capvPools {
		group := ptr.Deref(pool.APIGroup, "")
		resource := ipamKindToResource[group][pool.Kind]

		mapiPools[i] = mapiv1beta1.AddressesFromPool{
			Group:    group,
			Resource: resource,
			Name:     pool.Name,
		}
	}

	return mapiPools
}

// convertCAPVDataDisksToMAPI converts CAPV DataDisks to MAPI DataDisks.
//
//nolint:unparam
func convertCAPVDataDisksToMAPI(fldPath *field.Path, capvDisks []vspherev1.VSphereDisk) ([]mapiv1beta1.VSphereDisk, []string, field.ErrorList) {
	var (
		errs     field.ErrorList
		warnings []string
	)

	// Return nil disks slice if empty to match MAPI's JSON marshaling behavior
	// (produces "dataDisks": null instead of "dataDisks": [])
	if len(capvDisks) == 0 {
		return nil, warnings, errs
	}

	if len(capvDisks) > 29 {
		errs = append(errs, field.Invalid(fldPath, len(capvDisks), "data disk count must not exceed 29"))
	}

	mapiDisks := make([]mapiv1beta1.VSphereDisk, len(capvDisks))
	for i, disk := range capvDisks {
		if disk.SizeGiB < 1 || disk.SizeGiB > 16384 {
			errs = append(errs, field.Invalid(fldPath.Index(i).Child("sizeGiB"), disk.SizeGiB, "data disk size must be between 1 and 16384 GiB"))
		}

		if len(disk.Name) > 80 || !vsphereDataDiskNamePattern.MatchString(disk.Name) {
			errs = append(errs, field.Invalid(fldPath.Index(i).Child("name"), disk.Name, "data disk name must be 1-80 alphanumeric characters, hyphens or underscores, with alphanumeric endpoints"))
		}

		mapiDisks[i] = mapiv1beta1.VSphereDisk{
			Name:    disk.Name,
			SizeGiB: disk.SizeGiB,
		}

		// Convert provisioning mode
		switch disk.ProvisioningMode {
		case vspherev1.ThinProvisioningMode:
			mapiDisks[i].ProvisioningMode = mapiv1beta1.ProvisioningModeThin
		case vspherev1.ThickProvisioningMode:
			mapiDisks[i].ProvisioningMode = mapiv1beta1.ProvisioningModeThick
		case vspherev1.EagerlyZeroedProvisioningMode:
			mapiDisks[i].ProvisioningMode = mapiv1beta1.ProvisioningModeEagerlyZeroed
		case "":
			// Default - no setting
		default:
			errs = append(errs, field.Invalid(fldPath.Index(i).Child("provisioningMode"), disk.ProvisioningMode, errUnsupportedCAPVProvisioningMode))
		}
	}

	return mapiDisks, warnings, errs
}
