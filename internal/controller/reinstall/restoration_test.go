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

package reinstall

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
	"github.com/stolostron/siteconfig/internal/controller/configuration"
	"github.com/stolostron/siteconfig/internal/controller/deletion"
	cierrors "github.com/stolostron/siteconfig/internal/controller/errors"
	"github.com/stolostron/siteconfig/internal/controller/restoration"
)

var _ = Describe("reinstall restoration", func() {
	var (
		ctx      = context.Background()
		log      = zap.NewNop()
		c        client.WithWatch
		instance *v1alpha1.ClusterInstance
		live     *unstructured.Unstructured
		handler  *ReinstallHandler
	)
	BeforeEach(func() {
		instance = &v1alpha1.ClusterInstance{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "test", UID: "ci-uid"},
			Spec:   v1alpha1.ClusterInstanceSpec{Reinstall: &v1alpha1.ReinstallSpec{Generation: "two"}},
			Status: v1alpha1.ClusterInstanceStatus{Reinstall: &v1alpha1.ReinstallStatus{}},
		}
		live = &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]interface{}{"name": "borrowed", "namespace": "test"},
			"data":     map[string]interface{}{"key": "old"},
		}}
		rendered, err := ci.NewRenderedObject(live.Object)
		Expect(err).NotTo(HaveOccurred())
		instance.Status.ManifestsRendered = []v1alpha1.ManifestReference{*rendered.ManifestReference()}
		setReinstallStatusCondition(instance, *reinstallRenderedManifestsDeletedConditionStatus(
			metav1.ConditionFalse, v1alpha1.InProgress, "Deleting"))
		c = fake.NewClientBuilder().WithScheme(scheme.Scheme).WithReturnManagedFields().
			WithStatusSubresource(instance).WithObjects(instance).Build()
		Expect(c.Create(ctx, live)).To(Succeed())
		desired := live.DeepCopy()
		desired.SetResourceVersion("")
		desired.SetLabels(map[string]string{ci.OwnedByLabel: "test_cluster"})
		Expect(unstructured.SetNestedField(desired.Object, "new", "data", "key")).To(Succeed())
		Expect(restoration.Apply(ctx, c, instance, live, desired, "siteconfig-controller")).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		handler = &ReinstallHandler{Client: c, Logger: log, DeletionHandler: &deletion.DeletionHandler{Client: c, Logger: log}}
	})
	// prepareRequest advances the reinstall request to its cleanup task so that
	// ProcessRequest, which owns the pause decision, can be exercised directly.
	prepareRequest := func() {
		configStore, err := configuration.NewConfigurationStore(configuration.NewDefaultConfiguration())
		Expect(err).NotTo(HaveOccurred())
		configStore.SetAllowReinstalls(true)
		handler.ConfigStore = configStore
		instance.Spec.Reinstall.PreservationMode = v1alpha1.PreservationModeNone
		Expect(c.Update(ctx, instance)).To(Succeed())
		instance.Status.Reinstall.InProgressGeneration = instance.Spec.Reinstall.Generation
		instance.Status.Reinstall.RequestStartTime = metav1.Now()
		setReinstallStatusCondition(instance, *reinstallRequestProcessedConditionStatus(
			metav1.ConditionFalse, v1alpha1.InProgress, "In progress"))
		setReinstallStatusCondition(instance, *reinstallRequestValidatedConditionStatus(
			metav1.ConditionTrue, v1alpha1.Completed, "Valid reinstall request"))
		setReinstallStatusCondition(instance, *reinstallPreservationDataBackedupConditionStatus(
			metav1.ConditionFalse, v1alpha1.PreservationNotRequired, "PreservationMode is set to None."))
		setReinstallStatusCondition(instance, *reinstallClusterIdentityDataDetectedConditionStatus(
			metav1.ConditionFalse, v1alpha1.PreservationNotRequired, "PreservationMode is set to None."))
		Expect(c.Status().Update(ctx, instance)).To(Succeed())
	}
	It("persists a restoration-specific pause reason through the reinstall request", func() {
		prepareRequest()
		base := live.DeepCopy()
		annotations := live.GetAnnotations()
		annotations[restoration.Annotation] = "{"
		live.SetAnnotations(annotations)
		Expect(c.Patch(ctx, live, client.MergeFrom(base))).To(Succeed())

		_, err := handler.ProcessRequest(ctx, instance)
		Expect(cierrors.IsRestorationConflictError(err)).To(BeTrue())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed())
		Expect(instance.IsPaused()).To(BeTrue())
		Expect(instance.Status.Paused).NotTo(BeNil())
		Expect(instance.Status.Paused.Reason).To(And(
			ContainSubstring("cannot restore resource (ConfigMap:test/borrowed)"),
			ContainSubstring("missing or invalid recovery record"),
		))
		condition := findReinstallStatusCondition(instance, v1alpha1.ReinstallRenderedManifestsDeleted)
		Expect(condition.Reason).To(Equal(string(v1alpha1.RestorationFailed)))
		Expect(instance.Status.ManifestsRendered).To(HaveLen(1))
		Expect(instance.Status.ManifestsRendered[0].Status).To(Equal(v1alpha1.ManifestRestorationFailure))
	})

	It("retries a failed restoration instead of advancing past cleanup", func() {
		base := live.DeepCopy()
		recoveryRecord := live.GetAnnotations()[restoration.Annotation]
		Expect(unstructured.SetNestedField(live.Object, "external", "data", "key")).To(Succeed())
		annotations := live.GetAnnotations()
		annotations[restoration.Annotation] = "{"
		live.SetAnnotations(annotations)
		Expect(c.Patch(ctx, live, client.MergeFrom(base))).To(Succeed())
		_, err := handler.ensureRenderedManifestsAreDeleted(ctx, log, instance)
		Expect(cierrors.IsRestorationConflictError(err)).To(BeTrue())
		condition := findReinstallStatusCondition(instance, v1alpha1.ReinstallRenderedManifestsDeleted)
		Expect(condition.Reason).To(Equal(string(v1alpha1.RestorationFailed)))
		Expect(instance.Status.ManifestsRendered).To(HaveLen(1))
		Expect(instance.Status.ManifestsRendered[0].Status).To(Equal(v1alpha1.ManifestRestorationFailure))
		base = live.DeepCopy()
		annotations = live.GetAnnotations()
		annotations[restoration.Annotation] = recoveryRecord
		live.SetAnnotations(annotations)
		Expect(c.Patch(ctx, live, client.MergeFrom(base))).To(Succeed())
		_, err = handler.ensureRenderedManifestsAreDeleted(ctx, log, instance)
		Expect(err).NotTo(HaveOccurred())
		condition = findReinstallStatusCondition(instance, v1alpha1.ReinstallRenderedManifestsDeleted)
		Expect(condition.Reason).To(Equal(string(v1alpha1.Completed)))
		Expect(instance.Status.ManifestsRendered).To(BeEmpty())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		value, _, err := unstructured.NestedString(live.Object, "data", "key")
		Expect(err).NotTo(HaveOccurred())
		Expect(value).To(Equal("old"))
	})
	It("requeues transient restoration errors without triggering the reinstall pause path", func() {
		prepareRequest()
		failRestore := true
		handler.DeletionHandler.Client = interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if failRestore {
					return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, live.GetName(), fmt.Errorf("concurrent write"))
				}
				return inner.Patch(ctx, obj, patch, opts...)
			},
		})
		result, err := handler.ProcessRequest(ctx, instance)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed())
		Expect(instance.IsPaused()).To(BeFalse())
		Expect(instance.Status.Paused).To(BeNil())
		condition := findReinstallStatusCondition(instance, v1alpha1.ReinstallRenderedManifestsDeleted)
		Expect(condition.Reason).To(Equal(string(v1alpha1.InProgress)))
		Expect(instance.Status.ManifestsRendered).To(HaveLen(1))
		Expect(instance.Status.ManifestsRendered[0].Status).To(Equal(v1alpha1.ManifestRestorationFailure))

		// Once the API error clears, the next requeue resumes cleanup without
		// any unpause.
		failRestore = false
		for range 5 {
			if condition.Reason == string(v1alpha1.Completed) {
				break
			}
			_, err = handler.ProcessRequest(ctx, instance)
			Expect(err).NotTo(HaveOccurred())
			Expect(c.Get(ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed())
			condition = findReinstallStatusCondition(instance, v1alpha1.ReinstallRenderedManifestsDeleted)
		}
		Expect(condition.Reason).To(Equal(string(v1alpha1.Completed)))
		Expect(instance.IsPaused()).To(BeFalse())
		Expect(instance.Status.ManifestsRendered).To(BeEmpty())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(live.Object["data"]).To(Equal(map[string]interface{}{"key": "old"}))
		Expect(restoration.HasRecord(live)).To(BeFalse())
	})
	It("clears a transient restoration error once restoration succeeds while cleanup is pending", func() {
		pending := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]interface{}{"name": "pending", "namespace": "test",
				"labels":     map[string]interface{}{ci.OwnedByLabel: "test_cluster"},
				"finalizers": []interface{}{"example.com/cleanup"}},
		}}
		Expect(c.Create(ctx, pending)).To(Succeed())
		rendered, err := ci.NewRenderedObject(pending.Object)
		Expect(err).NotTo(HaveOccurred())
		instance.Status.ManifestsRendered = append(instance.Status.ManifestsRendered, *rendered.ManifestReference())
		Expect(c.Status().Update(ctx, instance)).To(Succeed())
		handler.DeletionHandler.Client = interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, live.GetName(), fmt.Errorf("concurrent write"))
			},
		})
		_, err = handler.ensureRenderedManifestsAreDeleted(ctx, log, instance)
		Expect(err).NotTo(HaveOccurred())
		condition := findReinstallStatusCondition(instance, v1alpha1.ReinstallRenderedManifestsDeleted)
		Expect(condition.Reason).To(Equal(string(v1alpha1.InProgress)))
		Expect(condition.Message).To(ContainSubstring("Conflict (HTTP 409)"))

		handler.DeletionHandler.Client = c
		_, err = handler.ensureRenderedManifestsAreDeleted(ctx, log, instance)
		Expect(err).NotTo(HaveOccurred())
		condition = findReinstallStatusCondition(instance, v1alpha1.ReinstallRenderedManifestsDeleted)
		Expect(condition.Reason).To(Equal(string(v1alpha1.InProgress)))
		Expect(condition.Message).To(Equal("Rendered manifests are being deleted"))
		Expect(instance.Status.ManifestsRendered).To(HaveLen(1))
		Expect(instance.Status.ManifestsRendered[0].Name).To(Equal("pending"))
	})
	It("does not let a transient restoration error mask another deletion failure", func() {
		created := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]interface{}{"name": "created", "namespace": "test",
				"labels": map[string]interface{}{ci.OwnedByLabel: "test_cluster"}},
		}}
		Expect(c.Create(ctx, created)).To(Succeed())
		rendered, err := ci.NewRenderedObject(created.Object)
		Expect(err).NotTo(HaveOccurred())
		instance.Status.ManifestsRendered = append(instance.Status.ManifestsRendered, *rendered.ManifestReference())
		Expect(c.Status().Update(ctx, instance)).To(Succeed())
		handler.DeletionHandler.Client = interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, live.GetName(), fmt.Errorf("concurrent write"))
			},
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, created.GetName(), fmt.Errorf("denied"))
			},
		})
		_, err = handler.ensureRenderedManifestsAreDeleted(ctx, log, instance)
		Expect(cierrors.IsRestorationError(err)).To(BeTrue())
		Expect(err).To(MatchError(ContainSubstring("denied")))
		condition := findReinstallStatusCondition(instance, v1alpha1.ReinstallRenderedManifestsDeleted)
		Expect(condition.Reason).To(Equal(string(v1alpha1.Failed)))
	})
	It("leaves the restored resource alone when retrying after status writes fail", func() {
		failStatus := true
		guarded := interceptor.NewClient(c, interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, inner client.Client, subresource string, obj client.Object,
				patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if failStatus {
					return fmt.Errorf("status unavailable")
				}
				return inner.SubResource(subresource).Patch(ctx, obj, patch, opts...)
			},
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				Fail("reinstall must never delete the borrowed resource")
				return nil
			},
		})
		handler.Client, handler.DeletionHandler.Client = guarded, guarded
		_, err := handler.ensureRenderedManifestsAreDeleted(ctx, log, instance)
		Expect(err).To(MatchError(ContainSubstring("status unavailable")))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(live.Object["data"]).To(Equal(map[string]interface{}{"key": "old"}))
		Expect(restoration.HasRecord(live)).To(BeFalse())
		Expect(ci.GetOwner(live)).To(BeEmpty())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed())
		Expect(instance.Status.ManifestsRendered).To(HaveLen(1))
		failStatus = false
		_, err = handler.ensureRenderedManifestsAreDeleted(ctx, log, instance)
		Expect(err).NotTo(HaveOccurred())
		Expect(instance.Status.ManifestsRendered).To(BeEmpty())
		condition := findReinstallStatusCondition(instance, v1alpha1.ReinstallRenderedManifestsDeleted)
		Expect(condition.Reason).To(Equal(string(v1alpha1.Completed)))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(live.Object["data"]).To(Equal(map[string]interface{}{"key": "old"}))
	})
})
