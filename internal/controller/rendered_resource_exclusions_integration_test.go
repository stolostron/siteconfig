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

	t.Run("Secrets are never adopted", func(t *testing.T) {
		g := NewWithT(t)
		instance := originalInstance.DeepCopy()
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
}
