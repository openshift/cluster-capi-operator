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
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/util/cert"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/cluster-capi-operator/pkg/controllers"
)

// probeCoreConversion verifies conversion through the core webhook Service.
func probeCoreConversion(ctx context.Context, reader client.Reader) error {
	namespace := controllers.DefaultCAPINamespace

	manager := &appsv1.Deployment{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: coreManager}, manager); err != nil {
		return fmt.Errorf("reading core manager rollout: %w", err)
	}

	replicas := ptr.Deref(manager.Spec.Replicas, 1)
	status := manager.Status

	if status.ObservedGeneration < manager.Generation || status.UpdatedReplicas != replicas ||
		status.Replicas != replicas || status.AvailableReplicas != replicas {
		return fmt.Errorf("%w: waiting for the core Cluster API manager rollout", errIPAMHandoff)
	}

	if err := checkCoreEndpointReady(ctx, reader); err != nil {
		return err
	}

	roots, err := cert.NewPool("/var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt")
	if err != nil {
		return fmt.Errorf("loading service CA for IPAM conversion: %w", err)
	}

	c := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs: roots, MinVersion: tls.VersionTLS12,
		}},
		Timeout: 5 * time.Second,
	}
	defer c.CloseIdleConnections()

	return checkConversions(ctx, c, "https://"+coreService+"."+namespace+".svc/convert")
}

// checkCoreEndpointReady requires at least one ready, non-terminating endpoint
// for the core webhook Service.
func checkCoreEndpointReady(ctx context.Context, reader client.Reader) error {
	slices := &discoveryv1.EndpointSliceList{}
	if err := reader.List(ctx, slices, client.InNamespace(controllers.DefaultCAPINamespace),
		client.MatchingLabels{discoveryv1.LabelServiceName: coreService}); err != nil {
		return fmt.Errorf("listing core conversion endpoints: %w", err)
	}

	for _, slice := range slices.Items {
		for _, endpoint := range slice.Endpoints {
			if ptr.Deref(endpoint.Conditions.Ready, true) && !ptr.Deref(endpoint.Conditions.Terminating, false) {
				return nil
			}
		}
	}

	return fmt.Errorf("%w: waiting for a ready, non-terminating core conversion endpoint", errIPAMHandoff)
}

// checkConversions verifies that both IPAM kinds can convert from v1alpha1 and
// v1beta1 to v1beta2 and back.
func checkConversions(ctx context.Context, c *http.Client, url string) error {
	for _, kind := range []string{"IPAddress", "IPAddressClaim"} {
		for _, version := range []string{"v1alpha1", "v1beta1"} {
			original := ipamProbeObject(kind, version)

			hub, err := convertIPAM(ctx, c, url, original, "v1beta2")
			if err != nil {
				return fmt.Errorf("converting %s from %s to v1beta2: %w", kind, version, err)
			}

			if _, err := convertIPAM(ctx, c, url, hub, version); err != nil {
				return fmt.Errorf("converting %s from v1beta2 to %s: %w", kind, version, err)
			}
		}
	}

	return nil
}

// convertIPAM sends a ConversionReview for one object and checks that the
// response matches the request and preserves the object's kind and spec.
func convertIPAM(ctx context.Context, c *http.Client, url string, obj *unstructured.Unstructured, version string) (*unstructured.Unstructured, error) {
	request := &apiextensionsv1.ConversionRequest{
		UID:               uuid.NewUUID(),
		DesiredAPIVersion: ipamGroup + "/" + version,
		Objects:           []runtime.RawExtension{{Object: obj}},
	}

	body, err := json.Marshal(apiextensionsv1.ConversionReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "apiextensions.k8s.io/v1", Kind: "ConversionReview"},
		Request:  request,
	})
	if err != nil {
		return nil, fmt.Errorf("encoding conversion review: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("building conversion request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("calling core webhook: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: core webhook returned %s", errIPAMHandoff, resp.Status)
	}

	var review apiextensionsv1.ConversionReview
	if err := json.NewDecoder(resp.Body).Decode(&review); err != nil {
		return nil, fmt.Errorf("decoding conversion review: %w", err)
	}

	r := review.Response
	if r == nil || r.UID != request.UID || r.Result.Status != metav1.StatusSuccess || len(r.ConvertedObjects) != 1 {
		return nil, fmt.Errorf("%w: invalid or unsuccessful conversion response", errIPAMHandoff)
	}

	converted := &unstructured.Unstructured{}
	if err := converted.UnmarshalJSON(r.ConvertedObjects[0].Raw); err != nil {
		return nil, fmt.Errorf("decoding converted object: %w", err)
	}

	if converted.GetKind() != obj.GetKind() || converted.GetAPIVersion() != request.DesiredAPIVersion || !apiequality.Semantic.DeepEqual(converted.Object["spec"], obj.Object["spec"]) {
		return nil, fmt.Errorf("%w: unexpected converted kind, version or spec", errIPAMHandoff)
	}

	return converted, nil
}
