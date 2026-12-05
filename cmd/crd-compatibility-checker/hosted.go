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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"

	openshiftapiextensionsv1 "github.com/openshift/api/apiextensions/v1"
	"github.com/openshift/cluster-capi-operator/pkg/controllers"
	"github.com/openshift/cluster-capi-operator/pkg/controllers/crdcompatibility"
	crdcompatibilitybindata "github.com/openshift/cluster-capi-operator/pkg/controllers/crdcompatibility/bindata"
	"github.com/openshift/cluster-capi-operator/pkg/controllers/crdcompatibility/crdvalidation"
	"github.com/openshift/cluster-capi-operator/pkg/controllers/crdcompatibility/webhookconfig"
	"github.com/openshift/cluster-capi-operator/pkg/controllers/staticresourceinstaller"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2/textlogger"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"sigs.k8s.io/yaml"
)

const (
	hostedManagerName       = managerName + "-hosted"
	requirementWebhookAsset = "assets/compatibility-requirements-compatibility-requirement-webhook.yaml"
	guestKubeconfigEnv      = "GUEST_KUBECONFIG"
	webhookBaseURLEnv       = "WEBHOOK_BASE_URL"
	webhookCABundleFileEnv  = "WEBHOOK_CA_BUNDLE_FILE"
)

var (
	errGuestKubeconfigRequired = errors.New("GUEST_KUBECONFIG is required in hosted mode")
	errGuestCacheNotSynced     = errors.New("guest CompatibilityRequirement cache has not synced")
)

func runHosted() int {
	cfg, endpoint, err := loadHostedConfig()
	if err != nil {
		log := textlogger.NewLogger(textlogger.NewConfig()).WithName(hostedManagerName)
		log.Error(err, "unable to load hosted checker configuration")

		return 1
	}

	// Use a separate Lease from the standalone checker.
	return runChecker(cfg, hostedManagerName, func(ctx context.Context, mgr ctrl.Manager) error {
		return setupHostedControllers(ctx, mgr, endpoint)
	})
}

func setupHostedControllers(ctx context.Context, mgr ctrl.Manager, endpoint *webhookconfig.Hosted) error {
	// Handoff decisions use direct guest API reads for resources being changed.
	guest, err := client.New(mgr.GetConfig(), client.Options{Scheme: mgr.GetScheme(), Mapper: mgr.GetRESTMapper()})
	if err != nil {
		return fmt.Errorf("create guest handoff client: %w", err)
	}

	handoff := &legacyHandoff{guest: guest, config: mgr.GetConfig(), endpoint: endpoint}
	mgr.GetWebhookServer().Register(handoffProbePath, &admission.Webhook{Handler: admission.HandlerFunc(serveHandoffProbe)})

	assets := hostedAssets{Assets: crdcompatibilitybindata.Assets, endpoint: endpoint}
	installer := staticresourceinstaller.NewStaticResourceInstallerController(
		assets,
		corev1.ObjectReference{
			Kind: "Namespace",
			Name: controllers.DefaultCRDCompatibilityCheckerNamespace,
		},
	)
	installer.SetBootstrap(staticresourceinstaller.Bootstrap{
		Asset: requirementWebhookAsset,
		// The handoff gates registration writes, not the listener's serving readiness.
		Check: handoff.prepare,
		Verify: func(ctx context.Context) error {
			return crdcompatibility.ProbeRequirementWebhook(ctx, mgr.GetClient())
		},
		Complete:        handoff.finish,
		RetryAfter:      handoffRetryAfter,
		RefreshInterval: webhookconfig.RefreshInterval,
	})

	requirements := crdcompatibility.NewCompatibilityRequirementReconciler(mgr.GetClient())
	// Allow per-requirement writes after static registration, not after cleanup:
	// cleanup waits for those writes to remove references to the legacy Service.
	requirements.UseHostedWebhooks(endpoint, installer.Ready)

	crdValidator := crdvalidation.NewHostedValidator(mgr.GetClient())
	if err := setupControllers(ctx, mgr, requirements, crdValidator, installer.SetupWithManager); err != nil {
		return err
	}

	return addGuestCacheReadinessCheck(ctx, mgr)
}

func loadHostedConfig() (*rest.Config, *webhookconfig.Hosted, error) {
	cfg, err := loadGuestKubeconfig(os.Getenv(guestKubeconfigEnv))
	if err != nil {
		return nil, nil, err
	}

	endpoint, err := webhookconfig.NewHosted(os.Getenv(webhookBaseURLEnv), os.Getenv(webhookCABundleFileEnv))
	if err != nil {
		return nil, nil, fmt.Errorf("invalid hosted webhook configuration: %w", err)
	}

	return cfg, endpoint, nil
}

func loadGuestKubeconfig(path string) (*rest.Config, error) {
	if path == "" {
		return nil, errGuestKubeconfigRequired
	}

	// Load just this file. A deferred client config can fall back to in-cluster credentials.
	rules := &clientcmd.ClientConfigLoadingRules{ExplicitPath: path}

	config, err := rules.Load()
	if err != nil {
		return nil, fmt.Errorf("load guest kubeconfig: %w", err)
	}

	cfg, err := clientcmd.NewDefaultClientConfig(*config, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("build guest API client config: %w", err)
	}

	return cfg, nil
}

// hostedAssets renders the desired registrations for both initial install and drift repair.
type hostedAssets struct {
	staticresourceinstaller.Assets
	endpoint *webhookconfig.Hosted
}

func (a hostedAssets) Asset(name string) ([]byte, error) {
	data, err := a.Assets.Asset(name)
	if err != nil {
		return nil, fmt.Errorf("read webhook asset: %w", err)
	}

	config := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	if err := yaml.Unmarshal(data, config); err != nil {
		return nil, fmt.Errorf("decode webhook asset %s: %w", name, err)
	}

	if err := a.endpoint.Validating(config); err != nil {
		return nil, fmt.Errorf("configure hosted webhook asset %s: %w", name, err)
	}

	data, err = json.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("encode webhook asset %s: %w", name, err)
	}

	return data, nil
}

func addGuestCacheReadinessCheck(ctx context.Context, mgr ctrl.Manager) error {
	// All serving replicas need synced requirement data, even when they do not hold the Lease.
	informer, err := mgr.GetCache().GetInformer(ctx, &openshiftapiextensionsv1.CompatibilityRequirement{}, cache.BlockUntilSynced(false))
	if err != nil {
		return fmt.Errorf("get guest CompatibilityRequirement informer: %w", err)
	}

	if err := mgr.AddReadyzCheck("guest-cache", func(_ *http.Request) error {
		if !informer.HasSynced() {
			return errGuestCacheNotSynced
		}

		return nil
	}); err != nil {
		return fmt.Errorf("add guest cache readiness check: %w", err)
	}

	return nil
}
