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

package webhookconfig

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/utils/ptr"
)

const (
	// RefreshInterval is how often registrations pick up changes to the mounted CA bundle.
	RefreshInterval = 30 * time.Second

	injectCABundleAnnotation = "service.beta.openshift.io/inject-cabundle"
)

var (
	errInvalidBaseURL = errors.New("webhook base URL must be an HTTPS origin without a path, credentials, query or fragment")
	errInvalidCA      = errors.New("webhook CA bundle does not contain a PEM certificate")
	errMissingPath    = errors.New("webhook Service reference has no handler path")
)

// Hosted converts checker-owned webhook registrations to the HCP endpoint.
type Hosted struct {
	baseURL url.URL
	caFile  string
}

// NewHosted validates the endpoint and CA file before the checker starts.
func NewHosted(baseURL, caFile string) (*Hosted, error) {
	parsedURL, err := url.Parse(baseURL)
	if err != nil || parsedURL.Scheme != "https" || parsedURL.Hostname() == "" || parsedURL.User != nil ||
		parsedURL.Path != "" || parsedURL.ForceQuery || parsedURL.RawQuery != "" || parsedURL.Fragment != "" {
		return nil, errInvalidBaseURL
	}

	hosted := &Hosted{baseURL: *parsedURL, caFile: caFile}
	if _, err := hosted.readCABundle(); err != nil {
		return nil, err
	}

	return hosted, nil
}

// Validating updates a desired validating webhook configuration before apply.
func (h *Hosted) Validating(config *admissionregistrationv1.ValidatingWebhookConfiguration) error {
	bundle, err := h.readCABundle()
	if err != nil {
		return err
	}

	for i := range config.Webhooks {
		if err := h.setClientConfig(&config.Webhooks[i].ClientConfig, bundle); err != nil {
			return err
		}
	}

	config.Annotations = withoutCAInjection(config.Annotations)

	return nil
}

// Mutating updates a desired mutating webhook configuration before apply.
func (h *Hosted) Mutating(config *admissionregistrationv1.MutatingWebhookConfiguration) error {
	bundle, err := h.readCABundle()
	if err != nil {
		return err
	}

	for i := range config.Webhooks {
		if err := h.setClientConfig(&config.Webhooks[i].ClientConfig, bundle); err != nil {
			return err
		}
	}

	config.Annotations = withoutCAInjection(config.Annotations)

	return nil
}

func (h *Hosted) setClientConfig(config *admissionregistrationv1.WebhookClientConfig, bundle []byte) error {
	if config.Service == nil || config.Service.Path == nil || *config.Service.Path == "" {
		return errMissingPath
	}

	*config = h.clientConfig(*config.Service.Path, bundle)

	return nil
}

// ClientConfig builds a hosted webhook target for a handler path.
func (h *Hosted) ClientConfig(path string) (admissionregistrationv1.WebhookClientConfig, error) {
	bundle, err := h.readCABundle()
	if err != nil {
		return admissionregistrationv1.WebhookClientConfig{}, err
	}

	return h.clientConfig(path, bundle), nil
}

func (h *Hosted) clientConfig(path string, bundle []byte) admissionregistrationv1.WebhookClientConfig {
	endpoint := h.baseURL
	endpoint.Path = path

	return admissionregistrationv1.WebhookClientConfig{URL: ptr.To(endpoint.String()), CABundle: bundle}
}

func (h *Hosted) readCABundle() ([]byte, error) {
	bundle, err := os.ReadFile(h.caFile)
	if err != nil {
		return nil, fmt.Errorf("read webhook CA bundle: %w", err)
	}

	if !x509.NewCertPool().AppendCertsFromPEM(bundle) {
		return nil, errInvalidCA
	}

	return bundle, nil
}

func withoutCAInjection(annotations map[string]string) map[string]string {
	if annotations == nil {
		annotations = make(map[string]string)
	}

	delete(annotations, injectCABundleAnnotation)
	// library-go merges annotations. The trailing minus removes the old key on update.
	annotations[injectCABundleAnnotation+"-"] = ""

	return annotations
}
