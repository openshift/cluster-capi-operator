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
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	mapiv1beta1 "github.com/openshift/api/machine/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	vspherev1 "sigs.k8s.io/cluster-api-provider-vsphere/api/govmomi/v1beta1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func TestVSphereRoundTripCleanup(t *testing.T) {
	for _, scenario := range []struct {
		name             string
		childFinishes    bool
		failOwnerRelease bool
	}{
		{name: "child cleanup completes", childFinishes: true},
		{name: "child cleanup times out"},
		{name: "owner release fails after child deletion", childFinishes: true, failOwnerRelease: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			g := NewWithT(t)
			childFinishes := scenario.childFinishes
			failOwnerRelease := scenario.failOwnerRelease
			scheme := runtime.NewScheme()
			g.Expect(mapiv1beta1.AddToScheme(scheme)).To(Succeed(), "mapiv1beta1.AddToScheme(scheme) must succeed")
			g.Expect(clusterv1.AddToScheme(scheme)).To(Succeed(), "clusterv1.AddToScheme(scheme) must succeed")
			g.Expect(vspherev1.AddToScheme(scheme)).To(Succeed(), "vspherev1.AddToScheme(scheme) must succeed")

			machine := &mapiv1beta1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "mapi", UID: "mapi"}}
			mirror := &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "capi", UID: "capi", Finalizers: []string{clusterv1.MachineFinalizer}}}
			infra := &vspherev1.VSphereMachine{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "capi", UID: "infra", Finalizers: []string{vspherev1.MachineFinalizer}}}
			vm := &vspherev1.VSphereVM{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "capi", UID: "vm", Finalizers: []string{vspherev1.VMFinalizer}}}
			owners := []client.Object{mirror, infra}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(machine, mirror, infra, vm).
				WithInterceptorFuncs(interceptor.Funcs{
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						switch obj.(type) {
						case *mapiv1beta1.Machine:
							// Model operator cleanup removing provider finalizers before child cleanup.
							for _, owner := range owners {
								if err := c.Get(ctx, client.ObjectKeyFromObject(owner), owner); err != nil {
									return err
								}
								if err := c.Delete(ctx, owner); err != nil {
									return err
								}
								if err := c.Get(ctx, client.ObjectKeyFromObject(owner), owner); err != nil {
									return err
								}
								controllerutil.RemoveFinalizer(owner, clusterv1.MachineFinalizer)
								controllerutil.RemoveFinalizer(owner, vspherev1.MachineFinalizer)
								if err := c.Update(ctx, owner); err != nil {
									return err
								}
							}
						case *vspherev1.VSphereVM:
							for _, owner := range owners {
								if err := c.Get(ctx, client.ObjectKeyFromObject(owner), owner); err != nil {
									return fmt.Errorf("CAPV cannot clean child without owner: %w", err)
								}
							}
							if childFinishes {
								// Only the simulated CAPV controller completes child finalization.
								if err := c.Get(ctx, client.ObjectKeyFromObject(vm), vm); err != nil {
									return err
								}
								vm.Finalizers = nil
								if err := c.Update(ctx, vm); err != nil {
									return err
								}
							}
						}
						return c.Delete(ctx, obj, opts...)
					},
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						if _, ok := obj.(*vspherev1.VSphereMachine); ok && failOwnerRelease && !slices.Contains(obj.GetFinalizers(), vsphereCleanupOwnerFinalizer) {
							failOwnerRelease = false
							return errors.New("temporary owner update failure")
						}

						if _, ok := obj.(*vspherev1.VSphereVM); ok {
							return errors.New("test cleanup must not modify CAPV child finalizers")
						}
						return c.Update(ctx, obj, opts...)
					},
				}).Build()

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := cleanupVSphereRoundTrip(ctx, c, machine, mirror, infra, vm)
			if scenario.failOwnerRelease {
				g.Expect(err).To(MatchError("release cleanup owner worker: temporary owner update failure"), "unexpected err")
				g.Expect(apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(vm), vm))).To(BeTrue(), "child must be deleted before any owner finalizer is released")
			} else if childFinishes {
				g.Expect(err).NotTo(HaveOccurred(), "the call must succeed")
				for _, obj := range []client.Object{machine, mirror, infra, vm} {
					g.Expect(apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj))).To(BeTrue(), "the deleted Machine API Machine must be gone")
				}
			} else {
				g.Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue(), "errors.Is(err, context.DeadlineExceeded) must be true")
				for _, owner := range owners {
					g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(owner), owner)).To(Succeed(), "the owner must be readable")
					g.Expect(owner.GetFinalizers()).To(ContainElement(vsphereCleanupOwnerFinalizer), "owner.GetFinalizers() must contain vsphereCleanupOwnerFinalizer")
				}
				g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(vm), vm)).To(Succeed(), "the provider VM must be readable")
				g.Expect(vm.Finalizers).To(ContainElement(vspherev1.VMFinalizer), "vm.Finalizers must contain vspherev1.VMFinalizer")

				childFinishes = true
			}

			recoveryCtx, recoveryCancel := context.WithTimeout(context.Background(), time.Second)
			defer recoveryCancel()
			g.Expect(cleanupVSphereRoundTrip(recoveryCtx, c, machine, mirror, infra, vm)).To(Succeed(), "cleanup must recover with a fresh context and tolerate already deleted resources")
			for _, obj := range []client.Object{machine, mirror, infra, vm} {
				g.Expect(apierrors.IsNotFound(c.Get(recoveryCtx, client.ObjectKeyFromObject(obj), obj))).To(BeTrue(), "recovery must remove %T", obj)
			}
		})
	}
}
