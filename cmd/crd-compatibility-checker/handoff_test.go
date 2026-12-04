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
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	openshiftapiextensionsv1 "github.com/openshift/api/apiextensions/v1"
	"github.com/openshift/cluster-capi-operator/pkg/controllers/crdcompatibility/bindata"
	"github.com/openshift/cluster-capi-operator/pkg/controllers/crdcompatibility/objectpruning"
	"github.com/openshift/cluster-capi-operator/pkg/controllers/crdcompatibility/objectvalidation"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"
)

const crdWebhookAsset = "assets/compatibility-requirements-custom-resource-definition-webhook.yaml"

type legacyTestObjects struct {
	crd         *apiextensionsv1.CustomResourceDefinition
	requirement *openshiftapiextensionsv1.CompatibilityRequirement
	static      []*admissionregistrationv1.ValidatingWebhookConfiguration
	validating  *admissionregistrationv1.ValidatingWebhookConfiguration
	mutating    *admissionregistrationv1.MutatingWebhookConfiguration
}

func TestHandoffDetectsInterruptedCleanup(t *testing.T) {
	g := NewWithT(t)
	probe := &admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: handoffProbeName}}
	guest := fake.NewClientBuilder().WithObjects(probe).Build()
	handoff := &legacyHandoff{guest: guest}

	needed, err := handoff.legacyResourcesExist(t.Context())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(needed).To(BeTrue())
}

func TestHostedHandoffWaitsForTrustedRoute(t *testing.T) {
	ctx := t.Context()
	g := NewWithT(t)
	env := newHostedTestEnvironment(t)
	legacy := seedLegacyGuest(t, env.guest)

	env.writeCABundle(t, newTestCABundle(t))
	env.startManager(t, env.config, false)

	// Verify that admission tried the hosted probe and rejected its TLS certificate.
	g.Eventually(func() error {
		return env.guest.Create(ctx, &corev1.ConfigMap{ObjectMeta: guestObject(handoffProbeName)}, client.DryRunAll)
	}, 20*time.Second, 100*time.Millisecond).Should(MatchError(And(
		ContainSubstring(handoffProbeWebhook),
		ContainSubstring("x509: certificate signed by unknown authority"),
	)))

	g.Consistently(func(g Gomega) {
		operator := &appsv1.Deployment{ObjectMeta: guestObject(legacyOperator)}
		binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: legacyWriterBinding}}

		g.Expect(env.guest.Get(ctx, client.ObjectKeyFromObject(operator), operator)).To(Succeed())
		g.Expect(operator.DeletionTimestamp).To(BeNil())
		g.Expect(env.guest.Get(ctx, client.ObjectKeyFromObject(binding), binding)).To(Succeed())
		legacy.expectUnchangedRegistrations(ctx, g, env.guest)
	}, time.Second, 100*time.Millisecond).Should(Succeed())

	env.writeCABundle(t, env.webhooks.LocalServingCAData)
	legacy.verifyHandoff(t, env)
}

func TestHostedHandoffWaitsForLegacyWriteAccessToBeRevoked(t *testing.T) {
	t.Run("unrestricted grant", func(t *testing.T) { testHostedHandoffWithExtraWriter(t, false) })
	t.Run("grant scoped to a registration name", func(t *testing.T) { testHostedHandoffWithExtraWriter(t, true) })
}

func testHostedHandoffWithExtraWriter(t *testing.T, namedGrant bool) {
	t.Helper()

	ctx := t.Context()
	g := NewWithT(t)
	env := newHostedTestEnvironment(t)
	legacy := seedLegacyGuest(t, env.guest)

	const extraWriter = "extra-legacy-writer"

	rule := rbacv1.PolicyRule{
		APIGroups: []string{admissionregistrationv1.GroupName}, Resources: []string{"validatingwebhookconfigurations"}, Verbs: []string{"update"},
	}
	if namedGrant {
		rule.ResourceNames = []string{legacy.validating.Name}
	}

	seedLegacyBinding(ctx, g, env.guest, extraWriter, legacyOperand, rule)

	env.startManager(t, env.config, false)

	// Deleting the expected binding is insufficient while another grant permits writes.
	expectGuestObjectRemoved(t, env.guest, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: legacyWriterBinding}})

	if namedGrant {
		handoff := &legacyHandoff{guest: env.guest}

		g.Eventually(func(g Gomega) {
			err := handoff.verifyLegacyWriteAccessRevoked(ctx)
			g.Expect(err).To(MatchError(errLegacyWriter))
			g.Expect(err.Error()).To(ContainSubstring(legacy.validating.Name))
		}, 10*time.Second).Should(Succeed())
	}

	g.Consistently(func(g Gomega) {
		legacy.expectUnchangedRegistrations(ctx, g, env.guest)
	}, time.Second, 100*time.Millisecond).Should(Succeed())

	g.Expect(env.guest.Delete(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: extraWriter}})).To(Succeed())
	legacy.verifyHandoff(t, env)
}

func TestHostedHandoffFencesOperatorWithoutWaitingForItsDeletion(t *testing.T) {
	ctx := t.Context()
	g := NewWithT(t)
	env := newHostedTestEnvironment(t)
	legacy := seedLegacyGuest(t, env.guest)

	const extraWriter = "extra-legacy-operator-writer"
	seedLegacyBinding(ctx, g, env.guest, extraWriter, legacyOperator, rbacv1.PolicyRule{
		APIGroups: []string{appsv1.GroupName}, Resources: []string{"deployments"}, ResourceNames: []string{legacyOperand}, Verbs: []string{"patch"},
	})

	// Simulate a Deployment that cannot finish deletion even if the propagation policy changes.
	operator := &appsv1.Deployment{ObjectMeta: guestObject(legacyOperator)}
	g.Expect(env.guest.Get(ctx, client.ObjectKeyFromObject(operator), operator)).To(Succeed())
	operator.Finalizers = []string{"test.example.com/hold-deletion"}
	g.Expect(env.guest.Update(ctx, operator)).To(Succeed())
	g.Expect(env.guest.Delete(ctx, operator, client.PropagationPolicy(metav1.DeletePropagationForeground))).To(Succeed())

	env.startManager(t, env.config, false)
	expectGuestObjectRemoved(t, env.guest, &rbacv1.RoleBinding{ObjectMeta: guestObject(legacyOperator)})
	g.Consistently(func(g Gomega) {
		legacy.expectUnchangedRegistrations(ctx, g, env.guest)
	}, time.Second, 100*time.Millisecond).Should(Succeed())

	g.Expect(env.guest.Delete(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: extraWriter}})).To(Succeed())
	env.expectRegistrations(t, legacy.requirement.Name, env.webhooks.LocalServingCAData, 20*time.Second)
	assertCRDAdmission(t, env.guest, legacy.crd.Name, legacy.requirement.Name)
	g.Expect(env.guest.Get(ctx, client.ObjectKeyFromObject(operator), operator)).To(Succeed())
	g.Expect(operator.DeletionTimestamp).NotTo(BeNil())

	operator.Finalizers = nil
	g.Expect(env.guest.Update(ctx, operator)).To(Succeed())
	legacy.verifyHandoff(t, env)
}

func TestHostedHandoffRemovesOrphanedRegistrations(t *testing.T) {
	ctx := t.Context()
	g := NewWithT(t)
	env := newHostedTestEnvironment(t)
	legacy := seedLegacyGuest(t, env.guest)

	// Envtest has no garbage collector, so both owned registrations survive deletion of the requirement.
	g.Expect(env.guest.Delete(ctx, legacy.requirement)).To(Succeed())
	g.Expect(env.guest.Get(ctx, client.ObjectKeyFromObject(legacy.validating), &admissionregistrationv1.ValidatingWebhookConfiguration{})).To(Succeed())
	g.Expect(env.guest.Get(ctx, client.ObjectKeyFromObject(legacy.mutating), &admissionregistrationv1.MutatingWebhookConfiguration{})).To(Succeed())

	env.startManager(t, env.config, false)
	expectGuestObjectRemoved(t, env.guest, legacy.validating)
	expectGuestObjectRemoved(t, env.guest, legacy.mutating)
	verifyLegacyResourcesRemoved(t, env.guest)
}

func TestHostedHandoffResumesAfterRestart(t *testing.T) {
	ctx := t.Context()
	g := NewWithT(t)
	env := newHostedTestEnvironment(t)
	legacy := seedLegacyGuest(t, env.guest)

	// Keep one reference to the old Service without intercepting admission probes.
	webhook := legacy.static[0].Webhooks[0].DeepCopy()
	webhook.Name = "legacy-reference.example.com"
	webhook.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "never-match", Expression: "false"}}
	pinned := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "test-legacy-service-reference"},
		Webhooks:   []admissionregistrationv1.ValidatingWebhook{*webhook},
	}
	g.Expect(env.guest.Create(ctx, pinned)).To(Succeed())

	stop := env.startManager(t, env.config, false)
	env.expectRegistrations(t, legacy.requirement.Name, env.webhooks.LocalServingCAData, 20*time.Second)
	g.Consistently(func(g Gomega) {
		for _, obj := range []client.Object{
			&appsv1.Deployment{ObjectMeta: guestObject(legacyOperand)},
			&corev1.Service{ObjectMeta: guestObject(legacyWebhook)},
			&admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: handoffProbeName}},
		} {
			key := client.ObjectKeyFromObject(obj)
			g.Expect(env.guest.Get(ctx, key, obj)).To(Succeed(), "cleanup must wait before removing %T %s", obj, key)
			g.Expect(obj.GetDeletionTimestamp()).To(BeNil())
		}
	}, time.Second, 100*time.Millisecond).Should(Succeed())

	stop()
	g.Expect(env.guest.Delete(ctx, pinned)).To(Succeed())
	env.startManager(t, env.config, false)
	legacy.verifyHandoff(t, env)
}

func TestHostedHandoffWithGuestRBAC(t *testing.T) {
	ctx := t.Context()
	g := NewWithT(t)
	env := newHostedTestEnvironment(t)
	legacy := seedLegacyGuest(t, env.guest)
	installTestManifests(t, env.guest, "guest-rbac/hosted.yaml")

	// Use real guest authorization rules without relying on a token controller.
	cfg := rest.CopyConfig(env.config)
	cfg.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:" + checkerNamespace + ":compatibility-requirements-hosted",
		Groups:   []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + checkerNamespace},
	}
	env.startManager(t, cfg, true)
	legacy.verifyHandoff(t, env)

	lease := &coordinationv1.Lease{}
	g.Expect(env.guest.Get(ctx, client.ObjectKey{Namespace: checkerNamespace, Name: hostedManagerName + "-leader"}, lease)).To(Succeed())
	g.Expect(lease.Spec.HolderIdentity).To(HaveValue(Not(BeEmpty())))
}

func installTestManifests(t *testing.T, guest client.Client, paths ...string) {
	t.Helper()

	g := NewWithT(t)

	for _, path := range paths {
		data, err := os.ReadFile(path)
		g.Expect(err).NotTo(HaveOccurred())

		decoder := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)

		for {
			obj := &unstructured.Unstructured{}

			err := decoder.Decode(obj)
			if errors.Is(err, io.EOF) {
				break
			}

			g.Expect(err).NotTo(HaveOccurred(), "decode %s", path)
			g.Expect(guest.Create(t.Context(), obj)).To(Succeed(), "install %s %s from %s", obj.GetKind(), obj.GetName(), path)
		}
	}
}

func seedLegacyGuest(t *testing.T, guest client.Client) legacyTestObjects {
	t.Helper()

	ctx := t.Context()
	g := NewWithT(t)
	g.Expect(guest.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: checkerNamespace}})).To(Succeed())

	crd, requirement := createTestRequirement(t, guest)

	for _, name := range []string{legacyOperator, legacyOperand} {
		labels := map[string]string{"app": name}
		g.Expect(guest.Create(ctx, &appsv1.Deployment{
			ObjectMeta: guestObject(name),
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "test", Image: "unused"}}},
				},
			},
		})).To(Succeed())
	}

	// There are no guest workers or endpoints. The old registrations still exist.
	g.Expect(guest.Create(ctx, &corev1.Service{
		ObjectMeta: guestObject(legacyWebhook),
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 443}}},
	})).To(Succeed())

	installTestManifests(t, guest,
		"../../manifests/0000_20_crd-compatibility-checker_01_service_account.yaml",
		"../../manifests/0000_20_crd-compatibility-checker_02_rbac_roles.yaml",
		"../../manifests/0000_20_crd-compatibility-checker_03_rbac_bindings.yaml",
		"../../manifests/0000_21_crd-compatibility-checker-operator_00_service-account.yaml",
		"../../manifests/0000_21_crd-compatibility-checker-operator_01_rbac-roles.yaml",
		"../../manifests/0000_21_crd-compatibility-checker-operator_02_rbac-bindings.yaml",
		"guest-rbac/legacy-reader.yaml",
	)

	g.Expect(guest.Create(ctx, &policyv1.PodDisruptionBudget{
		ObjectMeta: guestObject(legacyOperand + "-pdb"),
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: ptr.To(intstr.FromInt32(1)),
			Selector:     &metav1.LabelSelector{MatchLabels: map[string]string{"app": legacyOperand}},
		},
	})).To(Succeed())

	assets := []string{requirementWebhookAsset, crdWebhookAsset}
	static := make([]*admissionregistrationv1.ValidatingWebhookConfiguration, 0, len(assets))

	for _, asset := range assets {
		data, err := bindata.Assets.Asset(asset)
		g.Expect(err).NotTo(HaveOccurred())

		config := &admissionregistrationv1.ValidatingWebhookConfiguration{}
		g.Expect(yaml.Unmarshal(data, config)).To(Succeed())
		g.Expect(guest.Create(ctx, config)).To(Succeed())
		static = append(static, config)
	}

	validating := objectvalidation.ValidatingWebhookConfigurationFor(requirement, crd)
	mutating := objectpruning.MutatingWebhookConfigurationFor(requirement, crd)

	g.Expect(guest.Create(ctx, validating)).To(Succeed())
	g.Expect(guest.Create(ctx, mutating)).To(Succeed())

	return legacyTestObjects{crd: crd, requirement: requirement, static: static, validating: validating, mutating: mutating}
}

func seedLegacyBinding(ctx context.Context, g Gomega, guest client.Client, name, serviceAccount string, rule rbacv1.PolicyRule) {
	g.Expect(guest.Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: []rbacv1.PolicyRule{rule}})).To(Succeed())
	g.Expect(guest.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: serviceAccount, Namespace: checkerNamespace}},
	})).To(Succeed())
}

func completeLegacyOperandDeletion(t *testing.T, guest client.Client) {
	t.Helper()

	ctx := t.Context()
	g := NewWithT(t)
	operand := &appsv1.Deployment{ObjectMeta: guestObject(legacyOperand)}

	g.Eventually(func(g Gomega) {
		g.Expect(guest.Get(ctx, client.ObjectKeyFromObject(operand), operand)).To(Succeed())
		g.Expect(operand.DeletionTimestamp).NotTo(BeNil())
	}, 20*time.Second).Should(Succeed())

	// Do not remove the old listener's identity before it has stopped.
	g.Expect(guest.Get(ctx, client.ObjectKey{Namespace: checkerNamespace, Name: legacyOperand}, &corev1.ServiceAccount{})).To(Succeed())
	// Envtest has no garbage collector. Simulate completion of foreground deletion.
	operand.Finalizers = nil
	g.Expect(guest.Update(ctx, operand)).To(Succeed())
}

func expectGuestObjectRemoved(t *testing.T, guest client.Client, obj client.Object) {
	t.Helper()

	g := NewWithT(t)
	key := client.ObjectKeyFromObject(obj)
	g.Eventually(func() error {
		return guest.Get(t.Context(), key, obj)
	}, 20*time.Second, 100*time.Millisecond).Should(MatchError(apierrors.IsNotFound, "a NotFound error"), "expected %T %s to be removed", obj, key)
}

func (l legacyTestObjects) expectUnchangedRegistrations(ctx context.Context, g Gomega, guest client.Client) {
	objects := make([]client.Object, 0, 2+len(l.static))

	objects = append(objects, l.validating, l.mutating)
	for _, obj := range l.static {
		objects = append(objects, obj)
	}

	for _, original := range objects {
		current := original.DeepCopyObject().(client.Object)
		key := client.ObjectKeyFromObject(original)
		g.Expect(guest.Get(ctx, key, current)).To(Succeed())
		g.Expect(current.GetResourceVersion()).To(Equal(original.GetResourceVersion()), "registration %T %s changed before it was safe to switch", current, key)
	}
}

func verifyLegacyResourcesRemoved(t *testing.T, guest client.Client) {
	t.Helper()

	completeLegacyOperandDeletion(t, guest)

	for _, obj := range []client.Object{
		&appsv1.Deployment{ObjectMeta: guestObject(legacyOperator)},
		&policyv1.PodDisruptionBudget{ObjectMeta: guestObject(legacyOperand + "-pdb")},
		&appsv1.Deployment{ObjectMeta: guestObject(legacyOperand)},
		&corev1.Service{ObjectMeta: guestObject(legacyWebhook)},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: legacyWriterBinding}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: legacyOperatorClusterRole}},
		&rbacv1.RoleBinding{ObjectMeta: guestObject(legacyOperator)},
		&rbacv1.RoleBinding{ObjectMeta: guestObject(legacyOperand)},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: legacyEventsBinding}},
		&corev1.ServiceAccount{ObjectMeta: guestObject(legacyOperator)},
		&corev1.ServiceAccount{ObjectMeta: guestObject(legacyOperand)},
		&admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: handoffProbeName}},
	} {
		expectGuestObjectRemoved(t, guest, obj)
	}

	// HyperShift owns the temporary read grant. Leave it and the shared event ClusterRole in place.
	g := NewWithT(t)
	g.Expect(guest.Get(t.Context(), client.ObjectKey{Name: legacyReaderBinding}, &rbacv1.ClusterRoleBinding{})).To(Succeed())
	g.Expect(guest.Get(t.Context(), client.ObjectKey{Name: legacyEventsBinding}, &rbacv1.ClusterRole{})).To(Succeed())
}

func (l legacyTestObjects) verifyHandoff(t *testing.T, env hostedTestEnvironment) {
	t.Helper()

	ctx := t.Context()
	g := NewWithT(t)
	guest := env.guest
	verifyLegacyResourcesRemoved(t, guest)

	validating := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	mutating := &admissionregistrationv1.MutatingWebhookConfiguration{}
	requirement := &openshiftapiextensionsv1.CompatibilityRequirement{}
	key := client.ObjectKeyFromObject(l.requirement)
	g.Expect(guest.Get(ctx, key, validating)).To(Succeed())
	g.Expect(guest.Get(ctx, key, mutating)).To(Succeed())
	g.Expect(guest.Get(ctx, key, requirement)).To(Succeed())
	g.Expect(validating.UID).To(Equal(l.validating.UID))
	g.Expect(mutating.UID).To(Equal(l.mutating.UID))
	g.Expect(requirement.UID).To(Equal(l.requirement.UID))

	for _, original := range l.static {
		current := &admissionregistrationv1.ValidatingWebhookConfiguration{}
		g.Expect(guest.Get(ctx, client.ObjectKeyFromObject(original), current)).To(Succeed())
		g.Expect(current.UID).To(Equal(original.UID))
	}

	env.expectRegistrations(t, l.requirement.Name, env.webhooks.LocalServingCAData, 20*time.Second)
}
