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
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
)

var _ = Describe("rendered resource claims", func() {
	var (
		ctx      = context.Background()
		log      = zap.NewNop()
		instance *v1alpha1.ClusterInstance
		desired  *unstructured.Unstructured
		c        client.Client
	)
	BeforeEach(func() {
		instance = &v1alpha1.ClusterInstance{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "test", UID: types.UID("ci-uid")}}
		desired = &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]interface{}{"name": "resource", "namespace": "test"},
			"data":     map[string]interface{}{"key": "desired"},
		}}
		c = fake.NewClientBuilder().WithScheme(scheme.Scheme).WithReturnManagedFields().Build()
	})
	It("rejects a competing claim without modifying the resource", func() {
		live := desired.DeepCopy()
		live.SetLabels(map[string]string{ci.OwnedByLabel: "test_other"})
		Expect(c.Create(ctx, live)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		before := live.DeepCopy()
		_, err := applyRenderedObject(ctx, c, log, instance, *desired)
		Expect(err).To(MatchError(ContainSubstring("not the owner")))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(live.Object).To(Equal(before.Object))
	})
	It("allows an unclaimed resource and subsequent applies by the same ClusterInstance", func() {
		live := desired.DeepCopy()
		Expect(c.Create(ctx, live)).To(Succeed())
		for range 2 {
			_, err := applyRenderedObject(ctx, c, log, instance, *desired)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(ci.GetOwner(live)).To(Equal("test_cluster"))
		Expect(desired.GetLabels()).To(BeEmpty())
	})
	It("creates an absent resource and tracks fields omitted from later applies", func() {
		_, err := applyRenderedObject(ctx, c, log, instance, *desired)
		Expect(err).NotTo(HaveOccurred())
		delete(desired.Object, "data")
		_, err = applyRenderedObject(ctx, c, log, instance, *desired)
		Expect(err).NotTo(HaveOccurred())
		live := desired.DeepCopy()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(live.Object).NotTo(HaveKey("data"))
	})
	It("does not adopt a competing creator after a NotFound read", func() {
		racing := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			Create: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				other := desired.DeepCopy()
				other.SetLabels(map[string]string{ci.OwnedByLabel: "test_other"})
				Expect(inner.Create(ctx, other)).To(Succeed())
				return inner.Create(ctx, obj, opts...)
			},
		})
		_, err := applyRenderedObject(ctx, racing, log, instance, *desired)
		Expect(apierrors.IsAlreadyExists(err)).To(BeTrue())
		live := desired.DeepCopy()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(ci.GetOwner(live)).To(Equal("test_other"))
	})
	It("rejects a claim that admission assigns to another owner on create", func() {
		mutating := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			Create: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				obj.SetLabels(map[string]string{ci.OwnedByLabel: "test_other"})
				return inner.Create(ctx, obj, opts...)
			},
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				Fail("a resource claimed by another owner must not be patched")
				return nil
			},
		})
		_, err := applyRenderedObject(ctx, mutating, log, instance, *desired)
		Expect(err).To(MatchError(ContainSubstring("resource claim rejected")))
		live := desired.DeepCopy()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(ci.GetOwner(live)).To(Equal("test_other"))
	})
	It("guards the apply with the resource version used to check ownership", func() {
		live := desired.DeepCopy()
		Expect(c.Create(ctx, live)).To(Succeed())
		observed := live.GetResourceVersion()
		applied := false
		racing := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				Expect(obj.GetResourceVersion()).To(Equal(observed))
				// Adoption previews the apply first. Let the preview through so
				// the real request, which must carry the same guard, is reached.
				patchOptions := (&client.PatchOptions{}).ApplyOptions(opts)
				if len(patchOptions.DryRun) > 0 {
					return inner.Patch(ctx, obj, patch, opts...)
				}
				applied = true
				live.SetLabels(map[string]string{ci.OwnedByLabel: "test_other"})
				Expect(inner.Update(ctx, live)).To(Succeed())
				return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), fmt.Errorf("stale version"))
			},
		})
		_, err := applyRenderedObject(ctx, racing, log, instance, *desired)
		Expect(apierrors.IsConflict(err)).To(BeTrue())
		Expect(applied).To(BeTrue())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(ci.GetOwner(live)).To(Equal("test_other"))
	})
	It("propagates read errors without attempting a write", func() {
		failing := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return fmt.Errorf("read failed")
			},
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				Fail("unexpected write")
				return nil
			},
		})
		_, err := applyRenderedObject(ctx, failing, log, instance, *desired)
		Expect(err).To(MatchError(ContainSubstring("read failed")))
	})
})
