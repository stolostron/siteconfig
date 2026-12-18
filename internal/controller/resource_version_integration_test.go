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
	"encoding/json"
	"testing"

	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
	"github.com/stolostron/siteconfig/internal/controller/deletion"
	cierrors "github.com/stolostron/siteconfig/internal/controller/errors"
	"github.com/stolostron/siteconfig/internal/controller/restoration"
)

func TestResourceVersionIntegration(t *testing.T) {
	g := NewWithT(t)
	g.Expect(apiextensionsv1.AddToScheme(scheme.Scheme)).To(Succeed())
	compatible := versionedRestorationCRD("compatible.siteconfig.test")
	incompatible := versionedRestorationCRD("incompatible.siteconfig.test")
	spec := incompatible.Spec.Versions[1].Schema.OpenAPIV3Schema.Properties["spec"]
	mode := spec.Properties["mode"]
	mode.Default = nil
	mode.Enum = []apiextensionsv1.JSON{{Raw: []byte(`"custom"`)}}
	spec.Properties["mode"] = mode
	pruned := versionedRestorationCRD("pruned.siteconfig.test")
	delete(pruned.Spec.Versions[1].Schema.OpenAPIV3Schema.Properties["spec"].Properties, "nullable")
	bmh := restorationBMHTestCRD()
	betaBMH := bmh.Spec.Versions[0].DeepCopy()
	betaBMH.Name, betaBMH.Storage = "v1beta1", false
	bmh.Spec.Versions = append(bmh.Spec.Versions, *betaBMH)
	cfg := startIntegrationEnv(t, compatible, incompatible, pruned, bmh)
	c, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
	g.Expect(err).NotTo(HaveOccurred())
	ctx, log := context.Background(), zap.NewNop()
	instance := &v1alpha1.ClusterInstance{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "versions"}}
	g.Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: instance.Namespace}})).To(Succeed())
	widget := func(group, version, name, mode string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": group + "/" + version, "kind": "Widget",
			"metadata": map[string]interface{}{"name": name, "namespace": instance.Namespace},
			"spec":     map[string]interface{}{"mode": mode},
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
	adopt := func(g *WithT, group, name string) *unstructured.Unstructured {
		original := widget(group, "v1alpha1", name, "original")
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		desired := widget(group, "v1alpha1", name, "custom")
		apply(g, desired)
		return desired
	}
	expectRestored := func(g *WithT, obj *unstructured.Unstructured) {
		live := read(g, obj)
		g.Expect(live.Object["spec"].(map[string]interface{})["mode"]).To(Equal("original"))
		g.Expect(restoration.HasRecord(live)).To(BeFalse())
		g.Expect(ci.GetOwner(live)).To(BeEmpty())
	}

	t.Run("BMH online and network interfaces survive reconciliation through v1beta1 and restore", func(t *testing.T) {
		g := NewWithT(t)
		original := widget("metal3.io", "v1alpha1", "inventory-host", "")
		original.SetKind("BareMetalHost")
		original.Object["spec"] = map[string]interface{}{
			"online": false, "networkInterfaces": []interface{}{map[string]interface{}{"name": "eth0", "purpose": "inventory"}},
		}
		desired := original.DeepCopy()
		desired.Object["spec"] = map[string]interface{}{
			"online": true, "networkInterfaces": []interface{}{map[string]interface{}{"name": "eth0", "purpose": "installation"}},
		}
		g.Expect(c.Create(ctx, original, client.FieldOwner("inventory"))).To(Succeed())
		apply(g, desired)
		desired.SetAPIVersion("metal3.io/v1beta1")
		apply(g, desired)
		apply(g, desired)
		live := read(g, desired)
		g.Expect(live.Object["spec"]).To(Equal(desired.Object["spec"]))
		g.Expect(restoration.Restore(ctx, c, instance, live)).To(Succeed())
		live = read(g, desired)
		g.Expect(live.Object["spec"]).To(Equal(original.Object["spec"]))
		g.Expect(restoration.HasRecord(live)).To(BeFalse())
		g.Expect(ci.GetOwner(live)).To(BeEmpty())
	})
	t.Run("second reconciliation changes versions without replacing the original baseline or duplicating tracking", func(t *testing.T) {
		g := NewWithT(t)
		desired := adopt(g, compatible.Spec.Group, "reconcile")
		ciCopy := instance.DeepCopy()
		old, err := ci.NewRenderedObject(desired.Object)
		g.Expect(err).NotTo(HaveOccurred())
		ciCopy.Status.ManifestsRendered = []v1alpha1.ManifestReference{*old.ManifestReference()}
		desired.SetAPIVersion(compatible.Spec.Group + "/v1beta1")
		desired.Object["spec"].(map[string]interface{})["mode"] = "subsequent"
		before := read(g, desired)
		_, err = validateRenderedObject(ctx, c, log, ciCopy, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(read(g, desired).Object).To(Equal(before.Object))
		rendered, err := ci.NewRenderedObject(desired.Object)
		g.Expect(err).NotTo(HaveOccurred())
		reconciler := &ClusterInstanceReconciler{Client: c, Log: log}
		// A successful dry-run against the new version must not move the tracked
		// version before a real apply through it succeeds.
		validated, ok, err := reconciler.executeRenderedManifests(ctx, c, log, ciCopy, []ci.RenderedObject{*rendered},
			v1alpha1.ManifestRenderedValidated, validateRenderedObject)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(ok).To(BeTrue())
		g.Expect(validated).To(HaveLen(1))
		g.Expect(*validated[0].APIGroup).To(Equal(*old.ManifestReference().APIGroup))
		// Nor may a rejected real apply through the new version move it.
		rejecting := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if patch.Type() == types.ApplyPatchType && len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) == 0 {
					return apierrors.NewBadRequest("rejected apply")
				}
				return inner.Patch(ctx, obj, patch, opts...)
			},
		})
		rejected, ok, err := reconciler.executeRenderedManifests(ctx, rejecting, log, ciCopy, []ci.RenderedObject{*rendered},
			v1alpha1.ManifestRenderedSuccess, applyRenderedObject)
		g.Expect(err).To(MatchError(ContainSubstring("rejected apply")))
		g.Expect(ok).To(BeFalse())
		g.Expect(rejected).To(HaveLen(1))
		g.Expect(*rejected[0].APIGroup).To(Equal(*old.ManifestReference().APIGroup))
		g.Expect(read(g, desired).Object).To(Equal(before.Object))
		refs, ok, err := reconciler.executeRenderedManifests(ctx, c, log, ciCopy, []ci.RenderedObject{*rendered}, v1alpha1.ManifestRenderedSuccess, applyRenderedObject)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(ok).To(BeTrue())
		g.Expect(refs).To(HaveLen(1))
		g.Expect(*refs[0].APIGroup).To(Equal(desired.GetAPIVersion()))
		// Reinstall exclusions must identify the same resource across versions.
		ciCopy.Status.ManifestsRendered = refs
		before = read(g, desired)
		done, err := (&deletion.DeletionHandler{Client: c, Logger: log}).DeleteObjects(
			ctx, ciCopy, []ci.RenderedObject{*rendered}, []ci.RenderedObject{*old}, nil)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(done).To(BeTrue())
		g.Expect(read(g, desired).Object).To(Equal(before.Object))
		apply(g, desired)
		live := read(g, desired)
		var record map[string]interface{}
		g.Expect(json.Unmarshal([]byte(live.GetAnnotations()[restoration.Annotation]), &record)).To(Succeed())
		g.Expect(record["apiVersion"]).To(Equal(desired.GetAPIVersion()))
		g.Expect(restoration.Restore(ctx, c, instance, live)).To(Succeed())
		expectRestored(g, desired)
	})
	t.Run("restores in another served version without first reconciling through it", func(t *testing.T) {
		g := NewWithT(t)
		desired := adopt(g, compatible.Spec.Group, "restore-direct")
		desired.SetAPIVersion(compatible.Spec.Group + "/v1beta1")
		g.Expect(restoration.Restore(ctx, c, instance, read(g, desired))).To(Succeed())
		expectRestored(g, desired)
	})
	t.Run("field omission during a version switch restores the first baseline", func(t *testing.T) {
		g := NewWithT(t)
		desired := adopt(g, compatible.Spec.Group, "omission")
		desired.SetAPIVersion(compatible.Spec.Group + "/v1beta1")
		delete(desired.Object, "spec")
		apply(g, desired)
		live := read(g, desired)
		g.Expect(live.Object["spec"].(map[string]interface{})["mode"]).To(Equal("original"))
		g.Expect(restoration.HasRecord(live)).To(BeTrue())
		g.Expect(restoration.Restore(ctx, c, instance, live)).To(Succeed())
		expectRestored(g, desired)
	})
	t.Run("incompatible original values block only restoration, without mutation", func(t *testing.T) {
		g := NewWithT(t)
		desired := adopt(g, incompatible.Spec.Group, "invalid-original")
		desired.SetAPIVersion(incompatible.Spec.Group + "/v1beta1")
		// Reconciliation in the new version does not preview restoration; the
		// incompatible baseline is detected only when cleanup restores it.
		apply(g, desired)
		before := read(g, desired)
		g.Expect(before.Object["spec"].(map[string]interface{})["mode"]).To(Equal("custom"))
		g.Expect(restoration.HasRecord(before)).To(BeTrue())
		g.Expect(cierrors.IsRestorationConflictError(restoration.Restore(ctx, c, instance, read(g, desired)))).To(BeTrue())
		g.Expect(read(g, desired).Object).To(Equal(before.Object))
	})
	t.Run("version transitions preserve the baseline despite externally changed fields", func(t *testing.T) {
		g := NewWithT(t)
		desired := adopt(g, compatible.Spec.Group, "conflict")
		live := read(g, desired)
		base := live.DeepCopy()
		live.Object["spec"].(map[string]interface{})["mode"] = "external"
		g.Expect(c.Patch(ctx, live, client.MergeFrom(base))).To(Succeed())
		desired.SetAPIVersion(compatible.Spec.Group + "/v1beta1")
		apply(g, desired)
		g.Expect(restoration.Restore(ctx, c, instance, read(g, desired))).To(Succeed())
		expectRestored(g, desired)
	})
	t.Run("pruned original values retain recovery metadata", func(t *testing.T) {
		g := NewWithT(t)
		// Model interrupted retirement: SSA already removed nullable, but the
		// saved original still needs restoring. The new schema prunes that field.
		live := widget(pruned.Spec.Group, "v1alpha1", "pruning", "original")
		live.SetLabels(map[string]string{ci.OwnedByLabel: "versions_cluster"})
		data, err := json.Marshal(map[string]interface{}{
			"version": 1, "owner": "versions_cluster", "apiVersion": live.GetAPIVersion(),
			"fields": []map[string]interface{}{{"path": "/spec/nullable", "original": "original", "retiring": true}},
		})
		g.Expect(err).NotTo(HaveOccurred())
		live.SetAnnotations(map[string]string{restoration.Annotation: string(data), restoration.AdoptedAnnotation: "true"})
		g.Expect(c.Create(ctx, live)).To(Succeed())
		live.SetAPIVersion(pruned.Spec.Group + "/v1beta1")
		before := read(g, live)
		err = restoration.Restore(ctx, c, instance, read(g, live))
		g.Expect(cierrors.IsRestorationConflictError(err)).To(BeTrue())
		g.Expect(err.Error()).To(ContainSubstring("/spec/nullable"))
		g.Expect(read(g, live).Object).To(Equal(before.Object))
	})
	t.Run("a write after restoration preview prevents committing a stale patch", func(t *testing.T) {
		g := NewWithT(t)
		desired := adopt(g, compatible.Spec.Group, "race")
		racing := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) == 0 && patch.Type() == types.JSONPatchType {
					live := read(g, desired)
					base := live.DeepCopy()
					live.Object["spec"].(map[string]interface{})["nullable"] = "external"
					g.Expect(inner.Patch(ctx, live, client.MergeFrom(base))).To(Succeed())
				}
				return inner.Patch(ctx, obj, patch, opts...)
			},
		})
		err := restoration.Restore(ctx, racing, instance, read(g, desired))
		g.Expect(apierrors.IsConflict(err)).To(BeTrue())
		g.Expect(restoration.HasRecord(read(g, desired))).To(BeTrue())
		g.Expect(restoration.Restore(ctx, c, instance, read(g, desired))).To(Succeed())
		expectRestored(g, desired)
		g.Expect(read(g, desired).Object["spec"].(map[string]interface{})["nullable"]).To(Equal("external"))
	})
}

func versionedRestorationCRD(group string) *apiextensionsv1.CustomResourceDefinition {
	crd := restorationTestCRD()
	crd.Spec.Group, crd.Name = group, "widgets."+group
	crd.Spec.Versions[0].Name = "v1alpha1"
	beta := crd.Spec.Versions[0].DeepCopy()
	beta.Name, beta.Storage = "v1beta1", false
	crd.Spec.Versions = append(crd.Spec.Versions, *beta)
	return crd
}
