/*
Copyright 2025.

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
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	oadpv1alpha1 "github.com/migtools/oadp-vm-file-restore/api/v1alpha1"
)

const (
	scopeOADPNamespace   = "openshift-adp"
	scopeTenantNamespace = "tenant-a"
)

func TestIsOADPNamespace(t *testing.T) {
	tests := []struct {
		name          string
		namespace     string
		oadpNamespace string
		want          bool
	}{
		{"OADP namespace", scopeOADPNamespace, scopeOADPNamespace, true},
		{"tenant namespace", scopeTenantNamespace, scopeOADPNamespace, false},
		{"empty namespace", "", scopeOADPNamespace, false},
		{"OADP namespace not configured", scopeOADPNamespace, "", false},
		{"both empty", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isOADPNamespace(tt.namespace, tt.oadpNamespace); got != tt.want {
				t.Errorf("isOADPNamespace(%q, %q) = %v, want %v", tt.namespace, tt.oadpNamespace, got, tt.want)
			}
		})
	}
}

// failOnAPICalls fails the test if the reconciler touches the API server at
// all. An ignored object must not cause any reads or writes.
func failOnAPICalls(t *testing.T) interceptor.Funcs {
	t.Helper()
	return interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			t.Errorf("unexpected Get of %T %s", obj, key)
			return nil
		},
		List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
			t.Errorf("unexpected List of %T", list)
			return nil
		},
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			t.Errorf("unexpected Create of %T %s/%s", obj, obj.GetNamespace(), obj.GetName())
			return nil
		},
		Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
			t.Errorf("unexpected Update of %T %s/%s", obj, obj.GetNamespace(), obj.GetName())
			return nil
		},
		Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
			t.Errorf("unexpected Patch of %T %s/%s", obj, obj.GetNamespace(), obj.GetName())
			return nil
		},
		SubResourceUpdate: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ ...client.SubResourceUpdateOption) error {
			t.Errorf("unexpected status Update of %T %s/%s", obj, obj.GetNamespace(), obj.GetName())
			return nil
		},
		SubResourcePatch: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
			t.Errorf("unexpected status Patch of %T %s/%s", obj, obj.GetNamespace(), obj.GetName())
			return nil
		},
	}
}

// VMFRs and VMBDs outside the OADP namespace can reference Secrets, target
// namespaces and VMs anywhere in the cluster. The reconcilers must ignore them
// without any API calls, and must ignore everything when the OADP namespace
// is not configured.
func TestReconcilers_IgnoreObjectsOutsideOADPNamespace(t *testing.T) {
	cases := []struct {
		name          string
		namespace     string
		oadpNamespace string
	}{
		{"tenant namespace", scopeTenantNamespace, scopeOADPNamespace},
		{"OADP namespace not configured", scopeOADPNamespace, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := oadpv1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "obj", Namespace: tc.namespace}}
			objMeta := metav1.ObjectMeta{Name: "obj", Namespace: tc.namespace}

			t.Run("VirtualMachineFileRestore", func(t *testing.T) {
				vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
					ObjectMeta: objMeta,
					Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
						BackupsDiscoveryRef: "discovery",
						RestoreNamespace:    "victim",
					},
				}
				c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vmfr).
					WithInterceptorFuncs(failOnAPICalls(t)).Build()
				r := &VirtualMachineFileRestoreReconciler{
					Client:        c,
					Scheme:        scheme,
					OADPNamespace: tc.oadpNamespace,
				}
				result, err := r.Reconcile(context.Background(), req)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if result.RequeueAfter != 0 {
					t.Errorf("expected no requeue, got %v", result.RequeueAfter)
				}
			})

			t.Run("VirtualMachineBackupsDiscovery", func(t *testing.T) {
				vmbd := &oadpv1alpha1.VirtualMachineBackupsDiscovery{
					ObjectMeta: objMeta,
					Spec: oadpv1alpha1.VirtualMachineBackupsDiscoverySpec{
						VirtualMachineName:      "victim-vm",
						VirtualMachineNamespace: "victim",
					},
				}
				c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vmbd).
					WithInterceptorFuncs(failOnAPICalls(t)).Build()
				r := &VirtualMachineBackupsDiscoveryReconciler{
					Client:        c,
					Scheme:        scheme,
					OADPNamespace: tc.oadpNamespace,
				}
				result, err := r.Reconcile(context.Background(), req)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if result.RequeueAfter != 0 {
					t.Errorf("expected no requeue, got %v", result.RequeueAfter)
				}
			})
		})
	}
}
