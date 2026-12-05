// Copyright 2026 Red Hat, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package crdcompatibility

import (
	"context"
	"errors"
	"fmt"
	"strings"

	openshiftapiextensionsv1 "github.com/openshift/api/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const hostedProbeGenerateName = "crd-checker-probe-"

var (
	errProbeNotDenied    = errors.New("the guest API accepted the dry-run CompatibilityRequirement without a checker denial")
	errHostedProbeDenial = errors.New("hosted checker denied the admission probe")
)

// ProbeRequirementWebhook verifies that the guest API server can call the requirement validator.
func ProbeRequirementWebhook(ctx context.Context, guest client.Writer) error {
	// The outer resource satisfies the API schema, but the embedded CRD is invalid.
	// Dry-run ensures nothing is stored even if admission has not observed the registration yet.
	probe := &openshiftapiextensionsv1.CompatibilityRequirement{
		ObjectMeta: metav1.ObjectMeta{GenerateName: hostedProbeGenerateName},
		Spec: openshiftapiextensionsv1.CompatibilityRequirementSpec{
			CompatibilitySchema: openshiftapiextensionsv1.CompatibilitySchema{
				CustomResourceDefinition: openshiftapiextensionsv1.CRDData{
					Type: openshiftapiextensionsv1.CRDDataTypeYAML,
					Data: "{}",
				},
				RequiredVersions: openshiftapiextensionsv1.APIVersions{DefaultSelection: openshiftapiextensionsv1.APIVersionSetTypeStorageOnly},
			},
		},
	}

	err := guest.Create(ctx, probe, client.DryRunAll)
	if err == nil {
		return errProbeNotDenied
	}

	if !strings.Contains(err.Error(), fmt.Sprintf("admission webhook %q denied the request", controllerName)) ||
		!strings.Contains(err.Error(), errInvalidCompatibilityCRD.Error()) ||
		!strings.Contains(err.Error(), errHostedProbeDenial.Error()) {
		return fmt.Errorf("expected a CompatibilityRequirement denial from the hosted checker: %w", err)
	}

	return nil
}
