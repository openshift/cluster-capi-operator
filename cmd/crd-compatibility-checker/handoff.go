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

	"github.com/openshift/cluster-capi-operator/pkg/controllers"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	checkerNamespace          = controllers.DefaultCRDCompatibilityCheckerNamespace
	legacyOperator            = "compatibility-requirements-operator"
	legacyOperand             = "compatibility-requirements-controllers"
	legacyWebhook             = legacyOperand + "-webhook-service"
	legacyWriterBinding       = "system:openshift:" + checkerNamespace + ":" + legacyOperand
	legacyOperatorClusterRole = "system:openshift:" + checkerNamespace + ":" + legacyOperator
	legacyEventsBinding       = "system:openshift:compatibility-requirements-events"
)

var (
	errLegacyRegistrations = errors.New("webhook registrations still reference the legacy Service")
	errLegacyDeployment    = errors.New("waiting for HyperShift to remove the legacy Deployment")
)

// legacyHandoff handles cleanup, not the transfer of leadership. HyperShift
// must stop the old workloads and prevent guest CVO from restoring them.
// The shared guest Lease gates registration writes by the hosted checker, but
// it cannot prevent a legacy checker from starting again.
type legacyHandoff struct {
	guest    client.Client
	complete bool
}

// handoffRetryAfter gives expected waits a fixed retry interval. API errors
// use the installer controller's normal error backoff.
func handoffRetryAfter(err error) time.Duration {
	if errors.Is(err, errLegacyRegistrations) || errors.Is(err, errLegacyDeployment) {
		return 5 * time.Second
	}

	return 0
}

// finish runs after static registrations are applied. Per-requirement
// registrations are updated independently, so cleanup can take several passes.
func (h *legacyHandoff) finish(ctx context.Context) error {
	if h.complete {
		return nil
	}

	// These checks protect cleanup. HyperShift is responsible for ensuring
	// the legacy Pods have stopped; Deployment absence is not proof of that.
	for _, name := range []string{legacyOperator, legacyOperand} {
		deployment := &appsv1.Deployment{ObjectMeta: guestObject(name)}

		err := h.guest.Get(ctx, client.ObjectKeyFromObject(deployment), deployment)
		if err == nil {
			return fmt.Errorf("%w: %s", errLegacyDeployment, name)
		}

		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("check legacy Deployment %s (%s): %w", name, apierrors.ReasonForError(err), err)
		}
	}

	if err := h.checkLegacyRegistrations(ctx); err != nil {
		return err
	}

	if err := h.removeLegacyResources(ctx); err != nil {
		return err
	}

	// This flag only avoids repeat cleanup during this process. A new leader
	// can retry from the remaining guest resources; missing objects are OK.
	h.complete = true

	ctrl.LoggerFrom(ctx).Info("Finished requesting deletion of legacy checker resources",
		"mode", hostedMode, "guestNamespace", checkerNamespace, "legacyService", legacyWebhook)

	return nil
}

// removeLegacyResources deletes only resources dedicated to the old workloads.
// Keep the guest API, requirements, namespace, shared Lease, and events ClusterRole.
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
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: legacyWriterBinding}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: legacyWriterBinding}},
		&rbacv1.RoleBinding{ObjectMeta: guestObject(legacyOperator)},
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
		return fmt.Errorf("delete %T %s (%s): %w", obj, client.ObjectKeyFromObject(obj), apierrors.ReasonForError(err), err)
	}

	return nil
}

func guestObject(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: checkerNamespace}
}
