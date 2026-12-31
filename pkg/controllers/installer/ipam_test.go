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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"pkg.package-operator.run/boxcutter/probing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openshift/cluster-capi-operator/pkg/controllers"
	"github.com/openshift/cluster-capi-operator/pkg/providerimages"
	"github.com/openshift/cluster-capi-operator/pkg/revisiongenerator"
	"github.com/openshift/cluster-capi-operator/pkg/test"
)

// ipamCRD builds an adoptable IPAM test CRD with the given conversion Service.
func ipamCRD(kind, service string) *apiextensionsv1.CustomResourceDefinition {
	crd := test.GenerateCRD(schema.GroupVersionKind{Group: ipamGroup, Version: "v1beta2", Kind: kind}, "v1alpha1", "v1beta1")
	crd.Annotations = map[string]string{revisiongenerator.AdoptExistingAnnotation: revisiongenerator.AdoptExistingAlways}
	crd.Spec.Conversion = &apiextensionsv1.CustomResourceConversion{
		Strategy: apiextensionsv1.WebhookConverter,
		Webhook: &apiextensionsv1.WebhookConversion{
			ConversionReviewVersions: []string{"v1"},
			ClientConfig: &apiextensionsv1.WebhookClientConfig{
				CABundle: []byte("ca"),
				Service:  &apiextensionsv1.ServiceReference{Name: service, Namespace: controllers.DefaultCAPINamespace, Path: ptr.To("/convert")},
			},
		},
	}

	return crd
}

var _ = Describe("IPAM handoff", func() {
	var (
		manager        *unstructured.Unstructured
		address, claim *apiextensionsv1.CustomResourceDefinition
	)

	BeforeEach(func() {
		manager = deployment("True")
		manager.SetName("capi-controller-manager")
		manager.SetNamespace(controllers.DefaultCAPINamespace)

		address = ipamCRD("IPAddress", coreService)
		claim = ipamCRD("IPAddressClaim", coreService)
	})

	newRevision := func() revisiongenerator.InstallerRevision {
		profile := test.NewProviderImageManifests(GinkgoTB(), "core").WithManifests(
			test.CRDToYAML(address), test.CRDToYAML(claim), test.CRDToYAML(test.GenerateCRD(testCRDGVK)),
			strings.Replace(test.DeploymentYAML(manager.GetName()), "namespace: default", "namespace: "+manager.GetNamespace(), 1),
		).Build()
		rendered, err := revisiongenerator.NewRenderedRevision([]providerimages.ProviderImageManifests{profile})
		Expect(err).NotTo(HaveOccurred())
		rev, err := rendered.ForInstall("5.2.0", 1)
		Expect(err).NotTo(HaveOccurred())

		return rev
	}

	DescribeTable("should defer both CRDs only while standalone is in use", func(ctx context.Context, addressService, claimService string, deferAdoption bool) {
		builder := fake.NewClientBuilder().WithScheme(cl.Scheme())
		if addressService != "" {
			builder.WithObjects(ipamCRD("IPAddress", addressService), ipamCRD("IPAddressClaim", claimService))
		}

		c := builder.Build()
		rev := newRevision()
		standalone, err := standaloneIPAMCRDs(ctx, c)
		Expect(err).NotTo(HaveOccurred())

		var probe probing.Prober
		if len(standalone) > 0 {
			probe = ipamAdoptionProbe(ctx, c, standalone, nil)
		}

		bc, err := toBoxcutterRevision(rev, nil, noopCollector, probe)
		Expect(err).NotTo(HaveOccurred())

		phases := bc.GetPhases()
		Expect(phases[1].GetObjects()).To(HaveLen(1))
		Expect(phases[1].GetObjects()[0].GetName()).To(Equal(manager.GetName()))

		if !deferAdoption {
			Expect(phases).To(HaveLen(2))
			Expect(phases[0].GetObjects()).To(HaveLen(3))

			return
		}

		Expect(phases).To(HaveLen(3))
		Expect(phases[0].GetObjects()).To(HaveLen(1))
		Expect(phases[2].GetObjects()).To(ConsistOf(
			WithTransform(client.Object.GetName, Equal(addressCRD)),
			WithTransform(client.Object.GetName, Equal(claimCRD)),
		))
	},
		Entry("fresh install", "", "", false),
		Entry("upgrade", standaloneService, standaloneService, true),
		Entry("restart after address", coreService, standaloneService, true),
		Entry("restart after claim", standaloneService, coreService, true),
		Entry("restart after both", coreService, coreService, false),
	)

	It("should reject failed conversion through the webhook Service", func(ctx context.Context) {
		server := httptest.NewTLSServer(conversionHandler("IPAddressClaim"))
		DeferCleanup(server.Close)

		Expect(checkConversions(ctx, server.Client(), server.URL)).To(MatchError(ContainSubstring("IPAddressClaim")))
	})

	It("should verify the webhook certificate", func(ctx context.Context) {
		server := httptest.NewTLSServer(conversionHandler(""))
		DeferCleanup(server.Close)

		Expect(checkConversions(ctx, http.DefaultClient, server.URL)).To(MatchError(ContainSubstring("certificate")))
	})

	It("should wait for old core manager replicas before probing endpoints", func(ctx context.Context) {
		manager := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: coreManager, Namespace: controllers.DefaultCAPINamespace, Generation: 2},
			Status:     appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 1, AvailableReplicas: 2},
		}
		c := fake.NewClientBuilder().WithScheme(cl.Scheme()).WithObjects(manager).Build()
		Expect(probeCoreConversion(ctx, c)).To(MatchError(ContainSubstring("waiting for the core Cluster API manager rollout")))
	})

	It("should wait for a ready, non-terminating Service endpoint", func(ctx context.Context) {
		endpoints := &discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Name: coreService, Namespace: controllers.DefaultCAPINamespace,
				Labels: map[string]string{discoveryv1.LabelServiceName: coreService},
			},
			AddressType: discoveryv1.AddressTypeIPv4,
			Endpoints: []discoveryv1.Endpoint{{
				Addresses: []string{"192.0.2.1"},
				Conditions: discoveryv1.EndpointConditions{
					Ready: ptr.To(true), Terminating: ptr.To(true),
				},
			}},
		}

		c := fake.NewClientBuilder().WithScheme(cl.Scheme()).WithObjects(endpoints).Build()
		Expect(checkCoreEndpointReady(ctx, c)).To(MatchError(ContainSubstring("non-terminating")))

		endpoints.Endpoints[0].Conditions.Terminating = ptr.To(false)
		Expect(c.Update(ctx, endpoints)).To(Succeed())
		Expect(checkCoreEndpointReady(ctx, c)).To(Succeed())
	})

	It("should accept round trips through the core webhook", func(ctx context.Context) {
		server := httptest.NewTLSServer(conversionHandler(""))
		DeferCleanup(server.Close)
		Expect(checkConversions(ctx, server.Client(), server.URL)).To(Succeed())
	})

	It("should verify both switched CRDs through dry-run creates", func(ctx context.Context) {
		fail := true

		var (
			calls     []string
			claimRefs []string
		)

		c := fake.NewClientBuilder().WithScheme(cl.Scheme()).WithObjects(address, claim).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(_ context.Context, _ client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				Expect((&client.CreateOptions{}).ApplyOptions(opts).DryRun).To(ConsistOf(metav1.DryRunAll))

				gvk := obj.GetObjectKind().GroupVersionKind()

				calls = append(calls, gvk.Kind+" "+gvk.Version)
				if gvk.Kind == "IPAddress" {
					name, _, err := unstructured.NestedString(obj.(*unstructured.Unstructured).Object, "spec", "claimRef", "name")
					Expect(err).NotTo(HaveOccurred())
					Expect(name).To(HavePrefix("conversion-probe-"))
					Expect(claimRefs).NotTo(ContainElement(name))
					claimRefs = append(claimRefs, name)
				}

				if fail && gvk.Kind == "IPAddressClaim" && gvk.Version == "v1beta1" {
					return errors.New("conversion failed")
				}

				return nil
			},
		}).Build()
		Expect(verifyIPAMConversion(ctx, c, c, nil)).To(MatchError(ContainSubstring(claimCRD)))
		Expect(calls).To(Equal([]string{"IPAddress v1alpha1", "IPAddress v1beta1", "IPAddressClaim v1alpha1", "IPAddressClaim v1beta1"}))

		fail = false
		calls = nil

		Expect(verifyIPAMConversion(ctx, c, c, nil)).To(Succeed(), "retrying after claim conversion recovers")
		Expect(calls).To(ConsistOf("IPAddress v1alpha1", "IPAddress v1beta1", "IPAddressClaim v1alpha1", "IPAddressClaim v1beta1"))
	})

	It("should wait for CA injection after adoption", func(ctx context.Context) {
		conversionConfig(address).CABundle = nil
		c := fake.NewClientBuilder().WithScheme(cl.Scheme()).WithObjects(address).Build()
		Expect(verifyIPAM(ctx, c, c, addressCRD, true)).To(MatchError(ContainSubstring("CA bundle")))
	})

	It("should verify an unmanaged CRD using a same-named Service in another namespace", func(ctx context.Context) {
		conversionConfig(address).Service.Name = standaloneService
		conversionConfig(address).Service.Namespace = "external-ipam"
		address.Spec.Versions = []apiextensionsv1.CustomResourceDefinitionVersion{
			{Name: "v1alpha1", Served: false},
			{Name: "v1beta2", Served: true, Storage: true},
			{Name: "v1", Served: true},
		}

		var versions []string

		c := fake.NewClientBuilder().WithScheme(cl.Scheme()).WithObjects(address, claim).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(_ context.Context, _ client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				Expect((&client.CreateOptions{}).ApplyOptions(opts).DryRun).To(ConsistOf(metav1.DryRunAll))

				versions = append(versions, obj.GetObjectKind().GroupVersionKind().Version)

				return nil
			},
		}).Build()
		standalone, err := standaloneIPAMCRDs(ctx, c)
		Expect(err).NotTo(HaveOccurred())
		Expect(standalone).To(BeEmpty(), "a Service in another namespace is not the standalone webhook")
		Expect(verifyIPAM(ctx, c, c, addressCRD, false)).To(Succeed(), "the external owner chooses the served versions")
		Expect(versions).To(ConsistOf("v1"), "only served non-storage versions should be probed")
	})

	It("should require managed CRDs to serve all supported versions", func(ctx context.Context) {
		address.Spec.Versions[0].Served = false
		c := fake.NewClientBuilder().WithScheme(cl.Scheme()).WithObjects(address).Build()
		Expect(verifyIPAM(ctx, c, c, addressCRD, true)).To(MatchError(ContainSubstring("does not serve v1alpha1")))
	})

	It("should wait for the owner of an unmanaged standalone CRD", func(ctx context.Context) {
		probe := ipamAdoptionProbe(ctx, nil, []string{addressCRD}, []string{addressCRD})
		result := probe.Probe(manager)
		Expect(result.Status).To(Equal(probing.StatusFalse))
		Expect(result.Messages).To(ContainElement(ContainSubstring("unmanaged " + addressCRD)))
	})
})

// conversionHandler simulates a webhook that changes the requested object's
// API version and reports conversion failure for failKind.
func conversionHandler(failKind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		defer GinkgoRecover()

		var review apiextensionsv1.ConversionReview
		Expect(json.NewDecoder(r.Body).Decode(&review)).To(Succeed())
		req := review.Request
		obj := &unstructured.Unstructured{}
		Expect(obj.UnmarshalJSON(req.Objects[0].Raw)).To(Succeed())
		obj.SetAPIVersion(req.DesiredAPIVersion)

		status := metav1.StatusSuccess
		if obj.GetKind() == failKind {
			status = metav1.StatusFailure
		}

		review.Request = nil
		review.Response = &apiextensionsv1.ConversionResponse{UID: req.UID, Result: metav1.Status{Status: status}, ConvertedObjects: []runtime.RawExtension{{Object: obj}}}

		w.Header().Set("Content-Type", "application/json")
		Expect(json.NewEncoder(w).Encode(review)).To(Succeed())
	}
}
