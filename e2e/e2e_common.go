// Copyright 2026 Red Hat, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// 	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package e2e

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/yaml"

	bmov1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	metal3v1 "github.com/metal3-io/cluster-api-provider-metal3/api/v1beta1"

	awsv1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	azurev1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	gcpv1 "sigs.k8s.io/cluster-api-provider-gcp/api/v1beta1"
	ibmpowervsv1 "sigs.k8s.io/cluster-api-provider-ibmcloud/api/v1beta2"
	openstackv1 "sigs.k8s.io/cluster-api-provider-openstack/api/v1beta1"
	vspherev1 "sigs.k8s.io/cluster-api-provider-vsphere/api/govmomi/v1beta1"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	openshiftapiextensionsv1 "github.com/openshift/api/apiextensions/v1"
	configv1 "github.com/openshift/api/config/v1"
	mapiv1beta1 "github.com/openshift/api/machine/v1beta1"
	operatorv1 "github.com/openshift/api/operator/v1"
	capiframework "github.com/openshift/cluster-capi-operator/e2e/framework"
	"sigs.k8s.io/controller-runtime/pkg/envtest/komega"
)

const (
	infrastructureName = "cluster"
	infraAPIGroup      = "infrastructure.cluster.x-k8s.io"
)

// otePlatform* are the --platform flag values origin's openshift-tests
// derives from Infrastructure.Status.PlatformStatus and passes to the
// extension's `list` command, where they are matched against the
// platform:<name> labels by case-sensitive CEL string equality. The
// canonical source of these strings is LoadConfig in
// pkg/clioptions/clusterdiscovery/cluster.go of github.com/openshift/origin
// (all other platform types, including BareMetal and MicroShift, are
// reported as "none" there, so they cannot be expressed by an Include
// selector). Origin exports no constants for these values; if origin
// changes them, tests using platform labels silently stop matching.
const (
	otePlatformAWS      = "aws"
	otePlatformGCP      = "gce"
	otePlatformAzure    = "azure"
	otePlatformVSphere  = "vsphere"
	otePlatformIBMCloud = "ibmcloud"
)

// platformLabel returns a Ginkgo label that restricts a spec to clusters of the
// given platform via the OTE platform environment selector. It panics for
// platform types origin has no --platform value for; those cannot be expressed
// by an Include selector and need a runtime Skip instead.
func platformLabel(platformType configv1.PlatformType) Labels {
	switch platformType {
	case configv1.AWSPlatformType:
		return Label("platform:" + otePlatformAWS)
	case configv1.GCPPlatformType:
		return Label("platform:" + otePlatformGCP)
	case configv1.AzurePlatformType:
		return Label("platform:" + otePlatformAzure)
	case configv1.VSpherePlatformType:
		return Label("platform:" + otePlatformVSphere)
	case configv1.IBMCloudPlatformType:
		return Label("platform:" + otePlatformIBMCloud)
	default:
		panic(fmt.Sprintf("platform %q has no OTE --platform value: origin reports it as %q, so a platform Include selector cannot express it; gate with a runtime Skip instead", platformType, "none"))
	}
}

var (
	cl          client.Client
	restConfig  *rest.Config
	ctx         = context.Background()
	platform    configv1.PlatformType
	clusterName string
	infra       *configv1.Infrastructure

	// IsMicroShift is set to true by InitCommonVariables when the target
	// cluster is MicroShift. MicroShift does not serve
	// config.openshift.io/Infrastructure or install Cluster API components,
	// so the remaining initialization is skipped and individual test suites
	// must call Skip() from a Ginkgo lifecycle node (BeforeEach / BeforeAll).
	IsMicroShift bool

	// resourcesUnderTest tracks objects created by the current test for focused
	// diagnostics on failure. Helpers call trackResource after creating objects;
	// ReportAfterEach dumps detailed state for each tracked resource then clears
	// the list.
	resourcesUnderTest []client.Object
)

func init() {
	utilruntime.Must(configv1.Install(scheme.Scheme))
	utilruntime.Must(apiextensionsv1.AddToScheme(scheme.Scheme))
	utilruntime.Must(awsv1.AddToScheme(scheme.Scheme))
	utilruntime.Must(gcpv1.AddToScheme(scheme.Scheme))
	utilruntime.Must(azurev1.AddToScheme(scheme.Scheme))
	utilruntime.Must(clusterv1.AddToScheme(scheme.Scheme))
	// v1beta1 is registered alongside v1beta2 because some vendored
	// cluster-api-actuator-pkg/pkg/framework helpers (e.g. GetCAPIWorkerMachineSets) still
	// operate on CAPI v1beta1 types.
	utilruntime.Must(clusterv1beta1.AddToScheme(scheme.Scheme))
	utilruntime.Must(mapiv1beta1.AddToScheme(scheme.Scheme))
	utilruntime.Must(ibmpowervsv1.AddToScheme(scheme.Scheme))
	utilruntime.Must(openstackv1.AddToScheme(scheme.Scheme))
	utilruntime.Must(vspherev1.AddToScheme(scheme.Scheme))
	utilruntime.Must(metal3v1.AddToScheme(scheme.Scheme))
	utilruntime.Must(bmov1alpha1.AddToScheme(scheme.Scheme))
	utilruntime.Must(openshiftapiextensionsv1.AddToScheme(scheme.Scheme))
	utilruntime.Must(operatorv1.Install(scheme.Scheme))
}

// InitCommonVariables initializes global variables used across test cases.
func InitCommonVariables(ctx context.Context) {
	logf.SetLogger(GinkgoLogr)
	ctrl.SetLogger(GinkgoLogr)

	cfg, err := config.GetConfig()
	Expect(err).ToNot(HaveOccurred())

	restConfig = cfg

	cl, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).ToNot(HaveOccurred())

	// Detect MicroShift before any config.openshift.io lookups. On
	// MicroShift the Infrastructure resource does not exist and Cluster API
	// is not installed, so we record the flag and return early. The
	// top-level BeforeEach in e2e_test.go gates every spec on IsMicroShift
	// where Ginkgo Skip is safe — calling Skip here would panic in the OTE
	// AddBeforeAll path which runs outside a Ginkgo lifecycle node.
	IsMicroShift = isMicroShiftCluster(ctx, cl)
	if IsMicroShift {
		return
	}

	infra = &configv1.Infrastructure{}
	infraName := client.ObjectKey{
		Name: infrastructureName,
	}
	Expect(cl.Get(ctx, infraName, infra)).To(Succeed())
	Expect(infra.Status.PlatformStatus).ToNot(BeNil())
	clusterName = infra.Status.InfrastructureName
	platform = infra.Status.PlatformStatus.Type

	komega.SetClient(cl)
}

// Applies to every spec in the suite whether executed by OTE or not.
// InitCommonVariables (BeforeSuite, or the OTE AddBeforeAll hook which replaces
// it) has already run by the time any spec executes, so IsMicroShift is
// authoritative.
var _ = BeforeEach(func() {
	if IsMicroShift {
		Skip("Cluster API is not supported on MicroShift")
	}
})

// trackResource registers a resource for focused diagnostics on test failure.
// The object must have Name and Namespace set. The object's type is used to
// determine how to fetch and format it in the failure dump.
func trackResource(obj client.Object) {
	resourcesUnderTest = append(resourcesUnderTest, obj)
}

// collectTrackedResourceDiagnostics builds a diagnostics string for each
// tracked resource. For each resource it fetches current state, marshals it as
// YAML, and lists events specific to that object. It also dumps all
// AWSMachineTemplates (on AWS) and all events in both namespaces.
func collectTrackedResourceDiagnostics(parentCtx context.Context) (result string) {
	var buf strings.Builder

	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(&buf, "\n--- diagnostics collection panicked: %v ---\n", r)
		}

		buf.WriteString("\n=== End Test Failure Diagnostics ===\n")
		result = buf.String()
	}()

	diagCtx, cancel := context.WithTimeout(parentCtx, 5*time.Minute)
	defer cancel()

	buf.WriteString("\n=== Test Failure Diagnostics ===\n")

	for _, obj := range resourcesUnderTest {
		dumpSingleResource(diagCtx, &buf, obj)
	}

	if platform == configv1.AWSPlatformType {
		dumpAllAWSMachineTemplates(diagCtx, &buf)
	}

	dumpNamespaceEvents(diagCtx, &buf, capiframework.CAPINamespace)
	dumpNamespaceEvents(diagCtx, &buf, capiframework.MAPINamespace)

	return buf.String()
}

func dumpSingleResource(ctx context.Context, buf *strings.Builder, obj client.Object) {
	key := client.ObjectKeyFromObject(obj)
	typeName := reflect.TypeOf(obj).Elem().Name()

	// Create a fresh instance of the same type to Get into.
	fresh := reflect.New(reflect.TypeOf(obj).Elem()).Interface().(client.Object)

	if err := cl.Get(ctx, key, fresh); err != nil {
		if apierrors.IsNotFound(err) {
			fmt.Fprintf(buf, "\n--- %s %s/%s: not found (deleted) ---\n", typeName, key.Namespace, key.Name)
		} else {
			fmt.Fprintf(buf, "\n--- %s %s/%s: error fetching: %v ---\n", typeName, key.Namespace, key.Name, err)
		}

		return
	}

	fmt.Fprintf(buf, "\n--- %s %s/%s ---\n", typeName, key.Namespace, key.Name)
	describeObject(buf, fresh)
	describeObjectEvents(ctx, buf, key)
}

func describeObject(buf *strings.Builder, obj client.Object) {
	obj.SetManagedFields(nil)

	annotations := obj.GetAnnotations()
	if annotations != nil {
		delete(annotations, "kubectl.kubernetes.io/last-applied-configuration")
		obj.SetAnnotations(annotations)
	}

	out, err := yaml.Marshal(obj)
	if err != nil {
		fmt.Fprintf(buf, "  (failed to marshal %T: %v)\n", obj, err)
		return
	}

	buf.Write(out)
}

// describeObjectEvents lists events for the given object. Matching is by name
// only; events for different resource kinds with the same name in the same
// namespace will be included.
func describeObjectEvents(ctx context.Context, buf *strings.Builder, key client.ObjectKey) {
	list := &corev1.EventList{}
	if err := cl.List(ctx, list, client.InNamespace(key.Namespace)); err != nil {
		fmt.Fprintf(buf, "  Events: error listing: %v\n", err)
		return
	}

	var matching []corev1.Event

	for i := range list.Items {
		if list.Items[i].InvolvedObject.Name == key.Name {
			matching = append(matching, list.Items[i])
		}
	}

	if len(matching) == 0 {
		fmt.Fprintf(buf, "  Events: none\n")
		return
	}

	fmt.Fprintf(buf, "  Events:\n")

	for i := range matching {
		e := &matching[i]

		ts := e.LastTimestamp.Time
		if ts.IsZero() {
			ts = e.EventTime.Time
		}

		fmt.Fprintf(buf, "    %s %-8s %-25s %s\n",
			ts.Format(time.RFC3339), e.Type, e.Reason, e.Message)
	}
}

// dumpAllAWSMachineTemplates lists all AWSMachineTemplates in the CAPI namespace
// and describes each one. Templates use generated names so we list rather than
// trying to predict names.
func dumpAllAWSMachineTemplates(ctx context.Context, buf *strings.Builder) {
	list := &awsv1.AWSMachineTemplateList{}
	if err := cl.List(ctx, list, client.InNamespace(capiframework.CAPINamespace)); err != nil {
		fmt.Fprintf(buf, "\n--- AWSMachineTemplates: error listing: %v ---\n", err)
		return
	}

	if len(list.Items) == 0 {
		return
	}

	fmt.Fprintf(buf, "\n--- AWSMachineTemplates in %s (%d) ---\n", capiframework.CAPINamespace, len(list.Items))

	for i := range list.Items {
		t := &list.Items[i]
		key := client.ObjectKeyFromObject(t)
		fmt.Fprintf(buf, "\n  %s:\n", t.Name)
		describeObject(buf, t)
		describeObjectEvents(ctx, buf, key)
	}
}

// dumpNamespaceEvents lists all events in a namespace. This catches events not
// associated with tracked resources (e.g. from controllers acting on other objects).
func dumpNamespaceEvents(ctx context.Context, buf *strings.Builder, namespace string) {
	list := &corev1.EventList{}
	if err := cl.List(ctx, list, client.InNamespace(namespace)); err != nil {
		fmt.Fprintf(buf, "\n--- Events in %s: error listing: %v ---\n", namespace, err)
		return
	}

	if len(list.Items) == 0 {
		return
	}

	fmt.Fprintf(buf, "\n--- Events in %s (%d) ---\n", namespace, len(list.Items))

	for i := range list.Items {
		e := &list.Items[i]

		ts := e.LastTimestamp.Time
		if ts.IsZero() {
			ts = e.EventTime.Time
		}

		fmt.Fprintf(buf, "  %s %-8s %s/%-30s %-25s %s\n",
			ts.Format(time.RFC3339), e.Type,
			e.InvolvedObject.Kind, e.InvolvedObject.Name,
			e.Reason, e.Message)
	}
}

// isMicroShiftCluster reports whether the target cluster is MicroShift by
// checking for the "microshift-version" ConfigMap in the "kube-public"
// namespace.
//
// This detection logic is copied from Origin's IsMicroShiftCluster
// (test/extended/util/framework.go) and is kept local to avoid importing
// Origin and its transitive dependencies.
//
// The function must not call Ginkgo Skip/Fail/Expect because it is invoked
// from InitCommonVariables which runs via the OTE AddBeforeAll hook — a
// plain Go callback with no Ginkgo lifecycle node context.
func isMicroShiftCluster(ctx context.Context, cl client.Client) bool {
	cm := &corev1.ConfigMap{}

	err := cl.Get(ctx, client.ObjectKey{
		Namespace: "kube-public",
		Name:      "microshift-version",
	}, cm)
	if err == nil {
		return true
	}

	if apierrors.IsNotFound(err) {
		return false
	}

	// Unexpected error (e.g. RBAC, network). Log a fixed message to stderr
	// without the raw error which may contain internal hostnames or request
	// URLs. Assume not MicroShift — the subsequent Infrastructure lookup
	// will surface the real connectivity problem with a clear error.
	_, _ = fmt.Fprintln(os.Stderr, "isMicroShiftCluster: unexpected API error while checking for microshift-version ConfigMap")

	return false
}
