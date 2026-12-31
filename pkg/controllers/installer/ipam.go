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

package installer

import (
	"context"
	"errors"
	"fmt"
	"slices"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/ptr"
	"pkg.package-operator.run/boxcutter"
	"pkg.package-operator.run/boxcutter/probing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/cluster-capi-operator/pkg/controllers"
	"github.com/openshift/cluster-capi-operator/pkg/revisiongenerator"
)

const (
	ipamGroup         = "ipam.cluster.x-k8s.io"
	addressCRD        = "ipaddresses." + ipamGroup
	claimCRD          = "ipaddressclaims." + ipamGroup
	coreManager       = "capi-controller-manager"
	coreService       = "capi-webhook-service"
	standaloneService = "capi-ipam-conversion-webhook"
)

var errIPAMHandoff = errors.New("IPAM conversion handoff incomplete")

// isIPAMCRD reports whether name identifies the IPAddress or IPAddressClaim CRD.
func isIPAMCRD(name string) bool {
	return name == addressCRD || name == claimCRD
}

// isCoreManager reports whether obj is the core Cluster API manager Deployment.
func isCoreManager(obj client.Object) bool {
	return obj.GetObjectKind().GroupVersionKind().GroupKind() == deploymentGroupKind() &&
		obj.GetName() == coreManager && obj.GetNamespace() == controllers.DefaultCAPINamespace
}

// revisionIncludesIPAM reports whether the rendered revision contains either IPAM CRD.
func revisionIncludesIPAM(revision revisiongenerator.RenderedRevision) bool {
	for _, component := range revision.Components() {
		if slices.ContainsFunc(component.Objects(), func(obj *unstructured.Unstructured) bool {
			return isCRD(obj) && isIPAMCRD(obj.GetName())
		}) {
			return true
		}
	}

	return false
}

// ipamAdoptionProbe extends the core manager readiness check with conversion
// checks and waits for owners of unmanaged CRDs to switch away from standalone conversion.
func ipamAdoptionProbe(ctx context.Context, reader client.Reader, standalone, unmanaged []string) probing.Prober {
	base := progressProbe()

	return boxcutter.ProbeFunc(func(obj client.Object) probing.Result {
		result := base.Probe(obj)
		if result.Status != probing.StatusTrue {
			return result
		}

		for _, name := range standalone {
			if slices.Contains(unmanaged, name) {
				return probing.FalseResult(fmt.Sprintf("unmanaged %s still uses %s, its owner must switch conversion", name, standaloneService))
			}
		}

		if err := probeCoreConversion(ctx, reader); err != nil {
			return probing.FalseResult(err.Error())
		}

		return result
	})
}

// standaloneIPAMCRDs returns the live CRDs that still depend on the standalone
// conversion Service.
func standaloneIPAMCRDs(ctx context.Context, reader client.Reader) ([]string, error) {
	var standalone []string

	for _, name := range []string{addressCRD, claimCRD} {
		crd := &apiextensionsv1.CustomResourceDefinition{}
		if err := reader.Get(ctx, client.ObjectKey{Name: name}, crd); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}

			return nil, fmt.Errorf("reading %s before IPAM adoption: %w", name, err)
		}

		if !usesStandaloneService(conversionConfig(crd)) {
			continue
		}

		standalone = append(standalone, name)
	}

	return standalone, nil
}

// usesStandaloneService reports whether conversion points to the standalone
// webhook Service in the Cluster API namespace.
func usesStandaloneService(cfg *apiextensionsv1.WebhookClientConfig) bool {
	return cfg != nil && cfg.Service != nil && cfg.Service.Name == standaloneService &&
		cfg.Service.Namespace == controllers.DefaultCAPINamespace
}

// conversionConfig returns the CRD's webhook client configuration, if present.
func conversionConfig(crd *apiextensionsv1.CustomResourceDefinition) *apiextensionsv1.WebhookClientConfig {
	c := crd.Spec.Conversion
	if c == nil || c.Webhook == nil {
		return nil
	}

	return c.Webhook.ClientConfig
}

// verifyIPAMConversion checks both live IPAM CRDs and applies the core webhook
// and required version checks only to CRDs managed by the installer.
func verifyIPAMConversion(ctx context.Context, reader client.Reader, writer client.Writer, unmanaged []string) error {
	for _, name := range []string{addressCRD, claimCRD} {
		if err := verifyIPAM(ctx, reader, writer, name, !slices.Contains(unmanaged, name)); err != nil {
			return err
		}
	}

	return nil
}

// verifyIPAM checks the live CRD's webhook configuration and served versions.
// It exercises conversion through the API server with a dry-run create for each
// non-storage version.
func verifyIPAM(ctx context.Context, reader client.Reader, writer client.Writer, name string, managed bool) error {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := reader.Get(ctx, client.ObjectKey{Name: name}, crd); err != nil {
		return fmt.Errorf("checking %s after adoption: %w", name, err)
	}

	cfg := conversionConfig(crd)
	if usesStandaloneService(cfg) {
		return fmt.Errorf("%w: %s still uses %s", errIPAMHandoff, name, standaloneService)
	}

	if managed && (cfg == nil || crd.Spec.Conversion.Strategy != apiextensionsv1.WebhookConverter ||
		len(cfg.CABundle) == 0 || cfg.Service == nil || cfg.Service.Name != coreService ||
		cfg.Service.Namespace != controllers.DefaultCAPINamespace ||
		ptr.Deref(cfg.Service.Port, 443) != 443 || ptr.Deref(cfg.Service.Path, "") != "/convert") {
		return fmt.Errorf("%w: waiting for %s to use %s/convert with an injected CA bundle", errIPAMHandoff, name, coreService)
	}

	if managed {
		for _, version := range []string{"v1alpha1", "v1beta1", "v1beta2"} {
			if !slices.ContainsFunc(crd.Spec.Versions, func(v apiextensionsv1.CustomResourceDefinitionVersion) bool {
				return v.Name == version && v.Served
			}) {
				return fmt.Errorf("%w: %s does not serve %s", errIPAMHandoff, name, version)
			}
		}
	}

	for _, version := range crd.Spec.Versions {
		if !version.Served || version.Storage {
			continue
		}
		// A non-storage version forces a round trip through the API server's
		// storage codec even on clusters without any IPAM objects.
		obj := ipamProbeObject(crd.Spec.Names.Kind, version.Name)
		if err := writer.Create(ctx, obj, client.DryRunAll); err != nil {
			return fmt.Errorf("testing %s %s conversion through the API server: %w", name, version.Name, err)
		}
	}

	return nil
}

// ipamProbeObject builds a sample IPAM object for direct webhook and API server probes.
func ipamProbeObject(kind, version string) *unstructured.Unstructured {
	spec := map[string]any{"poolRef": map[string]any{"apiGroup": "ipam.example.com", "kind": "IPPool", "name": "pool"}}
	if kind == "IPAddress" {
		spec["address"] = "192.0.2.10"
		spec["prefix"] = int64(24)
		spec["gateway"] = "192.0.2.1"
		spec["claimRef"] = map[string]any{"name": "conversion-probe-" + string(uuid.NewUUID())}
	}

	obj := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	obj.SetAPIVersion(ipamGroup + "/" + version)
	obj.SetKind(kind)
	obj.SetNamespace(controllers.DefaultOperatorNamespace)
	obj.SetGenerateName("conversion-probe-")

	return obj
}
