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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	capiframework "github.com/openshift/cluster-capi-operator/e2e/framework"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const vsphereCleanupOwnerFinalizer = "e2e.openshift.io/retain-capv-cleanup-owner"

func cleanupVSphereRoundTripWithRecovery(ctx context.Context, c client.Client, machine, mirror, infraMachine, vm client.Object) error {
	if vm == nil {
		return nil
	}

	cleanup := func(ctx context.Context) error {
		return cleanupVSphereRoundTrip(ctx, c,
			machine.DeepCopyObject().(client.Object), mirror.DeepCopyObject().(client.Object),
			infraMachine.DeepCopyObject().(client.Object), vm.DeepCopyObject().(client.Object))
	}

	if err := cleanup(ctx); err != nil {
		DeferCleanup(func(ctx SpecContext) {
			Expect(cleanup(ctx)).To(Succeed(), "vSphere cleanup recovery failed; retained owners and VSphereVM may outlive the test")
		}, NodeTimeout(capiframework.WaitLong))

		return err
	}

	return nil
}

// TODO(OCPBUGS-153275): Drop this entire temporary test-only patch once the CAPV #4356 fix ships in OpenShift.
// Retain both owners until CAPV finishes child cleanup; never strip CAPV's finalizers.
func cleanupVSphereRoundTrip(ctx context.Context, c client.Client, machine, mirror, infraMachine, vm client.Object) error {
	if vm == nil {
		return nil
	}

	GinkgoWriter.Printf("WARNING: Applying temporary vSphere cleanup workaround for %s/%s: retaining owners until VSphereVM cleanup completes (OCPBUGS-153275, CAPV #4356).\n", machine.GetNamespace(), machine.GetName())

	ctx, cancel := context.WithTimeout(ctx, capiframework.WaitLong)
	defer cancel()

	owners := []client.Object{mirror, infraMachine}
	originalVMUID := vm.GetUID()
	vmErr := c.Get(ctx, client.ObjectKeyFromObject(vm), vm)
	if vmErr != nil && !apierrors.IsNotFound(vmErr) {
		return fmt.Errorf("get VSphereVM before cleanup: %w", vmErr)
	}

	// Recovery may resume after CAPV deleted the child and only some owners were released.
	if vmErr == nil {
		if vm.GetUID() != originalVMUID {
			return fmt.Errorf("cleanup resource %s was replaced", vm.GetName())
		}

		for _, owner := range owners {
			if err := setVSphereCleanupOwnerFinalizer(ctx, c, owner, true); err != nil {
				return fmt.Errorf("retain cleanup owner %s: %w", owner.GetName(), err)
			}
		}
	}

	uid := machine.GetUID()
	if err := c.Delete(ctx, machine, client.Preconditions{UID: &uid}); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("delete Machine API machine: %w", err)
	}

	if err := waitForVSphereCleanupDeletion(ctx, c, machine); err != nil {
		return fmt.Errorf("wait for Machine API cleanup: %w", err)
	}

	// Retaining owners prevents background garbage collection from starting child deletion.
	uid = vm.GetUID()
	if err := c.Delete(ctx, vm, client.Preconditions{UID: &uid}); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("request VSphereVM cleanup: %w", err)
	}

	if err := waitForVSphereCleanupDeletion(ctx, c, vm); err != nil {
		return fmt.Errorf("wait for CAPV cleanup (owners retained): %w", err)
	}

	for _, owner := range owners {
		if err := setVSphereCleanupOwnerFinalizer(ctx, c, owner, false); err != nil {
			return fmt.Errorf("release cleanup owner %s: %w", owner.GetName(), err)
		}
	}

	return nil
}

func setVSphereCleanupOwnerFinalizer(ctx context.Context, c client.Client, owner client.Object, retain bool) error {
	uid := owner.GetUID()

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := c.Get(ctx, client.ObjectKeyFromObject(owner), owner); err != nil {
			if !retain {
				return client.IgnoreNotFound(err)
			}

			return err
		}

		if owner.GetUID() != uid {
			return fmt.Errorf("cleanup owner %s was replaced", owner.GetName())
		}

		var changed bool
		if retain {
			changed = controllerutil.AddFinalizer(owner, vsphereCleanupOwnerFinalizer)
		} else {
			changed = controllerutil.RemoveFinalizer(owner, vsphereCleanupOwnerFinalizer)
		}

		if !changed {
			return nil
		}

		return c.Update(ctx, owner)
	})
}

func waitForVSphereCleanupDeletion(ctx context.Context, c client.Client, resource client.Object) error {
	uid := resource.GetUID()

	return wait.PollUntilContextCancel(ctx, capiframework.RetryShort, true, func(ctx context.Context) (bool, error) {
		err := c.Get(ctx, client.ObjectKeyFromObject(resource), resource)
		if apierrors.IsNotFound(err) {
			return true, nil
		}

		if err != nil {
			return false, err
		}

		if resource.GetUID() != uid {
			return false, fmt.Errorf("cleanup resource %s was replaced", resource.GetName())
		}

		return false, nil
	})
}
