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
package upgradeable

import (
	"errors"
	"fmt"

	openshiftapiextensionsv1 "github.com/openshift/api/apiextensions/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	k8syaml "sigs.k8s.io/yaml"
)

var errUnsupportedCRDDataType = errors.New("unsupported CRD data type")

// requirementCRD decodes the target CRD embedded in a CompatibilityRequirement.
// The format is kept explicit so an unsupported future payload cannot fall
// through to YAML parsing.
func requirementCRD(requirement *openshiftapiextensionsv1.CompatibilityRequirement) (*apiextensionsv1.CustomResourceDefinition, error) {
	target := &apiextensionsv1.CustomResourceDefinition{}

	switch data := requirement.Spec.CompatibilitySchema.CustomResourceDefinition; data.Type {
	case openshiftapiextensionsv1.CRDDataTypeYAML:
		if err := k8syaml.Unmarshal([]byte(data.Data), target); err != nil {
			return nil, fmt.Errorf("parsing YAML CRD: %w", err)
		}
	default:
		return nil, fmt.Errorf("%w: %q", errUnsupportedCRDDataType, data.Type)
	}

	return target, nil
}

// missingFromTargetVersions reports recorded storage versions that the target CRD
// no longer declares. The Kubernetes API server keeps status.storedVersions as a
// record of storage formats that may still contain persisted objects, so every
// entry must remain in target spec.versions until storage migration completes and
// the storage migrator removes the entry.
func missingFromTargetVersions(live, target *apiextensionsv1.CustomResourceDefinition) []string {
	targetVersions := sets.New[string]()
	for _, version := range target.Spec.Versions {
		targetVersions.Insert(version.Name)
	}

	return sets.List(sets.New(live.Status.StoredVersions...).Difference(targetVersions))
}

func liveStorageVersion(crd *apiextensionsv1.CustomResourceDefinition) string {
	for _, version := range crd.Spec.Versions {
		if version.Storage {
			return version.Name
		}
	}

	return ""
}
