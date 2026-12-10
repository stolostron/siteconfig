/*
Copyright 2025 Red Hat, Inc.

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
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/stolostron/siteconfig/api/v1alpha1"
)

func operatorNamespace() *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: os.Getenv(operatorNamespaceEnv),
		UID:  "operator-namespace-uid",
	}}
}

var _ = Describe("NamespaceMonitor Reconcile", func() {
	var (
		c          client.Client
		r          *NamespaceMonitor
		ctx        = context.Background()
		testLogger = zap.NewNop().Named("Test")
		sharedKey  = types.NamespacedName{Name: v1alpha1.SharedResourcesNamespace}
	)

	BeforeEach(func() {
		SetMCEManaged(false)
		c = fakeclient.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjects(operatorNamespace()).
			Build()
		r = &NamespaceMonitor{Client: c, Scheme: scheme.Scheme, Log: testLogger}
	})

	It("re-creates the shared-resources namespace when it is missing", func() {
		ns := &corev1.Namespace{}
		Expect(c.Get(ctx, sharedKey, ns)).ToNot(Succeed())

		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: sharedKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res).To(Equal(ctrl.Result{}))

		Expect(c.Get(ctx, sharedKey, ns)).To(Succeed())
		Expect(ns.Labels).To(HaveKeyWithValue(SharedResourcesNamespaceManagedByLabel, SharedResourcesNamespaceManagedByValue))
		Expect(ns.Labels).To(HaveKeyWithValue(sharedNamespaceEnforceLabel, "restricted"))
	})

	It("reconciles the managed labels when the namespace already exists", func() {
		existing := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: v1alpha1.SharedResourcesNamespace,
			Labels: map[string]string{
				"keep":                                 "yes",
				SharedResourcesNamespaceManagedByLabel: SharedResourcesNamespaceManagedByValue,
			},
		}}
		Expect(c.Create(ctx, existing)).To(Succeed())

		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: sharedKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res).To(Equal(ctrl.Result{}))

		ns := &corev1.Namespace{}
		Expect(c.Get(ctx, sharedKey, ns)).To(Succeed())
		Expect(ns.Labels).To(HaveKeyWithValue(SharedResourcesNamespaceManagedByLabel, SharedResourcesNamespaceManagedByValue))
		Expect(ns.Labels).To(HaveKeyWithValue(sharedNamespaceEnforceLabel, "restricted"))
		Expect(ns.Labels).To(HaveKeyWithValue("keep", "yes"))
	})

	It("does not recreate the namespace when the operator namespace is gone", func() {
		c = fakeclient.NewClientBuilder().WithScheme(scheme.Scheme).Build()
		r.Client = c

		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: sharedKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res).To(Equal(ctrl.Result{}))
		Expect(c.Get(ctx, sharedKey, &corev1.Namespace{})).ToNot(Succeed())
	})

	It("leaves an existing namespace that is not operator-managed unchanged", func() {
		existing := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name:   v1alpha1.SharedResourcesNamespace,
			Labels: map[string]string{"keep": "yes"},
		}}
		Expect(c.Create(ctx, existing)).To(Succeed())

		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: sharedKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res).To(Equal(ctrl.Result{}))

		ns := &corev1.Namespace{}
		Expect(c.Get(ctx, sharedKey, ns)).To(Succeed())
		Expect(ns.Labels).To(HaveKeyWithValue("keep", "yes"))
		Expect(ns.Labels).NotTo(HaveKey(SharedResourcesNamespaceManagedByLabel))
	})

	It("requeues while the namespace is terminating", func() {
		now := metav1.Now()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: sharedKey.Name, DeletionTimestamp: &now, Finalizers: []string{"test"}}}
		c = fakeclient.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(ns, operatorNamespace()).Build()
		r.Client = c
		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: sharedKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(EnsureSharedResourcesNamespace(ctx, c)).To(MatchError(ContainSubstring("terminating")))
	})

	It("reports read and creation failures", func() {
		for _, phase := range []string{"get", "create"} {
			c = fakeclient.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(operatorNamespace()).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if phase == "get" {
						return fmt.Errorf("read denied")
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					return fmt.Errorf("create denied")
				},
			}).Build()
			r.Client = c
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: sharedKey})
			Expect(err).To(HaveOccurred())
		}
	})

	It("ignores reconcile requests for unrelated namespaces", func() {
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "some-other-namespace"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res).To(Equal(ctrl.Result{}))

		// The shared-resources namespace must not have been created.
		ns := &corev1.Namespace{}
		Expect(c.Get(ctx, sharedKey, ns)).ToNot(Succeed())
	})
})

var _ = Describe("sharedNamespaceEventPredicate", func() {
	It("admits events for a terminating shared namespace and ignores other namespaces", func() {
		now := metav1.Now()
		shared := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name:              v1alpha1.SharedResourcesNamespace,
			DeletionTimestamp: &now,
			Finalizers:        []string{"test"},
		}}
		other := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "other"}}

		p := sharedNamespaceEventPredicate()
		Expect(p.Create(event.CreateEvent{Object: shared})).To(BeTrue())
		Expect(p.Update(event.UpdateEvent{ObjectOld: shared, ObjectNew: shared.DeepCopy()})).To(BeTrue())
		Expect(p.Delete(event.DeleteEvent{Object: shared})).To(BeTrue())
		Expect(p.Create(event.CreateEvent{Object: other})).To(BeFalse())
		Expect(p.Update(event.UpdateEvent{ObjectOld: other, ObjectNew: other.DeepCopy()})).To(BeFalse())
		Expect(p.Delete(event.DeleteEvent{Object: other})).To(BeFalse())
	})
})

var _ = Describe("EnsureSharedResourcesNamespace", func() {
	var (
		c         client.Client
		ctx       = context.Background()
		sharedKey = types.NamespacedName{Name: v1alpha1.SharedResourcesNamespace}
	)

	BeforeEach(func() {
		SetMCEManaged(false)
		c = fakeclient.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjects(operatorNamespace()).
			Build()
	})

	It("creates the namespace with the managed-by label when missing", func() {
		Expect(EnsureSharedResourcesNamespace(ctx, c)).To(Succeed())

		ns := &corev1.Namespace{}
		Expect(c.Get(ctx, sharedKey, ns)).To(Succeed())
		Expect(ns.Labels).To(HaveKeyWithValue(SharedResourcesNamespaceManagedByLabel, SharedResourcesNamespaceManagedByValue))
		Expect(ns.Labels).To(HaveKeyWithValue(sharedNamespaceEnforceLabel, "restricted"))
	})

	It("owns the namespace through the operator namespace for uninstall garbage collection", func() {
		Expect(EnsureSharedResourcesNamespace(ctx, c)).To(Succeed())

		ns := &corev1.Namespace{}
		Expect(c.Get(ctx, sharedKey, ns)).To(Succeed())
		Expect(ns.OwnerReferences).To(HaveLen(1))
		Expect(ns.OwnerReferences[0].APIVersion).To(Equal("v1"))
		Expect(ns.OwnerReferences[0].Kind).To(Equal("Namespace"))
		Expect(ns.OwnerReferences[0].Name).To(Equal(os.Getenv(operatorNamespaceEnv)))
		Expect(ns.OwnerReferences[0].UID).To(Equal(types.UID("operator-namespace-uid")))

		Expect(EnsureSharedResourcesNamespace(ctx, c)).To(Succeed())
		Expect(c.Get(ctx, sharedKey, ns)).To(Succeed())
		Expect(ns.OwnerReferences).To(HaveLen(1))
	})

	It("does not create the namespace when the operator namespace is gone", func() {
		c = fakeclient.NewClientBuilder().WithScheme(scheme.Scheme).Build()

		err := EnsureSharedResourcesNamespace(ctx, c)
		Expect(err).To(MatchError(ContainSubstring("operator namespace not found")))
		Expect(c.Get(ctx, sharedKey, &corev1.Namespace{})).ToNot(Succeed())
	})

	It("returns the creation-race signal so the workqueue can requeue", func() {
		calls := 0
		c = fakeclient.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(operatorNamespace()).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				calls++
				winner := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: sharedKey.Name, Labels: map[string]string{
					"keep":                                 "yes",
					SharedResourcesNamespaceManagedByLabel: SharedResourcesNamespaceManagedByValue,
				}}}
				Expect(c.Create(ctx, winner, opts...)).To(Succeed())
				return apierrors.NewAlreadyExists(corev1.Resource("namespaces"), sharedKey.Name)
			},
		}).Build()
		Expect(EnsureSharedResourcesNamespace(ctx, c)).To(MatchError(ErrSharedResourcesNamespaceCreated))
		Expect(calls).To(Equal(1))

		// The requeued pass re-reads the winning namespace and reconciles its labels.
		Expect(EnsureSharedResourcesNamespace(ctx, c)).To(Succeed())
		Expect(calls).To(Equal(1))
		ns := &corev1.Namespace{}
		Expect(c.Get(ctx, sharedKey, ns)).To(Succeed())
		Expect(ns.Labels).To(HaveKeyWithValue("keep", "yes"))
		Expect(ns.Labels).To(HaveKeyWithValue(sharedNamespaceEnforceLabel, "restricted"))
	})

	It("is idempotent when the namespace already exists", func() {
		Expect(EnsureSharedResourcesNamespace(ctx, c)).To(Succeed())
		Expect(EnsureSharedResourcesNamespace(ctx, c)).To(Succeed())

		ns := &corev1.Namespace{}
		Expect(c.Get(ctx, sharedKey, ns)).To(Succeed())
	})

	It("refuses to adopt an existing namespace without the operator managed-by label", func() {
		existing := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name:   v1alpha1.SharedResourcesNamespace,
			Labels: map[string]string{"keep": "yes"},
		}}
		Expect(c.Create(ctx, existing)).To(Succeed())

		err := EnsureSharedResourcesNamespace(ctx, c)
		Expect(err).To(MatchError(ContainSubstring("not managed")))

		ns := &corev1.Namespace{}
		Expect(c.Get(ctx, sharedKey, ns)).To(Succeed())
		Expect(ns.Labels).To(HaveKeyWithValue("keep", "yes"))
		Expect(ns.Labels).NotTo(HaveKey(SharedResourcesNamespaceManagedByLabel))
	})

	It("reconciles the enforce label when the operator managed-by label is present", func() {
		existing := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: v1alpha1.SharedResourcesNamespace,
			Labels: map[string]string{
				"keep":                                 "yes",
				SharedResourcesNamespaceManagedByLabel: SharedResourcesNamespaceManagedByValue,
			},
		}}
		Expect(c.Create(ctx, existing)).To(Succeed())

		Expect(EnsureSharedResourcesNamespace(ctx, c)).To(Succeed())

		ns := &corev1.Namespace{}
		Expect(c.Get(ctx, sharedKey, ns)).To(Succeed())
		Expect(ns.Labels).To(HaveKeyWithValue("keep", "yes"))
		Expect(ns.Labels).To(HaveKeyWithValue(sharedNamespaceEnforceLabel, "restricted"))
	})
})

var _ = Describe("EnsureSharedResourcesNamespace with MultiClusterEngine", func() {
	var (
		c         client.Client
		ctx       = context.Background()
		sharedKey = types.NamespacedName{Name: v1alpha1.SharedResourcesNamespace}
	)

	BeforeEach(func() {
		SetMCEManaged(true)
	})

	AfterEach(func() {
		SetMCEManaged(false)
	})

	It("owns the namespace through the MCE CR", func() {
		c = mceListClient([]unstructured.Unstructured{*newMultiClusterEngine("mce", "mce-uid", false)})

		Expect(EnsureSharedResourcesNamespace(ctx, c)).To(Succeed())

		ns := &corev1.Namespace{}
		Expect(c.Get(ctx, sharedKey, ns)).To(Succeed())
		Expect(ns.OwnerReferences).To(HaveLen(1))
		Expect(ns.OwnerReferences[0].APIVersion).To(Equal("multicluster.openshift.io/v1"))
		Expect(ns.OwnerReferences[0].Kind).To(Equal("MultiClusterEngine"))
		Expect(ns.OwnerReferences[0].Name).To(Equal("mce"))
		Expect(ns.OwnerReferences[0].UID).To(Equal(types.UID("mce-uid")))
	})

	It("maps MCE lifecycle events to the shared namespace", func() {
		reqs := sharedNamespaceReconcileRequest(ctx, newMultiClusterEngine("mce", "mce-uid", false))
		Expect(reqs).To(HaveLen(1))
		Expect(reqs[0].NamespacedName).To(Equal(sharedKey))
	})

	It("replaces the previous operator namespace owner with the MCE owner", func() {
		SetMCEManaged(true)
		c = mceListClient([]unstructured.Unstructured{*newMultiClusterEngine("mce", "mce-uid", false)})
		thirdParty := metav1.OwnerReference{
			APIVersion: "example.com/v1",
			Kind:       "Widget",
			Name:       "keep-me",
			UID:        "keep-uid",
		}
		shared := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: v1alpha1.SharedResourcesNamespace,
			Labels: map[string]string{
				SharedResourcesNamespaceManagedByLabel: SharedResourcesNamespaceManagedByValue,
			},
			OwnerReferences: []metav1.OwnerReference{
				thirdParty,
				{
					APIVersion: "v1",
					Kind:       "Namespace",
					Name:       os.Getenv(operatorNamespaceEnv),
					UID:        "operator-namespace-uid",
				},
			},
		}}
		Expect(c.Create(ctx, shared)).To(Succeed())

		Expect(EnsureSharedResourcesNamespace(ctx, c)).To(Succeed())

		actual := &corev1.Namespace{}
		Expect(c.Get(ctx, sharedKey, actual)).To(Succeed())
		Expect(actual.OwnerReferences).To(ConsistOf(
			thirdParty,
			metav1.OwnerReference{
				APIVersion: multiClusterEngineGVK.GroupVersion().String(),
				Kind:       multiClusterEngineGVK.Kind,
				Name:       "mce",
				UID:        "mce-uid",
			},
		))
	})

	It("does not create the namespace when the MCE CR is gone", func() {
		c = mceListClient(nil)

		err := EnsureSharedResourcesNamespace(ctx, c)
		Expect(err).To(MatchError(ContainSubstring("MultiClusterEngine not found")))
		Expect(c.Get(ctx, sharedKey, &corev1.Namespace{})).ToNot(Succeed())
	})

	It("does not create the namespace when the MCE CR is terminating", func() {
		c = mceListClient([]unstructured.Unstructured{*newMultiClusterEngine("mce", "mce-uid", true)})

		err := EnsureSharedResourcesNamespace(ctx, c)
		Expect(err).To(MatchError(ContainSubstring("terminating")))
		Expect(c.Get(ctx, sharedKey, &corev1.Namespace{})).ToNot(Succeed())
	})
})

var _ = Describe("DetectMCEManaged", func() {
	It("returns false when the MCE API is absent", func() {
		managed, err := DetectMCEManaged(meta.NewDefaultRESTMapper(nil))
		Expect(err).NotTo(HaveOccurred())
		Expect(managed).To(BeFalse())
	})

	It("returns true when the MCE API is present", func() {
		mapper := meta.NewDefaultRESTMapper(nil)
		mapper.Add(multiClusterEngineGVK, meta.RESTScopeRoot)

		managed, err := DetectMCEManaged(mapper)
		Expect(err).NotTo(HaveOccurred())
		Expect(managed).To(BeTrue())
	})
})

func mceListClient(items []unstructured.Unstructured) client.Client {
	return fakeclient.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(operatorNamespace()).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				ul, ok := list.(*unstructured.UnstructuredList)
				if !ok || ul.GroupVersionKind().Group != multiClusterEngineGVK.Group {
					return c.List(ctx, list, opts...)
				}
				ul.Items = items
				return nil
			},
		}).Build()
}

func newMultiClusterEngine(name, uid string, terminating bool) *unstructured.Unstructured {
	mce := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "multicluster.openshift.io/v1",
		"kind":       "MultiClusterEngine",
		"metadata": map[string]interface{}{
			"name": name,
			"uid":  uid,
		},
	}}
	if terminating {
		mce.SetDeletionTimestamp(&metav1.Time{Time: time.Now()})
	}
	return mce
}
