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
	"fmt"
	"strings"

	openshiftapiextensionsv1 "github.com/openshift/api/apiextensions/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Both kinds of per-requirement registration use this webhook name.
const legacyRequirementHook = "compatibilityrequirement.operator.openshift.io"

// legacyRegistration records one webhook that still targets the old Service.
// Deletion acts on the whole configuration object, so singleHook tells us
// whether a delete could also remove other webhooks.
type legacyRegistration struct {
	object      client.Object
	kind        string
	webhookName string
	singleHook  bool
}

// legacyRegistrations reads both configuration kinds directly from the guest
// API so cleanup sees recent updates without waiting for the controller cache.
// Look at every webhook, not just configurations created by the checker:
// any remaining reference blocks removal of the old Service.
func (h *legacyHandoff) legacyRegistrations(ctx context.Context) ([]legacyRegistration, error) {
	var validating admissionregistrationv1.ValidatingWebhookConfigurationList
	if err := h.guest.List(ctx, &validating); err != nil {
		return nil, fmt.Errorf("list validating webhook configurations: %w", err)
	}

	var mutating admissionregistrationv1.MutatingWebhookConfigurationList
	if err := h.guest.List(ctx, &mutating); err != nil {
		return nil, fmt.Errorf("list mutating webhook configurations: %w", err)
	}

	var registrations []legacyRegistration

	for i := range validating.Items {
		config := &validating.Items[i]
		for _, hook := range config.Webhooks {
			if usesLegacyService(hook.ClientConfig) {
				registrations = append(registrations, legacyRegistration{config, "ValidatingWebhookConfiguration", hook.Name, len(config.Webhooks) == 1})
			}
		}
	}

	for i := range mutating.Items {
		config := &mutating.Items[i]
		for _, hook := range config.Webhooks {
			if usesLegacyService(hook.ClientConfig) {
				registrations = append(registrations, legacyRegistration{config, "MutatingWebhookConfiguration", hook.Name, len(config.Webhooks) == 1})
			}
		}
	}

	return registrations, nil
}

func usesLegacyService(config admissionregistrationv1.WebhookClientConfig) bool {
	return config.Service != nil && config.Service.Namespace == checkerNamespace && config.Service.Name == legacyWebhook
}

// checkLegacyRegistrations checks for references to the old Service, not whether
// admission is working at the hosted endpoint. The installer and requirement
// controller update live registrations separately. This step only removes
// confirmed orphans and reports what still blocks cleanup.
func (h *legacyHandoff) checkLegacyRegistrations(ctx context.Context) error {
	registrations, err := h.legacyRegistrations(ctx)
	if err != nil || len(registrations) == 0 {
		return err
	}

	references := make([]string, 0, len(registrations))
	for _, registration := range registrations {
		if err := h.deleteOrphanedRegistration(ctx, registration); err != nil {
			return err
		}

		references = append(references, fmt.Sprintf("%s %q (webhook %q)", registration.kind, registration.object.GetName(), registration.webhookName))
	}

	// Re-read the registrations before cleanup, even when orphan deletion was accepted.
	return fmt.Errorf("%w: %s", errLegacyRegistrations, strings.Join(references, ", "))
}

// deleteOrphanedRegistration removes a checker-owned registration only when
// its original requirement no longer exists. A live requirement's registration
// must be updated in place, and unknown configurations are left alone.
func (h *legacyHandoff) deleteOrphanedRegistration(ctx context.Context, registration legacyRegistration) error {
	obj := registration.object
	owner := metav1.GetControllerOfNoCopy(obj)

	// Do not delete unknown or mixed registrations just because they reference
	// the legacy Service. The checker creates one named webhook per requirement.
	if !registration.singleHook || registration.webhookName != legacyRequirementHook || len(obj.GetOwnerReferences()) != 1 ||
		owner == nil || owner.APIVersion != openshiftapiextensionsv1.GroupVersion.String() || owner.Kind != "CompatibilityRequirement" ||
		owner.UID == "" || owner.Name != obj.GetName() {
		return nil
	}

	requirement := &openshiftapiextensionsv1.CompatibilityRequirement{}
	if err := h.guest.Get(ctx, client.ObjectKey{Name: owner.Name}, requirement); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("check owner of %s %q: %w", registration.kind, obj.GetName(), err)
	}

	// A requirement recreated with the same name does not own this registration.
	if requirement.UID == owner.UID {
		return nil
	}

	// Require the same UID and resource version we listed. If the configuration
	// was replaced or updated after the scan, the next retry checks it again.
	return h.delete(ctx, obj, client.Preconditions{UID: ptr.To(obj.GetUID()), ResourceVersion: ptr.To(obj.GetResourceVersion())})
}
