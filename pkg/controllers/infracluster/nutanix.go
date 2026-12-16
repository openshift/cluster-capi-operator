/*
Copyright 2025 Red Hat, Inc.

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
	"strconv"

	"github.com/go-logr/logr"
	nutanixv1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	credentialTypes "github.com/nutanix-cloud-native/prism-go-client/environment/credentials"
	configv1 "github.com/openshift/api/config/v1"
	mapiv1 "github.com/openshift/api/machine/v1"
	corev1 "k8s.io/api/core/v1"
	cerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	"github.com/openshift/cluster-capi-operator/pkg/operatorstatus"
	"github.com/openshift/cluster-capi-operator/pkg/util"
)

const (
	// ConfigNamespace is the namespace holding the user-provided CA bundle.
	ConfigNamespace = "openshift-config"
	// userCABundleConfigMapName is the ConfigMap the installer creates from install-config's additionalTrustBundle.
	userCABundleConfigMapName = "user-ca-bundle"
	// userCABundleKey is the key under which the user CA bundle is stored.
	userCABundleKey = "ca-bundle.crt"
	// nutanixTrustBundleKey is the key Cluster API provider Nutanix reads the trust bundle from.
	nutanixTrustBundleKey = "ca.crt"
	// nutanixTrustBundleConfigMapName is the ConfigMap holding the Prism Central trust bundle in the CAPI namespace.
	nutanixTrustBundleConfigMapName = "nutanix-prism-central-trust-bundle"
)

var (
	errNutanixPrismCentralNotSet      = errors.New("infrastructure PlatformSpec.Nutanix.PrismCentral is not set")
	errNutanixCredentialsSecretNotSet = errors.New("nutanix Machine API credentials secret is not set")
	errNutanixCredentialsDataMissing  = errors.New("nutanix credentials secret is missing credentials data")
)

// ensureNutanixCluster ensures the NutanixCluster cluster object exists.
func (r *InfraClusterController) ensureNutanixCluster(ctx context.Context, log logr.Logger) (client.Object, error) {
	if r.Infra.Spec.PlatformSpec.Nutanix == nil {
		return nil, errNutanixPrismCentralNotSet
	}

	// The provider looks up credentialRef in the NutanixCluster namespace as soon as the
	// cluster exists. Copy the Machine API credentials before creating or returning it.
	if err := r.ensureNutanixCredentialsSecret(ctx); err != nil {
		return nil, fmt.Errorf("failed to ensure Nutanix credentials secret: %w", err)
	}

	// When Prism Central uses a non-public CA, copy the user CA bundle into the CAPI namespace so
	// the provider can verify TLS. trustBundleRef is nil when no user CA bundle is configured.
	trustBundleRef, err := r.ensureNutanixTrustBundle(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to ensure Nutanix trust bundle: %w", err)
	}

	target := &nutanixv1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{
		Name:      r.Infra.Status.InfrastructureName,
		Namespace: r.CAPINamespace,
	}}

	// Checking whether InfraCluster object exists. If it doesn't, create it.
	if err := r.Get(ctx, client.ObjectKeyFromObject(target), target); err != nil && !cerrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get InfraCluster: %w", err)
	} else if err == nil {
		return target, nil
	}

	log.Info(fmt.Sprintf("NutanixCluster %s/%s does not exist, creating it", target.Namespace, target.Name))

	apiURL, err := url.Parse(r.Infra.Status.APIServerInternalURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse apiUrl: %w", err)
	}

	port, err := strconv.ParseInt(apiURL.Port(), 10, 32)
	if err != nil {
		return nil, fmt.Errorf("failed to parse apiUrl port: %w", err)
	}

	target = newNutanixCluster(r.Infra.Status.InfrastructureName, r.CAPINamespace, apiURL.Hostname(), int32(port), r.Infra.Spec.PlatformSpec.Nutanix.PrismCentral, trustBundleRef)

	if err := r.Create(ctx, target); err != nil {
		return nil, fmt.Errorf("failed to create InfraCluster: %w", err)
	}

	log.Info(fmt.Sprintf("InfraCluster '%s/%s' successfully created", r.CAPINamespace, r.Infra.Status.InfrastructureName))

	return target, nil
}

// newNutanixCluster builds the NutanixCluster managed by this controller.
func newNutanixCluster(name, namespace, host string, port int32, prismCentral configv1.NutanixPrismEndpoint, trustBundleRef *credentialTypes.NutanixTrustBundleReference) *nutanixv1.NutanixCluster {
	return &nutanixv1.NutanixCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			// The ManagedBy Annotation is set so CAPI infra providers ignore the InfraCluster object,
			// as that's managed externally, in this case by this controller.
			Annotations: map[string]string{
				clusterv1.ManagedByAnnotation: managedByAnnotationValueClusterCAPIOperatorInfraClusterController,
			},
		},
		Spec: nutanixv1.NutanixClusterSpec{
			ControlPlaneEndpoint: clusterv1beta1.APIEndpoint{
				Host: host,
				Port: port,
			},
			PrismCentral: &credentialTypes.NutanixPrismEndpoint{
				Address: prismCentral.Address,
				Port:    prismCentral.Port,
				// credentialRef is resolved in the NutanixCluster namespace by name.
				// ensureNutanixCredentialsSecret creates that Secret from the Machine API credentials.
				CredentialRef: &credentialTypes.NutanixCredentialReference{
					Kind:      credentialTypes.SecretKind,
					Name:      name,
					Namespace: namespace,
				},
				// additionalTrustBundle is set only when Prism Central uses a non-public CA.
				AdditionalTrustBundle: trustBundleRef,
			},
		},
	}
}

// ensureNutanixCredentialsSecret keeps the Secret referenced by NutanixCluster.spec.prismCentral.credentialRef
// in sync with the Machine API Prism Central credentials, so credential rotations propagate.
func (r *InfraClusterController) ensureNutanixCredentialsSecret(ctx context.Context) error {
	source, err := r.getNutanixMAPICredentialsSecret(ctx)
	if err != nil {
		return err
	}

	credentialsData := source.Data[credentialTypes.KeyName]
	if len(credentialsData) == 0 {
		return fmt.Errorf("%w: %s/%s", errNutanixCredentialsDataMissing, source.Namespace, source.Name)
	}

	target := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name:      r.Infra.Status.InfrastructureName,
		Namespace: r.CAPINamespace,
	}}

	if _, err := controllerutil.CreateOrPatch(ctx, r.Client, target, func() error {
		target.Type = corev1.SecretTypeOpaque
		target.Data = map[string][]byte{credentialTypes.KeyName: credentialsData}

		return nil
	}); err != nil {
		return fmt.Errorf("failed to sync Cluster API Nutanix credentials secret: %w", err)
	}

	return nil
}

// getNutanixMAPICredentialsSecret returns the Machine API secret referenced by a control plane provider spec.
func (r *InfraClusterController) getNutanixMAPICredentialsSecret(ctx context.Context) (*corev1.Secret, error) {
	providerSpec, err := getMAPIProviderSpec[mapiv1.NutanixMachineProviderConfig](ctx, r.Client, r.getRawMAPIProviderSpec)
	if err != nil {
		return nil, fmt.Errorf("unable to get Nutanix Machine API provider spec: %w", err)
	}

	if providerSpec.CredentialsSecret == nil || providerSpec.CredentialsSecret.Name == "" {
		return nil, errNutanixCredentialsSecretNotSet
	}

	mapiNamespace := r.MAPINamespace
	if mapiNamespace == "" {
		mapiNamespace = defaultMAPINamespace
	}

	source := &corev1.Secret{}
	sourceKey := types.NamespacedName{Namespace: mapiNamespace, Name: providerSpec.CredentialsSecret.Name}

	if err := r.Get(ctx, sourceKey, source); err != nil {
		return nil, fmt.Errorf("failed to get Machine API Nutanix credentials secret %s: %w", sourceKey, err)
	}

	return source, nil
}

// ensureNutanixTrustBundle keeps a copy of the user CA bundle in the CAPI namespace and returns a reference
// to it. A copy is required because the provider reads the bundle from the ca.crt key, while user-ca-bundle
// stores it under ca-bundle.crt. It returns a nil reference (and no error) when Prism Central uses a publicly
// trusted CA, in which case no user CA bundle is configured.
func (r *InfraClusterController) ensureNutanixTrustBundle(ctx context.Context) (*credentialTypes.NutanixTrustBundleReference, error) {
	caBundle, err := r.getUserCABundle(ctx)
	if err != nil {
		return nil, err
	}

	if caBundle == "" {
		return nil, nil //nolint:nilnil
	}

	target := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name:      nutanixTrustBundleConfigMapName,
		Namespace: r.CAPINamespace,
	}}

	if _, err := controllerutil.CreateOrPatch(ctx, r.Client, target, func() error {
		target.Data = map[string]string{nutanixTrustBundleKey: caBundle}

		return nil
	}); err != nil {
		return nil, fmt.Errorf("failed to sync Cluster API Nutanix trust bundle configmap: %w", err)
	}

	return newNutanixTrustBundleRef(r.CAPINamespace), nil
}

// getUserCABundle returns the PEM-encoded user CA bundle, or an empty string when it is not configured.
func (r *InfraClusterController) getUserCABundle(ctx context.Context) (string, error) {
	source := &corev1.ConfigMap{}
	sourceKey := types.NamespacedName{Namespace: ConfigNamespace, Name: userCABundleConfigMapName}

	if err := r.Get(ctx, sourceKey, source); err != nil {
		if cerrors.IsNotFound(err) {
			return "", nil
		}

		return "", fmt.Errorf("failed to get user CA bundle configmap %s: %w", sourceKey, err)
	}

	return source.Data[userCABundleKey], nil
}

// watchNutanixSources triggers reconciliation when the Prism Central credentials or trust bundle,
// or their copies in the CAPI namespace, change.
func (r *InfraClusterController) watchNutanixSources(b *builder.Builder) *builder.Builder {
	toClusterOperator := handler.EnqueueRequestsFromMapFunc(operatorstatus.ToClusterOperator)

	return b.
		Watches(&corev1.Secret{}, toClusterOperator,
			builder.WithPredicates(util.FilterNamespace(r.MAPINamespace))).
		Watches(&corev1.Secret{}, toClusterOperator,
			builder.WithPredicates(namedObjectPredicate(r.CAPINamespace, r.Infra.Status.InfrastructureName))).
		Watches(&corev1.ConfigMap{}, toClusterOperator,
			builder.WithPredicates(namedObjectPredicate(ConfigNamespace, userCABundleConfigMapName))).
		Watches(&corev1.ConfigMap{}, toClusterOperator,
			builder.WithPredicates(namedObjectPredicate(r.CAPINamespace, nutanixTrustBundleConfigMapName)))
}

// newNutanixTrustBundleRef returns a ConfigMap trust bundle reference in the given namespace.
func newNutanixTrustBundleRef(namespace string) *credentialTypes.NutanixTrustBundleReference {
	return &credentialTypes.NutanixTrustBundleReference{
		Kind:      credentialTypes.NutanixTrustBundleKindConfigMap,
		Name:      nutanixTrustBundleConfigMapName,
		Namespace: namespace,
	}
}
