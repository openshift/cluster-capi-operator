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
	"time"

	openshiftapiextensionsv1 "github.com/openshift/api/apiextensions/v1"
	"github.com/openshift/cluster-capi-operator/pkg/controllers"
	"github.com/openshift/cluster-capi-operator/pkg/controllers/crdcompatibility"
	"github.com/openshift/cluster-capi-operator/pkg/controllers/crdcompatibility/webhookconfig"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	checkerNamespace                 = controllers.DefaultCRDCompatibilityCheckerNamespace
	legacyOperator                   = "compatibility-requirements-operator"
	legacyOperand                    = "compatibility-requirements-controllers"
	legacyWebhook                    = legacyOperand + "-webhook-service"
	legacyWriterBinding              = "system:openshift:" + checkerNamespace + ":" + legacyOperand
	legacyOperatorClusterRole        = "system:openshift:" + checkerNamespace + ":" + legacyOperator
	legacyEventsBinding              = "system:openshift:compatibility-requirements-events"
	legacyReaderBinding              = "system:openshift:compatibility-requirements-legacy-reader"
	compatibilityRequirementResource = "compatibilityrequirements"
	createVerb                       = "create"

	requirementRegistrationName = "openshift-compatibility-requirements-apiextensions-openshift-io-v1-compatibilityrequirement-validation"
	crdRegistrationName         = "openshift-compatibility-requirements-apiextensions-k8s-io-v1-customresourcedefinition-validation"
)

var (
	errLegacyOperatorWriter = errors.New("waiting for the guest checker operator to lose write access")
	errLegacyWriter         = errors.New("waiting for the guest checker to lose write access")
	errLegacyReader         = errors.New("waiting for the guest checker read-only access")
	errLegacyOperand        = errors.New("waiting for the old guest checker Deployment to terminate")
	errLegacyRegistrations  = errors.New("webhook registrations still reference the legacy Service")
	errLegacyWriterRestored = errors.New("legacy checker writer binding returned after handoff; check guest CVO ownership")
	errLegacyAccessReview   = errors.New("legacy checker authorization review failed")
)

// legacyHandoff transfers guest registration writes to the hosted checker
// without shutting down the old listener while it may still receive requests.
// Remove the handoff and its RBAC when supported upgrades can no longer bring a guest checker.
type legacyHandoff struct {
	guest    client.Client
	config   *rest.Config
	endpoint *webhookconfig.Hosted
	// Recomputed from guest resources on bootstrap, not stored as a migration phase.
	pending bool
}

// prepare verifies the hosted route and fences the old writer before the
// installer changes any of the existing admission registrations.
func (h *legacyHandoff) prepare(ctx context.Context) error {
	// HyperShift must start this checker only after guest CVO is using a
	// payload that cannot recreate the old operator or its writer binding.
	pending, err := h.legacyResourcesExist(ctx)
	if err != nil {
		return err
	}

	h.pending = pending
	if !h.pending {
		return nil
	}

	if err := h.probeHostedRoute(ctx); err != nil {
		return err
	}

	if err := h.fenceLegacyOperator(ctx); err != nil {
		return err
	}

	return h.fenceLegacyWriter(ctx)
}

func handoffRetryAfter(err error) time.Duration {
	if errors.Is(err, errLegacyOperatorWriter) || errors.Is(err, errLegacyWriter) || errors.Is(err, errLegacyReader) ||
		errors.Is(err, errLegacyOperand) || errors.Is(err, errLegacyRegistrations) || errors.Is(err, errLegacyWriterRestored) {
		return 5 * time.Second
	}

	return 0
}

func (h *legacyHandoff) legacyResourcesExist(ctx context.Context) (bool, error) {
	for _, obj := range []client.Object{
		&appsv1.Deployment{ObjectMeta: guestObject(legacyOperator)},
		&appsv1.Deployment{ObjectMeta: guestObject(legacyOperand)},
		&corev1.Service{ObjectMeta: guestObject(legacyWebhook)},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: legacyWriterBinding}},
		&rbacv1.RoleBinding{ObjectMeta: guestObject(legacyOperator)},
		// A restart can occur after the last legacy workload was deleted.
		&admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: handoffProbeName}},
	} {
		err := h.guest.Get(ctx, client.ObjectKeyFromObject(obj), obj)
		if err == nil {
			return true, nil
		}

		if !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("check legacy resource %s: %w", client.ObjectKeyFromObject(obj), err)
		}
	}

	// Legacy webhook registrations can outlive all of the serving resources.
	registrations, err := h.legacyRegistrations(ctx)

	return len(registrations) > 0, err
}

func (h *legacyHandoff) fenceLegacyOperator(ctx context.Context) error {
	binding := &rbacv1.RoleBinding{ObjectMeta: guestObject(legacyOperator)}
	if err := h.delete(ctx, binding); err != nil {
		return err
	}

	// Deployment deletion alone cannot fence Pods on unreachable nodes. Verify
	// the operator cannot recreate or change the operand or PDB before deleting it.
	for _, attrs := range []authorizationv1.ResourceAttributes{
		{Namespace: checkerNamespace, Group: appsv1.GroupName, Resource: "deployments", Name: legacyOperand},
		{Namespace: checkerNamespace, Group: policyv1.GroupName, Resource: "poddisruptionbudgets", Name: legacyOperand + "-pdb"},
	} {
		for _, verb := range []string{createVerb, "update", "patch", "delete"} {
			check := attrs
			check.Verb = verb

			if verb == createVerb {
				check.Name = "" // The API server authorizes creates without a resource name.
			}

			allowed, err := h.legacyAccess(ctx, legacyOperator, check)
			if err != nil {
				return err
			}

			if allowed {
				return fmt.Errorf("%w: %s %s", errLegacyOperatorWriter, verb, check.Resource)
			}
		}
	}

	operator := &appsv1.Deployment{ObjectMeta: guestObject(legacyOperator)}

	return h.delete(ctx, operator, client.PropagationPolicy(metav1.DeletePropagationBackground))
}

func (h *legacyHandoff) fenceLegacyWriter(ctx context.Context) error {
	operand := &appsv1.Deployment{ObjectMeta: guestObject(legacyOperand)}

	err := h.guest.Get(ctx, client.ObjectKeyFromObject(operand), operand)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("check legacy operand: %w", err)
	}

	// A cleanup retry can find the probe but no operand. In that case there
	// is no legacy listener that still needs read access.
	needsReader := err == nil
	if needsReader {
		if err := h.guest.Get(ctx, client.ObjectKey{Name: legacyReaderBinding}, &rbacv1.ClusterRoleBinding{}); apierrors.IsNotFound(err) {
			return errLegacyReader
		} else if err != nil {
			return fmt.Errorf("check legacy reader binding: %w", err)
		}
	}

	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: legacyWriterBinding}}
	if err := h.delete(ctx, binding); err != nil {
		return err
	}

	if needsReader {
		if err := h.verifyLegacyReadAccess(ctx); err != nil {
			return err
		}
	}

	return h.verifyLegacyWriteAccessRevoked(ctx)
}

func (h *legacyHandoff) verifyLegacyReadAccess(ctx context.Context) error {
	for _, verb := range []string{"get", "list", "watch"} {
		allowed, err := h.legacyAccess(ctx, legacyOperand, authorizationv1.ResourceAttributes{
			Verb: verb, Group: openshiftapiextensionsv1.GroupVersion.Group, Resource: compatibilityRequirementResource,
		})
		if err != nil {
			return err
		}

		if !allowed {
			return fmt.Errorf("%w: %s requirements", errLegacyReader, verb)
		}
	}

	return nil
}

func (h *legacyHandoff) verifyLegacyWriteAccessRevoked(ctx context.Context) error {
	validating := authorizationv1.ResourceAttributes{Group: admissionregistrationv1.GroupName, Resource: "validatingwebhookconfigurations"}
	targets := []authorizationv1.ResourceAttributes{
		validating,
		{Group: admissionregistrationv1.GroupName, Resource: "mutatingwebhookconfigurations"},
		{Group: openshiftapiextensionsv1.GroupVersion.Group, Resource: compatibilityRequirementResource},
		{Group: openshiftapiextensionsv1.GroupVersion.Group, Resource: compatibilityRequirementResource, Subresource: "status"},
		{Group: openshiftapiextensionsv1.GroupVersion.Group, Resource: compatibilityRequirementResource, Subresource: "finalizers"},
	}

	// A successful binding deletion does not mean authorization has observed it.
	if err := h.verifyLegacyWritesDenied(ctx, "", targets); err != nil {
		return err
	}

	// A denial without a resource name says nothing about RBAC grants scoped
	// by resourceNames. Check the static registrations and each requirement,
	// which also gives its name to its validating and mutating registrations.
	for _, name := range []string{requirementRegistrationName, crdRegistrationName} {
		if err := h.verifyLegacyWritesDenied(ctx, name, []authorizationv1.ResourceAttributes{validating}); err != nil {
			return err
		}
	}

	var requirements openshiftapiextensionsv1.CompatibilityRequirementList
	if err := h.guest.List(ctx, &requirements); err != nil {
		return fmt.Errorf("list requirements for legacy authorization checks: %w", err)
	}

	for i := range requirements.Items {
		if err := h.verifyLegacyWritesDenied(ctx, requirements.Items[i].Name, targets); err != nil {
			return err
		}
	}

	return nil
}

func (h *legacyHandoff) verifyLegacyWritesDenied(ctx context.Context, name string, targets []authorizationv1.ResourceAttributes) error {
	verbs := []string{"update", "patch", "delete"}
	if name == "" {
		// The API server authorizes these creates without a resource name.
		verbs = append(verbs, createVerb)
	}

	for _, attrs := range targets {
		attrs.Name = name

		for _, verb := range verbs {
			attrs.Verb = verb

			allowed, err := h.legacyAccess(ctx, legacyOperand, attrs)
			if err != nil {
				return err
			}

			if allowed {
				return fmt.Errorf("%w: %s %s (subresource %q, name %q)", errLegacyWriter, verb, attrs.Resource, attrs.Subresource, name)
			}
		}
	}

	return nil
}

func (h *legacyHandoff) legacyAccess(ctx context.Context, serviceAccount string, attrs authorizationv1.ResourceAttributes) (bool, error) {
	review := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:               "system:serviceaccount:" + checkerNamespace + ":" + serviceAccount,
			Groups:             []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + checkerNamespace},
			ResourceAttributes: &attrs,
		},
	}
	if err := h.guest.Create(ctx, review); err != nil {
		return false, fmt.Errorf("check legacy checker authorization: %w", err)
	}

	if review.Status.EvaluationError != "" {
		return false, fmt.Errorf("%w: %s", errLegacyAccessReview, review.Status.EvaluationError)
	}

	return review.Status.Allowed, nil
}

// finish runs after the static registrations are installed. It can return an
// error and retry while the requirement reconciler retargets per-requirement webhooks.
func (h *legacyHandoff) finish(ctx context.Context) error {
	if !h.pending {
		return h.checkLegacyWritersRestored(ctx)
	}

	// Check actual Service references, not just known configuration names.
	// Both validating and mutating registrations can still point to the old listener.
	if err := h.checkLegacyRegistrations(ctx); err != nil {
		return err
	}

	// Stored registration changes do not show which backend admission called.
	// Require hosted responses before removing the old serving resources.
	if err := crdcompatibility.ProbeRequirementWebhook(ctx, h.guest); err != nil {
		return fmt.Errorf("verify requirement admission after handoff: %w", err)
	}

	if err := h.probeCRDAdmission(ctx); err != nil {
		return err
	}

	if err := h.waitForLegacyOperandDeletion(ctx); err != nil {
		return err
	}

	if err := h.removeLegacyResources(ctx); err != nil {
		return err
	}

	// Keep the probe until cleanup completes so a restart can resume cleanup.
	probe := &admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: handoffProbeName}}
	if err := h.delete(ctx, probe); err != nil {
		return err
	}

	h.pending = false

	return nil
}

// Report a CVO ownership regression instead of fighting a CVO that still owns
// the legacy RBAC. HyperShift must fix the ordering before the handoff can be safe.
func (h *legacyHandoff) checkLegacyWritersRestored(ctx context.Context) error {
	for _, obj := range []client.Object{
		&rbacv1.RoleBinding{ObjectMeta: guestObject(legacyOperator)},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: legacyWriterBinding}},
	} {
		key := client.ObjectKeyFromObject(obj)
		if err := h.guest.Get(ctx, key, obj); err == nil {
			return fmt.Errorf("%w: %T %s", errLegacyWriterRestored, obj, key)
		} else if !apierrors.IsNotFound(err) {
			return fmt.Errorf("check legacy writer binding %s: %w", key, err)
		}
	}

	return nil
}

func (h *legacyHandoff) waitForLegacyOperandDeletion(ctx context.Context) error {
	operand := &appsv1.Deployment{ObjectMeta: guestObject(legacyOperand)}
	if err := h.guest.Get(ctx, client.ObjectKeyFromObject(operand), operand); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return fmt.Errorf("check legacy operand deletion: %w", err)
	}

	// Wait only after hosted admission has taken over, so slow Pod termination
	// cannot block CRD writes. Leave the old identity and trust in place meanwhile.
	if err := h.delete(ctx, operand, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil {
		return err
	}

	return errLegacyOperand
}

func (h *legacyHandoff) removeLegacyResources(ctx context.Context) error {
	for _, obj := range []client.Object{
		&policyv1.PodDisruptionBudget{ObjectMeta: guestObject(legacyOperand + "-pdb")},
		&corev1.Service{ObjectMeta: guestObject(legacyOperand + "-metrics")},
		&corev1.Service{ObjectMeta: guestObject(legacyOperator + "-metrics")},
		&corev1.Secret{ObjectMeta: guestObject(legacyOperand + "-token")},
		&corev1.Secret{ObjectMeta: guestObject(legacyWebhook + "-cert")},
		&corev1.Secret{ObjectMeta: guestObject(legacyOperand + "-metrics-tls")},
		&corev1.Secret{ObjectMeta: guestObject(legacyOperator + "-metrics-tls")},
		&networkingv1.NetworkPolicy{ObjectMeta: guestObject("allow-egress-" + legacyOperand)},
		&networkingv1.NetworkPolicy{ObjectMeta: guestObject("allow-ingress-to-webhook")},
		&corev1.Service{ObjectMeta: guestObject(legacyWebhook)},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: legacyOperatorClusterRole}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: legacyOperatorClusterRole}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: legacyWriterBinding}},
		&rbacv1.RoleBinding{ObjectMeta: guestObject(legacyOperand)},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: legacyEventsBinding}},
		&rbacv1.Role{ObjectMeta: guestObject(legacyOperator)},
		&rbacv1.Role{ObjectMeta: guestObject(legacyOperand)},
		&corev1.ServiceAccount{ObjectMeta: guestObject(legacyOperator)},
		&corev1.ServiceAccount{ObjectMeta: guestObject(legacyOperand)},
	} {
		if err := h.delete(ctx, obj); err != nil {
			return err
		}
	}

	return nil
}

func (h *legacyHandoff) delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if err := h.guest.Delete(ctx, obj, opts...); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete %T %s: %w", obj, client.ObjectKeyFromObject(obj), err)
	}

	return nil
}

func guestObject(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: checkerNamespace}
}
