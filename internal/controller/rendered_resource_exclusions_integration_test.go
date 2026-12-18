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
	"testing"

	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
	"github.com/stolostron/siteconfig/internal/controller/deletion"
	cierrors "github.com/stolostron/siteconfig/internal/controller/errors"
	"github.com/stolostron/siteconfig/internal/controller/restoration"
)

func testRestorationExclusions(t *testing.T, c client.WithWatch, originalInstance *v1alpha1.ClusterInstance) {
	ctx, log := context.Background(), zap.NewNop()
	resource := func(kind, name string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": kind,
			"metadata": map[string]interface{}{"name": name, "namespace": originalInstance.Namespace},
			"data":     map[string]interface{}{"key": "b2xk"},
		}}
	}
	read := func(g *WithT, obj *unstructured.Unstructured) *unstructured.Unstructured {
		live := obj.DeepCopy()
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), live)).To(Succeed())
		return live
	}
	apply := func(g *WithT, instance *v1alpha1.ClusterInstance, obj *unstructured.Unstructured) {
		_, err := validateRenderedObject(ctx, c, log, instance, *obj)
		g.Expect(err).NotTo(HaveOccurred())
		_, err = applyRenderedObject(ctx, c, log, instance, *obj)
		g.Expect(err).NotTo(HaveOccurred())
	}
	cleanup := func(g *WithT, instance *v1alpha1.ClusterInstance, obj *unstructured.Unstructured, deleted bool) {
		rendered, err := ci.NewRenderedObject(obj.Object)
		g.Expect(err).NotTo(HaveOccurred())
		handler := &deletion.DeletionHandler{Client: c, Logger: log}
		for attempt := range 2 {
			_, err := handler.DeleteObject(ctx, instance, *rendered, nil)
			if attempt == 1 && !deleted {
				// Restoration released the ownership label on the first call.
				g.Expect(cierrors.IsNotOwnedObject(err)).To(BeTrue())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
		}
		live := obj.DeepCopy()
		err = c.Get(ctx, client.ObjectKeyFromObject(obj), live)
		if deleted {
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
		} else {
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(ci.GetOwner(live)).To(BeEmpty())
			g.Expect(restoration.HasRecord(live)).To(BeFalse())
		}
	}

	for _, state := range []string{"absent", "false", "true", "adopted", "adopted-retired", "live-immutable"} {
		t.Run("immutable ConfigMap uses normal lifecycle from "+state, func(t *testing.T) {
			g := NewWithT(t)
			original := resource("ConfigMap", "immutable-"+state)
			if state == "false" || state == "true" || state == "live-immutable" {
				original.Object["immutable"] = state != "false"
			}
			g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
			desired := resource("ConfigMap", original.GetName())
			if state == "adopted" || state == "adopted-retired" {
				desired.Object["data"] = map[string]interface{}{"key": "intermediate"}
				if state == "adopted-retired" {
					desired.Object["data"].(map[string]interface{})["retired"] = "temporary"
				}
				apply(g, originalInstance, desired)
				if state == "adopted-retired" {
					unstructured.RemoveNestedField(desired.Object, "data", "retired")
					apply(g, originalInstance, desired)
				}
				g.Expect(restoration.HasRecord(read(g, original))).To(BeTrue())
			}
			if state != "live-immutable" {
				desired.Object["immutable"] = true
			}
			if state != "true" && state != "live-immutable" {
				desired.Object["data"] = map[string]interface{}{"key": "changed"}
			}
			before := read(g, original)
			_, err := validateRenderedObject(ctx, c, log, originalInstance, *desired)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(read(g, original).Object).To(Equal(before.Object))
			if state == "adopted" || state == "adopted-retired" {
				invalid := desired.DeepCopy()
				invalid.Object["data"] = map[string]interface{}{"invalid/key": "rejected"}
				_, err = applyRenderedObject(ctx, c, log, originalInstance, *invalid)
				g.Expect(apierrors.IsInvalid(err)).To(BeTrue())
				g.Expect(read(g, original).Object).To(Equal(before.Object))
			}
			for range 2 {
				_, err = applyRenderedObject(ctx, c, log, originalInstance, *desired)
				g.Expect(err).NotTo(HaveOccurred())
			}
			live := read(g, original)
			g.Expect(live.GetUID()).To(Equal(before.GetUID()))
			g.Expect(live.Object["immutable"]).To(BeTrue())
			g.Expect(live.Object["data"]).To(Equal(desired.Object["data"]))
			if state == "adopted-retired" {
				// Retirement gave another manager ownership of the annotations.
				// Cleanup must delete even when ordinary SSA leaves them intact.
				g.Expect(restoration.HasRecord(live)).To(BeTrue())
			} else {
				g.Expect(restoration.HasRecord(live)).To(BeFalse())
			}
			other := originalInstance.DeepCopy()
			other.Name = "another-ci"
			_, err = applyRenderedObject(ctx, c, log, other, *desired)
			g.Expect(err).To(HaveOccurred())
			g.Expect(read(g, original).Object).To(Equal(live.Object))
			cleanup(g, originalInstance, desired, true)
		})
	}

	t.Run("whole Kind uses legacy lifecycle and preserves competing claims", func(t *testing.T) {
		g := NewWithT(t)
		instance := originalInstance.DeepCopy()
		instance.Spec.RestorationExclusions = []v1alpha1.RestorationExclusion{{Group: "", Kind: "ConfigMap"}}
		original := resource("ConfigMap", "excluded-kind")
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := resource("ConfigMap", original.GetName())
		desired.Object["data"] = map[string]interface{}{"key": "changed"}
		before := read(g, original)
		_, err := validateRenderedObject(ctx, c, log, instance, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(read(g, original).Object).To(Equal(before.Object))
		apply(g, instance, desired)
		live := read(g, desired)
		g.Expect(live.Object["data"]).To(Equal(desired.Object["data"]))
		g.Expect(restoration.HasRecord(live)).To(BeFalse())
		other := instance.DeepCopy()
		other.Name = "another-ci"
		_, err = applyRenderedObject(ctx, c, log, other, *desired)
		g.Expect(err).To(HaveOccurred())
		g.Expect(read(g, original).Object).To(Equal(live.Object))
		cleanup(g, instance, desired, true)
	})

	t.Run("Secrets never adopt even with path rules", func(t *testing.T) {
		g := NewWithT(t)
		instance := originalInstance.DeepCopy()
		instance.Spec.RestorationExclusions = []v1alpha1.RestorationExclusion{{
			Group: "", Kind: "Secret", Paths: []string{"/metadata/annotations/example.org~1*"},
		}}
		for _, existing := range []bool{true, false} {
			name := "excluded-existing-secret"
			if !existing {
				name = "excluded-created-secret"
			}
			original := resource("Secret", name)
			if existing {
				g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
			}
			desired := resource("Secret", name)
			delete(desired.Object, "data")
			desired.Object["stringData"] = map[string]interface{}{"key": "new"}
			_, err := validateRenderedObject(ctx, c, log, instance, *desired)
			g.Expect(err).NotTo(HaveOccurred())
			if !existing {
				g.Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(original), original))).To(BeTrue())
			}
			for range 2 {
				apply(g, instance, desired)
				live := read(g, desired)
				g.Expect(restoration.HasRecord(live)).To(BeFalse())
				g.Expect(live.Object["data"]).To(Equal(map[string]interface{}{"key": "bmV3"}))
			}
			cleanup(g, instance, desired, true)
		}
	})

	t.Run("wildcard paths are not captured retired or restored", func(t *testing.T) {
		g := NewWithT(t)
		instance := originalInstance.DeepCopy()
		instance.Spec.RestorationExclusions = []v1alpha1.RestorationExclusion{{Group: "", Kind: "ConfigMap", Paths: []string{
			"/data/excluded*", "/metadata/annotations/example.org~1*",
		}}}
		original := resource("ConfigMap", "excluded-paths")
		original.Object["data"] = map[string]interface{}{"key": "old", "excluded-one": "private-original", "excluded-two": "original-two"}
		original.SetAnnotations(map[string]string{"example.org/token": "original-token", "other.org/key": "original-other"})
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := resource("ConfigMap", original.GetName())
		desired.Object["data"] = map[string]interface{}{"key": "new", "excluded-one": "new-one", "excluded-two": "new-two"}
		desired.SetAnnotations(map[string]string{"example.org/token": "new-token", "other.org/key": "new-other"})
		for range 2 {
			apply(g, instance, desired)
		}
		live := read(g, desired)
		recovery := live.GetAnnotations()[restoration.Annotation]
		g.Expect(recovery).NotTo(ContainSubstring("private-original"))
		g.Expect(recovery).NotTo(ContainSubstring("original-two"))
		g.Expect(recovery).NotTo(ContainSubstring("original-token"))
		g.Expect(recovery).To(ContainSubstring("original-other"))
		unstructured.RemoveNestedField(desired.Object, "data", "excluded-one")
		apply(g, instance, desired)
		g.Expect(read(g, desired).Object["data"]).NotTo(HaveKey("excluded-one"))
		cleanup(g, instance, desired, false)
		live = read(g, desired)
		g.Expect(live.Object["data"]).To(Equal(map[string]interface{}{"key": "old", "excluded-two": "new-two"}))
		g.Expect(live.GetAnnotations()).To(Equal(map[string]string{"example.org/token": "new-token", "other.org/key": "original-other"}))
	})

	t.Run("child filters exclude whole atomic maps and lists", func(t *testing.T) {
		g := NewWithT(t)
		instance := originalInstance.DeepCopy()
		instance.Spec.RestorationExclusions = []v1alpha1.RestorationExclusion{{
			Group: "restoration.siteconfig.test", Kind: "Widget", Paths: []string{"/spec/settings/one", "/spec/interfaces/*/target"},
		}}
		original := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "restoration.siteconfig.test/v1", "kind": "Widget",
			"metadata": map[string]interface{}{"name": "excluded-atomic", "namespace": instance.Namespace},
			"spec": map[string]interface{}{
				"mode": "original", "settings": map[string]interface{}{"one": "private-map", "two": "old"},
				"interfaces": []interface{}{map[string]interface{}{"name": "ci", "target": "private-list"}},
			},
		}}
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := original.DeepCopy()
		desired.SetResourceVersion("")
		desired.SetManagedFields(nil)
		desired.Object["spec"] = map[string]interface{}{
			"mode": "new", "settings": map[string]interface{}{"one": "new", "two": "changed"},
			"interfaces": []interface{}{map[string]interface{}{"name": "ci", "target": "changed"}},
		}
		apply(g, instance, desired)
		live := read(g, desired)
		g.Expect(live.GetAnnotations()[restoration.Annotation]).NotTo(ContainSubstring("private-map"))
		g.Expect(live.GetAnnotations()[restoration.Annotation]).NotTo(ContainSubstring("private-list"))
		cleanup(g, instance, desired, false)
		live = read(g, desired)
		g.Expect(live.Object["spec"]).To(HaveKeyWithValue("mode", "original"))
		g.Expect(live.Object["spec"]).To(HaveKeyWithValue("settings", desired.Object["spec"].(map[string]interface{})["settings"]))
		g.Expect(live.Object["spec"]).To(HaveKeyWithValue("interfaces", desired.Object["spec"].(map[string]interface{})["interfaces"]))
	})

	t.Run("adding path rules drops saved values before retirement or cleanup", func(t *testing.T) {
		g := NewWithT(t)
		for _, applyAgain := range []bool{true, false} {
			instance := originalInstance.DeepCopy()
			name := "excluded-after-capture-cleanup"
			if applyAgain {
				name = "excluded-after-capture-apply"
			}
			original := resource("ConfigMap", name)
			g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
			desired := resource("ConfigMap", name)
			desired.Object["data"] = map[string]interface{}{"key": "changed"}
			apply(g, instance, desired)
			instance.Spec.RestorationExclusions = []v1alpha1.RestorationExclusion{{Group: "", Kind: "ConfigMap", Paths: []string{"/data/**"}}}
			if applyAgain {
				delete(desired.Object, "data")
				apply(g, instance, desired)
				var recovery map[string]interface{}
				g.Expect(json.Unmarshal([]byte(read(g, desired).GetAnnotations()[restoration.Annotation]), &recovery)).To(Succeed())
				g.Expect(recovery["fields"]).NotTo(ContainElement(HaveKeyWithValue("path", "/data/key")))
			}
			cleanup(g, instance, desired, false)
			live := read(g, desired)
			if applyAgain {
				g.Expect(live.Object["data"]).To(BeNil())
			} else {
				g.Expect(live.Object["data"]).To(Equal(desired.Object["data"]))
			}
		}
	})

	t.Run("descendant path rules keep cleanup of maps SiteConfig introduced", func(t *testing.T) {
		g := NewWithT(t)
		instance := originalInstance.DeepCopy()
		instance.Spec.RestorationExclusions = []v1alpha1.RestorationExclusion{{
			Group: "restoration.siteconfig.test", Kind: "Widget", Paths: []string{"/spec/extra/excluded"},
		}}
		// The schema defaults spec.mode only once spec exists, so restoration
		// must remove the introduced spec map, not just the rendered field.
		original := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "restoration.siteconfig.test/v1", "kind": "Widget",
			"metadata": map[string]interface{}{"name": "excluded-descendant", "namespace": originalInstance.Namespace},
		}}
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		g.Expect(read(g, original).Object).NotTo(HaveKey("spec"))
		desired := original.DeepCopy()
		desired.SetResourceVersion("")
		desired.SetManagedFields(nil)
		desired.Object["spec"] = map[string]interface{}{"extra": map[string]interface{}{"included": "managed"}}
		apply(g, instance, desired)
		live := read(g, original)
		g.Expect(live.Object["spec"]).To(HaveKeyWithValue("mode", "auto"))
		g.Expect(live.GetAnnotations()[restoration.Annotation]).To(
			And(ContainSubstring(`"/spec"`), ContainSubstring(`"/spec/extra"`)))
		cleanup(g, instance, desired, false)
		g.Expect(read(g, original).Object).NotTo(HaveKey("spec"))
	})
	t.Run("descendant path rules keep an introduced map another writer filled atomically", func(t *testing.T) {
		g := NewWithT(t)
		instance := originalInstance.DeepCopy()
		instance.Spec.RestorationExclusions = []v1alpha1.RestorationExclusion{{
			Group: "restoration.siteconfig.test", Kind: "Widget", Paths: []string{"/spec/settings/debug"},
		}}
		original := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "restoration.siteconfig.test/v1", "kind": "Widget",
			"metadata": map[string]interface{}{"name": "excluded-atomic-child", "namespace": originalInstance.Namespace},
			"spec":     map[string]interface{}{},
		}}
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		// An empty introduced map cannot be classified as atomic or granular, so
		// it is recorded as a parent rather than as a whole-value field.
		desired := original.DeepCopy()
		desired.SetResourceVersion("")
		desired.SetManagedFields(nil)
		g.Expect(unstructured.SetNestedMap(desired.Object, map[string]interface{}{}, "spec", "settings")).To(Succeed())
		apply(g, instance, desired)
		g.Expect(read(g, original).GetAnnotations()[restoration.Annotation]).To(ContainSubstring(`"/spec/settings"`))
		// Another writer then fills the atomic map, including the excluded entry.
		settings := map[string]interface{}{"debug": "true", "mode": "fast"}
		live := read(g, original)
		g.Expect(unstructured.SetNestedMap(live.Object, settings, "spec", "settings")).To(Succeed())
		g.Expect(c.Update(ctx, live, client.FieldOwner("other-controller"))).To(Succeed())
		cleanup(g, instance, desired, false)
		value, found, err := unstructured.NestedMap(read(g, original).Object, "spec", "settings")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(value).To(Equal(settings))
	})
	t.Run("Kind exclusion added later preserves existing recovery", func(t *testing.T) {
		g := NewWithT(t)
		instance := originalInstance.DeepCopy()
		original := resource("ConfigMap", "excluded-after-adoption")
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := resource("ConfigMap", original.GetName())
		desired.Object["data"] = map[string]interface{}{"key": "changed"}
		apply(g, instance, desired)
		instance.Spec.RestorationExclusions = []v1alpha1.RestorationExclusion{{Group: "", Kind: "ConfigMap"}}
		apply(g, instance, desired)
		g.Expect(restoration.HasRecord(read(g, desired))).To(BeTrue())
		cleanup(g, instance, desired, false)
		g.Expect(read(g, desired).Object["data"]).To(Equal(original.Object["data"]))
	})
	t.Run("selectors distinguish API groups", func(t *testing.T) {
		g := NewWithT(t)
		instance := originalInstance.DeepCopy()
		instance.Spec.RestorationExclusions = []v1alpha1.RestorationExclusion{{Group: "another.example", Kind: "ConfigMap"}}
		original := resource("ConfigMap", "nonmatching-exclusion")
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := resource("ConfigMap", original.GetName())
		desired.Object["data"] = map[string]interface{}{"key": "changed"}
		apply(g, instance, desired)
		g.Expect(restoration.HasRecord(read(g, desired))).To(BeTrue())
		cleanup(g, instance, desired, false)
		g.Expect(read(g, desired).Object["data"]).To(Equal(original.Object["data"]))
	})

	t.Run("excluded initially equal fields retain SSA omission behavior", func(t *testing.T) {
		g := NewWithT(t)
		instance := originalInstance.DeepCopy()
		instance.Spec.RestorationExclusions = []v1alpha1.RestorationExclusion{{Group: "", Kind: "ConfigMap", Paths: []string{"/data/key"}}}
		original := resource("ConfigMap", "excluded-initially-equal")
		g.Expect(c.Patch(ctx, original.DeepCopy(), client.Apply, client.FieldOwner("inventory"))).To(Succeed())
		desired := resource("ConfigMap", original.GetName())
		apply(g, instance, desired)
		relinquished := resource("ConfigMap", original.GetName())
		delete(relinquished.Object, "data")
		g.Expect(c.Patch(ctx, relinquished, client.Apply, client.FieldOwner("inventory"))).To(Succeed())
		delete(desired.Object, "data")
		apply(g, instance, desired)
		g.Expect(read(g, desired).Object["data"]).To(BeNil())
		cleanup(g, instance, desired, false)
		g.Expect(read(g, desired).Object["data"]).To(BeNil())
	})

	t.Run("excluded required fields are not retained for retirement", func(t *testing.T) {
		g := NewWithT(t)
		instance := originalInstance.DeepCopy()
		instance.Spec.RestorationExclusions = []v1alpha1.RestorationExclusion{{Group: "metal3.io", Kind: "BareMetalHost", Paths: []string{"/spec/online"}}}
		original := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "metal3.io/v1alpha1", "kind": "BareMetalHost",
			"metadata": map[string]interface{}{"name": "excluded-required", "namespace": instance.Namespace},
			"spec":     map[string]interface{}{"online": false},
		}}
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": original.GetAPIVersion(), "kind": original.GetKind(),
			"metadata": map[string]interface{}{"name": original.GetName(), "namespace": instance.Namespace},
			"spec":     map[string]interface{}{"online": true},
		}}
		apply(g, instance, desired)
		before := read(g, desired)
		delete(desired.Object, "spec")
		_, err := validateRenderedObject(ctx, c, log, instance, *desired)
		g.Expect(apierrors.IsInvalid(err)).To(BeTrue())
		g.Expect(read(g, desired).Object).To(Equal(before.Object))
		cleanup(g, instance, desired, false)
		g.Expect(read(g, desired).Object["spec"]).To(HaveKeyWithValue("online", true))
	})
}
