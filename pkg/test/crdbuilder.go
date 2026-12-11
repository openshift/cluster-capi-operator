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
package test

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"
	"unicode"

	"github.com/gobuffalo/flect"
	"github.com/onsi/gomega"
	openshiftapiextensionsv1 "github.com/openshift/api/apiextensions/v1"
	"github.com/openshift/cluster-capi-operator/pkg/util"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/yaml"
)

var (
	// operatorGroupVersion is group version used for operatora objects.
	operatorGroupVersion = schema.GroupVersion{Group: "operator.cluster.x-k8s.io", Version: "v1alpha2"}

	// fakeCoreProviderKind is the Kind for the CoreProvider.
	fakeCoreProviderKind = "CoreProvider"
	// fakeCoreProviderCRD is a fake CoreProvider CRD.
	fakeCoreProviderCRD = GenerateSchemalessSpecStatusCRD(operatorGroupVersion.WithKind(fakeCoreProviderKind))

	// fakeInfrastructureProviderKind is the Kind for the InfrastructureProvider.
	fakeInfrastructureProviderKind = "InfrastructureProvider"

	// fakeInfrastructureProviderCRD is a fake InfrastructureProvider CRD.
	fakeInfrastructureProviderCRD = GenerateSchemalessSpecStatusCRD(operatorGroupVersion.WithKind(fakeInfrastructureProviderKind))

	// clusterGroupVersion is group version used for cluster objects.
	clusterGroupVersion = schema.GroupVersion{Group: "cluster.x-k8s.io", Version: "v1beta2"}

	// fakeClusterKind is the Kind for the Cluster.
	fakeClusterKind = "Cluster"

	// fakeClusterCRD is a fake Cluster CRD.
	fakeClusterCRD = GenerateSchemalessSpecStatusCRD(clusterGroupVersion.WithKind(fakeClusterKind))

	// fakeMachineKind is the Kind for the Machine.
	fakeMachineKind = "Machine"

	// fakeMachineCRD is a fake Machine CRD.
	fakeMachineCRD = GenerateSchemalessSpecStatusCRD(clusterGroupVersion.WithKind(fakeMachineKind))

	// fakeMachineSetKind is the kind for the MachineSet.
	fakeMachineSetKind = "MachineSet"

	// fakeMachineSetCRD is a fake MachineSet CRD.
	fakeMachineSetCRD = GenerateSchemalessSpecStatusCRD(clusterGroupVersion.WithKind(fakeMachineSetKind))

	// v1beta1InfrastructureGroupVersion is a v1beta1 group version used for infrastructure objects.
	v1beta1InfrastructureGroupVersion = schema.GroupVersion{Group: "infrastructure.cluster.x-k8s.io", Version: "v1beta1"}

	// fakeOpenStackClusterKind is the Kind for the OpenStackCluster.
	fakeOpenStackClusterKind = "OpenStackCluster"

	// fakeOpenStackClusterCRD is a fake OpenStackCluster CRD.
	fakeOpenStackClusterCRD = GenerateSchemalessSpecStatusCRD(v1beta1InfrastructureGroupVersion.WithKind(fakeOpenStackClusterKind))

	// fakeOpenStackMachineTemplateKind is the kind for the OpenStackMachineTemplate.
	fakeOpenStackMachineTemplateKind = "OpenStackMachineTemplate"

	// fakeOpenStackMachineTemplateCRD is a fake OpenStackMachineTemplate CRD.
	fakeOpenStackMachineTemplateCRD = GenerateSchemalessSpecStatusCRD(v1beta1InfrastructureGroupVersion.WithKind(fakeOpenStackMachineTemplateKind))

	// mapiv1GroupVersion is group version used for MAPI v1 objects.
	mapiv1GroupVersion = schema.GroupVersion{Group: "machine.openshift.io", Version: "v1"}

	// fakeControlPlaneMachineSetKind is the Kind for the ControlPlaneMachineSet.
	fakeControlPlaneMachineSetKind = "ControlPlaneMachineSet"

	// fakeControlPlaneMachineSetCRD is a fake ControlPlaneMachineSet CRD.
	fakeControlPlaneMachineSetCRD = GenerateSchemalessSpecStatusCRD(mapiv1GroupVersion.WithKind(fakeControlPlaneMachineSetKind))

	// v1beta2InfrastructureGroupVersion is a v1beta2 group version used for infrastructure objects.
	v1beta2InfrastructureGroupVersion = schema.GroupVersion{Group: "infrastructure.cluster.x-k8s.io", Version: "v1beta2"}

	// fakeAWSClusterKind is the Kind for the AWSCluster.
	fakeAWSClusterKind = "AWSCluster"

	// fakeAWSClusterCRD is a fake AWSCluster CRD.
	fakeAWSClusterCRD = generateProviderCRD(v1beta2InfrastructureGroupVersion.WithKind(fakeAWSClusterKind))

	// fakeAWSMachineTemplateKind is the kind for the AWSMachineTemplate.
	fakeAWSMachineTemplateKind = "AWSMachineTemplate"

	// fakeAWSMachineTemplateCRD is a fake AWSMachineTemplate CRD.
	fakeAWSMachineTemplateCRD = generateProviderCRD(v1beta2InfrastructureGroupVersion.WithKind(fakeAWSMachineTemplateKind))

	// fakeAWSMachineKind is the kind for the AWSMachine.
	fakeAWSMachineKind = "AWSMachine"

	// fakeAWSMachineCRD is a fake AWSMachine CRD.
	fakeAWSMachineCRD = generateProviderCRD(v1beta2InfrastructureGroupVersion.WithKind(fakeAWSMachineKind))

	// fakeAzureClusterKind is the Kind for the AzureCluster.
	fakeAzureClusterKind = "AzureCluster"

	// fakeAzureClusterCRD is a fake AzureCluster CRD.
	fakeAzureClusterCRD = generateProviderCRD(v1beta2InfrastructureGroupVersion.WithKind(fakeAzureClusterKind))

	// fakeGCPClusterKind is the Kind for the GCPCluster.
	fakeGCPClusterKind = "GCPCluster"

	// fakeGCPClusterCRD is a fake GCPCluster CRD.
	fakeGCPClusterCRD = generateProviderCRD(v1beta2InfrastructureGroupVersion.WithKind(fakeGCPClusterKind))
)

// GenerateCRD generates a fake CustomResourceDefinition for a given
// GroupVersionKind for use in tests. It may optionally be given a set of
// additional versions to include in the CRD. The additional versions will be
// added before the primary version. Only the primary version will be marked as
// a storage version.
func GenerateCRD(gvk schema.GroupVersionKind, additionalVersions ...string) *apiextensionsv1.CustomResourceDefinition {
	generateVersion := func(version string) apiextensionsv1.CustomResourceDefinitionVersion {
		return apiextensionsv1.CustomResourceDefinitionVersion{
			Name:    version,
			Served:  true,
			Storage: version == gvk.Version,
			Subresources: &apiextensionsv1.CustomResourceSubresources{
				Status: &apiextensionsv1.CustomResourceSubresourceStatus{},
			},
			Schema: &apiextensionsv1.CustomResourceValidation{
				OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object",
					Properties: map[string]apiextensionsv1.JSONSchemaProps{
						"spec": {
							Type: "object",
						},
						"status": {
							Type: "object",
						},
					},
				},
			},
		}
	}

	return &apiextensionsv1.CustomResourceDefinition{
		TypeMeta: metav1.TypeMeta{
			APIVersion: apiextensionsv1.SchemeGroupVersion.String(),
			Kind:       "CustomResourceDefinition",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("%s.%s", flect.Pluralize(strings.ToLower(gvk.Kind)), gvk.Group),
		},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: gvk.Group,
			Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Kind:     gvk.Kind,
				Plural:   flect.Pluralize(strings.ToLower(gvk.Kind)),
				Singular: strings.ToLower(gvk.Kind),
				ListKind: fmt.Sprintf("%sList", gvk.Kind),
			},
			Versions: append(util.SliceMap(additionalVersions, generateVersion), generateVersion(gvk.Version)),
		},
	}
}

// GenerateSchemalessSpecStatusCRD generates a simple CRD with a spec and status schema that
// accepts all values in spec and status using XPreserveUnknownFields.
func GenerateSchemalessSpecStatusCRD(gvk schema.GroupVersionKind, additionalVersions ...string) *apiextensionsv1.CustomResourceDefinition {
	crd := GenerateCRD(gvk, additionalVersions...)

	crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"] = apiextensionsv1.JSONSchemaProps{
		Type:                   "object",
		XPreserveUnknownFields: ptr.To(true),
	}

	crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"] = apiextensionsv1.JSONSchemaProps{
		Type:                   "object",
		XPreserveUnknownFields: ptr.To(true),
	}

	return crd
}

// GenerateTestCRD generates a simple CRD with a randomly generated Kind.
// Version is always v1.
// Group is always example.com.
func GenerateTestCRD() *apiextensionsv1.CustomResourceDefinition {
	const validChars = "abcdefghijklmnopqrstuvwxyz"

	randBytes := make([]byte, 10)

	for i := range randBytes {
		randInt, err := rand.Int(rand.Reader, big.NewInt(int64(len(validChars))))
		gomega.Expect(err).To(gomega.Succeed())

		randBytes[i] = validChars[randInt.Int64()]
	}

	gvk := schema.GroupVersionKind{
		Group:   "example.com",
		Version: "v1",
		Kind:    string(unicode.ToUpper(rune(randBytes[0]))) + string(randBytes[1:]),
	}

	return GenerateCRD(gvk)
}

// GenerateTestCompatibilityRequirement generates a simple CompatibilityRequirement using the given CRD as the CompatibilityCRD.
// The generated requirement uses GenerateName, so it will not have a valid Name until it is created.
func GenerateTestCompatibilityRequirement(testCRD *apiextensionsv1.CustomResourceDefinition) *openshiftapiextensionsv1.CompatibilityRequirement {
	yaml, err := yaml.Marshal(testCRD)
	gomega.Expect(err).To(gomega.Succeed())

	return &openshiftapiextensionsv1.CompatibilityRequirement{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "test-requirement-",
		},
		Spec: openshiftapiextensionsv1.CompatibilityRequirementSpec{
			CompatibilitySchema: openshiftapiextensionsv1.CompatibilitySchema{
				CustomResourceDefinition: openshiftapiextensionsv1.CRDData{
					Type: openshiftapiextensionsv1.CRDDataTypeYAML,
					Data: string(yaml),
				},
				RequiredVersions: openshiftapiextensionsv1.APIVersions{
					DefaultSelection: openshiftapiextensionsv1.APIVersionSetTypeAllServed,
				},
			},
			CustomResourceDefinitionSchemaValidation: openshiftapiextensionsv1.CustomResourceDefinitionSchemaValidation{
				Action: openshiftapiextensionsv1.CRDAdmitActionDeny,
			},
			ObjectSchemaValidation: openshiftapiextensionsv1.ObjectSchemaValidation{
				Action: openshiftapiextensionsv1.CRDAdmitActionDeny,
			},
		},
		Status: openshiftapiextensionsv1.CompatibilityRequirementStatus{
			CRDName: testCRD.GetName(),
		},
	}
}

func generateProviderCRD(gvk schema.GroupVersionKind) *apiextensionsv1.CustomResourceDefinition {
	crd := GenerateSchemalessSpecStatusCRD(gvk)

	if crd.Labels == nil {
		crd.Labels = make(map[string]string)
	}

	crd.Labels[fmt.Sprintf("%s/%s", clusterv1.GroupVersion.Group, clusterv1.GroupVersion.Version)] = gvk.GroupVersion().Version

	return crd
}
