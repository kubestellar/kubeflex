/*
Copyright 2026 The KubeStellar Authors.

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

package controller

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	tenancyv1alpha1 "github.com/kubestellar/kubeflex/api/v1alpha1"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, apiextensionsv1.AddToScheme, tenancyv1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatalf("Failed to build scheme: %v", err)
		}
	}
	return scheme
}

func TestFinalizerRemoval_FakeClient(t *testing.T) {
	scheme := newTestScheme(t)
	testFinalizerRemoval(t, fake.NewClientBuilder().WithScheme(scheme).Build())
}

// TestFinalizerRemoval_APIServer covers what the fake client does not reproduce:
// the error that a real apiserver returns for a write to a deleted object.
func TestFinalizerRemoval_APIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set; use `make test` to run this test")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	config, err := env.Start()
	if err != nil {
		t.Fatalf("Failed to start test environment: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("Failed to stop test environment: %v", err)
		}
	})
	c, err := client.NewWithWatch(config, client.Options{Scheme: newTestScheme(t)})
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}
	testFinalizerRemoval(t, c)
}

func testFinalizerRemoval(t *testing.T, c client.WithWatch) {
	t.Run("already deleted", func(t *testing.T) {
		stale := createDeletingControlPlane(t, c, "already-deleted")
		if err := reconcileControlPlane(t, c, stale.Name); err != nil {
			t.Fatalf("Failed to reconcile deletion: %v", err)
		}
		expectGone(t, c, stale.Name)

		if err := reconcileControlPlane(t, withStaleRead(c, stale), stale.Name); err != nil {
			t.Errorf("Expected no error when the ControlPlane is already gone, got: %v", err)
		}
	})

	t.Run("concurrently modified", func(t *testing.T) {
		stale := createDeletingControlPlane(t, c, "concurrently-modified")
		current := stale.DeepCopy()
		current.Annotations = map[string]string{"example.com/changed": "true"}
		if err := c.Update(t.Context(), current); err != nil {
			t.Fatalf("Failed to modify ControlPlane: %v", err)
		}

		if err := reconcileControlPlane(t, withStaleRead(c, stale), stale.Name); !apierrors.IsConflict(err) {
			t.Errorf("Expected a conflict so that the request is retried, got: %v", err)
		}
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(stale), current); err != nil {
			t.Fatalf("Expected ControlPlane to survive the conflict, got: %v", err)
		}

		if err := reconcileControlPlane(t, c, stale.Name); err != nil {
			t.Fatalf("Failed to reconcile deletion: %v", err)
		}
		expectGone(t, c, stale.Name)
	})
}

// createDeletingControlPlane returns a ControlPlane that is only waiting for its finalizer to be removed.
func createDeletingControlPlane(t *testing.T, c client.Client, name string) *tenancyv1alpha1.ControlPlane {
	t.Helper()
	cp := &tenancyv1alpha1.ControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{kfFinalizer}},
		Spec:       tenancyv1alpha1.ControlPlaneSpec{Type: tenancyv1alpha1.ControlPlaneTypeHost},
	}
	if err := c.Create(t.Context(), cp); err != nil {
		t.Fatalf("Failed to create ControlPlane: %v", err)
	}
	if err := c.Delete(t.Context(), cp); err != nil {
		t.Fatalf("Failed to delete ControlPlane: %v", err)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(cp), cp); err != nil {
		t.Fatalf("Failed to get ControlPlane: %v", err)
	}
	return cp
}

// withStaleRead returns a client that reads the given ControlPlane the way a lagging informer cache would.
func withStaleRead(c client.WithWatch, stale *tenancyv1alpha1.ControlPlane) client.Client {
	return interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if cp, ok := obj.(*tenancyv1alpha1.ControlPlane); ok && key.Name == stale.Name {
				stale.DeepCopyInto(cp)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
}

func reconcileControlPlane(t *testing.T, c client.Client, name string) error {
	t.Helper()
	r := &ControlPlaneReconciler{Client: c, Scheme: c.Scheme()}
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
	return err
}

func expectGone(t *testing.T, c client.Client, name string) {
	t.Helper()
	if err := c.Get(t.Context(), client.ObjectKey{Name: name}, &tenancyv1alpha1.ControlPlane{}); !apierrors.IsNotFound(err) {
		t.Fatalf("Expected ControlPlane %s to be gone, got: %v", name, err)
	}
}
