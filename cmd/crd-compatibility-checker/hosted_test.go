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
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	openshiftapiextensionsv1 "github.com/openshift/api/apiextensions/v1"
	"github.com/openshift/cluster-capi-operator/pkg/controllers/crdcompatibility/webhookconfig"
	"github.com/openshift/cluster-capi-operator/pkg/test"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controllerconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

const (
	checkerLeaseName            = "crd-compatibility-checker-leader"
	requirementRegistrationName = "openshift-compatibility-requirements-apiextensions-openshift-io-v1-compatibilityrequirement-validation"
	crdRegistrationName         = "openshift-compatibility-requirements-apiextensions-k8s-io-v1-customresourcedefinition-validation"
)

func TestHostedModeDoesNotDiscoverKubeconfig(t *testing.T) {
	g := NewWithT(t)
	t.Setenv(guestKubeconfigEnv, "")

	_, _, err := loadHostedConfig()
	g.Expect(err).To(MatchError(errGuestKubeconfigRequired))
	g.Expect(runHosted()).To(Equal(1))
}

func TestHostedAdmission(t *testing.T) {
	t.Run("without legacy workloads", func(t *testing.T) { testHostedAdmission(t, false) })
	t.Run("upgrade with an unavailable guest backend", func(t *testing.T) { testHostedAdmission(t, true) })
}

func TestHostedRegistrationsRefreshCABundle(t *testing.T) {
	env := newHostedTestEnvironment(t)
	env.startManager(t, env.config, false)

	_, requirement := createTestRequirement(t, env.guest)
	caBundle := env.webhooks.LocalServingCAData
	env.expectRegistrations(t, requirement.Name, caBundle, 20*time.Second)

	// Add trust without dropping the current CA. Change only the file, not any API object.
	rotatedBundle := append(append([]byte(nil), caBundle...), newTestCABundle(t)...)
	env.writeCABundle(t, rotatedBundle)
	env.expectRegistrations(t, requirement.Name, rotatedBundle, webhookconfig.RefreshInterval+20*time.Second)
}

func testHostedAdmission(t *testing.T, upgrade bool) {
	t.Helper()

	env := newHostedTestEnvironment(t)
	if upgrade {
		legacy := seedLegacyGuest(t, env.guest)
		env.startManager(t, env.config, false)
		legacy.verifyHandoff(t, env)
		assertCRDAdmission(t, env.guest, legacy.crd.Name, legacy.requirement.Name)

		return
	}

	env.startManager(t, env.config, false)
	crd, requirement := createTestRequirement(t, env.guest)
	env.expectRegistrations(t, requirement.Name, env.webhooks.LocalServingCAData, 20*time.Second)
	assertCRDAdmission(t, env.guest, crd.Name, requirement.Name)
}

type hostedTestEnvironment struct {
	guest    client.Client
	config   *rest.Config
	webhooks envtest.WebhookInstallOptions
	baseURL  string
	caFile   string
}

func newHostedTestEnvironment(t *testing.T) hostedTestEnvironment {
	t.Helper()
	RegisterTestingT(t)

	g := NewWithT(t)
	testEnv := &envtest.Environment{}
	cfg, guest, err := test.StartEnvTest(testEnv)
	g.Expect(err).NotTo(HaveOccurred())
	t.Cleanup(func() { g.Expect(test.StopEnvTest(testEnv)).To(Succeed()) })

	options := testEnv.WebhookInstallOptions
	env := hostedTestEnvironment{
		guest:    guest,
		config:   cfg,
		webhooks: options,
		baseURL:  "https://" + net.JoinHostPort(options.LocalServingHost, strconv.Itoa(options.LocalServingPort)),
		caFile:   filepath.Join(t.TempDir(), "ca.crt"),
	}
	env.writeCABundle(t, options.LocalServingCAData)

	return env
}

func (h hostedTestEnvironment) writeCABundle(t *testing.T, bundle []byte) {
	t.Helper()

	g := NewWithT(t)
	staged := h.caFile + ".new"
	g.Expect(os.WriteFile(staged, bundle, 0600)).To(Succeed())
	g.Expect(os.Rename(staged, h.caFile)).To(Succeed())
}

func newTestCABundle(t *testing.T) []byte {
	t.Helper()

	options := envtest.WebhookInstallOptions{LocalServingHost: "localhost", LocalServingPort: 443}
	NewWithT(t).Expect(options.PrepWithoutInstalling()).To(Succeed())
	t.Cleanup(func() { NewWithT(t).Expect(options.Cleanup()).To(Succeed()) })

	return options.LocalServingCAData
}

func (h hostedTestEnvironment) startManager(t *testing.T, cfg *rest.Config, leaderElection bool) func() {
	t.Helper()

	g := NewWithT(t)
	endpoint, err := webhookconfig.NewHosted(h.baseURL, h.caFile)
	g.Expect(err).NotTo(HaveOccurred())

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                        h.guest.Scheme(),
		Metrics:                       metricsserver.Options{BindAddress: "0"},
		Controller:                    controllerconfig.Controller{SkipNameValidation: ptr.To(true)},
		LeaderElection:                leaderElection,
		LeaderElectionID:              checkerLeaseName,
		LeaderElectionNamespace:       checkerNamespace,
		LeaderElectionReleaseOnCancel: true,
		WebhookServer: webhook.NewServer(webhook.Options{
			CertDir: h.webhooks.LocalServingCertDir,
			Host:    h.webhooks.LocalServingHost,
			Port:    h.webhooks.LocalServingPort,
		}),
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(setupHostedControllers(t.Context(), mgr, endpoint)).To(Succeed())

	informer, err := mgr.GetCache().GetInformer(t.Context(), &openshiftapiextensionsv1.CompatibilityRequirement{}, cache.BlockUntilSynced(false))
	g.Expect(err).NotTo(HaveOccurred())

	stop := startTestManager(t, mgr)
	checkWebhook := mgr.GetWebhookServer().StartedChecker()

	// Wait for serving readiness even if the manager has not acquired the Lease.
	g.Eventually(func(g Gomega) {
		g.Expect(informer.HasSynced()).To(BeTrue())
		g.Expect(checkWebhook(&http.Request{})).To(Succeed())
	}, 20*time.Second, 100*time.Millisecond).Should(Succeed())

	return stop
}

func startTestManager(t *testing.T, mgr ctrl.Manager) func() {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- mgr.Start(ctx) }()

	stop := sync.OnceFunc(func() {
		cancel()

		select {
		case err := <-done:
			NewWithT(t).Expect(err).NotTo(HaveOccurred())
		case <-time.After(10 * time.Second):
			t.Error("manager did not stop")
		}
	})
	t.Cleanup(stop)

	return stop
}

func createTestRequirement(t *testing.T, guest client.Client) (*apiextensionsv1.CustomResourceDefinition, *openshiftapiextensionsv1.CompatibilityRequirement) {
	t.Helper()

	ctx := t.Context()
	g := NewWithT(t)
	crd := test.GenerateTestCRD()
	// Build the requirement before Create can clear the test CRD's TypeMeta.
	requirement := test.GenerateTestCompatibilityRequirement(crd)
	requirement.Spec.ObjectSchemaValidation.Action = openshiftapiextensionsv1.CRDAdmitActionDeny

	g.Expect(guest.Create(ctx, crd)).To(Succeed())
	g.Expect(guest.Create(ctx, requirement)).To(Succeed())

	return crd, requirement
}

func (h hostedTestEnvironment) expectRegistrations(t *testing.T, requirementName string, caBundle []byte, timeout time.Duration) {
	t.Helper()

	g := NewWithT(t)
	g.Eventually(func(g Gomega) {
		for _, obj := range []client.Object{
			&admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: requirementRegistrationName}},
			&admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: crdRegistrationName}},
			&admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: requirementName}},
			&admissionregistrationv1.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: requirementName}},
		} {
			key := client.ObjectKeyFromObject(obj)
			g.Expect(h.guest.Get(t.Context(), key, obj)).To(Succeed())
			g.Expect(obj).To(HaveField("Webhooks", ConsistOf(HaveField("ClientConfig", hostedTarget(h.baseURL, caBundle)))), "webhook registration %T %s", obj, key)
			g.Expect(obj.GetAnnotations()).NotTo(HaveKey("service.beta.openshift.io/inject-cabundle"), "webhook registration %T %s", obj, key)
		}
	}, timeout, 100*time.Millisecond).Should(Succeed())
}

func assertCRDAdmission(t *testing.T, guest client.Client, crdName, requirementName string) {
	t.Helper()

	ctx := t.Context()
	g := NewWithT(t)
	fresh := &apiextensionsv1.CustomResourceDefinition{}
	// The API server may not have observed the registration change yet.
	g.Eventually(func(g Gomega) {
		g.Expect(guest.Get(ctx, client.ObjectKey{Name: crdName}, fresh)).To(Succeed())
		fresh.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["optionalField"] = apiextensionsv1.JSONSchemaProps{Type: "string"}
		g.Expect(guest.Update(ctx, fresh)).To(Succeed())
	}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

	delete(fresh.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties, "status")
	fresh.Spec.Versions[0].Subresources = nil
	// Do not persist the incompatible change if admission has not observed the registration yet.
	g.Eventually(func() error { return guest.Update(ctx, fresh.DeepCopy(), client.DryRunAll) }, 10*time.Second, 100*time.Millisecond).Should(MatchError(And(
		ContainSubstring("CRD is not compatible with CompatibilityRequirements"),
		ContainSubstring(requirementName),
	)))
}

func hostedTarget(baseURL string, caBundle []byte) OmegaMatcher {
	return SatisfyAll(
		HaveField("Service", BeNil()),
		HaveField("URL", HaveValue(HavePrefix(baseURL+"/"))),
		HaveField("CABundle", Equal(caBundle)),
	)
}
