//go:build integration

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
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
	"github.com/stolostron/siteconfig/internal/controller/deletion"
	cierrors "github.com/stolostron/siteconfig/internal/controller/errors"
	"github.com/stolostron/siteconfig/internal/controller/restoration"
)

func TestRenderedResourceIntegration(t *testing.T) {
	g := NewWithT(t)
	cfg := startIntegrationEnv(t, restorationTestCRD(), restorationBMHTestCRD())
	c, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
	g.Expect(err).NotTo(HaveOccurred())
	ctx := context.Background()
	log := zap.NewNop()
	g.Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "restoration-test"}})).To(Succeed())
	instance := &v1alpha1.ClusterInstance{ObjectMeta: metav1.ObjectMeta{
		Name: "cluster", Namespace: "restoration-test", UID: types.UID("ci-uid"),
	}}
	configMap := func(name string, data map[string]interface{}) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]interface{}{"name": name, "namespace": instance.Namespace},
			"data":     data,
		}}
	}
	read := func(g *WithT, obj *unstructured.Unstructured) *unstructured.Unstructured {
		live := obj.DeepCopy()
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), live)).To(Succeed())
		return live
	}
	apply := func(g *WithT, obj *unstructured.Unstructured) {
		_, err := applyRenderedObject(ctx, c, log, instance, *obj)
		g.Expect(err).NotTo(HaveOccurred())
	}
	restore := func(g *WithT, obj *unstructured.Unstructured) {
		rendered, err := ci.NewRenderedObject(obj.Object)
		g.Expect(err).NotTo(HaveOccurred())
		handler := &deletion.DeletionHandler{Client: c, Logger: log}
		done, err := handler.DeleteObject(ctx, instance, *rendered, nil)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(done).To(BeTrue())
	}
	t.Run("an adopted ConfigMap made immutable is deleted despite its recovery record", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("adopted-then-immutable", map[string]interface{}{"key": "original"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := configMap(original.GetName(), map[string]interface{}{"key": "rendered"})
		apply(g, desired)
		live := read(g, original)
		g.Expect(restoration.HasRecord(live)).To(BeTrue())
		// A later update can make recovery impossible without removing its record.
		live.Object["immutable"] = true
		g.Expect(c.Update(ctx, live)).To(Succeed())
		g.Expect(restoration.HasRecord(read(g, original))).To(BeTrue())
		rendered, err := ci.NewRenderedObject(desired.Object)
		g.Expect(err).NotTo(HaveOccurred())
		handler := &deletion.DeletionHandler{Client: c, Logger: log}
		for range 2 {
			_, err = handler.DeleteObject(ctx, instance, *rendered, nil)
			g.Expect(err).NotTo(HaveOccurred())
		}
		g.Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(original), original))).To(BeTrue())
	})
	t.Run("adoption restores only our mutations and survives repeated cleanup", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("adopted", map[string]interface{}{"changed": "old", "untouched": "keep"})
		original.SetAnnotations(map[string]string{"example.org/key-name": "old"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		uid := original.GetUID()
		desired := configMap("adopted", map[string]interface{}{"changed": "new", "added": "ours"})
		desired.SetAnnotations(map[string]string{"example.org/key-name": "new"})
		apply(g, desired)
		live := read(g, original)
		g.Expect(restoration.HasRecord(live)).To(BeTrue())
		base := live.DeepCopy()
		g.Expect(unstructured.SetNestedField(live.Object, "other", "data", "external")).To(Succeed())
		g.Expect(unstructured.SetNestedField(live.Object, "other", "metadata", "annotations", "external")).To(Succeed())
		g.Expect(c.Patch(ctx, live, client.MergeFrom(base), client.FieldOwner("other-controller"))).To(Succeed())
		restore(g, desired)
		// If saving CI status failed, retry returns the ownership signal that
		// DeleteObjects treats as completed cleanup without deleting the resource.
		rendered, err := ci.NewRenderedObject(desired.Object)
		g.Expect(err).NotTo(HaveOccurred())
		done, err := (&deletion.DeletionHandler{Client: c, Logger: log}).DeleteObject(ctx, instance, *rendered, nil)
		g.Expect(cierrors.IsNotOwnedObject(err)).To(BeTrue())
		g.Expect(done).To(BeFalse())
		live = read(g, original)
		g.Expect(live.GetUID()).To(Equal(uid))
		g.Expect(live.Object["data"]).To(Equal(map[string]interface{}{"changed": "old", "untouched": "keep", "external": "other"}))
		g.Expect(live.GetAnnotations()).To(HaveKeyWithValue("example.org/key-name", "old"))
		g.Expect(live.GetAnnotations()).To(HaveKeyWithValue("external", "other"))
		g.Expect(ci.GetOwner(live)).To(BeEmpty())
		g.Expect(restoration.HasRecord(live)).To(BeFalse())
	})
	t.Run("retires fields another controller has changed or already restored", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("already-restored-omissions", map[string]interface{}{"changed": "old", "active": "before"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := configMap(original.GetName(), map[string]interface{}{"changed": "new", "added": "ours", "active": "after"})
		apply(g, desired)
		live := read(g, original)
		base := live.DeepCopy()
		g.Expect(unstructured.SetNestedField(live.Object, "external", "data", "changed")).To(Succeed())
		unstructured.RemoveNestedField(live.Object, "data", "added")
		g.Expect(c.Patch(ctx, live, client.MergeFrom(base), client.FieldOwner("other-controller"))).To(Succeed())
		desired.Object["data"] = map[string]interface{}{"active": "after"}
		beforeValidation := read(g, original)
		_, err := validateRenderedObject(ctx, c, log, instance, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(read(g, original).Object).To(Equal(beforeValidation.Object))
		apply(g, desired)
		live = read(g, original)
		g.Expect(live.Object["data"]).To(Equal(map[string]interface{}{"changed": "old", "active": "after"}))
		g.Expect(restoration.HasRecord(live)).To(BeTrue())
		// Once retired, another controller may change the released field again.
		base = live.DeepCopy()
		g.Expect(unstructured.SetNestedField(live.Object, "external", "data", "changed")).To(Succeed())
		g.Expect(c.Patch(ctx, live, client.MergeFrom(base), client.FieldOwner("other-controller"))).To(Succeed())
		restore(g, desired)
		live = read(g, original)
		g.Expect(live.Object["data"]).To(Equal(map[string]interface{}{"changed": "external", "active": "before"}))
		g.Expect(restoration.HasRecord(live)).To(BeFalse())
	})
	t.Run("repeated forced applies retain originals and capture newly touched fields", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("repeated", map[string]interface{}{"changed": "old", "later": "initial"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := configMap("repeated", map[string]interface{}{"changed": "one"})
		apply(g, desired)
		live := read(g, original)
		base := live.DeepCopy()
		live.Object["data"] = map[string]interface{}{"changed": "external", "later": "before-first-touch"}
		g.Expect(c.Patch(ctx, live, client.MergeFrom(base), client.FieldOwner("other-controller"))).To(Succeed())
		desired.Object["data"] = map[string]interface{}{"changed": "two", "later": "ours"}
		apply(g, desired)
		apply(g, desired)
		g.Expect(read(g, desired).Object["data"]).To(Equal(desired.Object["data"]))
		restore(g, desired)
		g.Expect(read(g, original).Object["data"]).To(Equal(map[string]interface{}{"changed": "old", "later": "before-first-touch"}))
	})
	t.Run("template omissions restore fields immediately and release them", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("omitted", map[string]interface{}{"changed": "old"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := configMap("omitted", map[string]interface{}{"changed": "new", "added": "ours"})
		apply(g, desired)
		delete(desired.Object, "data")
		beforeValidation := read(g, original)
		_, err := validateRenderedObject(ctx, c, log, instance, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(read(g, original).Object).To(Equal(beforeValidation.Object))
		apply(g, desired)
		g.Expect(read(g, original).Object["data"]).To(Equal(map[string]interface{}{"changed": "old"}))
		live := read(g, original)
		g.Expect(restoration.HasRecord(live)).To(BeTrue())
		g.Expect(ci.GetOwner(live)).To(Equal("restoration-test_cluster"))
		base := live.DeepCopy()
		live.Object["data"] = map[string]interface{}{"changed": "external-after-release"}
		g.Expect(c.Patch(ctx, live, client.MergeFrom(base), client.FieldOwner("other-controller"))).To(Succeed())
		apply(g, desired)
		restore(g, desired)
		g.Expect(read(g, original).Object["data"]).To(Equal(map[string]interface{}{"changed": "external-after-release"}))
	})
	t.Run("interrupted field retirement resumes before the next apply", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("interrupted", map[string]interface{}{"changed": "old"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := configMap("interrupted", map[string]interface{}{"changed": "new"})
		apply(g, desired)
		delete(desired.Object, "data")
		interrupted := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if patch.Type() == types.JSONPatchType {
					return fmt.Errorf("stopped after SSA")
				}
				return inner.Patch(ctx, obj, patch, opts...)
			},
		})
		_, err := applyRenderedObject(ctx, interrupted, log, instance, *desired)
		g.Expect(err).To(MatchError(ContainSubstring("stopped after SSA")))
		beforeValidation := read(g, original)
		_, err = validateRenderedObject(ctx, c, log, instance, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(read(g, original).Object).To(Equal(beforeValidation.Object))
		apply(g, desired)
		g.Expect(read(g, original).Object["data"]).To(Equal(map[string]interface{}{"changed": "old"}))
		restore(g, desired)
	})
	t.Run("restores the baseline over another controller's tracked-field changes", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("conflicted", map[string]interface{}{"a": "old-a", "b": "old-b"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := configMap("conflicted", map[string]interface{}{"a": "new-a", "b": "new-b"})
		apply(g, desired)
		live := read(g, original)
		base := live.DeepCopy()
		g.Expect(unstructured.SetNestedField(live.Object, "other", "data", "a")).To(Succeed())
		g.Expect(c.Patch(ctx, live, client.MergeFrom(base), client.FieldOwner("other-controller"))).To(Succeed())
		restore(g, desired)
		g.Expect(read(g, original).Object["data"]).To(Equal(original.Object["data"]))
	})
	t.Run("oversized recovery data cannot mutate the resource", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("oversized", map[string]interface{}{"large": strings.Repeat("a", 270*1024)})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		before := read(g, original)
		desired := configMap("oversized", map[string]interface{}{"large": strings.Repeat("b", 140*1024)})
		_, err := applyRenderedObject(ctx, c, log, instance, *desired)
		g.Expect(apierrors.IsInvalid(err)).To(BeTrue())
		g.Expect(read(g, original).Object).To(Equal(before.Object))
	})
	t.Run("dry-run adoption stores neither changes nor recovery data", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("dry-adopted", map[string]interface{}{"key": "old"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		before := read(g, original)
		desired := configMap("dry-adopted", map[string]interface{}{"key": "new"})
		_, err := validateRenderedObject(ctx, c, log, instance, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(read(g, original).Object).To(Equal(before.Object))
	})
	t.Run("restoration validation with an ordinary client does not adopt or retire fields", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("validate-restoration", map[string]interface{}{"key": "original"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := configMap("validate-restoration", map[string]interface{}{"key": "desired"})
		desired.SetLabels(map[string]string{ci.OwnedByLabel: ci.GenerateOwnedByLabelValue(instance.Namespace, instance.Name)})
		before := read(g, original)
		g.Expect(restoration.Validate(ctx, c, instance, before.DeepCopy(), desired, ClusterInstanceFieldManager)).To(Succeed())
		g.Expect(read(g, original).Object).To(Equal(before.Object))

		apply(g, desired)
		delete(desired.Object, "data")
		before = read(g, original)
		g.Expect(restoration.Validate(ctx, c, instance, before.DeepCopy(), desired, ClusterInstanceFieldManager)).To(Succeed())
		g.Expect(read(g, original).Object).To(Equal(before.Object))
		apply(g, desired)
		g.Expect(read(g, original).Object["data"]).To(Equal(original.Object["data"]))
	})
	t.Run("CRD defaults, nulls, atomic maps and associative lists", func(t *testing.T) {
		g := NewWithT(t)
		original := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "restoration.siteconfig.test/v1", "kind": "Widget",
			"metadata": map[string]interface{}{"name": "schema", "namespace": instance.Namespace},
			"spec": map[string]interface{}{
				"nullable":   nil,
				"settings":   map[string]interface{}{"one": "old", "two": "keep"},
				"interfaces": []interface{}{map[string]interface{}{"name": "inventory", "target": "old"}},
				"extra":      map[string]interface{}{"a~/b": "old"},
			},
		}}
		original.SetFinalizers([]string{"external.example/test"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		initialSpec := read(g, original).Object["spec"]
		desired := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": original.GetAPIVersion(), "kind": original.GetKind(),
			"metadata": map[string]interface{}{"name": original.GetName(), "namespace": instance.Namespace},
			"spec": map[string]interface{}{
				"mode": "custom", "nullable": "set", "count": int64(5),
				"settings":   map[string]interface{}{"one": "new"},
				"interfaces": []interface{}{map[string]interface{}{"name": "ci", "target": "ours"}},
				"extra":      map[string]interface{}{"a~/b": "new"},
			},
		}}
		apply(g, desired)
		apply(g, desired)
		live := read(g, original)
		settings, _, err := unstructured.NestedMap(live.Object, "spec", "settings")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(settings).To(Equal(map[string]interface{}{"one": "new"}))
		interfaces, _, err := unstructured.NestedSlice(live.Object, "spec", "interfaces")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(interfaces).To(HaveLen(2))
		live.Object["status"] = map[string]interface{}{"ready": true}
		g.Expect(c.Status().Update(ctx, live, client.FieldOwner("other-controller"))).To(Succeed())
		restore(g, desired)
		live = read(g, original)
		g.Expect(live.Object["spec"]).To(Equal(initialSpec))
		g.Expect(live.Object["status"]).To(Equal(map[string]interface{}{"ready": true}))
		g.Expect(live.GetFinalizers()).To(Equal(original.GetFinalizers()))
	})
	t.Run("cleanup accepts defaults the API server restores when another writer keeps spec", func(t *testing.T) {
		g := NewWithT(t)
		original := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "restoration.siteconfig.test/v1", "kind": "Widget",
			"metadata": map[string]interface{}{"name": "surviving-spec", "namespace": instance.Namespace},
		}}
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := original.DeepCopy()
		desired.SetResourceVersion("")
		desired.SetManagedFields(nil)
		desired.Object["spec"] = map[string]interface{}{"extra": map[string]interface{}{"included": "managed"}}
		apply(g, desired)
		// Another writer adds to the spec SiteConfig introduced, so cleanup must
		// keep spec. Unsetting the defaulted fields then brings the defaults back.
		live := read(g, original)
		base := live.DeepCopy()
		g.Expect(unstructured.SetNestedField(live.Object, "external", "spec", "nullable")).To(Succeed())
		g.Expect(c.Patch(ctx, live, client.MergeFrom(base), client.FieldOwner("other-controller"))).To(Succeed())
		restore(g, desired)
		live = read(g, original)
		g.Expect(live.Object["spec"]).To(Equal(map[string]interface{}{"nullable": "external", "mode": "auto", "count": int64(1)}))
		g.Expect(restoration.HasRecord(live)).To(BeFalse())
		g.Expect(ci.GetOwner(live)).To(BeEmpty())
	})
	t.Run("API-server defaults in an introduced object are not retired by later reconciles", func(t *testing.T) {
		g := NewWithT(t)
		original := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "restoration.siteconfig.test/v1", "kind": "Widget",
			"metadata": map[string]interface{}{"name": "introduced-defaults", "namespace": instance.Namespace},
			"spec":     map[string]interface{}{"mode": "original"},
		}}
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		initialSpec := read(g, original).Object["spec"]
		desired := original.DeepCopy()
		desired.SetResourceVersion("")
		desired.SetManagedFields(nil)
		desired.Object["spec"] = map[string]interface{}{"sub": map[string]interface{}{"set": "ours"}}
		for range 3 {
			apply(g, desired)
		}
		live := read(g, original)
		g.Expect(live.Object["spec"]).To(HaveKeyWithValue("sub",
			map[string]interface{}{"set": "ours", "defaulted": "server"}))
		g.Expect(live.GetAnnotations()[restoration.Annotation]).NotTo(ContainSubstring(`"retiring"`))
		restore(g, desired)
		g.Expect(read(g, original).Object["spec"]).To(Equal(initialSpec))
	})
	widget := func(name string, spec map[string]interface{}) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "restoration.siteconfig.test/v1", "kind": "Widget",
			"metadata": map[string]interface{}{"name": name, "namespace": instance.Namespace},
		}}
		if spec != nil {
			obj.Object["spec"] = spec
		}
		return obj
	}
	t.Run("retiring a defaulted field accepts the default the API server restores", func(t *testing.T) {
		g := NewWithT(t)
		original := widget("retired-default", nil)
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		apply(g, widget(original.GetName(), map[string]interface{}{
			"extra": map[string]interface{}{"included": "managed"}, "mode": "custom",
		}))
		// Omitting mode retires it. Its original is absent, but spec stays, so
		// the API server defaults it again; that is accepted as restored.
		desired := widget(original.GetName(), map[string]interface{}{"extra": map[string]interface{}{"included": "managed"}})
		_, err := validateRenderedObject(ctx, c, log, instance, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		apply(g, desired)
		live := read(g, original)
		g.Expect(live.Object["spec"]).To(HaveKeyWithValue("mode", "auto"))
		g.Expect(live.GetAnnotations()[restoration.Annotation]).NotTo(ContainSubstring(`"/spec/mode"`))
		apply(g, desired)
		restore(g, desired)
		live = read(g, original)
		g.Expect(live.Object["spec"]).NotTo(HaveKey("extra"))
		g.Expect(restoration.HasRecord(live)).To(BeFalse())
	})
	t.Run("retirement keeps maps the template still renders", func(t *testing.T) {
		g := NewWithT(t)
		for _, mapField := range []string{"extra", "settings"} {
			original := widget("retire-keeps-"+mapField, map[string]interface{}{"mode": "original"})
			g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
			initialSpec := read(g, original).Object["spec"]
			apply(g, widget(original.GetName(), map[string]interface{}{mapField: map[string]interface{}{}, "nullable": "set"}))
			// The atomic map is filled in after being introduced empty.
			rendered := map[string]interface{}{}
			if mapField == "settings" {
				rendered = map[string]interface{}{"key": "value"}
				apply(g, widget(original.GetName(), map[string]interface{}{mapField: rendered, "nullable": "set"}))
			}
			// Retiring the unrelated nullable field must not delete the map.
			desired := widget(original.GetName(), map[string]interface{}{mapField: rendered})
			apply(g, desired)
			g.Expect(read(g, original).Object["spec"]).To(HaveKeyWithValue(mapField, rendered))
			restore(g, desired)
			g.Expect(read(g, original).Object["spec"]).To(Equal(initialSpec))
		}
	})
	t.Run("retiring an introduced empty map removes it", func(t *testing.T) {
		g := NewWithT(t)
		for _, mapField := range []string{"extra", "settings"} {
			original := widget("retire-empty-"+mapField, map[string]interface{}{"mode": "original"})
			g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
			initialSpec := read(g, original).Object["spec"]
			apply(g, widget(original.GetName(), map[string]interface{}{mapField: map[string]interface{}{}, "nullable": "set"}))
			g.Expect(read(g, original).Object["spec"]).To(HaveKey(mapField))
			desired := widget(original.GetName(), map[string]interface{}{"nullable": "set"})
			apply(g, desired)
			g.Expect(read(g, original).Object["spec"]).NotTo(HaveKey(mapField))
			restore(g, desired)
			g.Expect(read(g, original).Object["spec"]).To(Equal(initialSpec))
		}
	})
	t.Run("retiring an introduced atomic map that was filled in removes it", func(t *testing.T) {
		g := NewWithT(t)
		original := widget("retire-filled-settings", map[string]interface{}{"mode": "original"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		initialSpec := read(g, original).Object["spec"]
		apply(g, widget(original.GetName(), map[string]interface{}{"settings": map[string]interface{}{}, "nullable": "set"}))
		apply(g, widget(original.GetName(), map[string]interface{}{
			"settings": map[string]interface{}{"key": "value"}, "nullable": "set",
		}))
		desired := widget(original.GetName(), map[string]interface{}{"nullable": "set"})
		apply(g, desired)
		g.Expect(read(g, original).Object["spec"]).NotTo(HaveKey("settings"))
		restore(g, desired)
		g.Expect(read(g, original).Object["spec"]).To(Equal(initialSpec))
	})
	t.Run("a retirement retry keeps a newer value in an initially equal field another manager owns", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("retire-retry-co-owned", map[string]interface{}{"key": "same", "changed": "old"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		apply(g, configMap(original.GetName(), map[string]interface{}{"key": "same", "changed": "new", "active": "ours"}))
		// The changed field still needs a retirement patch, which is interrupted.
		desired := configMap(original.GetName(), map[string]interface{}{"active": "ours"})
		interrupted := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if patch.Type() == types.JSONPatchType {
					return fmt.Errorf("stopped after SSA")
				}
				return inner.Patch(ctx, obj, patch, opts...)
			},
		})
		_, err := applyRenderedObject(ctx, interrupted, log, instance, *desired)
		g.Expect(err).To(MatchError(ContainSubstring("stopped after SSA")))
		live := read(g, original)
		g.Expect(unstructured.SetNestedField(live.Object, "next", "data", "key")).To(Succeed())
		g.Expect(c.Update(ctx, live, client.FieldOwner("inventory"))).To(Succeed())
		apply(g, desired)
		g.Expect(read(g, original).Object["data"]).To(Equal(map[string]interface{}{"key": "next", "changed": "old", "active": "ours"}))
		restore(g, desired)
		g.Expect(read(g, original).Object["data"]).To(Equal(map[string]interface{}{"key": "next", "changed": "old"}))
	})
	t.Run("retiring an initially equal associative list keeps entries only SiteConfig owns", func(t *testing.T) {
		g := NewWithT(t)
		original := widget("retire-shared-list", map[string]interface{}{"mode": "original"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		entryA := map[string]interface{}{"name": "a", "target": "x"}
		entryB := map[string]interface{}{"name": "b", "target": "y"}
		both := []interface{}{entryA, entryB}
		other := widget(original.GetName(), map[string]interface{}{"interfaces": both})
		g.Expect(c.Patch(ctx, other.DeepCopy(), client.Apply, client.FieldOwner("other-controller"))).To(Succeed())
		apply(g, widget(original.GetName(), map[string]interface{}{"mode": "ours", "interfaces": both}))
		// The other manager drops entry b, which SiteConfig alone now owns, so
		// omitting the list makes SSA remove b. Capture must save the list first.
		other = widget(original.GetName(), map[string]interface{}{"interfaces": []interface{}{entryA}})
		g.Expect(c.Patch(ctx, other.DeepCopy(), client.Apply, client.FieldOwner("other-controller"))).To(Succeed())
		desired := widget(original.GetName(), map[string]interface{}{"mode": "ours"})
		apply(g, desired)
		g.Expect(read(g, original).Object["spec"]).To(HaveKeyWithValue("interfaces", both))
		restore(g, desired)
		spec := read(g, original).Object["spec"]
		g.Expect(spec).To(HaveKeyWithValue("interfaces", both))
		g.Expect(spec).To(HaveKeyWithValue("mode", "original"))
	})
	t.Run("a retirement retry restores an introduced map another writer changed", func(t *testing.T) {
		g := NewWithT(t)
		for _, tc := range []struct {
			mapField string
			want     interface{}
		}{
			// Entries another writer added to a granular map survive.
			{"extra", map[string]interface{}{"other": "keep"}},
			// An atomic map is restored as a unit, so it is removed.
			{"settings", nil},
		} {
			original := widget("retire-retry-"+tc.mapField, map[string]interface{}{"mode": "original"})
			g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
			apply(g, widget(original.GetName(), map[string]interface{}{tc.mapField: map[string]interface{}{}, "nullable": "set"}))
			desired := widget(original.GetName(), map[string]interface{}{"nullable": "set"})
			interrupted := interceptor.NewClient(c, interceptor.Funcs{
				Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if patch.Type() == types.JSONPatchType {
						return fmt.Errorf("stopped after SSA")
					}
					return inner.Patch(ctx, obj, patch, opts...)
				},
			})
			_, err := applyRenderedObject(ctx, interrupted, log, instance, *desired)
			g.Expect(err).To(MatchError(ContainSubstring("stopped after SSA")))
			live := read(g, original)
			g.Expect(unstructured.SetNestedField(live.Object, "keep", "spec", tc.mapField, "other")).To(Succeed())
			g.Expect(c.Update(ctx, live, client.FieldOwner("other-controller"))).To(Succeed())
			apply(g, desired)
			spec := read(g, original).Object["spec"].(map[string]interface{})
			if tc.want == nil {
				g.Expect(spec).NotTo(HaveKey(tc.mapField))
			} else {
				g.Expect(spec).To(HaveKeyWithValue(tc.mapField, tc.want))
			}
			restore(g, desired)
			spec = read(g, original).Object["spec"].(map[string]interface{})
			if tc.want == nil {
				g.Expect(spec).NotTo(HaveKey(tc.mapField))
			} else {
				g.Expect(spec).To(HaveKeyWithValue(tc.mapField, tc.want))
			}
		}
	})
	t.Run("cleanup removes entries SiteConfig rendered into a map whose retirement was interrupted", func(t *testing.T) {
		g := NewWithT(t)
		original := widget("retire-rerender-extra", map[string]interface{}{"mode": "original"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		initialSpec := read(g, original).Object["spec"]
		apply(g, widget(original.GetName(), map[string]interface{}{"extra": map[string]interface{}{}, "nullable": "set"}))
		interrupted := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if patch.Type() == types.JSONPatchType {
					return fmt.Errorf("stopped after SSA")
				}
				return inner.Patch(ctx, obj, patch, opts...)
			},
		})
		_, err := applyRenderedObject(ctx, interrupted, log, instance,
			*widget(original.GetName(), map[string]interface{}{"nullable": "set"}))
		g.Expect(err).To(MatchError(ContainSubstring("stopped after SSA")))
		desired := widget(original.GetName(), map[string]interface{}{
			"extra": map[string]interface{}{"ours": "rendered"}, "nullable": "set",
		})
		apply(g, desired)
		g.Expect(read(g, original).Object["spec"]).To(HaveKeyWithValue("extra", map[string]interface{}{"ours": "rendered"}))
		restore(g, desired)
		g.Expect(read(g, original).Object["spec"]).To(Equal(initialSpec))
	})
	t.Run("retiring an introduced map's entries keeps entries another writer added", func(t *testing.T) {
		g := NewWithT(t)
		original := widget("retired-map-ownership", map[string]interface{}{})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		apply(g, widget(original.GetName(), map[string]interface{}{"extra": map[string]interface{}{"ours": "rendered"}}))
		live := read(g, original)
		g.Expect(unstructured.SetNestedField(live.Object, "keep", "spec", "extra", "other")).To(Succeed())
		g.Expect(c.Update(ctx, live, client.FieldOwner("other-controller"))).To(Succeed())
		// SSA Apply ownership lists only the map's entries, not the map itself, so
		// retiring the last one leaves SiteConfig no ownership that a later apply
		// could use to delete the map along with the other writer's entry.
		desired := widget(original.GetName(), map[string]interface{}{"nullable": "set"})
		for range 2 {
			apply(g, desired)
			live = read(g, original)
			g.Expect(live.Object["spec"]).To(HaveKeyWithValue("extra", map[string]interface{}{"other": "keep"}))
			for _, entry := range live.GetManagedFields() {
				if entry.Manager == ClusterInstanceFieldManager {
					g.Expect(string(entry.FieldsV1.Raw)).NotTo(ContainSubstring(`"f:extra"`))
				}
			}
		}
	})
	t.Run("removing the ownership label releases the resource without restoring it", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("label-removed", map[string]interface{}{"key": "original"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := configMap(original.GetName(), map[string]interface{}{"key": "rendered"})
		apply(g, desired)
		live := read(g, original)
		base := live.DeepCopy()
		unstructured.RemoveNestedField(live.Object, "metadata", "labels", ci.OwnedByLabel)
		g.Expect(c.Patch(ctx, live, client.MergeFrom(base), client.FieldOwner("admin"))).To(Succeed())
		restore(g, desired)
		live = read(g, original)
		g.Expect(live.Object["data"]).To(Equal(map[string]interface{}{"key": "rendered"}))
		g.Expect(ci.GetOwner(live)).To(BeEmpty())
		g.Expect(restoration.HasRecord(live)).To(BeFalse())
		g.Expect(live.GetManagedFields()).NotTo(ContainElement(HaveField("Manager", ClusterInstanceFieldManager)))
	})
	t.Run("granular maps restore per key after managed fields were stripped", func(t *testing.T) {
		g := NewWithT(t)
		original := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "restoration.siteconfig.test/v1", "kind": "Widget",
			"metadata": map[string]interface{}{"name": "stripped-ownership", "namespace": instance.Namespace},
			"spec":     map[string]interface{}{"extra": map[string]interface{}{"keep": "inventory"}},
		}}
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		// An empty entry is the documented way to clear managedFields. The API
		// server then assigns existing fields to before-first-apply on the next
		// apply, so the map's existing keys still show granular ownership.
		live := read(g, original)
		live.SetManagedFields([]metav1.ManagedFieldsEntry{{}})
		g.Expect(c.Update(ctx, live)).To(Succeed())
		g.Expect(read(g, original).GetManagedFields()).To(BeEmpty())
		initialSpec := read(g, original).Object["spec"]
		desired := original.DeepCopy()
		desired.SetResourceVersion("")
		desired.SetManagedFields(nil)
		desired.Object["spec"] = map[string]interface{}{"extra": map[string]interface{}{"ours": "rendered"}}
		apply(g, desired)
		g.Expect(read(g, original).GetAnnotations()[restoration.Annotation]).To(ContainSubstring(`"/spec/extra/ours"`))
		restore(g, desired)
		g.Expect(read(g, original).Object["spec"]).To(Equal(initialSpec))
	})
	for _, mapField := range []string{"extra", "settings"} {
		for _, externalChild := range []bool{false, true} {
			t.Run(fmt.Sprintf("introduced empty %s map with external child %t", mapField, externalChild), func(t *testing.T) {
				g := NewWithT(t)
				original := &unstructured.Unstructured{Object: map[string]interface{}{
					"apiVersion": "restoration.siteconfig.test/v1", "kind": "Widget",
					"metadata": map[string]interface{}{
						"name": fmt.Sprintf("empty-%s-%t", mapField, externalChild), "namespace": instance.Namespace,
					},
					"spec": map[string]interface{}{},
				}}
				g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
				desired := original.DeepCopy()
				desired.SetResourceVersion("")
				desired.SetManagedFields(nil)
				g.Expect(unstructured.SetNestedMap(desired.Object, map[string]interface{}{}, "spec", mapField)).To(Succeed())
				apply(g, desired)
				apply(g, desired)
				live := read(g, original)
				value, found, err := unstructured.NestedMap(live.Object, "spec", mapField)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(found).To(BeTrue())
				g.Expect(value).To(BeEmpty())
				if externalChild {
					g.Expect(unstructured.SetNestedField(live.Object, "keep", "spec", mapField, "external")).To(Succeed())
					g.Expect(c.Update(ctx, live, client.FieldOwner("other-controller"))).To(Succeed())
				}
				restore(g, desired)
				live = read(g, original)
				if mapField == "extra" && externalChild {
					value, _, err = unstructured.NestedMap(live.Object, "spec", mapField)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(value).To(Equal(map[string]interface{}{"external": "keep"}))
				} else {
					g.Expect(live.Object["spec"]).NotTo(HaveKey(mapField))
				}
				g.Expect(restoration.HasRecord(live)).To(BeFalse())
				g.Expect(ci.GetOwner(live)).To(BeEmpty())
			})
		}
	}
	t.Run("restoration exclusions", func(t *testing.T) {
		testRestorationExclusions(t, c, instance)
	})
	t.Run("a competing write during capture prevents a stale adoption", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("capture-race", map[string]interface{}{"key": "old"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := configMap("capture-race", map[string]interface{}{"key": "ours"})
		racing := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				options := (&client.PatchOptions{}).ApplyOptions(opts)
				if patch.Type() == types.ApplyPatchType && len(options.DryRun) == 0 {
					live := read(g, original)
					base := live.DeepCopy()
					live.Object["data"] = map[string]interface{}{"key": "raced-original"}
					g.Expect(inner.Patch(ctx, live, client.MergeFrom(base), client.FieldOwner("other-controller"))).To(Succeed())
				}
				return inner.Patch(ctx, obj, patch, opts...)
			},
		})
		_, err := applyRenderedObject(ctx, racing, log, instance, *desired)
		g.Expect(apierrors.IsConflict(err)).To(BeTrue())
		g.Expect(restoration.HasRecord(read(g, original))).To(BeFalse())
		apply(g, desired)
		restore(g, desired)
		g.Expect(read(g, original).Object["data"]).To(Equal(map[string]interface{}{"key": "raced-original"}))
	})
	t.Run("adoption rejects deletion before either SSA request and retries from fresh state", func(t *testing.T) {
		for _, phase := range []string{"preview", "persist"} {
			for _, replace := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/replace=%t", phase, replace), func(t *testing.T) {
					g := NewWithT(t)
					name := fmt.Sprintf("deleted-%s-%t", phase, replace)
					original := configMap(name, map[string]interface{}{"key": "old"})
					g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
					desired := configMap(name, map[string]interface{}{"key": "ours"})
					var replacement *unstructured.Unstructured
					deleted := false
					racing := interceptor.NewClient(c, interceptor.Funcs{
						Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							dryRun := len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) > 0
							if !deleted && patch.Type() == types.ApplyPatchType && dryRun == (phase == "preview") {
								g.Expect(inner.Delete(ctx, original)).To(Succeed())
								deleted = true
								if replace {
									replacement = configMap(name, map[string]interface{}{"key": "replacement"})
									g.Expect(inner.Create(ctx, replacement, client.FieldOwner("inventory"))).To(Succeed())
								}
							}
							return inner.Patch(ctx, obj, patch, opts...)
						},
					})
					_, err := applyRenderedObject(ctx, racing, log, instance, *desired)
					g.Expect(deleted).To(BeTrue())
					g.Expect(apierrors.IsConflict(err)).To(BeTrue())
					if replace {
						g.Expect(read(g, desired).Object).To(Equal(replacement.Object))
					} else {
						g.Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(desired), desired.DeepCopy()))).To(BeTrue())
					}
					apply(g, desired)
					live := read(g, desired)
					g.Expect(live.GetUID()).NotTo(Equal(original.GetUID()))
					g.Expect(restoration.HasRecord(live)).To(Equal(replace))
					if replace {
						restore(g, desired)
						live = read(g, desired)
						g.Expect(live.GetUID()).To(Equal(replacement.GetUID()))
						g.Expect(live.Object["data"]).To(Equal(replacement.Object["data"]))
					}
				})
			}
		}
	})
	t.Run("a concurrent unrelated update during restoration is preserved on retry", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("restore-race", map[string]interface{}{"key": "old"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := configMap("restore-race", map[string]interface{}{"key": "ours"})
		apply(g, desired)
		racing := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				live := read(g, original)
				base := live.DeepCopy()
				g.Expect(unstructured.SetNestedField(live.Object, "keep", "data", "external")).To(Succeed())
				g.Expect(inner.Patch(ctx, live, client.MergeFrom(base), client.FieldOwner("other-controller"))).To(Succeed())
				return inner.Patch(ctx, obj, patch, opts...)
			},
		})
		err := restoration.Restore(ctx, racing, instance, read(g, original))
		g.Expect(err).To(HaveOccurred())
		g.Expect(cierrors.IsRestorationConflictError(err)).To(BeFalse())
		restore(g, desired)
		g.Expect(read(g, original).Object["data"]).To(Equal(map[string]interface{}{"key": "old", "external": "keep"}))
	})
	t.Run("full restoration releases ownership when SiteConfig is the only manager", func(t *testing.T) {
		g := NewWithT(t)
		// Creating the unclaimed resource under SiteConfig's own Apply manager
		// leaves no other manager, so the release must clear managedFields
		// through the API server's reset form rather than leave it unchanged.
		original := configMap("sole-ownership", map[string]interface{}{"key": "old"})
		//nolint:staticcheck // Keep the same SSA API as the renderer.
		g.Expect(c.Patch(ctx, original.DeepCopy(), client.Apply, client.FieldOwner(ClusterInstanceFieldManager))).To(Succeed())
		desired := configMap(original.GetName(), map[string]interface{}{"key": "new"})
		apply(g, desired)
		g.Expect(restoration.HasRecord(read(g, original))).To(BeTrue())
		restore(g, desired)
		live := read(g, original)
		g.Expect(live.Object["data"]).To(Equal(map[string]interface{}{"key": "old"}))
		g.Expect(live.GetManagedFields()).NotTo(ContainElement(HaveField("Manager", BeElementOf(
			ClusterInstanceFieldManager, "siteconfig-restoration"))))
	})
	t.Run("missing recovery data never authorizes deletion", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("missing-record", map[string]interface{}{"key": "old"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := configMap("missing-record", map[string]interface{}{"key": "ours"})
		apply(g, desired)
		live := read(g, original)
		base := live.DeepCopy()
		annotations := live.GetAnnotations()
		delete(annotations, restoration.Annotation)
		live.SetAnnotations(annotations)
		g.Expect(c.Patch(ctx, live, client.MergeFrom(base))).To(Succeed())
		rendered, err := ci.NewRenderedObject(desired.Object)
		g.Expect(err).NotTo(HaveOccurred())
		done, err := (&deletion.DeletionHandler{Client: c, Logger: log}).DeleteObject(ctx, instance, *rendered, nil)
		g.Expect(done).To(BeFalse())
		g.Expect(cierrors.IsRestorationConflictError(err)).To(BeTrue())
		g.Expect(read(g, original).GetDeletionTimestamp()).To(BeNil())
	})
	t.Run("a restored resource can be adopted by a later ClusterInstance", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("reused", map[string]interface{}{"key": "old"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := configMap("reused", map[string]interface{}{"key": "ours"})
		apply(g, desired)
		other := instance.DeepCopy()
		other.Name, other.UID = "another", "another-uid"
		_, err := applyRenderedObject(ctx, c, log, other, *desired)
		g.Expect(err).To(HaveOccurred())
		restore(g, desired)
		live := read(g, original)
		g.Expect(restoration.HasRecord(live)).To(BeFalse())
		base := live.DeepCopy()
		live.Object["data"] = map[string]interface{}{"key": "between-adoptions"}
		g.Expect(c.Patch(ctx, live, client.MergeFrom(base), client.FieldOwner("inventory"))).To(Succeed())
		_, err = applyRenderedObject(ctx, c, log, other, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(restoration.Restore(ctx, c, other, read(g, original))).To(Succeed())
		g.Expect(read(g, original).Object["data"]).To(Equal(live.Object["data"]))
		// The original CI can also adopt again with a fresh baseline.
		apply(g, desired)
		restore(g, desired)
		g.Expect(read(g, original).Object["data"]).To(Equal(live.Object["data"]))
	})
	t.Run("restores a referenced inventory BMH while preserving controller status", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "inventory"}})).To(Succeed())
		original := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "metal3.io/v1alpha1", "kind": "BareMetalHost",
			"metadata": map[string]interface{}{"name": "host-1", "namespace": "inventory"},
			"spec":     map[string]interface{}{"online": false, "automatedCleaningMode": "disabled"},
		}}
		original.SetFinalizers([]string{"baremetalhost.metal3.io"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "metal3.io/v1alpha1", "kind": "BareMetalHost",
			"metadata": map[string]interface{}{"name": "host-1", "namespace": "inventory"},
			"spec": map[string]interface{}{"online": true, "automatedCleaningMode": "metadata",
				"networkInterfaces": []interface{}{map[string]interface{}{
					"interfaceRef":          map[string]interface{}{"name": "eno1"},
					"hostNetworkAttachment": map[string]interface{}{"name": "storage", "namespace": instance.Namespace},
				}},
			},
		}}
		const ignitionAnnotation = "bmac.agent-install.openshift.io/ignition-config-overrides"
		desired.SetAnnotations(map[string]string{ignitionAnnotation: `{"ignition":{"version":"3.2.0"}}`})
		desired.SetLabels(map[string]string{ci.OwnedByLabel: ci.GenerateOwnedByLabelValue(instance.Namespace, instance.Name)})
		reconciler := &ClusterInstanceReconciler{Client: c, APIReader: c, Log: log}
		_, err := reconciler.commitRenderedObject(ctx, c, log, instance, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		live := read(g, original)
		var recovery map[string]interface{}
		g.Expect(json.Unmarshal([]byte(live.GetAnnotations()[restoration.Annotation]), &recovery)).To(Succeed())
		g.Expect(recovery["version"]).To(Equal(int64(1)))
		for _, f := range recovery["fields"].([]interface{}) {
			g.Expect(f).NotTo(HaveKey("applied"))
		}

		// Omitting the initialization input must preserve live power while
		// retaining its original value for explicit cleanup.
		unstructured.RemoveNestedField(desired.Object, "spec", "online")
		_, err = reconciler.validateRenderedObject(ctx, c, log, instance, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		_, err = reconciler.commitRenderedObject(ctx, c, log, instance, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		live = read(g, original)
		online, _, err := unstructured.NestedBool(live.Object, "spec", "online")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(online).To(BeTrue())

		base := live.DeepCopy()
		g.Expect(unstructured.SetNestedField(live.Object,
			`{"ignition":{"version":"3.2.0","security":{"tls":{"certificateAuthorities":[{"source":"data:example"}]}}}}`,
			"metadata", "annotations", ignitionAnnotation)).To(Succeed())
		g.Expect(c.Patch(ctx, live, client.MergeFrom(base), client.FieldOwner("assisted-service"))).To(Succeed())
		live.Object["status"] = map[string]interface{}{"operationalStatus": "OK"}
		g.Expect(c.Status().Update(ctx, live)).To(Succeed())
		restore(g, desired)
		restored := read(g, original)
		g.Expect(restored.GetUID()).To(Equal(original.GetUID()))
		g.Expect(restored.Object["spec"]).To(Equal(original.Object["spec"]))
		g.Expect(restored.Object["status"]).To(Equal(live.Object["status"]))
		g.Expect(restored.GetFinalizers()).To(Equal(original.GetFinalizers()))
		g.Expect(restored.GetAnnotations()).NotTo(HaveKey(ignitionAnnotation))
	})
	t.Run("cleans up BMHs whose fields have already been restored", func(t *testing.T) {
		for _, tc := range []struct{ name, cleaningMode string }{
			{"partially-restored", "metadata"},
			{"fully-restored", "disabled"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g := NewWithT(t)
				original := &unstructured.Unstructured{Object: map[string]interface{}{
					"apiVersion": "metal3.io/v1alpha1", "kind": "BareMetalHost",
					"metadata": map[string]interface{}{"name": tc.name, "namespace": instance.Namespace},
					"spec":     map[string]interface{}{"online": false, "automatedCleaningMode": "disabled"},
				}}
				desired := original.DeepCopy()
				desired.SetLabels(map[string]string{"infraenvs.agent-install.openshift.io": "cluster"})
				desired.Object["spec"] = map[string]interface{}{"online": true, "automatedCleaningMode": "metadata"}
				g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
				apply(g, desired)
				live := read(g, original)
				base := live.DeepCopy()
				live.Object["spec"] = map[string]interface{}{"online": false, "automatedCleaningMode": tc.cleaningMode}
				unstructured.RemoveNestedField(live.Object, "metadata", "labels", "infraenvs.agent-install.openshift.io")
				g.Expect(c.Patch(ctx, live, client.MergeFrom(base), client.FieldOwner("other-controller"))).To(Succeed())
				restore(g, desired)
				live = read(g, original)
				g.Expect(live.GetUID()).To(Equal(original.GetUID()))
				g.Expect(live.Object["spec"]).To(Equal(original.Object["spec"]))
				g.Expect(live.GetLabels()).To(BeEmpty())
				g.Expect(restoration.HasRecord(live)).To(BeFalse())
			})
		}
	})
	t.Run("committed restoration admission mismatch retains recovery for retry", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("admission-restore", map[string]interface{}{"key": "original"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		apply(g, configMap(original.GetName(), map[string]interface{}{"key": "rendered"}))
		mutated := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if err := inner.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				if len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) == 0 {
					live := obj.(*unstructured.Unstructured)
					base := live.DeepCopy()
					live.Object["data"] = map[string]interface{}{"key": "admitted"}
					return inner.Patch(ctx, live, client.MergeFrom(base), client.FieldOwner("admission"))
				}
				return nil
			},
		})
		err := restoration.Restore(ctx, mutated, instance, read(g, original))
		g.Expect(cierrors.IsRestorationConflictError(err)).To(BeTrue())
		live := read(g, original)
		g.Expect(live.Object["data"]).To(Equal(map[string]interface{}{"key": "admitted"}))
		g.Expect(restoration.HasRecord(live)).To(BeTrue())
		g.Expect(ci.GetOwner(live)).To(Equal(ci.GenerateOwnedByLabelValue(instance.Namespace, instance.Name)))
		g.Expect(restoration.Restore(ctx, c, instance, live)).To(Succeed())
		g.Expect(read(g, original).Object["data"]).To(Equal(original.Object["data"]))
		g.Expect(restoration.HasRecord(read(g, original))).To(BeFalse())
	})

	t.Run("full restoration releases shared and excluded SSA ownership", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("released-ownership", map[string]interface{}{"key": "same", "excluded": "old"})
		//nolint:staticcheck // Inventory must regain write access without forcing ownership.
		g.Expect(c.Patch(ctx, original.DeepCopy(), client.Apply, client.FieldOwner("inventory"))).To(Succeed())
		localInstance := instance.DeepCopy()
		localInstance.Spec.RestorationExclusions = []v1alpha1.RestorationExclusion{{
			Group: "", Kind: "ConfigMap", Paths: []string{"/data/excluded"},
		}}
		desired := configMap(original.GetName(), map[string]interface{}{"key": "same", "excluded": "new"})
		_, err := applyRenderedObject(ctx, c, log, localInstance, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(restoration.Restore(ctx, c, localInstance, read(g, original))).To(Succeed())
		live := read(g, original)
		g.Expect(live.GetManagedFields()).NotTo(ContainElement(HaveField("Manager", ClusterInstanceFieldManager)))
		g.Expect(live.Object["data"]).To(Equal(desired.Object["data"]))
		inventory := configMap(original.GetName(), map[string]interface{}{"key": "next", "excluded": "next"})
		//nolint:staticcheck // Neither unchanged nor excluded fields may retain SiteConfig ownership.
		g.Expect(c.Patch(ctx, inventory, client.Apply, client.FieldOwner("inventory"))).To(Succeed())
	})

	t.Run("omission preserves an initially unchanged field after its other owner relinquishes it", func(t *testing.T) {
		g := NewWithT(t)
		original := configMap("initially-equal", map[string]interface{}{"key": "same"})
		//nolint:staticcheck // Exercise SSA co-ownership using the renderer's API.
		g.Expect(c.Patch(ctx, original.DeepCopy(), client.Apply, client.FieldOwner("inventory"))).To(Succeed())
		apply(g, original)
		omitted := original.DeepCopy()
		delete(omitted.Object, "data")
		//nolint:staticcheck // Relinquish inventory ownership while SiteConfig still owns the value.
		g.Expect(c.Patch(ctx, omitted.DeepCopy(), client.Apply, client.FieldOwner("inventory"))).To(Succeed())
		g.Expect(read(g, original).Object["data"]).To(Equal(original.Object["data"]))
		apply(g, omitted)
		g.Expect(read(g, original).Object["data"]).To(Equal(original.Object["data"]))
		restore(g, omitted)
		g.Expect(read(g, original).Object["data"]).To(Equal(original.Object["data"]))
	})
	t.Run("dry-run does not create resources", func(t *testing.T) {
		g := NewWithT(t)
		desired := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]interface{}{"name": "dry-run", "namespace": instance.Namespace},
		}}
		_, err := validateRenderedObject(ctx, c, log, instance, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(desired), desired))).To(BeTrue())
	})
	t.Run("validation leaves created, legacy and interrupted-create resources unchanged", func(t *testing.T) {
		g := NewWithT(t)
		for _, state := range []string{"created", "legacy", "interrupted-create"} {
			desired := configMap("validate-"+state, map[string]interface{}{"key": "original"})
			if state == "created" {
				apply(g, desired)
			} else {
				live := desired.DeepCopy()
				live.SetLabels(map[string]string{ci.OwnedByLabel: ci.GenerateOwnedByLabelValue(instance.Namespace, instance.Name)})
				manager := "inventory"
				if state == "interrupted-create" {
					manager = renderedResourceCreateManager
				}
				g.Expect(c.Create(ctx, live, client.FieldOwner(manager))).To(Succeed())
			}
			before := read(g, desired)
			desired.Object["data"] = map[string]interface{}{"key": "changed"}
			_, err := validateRenderedObject(ctx, c, log, instance, *desired)
			g.Expect(err).NotTo(HaveOccurred(), state)
			g.Expect(read(g, desired).Object).To(Equal(before.Object), state)
			apply(g, desired)
			g.Expect(read(g, desired).Object["data"]).To(Equal(desired.Object["data"]), state)
		}
	})
	t.Run("a claim admission reassigns during the create-ownership handoff blocks the apply", func(t *testing.T) {
		g := NewWithT(t)
		// An interrupted create leaves this CI's claim owned by the temporary
		// create manager, which the next apply hands over before forcing SSA.
		desired := configMap("handoff-claim", map[string]interface{}{"key": "original"})
		live := desired.DeepCopy()
		live.SetLabels(map[string]string{ci.OwnedByLabel: ci.GenerateOwnedByLabelValue(instance.Namespace, instance.Name)})
		g.Expect(c.Create(ctx, live, client.FieldOwner(renderedResourceCreateManager))).To(Succeed())
		handedOff := false
		mutating := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				g.Expect(patch.Type()).To(Equal(types.JSONPatchType), "a claim held by another CI must not be applied")
				handedOff = true
				if err := inner.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				obj.SetLabels(map[string]string{ci.OwnedByLabel: "restoration-test_other"})
				return inner.Update(ctx, obj)
			},
		})
		desired.Object["data"] = map[string]interface{}{"key": "changed"}
		_, err := applyRenderedObject(ctx, mutating, log, instance, *desired)
		g.Expect(handedOff).To(BeTrue())
		g.Expect(err).To(MatchError(ContainSubstring("resource claim rejected")))
		live = read(g, desired)
		g.Expect(ci.GetOwner(live)).To(Equal("restoration-test_other"))
		g.Expect(live.Object["data"]).To(Equal(map[string]interface{}{"key": "original"}))
	})
	t.Run("the supplied operation controls validation independently of the status label", func(t *testing.T) {
		g := NewWithT(t)
		desired := configMap("validate-operation", map[string]interface{}{"key": "value"})
		rendered, err := ci.NewRenderedObject(desired.Object)
		g.Expect(err).NotTo(HaveOccurred())
		reconciler := &ClusterInstanceReconciler{Client: c, Log: log}
		refs, ok, err := reconciler.executeRenderedManifests(ctx, c, log, instance,
			[]ci.RenderedObject{*rendered}, v1alpha1.ManifestRenderedSuccess, validateRenderedObject)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(ok).To(BeTrue())
		g.Expect(refs).To(HaveLen(1))
		g.Expect(refs[0].Status).To(Equal(v1alpha1.ManifestRenderedSuccess))
		g.Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(desired), desired))).To(BeTrue())
	})
	t.Run("retirement restores atomic maps and associative lists before releasing them", func(t *testing.T) {
		g := NewWithT(t)
		original := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "restoration.siteconfig.test/v1", "kind": "Widget",
			"metadata": map[string]interface{}{"name": "retired-collections", "namespace": instance.Namespace,
				"annotations": map[string]interface{}{"example.org/a-b": "original"}},
			"spec": map[string]interface{}{
				"settings":   map[string]interface{}{"one": "old", "two": "keep"},
				"interfaces": []interface{}{map[string]interface{}{"name": "inventory", "target": "old"}},
			},
		}}
		g.Expect(c.Create(ctx, original.DeepCopy(), client.FieldOwner("inventory"))).To(Succeed())
		baseline := read(g, original).Object["spec"]
		desired := original.DeepCopy()
		desired.Object["spec"] = map[string]interface{}{
			"settings":   map[string]interface{}{"one": "new"},
			"interfaces": []interface{}{map[string]interface{}{"name": "ci", "target": "ours"}},
		}
		desired.SetAnnotations(map[string]string{"example.org/a-b": "changed"})
		apply(g, desired)
		delete(desired.Object, "spec")
		desired.SetAnnotations(nil)
		for range 2 {
			apply(g, desired)
			live := read(g, original)
			g.Expect(live.Object["spec"]).To(Equal(baseline))
			g.Expect(live.GetAnnotations()).To(HaveKeyWithValue("example.org/a-b", "original"))
		}
	})
	t.Run("retirement preserves required BMH fields and releases ownership", func(t *testing.T) {
		for _, scenario := range []string{"changed", "already-restored", "initially-equal", "interrupted", "interrupted-rerender", "race"} {
			t.Run(scenario, func(t *testing.T) {
				g := NewWithT(t)
				original := &unstructured.Unstructured{Object: map[string]interface{}{
					"apiVersion": "metal3.io/v1alpha1", "kind": "BareMetalHost",
					"metadata": map[string]interface{}{"name": "retirement-" + scenario, "namespace": instance.Namespace},
					"spec":     map[string]interface{}{"online": false, "automatedCleaningMode": "disabled"},
				}}
				g.Expect(c.Patch(ctx, original.DeepCopy(), client.Apply, client.FieldOwner("inventory"))).To(Succeed())
				desired := original.DeepCopy()
				g.Expect(unstructured.SetNestedField(desired.Object, scenario != "initially-equal", "spec", "online")).To(Succeed())
				g.Expect(unstructured.SetNestedField(desired.Object, "metadata", "spec", "automatedCleaningMode")).To(Succeed())
				apply(g, desired)
				if scenario == "already-restored" {
					reset := desired.DeepCopy()
					g.Expect(unstructured.SetNestedField(reset.Object, false, "spec", "online")).To(Succeed())
					apply(g, reset)
				}
				if scenario == "initially-equal" {
					relinquished := original.DeepCopy()
					delete(relinquished.Object, "spec")
					g.Expect(c.Patch(ctx, relinquished, client.Apply, client.FieldOwner("inventory"))).To(Succeed())
				}
				unstructured.RemoveNestedField(desired.Object, "spec", "online")
				if strings.HasPrefix(scenario, "interrupted") {
					interrupted := interceptor.NewClient(c, interceptor.Funcs{
						Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if patch.Type() == types.JSONPatchType {
								return fmt.Errorf("stopped before retirement")
							}
							return inner.Patch(ctx, obj, patch, opts...)
						},
					})
					_, err := applyRenderedObject(ctx, interrupted, log, instance, *desired)
					g.Expect(err).To(MatchError(ContainSubstring("stopped before retirement")))
					pending := read(g, original)
					online, _, err := unstructured.NestedBool(pending.Object, "spec", "online")
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(online).To(BeTrue())
					var recovery map[string]interface{}
					g.Expect(json.Unmarshal([]byte(pending.GetAnnotations()[restoration.Annotation]), &recovery)).To(Succeed())
					g.Expect(recovery["fields"]).To(ContainElement(And(
						HaveKeyWithValue("path", "/spec/online"), HaveKeyWithValue("retiring", true))))
				}
				if scenario == "interrupted-rerender" {
					g.Expect(unstructured.SetNestedField(desired.Object, true, "spec", "online")).To(Succeed())
					apply(g, desired)
					restore(g, desired)
					g.Expect(read(g, original).Object["spec"]).To(Equal(original.Object["spec"]))
					return
				}
				if scenario == "race" {
					raced := false
					racing := interceptor.NewClient(c, interceptor.Funcs{
						Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if !raced && patch.Type() == types.JSONPatchType && len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) == 0 {
								raced = true
								live := read(g, original)
								base := live.DeepCopy()
								annotations := live.GetAnnotations()
								annotations["external"] = "keep"
								live.SetAnnotations(annotations)
								g.Expect(inner.Patch(ctx, live, client.MergeFrom(base), client.FieldOwner("other-controller"))).To(Succeed())
							}
							return inner.Patch(ctx, obj, patch, opts...)
						},
					})
					_, err := applyRenderedObject(ctx, racing, log, instance, *desired)
					g.Expect(apierrors.IsConflict(err)).To(BeTrue())
				}
				beforeValidation := read(g, original)
				_, err := validateRenderedObject(ctx, c, log, instance, *desired)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(read(g, original).Object).To(Equal(beforeValidation.Object))
				for range 2 {
					apply(g, desired)
					g.Expect(read(g, original).Object["spec"]).To(Equal(map[string]interface{}{
						"online": false, "automatedCleaningMode": "metadata",
					}))
				}
				live := read(g, original)
				base := live.DeepCopy()
				g.Expect(unstructured.SetNestedField(live.Object, true, "spec", "online")).To(Succeed())
				g.Expect(c.Patch(ctx, live, client.MergeFrom(base), client.FieldOwner("other-controller"))).To(Succeed())
				apply(g, desired)
				restore(g, desired)
				g.Expect(read(g, original).Object["spec"]).To(Equal(map[string]interface{}{
					"online": true, "automatedCleaningMode": "disabled",
				}))
				if scenario == "race" {
					g.Expect(read(g, original).GetAnnotations()).To(HaveKeyWithValue("external", "keep"))
				}
			})
		}
	})
	t.Run("create-only preserves SSA field removal", func(t *testing.T) {
		g := NewWithT(t)
		desired := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]interface{}{"name": "created", "namespace": instance.Namespace},
			"data":     map[string]interface{}{"key": "value"},
		}}
		_, err := applyRenderedObject(ctx, c, log, instance, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		delete(desired.Object, "data")
		_, err = applyRenderedObject(ctx, c, log, instance, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		live := desired.DeepCopy()
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		g.Expect(live.Object).NotTo(HaveKey("data"))
		g.Expect(ci.GetOwner(live)).To(Equal("restoration-test_cluster"))
	})
}

// Only the BMH fields needed by this lifecycle test are modeled here. This is
// an API-server test of inventory adoption, not a BMO provisioning test.
func restorationBMHTestCRD() *apiextensionsv1.CustomResourceDefinition {
	crd := restorationTestCRD()
	crd.Name = "baremetalhosts.metal3.io"
	crd.Spec.Group = "metal3.io"
	crd.Spec.Names = apiextensionsv1.CustomResourceDefinitionNames{
		Plural: "baremetalhosts", Singular: "baremetalhost", Kind: "BareMetalHost", ListKind: "BareMetalHostList",
	}
	crd.Spec.Versions[0].Name = "v1alpha1"
	crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"] = apiextensionsv1.JSONSchemaProps{
		Type: "object", Required: []string{"online"}, Properties: map[string]apiextensionsv1.JSONSchemaProps{
			"online": {Type: "boolean"}, "automatedCleaningMode": {Type: "string"},
			"networkInterfaces": {Type: "array", XListType: ptr.To("atomic"),
				Items: &apiextensionsv1.JSONSchemaPropsOrArray{Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: ptr.To(true),
				}},
			},
		},
	}
	return crd
}

// startIntegrationEnv starts a local API server with the given CRDs and stops it
// when the test ends. An explicit advertise address lets the API server start in
// network namespaces without a default route, such as some CI containers.
func startIntegrationEnv(t *testing.T, crds ...*apiextensionsv1.CustomResourceDefinition) *rest.Config {
	t.Helper()
	g := NewWithT(t)
	env := &envtest.Environment{CRDs: crds}
	env.ControlPlane.GetAPIServer().Configure().Set("advertise-address", "127.0.0.1")
	cfg, err := env.Start()
	g.Expect(err).NotTo(HaveOccurred())
	t.Cleanup(func() { g.Expect(env.Stop()).To(Succeed()) })
	return cfg
}

// A structural CRD fixture exercises server-side defaults, atomic/granular maps,
// associative lists, nullable fields, and the status subresource. It deliberately
// has no external controller or webhook dependencies.
func restorationTestCRD() *apiextensionsv1.CustomResourceDefinition {
	stringMap := apiextensionsv1.JSONSchemaProps{Type: "object", AdditionalProperties: &apiextensionsv1.JSONSchemaPropsOrBool{
		Allows: true, Schema: &apiextensionsv1.JSONSchemaProps{Type: "string"},
	}}
	atomicMap := *stringMap.DeepCopy()
	atomicMap.XMapType = ptr.To("atomic")
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets.restoration.siteconfig.test"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "restoration.siteconfig.test", Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "widgets", Singular: "widget", Kind: "Widget", ListKind: "WidgetList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true,
				Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
						"spec": {Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
							"mode":     {Type: "string", Default: &apiextensionsv1.JSON{Raw: []byte(`"auto"`)}},
							"count":    {Type: "integer", Default: &apiextensionsv1.JSON{Raw: []byte(`1`)}},
							"nullable": {Type: "string", Nullable: true},
							"sub": {Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
								"set":       {Type: "string"},
								"defaulted": {Type: "string", Default: &apiextensionsv1.JSON{Raw: []byte(`"server"`)}},
							}},
							"extra": stringMap, "settings": atomicMap,
							"interfaces": {Type: "array", XListType: ptr.To("map"), XListMapKeys: []string{"name"},
								Items: &apiextensionsv1.JSONSchemaPropsOrArray{Schema: &apiextensionsv1.JSONSchemaProps{
									Type: "object", Required: []string{"name"}, Properties: map[string]apiextensionsv1.JSONSchemaProps{
										"name": {Type: "string"}, "target": {Type: "string"},
									},
								}},
							},
						}},
						"status": {Type: "object", XPreserveUnknownFields: ptr.To(true)},
					},
				}},
			}},
		},
	}
}
