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
	"errors"
	"fmt"
	"strings"

	"github.com/openshift/cluster-capi-operator/pkg/controllers/crdcompatibility/crdvalidation"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/typed/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// The handoff uses two probes: a temporary ConfigMap webhook before switching
// registrations, and the real CRD validator before removing the old backend.
const (
	handoffProbeName    = "compatibility-requirements-hosted-probe"
	handoffProbePath    = "/crd-compatibility-checker-handoff-probe"
	handoffProbeWebhook = "handoff-probe.compatibilityrequirement.operator.openshift.io"
	handoffProbeDenial  = "hosted checker handoff probe reached the backend"
)

var (
	errHandoffProbeNotDenied = errors.New("the guest API accepted the dry-run handoff probe without a hosted denial")
	errHostedCRDProbeNotSeen = errors.New("the dry-run CRD update did not reach the hosted checker")
)

// serveHandoffProbe returns a recognizable denial only for the probe request.
// Check its scope here as well as in the registration so other requests are allowed.
func serveHandoffProbe(_ context.Context, req admission.Request) admission.Response {
	if ptr.Deref(req.DryRun, false) && req.Namespace == checkerNamespace && req.Name == handoffProbeName {
		return admission.Denied(handoffProbeDenial)
	}

	return admission.Allowed("")
}

// probeHostedRoute checks the guest API server's route and TLS trust using a
// separate registration, so failures leave the existing registrations in place.
func (h *legacyHandoff) probeHostedRoute(ctx context.Context) error {
	if err := h.ensureProbeRegistration(ctx); err != nil {
		return err
	}

	// Use a ConfigMap so this check works even when the old CRD or requirement
	// webhooks point to a Service with no endpoints. No probe object is stored.
	err := h.guest.Create(ctx, &corev1.ConfigMap{ObjectMeta: guestObject(handoffProbeName)}, client.DryRunAll)
	if err == nil {
		return errHandoffProbeNotDenied
	}

	// A TLS failure, timeout, or denial from a different webhook is not proof
	// that this hosted handler received the admission request.
	if !strings.Contains(err.Error(), fmt.Sprintf("admission webhook %q denied the request", handoffProbeWebhook)) ||
		!strings.Contains(err.Error(), handoffProbeDenial) {
		return fmt.Errorf("expected a denial from the hosted handoff probe: %w", err)
	}

	return nil
}

// probeCRDAdmission verifies that the guest API server uses the hosted CRD
// validator after the switch. It checks the hosted warning before cleanup can proceed.
func (h *legacyHandoff) probeCRDAdmission(ctx context.Context) error {
	// Capture the warning on this client without changing the manager's warning handler.
	warning := &crdProbeWarning{}
	cfg := rest.CopyConfig(h.config)
	cfg.WarningHandler = nil
	cfg.WarningHandlerWithContext = warning

	api, err := apiextensionsclient.NewForConfig(cfg)
	if err != nil {
		return fmt.Errorf("create CRD probe client: %w", err)
	}

	crds := api.CustomResourceDefinitions()

	crd, err := crds.Get(ctx, "compatibilityrequirements.apiextensions.openshift.io", metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read CRD for hosted admission probe: %w", err)
	}

	// Request the warning on an existing CRD without changing its schema.
	// Dry-run ensures the probe annotation is not stored.
	metav1.SetMetaDataAnnotation(&crd.ObjectMeta, crdvalidation.HostedProbeAnnotation, "true")

	if _, err := crds.Update(ctx, crd, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}}); err != nil {
		return fmt.Errorf("dry-run update CRD through the hosted checker: %w", err)
	}

	if !warning.seen {
		return errHostedCRDProbeNotSeen
	}

	return nil
}

// crdProbeWarning records only the marker from the hosted validator. An accepted
// update without that marker could come from the legacy backend or bypass the webhook.
type crdProbeWarning struct {
	seen bool
}

func (w *crdProbeWarning) HandleWarningHeaderWithContext(_ context.Context, _ int, _ string, text string) {
	if text == crdvalidation.HostedProbeWarning {
		w.seen = true
	}
}

// ensureProbeRegistration matches only the handoff's named dry-run ConfigMap.
// Ordinary ConfigMap writes do not depend on this temporary webhook.
func (h *legacyHandoff) ensureProbeRegistration(ctx context.Context) error {
	clientConfig, err := h.endpoint.ClientConfig(handoffProbePath)
	if err != nil {
		return fmt.Errorf("configure hosted handoff probe: %w", err)
	}

	config := &admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: handoffProbeName}}
	if _, err := controllerutil.CreateOrPatch(ctx, h.guest, config, func() error {
		config.Webhooks = []admissionregistrationv1.ValidatingWebhook{{
			Name:                    handoffProbeWebhook,
			ClientConfig:            clientConfig,
			SideEffects:             ptr.To(admissionregistrationv1.SideEffectClassNone),
			AdmissionReviewVersions: []string{"v1"},
			TimeoutSeconds:          ptr.To[int32](5),
			FailurePolicy:           ptr.To(admissionregistrationv1.Fail),
			MatchPolicy:             ptr.To(admissionregistrationv1.Equivalent),
			MatchConditions: []admissionregistrationv1.MatchCondition{{
				Name:       "handoff-dry-run",
				Expression: fmt.Sprintf("request.dryRun == true && request.namespace == %q && object.metadata.name == %q", checkerNamespace, handoffProbeName),
			}},
			Rules: []admissionregistrationv1.RuleWithOperations{{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"configmaps"},
					Scope:       ptr.To(admissionregistrationv1.NamespacedScope),
				},
			}},
		}}

		return nil
	}); err != nil {
		return fmt.Errorf("apply hosted handoff probe registration: %w", err)
	}

	return nil
}
