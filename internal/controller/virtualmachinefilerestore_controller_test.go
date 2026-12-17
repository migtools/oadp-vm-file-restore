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
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	routev1 "github.com/openshift/api/route/v1"
	velerov1api "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	veleroapiv2alpha1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v2alpha1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/tools/record"
	kubevirtv1 "kubevirt.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/conversion"

	oadpv1alpha1 "github.com/migtools/oadp-vm-file-restore/api/v1alpha1"
	oadptypes "github.com/migtools/oadp-vm-file-restore/api/v1alpha1/types"
	"github.com/migtools/oadp-vm-file-restore/internal/common/constant"
	"github.com/migtools/oadp-vm-file-restore/internal/velerohelpers"
)

const (
	testRestoreName              = "restore-1"
	testOADPNamespace            = "openshift-adp"
	testValidationFailureMessage = "some backups failed validation"
)

var _ = Describe("VirtualMachineFileRestore Controller", func() {
	Context("Basic Reconciliation", func() {
		const resourceName = "test-resource"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "openshift-adp",
		}

		It("should handle non-existent resource gracefully", func() {
			scheme := runtime.NewScheme()
			Expect(oadpv1alpha1.AddToScheme(scheme)).To(Succeed())
			Expect(velerov1api.AddToScheme(scheme)).To(Succeed())
			Expect(corev1.AddToScheme(scheme)).To(Succeed())

			client := fake.NewClientBuilder().
				WithScheme(scheme).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        client,
				APIReader:     client,
				Scheme:        scheme,
				OADPNamespace: "openshift-adp",
			}

			_, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
		})

		It("should add finalizers on first reconciliation", func() {
			scheme := runtime.NewScheme()
			Expect(oadpv1alpha1.AddToScheme(scheme)).To(Succeed())
			Expect(velerov1api.AddToScheme(scheme)).To(Succeed())
			Expect(corev1.AddToScheme(scheme)).To(Succeed())

			vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      resourceName,
					Namespace: "openshift-adp",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
				},
			}

			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(vmfr).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        client,
				APIReader:     client,
				Scheme:        scheme,
				OADPNamespace: "openshift-adp",
			}

			_, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			// Verify finalizers were added
			updated := &oadpv1alpha1.VirtualMachineFileRestore{}
			err = client.Get(ctx, typeNamespacedName, updated)
			Expect(err).NotTo(HaveOccurred())
			Expect(updated.Finalizers).To(ContainElement(constant.VeleroRestoreCleanupFinalizer))
			Expect(updated.Finalizers).To(ContainElement(constant.VMFileRestoreFinalizer))
		})

		It("should initialize phase to New on first reconciliation", func() {
			scheme := runtime.NewScheme()
			Expect(oadpv1alpha1.AddToScheme(scheme)).To(Succeed())
			Expect(velerov1api.AddToScheme(scheme)).To(Succeed())
			Expect(corev1.AddToScheme(scheme)).To(Succeed())

			vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:       resourceName,
					Namespace:  "openshift-adp",
					Finalizers: []string{constant.VeleroRestoreCleanupFinalizer, constant.VMFileRestoreFinalizer},
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
				},
			}

			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(vmfr).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        client,
				APIReader:     client,
				Scheme:        scheme,
				OADPNamespace: "openshift-adp",
			}

			_, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			// Verify phase was initialized
			updated := &oadpv1alpha1.VirtualMachineFileRestore{}
			err = client.Get(ctx, typeNamespacedName, updated)
			Expect(err).NotTo(HaveOccurred())
			Expect(updated.Status.Phase).To(Equal(oadpv1alpha1.VirtualMachineFileRestorePhaseNew))
		})
	})

	Context("Discovery Validation", func() {
		var (
			ctx           context.Context
			scheme        *runtime.Scheme
			namespace     = "test-namespace"
			oadpNamespace = "openshift-adp"
		)

		BeforeEach(func() {
			ctx = context.Background()
			scheme = runtime.NewScheme()
			Expect(oadpv1alpha1.AddToScheme(scheme)).To(Succeed())
			Expect(velerov1api.AddToScheme(scheme)).To(Succeed())
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			Expect(kubevirtv1.AddToScheme(scheme)).To(Succeed())
			Expect(rbacv1.AddToScheme(scheme)).To(Succeed())
		})

		It("should fail validation when discovery resource does not exist", func() {
			vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-vmfr",
					Namespace:  namespace,
					Finalizers: []string{constant.VeleroRestoreCleanupFinalizer, constant.VMFileRestoreFinalizer},
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "non-existent-discovery",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase: oadpv1alpha1.VirtualMachineFileRestorePhaseInProgress,
				},
			}

			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(vmfr).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        client,
				APIReader:     client,
				Scheme:        scheme,
				OADPNamespace: oadpNamespace,
			}

			vmbd, requeue, err := reconciler.validateReferencedDiscovery(ctx, zap.New(), vmfr)
			Expect(err).To(HaveOccurred())
			Expect(requeue).To(BeFalse())
			Expect(vmbd).To(BeNil())

			// Verify status was updated to Failed phase
			updated := &oadpv1alpha1.VirtualMachineFileRestore{}
			err = client.Get(ctx, types.NamespacedName{Name: "test-vmfr", Namespace: namespace}, updated)
			Expect(err).NotTo(HaveOccurred())
			Expect(updated.Status.Phase).To(Equal(oadpv1alpha1.VirtualMachineFileRestorePhaseFailed))
		})

		It("should wait when discovery is not ready yet", func() {
			discovery := &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-discovery",
					Namespace: namespace,
				},
				Status: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
					Phase: oadpv1alpha1.VirtualMachineBackupsDiscoveryPhaseInProgress,
				},
			}

			vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-vmfr",
					Namespace:  namespace,
					Finalizers: []string{constant.VeleroRestoreCleanupFinalizer, constant.VMFileRestoreFinalizer},
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase: oadpv1alpha1.VirtualMachineFileRestorePhaseInProgress,
				},
			}

			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(discovery, vmfr).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        client,
				APIReader:     client,
				Scheme:        scheme,
				OADPNamespace: oadpNamespace,
			}

			vmbd, requeue, err := reconciler.validateReferencedDiscovery(ctx, zap.New(), vmfr)
			Expect(err).NotTo(HaveOccurred())
			Expect(requeue).To(BeTrue())
			Expect(vmbd).To(BeNil())

			// Verify progressing condition was set with WaitingForDiscovery reason
			updated := &oadpv1alpha1.VirtualMachineFileRestore{}
			err = client.Get(ctx, types.NamespacedName{Name: "test-vmfr", Namespace: namespace}, updated)
			Expect(err).NotTo(HaveOccurred())

			progressingCond := meta.FindStatusCondition(updated.Status.Conditions, oadptypes.ConditionTypeProgressing)
			Expect(progressingCond).NotTo(BeNil())
			Expect(progressingCond.Reason).To(Equal(oadptypes.ReasonWaitingForDiscovery))
		})

		It("should succeed when discovery is completed", func() {
			discovery := &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-discovery",
					Namespace: namespace,
				},
				Spec: oadpv1alpha1.VirtualMachineBackupsDiscoverySpec{
					VirtualMachineName:      "test-vm",
					VirtualMachineNamespace: "vm-namespace",
				},
				Status: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
					Phase: oadpv1alpha1.VirtualMachineBackupsDiscoveryPhaseCompleted,
					ValidBackups: []oadptypes.VeleroBackupInfo{
						{Name: "backup-1", CreatedAt: &metav1.Time{Time: time.Now()}},
					},
				},
			}

			vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-vmfr",
					Namespace:  namespace,
					Finalizers: []string{constant.VeleroRestoreCleanupFinalizer, constant.VMFileRestoreFinalizer},
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase: oadpv1alpha1.VirtualMachineFileRestorePhaseInProgress,
				},
			}

			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(discovery, vmfr).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        client,
				APIReader:     client,
				Scheme:        scheme,
				OADPNamespace: oadpNamespace,
			}

			vmbd, requeue, err := reconciler.validateReferencedDiscovery(ctx, zap.New(), vmfr)
			Expect(err).NotTo(HaveOccurred())
			Expect(requeue).To(BeFalse())
			Expect(vmbd).NotTo(BeNil())
			Expect(vmbd.Name).To(Equal("test-discovery"))
		})
	})

	Context("Namespace Management", func() {
		var (
			ctx           context.Context
			scheme        *runtime.Scheme
			namespace     = "test-namespace"
			oadpNamespace = "openshift-adp"
		)

		BeforeEach(func() {
			ctx = context.Background()
			scheme = runtime.NewScheme()
			Expect(oadpv1alpha1.AddToScheme(scheme)).To(Succeed())
			Expect(velerov1api.AddToScheme(scheme)).To(Succeed())
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			Expect(kubevirtv1.AddToScheme(scheme)).To(Succeed())
			Expect(rbacv1.AddToScheme(scheme)).To(Succeed())
		})

		It("should use specified existing namespace", func() {
			existingNamespace := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "existing-restore-ns",
				},
			}

			discovery := &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-discovery",
					Namespace: namespace,
				},
				Spec: oadpv1alpha1.VirtualMachineBackupsDiscoverySpec{
					VirtualMachineName:      "test-vm",
					VirtualMachineNamespace: namespace,
				},
			}

			vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "oadp.openshift.io/v1alpha1",
					Kind:       "VirtualMachineFileRestore",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: namespace,
					UID:       "test-vmfr-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
					RestoreNamespace:    "existing-restore-ns",
				},
			}

			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(existingNamespace, discovery, vmfr).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        client,
				APIReader:     client,
				Scheme:        scheme,
				OADPNamespace: oadpNamespace,
			}

			restoreNamespace, err := reconciler.ensureRestoreNamespace(ctx, zap.New(), vmfr)
			Expect(err).NotTo(HaveOccurred())
			Expect(restoreNamespace).To(Equal("existing-restore-ns"))

			// Verify namespace was not modified
			ns := &corev1.Namespace{}
			err = client.Get(ctx, types.NamespacedName{Name: "existing-restore-ns"}, ns)
			Expect(err).NotTo(HaveOccurred())
			Expect(ns.Labels).NotTo(HaveKey(constant.VMFRTempNamespaceLabel))
		})

		It("should create file server access resources in a specified namespace", func() {
			existingNamespace := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "existing-restore-ns",
				},
			}

			vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "oadp.openshift.io/v1alpha1",
					Kind:       "VirtualMachineFileRestore",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: namespace,
					UID:       "test-vmfr-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					RestoreNamespace: "existing-restore-ns",
				},
			}

			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(existingNamespace, vmfr).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        client,
				APIReader:     client,
				Scheme:        scheme,
				OADPNamespace: oadpNamespace,
			}

			restoreNamespace, err := reconciler.ensureRestoreNamespace(ctx, zap.New(), vmfr)
			Expect(err).NotTo(HaveOccurred())
			Expect(restoreNamespace).To(Equal("existing-restore-ns"))

			serviceAccount := &corev1.ServiceAccount{}
			Expect(client.Get(ctx, types.NamespacedName{
				Name:      "vmfr-file-server",
				Namespace: "existing-restore-ns",
			}, serviceAccount)).To(Succeed())

			roleBinding := &rbacv1.RoleBinding{}
			Expect(client.Get(ctx, types.NamespacedName{
				Name:      "vmfr-file-server-privileged",
				Namespace: "existing-restore-ns",
			}, roleBinding)).To(Succeed())
			Expect(roleBinding.RoleRef).To(Equal(rbacv1.RoleRef{
				APIGroup: "rbac.authorization.k8s.io",
				Kind:     "ClusterRole",
				Name:     "system:openshift:scc:privileged",
			}))
			Expect(roleBinding.Subjects).To(ConsistOf(rbacv1.Subject{
				Kind:      "ServiceAccount",
				Name:      "vmfr-file-server",
				Namespace: "existing-restore-ns",
			}))
		})

		It("should fail when specified namespace does not exist", func() {
			discovery := &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-discovery",
					Namespace: namespace,
				},
				Spec: oadpv1alpha1.VirtualMachineBackupsDiscoverySpec{
					VirtualMachineName:      "test-vm",
					VirtualMachineNamespace: namespace,
				},
			}

			vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: namespace,
					UID:       "test-vmfr-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
					RestoreNamespace:    "non-existent-namespace",
				},
			}

			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(discovery, vmfr).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        client,
				APIReader:     client,
				Scheme:        scheme,
				OADPNamespace: oadpNamespace,
			}

			_, err := reconciler.ensureRestoreNamespace(ctx, zap.New(), vmfr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("specified restore namespace 'non-existent-namespace' does not exist"))
		})

		It("should create temporary namespace with proper labels and owner references", func() {
			discovery := &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-discovery",
					Namespace: namespace,
				},
				Spec: oadpv1alpha1.VirtualMachineBackupsDiscoverySpec{
					VirtualMachineName:      "test-vm",
					VirtualMachineNamespace: "vm-namespace",
				},
			}

			vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "oadp.openshift.io/v1alpha1",
					Kind:       "VirtualMachineFileRestore",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: namespace,
					UID:       "12345678-1234-5678-9012-123456789012",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
					// No RestoreNamespace specified - should create temporary
				},
			}

			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(discovery, vmfr).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        client,
				APIReader:     client,
				Scheme:        scheme,
				OADPNamespace: oadpNamespace,
			}

			restoreNamespace, err := reconciler.ensureRestoreNamespace(ctx, zap.New(), vmfr)
			Expect(err).NotTo(HaveOccurred())

			// Verify namespace was created
			ns := &corev1.Namespace{}
			err = client.Get(ctx, types.NamespacedName{Name: restoreNamespace}, ns)
			Expect(err).NotTo(HaveOccurred())

			// Verify labels
			Expect(ns.Labels).To(HaveKeyWithValue(constant.VMFROriginUUIDLabel, "12345678-1234-5678-9012-123456789012"))
			Expect(ns.Labels).To(HaveKeyWithValue(constant.VMFRTempNamespaceLabel, constant.TrueString))
			Expect(ns.Labels).To(HaveKeyWithValue(constant.ManagedByLabel, constant.ManagedByLabelValue))

			// Verify owner references
			Expect(ns.OwnerReferences).To(HaveLen(1))
			Expect(ns.OwnerReferences[0].Name).To(Equal("test-vmfr"))
			Expect(ns.OwnerReferences[0].Kind).To(Equal("VirtualMachineFileRestore"))
		})

		It("should handle namespace creation idempotently", func() {
			discovery := &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-discovery",
					Namespace: namespace,
				},
				Spec: oadpv1alpha1.VirtualMachineBackupsDiscoverySpec{
					VirtualMachineName:      "test-vm",
					VirtualMachineNamespace: "vm-namespace",
				},
			}

			vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "oadp.openshift.io/v1alpha1",
					Kind:       "VirtualMachineFileRestore",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: namespace,
					UID:       "12345678-1234-5678-9012-123456789012",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
				},
			}

			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(discovery, vmfr).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        client,
				APIReader:     client,
				Scheme:        scheme,
				OADPNamespace: oadpNamespace,
			}

			// First call
			restoreNamespace1, err := reconciler.ensureRestoreNamespace(ctx, zap.New(), vmfr)
			Expect(err).NotTo(HaveOccurred())

			// Second call (should be idempotent)
			restoreNamespace2, err := reconciler.ensureRestoreNamespace(ctx, zap.New(), vmfr)
			Expect(err).NotTo(HaveOccurred())
			Expect(restoreNamespace2).To(Equal(restoreNamespace1))
		})
	})

	Context("Cleanup on Deletion", func() {
		var (
			ctx           context.Context
			scheme        *runtime.Scheme
			namespace     = "test-namespace"
			oadpNamespace = "openshift-adp"
		)

		BeforeEach(func() {
			ctx = context.Background()
			scheme = runtime.NewScheme()
			Expect(oadpv1alpha1.AddToScheme(scheme)).To(Succeed())
			Expect(velerov1api.AddToScheme(scheme)).To(Succeed())
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			Expect(rbacv1.AddToScheme(scheme)).To(Succeed())
		})

		It("should delete temporary namespace on VMFR deletion", func() {
			tempNamespace := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "temp-restore-ns",
					Labels: map[string]string{
						constant.VMFRTempNamespaceLabel: constant.TrueString,
						constant.ManagedByLabel:         constant.ManagedByLabelValue,
					},
				},
			}

			now := metav1.Now()
			vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-vmfr",
					Namespace:         namespace,
					DeletionTimestamp: &now,
					Finalizers:        []string{constant.VMFileRestoreFinalizer},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "temp-restore-ns",
				},
			}

			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tempNamespace, vmfr).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        client,
				APIReader:     client,
				Scheme:        scheme,
				OADPNamespace: oadpNamespace,
			}

			_, err := reconciler.handleResourceCleanup(ctx, zap.New(), vmfr)
			Expect(err).NotTo(HaveOccurred())

			// Verify namespace deletion was initiated (namespace gets DeletionTimestamp, actual deletion is async)
			ns := &corev1.Namespace{}
			err = client.Get(ctx, types.NamespacedName{Name: "temp-restore-ns"}, ns)
			if err != nil {
				// Namespace already deleted (immediate deletion in fake client)
				Expect(errors.IsNotFound(err)).To(BeTrue())
			} else {
				// Namespace marked for deletion (has DeletionTimestamp)
				Expect(ns.DeletionTimestamp).NotTo(BeNil())
			}
		})

		It("should not delete user-specified namespaces", func() {
			userNamespace := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "user-ns",
					// No temp label - not managed by controller
				},
			}

			now := metav1.Now()
			vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-vmfr",
					Namespace:         namespace,
					DeletionTimestamp: &now,
					Finalizers:        []string{constant.VMFileRestoreFinalizer},
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					RestoreNamespace: "user-ns",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "user-ns",
				},
			}

			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(userNamespace, vmfr).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        client,
				APIReader:     client,
				Scheme:        scheme,
				OADPNamespace: oadpNamespace,
			}

			_, err := reconciler.handleResourceCleanup(ctx, zap.New(), vmfr)
			Expect(err).NotTo(HaveOccurred())

			// Verify namespace was NOT deleted
			ns := &corev1.Namespace{}
			err = client.Get(ctx, types.NamespacedName{Name: "user-ns"}, ns)
			Expect(err).NotTo(HaveOccurred())
		})
	})
})

// TestErrUnsupportedBackup tests the Error() method of ErrUnsupportedBackup
func TestErrUnsupportedBackup(t *testing.T) {
	tests := []struct {
		name           string
		err            ErrUnsupportedBackup
		expectedString string
	}{
		{
			name: "basic error",
			err: ErrUnsupportedBackup{
				BackupName:   "test-backup",
				PVCName:      "test-pvc",
				PVCNamespace: "default",
				PVCUID:       "uid-123",
				PVCSize:      "10Gi",
				Reason:       "unsupported plugin version",
			},
			expectedString: "backup test-backup created with unsupported kubevirt-velero-plugin",
		},
		{
			name: "empty backup name",
			err: ErrUnsupportedBackup{
				BackupName: "",
				PVCName:    "pvc-1",
			},
			expectedString: "backup  created with unsupported kubevirt-velero-plugin",
		},
		{
			name: "with all fields",
			err: ErrUnsupportedBackup{
				BackupName:   "vm-backup-20250115",
				PVCName:      "vm-disk-1",
				PVCNamespace: "vms",
				PVCUID:       "abc-123-xyz",
				PVCSize:      "100Gi",
				Reason:       "legacy plugin",
			},
			expectedString: "backup vm-backup-20250115 created with unsupported kubevirt-velero-plugin",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.err.Error()
			if result != tt.expectedString {
				t.Errorf("Error() = %q, want %q", result, tt.expectedString)
			}
		})
	}
}

func TestSortRestoresByTimestamp(t *testing.T) {
	reconciler := &VirtualMachineFileRestoreReconciler{}

	t.Run("sorts by timestamp newest first", func(t *testing.T) {
		time1 := metav1.NewTime(time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC))
		time2 := metav1.NewTime(time.Date(2025, 1, 2, 10, 0, 0, 0, time.UTC))
		time3 := metav1.NewTime(time.Date(2025, 1, 3, 10, 0, 0, 0, time.UTC))

		restores := []oadpv1alpha1.RestoreInfo{
			{VeleroRestoreName: testRestoreName, Timestamp: &time1},
			{VeleroRestoreName: "restore-3", Timestamp: &time3},
			{VeleroRestoreName: "restore-2", Timestamp: &time2},
		}

		reconciler.sortRestoresByTimestamp(restores)

		// Should be sorted newest first: time3, time2, time1
		if restores[0].VeleroRestoreName != "restore-3" {
			t.Errorf("Expected restore-3 first, got %s", restores[0].VeleroRestoreName)
		}
		if restores[1].VeleroRestoreName != "restore-2" {
			t.Errorf("Expected restore-2 second, got %s", restores[1].VeleroRestoreName)
		}
		if restores[2].VeleroRestoreName != testRestoreName {
			t.Errorf("Expected %s third, got %s", testRestoreName, restores[2].VeleroRestoreName)
		}
	})

	t.Run("handles nil timestamps", func(t *testing.T) {
		time1 := metav1.NewTime(time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC))
		time2 := metav1.NewTime(time.Date(2025, 1, 2, 10, 0, 0, 0, time.UTC))

		restores := []oadpv1alpha1.RestoreInfo{
			{VeleroRestoreName: "restore-nil", Timestamp: nil},
			{VeleroRestoreName: "restore-2", Timestamp: &time2},
			{VeleroRestoreName: "restore-1", Timestamp: &time1},
		}

		reconciler.sortRestoresByTimestamp(restores)

		// Non-nil timestamps should come before nil
		if restores[0].Timestamp == nil {
			t.Error("Expected non-nil timestamp first")
		}
		if restores[1].Timestamp == nil {
			t.Error("Expected non-nil timestamp second")
		}
		if restores[2].Timestamp != nil {
			t.Error("Expected nil timestamp last")
		}
	})

	t.Run("handles empty list", func(t *testing.T) {
		restores := []oadpv1alpha1.RestoreInfo{}
		reconciler.sortRestoresByTimestamp(restores)
		// Should not panic
		if len(restores) != 0 {
			t.Error("Expected empty list to remain empty")
		}
	})

	t.Run("handles single element", func(t *testing.T) {
		time1 := metav1.NewTime(time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC))
		restores := []oadpv1alpha1.RestoreInfo{
			{VeleroRestoreName: "restore-1", Timestamp: &time1},
		}

		reconciler.sortRestoresByTimestamp(restores)

		if len(restores) != 1 {
			t.Errorf("Expected 1 element, got %d", len(restores))
		}
		if restores[0].VeleroRestoreName != "restore-1" {
			t.Errorf("Expected restore-1, got %s", restores[0].VeleroRestoreName)
		}
	})

	t.Run("handles equal timestamps", func(t *testing.T) {
		time1 := metav1.NewTime(time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC))

		restores := []oadpv1alpha1.RestoreInfo{
			{VeleroRestoreName: "restore-1", Timestamp: &time1},
			{VeleroRestoreName: "restore-2", Timestamp: &time1},
			{VeleroRestoreName: "restore-3", Timestamp: &time1},
		}

		reconciler.sortRestoresByTimestamp(restores)

		// All timestamps equal, order may vary but should not panic
		if len(restores) != 3 {
			t.Errorf("Expected 3 elements, got %d", len(restores))
		}
	})

	t.Run("handles all nil timestamps", func(t *testing.T) {
		restores := []oadpv1alpha1.RestoreInfo{
			{VeleroRestoreName: "restore-1", Timestamp: nil},
			{VeleroRestoreName: "restore-2", Timestamp: nil},
			{VeleroRestoreName: "restore-3", Timestamp: nil},
		}

		reconciler.sortRestoresByTimestamp(restores)

		// Should not panic, all zero times are equal
		if len(restores) != 3 {
			t.Errorf("Expected 3 elements, got %d", len(restores))
		}
	})
}

func TestBuildFailedProgress(t *testing.T) {
	reconciler := &VirtualMachineFileRestoreReconciler{}

	t.Run("builds failed progress with all fields", func(t *testing.T) {
		createdAt := metav1.NewTime(time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC))
		backupInfo := oadptypes.VeleroBackupInfo{
			Name:      "test-backup",
			Namespace: testOADPNamespace,
			CreatedAt: &createdAt,
		}

		result := reconciler.buildFailedProgress(backupInfo, "DiscoveryFailed", "failed to discover PVCs")

		// Verify backup info copied correctly
		if result.VeleroBackupInfo.Name != "test-backup" {
			t.Errorf("Expected name 'test-backup', got '%s'", result.VeleroBackupInfo.Name)
		}
		if result.VeleroBackupInfo.Namespace != testOADPNamespace {
			t.Errorf("Expected namespace '%s', got '%s'", testOADPNamespace, result.VeleroBackupInfo.Namespace)
		}
		// Note: buildFailedProgress doesn't preserve CreatedAt since it's used for early failures
		// where backup metadata hasn't been retrieved yet

		// Verify PVCs is empty list
		if result.VeleroBackupInfo.PVCs == nil {
			t.Error("Expected PVCs to be non-nil empty slice")
		}
		if len(result.VeleroBackupInfo.PVCs) != 0 {
			t.Errorf("Expected empty PVCs list, got %d items", len(result.VeleroBackupInfo.PVCs))
		}

		// Verify status
		if result.Status != oadptypes.BackupDiscoveryStatusFailed {
			t.Errorf("Expected status Failed, got %s", result.Status)
		}

		// Verify message format
		expectedMessage := "DiscoveryFailed: failed to discover PVCs"
		if result.Message != expectedMessage {
			t.Errorf("Expected message '%s', got '%s'", expectedMessage, result.Message)
		}

		// Verify LastUpdated is set
		if result.LastUpdated == nil {
			t.Error("Expected LastUpdated to be set")
		}
	})

	t.Run("builds failed progress with empty reason and message", func(t *testing.T) {
		backupInfo := oadptypes.VeleroBackupInfo{
			Name:      "backup-2",
			Namespace: "velero",
		}

		result := reconciler.buildFailedProgress(backupInfo, "", "")

		if result.VeleroBackupInfo.Name != "backup-2" {
			t.Errorf("Expected name 'backup-2', got '%s'", result.VeleroBackupInfo.Name)
		}

		// Message should still be formatted, even if empty
		expectedMessage := ": "
		if result.Message != expectedMessage {
			t.Errorf("Expected message '%s', got '%s'", expectedMessage, result.Message)
		}

		if result.Status != oadptypes.BackupDiscoveryStatusFailed {
			t.Errorf("Expected status Failed, got %s", result.Status)
		}
	})

	t.Run("builds failed progress with nil CreatedAt", func(t *testing.T) {
		backupInfo := oadptypes.VeleroBackupInfo{
			Name:      "backup-3",
			Namespace: "test-ns",
			CreatedAt: nil,
		}

		result := reconciler.buildFailedProgress(backupInfo, "Timeout", "discovery timeout exceeded")

		if result.VeleroBackupInfo.CreatedAt != nil {
			t.Error("Expected CreatedAt to remain nil")
		}

		expectedMessage := "Timeout: discovery timeout exceeded"
		if result.Message != expectedMessage {
			t.Errorf("Expected message '%s', got '%s'", expectedMessage, result.Message)
		}
	})

	t.Run("sets LastUpdated to current time", func(t *testing.T) {
		backupInfo := oadptypes.VeleroBackupInfo{
			Name:      "backup-time-test",
			Namespace: "test-ns",
		}

		before := time.Now()
		result := reconciler.buildFailedProgress(backupInfo, "Error", "test error")
		after := time.Now()

		if result.LastUpdated == nil {
			t.Fatal("Expected LastUpdated to be set")
		}

		// LastUpdated should be between before and after
		if result.LastUpdated.Time.Before(before) || result.LastUpdated.Time.After(after) {
			t.Error("LastUpdated should be set to current time")
		}
	})
}

func TestFindRestoredPVCName(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	ctx := context.Background()

	tests := []struct {
		name              string
		existingPVCs      []*corev1.PersistentVolumeClaim
		restoreNamespace  string
		veleroRestoreName string
		originalPVCName   string
		expectedPVCName   string
		expectError       bool
		errorContains     string
	}{
		{
			name: "finds PVC by restore label and original name label",
			existingPVCs: []*corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restored-pvc-abc123",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "test-restore",
							constant.VMFROriginalPVCNameAnnotation: "original-pvc-name",
						},
					},
				},
			},
			restoreNamespace:  "restore-ns",
			veleroRestoreName: "test-restore",
			originalPVCName:   "original-pvc-name",
			expectedPVCName:   "restored-pvc-abc123",
			expectError:       false,
		},
		{
			name:              "returns error when no PVCs exist",
			existingPVCs:      []*corev1.PersistentVolumeClaim{},
			restoreNamespace:  "restore-ns",
			veleroRestoreName: "test-restore",
			originalPVCName:   "original-pvc-name",
			expectError:       true,
			errorContains:     "PVC not found for restore test-restore with original name original-pvc-name",
		},
		{
			name: "skips PVCs with wrong restore label",
			existingPVCs: []*corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "wrong-restore-pvc",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "different-restore",
							constant.VMFROriginalPVCNameAnnotation: "original-pvc-name",
						},
					},
				},
			},
			restoreNamespace:  "restore-ns",
			veleroRestoreName: "test-restore",
			originalPVCName:   "original-pvc-name",
			expectError:       true,
			errorContains:     "PVC not found",
		},
		{
			name: "skips PVCs with wrong original name label value",
			existingPVCs: []*corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "wrong-annotation-pvc",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "test-restore",
							constant.VMFROriginalPVCNameAnnotation: "different-pvc-name",
						},
					},
				},
			},
			restoreNamespace:  "restore-ns",
			veleroRestoreName: "test-restore",
			originalPVCName:   "original-pvc-name",
			expectError:       true,
			errorContains:     "PVC not found",
		},
		{
			name: "skips PVCs with nil labels",
			existingPVCs: []*corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "no-annotations-pvc",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name": "test-restore",
						},
						Annotations: nil,
					},
				},
			},
			restoreNamespace:  "restore-ns",
			veleroRestoreName: "test-restore",
			originalPVCName:   "original-pvc-name",
			expectError:       true,
			errorContains:     "PVC not found",
		},
		{
			name: "finds correct PVC among multiple candidates",
			existingPVCs: []*corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pvc-1",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "test-restore",
							constant.VMFROriginalPVCNameAnnotation: "other-pvc",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pvc-2",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "test-restore",
							constant.VMFROriginalPVCNameAnnotation: "target-pvc",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pvc-3",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "test-restore",
							constant.VMFROriginalPVCNameAnnotation: "another-pvc",
						},
					},
				},
			},
			restoreNamespace:  "restore-ns",
			veleroRestoreName: "test-restore",
			originalPVCName:   "target-pvc",
			expectedPVCName:   "pvc-2",
			expectError:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := make([]client.Object, len(tt.existingPVCs))
			for i, pvc := range tt.existingPVCs {
				objects[i] = pvc
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:    fakeClient,
				APIReader: fakeClient,
				Scheme:    scheme,
			}

			name, err := reconciler.findRestoredPVCName(ctx, tt.restoreNamespace, tt.veleroRestoreName, tt.originalPVCName)

			if tt.expectError {
				if err == nil {
					t.Errorf("Expected error containing '%s', got nil", tt.errorContains)
				} else if tt.errorContains != "" && !contains(err.Error(), tt.errorContains) {
					t.Errorf("Expected error containing '%s', got '%s'", tt.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error, got %v", err)
				}
				if name != tt.expectedPVCName {
					t.Errorf("Expected PVC name '%s', got '%s'", tt.expectedPVCName, name)
				}
			}
		})
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(substr) == 0 ||
		(len(s) > 0 && len(substr) > 0 && stringContains(s, substr)))
}

func stringContains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func TestGetFilteredBackupsToServe(t *testing.T) {
	reconciler := &VirtualMachineFileRestoreReconciler{}

	tests := []struct {
		name            string
		vmfrSpec        oadpv1alpha1.VirtualMachineFileRestoreSpec
		vmbdStatus      oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus
		expectedBackups []string // backup names
		expectError     bool
		errorContains   string
	}{
		{
			name: "no selection returns all valid backups",
			vmfrSpec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
				SelectedBackups: []string{}, // empty selection
			},
			vmbdStatus: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
				ValidBackups: []oadptypes.VeleroBackupInfo{
					{Name: "backup-1", Namespace: "openshift-adp"},
					{Name: "backup-2", Namespace: "openshift-adp"},
					{Name: "backup-3", Namespace: "openshift-adp"},
				},
			},
			expectedBackups: []string{"backup-1", "backup-2", "backup-3"},
			expectError:     false,
		},
		{
			name: "single valid selection",
			vmfrSpec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
				SelectedBackups: []string{"backup-2"},
			},
			vmbdStatus: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
				ValidBackups: []oadptypes.VeleroBackupInfo{
					{Name: "backup-1", Namespace: "openshift-adp"},
					{Name: "backup-2", Namespace: "openshift-adp"},
					{Name: "backup-3", Namespace: "openshift-adp"},
				},
			},
			expectedBackups: []string{"backup-2"},
			expectError:     false,
		},
		{
			name: "multiple valid selections",
			vmfrSpec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
				SelectedBackups: []string{"backup-1", "backup-3"},
			},
			vmbdStatus: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
				ValidBackups: []oadptypes.VeleroBackupInfo{
					{Name: "backup-1", Namespace: "openshift-adp"},
					{Name: "backup-2", Namespace: "openshift-adp"},
					{Name: "backup-3", Namespace: "openshift-adp"},
				},
			},
			expectedBackups: []string{"backup-1", "backup-3"},
			expectError:     false,
		},
		{
			name: "invalid selection returns error",
			vmfrSpec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
				SelectedBackups: []string{"nonexistent-backup"},
			},
			vmbdStatus: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
				ValidBackups: []oadptypes.VeleroBackupInfo{
					{Name: "backup-1", Namespace: "openshift-adp"},
					{Name: "backup-2", Namespace: "openshift-adp"},
				},
			},
			expectError:   true,
			errorContains: "selected backups not found in discovery results",
		},
		{
			name: "multiple invalid selections lists all missing",
			vmfrSpec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
				SelectedBackups: []string{"missing-1", "missing-2"},
			},
			vmbdStatus: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
				ValidBackups: []oadptypes.VeleroBackupInfo{
					{Name: "backup-1", Namespace: "openshift-adp"},
				},
			},
			expectError:   true,
			errorContains: "missing-1",
		},
		{
			name: "mixed valid and invalid selections returns error",
			vmfrSpec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
				SelectedBackups: []string{"backup-1", "nonexistent"},
			},
			vmbdStatus: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
				ValidBackups: []oadptypes.VeleroBackupInfo{
					{Name: "backup-1", Namespace: "openshift-adp"},
					{Name: "backup-2", Namespace: "openshift-adp"},
				},
			},
			expectError:   true,
			errorContains: "nonexistent",
		},
		{
			name: "empty valid backups list",
			vmfrSpec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
				SelectedBackups: []string{},
			},
			vmbdStatus: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
				ValidBackups: []oadptypes.VeleroBackupInfo{},
			},
			expectedBackups: []string{},
			expectError:     false,
		},
		{
			name: "selection from empty valid backups",
			vmfrSpec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
				SelectedBackups: []string{"backup-1"},
			},
			vmbdStatus: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
				ValidBackups: []oadptypes.VeleroBackupInfo{},
			},
			expectError:   true,
			errorContains: "backup-1",
		},
		{
			name: "preserves selection order",
			vmfrSpec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
				SelectedBackups: []string{"backup-3", "backup-1", "backup-2"},
			},
			vmbdStatus: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
				ValidBackups: []oadptypes.VeleroBackupInfo{
					{Name: "backup-1", Namespace: "openshift-adp"},
					{Name: "backup-2", Namespace: "openshift-adp"},
					{Name: "backup-3", Namespace: "openshift-adp"},
				},
			},
			expectedBackups: []string{"backup-3", "backup-1", "backup-2"},
			expectError:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
				Spec: tt.vmfrSpec,
			}
			vmbd := &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				Status: tt.vmbdStatus,
			}

			backups, err := reconciler.getFilteredBackupsToServe(vmfr, vmbd)

			if tt.expectError {
				if err == nil {
					t.Errorf("Expected error containing '%s', got nil", tt.errorContains)
				} else if tt.errorContains != "" && !contains(err.Error(), tt.errorContains) {
					t.Errorf("Expected error containing '%s', got '%s'", tt.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error, got %v", err)
				}

				if len(backups) != len(tt.expectedBackups) {
					t.Errorf("Expected %d backups, got %d", len(tt.expectedBackups), len(backups))
				}

				for i, expectedName := range tt.expectedBackups {
					if i >= len(backups) {
						break
					}
					if backups[i].Name != expectedName {
						t.Errorf("Expected backup[%d] = '%s', got '%s'", i, expectedName, backups[i].Name)
					}
				}
			}
		})
	}
}

func TestProcessDiscoveryResults(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = velerov1api.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	ctx := context.Background()

	time1 := metav1.NewTime(time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC))
	time2 := metav1.NewTime(time.Date(2025, 1, 2, 10, 0, 0, 0, time.UTC))
	time3 := metav1.NewTime(time.Date(2025, 1, 3, 10, 0, 0, 0, time.UTC))

	tests := []struct {
		name                string
		pvcDiscoveryResults []oadptypes.BackupDiscoveryProgress
		expectedPVCCount    int
		validateResults     func(t *testing.T, pvcRestores []oadpv1alpha1.PVCRestoreInfo)
	}{
		{
			name:                "empty discovery results",
			pvcDiscoveryResults: []oadptypes.BackupDiscoveryProgress{},
			expectedPVCCount:    0,
			validateResults: func(t *testing.T, pvcRestores []oadpv1alpha1.PVCRestoreInfo) {
				if len(pvcRestores) != 0 {
					t.Errorf("Expected 0 PVC restores, got %d", len(pvcRestores))
				}
			},
		},
		{
			name: "single successful backup with single PVC",
			pvcDiscoveryResults: []oadptypes.BackupDiscoveryProgress{
				{
					VeleroBackupInfo: oadptypes.VeleroBackupInfo{
						Name:      "backup-1",
						Namespace: "openshift-adp",
						CreatedAt: &time1,
						PVCs: []oadptypes.PVCInfo{
							{
								PVCName:      "pvc-1",
								PVCNamespace: "test-ns",
								PVCUID:       "uid-1",
								Size:         "10Gi",
							},
						},
					},
					Status:  oadptypes.BackupDiscoveryStatusCompleted,
					Message: "Successfully discovered 1 PVCs",
				},
			},
			expectedPVCCount: 1,
			validateResults: func(t *testing.T, pvcRestores []oadpv1alpha1.PVCRestoreInfo) {
				if len(pvcRestores) != 1 {
					t.Fatalf("Expected 1 PVC restore, got %d", len(pvcRestores))
				}
				if pvcRestores[0].PVCName != "pvc-1" {
					t.Errorf("Expected PVC name 'pvc-1', got '%s'", pvcRestores[0].PVCName)
				}
				if len(pvcRestores[0].Restores) != 1 {
					t.Fatalf("Expected 1 restore, got %d", len(pvcRestores[0].Restores))
				}
				if pvcRestores[0].Restores[0].State != string(oadptypes.BackupDiscoveryStateAvailable) {
					t.Errorf("Expected state Available, got %s", pvcRestores[0].Restores[0].State)
				}
			},
		},
		{
			name: "single successful backup with multiple PVCs",
			pvcDiscoveryResults: []oadptypes.BackupDiscoveryProgress{
				{
					VeleroBackupInfo: oadptypes.VeleroBackupInfo{
						Name:      "backup-1",
						Namespace: "openshift-adp",
						CreatedAt: &time1,
						PVCs: []oadptypes.PVCInfo{
							{PVCName: "pvc-1", PVCNamespace: "test-ns", PVCUID: "uid-1", Size: "10Gi"},
							{PVCName: "pvc-2", PVCNamespace: "test-ns", PVCUID: "uid-2", Size: "20Gi"},
							{PVCName: "pvc-3", PVCNamespace: "test-ns", PVCUID: "uid-3", Size: "30Gi"},
						},
					},
					Status: oadptypes.BackupDiscoveryStatusCompleted,
				},
			},
			expectedPVCCount: 3,
			validateResults: func(t *testing.T, pvcRestores []oadpv1alpha1.PVCRestoreInfo) {
				if len(pvcRestores) != 3 {
					t.Errorf("Expected 3 PVC restores, got %d", len(pvcRestores))
				}
			},
		},
		{
			name: "multiple backups with same PVC groups them together",
			pvcDiscoveryResults: []oadptypes.BackupDiscoveryProgress{
				{
					VeleroBackupInfo: oadptypes.VeleroBackupInfo{
						Name:      "backup-1",
						Namespace: "openshift-adp",
						CreatedAt: &time1,
						PVCs:      []oadptypes.PVCInfo{{PVCName: "pvc-1", PVCNamespace: "test-ns", PVCUID: "uid-1", Size: "10Gi"}},
					},
					Status: oadptypes.BackupDiscoveryStatusCompleted,
				},
				{
					VeleroBackupInfo: oadptypes.VeleroBackupInfo{
						Name:      "backup-2",
						Namespace: "openshift-adp",
						CreatedAt: &time2,
						PVCs:      []oadptypes.PVCInfo{{PVCName: "pvc-1", PVCNamespace: "test-ns", PVCUID: "uid-1", Size: "10Gi"}},
					},
					Status: oadptypes.BackupDiscoveryStatusCompleted,
				},
				{
					VeleroBackupInfo: oadptypes.VeleroBackupInfo{
						Name:      "backup-3",
						Namespace: "openshift-adp",
						CreatedAt: &time3,
						PVCs:      []oadptypes.PVCInfo{{PVCName: "pvc-1", PVCNamespace: "test-ns", PVCUID: "uid-1", Size: "10Gi"}},
					},
					Status: oadptypes.BackupDiscoveryStatusCompleted,
				},
			},
			expectedPVCCount: 1,
			validateResults: func(t *testing.T, pvcRestores []oadpv1alpha1.PVCRestoreInfo) {
				if len(pvcRestores) != 1 {
					t.Fatalf("Expected 1 PVC restore, got %d", len(pvcRestores))
				}
				if len(pvcRestores[0].Restores) != 3 {
					t.Fatalf("Expected 3 restores for PVC, got %d", len(pvcRestores[0].Restores))
				}
				// Verify sorted by timestamp (newest first)
				if pvcRestores[0].Restores[0].VeleroBackupName != "backup-3" {
					t.Errorf("Expected newest backup first, got %s", pvcRestores[0].Restores[0].VeleroBackupName)
				}
			},
		},
		{
			name: "failed backup BackupNotFound creates synthetic entry",
			pvcDiscoveryResults: []oadptypes.BackupDiscoveryProgress{
				{
					VeleroBackupInfo: oadptypes.VeleroBackupInfo{
						Name:      "backup-1",
						Namespace: "openshift-adp",
						CreatedAt: &time1,
						PVCs:      []oadptypes.PVCInfo{}, // No PVC data
					},
					Status:  oadptypes.BackupDiscoveryStatusFailed,
					Message: "BackupNotFound: backup CRD object deleted from cluster",
				},
			},
			expectedPVCCount: 1,
			validateResults: func(t *testing.T, pvcRestores []oadpv1alpha1.PVCRestoreInfo) {
				if len(pvcRestores) != 1 {
					t.Fatalf("Expected 1 synthetic PVC entry, got %d", len(pvcRestores))
				}
				if pvcRestores[0].PVCName != constant.BackupLevelFailurePVCName {
					t.Errorf("Expected synthetic PVC name, got %s", pvcRestores[0].PVCName)
				}
				if pvcRestores[0].Restores[0].State != string(oadptypes.BackupDiscoveryStateBackupDeleted) {
					t.Errorf("Expected BackupDeleted state, got %s", pvcRestores[0].Restores[0].State)
				}
			},
		},
		{
			name: "failed backup BackupFilesMissing creates synthetic entry",
			pvcDiscoveryResults: []oadptypes.BackupDiscoveryProgress{
				{
					VeleroBackupInfo: oadptypes.VeleroBackupInfo{
						Name:      "backup-1",
						Namespace: "openshift-adp",
						CreatedAt: &time1,
						PVCs:      []oadptypes.PVCInfo{},
					},
					Status:  oadptypes.BackupDiscoveryStatusFailed,
					Message: "BackupFilesMissing: Backup files missing from storage",
				},
			},
			expectedPVCCount: 1,
			validateResults: func(t *testing.T, pvcRestores []oadpv1alpha1.PVCRestoreInfo) {
				if len(pvcRestores) != 1 {
					t.Fatalf("Expected 1 synthetic PVC entry, got %d", len(pvcRestores))
				}
				if pvcRestores[0].Restores[0].State != string(oadptypes.BackupDiscoveryStateBackupMissing) {
					t.Errorf("Expected BackupMissing state, got %s", pvcRestores[0].Restores[0].State)
				}
			},
		},
		{
			name: "failed backup UnsupportedBackupFormat with PVC metadata",
			pvcDiscoveryResults: []oadptypes.BackupDiscoveryProgress{
				{
					VeleroBackupInfo: oadptypes.VeleroBackupInfo{
						Name:      "backup-1",
						Namespace: "openshift-adp",
						CreatedAt: &time1,
						PVCs: []oadptypes.PVCInfo{
							{PVCName: "pvc-1", PVCNamespace: "test-ns", PVCUID: "uid-1", Size: "10Gi"},
						},
					},
					Status:  oadptypes.BackupDiscoveryStatusFailed,
					Message: "UnsupportedBackupFormat: legacy plugin version",
				},
			},
			expectedPVCCount: 1,
			validateResults: func(t *testing.T, pvcRestores []oadpv1alpha1.PVCRestoreInfo) {
				if len(pvcRestores) != 1 {
					t.Fatalf("Expected 1 PVC entry, got %d", len(pvcRestores))
				}
				if pvcRestores[0].PVCName != "pvc-1" {
					t.Errorf("Expected real PVC name, got %s", pvcRestores[0].PVCName)
				}
				if pvcRestores[0].Restores[0].State != string(oadptypes.BackupDiscoveryStateUnsupportedPlugin) {
					t.Errorf("Expected UnsupportedPlugin state, got %s", pvcRestores[0].Restores[0].State)
				}
				if pvcRestores[0].Restores[0].FailureReason == "" {
					t.Error("Expected failure reason to be set")
				}
			},
		},
		{
			name: "failed backup ExtractionFailed creates synthetic entry",
			pvcDiscoveryResults: []oadptypes.BackupDiscoveryProgress{
				{
					VeleroBackupInfo: oadptypes.VeleroBackupInfo{
						Name:      "backup-1",
						Namespace: "openshift-adp",
						CreatedAt: &time1,
						PVCs:      []oadptypes.PVCInfo{},
					},
					Status:  oadptypes.BackupDiscoveryStatusFailed,
					Message: "ExtractionFailed: unknown error",
				},
			},
			expectedPVCCount: 1,
			validateResults: func(t *testing.T, pvcRestores []oadpv1alpha1.PVCRestoreInfo) {
				if len(pvcRestores) != 1 {
					t.Fatalf("Expected 1 synthetic PVC entry, got %d", len(pvcRestores))
				}
				if pvcRestores[0].Restores[0].State != string(oadptypes.BackupDiscoveryStateExtractionFailed) {
					t.Errorf("Expected ExtractionFailed state, got %s", pvcRestores[0].Restores[0].State)
				}
			},
		},
		{
			name: "skipped backup is ignored",
			pvcDiscoveryResults: []oadptypes.BackupDiscoveryProgress{
				{
					VeleroBackupInfo: oadptypes.VeleroBackupInfo{
						Name:      "backup-1",
						Namespace: "openshift-adp",
						PVCs:      []oadptypes.PVCInfo{{PVCName: "pvc-1", PVCNamespace: "test-ns", PVCUID: "uid-1", Size: "10Gi"}},
					},
					Status: oadptypes.BackupDiscoveryStatusSkipped,
				},
			},
			expectedPVCCount: 0,
			validateResults: func(t *testing.T, pvcRestores []oadpv1alpha1.PVCRestoreInfo) {
				if len(pvcRestores) != 0 {
					t.Errorf("Expected skipped backup to be ignored, got %d PVCs", len(pvcRestores))
				}
			},
		},
		{
			name: "mixed successful and failed backups",
			pvcDiscoveryResults: []oadptypes.BackupDiscoveryProgress{
				{
					VeleroBackupInfo: oadptypes.VeleroBackupInfo{
						Name:      "backup-success",
						Namespace: "openshift-adp",
						CreatedAt: &time1,
						PVCs:      []oadptypes.PVCInfo{{PVCName: "pvc-1", PVCNamespace: "test-ns", PVCUID: "uid-1", Size: "10Gi"}},
					},
					Status: oadptypes.BackupDiscoveryStatusCompleted,
				},
				{
					VeleroBackupInfo: oadptypes.VeleroBackupInfo{
						Name:      "backup-failed",
						Namespace: "openshift-adp",
						CreatedAt: &time2,
						PVCs:      []oadptypes.PVCInfo{},
					},
					Status:  oadptypes.BackupDiscoveryStatusFailed,
					Message: "BackupNotFound: deleted",
				},
			},
			expectedPVCCount: 2,
			validateResults: func(t *testing.T, pvcRestores []oadpv1alpha1.PVCRestoreInfo) {
				if len(pvcRestores) != 2 {
					t.Errorf("Expected 2 PVC entries (1 real, 1 synthetic), got %d", len(pvcRestores))
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(vmfr).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        fakeClient,
				APIReader:     fakeClient,
				Scheme:        scheme,
				OADPNamespace: "openshift-adp",
			}

			err := reconciler.processDiscoveryResults(ctx, zap.New(), vmfr, tt.pvcDiscoveryResults)
			if err != nil {
				t.Fatalf("processDiscoveryResults() error = %v", err)
			}

			// Get updated VMFR
			updated := &oadpv1alpha1.VirtualMachineFileRestore{}
			err = fakeClient.Get(ctx, types.NamespacedName{Name: "test-vmfr", Namespace: "test-ns"}, updated)
			if err != nil {
				t.Fatalf("Failed to get updated VMFR: %v", err)
			}

			if len(updated.Status.PVCRestores) != tt.expectedPVCCount {
				t.Errorf("Expected %d PVC restores in status, got %d", tt.expectedPVCCount, len(updated.Status.PVCRestores))
			}

			if tt.validateResults != nil {
				tt.validateResults(t, updated.Status.PVCRestores)
			}
		})
	}
}

func TestGetVeleroBackup(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = velerov1api.AddToScheme(scheme)
	ctx := context.Background()

	tests := []struct {
		name          string
		existingObjs  []client.Object
		backupName    string
		backupNS      string
		expectError   bool
		errorContains string
	}{
		{
			name: "finds existing backup",
			existingObjs: []client.Object{
				&velerov1api.Backup{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-backup",
						Namespace: "openshift-adp",
					},
				},
			},
			backupName:  "test-backup",
			backupNS:    "openshift-adp",
			expectError: false,
		},
		{
			name:          "returns error when backup not found",
			existingObjs:  []client.Object{},
			backupName:    "nonexistent-backup",
			backupNS:      "openshift-adp",
			expectError:   true,
			errorContains: "failed to get Velero backup",
		},
		{
			name: "finds backup with specific namespace",
			existingObjs: []client.Object{
				&velerov1api.Backup{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "backup-1",
						Namespace: "namespace-1",
					},
				},
				&velerov1api.Backup{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "backup-1",
						Namespace: "namespace-2",
					},
				},
			},
			backupName:  "backup-1",
			backupNS:    "namespace-2",
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tt.existingObjs...).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:    fakeClient,
				APIReader: fakeClient,
				Scheme:    scheme,
			}

			backup, err := reconciler.getVeleroBackup(ctx, tt.backupName, tt.backupNS)

			if tt.expectError {
				if err == nil {
					t.Errorf("Expected error containing '%s', got nil", tt.errorContains)
				} else if tt.errorContains != "" && !contains(err.Error(), tt.errorContains) {
					t.Errorf("Expected error containing '%s', got '%s'", tt.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error, got %v", err)
				}
				if backup == nil {
					t.Error("Expected backup to be returned, got nil")
				} else if backup.Name != tt.backupName {
					t.Errorf("Expected backup name '%s', got '%s'", tt.backupName, backup.Name)
				}
			}
		})
	}
}

func TestGetDiscoveryResource(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	ctx := context.Background()

	tests := []struct {
		name          string
		existingObjs  []client.Object
		vmfrSpec      oadpv1alpha1.VirtualMachineFileRestoreSpec
		vmfrNamespace string
		expectError   bool
	}{
		{
			name: "finds existing discovery resource",
			existingObjs: []client.Object{
				&oadpv1alpha1.VirtualMachineBackupsDiscovery{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-discovery",
						Namespace: "test-ns",
					},
				},
			},
			vmfrSpec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
				BackupsDiscoveryRef: "test-discovery",
			},
			vmfrNamespace: "test-ns",
			expectError:   false,
		},
		{
			name:         "returns error when discovery not found",
			existingObjs: []client.Object{},
			vmfrSpec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
				BackupsDiscoveryRef: "nonexistent-discovery",
			},
			vmfrNamespace: "test-ns",
			expectError:   true,
		},
		{
			name: "finds discovery in same namespace only",
			existingObjs: []client.Object{
				&oadpv1alpha1.VirtualMachineBackupsDiscovery{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "discovery-1",
						Namespace: "other-ns",
					},
				},
			},
			vmfrSpec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
				BackupsDiscoveryRef: "discovery-1",
			},
			vmfrNamespace: "test-ns",
			expectError:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tt.existingObjs...).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:    fakeClient,
				APIReader: fakeClient,
				Scheme:    scheme,
			}

			vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: tt.vmfrNamespace,
				},
				Spec: tt.vmfrSpec,
			}

			discovery, err := reconciler.getDiscoveryResource(ctx, vmfr)

			if tt.expectError {
				if err == nil {
					t.Error("Expected error, got nil")
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error, got %v", err)
				}
				if discovery == nil {
					t.Error("Expected discovery to be returned, got nil")
				} else if discovery.Name != tt.vmfrSpec.BackupsDiscoveryRef {
					t.Errorf("Expected discovery name '%s', got '%s'", tt.vmfrSpec.BackupsDiscoveryRef, discovery.Name)
				}
			}
		})
	}
}

func TestHandleVeleroRestoreCleanup(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = velerov1api.AddToScheme(scheme)
	ctx := context.Background()

	tests := []struct {
		name                   string
		vmfr                   *oadpv1alpha1.VirtualMachineFileRestore
		existingRestores       []*velerov1api.Restore
		expectRequeue          bool
		expectError            bool
		errorContains          string
		expectFinalizerRemoved bool
		expectDeletedCount     int
	}{
		{
			name: "finalizer not present returns false",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-vmfr",
					Namespace:  "test-ns",
					UID:        "test-uid",
					Finalizers: []string{}, // No finalizer
				},
			},
			existingRestores:       []*velerov1api.Restore{},
			expectRequeue:          false,
			expectError:            false,
			expectFinalizerRemoved: false,
		},
		{
			name: "no restores to cleanup removes finalizer",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
					Finalizers: []string{
						constant.VeleroRestoreCleanupFinalizer,
						constant.VMFileRestoreFinalizer,
					},
				},
			},
			existingRestores:       []*velerov1api.Restore{},
			expectRequeue:          true,
			expectError:            false,
			expectFinalizerRemoved: true,
			expectDeletedCount:     0,
		},
		{
			name: "deletes single velero restore",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
					Finalizers: []string{
						constant.VeleroRestoreCleanupFinalizer,
					},
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
			},
			expectRequeue:          true,
			expectError:            false,
			expectFinalizerRemoved: true,
			expectDeletedCount:     1,
		},
		{
			name: "deletes multiple velero restores",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
					Finalizers: []string{
						constant.VeleroRestoreCleanupFinalizer,
					},
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-2",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-3",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
			},
			expectRequeue:          true,
			expectError:            false,
			expectFinalizerRemoved: true,
			expectDeletedCount:     3,
		},
		{
			name: "skips restores without matching label",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
					Finalizers: []string{
						constant.VeleroRestoreCleanupFinalizer,
					},
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-other",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "other-uid",
						},
					},
				},
			},
			expectRequeue:          true,
			expectError:            false,
			expectFinalizerRemoved: true,
			expectDeletedCount:     1, // Only restore-1 should be deleted
		},
		{
			name: "skips restores in different namespace",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
					Finalizers: []string{
						constant.VeleroRestoreCleanupFinalizer,
					},
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-other-ns",
						Namespace: "other-namespace",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
			},
			expectRequeue:          true,
			expectError:            false,
			expectFinalizerRemoved: true,
			expectDeletedCount:     1, // Only OADP namespace restore should be deleted
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Build list of objects to initialize fake client
			objects := []client.Object{tt.vmfr}
			for _, restore := range tt.existingRestores {
				objects = append(objects, restore)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        fakeClient,
				APIReader:     fakeClient,
				Scheme:        scheme,
				OADPNamespace: "openshift-adp",
			}

			requeue, err := reconciler.handleVeleroRestoreCleanup(ctx, zap.New(), tt.vmfr)

			// Validate error expectations
			if tt.expectError {
				if err == nil {
					t.Errorf("Expected error containing '%s', got nil", tt.errorContains)
				} else if tt.errorContains != "" && !contains(err.Error(), tt.errorContains) {
					t.Errorf("Expected error containing '%s', got '%s'", tt.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error, got %v", err)
				}
			}

			// Validate requeue expectation
			if requeue != tt.expectRequeue {
				t.Errorf("Expected requeue=%v, got %v", tt.expectRequeue, requeue)
			}

			// Get updated VMFR to check finalizer
			updated := &oadpv1alpha1.VirtualMachineFileRestore{}
			err = fakeClient.Get(ctx, types.NamespacedName{Name: tt.vmfr.Name, Namespace: tt.vmfr.Namespace}, updated)
			if err != nil {
				t.Fatalf("Failed to get updated VMFR: %v", err)
			}

			// Validate finalizer removal
			hasFinalizer := controllerutil.ContainsFinalizer(updated, constant.VeleroRestoreCleanupFinalizer)
			if tt.expectFinalizerRemoved && hasFinalizer {
				t.Error("Expected finalizer to be removed, but it's still present")
			}
			if !tt.expectFinalizerRemoved && !hasFinalizer && len(tt.vmfr.Finalizers) > 0 {
				// Only check if original had finalizers
				for _, f := range tt.vmfr.Finalizers {
					if f == constant.VeleroRestoreCleanupFinalizer {
						t.Error("Expected finalizer to remain, but it was removed")
						break
					}
				}
			}

			// Validate deletion count by checking remaining restores
			remainingRestores := &velerov1api.RestoreList{}
			listOpts := []client.ListOption{
				client.InNamespace("openshift-adp"),
				client.MatchingLabels{
					constant.VMFROriginUUIDLabel: string(tt.vmfr.UID),
				},
			}
			err = fakeClient.List(ctx, remainingRestores, listOpts...)
			if err != nil {
				t.Fatalf("Failed to list remaining restores: %v", err)
			}

			// Count how many restores should have been deleted (in OADP namespace with matching label)
			expectedToDelete := 0
			for _, r := range tt.existingRestores {
				if r.Namespace == testOADPNamespace && r.Labels[constant.VMFROriginUUIDLabel] == string(tt.vmfr.UID) {
					expectedToDelete++
				}
			}

			// After deletion, there should be 0 matching restores left
			if len(remainingRestores.Items) != 0 {
				t.Errorf("Expected 0 remaining restores, found %d", len(remainingRestores.Items))
			}

			// Verify expected deletion count matches what we calculated
			if tt.expectDeletedCount != expectedToDelete {
				t.Errorf("Test setup error: expectDeletedCount=%d but calculated %d restores should be deleted",
					tt.expectDeletedCount, expectedToDelete)
			}
		})
	}
}

func TestHandleResourceCleanup(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = routev1.AddToScheme(scheme)
	ctx := context.Background()

	tests := []struct {
		name                   string
		vmfr                   *oadpv1alpha1.VirtualMachineFileRestore
		existingNamespace      *corev1.Namespace
		existingPods           []*corev1.Pod
		existingServices       []*corev1.Service
		existingRoutes         []*routev1.Route
		expectRequeue          bool
		expectError            bool
		expectFinalizerRemoved bool
		expectNamespaceDeleted bool
		expectPodsDeleted      int
		expectServicesDeleted  int
		expectRoutesDeleted    int
	}{
		{
			name: "finalizer not present returns false",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-vmfr",
					Namespace:  "openshift-adp",
					UID:        "test-uid",
					Finalizers: []string{}, // No finalizer
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "test-ns",
				},
			},
			existingNamespace: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-ns",
				},
			},
			expectRequeue:          false,
			expectError:            false,
			expectFinalizerRemoved: false,
			expectNamespaceDeleted: false,
		},
		{
			name: "no namespace in status removes finalizer",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "openshift-adp",
					UID:       "test-uid",
					Finalizers: []string{
						constant.VMFileRestoreFinalizer,
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "", // No namespace
				},
			},
			expectRequeue:          false,
			expectError:            false,
			expectFinalizerRemoved: true,
		},
		{
			name: "deletes temporary namespace created by controller",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "openshift-adp",
					UID:       "test-uid",
					Finalizers: []string{
						constant.VMFileRestoreFinalizer,
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "vm-test-ns-abcd",
				},
			},
			existingNamespace: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "vm-test-ns-abcd",
					Labels: map[string]string{
						constant.VMFRTempNamespaceLabel: constant.TrueString,
						constant.VMFROriginUUIDLabel:    "test-uid",
					},
				},
			},
			expectRequeue:          false,
			expectError:            false,
			expectFinalizerRemoved: true,
			expectNamespaceDeleted: true,
		},
		{
			name: "cleans up resources in user-provided namespace including routes",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "openshift-adp",
					UID:       "test-uid",
					Finalizers: []string{
						constant.VMFileRestoreFinalizer,
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "user-ns",
				},
			},
			existingNamespace: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "user-ns",
					// No VMFRTempNamespaceLabel - user-provided namespace
				},
			},
			existingPods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-pod",
						Namespace: "user-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
							"app":                        "vmfr-file-server",
						},
					},
				},
			},
			existingServices: []*corev1.Service{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-service",
						Namespace: "user-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
							"app":                        "vmfr-file-server",
						},
					},
				},
			},
			existingRoutes: []*routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-route",
						Namespace: "user-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
			},
			expectRequeue:          false,
			expectError:            false,
			expectFinalizerRemoved: true,
			expectNamespaceDeleted: false, // User-provided namespace should not be deleted
			expectPodsDeleted:      1,
			expectServicesDeleted:  1,
			expectRoutesDeleted:    1,
		},
		{
			name: "cleans up multiple routes in user namespace",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "openshift-adp",
					UID:       "test-uid",
					Finalizers: []string{
						constant.VMFileRestoreFinalizer,
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "user-ns",
				},
			},
			existingNamespace: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "user-ns",
				},
			},
			existingRoutes: []*routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "filebrowser-route",
						Namespace: "user-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "another-route",
						Namespace: "user-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
			},
			expectRequeue:          false,
			expectError:            false,
			expectFinalizerRemoved: true,
			expectRoutesDeleted:    2,
		},
		{
			name: "skips routes without matching label",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "openshift-adp",
					UID:       "test-uid",
					Finalizers: []string{
						constant.VMFileRestoreFinalizer,
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "user-ns",
				},
			},
			existingNamespace: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "user-ns",
				},
			},
			existingRoutes: []*routev1.Route{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "vmfr-route",
						Namespace: "user-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "other-route",
						Namespace: "user-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "different-uid",
						},
					},
				},
			},
			expectRequeue:          false,
			expectError:            false,
			expectFinalizerRemoved: true,
			expectRoutesDeleted:    1, // Only one route with matching UID
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := []client.Object{tt.vmfr}
			if tt.existingNamespace != nil {
				objects = append(objects, tt.existingNamespace)
			}
			for _, pod := range tt.existingPods {
				objects = append(objects, pod)
			}
			for _, svc := range tt.existingServices {
				objects = append(objects, svc)
			}
			for _, route := range tt.existingRoutes {
				objects = append(objects, route)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        fakeClient,
				APIReader:     fakeClient,
				Scheme:        scheme,
				OADPNamespace: "openshift-adp",
			}

			requeue, err := reconciler.handleResourceCleanup(ctx, zap.New(), tt.vmfr)

			// Validate error expectations
			if tt.expectError {
				if err == nil {
					t.Error("Expected error, got nil")
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error, got %v", err)
				}
			}

			// Validate requeue expectation
			if requeue != tt.expectRequeue {
				t.Errorf("Expected requeue=%v, got %v", tt.expectRequeue, requeue)
			}

			// Get updated VMFR to check finalizer
			updated := &oadpv1alpha1.VirtualMachineFileRestore{}
			err = fakeClient.Get(ctx, types.NamespacedName{Name: tt.vmfr.Name, Namespace: tt.vmfr.Namespace}, updated)
			if err != nil {
				t.Fatalf("Failed to get updated VMFR: %v", err)
			}

			// Validate finalizer removal
			hasFinalizer := controllerutil.ContainsFinalizer(updated, constant.VMFileRestoreFinalizer)
			if tt.expectFinalizerRemoved && hasFinalizer {
				t.Error("Expected finalizer to be removed, but it's still present")
			}
			if !tt.expectFinalizerRemoved && !hasFinalizer && len(tt.vmfr.Finalizers) > 0 {
				t.Error("Expected finalizer to remain, but it was removed")
			}

			// Check namespace deletion if expected
			if tt.existingNamespace != nil {
				ns := &corev1.Namespace{}
				err = fakeClient.Get(ctx, types.NamespacedName{Name: tt.existingNamespace.Name}, ns)
				if tt.expectNamespaceDeleted {
					if err == nil {
						// Check if deletion timestamp is set (namespace is being deleted)
						if ns.DeletionTimestamp == nil {
							t.Error("Expected namespace to be marked for deletion, but DeletionTimestamp is nil")
						}
					}
				} else {
					if err != nil {
						t.Errorf("Expected namespace to exist, got error: %v", err)
					}
				}
			}

			// Validate pod deletion count
			if tt.expectPodsDeleted > 0 {
				remainingPods := &corev1.PodList{}
				listOpts := []client.ListOption{
					client.InNamespace(tt.vmfr.Status.CreatedNamespace),
					client.MatchingLabels{
						constant.VMFROriginUUIDLabel: string(tt.vmfr.UID),
						"app":                        "vmfr-file-server",
					},
				}
				err = fakeClient.List(ctx, remainingPods, listOpts...)
				if err != nil {
					t.Fatalf("Failed to list remaining pods: %v", err)
				}
				if len(remainingPods.Items) != 0 {
					t.Errorf("Expected 0 remaining pods, found %d", len(remainingPods.Items))
				}
			}

			// Validate service deletion count
			if tt.expectServicesDeleted > 0 {
				remainingServices := &corev1.ServiceList{}
				listOpts := []client.ListOption{
					client.InNamespace(tt.vmfr.Status.CreatedNamespace),
					client.MatchingLabels{
						constant.VMFROriginUUIDLabel: string(tt.vmfr.UID),
						"app":                        "vmfr-file-server",
					},
				}
				err = fakeClient.List(ctx, remainingServices, listOpts...)
				if err != nil {
					t.Fatalf("Failed to list remaining services: %v", err)
				}
				if len(remainingServices.Items) != 0 {
					t.Errorf("Expected 0 remaining services, found %d", len(remainingServices.Items))
				}
			}

			// Validate route deletion count (KEY TEST FOR ISSUE FIX)
			if tt.expectRoutesDeleted > 0 {
				remainingRoutes := &routev1.RouteList{}
				listOpts := []client.ListOption{
					client.InNamespace(tt.vmfr.Status.CreatedNamespace),
					client.MatchingLabels{
						constant.VMFROriginUUIDLabel: string(tt.vmfr.UID),
					},
				}
				err = fakeClient.List(ctx, remainingRoutes, listOpts...)
				if err != nil {
					t.Fatalf("Failed to list remaining routes: %v", err)
				}
				if len(remainingRoutes.Items) != 0 {
					t.Errorf("Expected 0 remaining routes after cleanup, found %d. This indicates routes are not being cleaned up properly (issue #44 related bug).", len(remainingRoutes.Items))
				}
			}

		})
	}
}

func TestDeleteFileServerAccess(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	ctx := context.Background()

	newVMFR := func(name, uid string, deleting bool) *oadpv1alpha1.VirtualMachineFileRestore {
		vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "openshift-adp",
				UID:       types.UID(uid),
				Finalizers: []string{
					constant.VMFileRestoreFinalizer,
				},
			},
			Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
				RestoreNamespace: "user-ns",
			},
			Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
				CreatedNamespace: "user-ns",
			},
		}
		if deleting {
			now := metav1.Now()
			vmfr.DeletionTimestamp = &now
		}
		return vmfr
	}

	newAccessObjects := func() []client.Object {
		return []client.Object{
			&corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "vmfr-file-server",
					Namespace: "user-ns",
					Labels: map[string]string{
						constant.ManagedByLabel: constant.ManagedByLabelValue,
					},
				},
			},
			&rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "vmfr-file-server-privileged",
					Namespace: "user-ns",
					Labels: map[string]string{
						constant.ManagedByLabel: constant.ManagedByLabelValue,
					},
				},
			},
		}
	}

	tests := []struct {
		name                  string
		vmfr                  *oadpv1alpha1.VirtualMachineFileRestore
		otherVMFR             *oadpv1alpha1.VirtualMachineFileRestore
		otherCreatedNamespace string
		expectAccessResources bool
	}{
		{
			name:                  "deletes controller-created resources when namespace is unused",
			vmfr:                  newVMFR("test-vmfr", "test-uid", true),
			expectAccessResources: false,
		},
		{
			name:                  "preserves resources while another VMFR uses namespace",
			vmfr:                  newVMFR("test-vmfr", "test-uid", true),
			otherVMFR:             newVMFR("other-vmfr", "other-uid", false),
			otherCreatedNamespace: "user-ns",
			expectAccessResources: true,
		},
		{
			name:                  "deletes resources when another VMFR only references the namespace",
			vmfr:                  newVMFR("test-vmfr", "test-uid", true),
			otherVMFR:             newVMFR("other-vmfr", "other-uid", false),
			otherCreatedNamespace: "",
			expectAccessResources: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := []client.Object{
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "user-ns"}},
				tt.vmfr,
			}
			objects = append(objects, newAccessObjects()...)
			if tt.otherVMFR != nil {
				tt.otherVMFR.Status.CreatedNamespace = tt.otherCreatedNamespace
				objects = append(objects, tt.otherVMFR)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				Build()
			reconciler := &VirtualMachineFileRestoreReconciler{Client: fakeClient, APIReader: fakeClient, Scheme: scheme}

			err := reconciler.deleteFileServerAccess(ctx, zap.New(), tt.vmfr, "user-ns")
			if err != nil {
				t.Fatalf("deleteFileServerAccess returned error: %v", err)
			}

			serviceAccount := &corev1.ServiceAccount{}
			err = fakeClient.Get(ctx, types.NamespacedName{Name: "vmfr-file-server", Namespace: "user-ns"}, serviceAccount)
			if (err == nil) != tt.expectAccessResources {
				t.Errorf("ServiceAccount presence = %v, want %v", err == nil, tt.expectAccessResources)
			}

			roleBinding := &rbacv1.RoleBinding{}
			err = fakeClient.Get(ctx, types.NamespacedName{Name: "vmfr-file-server-privileged", Namespace: "user-ns"}, roleBinding)
			if (err == nil) != tt.expectAccessResources {
				t.Errorf("RoleBinding presence = %v, want %v", err == nil, tt.expectAccessResources)
			}
		})
	}
}

func TestEnsureRestoreNamespaceRecordsUserNamespaceBeforeCreatingAccess(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := oadpv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := rbacv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
		ObjectMeta: metav1.ObjectMeta{Name: "test-vmfr", Namespace: "openshift-adp", UID: "test-uid"},
		Spec:       oadpv1alpha1.VirtualMachineFileRestoreSpec{RestoreNamespace: "user-ns"},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "user-ns"}}, vmfr).
		WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, isRoleBinding := obj.(*rbacv1.RoleBinding); isRoleBinding {
					return fmt.Errorf("injected RoleBinding creation failure")
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()

	reconciler := &VirtualMachineFileRestoreReconciler{Client: fakeClient, APIReader: fakeClient, Scheme: scheme}
	_, err := reconciler.ensureRestoreNamespace(context.Background(), zap.New(), vmfr)
	if err == nil {
		t.Fatal("ensureRestoreNamespace succeeded despite RoleBinding creation failure")
	}

	persistedVMFR := &oadpv1alpha1.VirtualMachineFileRestore{}
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: vmfr.Name, Namespace: vmfr.Namespace}, persistedVMFR); err != nil {
		t.Fatal(err)
	}
	if persistedVMFR.Status.CreatedNamespace != "user-ns" {
		t.Fatalf("CreatedNamespace = %q, want user-ns", persistedVMFR.Status.CreatedNamespace)
	}

	serviceAccount := &corev1.ServiceAccount{}
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: "vmfr-file-server", Namespace: "user-ns"}, serviceAccount); err != nil {
		t.Fatalf("ServiceAccount was not created before the injected failure: %v", err)
	}
}

func TestEnsureRestoreNamespaceRecordsTemporaryNamespaceBeforeCreatingAccess(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := oadpv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := rbacv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	vmfr := &oadpv1alpha1.VirtualMachineFileRestore{
		ObjectMeta: metav1.ObjectMeta{Name: "test-vmfr", Namespace: "openshift-adp", UID: "test-uid"},
		Spec:       oadpv1alpha1.VirtualMachineFileRestoreSpec{BackupsDiscoveryRef: "test-discovery"},
	}
	discovery := &oadpv1alpha1.VirtualMachineBackupsDiscovery{
		ObjectMeta: metav1.ObjectMeta{Name: "test-discovery", Namespace: "openshift-adp"},
		Spec: oadpv1alpha1.VirtualMachineBackupsDiscoverySpec{
			VirtualMachineName:      "test-vm",
			VirtualMachineNamespace: "test-vm-ns",
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(vmfr, discovery).
		WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, isRoleBinding := obj.(*rbacv1.RoleBinding); isRoleBinding {
					return fmt.Errorf("injected RoleBinding creation failure")
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()

	reconciler := &VirtualMachineFileRestoreReconciler{Client: fakeClient, APIReader: fakeClient, Scheme: scheme}
	_, err := reconciler.ensureRestoreNamespace(context.Background(), zap.New(), vmfr)
	if err == nil {
		t.Fatal("ensureRestoreNamespace succeeded despite RoleBinding creation failure")
	}

	persistedVMFR := &oadpv1alpha1.VirtualMachineFileRestore{}
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: vmfr.Name, Namespace: vmfr.Namespace}, persistedVMFR); err != nil {
		t.Fatal(err)
	}
	if persistedVMFR.Status.CreatedNamespace == "" {
		t.Fatal("CreatedNamespace was not persisted before access-resource creation")
	}

	serviceAccount := &corev1.ServiceAccount{}
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: "vmfr-file-server", Namespace: persistedVMFR.Status.CreatedNamespace}, serviceAccount); err != nil {
		t.Fatalf("ServiceAccount was not created before the injected failure: %v", err)
	}
}

func TestEnsureFileServerAccessRejectsConflictingResources(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := oadpv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := rbacv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	managedLabels := map[string]string{constant.ManagedByLabel: constant.ManagedByLabelValue}
	expectedRoleRef := rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "system:openshift:scc:privileged"}
	expectedSubject := rbacv1.Subject{Kind: "ServiceAccount", Name: "vmfr-file-server", Namespace: "user-ns"}
	newManagedServiceAccount := func() *corev1.ServiceAccount {
		return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "vmfr-file-server", Namespace: "user-ns", Labels: managedLabels}}
	}

	tests := []struct {
		name         string
		objects      []client.Object
		expectError  bool
		errorMessage string
	}{
		{
			name: "correctly configured managed resources",
			objects: []client.Object{
				newManagedServiceAccount(),
				&rbacv1.RoleBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "vmfr-file-server-privileged", Namespace: "user-ns", Labels: managedLabels},
					RoleRef:    expectedRoleRef,
					Subjects:   []rbacv1.Subject{expectedSubject},
				},
			},
		},
		{
			name: "unmanaged ServiceAccount",
			objects: []client.Object{
				&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "vmfr-file-server", Namespace: "user-ns"}},
			},
			expectError:  true,
			errorMessage: "is not managed by VMFR",
		},
		{
			name: "unmanaged RoleBinding",
			objects: []client.Object{
				newManagedServiceAccount(),
				&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "vmfr-file-server-privileged", Namespace: "user-ns"}},
			},
			expectError:  true,
			errorMessage: "is not managed by VMFR",
		},
		{
			name: "managed RoleBinding with unexpected role reference",
			objects: []client.Object{
				newManagedServiceAccount(),
				&rbacv1.RoleBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "vmfr-file-server-privileged", Namespace: "user-ns", Labels: managedLabels},
					RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "view"},
					Subjects:   []rbacv1.Subject{expectedSubject},
				},
			},
			expectError:  true,
			errorMessage: "unexpected role reference",
		},
		{
			name: "managed RoleBinding with unexpected subjects",
			objects: []client.Object{
				newManagedServiceAccount(),
				&rbacv1.RoleBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "vmfr-file-server-privileged", Namespace: "user-ns", Labels: managedLabels},
					RoleRef:    expectedRoleRef,
					Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "other", Namespace: "user-ns"}},
				},
			},
			expectError:  true,
			errorMessage: "unexpected subjects",
		},
	}

	vmfr := &oadpv1alpha1.VirtualMachineFileRestore{ObjectMeta: metav1.ObjectMeta{UID: "test-uid"}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.objects...).Build()
			reconciler := &VirtualMachineFileRestoreReconciler{Client: fakeClient, APIReader: fakeClient, Scheme: scheme}
			err := reconciler.ensureFileServerAccess(context.Background(), zap.New(), vmfr, "user-ns")
			if !tt.expectError && err != nil {
				t.Fatalf("ensureFileServerAccess returned unexpected error: %v", err)
			}
			if tt.expectError && (err == nil || !strings.Contains(err.Error(), tt.errorMessage)) {
				t.Fatalf("ensureFileServerAccess error = %v, want error containing %q", err, tt.errorMessage)
			}
		})
	}
}

func TestEnsureFileServerAccessToleratesStaleCacheAfterCreate(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := oadpv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := rbacv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	vmfr := &oadpv1alpha1.VirtualMachineFileRestore{ObjectMeta: metav1.ObjectMeta{UID: "test-uid"}}
	managedLabels := map[string]string{
		constant.VMFROriginUUIDLabel: string(vmfr.UID),
		constant.ManagedByLabel:      constant.ManagedByLabelValue,
	}

	serviceAccount := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: "vmfr-file-server", Namespace: "user-ns", Labels: managedLabels},
	}
	roleBinding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "vmfr-file-server-privileged", Namespace: "user-ns", Labels: managedLabels},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "system:openshift:scc:privileged"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "vmfr-file-server", Namespace: "user-ns"}},
	}
	apiReader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(serviceAccount, roleBinding).Build()

	cachedClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				switch obj.(type) {
				case *corev1.ServiceAccount:
					return errors.NewNotFound(corev1.Resource("serviceaccounts"), key.Name)
				case *rbacv1.RoleBinding:
					return errors.NewNotFound(rbacv1.Resource("rolebindings"), key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	reconciler := &VirtualMachineFileRestoreReconciler{Client: cachedClient, APIReader: apiReader, Scheme: scheme}

	if err := reconciler.ensureFileServerAccess(context.Background(), zap.New(), vmfr, "user-ns"); err != nil {
		t.Fatalf("ensureFileServerAccess failed despite a stale cache: %v", err)
	}
}

func TestFixDataDownloadPVCNames(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = velerov1api.AddToScheme(scheme)
	_ = veleroapiv2alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	ctx := context.Background()

	tests := []struct {
		name                  string
		vmfr                  *oadpv1alpha1.VirtualMachineFileRestore
		existingRestores      []*velerov1api.Restore
		existingDataDownloads []*veleroapiv2alpha1.DataDownload
		existingPVCs          []*corev1.PersistentVolumeClaim
		expectFixedCount      int
		expectError           bool
		errorContains         string
	}{
		{
			name: "no restore namespace returns zero",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "", // No namespace yet
				},
			},
			expectFixedCount: 0,
			expectError:      false,
		},
		{
			name: "no velero restores found returns zero",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			expectFixedCount: 0,
			expectError:      false,
		},
		{
			name: "no datadownloads found returns zero",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "velero-restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
			},
			expectFixedCount: 0,
			expectError:      false,
		},
		{
			name: "datadownload already in progress is skipped",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "velero-restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
			},
			existingDataDownloads: []*veleroapiv2alpha1.DataDownload{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dd-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							"velero.io/restore-name": "velero-restore-1",
						},
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "velero.io/v1",
								Kind:       "Restore",
								Name:       "velero-restore-1",
							},
						},
					},
					Spec: veleroapiv2alpha1.DataDownloadSpec{
						TargetVolume: veleroapiv2alpha1.TargetVolumeSpec{
							PVC: "original-pvc",
						},
					},
					Status: veleroapiv2alpha1.DataDownloadStatus{
						Phase: veleroapiv2alpha1.DataDownloadPhaseInProgress,
					},
				},
			},
			expectFixedCount: 0,
			expectError:      false,
		},
		{
			name: "datadownload with no owner reference is skipped",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "velero-restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
			},
			existingDataDownloads: []*veleroapiv2alpha1.DataDownload{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dd-no-owner",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							"velero.io/restore-name": "velero-restore-1",
						},
						// No OwnerReferences
					},
					Spec: veleroapiv2alpha1.DataDownloadSpec{
						TargetVolume: veleroapiv2alpha1.TargetVolumeSpec{
							PVC: "original-pvc",
						},
					},
				},
			},
			expectFixedCount: 0,
			expectError:      false,
		},
		{
			name: "datadownload with no target PVC is skipped",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "velero-restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
			},
			existingDataDownloads: []*veleroapiv2alpha1.DataDownload{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dd-no-pvc",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							"velero.io/restore-name": "velero-restore-1",
						},
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "velero.io/v1",
								Kind:       "Restore",
								Name:       "velero-restore-1",
							},
						},
					},
					Spec: veleroapiv2alpha1.DataDownloadSpec{
						TargetVolume: veleroapiv2alpha1.TargetVolumeSpec{
							PVC: "", // Empty PVC name
						},
					},
				},
			},
			expectFixedCount: 0,
			expectError:      false,
		},
		{
			name: "PVC not yet created continues without error",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "velero-restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
			},
			existingDataDownloads: []*veleroapiv2alpha1.DataDownload{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dd-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							"velero.io/restore-name": "velero-restore-1",
						},
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "velero.io/v1",
								Kind:       "Restore",
								Name:       "velero-restore-1",
							},
						},
					},
					Spec: veleroapiv2alpha1.DataDownloadSpec{
						TargetVolume: veleroapiv2alpha1.TargetVolumeSpec{
							PVC: "original-pvc",
						},
					},
				},
			},
			// No PVCs exist
			expectFixedCount: 0,
			expectError:      false,
		},
		{
			name: "PVC name already correct skips patch",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "velero-restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
			},
			existingDataDownloads: []*veleroapiv2alpha1.DataDownload{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dd-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							"velero.io/restore-name": "velero-restore-1",
						},
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "velero.io/v1",
								Kind:       "Restore",
								Name:       "velero-restore-1",
							},
						},
					},
					Spec: veleroapiv2alpha1.DataDownloadSpec{
						TargetVolume: veleroapiv2alpha1.TargetVolumeSpec{
							PVC: "original-pvc", // Same as actual
						},
					},
				},
			},
			existingPVCs: []*corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "original-pvc",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "velero-restore-1",
							constant.VMFROriginalPVCNameAnnotation: "original-pvc",
						},
					},
				},
			},
			expectFixedCount: 0,
			expectError:      false,
		},
		{
			name: "successful PVC name patch increments count",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "velero-restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
			},
			existingDataDownloads: []*veleroapiv2alpha1.DataDownload{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dd-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							"velero.io/restore-name": "velero-restore-1",
						},
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "velero.io/v1",
								Kind:       "Restore",
								Name:       "velero-restore-1",
							},
						},
					},
					Spec: veleroapiv2alpha1.DataDownloadSpec{
						TargetVolume: veleroapiv2alpha1.TargetVolumeSpec{
							PVC: "original-pvc",
						},
					},
				},
			},
			existingPVCs: []*corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restored-pvc-xyz123",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "velero-restore-1",
							constant.VMFROriginalPVCNameAnnotation: "original-pvc",
						},
					},
				},
			},
			expectFixedCount: 1,
			expectError:      false,
		},
		{
			name: "multiple datadownloads requiring patches",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "velero-restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
			},
			existingDataDownloads: []*veleroapiv2alpha1.DataDownload{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dd-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							"velero.io/restore-name": "velero-restore-1",
						},
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "velero.io/v1",
								Kind:       "Restore",
								Name:       "velero-restore-1",
							},
						},
					},
					Spec: veleroapiv2alpha1.DataDownloadSpec{
						TargetVolume: veleroapiv2alpha1.TargetVolumeSpec{
							PVC: "pvc-1",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dd-2",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							"velero.io/restore-name": "velero-restore-1",
						},
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "velero.io/v1",
								Kind:       "Restore",
								Name:       "velero-restore-1",
							},
						},
					},
					Spec: veleroapiv2alpha1.DataDownloadSpec{
						TargetVolume: veleroapiv2alpha1.TargetVolumeSpec{
							PVC: "pvc-2",
						},
					},
				},
			},
			existingPVCs: []*corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restored-pvc-1-abc",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "velero-restore-1",
							constant.VMFROriginalPVCNameAnnotation: "pvc-1",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restored-pvc-2-xyz",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "velero-restore-1",
							constant.VMFROriginalPVCNameAnnotation: "pvc-2",
						},
					},
				},
			},
			expectFixedCount: 2,
			expectError:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := []client.Object{tt.vmfr}
			for _, restore := range tt.existingRestores {
				objects = append(objects, restore)
			}
			for _, dd := range tt.existingDataDownloads {
				objects = append(objects, dd)
			}
			for _, pvc := range tt.existingPVCs {
				objects = append(objects, pvc)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        fakeClient,
				APIReader:     fakeClient,
				Scheme:        scheme,
				OADPNamespace: "openshift-adp",
			}

			fixedCount, err := reconciler.fixDataDownloadPVCNames(ctx, zap.New(), tt.vmfr)

			if tt.expectError {
				if err == nil {
					t.Errorf("Expected error containing '%s', got nil", tt.errorContains)
				} else if tt.errorContains != "" && !contains(err.Error(), tt.errorContains) {
					t.Errorf("Expected error containing '%s', got '%s'", tt.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error, got %v", err)
				}
			}

			if fixedCount != tt.expectFixedCount {
				t.Errorf("Expected fixedCount=%d, got %d", tt.expectFixedCount, fixedCount)
			}
		})
	}
}

// mockBackupContentsReader is a simple mock implementation for testing
type mockBackupContentsReader struct {
	ExtractVMFunc func(ctx context.Context, backup *velerov1api.Backup, vmName, vmNamespace string) (*kubevirtv1.VirtualMachine, error)
	FetchPVCFunc  func(ctx context.Context, backup *velerov1api.Backup, pvcName, pvcNamespace string) (*corev1.PersistentVolumeClaim, error)
}

func (m *mockBackupContentsReader) ExtractVMFromBackupMetadata(ctx context.Context, backup *velerov1api.Backup, vmName, vmNamespace string) (*kubevirtv1.VirtualMachine, error) {
	if m.ExtractVMFunc != nil {
		return m.ExtractVMFunc(ctx, backup, vmName, vmNamespace)
	}
	return nil, nil
}

func (m *mockBackupContentsReader) FetchPVCFromBackup(ctx context.Context, backup *velerov1api.Backup, pvcName, pvcNamespace string) (*corev1.PersistentVolumeClaim, error) {
	if m.FetchPVCFunc != nil {
		return m.FetchPVCFunc(ctx, backup, pvcName, pvcNamespace)
	}
	return nil, nil
}

func (m *mockBackupContentsReader) BackupContainsVM(ctx context.Context, backup *velerov1api.Backup, vmName, vmNamespace string) (bool, error) {
	return true, nil
}

func (m *mockBackupContentsReader) FetchBackupMetadata(ctx context.Context, backup *velerov1api.Backup) (*velerohelpers.BackupMetadata, error) {
	return nil, nil
}

func TestGetBackupMetadata(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = velerov1api.AddToScheme(scheme)
	ctx := context.Background()

	createdTime := metav1.NewTime(time.Date(2025, 1, 15, 10, 0, 0, 0, time.UTC))

	tests := []struct {
		name          string
		backupInfo    oadptypes.VeleroBackupInfo
		existingObjs  []client.Object
		expectError   bool
		errorContains string
		validateFunc  func(t *testing.T, progress oadptypes.BackupDiscoveryProgress)
	}{
		{
			name: "successfully gets backup metadata",
			backupInfo: oadptypes.VeleroBackupInfo{
				Name:      "test-backup",
				Namespace: "openshift-adp",
			},
			existingObjs: []client.Object{
				&velerov1api.Backup{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "test-backup",
						Namespace:         "openshift-adp",
						CreationTimestamp: createdTime,
					},
					Status: velerov1api.BackupStatus{
						CompletionTimestamp: &createdTime,
					},
				},
			},
			expectError: false,
			validateFunc: func(t *testing.T, progress oadptypes.BackupDiscoveryProgress) {
				if progress.VeleroBackupInfo.Name != "test-backup" {
					t.Errorf("Expected backup name 'test-backup', got '%s'", progress.VeleroBackupInfo.Name)
				}
				if progress.VeleroBackupInfo.Namespace != "openshift-adp" {
					t.Errorf("Expected backup namespace 'openshift-adp', got '%s'", progress.VeleroBackupInfo.Namespace)
				}
				if progress.VeleroBackupInfo.CreatedAt == nil {
					t.Error("Expected CreatedAt to be set")
				} else if !progress.VeleroBackupInfo.CreatedAt.Equal(&createdTime) {
					t.Errorf("Expected CreatedAt %v, got %v", createdTime, progress.VeleroBackupInfo.CreatedAt)
				}
				if progress.Status != oadptypes.BackupDiscoveryStatusInProgress {
					t.Errorf("Expected status InProgress, got %s", progress.Status)
				}
				if progress.Message != "Extracting PVC information" {
					t.Errorf("Expected message 'Extracting PVC information', got '%s'", progress.Message)
				}
				if progress.LastUpdated == nil {
					t.Error("Expected LastUpdated to be set")
				}
			},
		},
		{
			name: "returns error when backup not found",
			backupInfo: oadptypes.VeleroBackupInfo{
				Name:      "nonexistent-backup",
				Namespace: "openshift-adp",
			},
			existingObjs:  []client.Object{},
			expectError:   true,
			errorContains: "backup CRD object deleted from cluster",
		},
		{
			name: "finds backup in specific namespace",
			backupInfo: oadptypes.VeleroBackupInfo{
				Name:      "backup-1",
				Namespace: "namespace-2",
			},
			existingObjs: []client.Object{
				&velerov1api.Backup{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "backup-1",
						Namespace:         "namespace-1",
						CreationTimestamp: createdTime,
					},
				},
				&velerov1api.Backup{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "backup-1",
						Namespace:         "namespace-2",
						CreationTimestamp: createdTime,
					},
				},
			},
			expectError: false,
			validateFunc: func(t *testing.T, progress oadptypes.BackupDiscoveryProgress) {
				if progress.VeleroBackupInfo.Namespace != "namespace-2" {
					t.Errorf("Expected namespace 'namespace-2', got '%s'", progress.VeleroBackupInfo.Namespace)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tt.existingObjs...).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:    fakeClient,
				APIReader: fakeClient,
				Scheme:    scheme,
			}

			progress, err := reconciler.getBackupMetadata(ctx, tt.backupInfo)

			if tt.expectError {
				if err == nil {
					t.Errorf("Expected error containing '%s', got nil", tt.errorContains)
				} else if tt.errorContains != "" && !contains(err.Error(), tt.errorContains) {
					t.Errorf("Expected error containing '%s', got '%s'", tt.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error, got %v", err)
				}
				if tt.validateFunc != nil {
					tt.validateFunc(t, progress)
				}
			}
		})
	}
}

func TestRunConcurrentPVCDiscovery(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = velerov1api.AddToScheme(scheme)
	_ = kubevirtv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	ctx := context.Background()

	time1 := metav1.NewTime(time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC))
	time2 := metav1.NewTime(time.Date(2025, 1, 2, 10, 0, 0, 0, time.UTC))
	time3 := metav1.NewTime(time.Date(2025, 1, 3, 10, 0, 0, 0, time.UTC))

	tests := []struct {
		name            string
		backupsToServe  []oadptypes.VeleroBackupInfo
		existingBackups []*velerov1api.Backup
		vmbd            *oadpv1alpha1.VirtualMachineBackupsDiscovery
		mockReader      *mockBackupContentsReader
		expectedResults int
		validateResults func(t *testing.T, results []oadptypes.BackupDiscoveryProgress)
	}{
		{
			name:            "empty backups list returns empty results",
			backupsToServe:  []oadptypes.VeleroBackupInfo{},
			expectedResults: 0,
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				Spec: oadpv1alpha1.VirtualMachineBackupsDiscoverySpec{
					VirtualMachineName:      "test-vm",
					VirtualMachineNamespace: "test-ns",
				},
			},
		},
		{
			name: "single backup with successful discovery",
			backupsToServe: []oadptypes.VeleroBackupInfo{
				{Name: "backup-1", Namespace: "openshift-adp", CreatedAt: &time1},
			},
			existingBackups: []*velerov1api.Backup{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "backup-1",
						Namespace:         "openshift-adp",
						CreationTimestamp: time1,
					},
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				Spec: oadpv1alpha1.VirtualMachineBackupsDiscoverySpec{
					VirtualMachineName:      "test-vm",
					VirtualMachineNamespace: "test-ns",
				},
			},
			mockReader: &mockBackupContentsReader{
				ExtractVMFunc: func(ctx context.Context, backup *velerov1api.Backup, vmName, vmNamespace string) (*kubevirtv1.VirtualMachine, error) {
					return &kubevirtv1.VirtualMachine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-vm",
							Namespace: "test-ns",
						},
						Spec: kubevirtv1.VirtualMachineSpec{
							Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
								Spec: kubevirtv1.VirtualMachineInstanceSpec{
									Volumes: []kubevirtv1.Volume{
										{
											Name: "disk1",
											VolumeSource: kubevirtv1.VolumeSource{
												PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{
													PersistentVolumeClaimVolumeSource: corev1.PersistentVolumeClaimVolumeSource{
														ClaimName: "pvc-1",
													},
												},
											},
										},
									},
								},
							},
						},
					}, nil
				},
				FetchPVCFunc: func(ctx context.Context, backup *velerov1api.Backup, pvcName, pvcNamespace string) (*corev1.PersistentVolumeClaim, error) {
					return &corev1.PersistentVolumeClaim{
						ObjectMeta: metav1.ObjectMeta{
							Name:      pvcName,
							Namespace: pvcNamespace,
							UID:       "pvc-uid-1",
							Labels: map[string]string{
								constant.PVCUIDLabel: "pvc-uid-1",
							},
						},
						Spec: corev1.PersistentVolumeClaimSpec{
							Resources: corev1.VolumeResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceStorage: mustParseQuantity("10Gi"),
								},
							},
						},
					}, nil
				},
			},
			expectedResults: 1,
			validateResults: func(t *testing.T, results []oadptypes.BackupDiscoveryProgress) {
				if len(results) != 1 {
					t.Fatalf("Expected 1 result, got %d", len(results))
				}
				if results[0].Status != oadptypes.BackupDiscoveryStatusCompleted {
					t.Errorf("Expected status Completed, got %s", results[0].Status)
				}
				if results[0].VeleroBackupInfo.Name != "backup-1" {
					t.Errorf("Expected backup name 'backup-1', got '%s'", results[0].VeleroBackupInfo.Name)
				}
				if len(results[0].VeleroBackupInfo.PVCs) != 1 {
					t.Errorf("Expected 1 PVC, got %d", len(results[0].VeleroBackupInfo.PVCs))
				}
			},
		},
		{
			name: "multiple backups processed concurrently",
			backupsToServe: []oadptypes.VeleroBackupInfo{
				{Name: "backup-1", Namespace: "openshift-adp", CreatedAt: &time1},
				{Name: "backup-2", Namespace: "openshift-adp", CreatedAt: &time2},
				{Name: "backup-3", Namespace: "openshift-adp", CreatedAt: &time3},
			},
			existingBackups: []*velerov1api.Backup{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "backup-1",
						Namespace:         "openshift-adp",
						CreationTimestamp: time1,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "backup-2",
						Namespace:         "openshift-adp",
						CreationTimestamp: time2,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "backup-3",
						Namespace:         "openshift-adp",
						CreationTimestamp: time3,
					},
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				Spec: oadpv1alpha1.VirtualMachineBackupsDiscoverySpec{
					VirtualMachineName:      "test-vm",
					VirtualMachineNamespace: "test-ns",
				},
			},
			mockReader: &mockBackupContentsReader{
				ExtractVMFunc: func(ctx context.Context, backup *velerov1api.Backup, vmName, vmNamespace string) (*kubevirtv1.VirtualMachine, error) {
					return &kubevirtv1.VirtualMachine{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-vm",
							Namespace: "test-ns",
						},
						Spec: kubevirtv1.VirtualMachineSpec{
							Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
								Spec: kubevirtv1.VirtualMachineInstanceSpec{
									Volumes: []kubevirtv1.Volume{
										{
											Name: "disk1",
											VolumeSource: kubevirtv1.VolumeSource{
												PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{
													PersistentVolumeClaimVolumeSource: corev1.PersistentVolumeClaimVolumeSource{
														ClaimName: "pvc-1",
													},
												},
											},
										},
									},
								},
							},
						},
					}, nil
				},
				FetchPVCFunc: func(ctx context.Context, backup *velerov1api.Backup, pvcName, pvcNamespace string) (*corev1.PersistentVolumeClaim, error) {
					return &corev1.PersistentVolumeClaim{
						ObjectMeta: metav1.ObjectMeta{
							Name:      pvcName,
							Namespace: pvcNamespace,
							UID:       "pvc-uid-1",
							Labels: map[string]string{
								constant.PVCUIDLabel: "pvc-uid-1",
							},
						},
						Spec: corev1.PersistentVolumeClaimSpec{
							Resources: corev1.VolumeResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceStorage: mustParseQuantity("10Gi"),
								},
							},
						},
					}, nil
				},
			},
			expectedResults: 3,
			validateResults: func(t *testing.T, results []oadptypes.BackupDiscoveryProgress) {
				if len(results) != 3 {
					t.Fatalf("Expected 3 results, got %d", len(results))
				}
				// All should be successful
				for _, result := range results {
					if result.Status != oadptypes.BackupDiscoveryStatusCompleted {
						t.Errorf("Expected status Completed for backup %s, got %s", result.VeleroBackupInfo.Name, result.Status)
					}
				}
			},
		},
		{
			name: "backup not found creates failed result",
			backupsToServe: []oadptypes.VeleroBackupInfo{
				{Name: "nonexistent-backup", Namespace: "openshift-adp"},
			},
			existingBackups: []*velerov1api.Backup{},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				Spec: oadpv1alpha1.VirtualMachineBackupsDiscoverySpec{
					VirtualMachineName:      "test-vm",
					VirtualMachineNamespace: "test-ns",
				},
			},
			expectedResults: 1,
			validateResults: func(t *testing.T, results []oadptypes.BackupDiscoveryProgress) {
				if len(results) != 1 {
					t.Fatalf("Expected 1 result, got %d", len(results))
				}
				if results[0].Status != oadptypes.BackupDiscoveryStatusFailed {
					t.Errorf("Expected status Failed, got %s", results[0].Status)
				}
				if !contains(results[0].Message, "BackupNotFound") {
					t.Errorf("Expected message to contain 'BackupNotFound', got '%s'", results[0].Message)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := []client.Object{}
			for _, backup := range tt.existingBackups {
				objects = append(objects, backup)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:               fakeClient,
				APIReader:            fakeClient,
				Scheme:               scheme,
				OADPNamespace:        "openshift-adp",
				BackupContentsReader: tt.mockReader,
			}

			results := reconciler.runConcurrentPVCDiscovery(ctx, zap.New(), tt.vmbd, tt.backupsToServe)

			if len(results) != tt.expectedResults {
				t.Errorf("Expected %d results, got %d", tt.expectedResults, len(results))
			}

			if tt.validateResults != nil {
				tt.validateResults(t, results)
			}
		})
	}
}

// mustParseQuantity is a helper to parse quantities in tests
func mustParseQuantity(s string) resource.Quantity {
	q := resource.MustParse(s)
	return q
}

func TestMonitorVeleroRestores(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = velerov1api.AddToScheme(scheme)
	ctx := context.Background()

	time1 := metav1.NewTime(time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC))

	tests := []struct {
		name               string
		vmfr               *oadpv1alpha1.VirtualMachineFileRestore
		existingRestores   []*velerov1api.Restore
		expectedCompleted  int
		expectedFailed     int
		expectedInProgress int
		expectedUpdated    bool
		expectError        bool
		errorContains      string
		validateResults    func(t *testing.T, vmfr *oadpv1alpha1.VirtualMachineFileRestore)
	}{
		{
			name: "no Velero Restores found returns error",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
			},
			existingRestores:   []*velerov1api.Restore{},
			expectError:        true,
			errorContains:      "no Velero Restores found",
			expectedCompleted:  0,
			expectedFailed:     0,
			expectedInProgress: 0,
			expectedUpdated:    false,
		},
		{
			name: "single completed restore updates status",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "pvc-uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:       "backup-1",
									VeleroRestoreName:      "restore-1",
									VeleroRestoreNamespace: "openshift-adp",
									State:                  string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:              &time1,
								},
							},
						},
					},
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-1",
						},
					},
					Status: velerov1api.RestoreStatus{
						Phase: velerov1api.RestorePhaseCompleted,
					},
				},
			},
			expectedCompleted:  1,
			expectedFailed:     0,
			expectedInProgress: 0,
			expectedUpdated:    true,
			expectError:        false,
			validateResults: func(t *testing.T, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				if vmfr.Status.PVCRestores[0].Restores[0].Phase != velerov1api.RestorePhaseCompleted {
					t.Errorf("Expected phase Completed, got %s", vmfr.Status.PVCRestores[0].Restores[0].Phase)
				}
			},
		},
		{
			name: "finalizing restore treated as completed",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "pvc-uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:       "backup-1",
									VeleroRestoreName:      "restore-1",
									VeleroRestoreNamespace: "openshift-adp",
									State:                  string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:              &time1,
								},
							},
						},
					},
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-1",
						},
					},
					Status: velerov1api.RestoreStatus{
						Phase: velerov1api.RestorePhaseFinalizing,
					},
				},
			},
			expectedCompleted:  1,
			expectedFailed:     0,
			expectedInProgress: 0,
			expectedUpdated:    true,
			expectError:        false,
			validateResults: func(t *testing.T, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				// Finalizing should be normalized to Completed
				if vmfr.Status.PVCRestores[0].Restores[0].Phase != velerov1api.RestorePhaseCompleted {
					t.Errorf("Expected phase Completed (normalized from Finalizing), got %s", vmfr.Status.PVCRestores[0].Restores[0].Phase)
				}
			},
		},
		{
			name: "failed restore updates count and status",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "pvc-uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:       "backup-1",
									VeleroRestoreName:      "restore-1",
									VeleroRestoreNamespace: "openshift-adp",
									State:                  string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:              &time1,
								},
							},
						},
					},
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-1",
						},
					},
					Status: velerov1api.RestoreStatus{
						Phase: velerov1api.RestorePhaseFailed,
					},
				},
			},
			expectedCompleted:  0,
			expectedFailed:     1,
			expectedInProgress: 0,
			expectedUpdated:    true,
			expectError:        false,
			validateResults: func(t *testing.T, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				if vmfr.Status.PVCRestores[0].Restores[0].Phase != velerov1api.RestorePhaseFailed {
					t.Errorf("Expected phase Failed, got %s", vmfr.Status.PVCRestores[0].Restores[0].Phase)
				}
			},
		},
		{
			name: "in-progress restore updates count",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "pvc-uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:       "backup-1",
									VeleroRestoreName:      "restore-1",
									VeleroRestoreNamespace: "openshift-adp",
									State:                  string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:              &time1,
								},
							},
						},
					},
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-1",
						},
					},
					Status: velerov1api.RestoreStatus{
						Phase: velerov1api.RestorePhaseInProgress,
					},
				},
			},
			expectedCompleted:  0,
			expectedFailed:     0,
			expectedInProgress: 1,
			expectedUpdated:    true,
			expectError:        false,
			validateResults: func(t *testing.T, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				if vmfr.Status.PVCRestores[0].Restores[0].Phase != velerov1api.RestorePhaseInProgress {
					t.Errorf("Expected phase InProgress, got %s", vmfr.Status.PVCRestores[0].Restores[0].Phase)
				}
			},
		},
		{
			name: "multiple restores with mixed phases",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "pvc-uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:       "backup-1",
									VeleroRestoreName:      "restore-1",
									VeleroRestoreNamespace: "openshift-adp",
									State:                  string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:              &time1,
								},
								{
									VeleroBackupName:       "backup-2",
									VeleroRestoreName:      "restore-2",
									VeleroRestoreNamespace: "openshift-adp",
									State:                  string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:              &time1,
								},
								{
									VeleroBackupName:       "backup-3",
									VeleroRestoreName:      "restore-3",
									VeleroRestoreNamespace: "openshift-adp",
									State:                  string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:              &time1,
								},
							},
						},
					},
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-1",
						},
					},
					Status: velerov1api.RestoreStatus{
						Phase: velerov1api.RestorePhaseCompleted,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-2",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-2",
						},
					},
					Status: velerov1api.RestoreStatus{
						Phase: velerov1api.RestorePhaseFailed,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-3",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-3",
						},
					},
					Status: velerov1api.RestoreStatus{
						Phase: velerov1api.RestorePhaseInProgress,
					},
				},
			},
			expectedCompleted:  1,
			expectedFailed:     1,
			expectedInProgress: 1,
			expectedUpdated:    true,
			expectError:        false,
			validateResults: func(t *testing.T, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				if vmfr.Status.PVCRestores[0].Restores[0].Phase != velerov1api.RestorePhaseCompleted {
					t.Errorf("Expected restore-1 phase Completed, got %s", vmfr.Status.PVCRestores[0].Restores[0].Phase)
				}
				if vmfr.Status.PVCRestores[0].Restores[1].Phase != velerov1api.RestorePhaseFailed {
					t.Errorf("Expected restore-2 phase Failed, got %s", vmfr.Status.PVCRestores[0].Restores[1].Phase)
				}
				if vmfr.Status.PVCRestores[0].Restores[2].Phase != velerov1api.RestorePhaseInProgress {
					t.Errorf("Expected restore-3 phase InProgress, got %s", vmfr.Status.PVCRestores[0].Restores[2].Phase)
				}
			},
		},
		{
			name: "skips synthetic PVC entries",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      constant.BackupLevelFailurePVCName, // Synthetic entry
								PVCNamespace: "vm-ns",
								PVCUID:       "synthetic-uid",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName: "backup-1",
									State:            string(oadptypes.BackupDiscoveryStateBackupDeleted),
									Timestamp:        &time1,
								},
							},
						},
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "pvc-uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:       "backup-2",
									VeleroRestoreName:      "restore-2",
									VeleroRestoreNamespace: "openshift-adp",
									State:                  string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:              &time1,
								},
							},
						},
					},
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-2",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-2",
						},
					},
					Status: velerov1api.RestoreStatus{
						Phase: velerov1api.RestorePhaseCompleted,
					},
				},
			},
			expectedCompleted:  1,
			expectedFailed:     0,
			expectedInProgress: 0,
			expectedUpdated:    true,
			expectError:        false,
			validateResults: func(t *testing.T, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				// Synthetic entry should not be updated
				if vmfr.Status.PVCRestores[0].PVCName != constant.BackupLevelFailurePVCName {
					t.Error("Expected first entry to be synthetic")
				}
				// Real PVC should be updated
				if vmfr.Status.PVCRestores[1].Restores[0].Phase != velerov1api.RestorePhaseCompleted {
					t.Errorf("Expected real PVC phase Completed, got %s", vmfr.Status.PVCRestores[1].Restores[0].Phase)
				}
			},
		},
		{
			name: "populates restore metadata if missing",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "pvc-uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName: "backup-1",
									// Missing VeleroRestoreName and VeleroRestoreNamespace
									State:     string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp: &time1,
								},
							},
						},
					},
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-1",
						},
					},
					Status: velerov1api.RestoreStatus{
						Phase: velerov1api.RestorePhaseCompleted,
					},
				},
			},
			expectedCompleted:  1,
			expectedFailed:     0,
			expectedInProgress: 0,
			expectedUpdated:    true,
			expectError:        false,
			validateResults: func(t *testing.T, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				if vmfr.Status.PVCRestores[0].Restores[0].VeleroRestoreName != "restore-1" {
					t.Errorf("Expected VeleroRestoreName to be populated with 'restore-1', got '%s'", vmfr.Status.PVCRestores[0].Restores[0].VeleroRestoreName)
				}
				if vmfr.Status.PVCRestores[0].Restores[0].VeleroRestoreNamespace != "openshift-adp" {
					t.Errorf("Expected VeleroRestoreNamespace to be 'openshift-adp', got '%s'", vmfr.Status.PVCRestores[0].Restores[0].VeleroRestoreNamespace)
				}
				if vmfr.Status.PVCRestores[0].Restores[0].Phase != velerov1api.RestorePhaseCompleted {
					t.Errorf("Expected phase Completed, got %s", vmfr.Status.PVCRestores[0].Restores[0].Phase)
				}
			},
		},
		{
			name: "finalizing partially failed restore treated as completed",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "pvc-uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:       "backup-1",
									VeleroRestoreName:      "restore-1",
									VeleroRestoreNamespace: "openshift-adp",
									State:                  string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:              &time1,
								},
							},
						},
					},
				},
			},
			existingRestores: []*velerov1api.Restore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: "openshift-adp",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-1",
						},
					},
					Status: velerov1api.RestoreStatus{
						Phase: velerov1api.RestorePhaseFinalizingPartiallyFailed,
					},
				},
			},
			expectedCompleted:  1,
			expectedFailed:     0,
			expectedInProgress: 0,
			expectedUpdated:    true,
			expectError:        false,
			validateResults: func(t *testing.T, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				// FinalizingPartiallyFailed should be normalized to Completed
				if vmfr.Status.PVCRestores[0].Restores[0].Phase != velerov1api.RestorePhaseCompleted {
					t.Errorf("Expected phase Completed (normalized from FinalizingPartiallyFailed), got %s", vmfr.Status.PVCRestores[0].Restores[0].Phase)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := []client.Object{tt.vmfr}
			for _, restore := range tt.existingRestores {
				objects = append(objects, restore)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        fakeClient,
				APIReader:     fakeClient,
				Scheme:        scheme,
				OADPNamespace: "openshift-adp",
			}

			completed, failed, inProgress, statusUpdated, err := reconciler.monitorVeleroRestores(ctx, zap.New(), tt.vmfr)

			if tt.expectError {
				if err == nil {
					t.Errorf("Expected error containing '%s', got nil", tt.errorContains)
				} else if tt.errorContains != "" && !contains(err.Error(), tt.errorContains) {
					t.Errorf("Expected error containing '%s', got '%s'", tt.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error, got %v", err)
				}
			}

			if completed != tt.expectedCompleted {
				t.Errorf("Expected completed=%d, got %d", tt.expectedCompleted, completed)
			}
			if failed != tt.expectedFailed {
				t.Errorf("Expected failed=%d, got %d", tt.expectedFailed, failed)
			}
			if inProgress != tt.expectedInProgress {
				t.Errorf("Expected inProgress=%d, got %d", tt.expectedInProgress, inProgress)
			}
			if statusUpdated != tt.expectedUpdated {
				t.Errorf("Expected statusUpdated=%v, got %v", tt.expectedUpdated, statusUpdated)
			}

			if tt.validateResults != nil {
				tt.validateResults(t, tt.vmfr)
			}
		})
	}
}

func TestValidateRestoredPVCs(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = velerov1api.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	ctx := context.Background()

	time1 := metav1.NewTime(time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC))

	tests := []struct {
		name           string
		vmfr           *oadpv1alpha1.VirtualMachineFileRestore
		existingPVCs   []*corev1.PersistentVolumeClaim
		expectAllValid bool
		expectError    bool
		errorContains  string
	}{
		{
			name: "error when restore namespace is empty",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "", // Empty namespace
				},
			},
			expectAllValid: false,
			expectError:    true,
			errorContains:  "restore namespace not found in status",
		},
		{
			name: "error when no completed PVC restores found",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName: "backup-1",
									Phase:            velerov1api.RestorePhaseFailed, // Not completed
									State:            string(oadptypes.BackupDiscoveryStateAvailable),
								},
							},
						},
					},
				},
			},
			expectAllValid: false,
			expectError:    true,
			errorContains:  "no completed PVC restores found",
		},
		{
			name: "all PVCs in Pending state are valid",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:  "backup-1",
									VeleroRestoreName: "restore-1",
									Phase:             velerov1api.RestorePhaseCompleted,
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:         &time1,
								},
							},
						},
					},
				},
			},
			existingPVCs: []*corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restored-pvc-1",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "restore-1",
							constant.VMFROriginalPVCNameAnnotation: "pvc-1",
						},
					},
					Status: corev1.PersistentVolumeClaimStatus{
						Phase: corev1.ClaimPending,
					},
				},
			},
			expectAllValid: true,
			expectError:    false,
		},
		{
			name: "all PVCs in Bound state are valid",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:  "backup-1",
									VeleroRestoreName: "restore-1",
									Phase:             velerov1api.RestorePhaseCompleted,
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:         &time1,
								},
							},
						},
					},
				},
			},
			existingPVCs: []*corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restored-pvc-1",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "restore-1",
							constant.VMFROriginalPVCNameAnnotation: "pvc-1",
						},
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						VolumeName: "pv-1",
					},
					Status: corev1.PersistentVolumeClaimStatus{
						Phase: corev1.ClaimBound,
					},
				},
			},
			expectAllValid: true,
			expectError:    false,
		},
		{
			name: "PVC in Lost state returns error",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:  "backup-1",
									VeleroRestoreName: "restore-1",
									Phase:             velerov1api.RestorePhaseCompleted,
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:         &time1,
								},
							},
						},
					},
				},
			},
			existingPVCs: []*corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restored-pvc-1",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "restore-1",
							constant.VMFROriginalPVCNameAnnotation: "pvc-1",
						},
					},
					Status: corev1.PersistentVolumeClaimStatus{
						Phase: corev1.ClaimLost,
					},
				},
			},
			expectAllValid: false,
			expectError:    true,
			errorContains:  "PVC pvc-1 is in Lost state",
		},
		{
			name: "PVC not yet created returns allValid false",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:  "backup-1",
									VeleroRestoreName: "restore-1",
									Phase:             velerov1api.RestorePhaseCompleted,
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:         &time1,
								},
							},
						},
					},
				},
			},
			existingPVCs:   []*corev1.PersistentVolumeClaim{}, // No PVCs exist
			expectAllValid: false,
			expectError:    false, // Not an error, just not all valid yet
		},
		{
			name: "multiple PVCs all valid",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:  "backup-1",
									VeleroRestoreName: "restore-1",
									Phase:             velerov1api.RestorePhaseCompleted,
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:         &time1,
								},
							},
						},
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-2",
								PVCNamespace: "vm-ns",
								PVCUID:       "uid-2",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:  "backup-1",
									VeleroRestoreName: "restore-1",
									Phase:             velerov1api.RestorePhaseCompleted,
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:         &time1,
								},
							},
						},
					},
				},
			},
			existingPVCs: []*corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restored-pvc-1",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "restore-1",
							constant.VMFROriginalPVCNameAnnotation: "pvc-1",
						},
					},
					Status: corev1.PersistentVolumeClaimStatus{
						Phase: corev1.ClaimPending,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restored-pvc-2",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "restore-1",
							constant.VMFROriginalPVCNameAnnotation: "pvc-2",
						},
					},
					Status: corev1.PersistentVolumeClaimStatus{
						Phase: corev1.ClaimBound,
					},
				},
			},
			expectAllValid: true,
			expectError:    false,
		},
		{
			name: "skips synthetic PVC entries",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      constant.BackupLevelFailurePVCName, // Synthetic entry
								PVCNamespace: "vm-ns",
								PVCUID:       "synthetic-uid",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName: "failed-backup",
									State:            string(oadptypes.BackupDiscoveryStateBackupDeleted),
									Timestamp:        &time1,
								},
							},
						},
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:  "backup-1",
									VeleroRestoreName: "restore-1",
									Phase:             velerov1api.RestorePhaseCompleted,
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:         &time1,
								},
							},
						},
					},
				},
			},
			existingPVCs: []*corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restored-pvc-1",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "restore-1",
							constant.VMFROriginalPVCNameAnnotation: "pvc-1",
						},
					},
					Status: corev1.PersistentVolumeClaimStatus{
						Phase: corev1.ClaimBound,
					},
				},
			},
			expectAllValid: true,
			expectError:    false,
		},
		{
			name: "mixed PVC states - some pending, some bound",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:  "backup-1",
									VeleroRestoreName: "restore-1",
									Phase:             velerov1api.RestorePhaseCompleted,
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:         &time1,
								},
							},
						},
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-2",
								PVCNamespace: "vm-ns",
								PVCUID:       "uid-2",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:  "backup-1",
									VeleroRestoreName: "restore-1",
									Phase:             velerov1api.RestorePhaseCompleted,
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:         &time1,
								},
							},
						},
					},
				},
			},
			existingPVCs: []*corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restored-pvc-1",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "restore-1",
							constant.VMFROriginalPVCNameAnnotation: "pvc-1",
						},
					},
					Status: corev1.PersistentVolumeClaimStatus{
						Phase: corev1.ClaimPending,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restored-pvc-2",
						Namespace: "restore-ns",
						Labels: map[string]string{
							"velero.io/restore-name":               "restore-1",
							constant.VMFROriginalPVCNameAnnotation: "pvc-2",
						},
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						VolumeName: "pv-2",
					},
					Status: corev1.PersistentVolumeClaimStatus{
						Phase: corev1.ClaimBound,
					},
				},
			},
			expectAllValid: true,
			expectError:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := []client.Object{tt.vmfr}
			for _, pvc := range tt.existingPVCs {
				objects = append(objects, pvc)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        fakeClient,
				APIReader:     fakeClient,
				Scheme:        scheme,
				OADPNamespace: "openshift-adp",
			}

			allValid, err := reconciler.validateRestoredPVCs(ctx, zap.New(), tt.vmfr)

			if tt.expectError {
				if err == nil {
					t.Errorf("Expected error containing '%s', got nil", tt.errorContains)
				} else if tt.errorContains != "" && !contains(err.Error(), tt.errorContains) {
					t.Errorf("Expected error containing '%s', got '%s'", tt.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error, got %v", err)
				}
			}

			if allValid != tt.expectAllValid {
				t.Errorf("Expected allValid=%v, got %v", tt.expectAllValid, allValid)
			}
		})
	}
}

func TestCreateVeleroRestores(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = velerov1api.AddToScheme(scheme)
	ctx := context.Background()

	time1 := metav1.NewTime(time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC))

	tests := []struct {
		name            string
		vmfr            *oadpv1alpha1.VirtualMachineFileRestore
		existingObjs    []client.Object
		expectError     bool
		errorContains   string
		validateResults func(t *testing.T, client client.Client, vmfr *oadpv1alpha1.VirtualMachineFileRestore)
	}{
		{
			name: "error when restore namespace is empty",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "vmfr-uid-1",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "", // Empty namespace
				},
			},
			expectError:   true,
			errorContains: "restore namespace not found in status",
		},
		{
			name: "error when discovery resource not found",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "vmfr-uid-1",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "nonexistent-discovery",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			existingObjs:  []client.Object{},
			expectError:   true,
			errorContains: "failed to get discovery resource",
		},
		{
			name: "error when no available backups found",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "vmfr-uid-1",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "test-ns",
								PVCUID:       "pvc-uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName: "backup-1",
									State:            string(oadptypes.BackupDiscoveryStateBackupDeleted), // Not available
									Timestamp:        &time1,
								},
							},
						},
					},
				},
			},
			existingObjs: []client.Object{
				&oadpv1alpha1.VirtualMachineBackupsDiscovery{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-discovery",
						Namespace: "test-ns",
					},
					Spec: oadpv1alpha1.VirtualMachineBackupsDiscoverySpec{
						VirtualMachineName:      "test-vm",
						VirtualMachineNamespace: "vm-ns",
					},
				},
			},
			expectError:   true,
			errorContains: "no available backups found to restore",
		},
		{
			name: "successfully creates single Velero Restore for single backup",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "vmfr-uid-1",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "pvc-uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName: "backup-1",
									State:            string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:        &time1,
								},
							},
						},
					},
				},
			},
			existingObjs: []client.Object{
				&oadpv1alpha1.VirtualMachineBackupsDiscovery{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-discovery",
						Namespace: "test-ns",
					},
					Spec: oadpv1alpha1.VirtualMachineBackupsDiscoverySpec{
						VirtualMachineName:      "test-vm",
						VirtualMachineNamespace: "vm-ns",
					},
				},
			},
			expectError: false,
			validateResults: func(t *testing.T, c client.Client, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				// Verify Velero Restore was created
				restoreList := &velerov1api.RestoreList{}
				err := c.List(ctx, restoreList, client.InNamespace("openshift-adp"))
				if err != nil {
					t.Fatalf("Failed to list Velero Restores: %v", err)
				}
				if len(restoreList.Items) != 1 {
					t.Errorf("Expected 1 Velero Restore, got %d", len(restoreList.Items))
				}

				restore := restoreList.Items[0]
				if restore.Spec.BackupName != "backup-1" {
					t.Errorf("Expected backup name 'backup-1', got '%s'", restore.Spec.BackupName)
				}
				if restore.Labels[constant.VMFROriginUUIDLabel] != "vmfr-uid-1" {
					t.Errorf("Expected VMFR UID label 'vmfr-uid-1', got '%s'", restore.Labels[constant.VMFROriginUUIDLabel])
				}
				if restore.Spec.NamespaceMapping["vm-ns"] != "restore-ns" {
					t.Errorf("Expected namespace mapping vm-ns->restore-ns")
				}

				// Verify label selector has PVC UID
				if len(restore.Spec.LabelSelector.MatchExpressions) != 1 {
					t.Errorf("Expected 1 match expression, got %d", len(restore.Spec.LabelSelector.MatchExpressions))
				} else {
					expr := restore.Spec.LabelSelector.MatchExpressions[0]
					if expr.Key != constant.PVCUIDLabel {
						t.Errorf("Expected key '%s', got '%s'", constant.PVCUIDLabel, expr.Key)
					}
					if len(expr.Values) != 1 || expr.Values[0] != "pvc-uid-1" {
						t.Errorf("Expected PVC UID 'pvc-uid-1' in values")
					}
				}

				// Verify VMFR status was updated
				updated := &oadpv1alpha1.VirtualMachineFileRestore{}
				err = c.Get(ctx, types.NamespacedName{Name: "test-vmfr", Namespace: "test-ns"}, updated)
				if err != nil {
					t.Fatalf("Failed to get updated VMFR: %v", err)
				}
				if len(updated.Status.PVCRestores) != 1 {
					t.Fatalf("Expected 1 PVCRestore in status")
				}
				if updated.Status.PVCRestores[0].Restores[0].VeleroRestoreName == "" {
					t.Error("Expected VeleroRestoreName to be set in status")
				}
			},
		},
		{
			name: "creates multiple Velero Restores for multiple backups",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "vmfr-uid-1",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "pvc-uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName: "backup-1",
									State:            string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:        &time1,
								},
								{
									VeleroBackupName: "backup-2",
									State:            string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:        &time1,
								},
							},
						},
					},
				},
			},
			existingObjs: []client.Object{
				&oadpv1alpha1.VirtualMachineBackupsDiscovery{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-discovery",
						Namespace: "test-ns",
					},
					Spec: oadpv1alpha1.VirtualMachineBackupsDiscoverySpec{
						VirtualMachineName:      "test-vm",
						VirtualMachineNamespace: "vm-ns",
					},
				},
			},
			expectError: false,
			validateResults: func(t *testing.T, c client.Client, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				restoreList := &velerov1api.RestoreList{}
				err := c.List(ctx, restoreList, client.InNamespace("openshift-adp"))
				if err != nil {
					t.Fatalf("Failed to list Velero Restores: %v", err)
				}
				if len(restoreList.Items) != 2 {
					t.Errorf("Expected 2 Velero Restores, got %d", len(restoreList.Items))
				}
			},
		},
		{
			name: "skips synthetic PVC entries",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "vmfr-uid-1",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      constant.BackupLevelFailurePVCName, // Synthetic entry
								PVCNamespace: "vm-ns",
								PVCUID:       "synthetic-uid",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName: "failed-backup",
									State:            string(oadptypes.BackupDiscoveryStateBackupDeleted),
									Timestamp:        &time1,
								},
							},
						},
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCName:      "pvc-1",
								PVCNamespace: "vm-ns",
								PVCUID:       "pvc-uid-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName: "backup-1",
									State:            string(oadptypes.BackupDiscoveryStateAvailable),
									Timestamp:        &time1,
								},
							},
						},
					},
				},
			},
			existingObjs: []client.Object{
				&oadpv1alpha1.VirtualMachineBackupsDiscovery{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-discovery",
						Namespace: "test-ns",
					},
					Spec: oadpv1alpha1.VirtualMachineBackupsDiscoverySpec{
						VirtualMachineName:      "test-vm",
						VirtualMachineNamespace: "vm-ns",
					},
				},
			},
			expectError: false,
			validateResults: func(t *testing.T, c client.Client, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				restoreList := &velerov1api.RestoreList{}
				err := c.List(ctx, restoreList, client.InNamespace("openshift-adp"))
				if err != nil {
					t.Fatalf("Failed to list Velero Restores: %v", err)
				}
				// Should only create restore for pvc-1, not for synthetic entry
				if len(restoreList.Items) != 1 {
					t.Errorf("Expected 1 Velero Restore (synthetic skipped), got %d", len(restoreList.Items))
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := tt.existingObjs
			if tt.vmfr != nil {
				objects = append(objects, tt.vmfr)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
				Build()

			reconciler := &VirtualMachineFileRestoreReconciler{
				Client:        fakeClient,
				APIReader:     fakeClient,
				Scheme:        scheme,
				OADPNamespace: "openshift-adp",
			}

			err := reconciler.createVeleroRestores(ctx, zap.New(), tt.vmfr)

			if tt.expectError {
				if err == nil {
					t.Errorf("Expected error containing '%s', got nil", tt.errorContains)
				} else if tt.errorContains != "" && !contains(err.Error(), tt.errorContains) {
					t.Errorf("Expected error containing '%s', got '%s'", tt.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error, got %v", err)
				}
				if tt.validateResults != nil {
					tt.validateResults(t, fakeClient, tt.vmfr)
				}
			}
		})
	}
}
func TestEnsureCredentials(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	ctx := context.Background()

	// Valid SSH public key for testing
	validSSHPublicKey := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example.com"

	tests := []struct {
		name            string
		vmfr            *oadpv1alpha1.VirtualMachineFileRestore
		existingObjs    []client.Object
		expectError     bool
		errorContains   string
		validateResults func(t *testing.T, c client.Client, vmfr *oadpv1alpha1.VirtualMachineFileRestore)
	}{
		{
			name: "error when restore namespace is empty",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "openshift-adp",
					UID:       types.UID("test-uid-123"),
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					FileAccess: &oadpv1alpha1.FileAccessSpec{
						SSH: &oadpv1alpha1.SSHAccessSpec{},
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "", // Empty restore namespace
				},
			},
			expectError:   true,
			errorContains: "restore namespace not found in status",
		},
		{
			name: "error when no file access methods configured",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "openshift-adp",
					UID:       types.UID("test-uid-123"),
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					FileAccess: nil, // No file access configured
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			expectError:   true,
			errorContains: "at least one of SSH or FileBrowser must be specified",
		},
		{
			name: "SSH with generated credentials when no CredentialsSecretRef",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "openshift-adp",
					UID:       types.UID("test-uid-123"),
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					FileAccess: &oadpv1alpha1.FileAccessSpec{
						SSH: &oadpv1alpha1.SSHAccessSpec{
							// No CredentialsSecretRef, no PublicKey - should generate
						},
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			existingObjs: []client.Object{
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{Name: "restore-ns"},
				},
			},
			expectError: false,
			validateResults: func(t *testing.T, c client.Client, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				// List SSH secrets in restore namespace
				secretList := &corev1.SecretList{}
				listOpts := []client.ListOption{
					client.InNamespace("restore-ns"),
					client.MatchingLabels{
						constant.VMFROriginUUIDLabel: string(vmfr.UID),
						constant.CredentialTypeLabel: constant.CredentialTypeSSH,
					},
				}
				if err := c.List(ctx, secretList, listOpts...); err != nil {
					t.Errorf("Failed to list secrets: %v", err)
					return
				}
				if len(secretList.Items) != 1 {
					t.Errorf("Expected 1 generated SSH secret, found %d", len(secretList.Items))
					return
				}
				generatedSecret := &secretList.Items[0]

				// Verify it has all required fields
				// Note: fake client stores StringData as-is, doesn't convert to Data like real API
				hasAuthorizedKeys := len(generatedSecret.Data["authorized_keys"]) > 0 || generatedSecret.StringData["authorized_keys"] != ""
				hasPrivateKey := len(generatedSecret.Data["privateKey"]) > 0 || generatedSecret.StringData["privateKey"] != ""
				hasUsername := len(generatedSecret.Data["username"]) > 0 || generatedSecret.StringData["username"] != ""

				if !hasAuthorizedKeys {
					t.Error("Generated secret missing authorized_keys")
				}
				if !hasPrivateKey {
					t.Error("Generated secret missing privateKey")
				}
				if !hasUsername {
					t.Error("Generated secret missing username")
				}
			},
		},
		{
			name: "FileBrowser with generated credentials",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "openshift-adp",
					UID:       types.UID("test-uid-456"),
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					FileAccess: &oadpv1alpha1.FileAccessSpec{
						FileBrowser: &oadpv1alpha1.FileBrowserAccessSpec{
							// No CredentialsSecretRef - should generate
						},
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			existingObjs: []client.Object{
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{Name: "restore-ns"},
				},
			},
			expectError: false,
			validateResults: func(t *testing.T, c client.Client, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				secretList := &corev1.SecretList{}
				listOpts := []client.ListOption{
					client.InNamespace("restore-ns"),
					client.MatchingLabels{
						constant.VMFROriginUUIDLabel: string(vmfr.UID),
						constant.CredentialTypeLabel: constant.CredentialTypeFileBrowser,
					},
				}
				if err := c.List(ctx, secretList, listOpts...); err != nil {
					t.Errorf("Failed to list secrets: %v", err)
					return
				}
				if len(secretList.Items) != 1 {
					t.Errorf("Expected 1 generated FileBrowser secret, found %d", len(secretList.Items))
					return
				}
				generatedSecret := &secretList.Items[0]

				// Verify it has required fields
				hasPassword := len(generatedSecret.Data["password"]) > 0 || generatedSecret.StringData["password"] != ""
				hasUsername := len(generatedSecret.Data["username"]) > 0 || generatedSecret.StringData["username"] != ""

				if !hasPassword {
					t.Error("Generated secret missing password")
				}
				if !hasUsername {
					t.Error("Generated secret missing username")
				}
			},
		},
		{
			name: "SSH with inline publicKey",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "openshift-adp",
					UID:       types.UID("test-uid-789"),
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					FileAccess: &oadpv1alpha1.FileAccessSpec{
						SSH: &oadpv1alpha1.SSHAccessSpec{
							Username:  "testuser",
							PublicKey: validSSHPublicKey,
						},
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			existingObjs: []client.Object{
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{Name: "restore-ns"},
				},
			},
			expectError: false,
			validateResults: func(t *testing.T, c client.Client, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				secretList := &corev1.SecretList{}
				listOpts := []client.ListOption{
					client.InNamespace("restore-ns"),
					client.MatchingLabels{
						constant.VMFROriginUUIDLabel: string(vmfr.UID),
						constant.CredentialTypeLabel: constant.CredentialTypeSSH,
					},
				}
				if err := c.List(ctx, secretList, listOpts...); err != nil {
					t.Errorf("Failed to list secrets: %v", err)
					return
				}
				if len(secretList.Items) != 1 {
					t.Errorf("Expected 1 SSH secret, found %d", len(secretList.Items))
					return
				}
				inlineSecret := &secretList.Items[0]

				// Check both Data and StringData for authorized_keys
				authorizedKeys := string(inlineSecret.Data["authorized_keys"])
				if authorizedKeys == "" {
					authorizedKeys = inlineSecret.StringData["authorized_keys"]
				}
				if authorizedKeys != validSSHPublicKey {
					t.Errorf("Inline secret has incorrect authorized_keys: got %q, want %q", authorizedKeys, validSSHPublicKey)
				}
			},
		},
		{
			name: "SSH with invalid inline publicKey",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "openshift-adp",
					UID:       types.UID("test-uid-bad"),
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					FileAccess: &oadpv1alpha1.FileAccessSpec{
						SSH: &oadpv1alpha1.SSHAccessSpec{
							PublicKey: "invalid-ssh-key-format",
						},
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			existingObjs: []client.Object{
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{Name: "restore-ns"},
				},
			},
			expectError:   true,
			errorContains: "inline SSH publicKey validation failed",
		},
		{
			name: "SSH with CredentialsSecretRef in same namespace",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "openshift-adp",
					UID:       types.UID("test-uid-ref1"),
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					FileAccess: &oadpv1alpha1.FileAccessSpec{
						SSH: &oadpv1alpha1.SSHAccessSpec{
							CredentialsSecretRef: &oadpv1alpha1.SecretReference{
								Name:      "ssh-secret",
								Namespace: "restore-ns",
							},
						},
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			existingObjs: []client.Object{
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{Name: "restore-ns"},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "ssh-secret",
						Namespace: "restore-ns",
					},
					Data: map[string][]byte{
						"authorized_keys": []byte(validSSHPublicKey),
						"username":        []byte("testuser"),
					},
				},
			},
			expectError: false,
			validateResults: func(t *testing.T, c client.Client, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				// Secret should exist and be used directly (not copied)
				secret := &corev1.Secret{}
				err := c.Get(ctx, types.NamespacedName{Name: "ssh-secret", Namespace: "restore-ns"}, secret)
				if err != nil {
					t.Errorf("Expected secret ssh-secret to exist in restore-ns: %v", err)
				}
			},
		},
		{
			name: "SSH with CredentialsSecretRef in different namespace",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "openshift-adp",
					UID:       types.UID("test-uid-ref2"),
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					FileAccess: &oadpv1alpha1.FileAccessSpec{
						SSH: &oadpv1alpha1.SSHAccessSpec{
							CredentialsSecretRef: &oadpv1alpha1.SecretReference{
								Name:      "ssh-secret",
								Namespace: "source-ns",
							},
						},
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			existingObjs: []client.Object{
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{Name: "restore-ns"},
				},
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{Name: "source-ns"},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "ssh-secret",
						Namespace: "source-ns",
					},
					Data: map[string][]byte{
						"authorized_keys": []byte(validSSHPublicKey),
						"username":        []byte("testuser"),
					},
				},
			},
			expectError: false,
			validateResults: func(t *testing.T, c client.Client, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				// Secret should be copied to restore-ns
				secretList := &corev1.SecretList{}
				listOpts := []client.ListOption{
					client.InNamespace("restore-ns"),
					client.MatchingLabels{
						constant.VMFROriginUUIDLabel: string(vmfr.UID),
						constant.CredentialTypeLabel: constant.CredentialTypeSSH,
					},
				}
				if err := c.List(ctx, secretList, listOpts...); err != nil {
					t.Errorf("Failed to list secrets: %v", err)
					return
				}
				if len(secretList.Items) != 1 {
					t.Errorf("Expected 1 copied SSH secret in restore-ns, found %d", len(secretList.Items))
				}
			},
		},
		{
			name: "SSH with missing CredentialsSecretRef",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "openshift-adp",
					UID:       types.UID("test-uid-missing"),
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					FileAccess: &oadpv1alpha1.FileAccessSpec{
						SSH: &oadpv1alpha1.SSHAccessSpec{
							CredentialsSecretRef: &oadpv1alpha1.SecretReference{
								Name:      "missing-secret",
								Namespace: "restore-ns",
							},
						},
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
				},
			},
			existingObjs: []client.Object{
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{Name: "restore-ns"},
				},
			},
			expectError:   true,
			errorContains: "not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.existingObjs...).Build()
			r := &VirtualMachineFileRestoreReconciler{
				Client:        c,
				Scheme:        scheme,
				OADPNamespace: "openshift-adp",
			}
			logger := zap.New(zap.UseDevMode(true))

			err := r.ensureCredentials(ctx, logger, tt.vmfr)

			if tt.expectError {
				if err == nil {
					t.Error("Expected error but got none")
					return
				}
				if tt.errorContains != "" && !contains(err.Error(), tt.errorContains) {
					t.Errorf("Expected error to contain %q, got %q", tt.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error, got %v", err)
					return
				}
				if tt.validateResults != nil {
					tt.validateResults(t, c, tt.vmfr)
				}
			}
		})
	}
}

// Helper function to verify a specific condition exists and matches expected values
func verifyCondition(t *testing.T, conditions []metav1.Condition, condType string, expectedStatus metav1.ConditionStatus, expectedReason string, expectedMessage string) {
	t.Helper()
	cond := meta.FindStatusCondition(conditions, condType)
	if cond == nil {
		t.Errorf("%s condition not found", condType)
		return
	}
	if cond.Status != expectedStatus {
		t.Errorf("Expected %s status %s, got %s", condType, expectedStatus, cond.Status)
	}
	if cond.Reason != expectedReason {
		t.Errorf("Expected %s reason %s, got %s", condType, expectedReason, cond.Reason)
	}
	if expectedMessage != "" && cond.Message != expectedMessage {
		t.Errorf("Expected %s message '%s', got '%s'", condType, expectedMessage, cond.Message)
	}
}

func TestFailPartialValidation(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	ctx := context.Background()

	tests := []struct {
		name           string
		vmfr           *oadpv1alpha1.VirtualMachineFileRestore
		reason         string
		message        string
		validateStatus func(t *testing.T, vmfr *oadpv1alpha1.VirtualMachineFileRestore)
		expectError    bool
		errorContains  string
	}{
		{
			name: "sets all conditions and phase correctly",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "default",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
				},
			},
			reason:        "PartialAvailability",
			message:       testValidationFailureMessage,
			expectError:   true,
			errorContains: "partial validation failed: " + testValidationFailureMessage,
			validateStatus: func(t *testing.T, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				// Verify phase is set to PartiallyFailed
				if vmfr.Status.Phase != oadpv1alpha1.VirtualMachineFileRestorePhasePartiallyFailed {
					t.Errorf("Expected phase PartiallyFailed, got %s", vmfr.Status.Phase)
				}

				// Verify all 4 conditions are set
				if len(vmfr.Status.Conditions) != 4 {
					t.Errorf("Expected 4 conditions, got %d", len(vmfr.Status.Conditions))
				}

				// Verify all conditions using helper
				verifyCondition(t, vmfr.Status.Conditions, oadptypes.ConditionTypeProgressing, metav1.ConditionFalse, oadptypes.ReasonPartialValidationFailed, testValidationFailureMessage)
				verifyCondition(t, vmfr.Status.Conditions, oadptypes.ConditionTypeAvailable, metav1.ConditionTrue, "PartialAvailability", "Some PVCs are available but not all backups succeeded")
				verifyCondition(t, vmfr.Status.Conditions, oadptypes.ConditionTypeDegraded, metav1.ConditionTrue, oadptypes.ReasonPartialFailure, testValidationFailureMessage)
				verifyCondition(t, vmfr.Status.Conditions, oadptypes.ConditionTypeReady, metav1.ConditionFalse, oadptypes.ReasonPartiallyFailed, testValidationFailureMessage)
			},
		},
		{
			name: "handles empty reason and message",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr-2",
					Namespace: "default",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
				},
			},
			reason:        "",
			message:       "",
			expectError:   true,
			errorContains: "partial validation failed",
			validateStatus: func(t *testing.T, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				// Verify phase is set
				if vmfr.Status.Phase != oadpv1alpha1.VirtualMachineFileRestorePhasePartiallyFailed {
					t.Errorf("Expected phase PartiallyFailed, got %s", vmfr.Status.Phase)
				}

				// Verify Available condition uses empty reason
				availableCond := meta.FindStatusCondition(vmfr.Status.Conditions, oadptypes.ConditionTypeAvailable)
				if availableCond == nil {
					t.Error("Available condition not found")
				} else {
					if availableCond.Reason != "" {
						t.Errorf("Expected empty Available reason, got %s", availableCond.Reason)
					}
				}

				// Verify other conditions use empty message
				progressingCond := meta.FindStatusCondition(vmfr.Status.Conditions, oadptypes.ConditionTypeProgressing)
				if progressingCond != nil && progressingCond.Message != "" {
					t.Errorf("Expected empty Progressing message, got %s", progressingCond.Message)
				}
			},
		},
		{
			name: "merges with existing conditions",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr-3",
					Namespace: "default",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase: oadpv1alpha1.VirtualMachineFileRestorePhaseInProgress,
					Conditions: []metav1.Condition{
						{
							Type:   "CustomCondition",
							Status: metav1.ConditionTrue,
							Reason: "Test",
						},
					},
				},
			},
			reason:        "TestReason",
			message:       "test message",
			expectError:   true,
			errorContains: "partial validation failed: test message",
			validateStatus: func(t *testing.T, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				// After patch, the 4 standard conditions should be present
				// plus the existing CustomCondition (merged, not replaced)
				if len(vmfr.Status.Conditions) < 4 {
					t.Errorf("Expected at least 4 conditions after patch, got %d", len(vmfr.Status.Conditions))
				}

				// Verify all 4 required conditions are present
				requiredTypes := []string{
					oadptypes.ConditionTypeProgressing,
					oadptypes.ConditionTypeAvailable,
					oadptypes.ConditionTypeDegraded,
					oadptypes.ConditionTypeReady,
				}
				for _, condType := range requiredTypes {
					if meta.FindStatusCondition(vmfr.Status.Conditions, condType) == nil {
						t.Errorf("Required condition %s not found", condType)
					}
				}
			},
		},
		{
			name: "error message format is correct",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr-4",
					Namespace: "default",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
				},
			},
			reason:        "ValidationError",
			message:       "backup discovery validation failed",
			expectError:   true,
			errorContains: "partial validation failed: backup discovery validation failed",
			validateStatus: func(t *testing.T, vmfr *oadpv1alpha1.VirtualMachineFileRestore) {
				// Just verify phase was set
				if vmfr.Status.Phase != oadpv1alpha1.VirtualMachineFileRestorePhasePartiallyFailed {
					t.Errorf("Expected phase PartiallyFailed, got %s", vmfr.Status.Phase)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create fake client with status subresource enabled
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tt.vmfr).
				WithStatusSubresource(tt.vmfr).
				Build()

			r := &VirtualMachineFileRestoreReconciler{
				Client: c,
				Scheme: scheme,
			}

			logger := zap.New(zap.UseDevMode(true))

			// Call failPartialValidation
			err := r.failPartialValidation(ctx, tt.vmfr, tt.reason, tt.message, logger)

			// Verify error expectation
			if tt.expectError {
				if err == nil {
					t.Error("Expected error but got none")
					return
				}
				if tt.errorContains != "" && !contains(err.Error(), tt.errorContains) {
					t.Errorf("Expected error to contain %q, got %q", tt.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error, got %v", err)
					return
				}
			}

			// Retrieve updated VMFR from client
			updatedVMFR := &oadpv1alpha1.VirtualMachineFileRestore{}
			if err := c.Get(ctx, types.NamespacedName{
				Name:      tt.vmfr.Name,
				Namespace: tt.vmfr.Namespace,
			}, updatedVMFR); err != nil {
				t.Fatalf("Failed to get updated VMFR: %v", err)
			}

			// Validate status changes
			if tt.validateStatus != nil {
				tt.validateStatus(t, updatedVMFR)
			}
		})
	}
}

func TestValidateDiscoveryBackups(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	ctx := context.Background()

	tests := []struct {
		name            string
		vmfr            *oadpv1alpha1.VirtualMachineFileRestore
		vmbd            *oadpv1alpha1.VirtualMachineBackupsDiscovery
		expectedBackups int
		expectError     bool
		errorContains   string
		expectedPhase   oadpv1alpha1.VirtualMachineFileRestorePhase
	}{
		{
			name: "no valid backups in discovery",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "default",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-discovery",
					Namespace: "default",
				},
				Status: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
					ValidBackups: []oadptypes.VeleroBackupInfo{}, // Empty
				},
			},
			expectError:   true,
			errorContains: "validation failed",
			expectedPhase: oadpv1alpha1.VirtualMachineFileRestorePhaseFailed,
		},
		{
			name: "returns all valid backups when no selection specified",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "default",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
					SelectedBackups:     []string{}, // Empty selection
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				Status: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
					ValidBackups: []oadptypes.VeleroBackupInfo{
						{Name: "backup-1", Namespace: testOADPNamespace},
						{Name: "backup-2", Namespace: testOADPNamespace},
						{Name: "backup-3", Namespace: testOADPNamespace},
					},
				},
			},
			expectedBackups: 3,
			expectError:     false,
		},
		{
			name: "returns only selected backups",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "default",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
					SelectedBackups:     []string{"backup-1", "backup-3"},
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				Status: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
					ValidBackups: []oadptypes.VeleroBackupInfo{
						{Name: "backup-1", Namespace: testOADPNamespace},
						{Name: "backup-2", Namespace: testOADPNamespace},
						{Name: "backup-3", Namespace: testOADPNamespace},
					},
				},
			},
			expectedBackups: 2,
			expectError:     false,
		},
		{
			name: "error when selected backups not found in discovery",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "default",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
					SelectedBackups:     []string{"nonexistent-backup"},
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				Status: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
					ValidBackups: []oadptypes.VeleroBackupInfo{
						{Name: "backup-1", Namespace: testOADPNamespace},
						{Name: "backup-2", Namespace: testOADPNamespace},
					},
				},
			},
			expectError:   true,
			errorContains: "validation failed",
			expectedPhase: oadpv1alpha1.VirtualMachineFileRestorePhaseFailed,
		},
		{
			name: "error when selected backups result in no matches",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "default",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
					SelectedBackups:     []string{"backup-x", "backup-y"},
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				Status: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
					ValidBackups: []oadptypes.VeleroBackupInfo{
						{Name: "backup-1", Namespace: testOADPNamespace},
						{Name: "backup-2", Namespace: testOADPNamespace},
					},
				},
			},
			expectError:   true,
			errorContains: "validation failed",
			expectedPhase: oadpv1alpha1.VirtualMachineFileRestorePhaseFailed,
		},
		{
			name: "handles single valid backup",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "default",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				Status: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
					ValidBackups: []oadptypes.VeleroBackupInfo{
						{Name: "backup-single", Namespace: testOADPNamespace},
					},
				},
			},
			expectedBackups: 1,
			expectError:     false,
		},
		{
			name: "partial selection with some invalid backups",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "default",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-discovery",
					SelectedBackups:     []string{"backup-1", "invalid-backup"},
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				Status: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
					ValidBackups: []oadptypes.VeleroBackupInfo{
						{Name: "backup-1", Namespace: testOADPNamespace},
						{Name: "backup-2", Namespace: testOADPNamespace},
					},
				},
			},
			expectError:   true,
			errorContains: "validation failed",
			expectedPhase: oadpv1alpha1.VirtualMachineFileRestorePhaseFailed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create fake client with status subresource enabled
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tt.vmfr).
				WithStatusSubresource(tt.vmfr).
				Build()

			r := &VirtualMachineFileRestoreReconciler{
				Client: c,
				Scheme: scheme,
			}

			logger := zap.New(zap.UseDevMode(true))

			// Call validateDiscoveryBackups
			backups, err := r.validateDiscoveryBackups(ctx, logger, tt.vmfr, tt.vmbd)

			// Verify error expectation
			if tt.expectError {
				if err == nil {
					t.Error("Expected error but got none")
					return
				}
				if tt.errorContains != "" && !contains(err.Error(), tt.errorContains) {
					t.Errorf("Expected error to contain %q, got %q", tt.errorContains, err.Error())
				}

				// Verify status was updated with failure phase
				updatedVMFR := &oadpv1alpha1.VirtualMachineFileRestore{}
				if err := c.Get(ctx, types.NamespacedName{
					Name:      tt.vmfr.Name,
					Namespace: tt.vmfr.Namespace,
				}, updatedVMFR); err != nil {
					t.Fatalf("Failed to get updated VMFR: %v", err)
				}

				if updatedVMFR.Status.Phase != tt.expectedPhase {
					t.Errorf("Expected phase %s, got %s", tt.expectedPhase, updatedVMFR.Status.Phase)
				}
			} else {
				if err != nil {
					t.Errorf("Expected no error, got %v", err)
					return
				}

				// Verify returned backups
				if len(backups) != tt.expectedBackups {
					t.Errorf("Expected %d backups, got %d", tt.expectedBackups, len(backups))
				}

				// Verify backups match what we expect
				if tt.expectedBackups > 0 && len(backups) > 0 {
					// For cases with selection, verify the right backups were returned
					if len(tt.vmfr.Spec.SelectedBackups) > 0 {
						selectedMap := make(map[string]bool)
						for _, name := range tt.vmfr.Spec.SelectedBackups {
							selectedMap[name] = true
						}
						for _, backup := range backups {
							if !selectedMap[backup.Name] {
								t.Errorf("Unexpected backup %s in results", backup.Name)
							}
						}
					}
				}
			}
		})
	}
}

func TestCheckVeleroRestoresAlreadyCreated(t *testing.T) {
	tests := []struct {
		name     string
		vmfr     *oadpv1alpha1.VirtualMachineFileRestore
		expected bool
	}{
		{
			name: "no PVC restores - returns true",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{},
				},
			},
			expected: true,
		},
		{
			name: "all available restores have VeleroRestoreName - returns true",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "uid-1",
								PVCName: "pvc-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									VeleroBackupName:  "backup-1",
									VeleroRestoreName: "restore-1",
								},
							},
						},
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "uid-2",
								PVCName: "pvc-2",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									VeleroBackupName:  "backup-2",
									VeleroRestoreName: "restore-2",
								},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "one available restore missing VeleroRestoreName - returns false",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "uid-1",
								PVCName: "pvc-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									VeleroBackupName:  "backup-1",
									VeleroRestoreName: "restore-1",
								},
							},
						},
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "uid-2",
								PVCName: "pvc-2",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									VeleroBackupName:  "backup-2",
									VeleroRestoreName: "", // Missing restore name
								},
							},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "skips synthetic backup-level failure entries",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "synthetic",
								PVCName: constant.BackupLevelFailurePVCName, // Synthetic entry
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									VeleroBackupName:  "backup-1",
									VeleroRestoreName: "", // Missing but should be skipped
								},
							},
						},
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "uid-1",
								PVCName: "pvc-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									VeleroBackupName:  "backup-2",
									VeleroRestoreName: "restore-2",
								},
							},
						},
					},
				},
			},
			expected: true, // Should skip synthetic entry and only check real PVCs
		},
		{
			name: "skips non-available states",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "uid-1",
								PVCName: "pvc-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									State:             string(oadptypes.BackupDiscoveryStateExtractionFailed),
									VeleroBackupName:  "backup-1",
									VeleroRestoreName: "", // Missing but state is Failed, should be skipped
								},
								{
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									VeleroBackupName:  "backup-2",
									VeleroRestoreName: "restore-2",
								},
							},
						},
					},
				},
			},
			expected: true, // Should skip failed state and only check available
		},
		{
			name: "multiple restores per PVC, one missing - returns false",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "uid-1",
								PVCName: "pvc-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									VeleroBackupName:  "backup-1",
									VeleroRestoreName: "restore-1",
								},
								{
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									VeleroBackupName:  "backup-2",
									VeleroRestoreName: "", // Missing
								},
							},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "empty VeleroRestoreName for first available restore - returns false",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "uid-1",
								PVCName: "pvc-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									VeleroBackupName:  "backup-1",
									VeleroRestoreName: "", // Missing
								},
							},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "mixed states, all available have restore names - returns true",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "uid-1",
								PVCName: "pvc-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									State:             string(oadptypes.BackupDiscoveryStateAvailable),
									VeleroBackupName:  "backup-1",
									VeleroRestoreName: "restore-1",
								},
								{
									State:             string(oadptypes.BackupDiscoveryStateExtractionFailed),
									VeleroBackupName:  "backup-2",
									VeleroRestoreName: "", // Missing but failed state
								},
								{
									State:             "InProgress",
									VeleroBackupName:  "backup-3",
									VeleroRestoreName: "", // Missing but in progress
								},
							},
						},
					},
				},
			},
			expected: true, // Only available state matters
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &VirtualMachineFileRestoreReconciler{}
			result := r.checkVeleroRestoresAlreadyCreated(tt.vmfr)

			if result != tt.expected {
				t.Errorf("Expected %v, got %v", tt.expected, result)
			}
		})
	}
}

func TestFindExistingVeleroRestore(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = veleroapiv2alpha1.AddToScheme(scheme)
	_ = velerov1api.AddToScheme(scheme)

	tests := []struct {
		name            string
		vmfr            *oadpv1alpha1.VirtualMachineFileRestore
		backupName      string
		existingObjects []client.Object
		expectedFound   bool
		expectError     bool
		errorContains   string
	}{
		{
			name: "successfully finds existing restore",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "default",
					UID:       "vmfr-uuid-123",
				},
			},
			backupName: "backup-1",
			existingObjects: []client.Object{
				&velerov1api.Restore{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: testOADPNamespace,
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "vmfr-uuid-123",
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-1",
						},
					},
				},
			},
			expectedFound: true,
			expectError:   false,
		},
		{
			name: "no restores exist",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "default",
					UID:       "vmfr-uuid-123",
				},
			},
			backupName:      "backup-1",
			existingObjects: []client.Object{},
			expectedFound:   false,
			expectError:     true,
			errorContains:   "no existing Velero Restore found",
		},
		{
			name: "restores exist but none match backup name",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "default",
					UID:       "vmfr-uuid-123",
				},
			},
			backupName: "backup-1",
			existingObjects: []client.Object{
				&velerov1api.Restore{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: testOADPNamespace,
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "vmfr-uuid-123",
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-2", // Different backup
						},
					},
				},
			},
			expectedFound: false,
			expectError:   true,
			errorContains: "no existing Velero Restore found",
		},
		{
			name: "multiple restores, one matches",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "default",
					UID:       "vmfr-uuid-123",
				},
			},
			backupName: "backup-2",
			existingObjects: []client.Object{
				&velerov1api.Restore{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: testOADPNamespace,
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "vmfr-uuid-123",
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-1",
						},
					},
				},
				&velerov1api.Restore{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-2",
						Namespace: testOADPNamespace,
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "vmfr-uuid-123",
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-2", // This one matches
						},
					},
				},
				&velerov1api.Restore{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-3",
						Namespace: testOADPNamespace,
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "vmfr-uuid-123",
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-3",
						},
					},
				},
			},
			expectedFound: true,
			expectError:   false,
		},
		{
			name: "restores with different VMFR UID are not returned",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "default",
					UID:       "vmfr-uuid-123",
				},
			},
			backupName: "backup-1",
			existingObjects: []client.Object{
				&velerov1api.Restore{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: testOADPNamespace,
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "different-vmfr-uuid", // Different VMFR
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-1",
						},
					},
				},
			},
			expectedFound: false,
			expectError:   true,
			errorContains: "no existing Velero Restore found",
		},
		{
			name: "restore with no backup name annotation is skipped",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "default",
					UID:       "vmfr-uuid-123",
				},
			},
			backupName: "backup-1",
			existingObjects: []client.Object{
				&velerov1api.Restore{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: testOADPNamespace,
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "vmfr-uuid-123",
						},
						// No backup name annotation
					},
				},
			},
			expectedFound: false,
			expectError:   true,
			errorContains: "no existing Velero Restore found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tt.existingObjects...).
				Build()

			r := &VirtualMachineFileRestoreReconciler{
				Client:        fakeClient,
				APIReader:     fakeClient,
				Scheme:        scheme,
				OADPNamespace: testOADPNamespace,
			}

			restore, err := r.findExistingVeleroRestore(context.TODO(), tt.backupName, tt.vmfr)

			if tt.expectError {
				if err == nil {
					t.Errorf("Expected error but got none")
				} else if tt.errorContains != "" && !contains(err.Error(), tt.errorContains) {
					t.Errorf("Expected error to contain %q, got %q", tt.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
			}

			if tt.expectedFound {
				if restore == nil {
					t.Errorf("Expected to find restore but got nil")
				} else {
					// Verify it's the correct restore
					if restore.Annotations[constant.BackupNameAnnotation] != tt.backupName {
						t.Errorf("Found restore has wrong backup name annotation: %q, expected %q",
							restore.Annotations[constant.BackupNameAnnotation], tt.backupName)
					}
					if restore.Labels[constant.VMFROriginUUIDLabel] != string(tt.vmfr.UID) {
						t.Errorf("Found restore has wrong VMFR UID label: %q, expected %q",
							restore.Labels[constant.VMFROriginUUIDLabel], string(tt.vmfr.UID))
					}
				}
			} else {
				if restore != nil {
					t.Errorf("Expected not to find restore but got: %+v", restore)
				}
			}
		})
	}
}

func TestMapVMBDToVMFR(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)

	tests := []struct {
		name            string
		vmbd            *oadpv1alpha1.VirtualMachineBackupsDiscovery
		existingVMFRs   []oadpv1alpha1.VirtualMachineFileRestore
		expectedResults int
	}{
		{
			name: "single VMFR references VMBD",
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmbd",
					Namespace: "default",
				},
			},
			existingVMFRs: []oadpv1alpha1.VirtualMachineFileRestore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "vmfr-1",
						Namespace: "default",
					},
					Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
						BackupsDiscoveryRef: "test-vmbd",
					},
				},
			},
			expectedResults: 1,
		},
		{
			name: "multiple VMFRs reference same VMBD",
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmbd",
					Namespace: "default",
				},
			},
			existingVMFRs: []oadpv1alpha1.VirtualMachineFileRestore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "vmfr-1",
						Namespace: "default",
					},
					Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
						BackupsDiscoveryRef: "test-vmbd",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "vmfr-2",
						Namespace: "default",
					},
					Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
						BackupsDiscoveryRef: "test-vmbd",
					},
				},
			},
			expectedResults: 2,
		},
		{
			name: "no VMFRs reference VMBD",
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmbd",
					Namespace: "default",
				},
			},
			existingVMFRs:   []oadpv1alpha1.VirtualMachineFileRestore{},
			expectedResults: 0,
		},
		{
			name: "VMFRs reference different VMBD",
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmbd",
					Namespace: "default",
				},
			},
			existingVMFRs: []oadpv1alpha1.VirtualMachineFileRestore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "vmfr-1",
						Namespace: "default",
					},
					Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
						BackupsDiscoveryRef: "other-vmbd",
					},
				},
			},
			expectedResults: 0,
		},
		{
			name: "VMFR in different namespace",
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmbd",
					Namespace: "default",
				},
			},
			existingVMFRs: []oadpv1alpha1.VirtualMachineFileRestore{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "vmfr-1",
						Namespace: "other-namespace",
					},
					Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
						BackupsDiscoveryRef: "test-vmbd",
					},
				},
			},
			expectedResults: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientObjs := []client.Object{}
			for i := range tt.existingVMFRs {
				clientObjs = append(clientObjs, &tt.existingVMFRs[i])
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(clientObjs...).
				Build()

			r := &VirtualMachineFileRestoreReconciler{
				Client:    fakeClient,
				APIReader: fakeClient,
				Scheme:    scheme,
			}

			requests := r.mapVMBDToVMFR(context.TODO(), tt.vmbd)

			if len(requests) != tt.expectedResults {
				t.Errorf("Expected %d requests, got %d", tt.expectedResults, len(requests))
			}

			// Verify requests point to correct VMFRs
			if tt.expectedResults > 0 {
				for _, req := range requests {
					found := false
					for _, vmfr := range tt.existingVMFRs {
						if req.Name == vmfr.Name && req.Namespace == vmfr.Namespace {
							found = true
							break
						}
					}
					if !found {
						t.Errorf("Request for unexpected VMFR: %v", req)
					}
				}
			}
		})
	}
}

func TestMapVeleroRestoreToVMFR(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = velerov1api.AddToScheme(scheme)

	tests := []struct {
		name            string
		restore         client.Object
		expectedRequest bool
		expectedName    string
		expectedNS      string
	}{
		{
			name: "restore with proper labels and annotations",
			restore: &velerov1api.Restore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-restore",
					Namespace: testOADPNamespace,
					Labels: map[string]string{
						constant.VMFROriginUUIDLabel: "vmfr-uuid-123",
					},
					Annotations: map[string]string{
						constant.VMFROriginNameAnnotation:      "my-vmfr",
						constant.VMFROriginNamespaceAnnotation: testOADPNamespace,
					},
				},
			},
			expectedRequest: true,
			expectedName:    "my-vmfr",
			expectedNS:      testOADPNamespace,
		},
		{
			name: "restore without VMFR label",
			restore: &velerov1api.Restore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-restore",
					Namespace: testOADPNamespace,
					Annotations: map[string]string{
						constant.VMFROriginNameAnnotation:      "my-vmfr",
						constant.VMFROriginNamespaceAnnotation: "default",
					},
				},
			},
			expectedRequest: false,
		},
		{
			name: "restore without name annotation",
			restore: &velerov1api.Restore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-restore",
					Namespace: testOADPNamespace,
					Labels: map[string]string{
						constant.VMFROriginUUIDLabel: "vmfr-uuid-123",
					},
					Annotations: map[string]string{
						constant.VMFROriginNamespaceAnnotation: "default",
					},
				},
			},
			expectedRequest: false,
		},
		{
			name: "restore without namespace annotation",
			restore: &velerov1api.Restore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-restore",
					Namespace: testOADPNamespace,
					Labels: map[string]string{
						constant.VMFROriginUUIDLabel: "vmfr-uuid-123",
					},
					Annotations: map[string]string{
						constant.VMFROriginNameAnnotation: "my-vmfr",
					},
				},
			},
			expectedRequest: false,
		},
		{
			name: "non-restore object",
			restore: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
				},
			},
			expectedRequest: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &VirtualMachineFileRestoreReconciler{
				OADPNamespace: testOADPNamespace,
			}

			requests := r.mapVeleroRestoreToVMFR(context.TODO(), tt.restore)

			if tt.expectedRequest {
				if len(requests) != 1 {
					t.Errorf("Expected 1 request, got %d", len(requests))
				} else {
					if requests[0].Name != tt.expectedName {
						t.Errorf("Expected name %s, got %s", tt.expectedName, requests[0].Name)
					}
					if requests[0].Namespace != tt.expectedNS {
						t.Errorf("Expected namespace %s, got %s", tt.expectedNS, requests[0].Namespace)
					}
				}
			} else {
				if len(requests) != 0 {
					t.Errorf("Expected no requests, got %d", len(requests))
				}
			}
		})
	}
}

func TestMapServiceToVMFR(t *testing.T) {
	tests := []struct {
		name            string
		service         client.Object
		expectedRequest bool
		expectedName    string
		expectedNS      string
	}{
		{
			name: "service with proper labels and annotations",
			service: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service",
					Namespace: "restore-ns",
					Labels: map[string]string{
						constant.VMFROriginUUIDLabel: "vmfr-uuid-123",
					},
					Annotations: map[string]string{
						constant.VMFROriginNameAnnotation:      "my-vmfr",
						constant.VMFROriginNamespaceAnnotation: testOADPNamespace,
					},
				},
			},
			expectedRequest: true,
			expectedName:    "my-vmfr",
			expectedNS:      testOADPNamespace,
		},
		{
			name: "service without VMFR label",
			service: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service",
					Namespace: "restore-ns",
					Annotations: map[string]string{
						constant.VMFROriginNameAnnotation:      "my-vmfr",
						constant.VMFROriginNamespaceAnnotation: "default",
					},
				},
			},
			expectedRequest: false,
		},
		{
			name: "service without name annotation",
			service: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service",
					Namespace: "restore-ns",
					Labels: map[string]string{
						constant.VMFROriginUUIDLabel: "vmfr-uuid-123",
					},
					Annotations: map[string]string{
						constant.VMFROriginNamespaceAnnotation: "default",
					},
				},
			},
			expectedRequest: false,
		},
		{
			name: "non-service object",
			service: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
				},
			},
			expectedRequest: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &VirtualMachineFileRestoreReconciler{
				OADPNamespace: testOADPNamespace,
			}

			requests := r.mapServiceToVMFR(context.TODO(), tt.service)

			if tt.expectedRequest {
				if len(requests) != 1 {
					t.Errorf("Expected 1 request, got %d", len(requests))
				} else {
					if requests[0].Name != tt.expectedName {
						t.Errorf("Expected name %s, got %s", tt.expectedName, requests[0].Name)
					}
					if requests[0].Namespace != tt.expectedNS {
						t.Errorf("Expected namespace %s, got %s", tt.expectedNS, requests[0].Namespace)
					}
				}
			} else {
				if len(requests) != 0 {
					t.Errorf("Expected no requests, got %d", len(requests))
				}
			}
		})
	}
}

func TestMapRouteToVMFR(t *testing.T) {
	tests := []struct {
		name            string
		route           client.Object
		expectedRequest bool
		expectedName    string
		expectedNS      string
	}{
		{
			name: "route with proper labels and annotations",
			route: &corev1.ConfigMap{ // Using ConfigMap as mock since we don't have Route type imported
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "restore-ns",
					Labels: map[string]string{
						constant.VMFROriginUUIDLabel: "vmfr-uuid-123",
					},
					Annotations: map[string]string{
						constant.VMFROriginNameAnnotation:      "my-vmfr",
						constant.VMFROriginNamespaceAnnotation: testOADPNamespace,
					},
				},
			},
			expectedRequest: true,
			expectedName:    "my-vmfr",
			expectedNS:      testOADPNamespace,
		},
		{
			name: "route without VMFR label",
			route: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "restore-ns",
					Annotations: map[string]string{
						constant.VMFROriginNameAnnotation:      "my-vmfr",
						constant.VMFROriginNamespaceAnnotation: "default",
					},
				},
			},
			expectedRequest: false,
		},
		{
			name: "route without name annotation",
			route: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "restore-ns",
					Labels: map[string]string{
						constant.VMFROriginUUIDLabel: "vmfr-uuid-123",
					},
					Annotations: map[string]string{
						constant.VMFROriginNamespaceAnnotation: "default",
					},
				},
			},
			expectedRequest: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &VirtualMachineFileRestoreReconciler{
				OADPNamespace: testOADPNamespace,
			}

			requests := r.mapRouteToVMFR(context.TODO(), tt.route)

			if tt.expectedRequest {
				if len(requests) != 1 {
					t.Errorf("Expected 1 request, got %d", len(requests))
				} else {
					if requests[0].Name != tt.expectedName {
						t.Errorf("Expected name %s, got %s", tt.expectedName, requests[0].Name)
					}
					if requests[0].Namespace != tt.expectedNS {
						t.Errorf("Expected namespace %s, got %s", tt.expectedNS, requests[0].Namespace)
					}
				}
			} else {
				if len(requests) != 0 {
					t.Errorf("Expected no requests, got %d", len(requests))
				}
			}
		})
	}
}

func TestIsOpenShiftCluster(t *testing.T) {
	tests := []struct {
		name           string
		includeRoutes  bool
		expectedResult bool
	}{
		{
			name:           "OpenShift cluster with Routes CRD",
			includeRoutes:  true,
			expectedResult: true,
		},
		{
			name:           "Non-OpenShift cluster without Routes CRD",
			includeRoutes:  false,
			expectedResult: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)

			var objects []client.Object

			// Only register Route scheme and add a Route if we're testing OpenShift
			if tt.includeRoutes {
				_ = routev1.AddToScheme(scheme)
				objects = append(objects, &routev1.Route{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-route",
						Namespace: "test-namespace",
					},
				})
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				Build()

			mgr := &fakeManager{
				scheme:    scheme,
				apiReader: fakeClient,
			}

			r := &VirtualMachineFileRestoreReconciler{
				Client:    fakeClient,
				APIReader: fakeClient,
				Scheme:    scheme,
			}

			result := r.isOpenShiftCluster(mgr)
			if result != tt.expectedResult {
				t.Errorf("Expected isOpenShiftCluster() = %v, got %v", tt.expectedResult, result)
			}
		})
	}
}

// fakeManager implements ctrl.Manager interface minimally for testing
type fakeManager struct {
	scheme    *runtime.Scheme
	apiReader client.Reader
}

func (f *fakeManager) GetScheme() *runtime.Scheme {
	return f.scheme
}

func (f *fakeManager) GetAPIReader() client.Reader {
	return f.apiReader
}

func (f *fakeManager) GetClient() client.Client                                       { return nil }
func (f *fakeManager) GetFieldIndexer() client.FieldIndexer                           { return nil }
func (f *fakeManager) GetCache() cache.Cache                                          { return nil }
func (f *fakeManager) GetEventRecorderFor(name string) record.EventRecorder           { return nil }
func (f *fakeManager) GetRESTMapper() meta.RESTMapper                                 { return nil }
func (f *fakeManager) GetLogger() logr.Logger                                         { return logr.Discard() }
func (f *fakeManager) GetControllerOptions() config.Controller                        { return config.Controller{} }
func (f *fakeManager) Start(ctx context.Context) error                                { return nil }
func (f *fakeManager) Add(runnable manager.Runnable) error                            { return nil }
func (f *fakeManager) Elected() <-chan struct{}                                       { return nil }
func (f *fakeManager) AddHealthzCheck(name string, check healthz.Checker) error       { return nil }
func (f *fakeManager) AddReadyzCheck(name string, check healthz.Checker) error        { return nil }
func (f *fakeManager) AddMetricsExtraHandler(path string, handler http.Handler) error { return nil }
func (f *fakeManager) AddMetricsServerExtraHandler(path string, handler http.Handler) error {
	return nil
}
func (f *fakeManager) GetHTTPClient() *http.Client                       { return nil }
func (f *fakeManager) GetWebhookServer() webhook.Server                  { return nil }
func (f *fakeManager) GetConfig() *rest.Config                           { return nil }
func (f *fakeManager) GetConverterRegistry() conversion.Registry         { return nil }
func (f *fakeManager) GetEventRecorder(name string) events.EventRecorder { return nil }

func TestFindRouteHost(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = routev1.AddToScheme(scheme)

	tests := []struct {
		name          string
		existingRoute *routev1.Route
		routeName     string
		routeNS       string
		expectedHost  string
		expectError   bool
	}{
		{
			name: "route exists with host",
			existingRoute: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "test-ns",
				},
				Spec: routev1.RouteSpec{
					Host: "example.apps.cluster.com",
				},
			},
			routeName:    "test-route",
			routeNS:      "test-ns",
			expectedHost: "example.apps.cluster.com",
			expectError:  false,
		},
		{
			name: "route exists without host",
			existingRoute: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "test-ns",
				},
				Spec: routev1.RouteSpec{
					Host: "",
				},
			},
			routeName:    "test-route",
			routeNS:      "test-ns",
			expectedHost: "",
			expectError:  false,
		},
		{
			name:          "route not found",
			existingRoute: nil,
			routeName:     "nonexistent-route",
			routeNS:       "test-ns",
			expectedHost:  "",
			expectError:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objects []client.Object
			if tt.existingRoute != nil {
				objects = append(objects, tt.existingRoute)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				Build()

			r := &VirtualMachineFileRestoreReconciler{
				Client:    fakeClient,
				APIReader: fakeClient,
				Scheme:    scheme,
			}

			host, err := r.findRouteHost(context.Background(), tt.routeNS, tt.routeName)

			if tt.expectError && err == nil {
				t.Errorf("Expected error but got none")
			}
			if !tt.expectError && err != nil {
				t.Errorf("Unexpected error: %v", err)
			}
			if host != tt.expectedHost {
				t.Errorf("Expected host %q, got %q", tt.expectedHost, host)
			}
		})
	}
}

func TestFindSecretByLabels(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	tests := []struct {
		name            string
		existingSecrets []*corev1.Secret
		namespace       string
		vmfrUID         string
		credentialType  string
		expectedSecret  string
		expectError     bool
		errorContains   string
	}{
		{
			name: "single secret found",
			existingSecrets: []*corev1.Secret{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "secret-1",
						Namespace: "test-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "vmfr-uid-123",
							constant.CredentialTypeLabel: "ssh",
						},
					},
				},
			},
			namespace:      "test-ns",
			vmfrUID:        "vmfr-uid-123",
			credentialType: "ssh",
			expectedSecret: "secret-1",
			expectError:    false,
		},
		{
			name: "multiple secrets found - returns first",
			existingSecrets: []*corev1.Secret{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "secret-1",
						Namespace: "test-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "vmfr-uid-123",
							constant.CredentialTypeLabel: "ssh",
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "secret-2",
						Namespace: "test-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "vmfr-uid-123",
							constant.CredentialTypeLabel: "ssh",
						},
					},
				},
			},
			namespace:      "test-ns",
			vmfrUID:        "vmfr-uid-123",
			credentialType: "ssh",
			expectedSecret: "secret-1",
			expectError:    false,
		},
		{
			name:            "no secrets found",
			existingSecrets: []*corev1.Secret{},
			namespace:       "test-ns",
			vmfrUID:         "vmfr-uid-123",
			credentialType:  "ssh",
			expectError:     true,
			errorContains:   "no secret found",
		},
		{
			name: "no matching labels",
			existingSecrets: []*corev1.Secret{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "secret-1",
						Namespace: "test-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "different-uid",
							constant.CredentialTypeLabel: "ssh",
						},
					},
				},
			},
			namespace:      "test-ns",
			vmfrUID:        "vmfr-uid-123",
			credentialType: "ssh",
			expectError:    true,
			errorContains:  "no secret found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objects []client.Object
			for _, secret := range tt.existingSecrets {
				objects = append(objects, secret)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				Build()

			r := &VirtualMachineFileRestoreReconciler{
				Client:    fakeClient,
				APIReader: fakeClient,
				Scheme:    scheme,
			}

			secretName, err := r.findSecretByLabels(
				context.Background(),
				tt.namespace,
				tt.vmfrUID,
				tt.credentialType,
			)

			if tt.expectError {
				if err == nil {
					t.Errorf("Expected error but got none")
				} else if tt.errorContains != "" && !strings.Contains(err.Error(), tt.errorContains) {
					t.Errorf("Expected error containing %q, got %q", tt.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
				if secretName != tt.expectedSecret {
					t.Errorf("Expected secret %q, got %q", tt.expectedSecret, secretName)
				}
			}
		})
	}
}

func TestValidateAndDiscoverPVCs(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = velerov1api.AddToScheme(scheme)

	// Helper to create a VMBD with valid backups
	createVMBD := func(name, namespace string) *oadpv1alpha1.VirtualMachineBackupsDiscovery {
		return &oadpv1alpha1.VirtualMachineBackupsDiscovery{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
			Status: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
				Phase: oadpv1alpha1.VirtualMachineBackupsDiscoveryPhaseCompleted,
				ValidBackups: []oadptypes.VeleroBackupInfo{
					{
						Name:      "backup-1",
						Namespace: testOADPNamespace,
					},
				},
			},
		}
	}

	tests := []struct {
		name               string
		vmfr               *oadpv1alpha1.VirtualMachineFileRestore
		vmbd               *oadpv1alpha1.VirtualMachineBackupsDiscovery
		objects            []client.Object
		expectedPhase      oadpv1alpha1.VirtualMachineFileRestorePhase
		expectedRequeue    bool
		expectError        bool
		expectedConditions int
	}{
		{
			name: "phase transition from New to Failed (no valid backups)",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-vmbd",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase: oadpv1alpha1.VirtualMachineFileRestorePhaseNew,
				},
			},
			vmbd:               createVMBD("test-vmbd", "test-ns"),
			expectedPhase:      oadpv1alpha1.VirtualMachineFileRestorePhaseFailed,
			expectedRequeue:    false,
			expectError:        true,
			expectedConditions: 4,
		},
		{
			name: "discovery not found - should fail",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "nonexistent-vmbd",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase: oadpv1alpha1.VirtualMachineFileRestorePhaseNew,
				},
			},
			vmbd:            nil, // No VMBD created
			expectedPhase:   oadpv1alpha1.VirtualMachineFileRestorePhaseFailed,
			expectedRequeue: false,
			expectError:     true,
		},
		{
			name: "discovery in progress - should wait",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-vmbd",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase: oadpv1alpha1.VirtualMachineFileRestorePhaseNew,
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmbd",
					Namespace: "test-ns",
				},
				Status: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
					Phase: oadpv1alpha1.VirtualMachineBackupsDiscoveryPhaseInProgress,
				},
			},
			expectedPhase:      oadpv1alpha1.VirtualMachineFileRestorePhaseInProgress,
			expectedRequeue:    true,
			expectError:        false,
			expectedConditions: 4,
		},
		{
			name: "selected backup not in valid backups - should fail",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-vmbd",
					SelectedBackups:     []string{"nonexistent-backup"},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase: oadpv1alpha1.VirtualMachineFileRestorePhaseNew,
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmbd",
					Namespace: "test-ns",
				},
				Status: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
					Phase: oadpv1alpha1.VirtualMachineBackupsDiscoveryPhaseCompleted,
					ValidBackups: []oadptypes.VeleroBackupInfo{
						{
							Name:      "backup-1",
							Namespace: testOADPNamespace,
							PVCs: []oadptypes.PVCInfo{
								{
									PVCUID:  "pvc-uid-1",
									PVCName: "pvc-1",
								},
							},
						},
					},
				},
			},
			expectedPhase:      oadpv1alpha1.VirtualMachineFileRestorePhaseFailed,
			expectedRequeue:    false,
			expectError:        true,
			expectedConditions: 4,
		},
		{
			name: "empty selected backups with valid backups available",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-vmbd",
					SelectedBackups:     []string{},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase: oadpv1alpha1.VirtualMachineFileRestorePhaseNew,
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmbd",
					Namespace: "test-ns",
				},
				Status: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
					Phase: oadpv1alpha1.VirtualMachineBackupsDiscoveryPhaseCompleted,
					ValidBackups: []oadptypes.VeleroBackupInfo{
						{
							Name:      "backup-1",
							Namespace: testOADPNamespace,
							PVCs: []oadptypes.PVCInfo{
								{
									PVCUID:  "pvc-uid-1",
									PVCName: "pvc-1",
								},
							},
						},
						{
							Name:      "backup-2",
							Namespace: testOADPNamespace,
							PVCs: []oadptypes.PVCInfo{
								{
									PVCUID:  "pvc-uid-1",
									PVCName: "pvc-1",
								},
								{
									PVCUID:  "pvc-uid-2",
									PVCName: "pvc-2",
								},
							},
						},
					},
				},
			},
			objects: []client.Object{
				&velerov1api.Backup{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "backup-1",
						Namespace: testOADPNamespace,
					},
					Status: velerov1api.BackupStatus{
						Phase: velerov1api.BackupPhaseCompleted,
					},
				},
				&velerov1api.Backup{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "backup-2",
						Namespace: testOADPNamespace,
					},
					Status: velerov1api.BackupStatus{
						Phase: velerov1api.BackupPhaseCompleted,
					},
				},
			},
			expectedPhase:      oadpv1alpha1.VirtualMachineFileRestorePhaseFailed,
			expectedRequeue:    false,
			expectError:        true,
			expectedConditions: 4,
		},
		{
			name: "discovery failed phase - should fail validation",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-vmbd",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase: oadpv1alpha1.VirtualMachineFileRestorePhaseNew,
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmbd",
					Namespace: "test-ns",
				},
				Status: oadpv1alpha1.VirtualMachineBackupsDiscoveryStatus{
					Phase: oadpv1alpha1.VirtualMachineBackupsDiscoveryPhaseFailed,
					ValidBackups: []oadptypes.VeleroBackupInfo{
						{
							Name:      "backup-1",
							Namespace: testOADPNamespace,
							PVCs: []oadptypes.PVCInfo{
								{
									PVCUID:  "pvc-uid-1",
									PVCName: "pvc-1",
								},
							},
						},
					},
				},
			},
			expectedPhase:      oadpv1alpha1.VirtualMachineFileRestorePhaseFailed,
			expectedRequeue:    false,
			expectError:        true,
			expectedConditions: 4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objects []client.Object
			objects = append(objects, tt.vmfr)
			if tt.vmbd != nil {
				objects = append(objects, tt.vmbd)
			}
			if len(tt.objects) > 0 {
				objects = append(objects, tt.objects...)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}).
				Build()

			r := &VirtualMachineFileRestoreReconciler{
				Client:        fakeClient,
				APIReader:     fakeClient,
				Scheme:        scheme,
				OADPNamespace: testOADPNamespace,
			}

			logger := zap.New(zap.UseDevMode(true))
			requeue, err := r.validateAndDiscoverPVCs(context.Background(), logger, tt.vmfr)

			if tt.expectError && err == nil {
				t.Errorf("Expected error but got none")
			}
			if !tt.expectError && err != nil {
				t.Errorf("Unexpected error: %v", err)
			}
			if requeue != tt.expectedRequeue {
				t.Errorf("Expected requeue %v, got %v", tt.expectedRequeue, requeue)
			}

			// Fetch updated VMFR to check status
			updatedVMFR := &oadpv1alpha1.VirtualMachineFileRestore{}
			_ = fakeClient.Get(context.Background(), types.NamespacedName{
				Name:      tt.vmfr.Name,
				Namespace: tt.vmfr.Namespace,
			}, updatedVMFR)

			if updatedVMFR.Status.Phase != tt.expectedPhase {
				t.Errorf("Expected phase %s, got %s", tt.expectedPhase, updatedVMFR.Status.Phase)
			}

			if tt.expectedConditions > 0 && len(updatedVMFR.Status.Conditions) < tt.expectedConditions {
				t.Errorf("Expected at least %d conditions, got %d", tt.expectedConditions, len(updatedVMFR.Status.Conditions))
			}
		})
	}
}

func TestExecuteFileRestoreWorkflow(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = velerov1api.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = routev1.AddToScheme(scheme)

	tests := []struct {
		name              string
		vmfr              *oadpv1alpha1.VirtualMachineFileRestore
		vmbd              *oadpv1alpha1.VirtualMachineBackupsDiscovery
		existingNamespace *corev1.Namespace
		objects           []client.Object
		expectedRequeue   bool
		expectError       bool
		expectedNewReason string
	}{
		{
			name: "validation completed - auto-generates namespace",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-vmbd",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase: oadpv1alpha1.VirtualMachineFileRestorePhaseInProgress,
					Conditions: []metav1.Condition{
						{
							Type:   oadptypes.ConditionTypeProgressing,
							Status: metav1.ConditionTrue,
							Reason: oadptypes.ReasonValidationCompleted,
						},
					},
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmbd",
					Namespace: "test-ns",
				},
				Spec: oadpv1alpha1.VirtualMachineBackupsDiscoverySpec{
					VirtualMachineName:      "test-vm",
					VirtualMachineNamespace: "vm-namespace",
				},
			},
			existingNamespace: nil,
			expectedRequeue:   true,
			expectError:       false,
			expectedNewReason: oadptypes.ReasonNamespaceReady,
		},
		{
			name: "validation completed - namespace already exists",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					RestoreNamespace: "restore-ns",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase: oadpv1alpha1.VirtualMachineFileRestorePhaseInProgress,
					Conditions: []metav1.Condition{
						{
							Type:   oadptypes.ConditionTypeProgressing,
							Status: metav1.ConditionTrue,
							Reason: oadptypes.ReasonValidationCompleted,
						},
					},
				},
			},
			existingNamespace: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "restore-ns",
				},
			},
			expectedRequeue:   true,
			expectError:       false,
			expectedNewReason: oadptypes.ReasonNamespaceReady,
		},
		{
			name: "namespace ready - transitions to waiting for restores",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-vmbd",
					RestoreNamespace:    "restore-ns",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase:            oadpv1alpha1.VirtualMachineFileRestorePhaseInProgress,
					CreatedNamespace: "restore-ns", // Namespace must be set in status
					Conditions: []metav1.Condition{
						{
							Type:   oadptypes.ConditionTypeProgressing,
							Status: metav1.ConditionTrue,
							Reason: oadptypes.ReasonNamespaceReady,
						},
					},
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "pvc-uid-1",
								PVCName: "pvc-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:      "backup-1",
									VeleroBackupNamespace: testOADPNamespace,
									State:                 string(oadptypes.BackupDiscoveryStateAvailable),
								},
							},
						},
					},
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmbd",
					Namespace: "test-ns",
				},
				Spec: oadpv1alpha1.VirtualMachineBackupsDiscoverySpec{
					VirtualMachineName:      "test-vm",
					VirtualMachineNamespace: "vm-namespace",
				},
			},
			existingNamespace: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "restore-ns",
				},
			},
			expectedRequeue:   true,
			expectError:       false,
			expectedNewReason: oadptypes.ReasonWaitingForRestores,
		},
		{
			name: "missing progressing condition - error",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase:      oadpv1alpha1.VirtualMachineFileRestorePhaseInProgress,
					Conditions: []metav1.Condition{},
				},
			},
			expectedRequeue: false,
			expectError:     true,
		},
		{
			name: "waiting for restores - restores in progress",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-vmbd",
					RestoreNamespace:    "restore-ns",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase:            oadpv1alpha1.VirtualMachineFileRestorePhaseInProgress,
					CreatedNamespace: "restore-ns",
					Conditions: []metav1.Condition{
						{
							Type:   oadptypes.ConditionTypeProgressing,
							Status: metav1.ConditionTrue,
							Reason: oadptypes.ReasonWaitingForRestores,
						},
					},
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "pvc-uid-1",
								PVCName: "pvc-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:      "backup-1",
									VeleroBackupNamespace: testOADPNamespace,
									VeleroRestoreName:     "restore-1",
									Phase:                 velerov1api.RestorePhaseInProgress,
								},
							},
						},
					},
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmbd",
					Namespace: "test-ns",
				},
			},
			objects: []client.Object{
				&velerov1api.Restore{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: testOADPNamespace,
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
					Status: velerov1api.RestoreStatus{
						Phase: velerov1api.RestorePhaseInProgress,
					},
				},
			},
			existingNamespace: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "restore-ns",
				},
			},
			expectedRequeue: true, // Should requeue while waiting
			expectError:     false,
		},
		{
			name: "waiting for restores - all restores completed",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-vmbd",
					RestoreNamespace:    "restore-ns",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase:            oadpv1alpha1.VirtualMachineFileRestorePhaseInProgress,
					CreatedNamespace: "restore-ns",
					Conditions: []metav1.Condition{
						{
							Type:   oadptypes.ConditionTypeProgressing,
							Status: metav1.ConditionTrue,
							Reason: oadptypes.ReasonWaitingForRestores,
						},
					},
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "pvc-uid-1",
								PVCName: "pvc-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:      "backup-1",
									VeleroBackupNamespace: testOADPNamespace,
									VeleroRestoreName:     "restore-1",
									Phase:                 velerov1api.RestorePhaseCompleted,
									State:                 string(oadptypes.BackupDiscoveryStateAvailable),
								},
							},
						},
					},
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmbd",
					Namespace: "test-ns",
				},
			},
			objects: []client.Object{
				&velerov1api.Restore{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: testOADPNamespace,
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-1",
						},
					},
					Status: velerov1api.RestoreStatus{
						Phase: velerov1api.RestorePhaseCompleted,
					},
				},
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pvc-1",
						Namespace: "restore-ns",
						UID:       "pvc-uid-1",
						Labels: map[string]string{
							"velero.io/restore-name":               "restore-1",
							constant.VMFROriginalPVCNameAnnotation: "pvc-1",
						},
					},
				},
			},
			existingNamespace: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "restore-ns",
				},
			},
			expectedRequeue:   true,
			expectError:       false,
			expectedNewReason: oadptypes.ReasonRestoresCompleted,
		},
		{
			name: "waiting for restores - all restores failed",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-vmbd",
					RestoreNamespace:    "restore-ns",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase:            oadpv1alpha1.VirtualMachineFileRestorePhaseInProgress,
					CreatedNamespace: "restore-ns",
					Conditions: []metav1.Condition{
						{
							Type:   oadptypes.ConditionTypeProgressing,
							Status: metav1.ConditionTrue,
							Reason: oadptypes.ReasonWaitingForRestores,
						},
					},
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "pvc-uid-1",
								PVCName: "pvc-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:      "backup-1",
									VeleroBackupNamespace: testOADPNamespace,
									VeleroRestoreName:     "restore-1",
									Phase:                 velerov1api.RestorePhaseFailed,
									State:                 string(oadptypes.BackupDiscoveryStateAvailable),
								},
							},
						},
					},
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmbd",
					Namespace: "test-ns",
				},
			},
			objects: []client.Object{
				&velerov1api.Restore{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: testOADPNamespace,
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
						Annotations: map[string]string{
							constant.BackupNameAnnotation: "backup-1",
						},
					},
					Status: velerov1api.RestoreStatus{
						Phase: velerov1api.RestorePhaseFailed,
					},
				},
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pvc-1",
						Namespace: "restore-ns",
						UID:       "pvc-uid-1",
						Labels: map[string]string{
							"velero.io/restore-name":               "restore-1",
							constant.VMFROriginalPVCNameAnnotation: "pvc-1",
						},
					},
				},
			},
			existingNamespace: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "restore-ns",
				},
			},
			expectedRequeue: false,
			expectError:     false,
		},
		{
			name: "waiting for restores - partial completion",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-vmbd",
					RestoreNamespace:    "restore-ns",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase:            oadpv1alpha1.VirtualMachineFileRestorePhaseInProgress,
					CreatedNamespace: "restore-ns",
					Conditions: []metav1.Condition{
						{
							Type:   oadptypes.ConditionTypeProgressing,
							Status: metav1.ConditionTrue,
							Reason: oadptypes.ReasonWaitingForRestores,
						},
					},
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "pvc-uid-1",
								PVCName: "pvc-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroBackupName:      "backup-1",
									VeleroBackupNamespace: testOADPNamespace,
									VeleroRestoreName:     "restore-1",
									Phase:                 velerov1api.RestorePhaseCompleted,
								},
								{
									VeleroBackupName:      "backup-2",
									VeleroBackupNamespace: testOADPNamespace,
									VeleroRestoreName:     "restore-2",
									Phase:                 velerov1api.RestorePhaseInProgress,
								},
							},
						},
					},
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmbd",
					Namespace: "test-ns",
				},
			},
			objects: []client.Object{
				&velerov1api.Restore{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-1",
						Namespace: testOADPNamespace,
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
					Status: velerov1api.RestoreStatus{
						Phase: velerov1api.RestorePhaseCompleted,
					},
				},
				&velerov1api.Restore{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-2",
						Namespace: testOADPNamespace,
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
					Status: velerov1api.RestoreStatus{
						Phase: velerov1api.RestorePhaseFailed,
					},
				},
			},
			existingNamespace: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "restore-ns",
				},
			},
			expectedRequeue: false,
			expectError:     true,
		},
		{
			name: "waiting for route - external route requested but hostname not ready",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-vmbd",
					FileAccess: &oadpv1alpha1.FileAccessSpec{
						FileBrowser: &oadpv1alpha1.FileBrowserAccessSpec{
							ExposeExternally: true,
						},
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase:            oadpv1alpha1.VirtualMachineFileRestorePhaseInProgress,
					CreatedNamespace: "restore-ns",
					Conditions: []metav1.Condition{
						{
							Type:   oadptypes.ConditionTypeProgressing,
							Status: metav1.ConditionTrue,
							Reason: oadptypes.ReasonWaitingForRoute,
						},
					},
					FileServingInfo: &oadpv1alpha1.FileServingInfo{
						FileBrowser: &oadpv1alpha1.FileBrowserServingInfo{
							ClusterAccess: "https://test-svc.restore-ns.svc.cluster.local:8443",
							// PublicAccess is empty - route hostname not yet assigned
						},
					},
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmbd",
					Namespace: "test-ns",
				},
			},
			objects: []client.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-service",
						Namespace: "restore-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
			},
			existingNamespace: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "restore-ns",
				},
			},
			expectedRequeue: true, // Should requeue while waiting for route
			expectError:     false,
		},
		{
			name: "waiting for route - route hostname becomes available",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					BackupsDiscoveryRef: "test-vmbd",
					FileAccess: &oadpv1alpha1.FileAccessSpec{
						FileBrowser: &oadpv1alpha1.FileBrowserAccessSpec{
							ExposeExternally: true,
						},
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					Phase:            oadpv1alpha1.VirtualMachineFileRestorePhaseInProgress,
					CreatedNamespace: "restore-ns",
					Conditions: []metav1.Condition{
						{
							Type:   oadptypes.ConditionTypeProgressing,
							Status: metav1.ConditionTrue,
							Reason: oadptypes.ReasonWaitingForRoute,
						},
					},
					FileServingInfo: &oadpv1alpha1.FileServingInfo{
						FileBrowser: &oadpv1alpha1.FileBrowserServingInfo{
							ClusterAccess: "https://test-svc.restore-ns.svc.cluster.local:8443",
							PublicAccess:  "", // Will be populated by updateFileServingInfo
						},
					},
				},
			},
			vmbd: &oadpv1alpha1.VirtualMachineBackupsDiscovery{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmbd",
					Namespace: "test-ns",
				},
			},
			objects: []client.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-service",
						Namespace: "restore-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
					Spec: corev1.ServiceSpec{
						Ports: []corev1.ServicePort{
							{
								Name: "https",
								Port: 8443,
							},
						},
					},
				},
				&routev1.Route{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-vmfr-filebrowser",
						Namespace: "restore-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
					Spec: routev1.RouteSpec{
						Host: "test-vmfr.apps.example.com", // Route hostname is now available
					},
				},
			},
			existingNamespace: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "restore-ns",
				},
			},
			expectedRequeue:   false, // Should complete when route is ready
			expectError:       false,
			expectedNewReason: oadptypes.ReasonFileServerCreated,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objects []client.Object
			objects = append(objects, tt.vmfr)
			if tt.vmbd != nil {
				objects = append(objects, tt.vmbd)
			}
			if tt.existingNamespace != nil {
				objects = append(objects, tt.existingNamespace)
			}
			if tt.objects != nil {
				objects = append(objects, tt.objects...)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				WithStatusSubresource(&oadpv1alpha1.VirtualMachineFileRestore{}, &velerov1api.Restore{}).
				Build()

			r := &VirtualMachineFileRestoreReconciler{
				Client:        fakeClient,
				APIReader:     fakeClient,
				Scheme:        scheme,
				OADPNamespace: testOADPNamespace,
			}

			logger := zap.New(zap.UseDevMode(true))
			requeue, err := r.executeFileRestoreWorkflow(context.Background(), logger, tt.vmfr)

			if tt.expectError {
				if err == nil {
					t.Errorf("Expected error but got none")
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
			}

			if requeue != tt.expectedRequeue {
				t.Errorf("Expected requeue %v, got %v", tt.expectedRequeue, requeue)
			}

			// Check if progressing reason was updated as expected
			if tt.expectedNewReason != "" {
				updatedVMFR := &oadpv1alpha1.VirtualMachineFileRestore{}
				_ = fakeClient.Get(context.Background(), types.NamespacedName{
					Name:      tt.vmfr.Name,
					Namespace: tt.vmfr.Namespace,
				}, updatedVMFR)

				progressingCond := meta.FindStatusCondition(updatedVMFR.Status.Conditions, oadptypes.ConditionTypeProgressing)
				if progressingCond != nil && progressingCond.Reason != tt.expectedNewReason {
					t.Errorf("Expected progressing reason %s, got %s", tt.expectedNewReason, progressingCond.Reason)
				}
			}
		})
	}
}

func TestCreateFileServerResources(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = oadpv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)

	tests := []struct {
		name          string
		vmfr          *oadpv1alpha1.VirtualMachineFileRestore
		objects       []client.Object
		expectedError string
	}{
		{
			name: "missing restore namespace in status",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					// CreatedNamespace is missing
					CreatedNamespace: "",
				},
			},
			expectedError: "restore namespace not found in status",
		},
		{
			name: "no PVC mounts found",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					// PVCRestores is empty
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{},
				},
			},
			expectedError: "no PVC mounts found in status",
		},
		{
			name: "PVC restores with no restores",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "pvc-uid-1",
								PVCName: "pvc-1",
							},
							// Restores is empty
							Restores: []oadpv1alpha1.RestoreInfo{},
						},
					},
				},
			},
			expectedError: "no PVC mounts found in status",
		},
		{
			name: "failed to find restored PVC name",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					FileAccess: &oadpv1alpha1.FileAccessSpec{
						SSH: &oadpv1alpha1.SSHAccessSpec{
							Username: "testuser",
						},
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "pvc-uid-1",
								PVCName: "pvc-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroRestoreName: "restore-1",
									Phase:             velerov1api.RestorePhaseCompleted,
									State:             "available",
								},
							},
						},
					},
				},
			},
			// No restored PVC object exists, so findRestoredPVCName will fail
			expectedError: "failed to find restored PVC name",
		},
		{
			name: "failed to find SSH credentials secret",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					FileAccess: &oadpv1alpha1.FileAccessSpec{
						SSH: &oadpv1alpha1.SSHAccessSpec{
							Username: "testuser",
						},
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "pvc-uid-1",
								PVCName: "pvc-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroRestoreName: "restore-1",
									Phase:             velerov1api.RestorePhaseCompleted,
									State:             "available",
								},
							},
						},
					},
				},
			},
			objects: []client.Object{
				// Restored PVC exists with proper labels and annotations
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restored-pvc-1",
						Namespace: "restore-ns",
						UID:       "restored-pvc-uid-1",
						Labels: map[string]string{
							"velero.io/restore-name":               "restore-1",
							constant.VMFROriginalPVCNameAnnotation: "pvc-1",
						},
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						VolumeMode: func() *corev1.PersistentVolumeMode {
							mode := corev1.PersistentVolumeFilesystem
							return &mode
						}(),
					},
				},
				// SSH credentials secret is missing - will cause error
			},
			expectedError: "failed to find SSH credentials secret",
		},
		{
			name: "failed to find FileBrowser credentials secret",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					FileAccess: &oadpv1alpha1.FileAccessSpec{
						FileBrowser: &oadpv1alpha1.FileBrowserAccessSpec{},
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "pvc-uid-1",
								PVCName: "pvc-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroRestoreName: "restore-1",
									Phase:             velerov1api.RestorePhaseCompleted,
									State:             "available",
								},
							},
						},
					},
				},
			},
			objects: []client.Object{
				// Restored PVC exists
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restored-pvc-1",
						Namespace: "restore-ns",
						UID:       "restored-pvc-uid-1",
						Labels: map[string]string{
							"velero.io/restore-name":               "restore-1",
							constant.VMFROriginalPVCNameAnnotation: "pvc-1",
						},
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						VolumeMode: func() *corev1.PersistentVolumeMode {
							mode := corev1.PersistentVolumeFilesystem
							return &mode
						}(),
					},
				},
				// FileBrowser credentials secret is missing - will cause error
			},
			expectedError: "failed to find FileBrowser credentials secret",
		},
		{
			name: "successful creation with SSH and FileBrowser",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					FileAccess: &oadpv1alpha1.FileAccessSpec{
						SSH: &oadpv1alpha1.SSHAccessSpec{
							Username: "testuser",
						},
						FileBrowser: &oadpv1alpha1.FileBrowserAccessSpec{},
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "pvc-uid-1",
								PVCName: "pvc-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroRestoreName: "restore-1",
									Phase:             velerov1api.RestorePhaseCompleted,
									State:             "available",
								},
							},
						},
					},
				},
			},
			objects: []client.Object{
				// Restored PVC
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restored-pvc-1",
						Namespace: "restore-ns",
						UID:       "restored-pvc-uid-1",
						Labels: map[string]string{
							"velero.io/restore-name":               "restore-1",
							constant.VMFROriginalPVCNameAnnotation: "pvc-1",
						},
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						VolumeMode: func() *corev1.PersistentVolumeMode {
							mode := corev1.PersistentVolumeFilesystem
							return &mode
						}(),
					},
				},
				// SSH credentials secret
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "ssh-creds",
						Namespace: "restore-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
							constant.CredentialTypeLabel: constant.CredentialTypeSSH,
						},
					},
					Data: map[string][]byte{
						"authorized_keys": []byte("ssh-rsa AAAA..."),
						"username":        []byte("testuser"),
					},
				},
				// FileBrowser credentials secret
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "fb-creds",
						Namespace: "restore-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
							constant.CredentialTypeLabel: constant.CredentialTypeFileBrowser,
						},
					},
					Data: map[string][]byte{
						"username": []byte("oadp"),
						"password": []byte("test-password"),
					},
				},
			},
			expectedError: "", // Success case
		},
		{
			name: "pod already exists - idempotency",
			vmfr: &oadpv1alpha1.VirtualMachineFileRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vmfr",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
				Spec: oadpv1alpha1.VirtualMachineFileRestoreSpec{
					FileAccess: &oadpv1alpha1.FileAccessSpec{
						SSH: &oadpv1alpha1.SSHAccessSpec{},
					},
				},
				Status: oadpv1alpha1.VirtualMachineFileRestoreStatus{
					CreatedNamespace: "restore-ns",
					PVCRestores: []oadpv1alpha1.PVCRestoreInfo{
						{
							PVCInfo: oadptypes.PVCInfo{
								PVCUID:  "pvc-uid-1",
								PVCName: "pvc-1",
							},
							Restores: []oadpv1alpha1.RestoreInfo{
								{
									VeleroRestoreName: "restore-1",
									Phase:             velerov1api.RestorePhaseCompleted,
									State:             "available",
								},
							},
						},
					},
				},
			},
			objects: []client.Object{
				// Restored PVC
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restored-pvc-1",
						Namespace: "restore-ns",
						UID:       "restored-pvc-uid-1",
						Labels: map[string]string{
							"velero.io/restore-name":               "restore-1",
							constant.VMFROriginalPVCNameAnnotation: "pvc-1",
						},
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						VolumeMode: func() *corev1.PersistentVolumeMode {
							mode := corev1.PersistentVolumeFilesystem
							return &mode
						}(),
					},
				},
				// SSH credentials secret
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "ssh-creds",
						Namespace: "restore-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
							constant.CredentialTypeLabel: constant.CredentialTypeSSH,
						},
					},
				},
				// File server pod already exists
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-vmfr-fileserver",
						Namespace: "restore-ns",
						Labels: map[string]string{
							constant.VMFROriginUUIDLabel: "test-uid",
						},
					},
				},
			},
			expectedError: "", // Should succeed (idempotent)
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := []client.Object{tt.vmfr}
			objects = append(objects, tt.objects...)

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				Build()

			r := &VirtualMachineFileRestoreReconciler{
				Client:    fakeClient,
				APIReader: fakeClient,
				Scheme:    scheme,
			}

			logger := zap.New(zap.UseDevMode(true))
			err := r.createFileServerResources(context.Background(), logger, tt.vmfr)

			if tt.expectedError != "" {
				if err == nil {
					t.Errorf("Expected error containing %q but got none", tt.expectedError)
				} else if !strings.Contains(err.Error(), tt.expectedError) {
					t.Errorf("Expected error containing %q, got %q", tt.expectedError, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
			}
		})
	}
}
