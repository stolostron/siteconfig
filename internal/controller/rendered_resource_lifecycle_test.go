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

package controller

import (
	"bytes"
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
	"github.com/stolostron/siteconfig/internal/controller/deletion"
	cierrors "github.com/stolostron/siteconfig/internal/controller/errors"
	"github.com/stolostron/siteconfig/internal/controller/restoration"
)

var _ = Describe("adopted resource lifecycle", func() {
	var (
		ctx            = context.Background()
		log            = zap.NewNop()
		c              client.WithWatch
		instance       *v1alpha1.ClusterInstance
		desired        *unstructured.Unstructured
		rendered       *ci.RenderedObject
		reconciler     *ClusterInstanceReconciler
		recoveryRecord string
	)
	refresh := func() { Expect(c.Get(ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed()) }
	setValue := func(value string) {
		live := desired.DeepCopy()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		base := live.DeepCopy()
		Expect(unstructured.SetNestedField(live.Object, value, "data", "key")).To(Succeed())
		Expect(c.Patch(ctx, live, client.MergeFrom(base))).To(Succeed())
	}
	setRecord := func(record string) {
		live := desired.DeepCopy()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		base := live.DeepCopy()
		annotations := live.GetAnnotations()
		annotations[restoration.Annotation] = record
		live.SetAnnotations(annotations)
		Expect(c.Patch(ctx, live, client.MergeFrom(base))).To(Succeed())
	}
	expectRestored := func() {
		live := desired.DeepCopy()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		value, _, err := unstructured.NestedString(live.Object, "data", "key")
		Expect(err).NotTo(HaveOccurred())
		Expect(value).To(Equal("old"))
		Expect(ci.GetOwner(live)).To(BeEmpty())
		Expect(restoration.HasRecord(live)).To(BeFalse())
	}
	BeforeEach(func() {
		instance = &v1alpha1.ClusterInstance{ObjectMeta: metav1.ObjectMeta{
			Name: "cluster", Namespace: "test", UID: "ci-uid", Finalizers: []string{clusterInstanceFinalizer},
		}}
		desired = &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]interface{}{"name": "borrowed", "namespace": "test"},
			"data":     map[string]interface{}{"key": "old"},
		}}
		c = fake.NewClientBuilder().WithScheme(scheme.Scheme).WithReturnManagedFields().
			WithStatusSubresource(instance).WithObjects(instance).Build()
		Expect(c.Create(ctx, desired.DeepCopy())).To(Succeed())
		Expect(unstructured.SetNestedField(desired.Object, "new", "data", "key")).To(Succeed())
		_, err := applyRenderedObject(ctx, c, log, instance, *desired)
		Expect(err).NotTo(HaveOccurred())
		live := desired.DeepCopy()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		recoveryRecord = live.GetAnnotations()[restoration.Annotation]
		rendered, err = ci.NewRenderedObject(desired.Object)
		Expect(err).NotTo(HaveOccurred())
		refresh()
		instance.Status.ManifestsRendered = []v1alpha1.ManifestReference{*rendered.ManifestReference()}
		Expect(c.Status().Update(ctx, instance)).To(Succeed())
		reconciler = &ClusterInstanceReconciler{Client: c, Log: log,
			DeletionHandler: &deletion.DeletionHandler{Client: c, Logger: log}}
	})
	DescribeTable("checks ownership before deleting an immutable adopted ConfigMap", func(owner string, owned bool) {
		live := desired.DeepCopy()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		live.Object["immutable"] = true
		live.SetLabels(map[string]string{ci.OwnedByLabel: owner})
		// Cleanup must not attempt to decode or restore even a damaged record.
		live.SetAnnotations(map[string]string{restoration.Annotation: "{"})
		Expect(c.Update(ctx, live)).To(Succeed())
		var logs bytes.Buffer
		logger := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
			zapcore.AddSync(&logs), zap.WarnLevel))
		handler := &deletion.DeletionHandler{Client: c, Logger: logger}
		_, err := handler.DeleteObject(ctx, instance, *rendered, nil)
		if owned {
			Expect(err).NotTo(HaveOccurred())
			Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(live), live))).To(BeTrue())
		} else {
			Expect(cierrors.IsNotOwnedObject(err)).To(BeTrue())
			Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		}
		Expect(logs.String()).To(ContainSubstring("Skipping restoration for immutable ConfigMap"))
	},
		Entry("our resource", "test_cluster", true),
		Entry("another ClusterInstance's resource", "test_other", false),
		Entry("an unclaimed resource", "", false),
	)
	It("reports restoration conflicts during validation and apply without pausing", func() {
		setRecord("{")
		objects := []ci.RenderedObject{*rendered}
		_, err := reconciler.validateRenderedManifests(ctx, log, instance, objects)
		Expect(cierrors.IsRestorationConflictError(err)).To(BeTrue())
		_, err = reconciler.applyRenderedManifests(ctx, log, instance, objects)
		Expect(cierrors.IsRestorationConflictError(err)).To(BeTrue())
		refresh()
		Expect(instance.IsPaused()).To(BeFalse())
		Expect(instance.Status.Paused).To(BeNil())
		Expect(instance.Status.ManifestsRendered).To(HaveLen(1))
		Expect(instance.Status.ManifestsRendered[0].Status).To(Equal(v1alpha1.ManifestRenderedFailure))
	})
	It("releases a resource whose ownership label was removed without restoring it", func() {
		live := desired.DeepCopy()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		base := live.DeepCopy()
		unstructured.RemoveNestedField(live.Object, "metadata", "labels", ci.OwnedByLabel)
		Expect(c.Patch(ctx, live, client.MergeFrom(base))).To(Succeed())
		Expect(c.Delete(ctx, instance)).To(Succeed())
		refresh()
		_, err := reconciler.handleFinalizer(ctx, log, instance)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(instance), instance))).To(BeTrue())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		value, _, err := unstructured.NestedString(live.Object, "data", "key")
		Expect(err).NotTo(HaveOccurred())
		Expect(value).To(Equal("new"))
		Expect(ci.GetOwner(live)).To(BeEmpty())
		Expect(restoration.HasRecord(live)).To(BeFalse())
	})
	DescribeTable("waits for an adopted resource that another actor is deleting", func(owner string) {
		live := desired.DeepCopy()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		base := live.DeepCopy()
		live.SetFinalizers([]string{"example.com/cleanup"})
		if owner == "" {
			unstructured.RemoveNestedField(live.Object, "metadata", "labels", ci.OwnedByLabel)
		}
		Expect(c.Patch(ctx, live, client.MergeFrom(base))).To(Succeed())
		Expect(c.Delete(ctx, live)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		terminating := live.DeepCopy()
		handler := &deletion.DeletionHandler{Client: interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				Fail("cleanup must not restore a resource that is already being deleted")
				return nil
			},
		}), Logger: log}
		deleted, err := handler.DeleteObject(ctx, instance, *rendered, ptr.To(time.Hour))
		Expect(err).NotTo(HaveOccurred())
		Expect(deleted).To(BeFalse())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(live.Object).To(Equal(terminating.Object))
		_, err = handler.DeleteObject(ctx, instance, *rendered, ptr.To(time.Duration(0)))
		Expect(cierrors.IsDeletionTimeoutError(err)).To(BeTrue())
	},
		Entry("still claimed by this ClusterInstance", "test_cluster"),
		Entry("ownership label removed", ""),
	)
	It("drops a stale reference to a terminating resource another ClusterInstance claims", func() {
		live := desired.DeepCopy()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		base := live.DeepCopy()
		live.SetFinalizers([]string{"example.com/cleanup"})
		live.SetLabels(map[string]string{ci.OwnedByLabel: "test_other"})
		Expect(c.Patch(ctx, live, client.MergeFrom(base))).To(Succeed())
		Expect(c.Delete(ctx, live)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		terminating := live.DeepCopy()
		guarded := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				Fail("cleanup must not touch another ClusterInstance's resource")
				return nil
			},
		})
		handler := &deletion.DeletionHandler{Client: guarded, Logger: log}
		_, err := handler.DeleteObject(ctx, instance, *rendered, ptr.To(time.Hour))
		Expect(cierrors.IsNotOwnedObject(err)).To(BeTrue())
		completed, err := handler.DeleteRenderedObjects(ctx, instance, nil, ptr.To(time.Hour))
		Expect(err).NotTo(HaveOccurred())
		Expect(completed).To(BeTrue())
		Expect(instance.Status.ManifestsRendered).To(BeEmpty())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(live.Object).To(Equal(terminating.Object))
	})
	It("retains the finalizer for a damaged record and restores after repair and unpause", func() {
		setValue("external")
		setRecord("{")
		Expect(c.Delete(ctx, instance)).To(Succeed())
		refresh()
		_, err := reconciler.handleFinalizer(ctx, log, instance)
		Expect(cierrors.IsRestorationConflictError(err)).To(BeTrue())
		refresh()
		Expect(instance.IsPaused()).To(BeTrue())
		Expect(instance.Status.Paused).NotTo(BeNil())
		Expect(instance.Status.Paused.Reason).To(And(
			ContainSubstring("cannot restore resource (ConfigMap:test/borrowed)"),
			ContainSubstring("missing or invalid recovery record"),
		))
		Expect(instance.Finalizers).To(ContainElement(clusterInstanceFinalizer))
		Expect(instance.Status.ManifestsRendered).To(HaveLen(1))
		Expect(instance.Status.ManifestsRendered[0].Status).To(Equal(v1alpha1.ManifestRestorationFailure))
		result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(instance)})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.IsZero()).To(BeTrue())
		setRecord(recoveryRecord)
		Expect(ci.RemovePause(ctx, c, log, instance)).To(Succeed())
		_, err = reconciler.handleFinalizer(ctx, log, instance)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(instance), instance))).To(BeTrue())
		expectRestored()
	})
	DescribeTable("retries cleanup safely when persisting manifest status fails", func(finalizing bool) {
		if finalizing {
			Expect(c.Delete(ctx, instance)).To(Succeed())
			refresh()
		}
		cleanup := func() error {
			if finalizing {
				_, err := reconciler.handleFinalizer(ctx, log, instance)
				return err
			}
			_, err := reconciler.pruneManifests(ctx, log, instance, []ci.RenderedObject{*rendered})
			return err
		}
		failStatus := true
		failing := interceptor.NewClient(c, interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, inner client.Client, subresource string, obj client.Object,
				patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if failStatus {
					return fmt.Errorf("status unavailable")
				}
				return inner.SubResource(subresource).Patch(ctx, obj, patch, opts...)
			},
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				Fail("cleanup must never delete the borrowed resource")
				return nil
			},
		})
		reconciler.DeletionHandler.Client = failing
		Expect(cleanup()).To(MatchError(ContainSubstring("status unavailable")))
		expectRestored()
		refresh()
		Expect(instance.Finalizers).To(ContainElement(clusterInstanceFinalizer))
		Expect(instance.Status.ManifestsRendered).To(HaveLen(1))
		failStatus = false
		Expect(cleanup()).To(Succeed())
		expectRestored()
		if finalizing {
			Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(instance), instance))).To(BeTrue())
		} else {
			refresh()
			Expect(instance.Status.ManifestsRendered).To(BeEmpty())
		}
	},
		Entry("finalization", true),
		Entry("pruning", false),
	)
	It("pauses pruning for a damaged record and completes it after repair", func() {
		setValue("external")
		setRecord("{")
		done, err := reconciler.pruneManifests(ctx, log, instance, []ci.RenderedObject{*rendered})
		Expect(done).To(BeFalse())
		Expect(cierrors.IsRestorationConflictError(err)).To(BeTrue())
		refresh()
		Expect(instance.IsPaused()).To(BeTrue())
		Expect(instance.Status.Paused).NotTo(BeNil())
		Expect(instance.Status.Paused.Reason).To(And(
			ContainSubstring("cannot restore resource (ConfigMap:test/borrowed)"),
			ContainSubstring("missing or invalid recovery record"),
		))
		Expect(instance.Status.ManifestsRendered).To(HaveLen(1))
		Expect(instance.Status.ManifestsRendered[0].Status).To(Equal(v1alpha1.ManifestRestorationFailure))
		setRecord(recoveryRecord)
		Expect(ci.RemovePause(ctx, c, log, instance)).To(Succeed())
		done, err = reconciler.pruneManifests(ctx, log, instance, []ci.RenderedObject{*rendered})
		Expect(err).NotTo(HaveOccurred())
		Expect(done).To(BeTrue())
		refresh()
		Expect(instance.Status.ManifestsRendered).To(BeEmpty())
		expectRestored()
	})
	It("finalizes despite an externally changed field without pausing", func() {
		setValue("external")
		Expect(c.Delete(ctx, instance)).To(Succeed())
		refresh()
		_, err := reconciler.handleFinalizer(ctx, log, instance)
		Expect(err).NotTo(HaveOccurred())
		Expect(instance.IsPaused()).To(BeFalse())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(instance), instance))).To(BeTrue())
		expectRestored()
	})
})
