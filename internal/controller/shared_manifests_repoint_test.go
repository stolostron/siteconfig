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
	"errors"
	"fmt"
	"testing"

	"github.com/onsi/gomega"
	hivev1 "github.com/openshift/hive/apis/hive/v1"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
)

type installerRepointFixture struct {
	g          *gomega.WithT
	ctx        context.Context
	client     client.Client
	scheme     *runtime.Scheme
	r          *ClusterInstanceReconciler
	instance   *v1alpha1.ClusterInstance
	template   *corev1.ConfigMap
	live       *unstructured.Unstructured
	kind       string
	apiVersion string
	field      string
}

func newInstallerRepointFixture(t *testing.T, kind string, liveRefs []interface{}, liveFieldPresent bool) *installerRepointFixture {
	g := gomega.NewWithT(t)
	ctx := context.Background()
	scheme := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(scheme)).To(gomega.Succeed())
	g.Expect(hivev1.AddToScheme(scheme)).To(gomega.Succeed())
	g.Expect(v1alpha1.AddToScheme(scheme)).To(gomega.Succeed())

	field := "manifestsConfigMapRefs"
	version := "v1beta1"
	if kind == "ImageClusterInstall" {
		field = "extraManifestsRefs"
		version = "v1alpha1"
	}

	instance := &v1alpha1.ClusterInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "cluster", UID: "ci"},
		Spec: v1alpha1.ClusterInstanceSpec{
			ClusterName:            "cluster",
			ClusterImageSetNameRef: "image",
			TemplateRefs:           []v1alpha1.TemplateRef{{Name: "template", Namespace: "cluster"}},
			ExtraManifestsRefs:     []v1alpha1.ExtraManifestReference{{Name: "v2", Namespace: v1alpha1.SharedResourcesNamespace}},
		},
		Status: v1alpha1.ClusterInstanceStatus{Conditions: []metav1.Condition{{
			Type: string(v1alpha1.ClusterProvisioned), Status: metav1.ConditionTrue, Reason: string(v1alpha1.Completed),
		}}},
	}

	template := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "template", Namespace: "cluster"},
		Data: map[string]string{"installer": fmt.Sprintf(`apiVersion: extensions.hive.openshift.io/%s
kind: %s
metadata:
  name: cluster
  namespace: cluster
spec:
  %s:
{{ range .Spec.ExtraManifestsRefs }}
    - name: {{ .Name }}
{{ end }}
  unchanged: keep
`, version, kind, field)},
	}

	liveSpec := map[string]interface{}{"unchanged": "live"}
	if liveFieldPresent {
		liveSpec[field] = liveRefs
	}
	live := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "extensions.hive.openshift.io/" + version,
		"kind":       kind,
		"metadata":   map[string]interface{}{"name": "cluster", "namespace": "cluster"},
		"spec":       liveSpec,
	}}

	f := &installerRepointFixture{
		g:          g,
		ctx:        ctx,
		scheme:     scheme,
		instance:   instance,
		template:   template,
		live:       live,
		kind:       kind,
		apiVersion: "extensions.hive.openshift.io/" + version,
		field:      field,
	}
	f.rebuild()
	return f
}

// rebuild constructs the fixture client from the current fixture objects, so tests can mutate the
// live installer (or add objects and interceptors) before the controller runs.
func (f *installerRepointFixture) rebuild(objs ...client.Object) {
	all := []client.Object{
		f.instance, f.template, f.live,
		&hivev1.ClusterImageSet{ObjectMeta: metav1.ObjectMeta{Name: "image"}},
	}
	all = append(all, objs...)
	f.client = fake.NewClientBuilder().
		WithScheme(f.scheme).
		WithObjects(all...).
		WithStatusSubresource(f.instance).
		Build()
	f.r = &ClusterInstanceReconciler{
		Client: f.client, Scheme: f.scheme, Log: zap.NewNop(), TmplEngine: ci.NewTemplateEngine(),
	}
}

func (f *installerRepointFixture) renderedInstaller() unstructured.Unstructured {
	objects, err := f.r.renderManifests(f.ctx, f.r.Log, f.instance)
	f.g.Expect(err).NotTo(gomega.HaveOccurred())
	f.g.Expect(f.r.preserveInstallerManifestRefs(f.ctx, f.r.Log, f.instance, objects)).To(gomega.Succeed())
	for _, rendered := range objects.GetRenderObjects() {
		if rendered.GetKind() == f.kind {
			return rendered.GetObject()
		}
	}
	f.g.Expect(true).To(gomega.BeFalse(), "rendered installer %s not found", f.kind)
	return unstructured.Unstructured{}
}

func refsOf(entries ...string) []interface{} {
	refs := make([]interface{}, 0, len(entries))
	for _, name := range entries {
		refs = append(refs, map[string]interface{}{"name": name})
	}
	return refs
}

func TestPreserveInstallerManifestRefs(t *testing.T) {
	for _, kind := range []string{"AgentClusterInstall", "ImageClusterInstall"} {
		t.Run(kind+"/preserves-live-reference", func(t *testing.T) {
			f := newInstallerRepointFixture(t, kind, refsOf("v1"), true)
			rendered := f.renderedInstaller()
			refs, found, err := unstructured.NestedSlice(rendered.Object, "spec", f.field)
			f.g.Expect(err).NotTo(gomega.HaveOccurred())
			f.g.Expect(found).To(gomega.BeTrue())
			f.g.Expect(refs).To(gomega.Equal(refsOf("v1")))
			f.g.Expect(rendered.Object["spec"]).To(gomega.HaveKeyWithValue("unchanged", "keep"))
		})
	}

	t.Run("preserves-multiple-entries-and-order", func(t *testing.T) {
		f := newInstallerRepointFixture(t, "AgentClusterInstall", refsOf("v1", "extra", "v1"), true)
		rendered := f.renderedInstaller()
		refs, _, err := unstructured.NestedSlice(rendered.Object, "spec", f.field)
		f.g.Expect(err).NotTo(gomega.HaveOccurred())
		f.g.Expect(refs).To(gomega.Equal(refsOf("v1", "extra", "v1")))
	})

	t.Run("removes-field-absent-from-live-installer", func(t *testing.T) {
		f := newInstallerRepointFixture(t, "AgentClusterInstall", nil, false)
		rendered := f.renderedInstaller()
		_, found, err := unstructured.NestedSlice(rendered.Object, "spec", f.field)
		f.g.Expect(err).NotTo(gomega.HaveOccurred())
		f.g.Expect(found).To(gomega.BeFalse())
	})

	t.Run("preserves-empty-list", func(t *testing.T) {
		f := newInstallerRepointFixture(t, "AgentClusterInstall", []interface{}{}, true)
		rendered := f.renderedInstaller()
		refs, found, err := unstructured.NestedSlice(rendered.Object, "spec", f.field)
		f.g.Expect(err).NotTo(gomega.HaveOccurred())
		f.g.Expect(found).To(gomega.BeTrue())
		f.g.Expect(refs).To(gomega.BeEmpty())
	})

	t.Run("keeps-rendered-references-before-provisioning", func(t *testing.T) {
		f := newInstallerRepointFixture(t, "AgentClusterInstall", refsOf("v1"), true)
		f.instance.Status.Conditions = nil
		f.rebuild()
		rendered := f.renderedInstaller()
		refs, _, err := unstructured.NestedSlice(rendered.Object, "spec", f.field)
		f.g.Expect(err).NotTo(gomega.HaveOccurred())
		f.g.Expect(refs).To(gomega.Equal(refsOf("v2")))
	})

	t.Run("keeps-rendered-references-when-provisioning-false", func(t *testing.T) {
		f := newInstallerRepointFixture(t, "AgentClusterInstall", refsOf("v1"), true)
		meta.SetStatusCondition(&f.instance.Status.Conditions, metav1.Condition{
			Type: string(v1alpha1.ClusterProvisioned), Status: metav1.ConditionFalse, Reason: string(v1alpha1.InProgress),
		})
		f.rebuild()
		rendered := f.renderedInstaller()
		refs, _, err := unstructured.NestedSlice(rendered.Object, "spec", f.field)
		f.g.Expect(err).NotTo(gomega.HaveOccurred())
		f.g.Expect(refs).To(gomega.Equal(refsOf("v2")))
	})

	t.Run("skips-preservation-while-reinstall-pending", func(t *testing.T) {
		f := newInstallerRepointFixture(t, "AgentClusterInstall", refsOf("v1"), true)
		f.instance.Spec.Reinstall = &v1alpha1.ReinstallSpec{Generation: "gen-2"}
		f.instance.Status.Reinstall = &v1alpha1.ReinstallStatus{ObservedGeneration: "gen-1", InProgressGeneration: "gen-1"}
		f.rebuild()
		rendered := f.renderedInstaller()
		refs, _, err := unstructured.NestedSlice(rendered.Object, "spec", f.field)
		f.g.Expect(err).NotTo(gomega.HaveOccurred())
		f.g.Expect(refs).To(gomega.Equal(refsOf("v2")))
	})

	t.Run("preserves-while-reinstall-in-progress", func(t *testing.T) {
		f := newInstallerRepointFixture(t, "AgentClusterInstall", refsOf("v1"), true)
		f.instance.Spec.Reinstall = &v1alpha1.ReinstallSpec{Generation: "gen-2"}
		f.instance.Status.Reinstall = &v1alpha1.ReinstallStatus{InProgressGeneration: "gen-2"}
		f.rebuild()
		rendered := f.renderedInstaller()
		refs, _, err := unstructured.NestedSlice(rendered.Object, "spec", f.field)
		f.g.Expect(err).NotTo(gomega.HaveOccurred())
		f.g.Expect(refs).To(gomega.Equal(refsOf("v1")))
	})

	t.Run("skips-preservation-for-terminating-installer", func(t *testing.T) {
		f := newInstallerRepointFixture(t, "AgentClusterInstall", refsOf("v1"), true)
		now := metav1.Now()
		f.live.SetDeletionTimestamp(&now)
		f.live.SetFinalizers([]string{"test"})
		f.rebuild()
		rendered := f.renderedInstaller()
		refs, _, err := unstructured.NestedSlice(rendered.Object, "spec", f.field)
		f.g.Expect(err).NotTo(gomega.HaveOccurred())
		f.g.Expect(refs).To(gomega.Equal(refsOf("v2")))
	})

	t.Run("keeps-rendered-references-when-installer-missing", func(t *testing.T) {
		f := newInstallerRepointFixture(t, "AgentClusterInstall", refsOf("v1"), true)
		f.g.Expect(f.r.Delete(f.ctx, f.live)).To(gomega.Succeed())
		rendered := f.renderedInstaller()
		refs, _, err := unstructured.NestedSlice(rendered.Object, "spec", f.field)
		f.g.Expect(err).NotTo(gomega.HaveOccurred())
		f.g.Expect(refs).To(gomega.Equal(refsOf("v2")))
	})

	t.Run("returns-error-for-installer-read-failure", func(t *testing.T) {
		f := newInstallerRepointFixture(t, "AgentClusterInstall", refsOf("v1"), true)
		readErr := errors.New("apiserver unavailable")
		f.rebuild()
		c := fake.NewClientBuilder().
			WithScheme(f.scheme).
			WithObjects(f.instance, f.template, f.live,
				&hivev1.ClusterImageSet{ObjectMeta: metav1.ObjectMeta{Name: "image"}}).
			WithStatusSubresource(f.instance).
			WithInterceptorFuncs(interceptor.Funcs{Get: func(
				ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
			) error {
				if obj.GetObjectKind().GroupVersionKind().Kind == f.kind {
					return readErr
				}
				return c.Get(ctx, key, obj, opts...)
			}}).Build()
		f.r.Client = c

		objects, err := f.r.renderManifests(f.ctx, f.r.Log, f.instance)
		f.g.Expect(err).NotTo(gomega.HaveOccurred())
		f.g.Expect(f.r.preserveInstallerManifestRefs(f.ctx, f.r.Log, f.instance, objects)).
			To(gomega.MatchError(readErr))
	})
}

func newOwnedCopy(instance *v1alpha1.ClusterInstance, name string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: instance.Namespace,
			Labels:    map[string]string{v1alpha1.ManagedCopyLabel: v1alpha1.ManagedCopyLabelValue},
			Annotations: map[string]string{
				v1alpha1.SourceNamespaceAnnotation: v1alpha1.SharedResourcesNamespace,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: v1alpha1.GroupVersion.String(),
				Kind:       "ClusterInstance",
				Name:       instance.Name,
				UID:        instance.UID,
				Controller: ptr.To(true),
			}},
		},
		Data: map[string]string{"payload": name},
	}
}

func TestCleanupSharedExtraManifestsRetainsInstallerReferences(t *testing.T) {
	for _, kind := range []string{"AgentClusterInstall", "ImageClusterInstall"} {
		t.Run(kind, func(t *testing.T) {
			f := newInstallerRepointFixture(t, kind, refsOf("v1"), true)
			instance := f.instance
			v1Copy := newOwnedCopy(instance, "v1")
			v2Copy := newOwnedCopy(instance, "v2")
			instance.Status.ManifestsRendered = []v1alpha1.ManifestReference{{
				APIGroup: ptr.To(f.apiVersion), Kind: f.kind, Name: "cluster", Namespace: "cluster",
				SyncWave: 0, Status: v1alpha1.ManifestRenderedSuccess,
			}}
			f.rebuild(v1Copy, v2Copy)

			f.g.Expect(f.r.cleanupSharedExtraManifests(f.ctx, instance)).To(gomega.Succeed())
			f.g.Expect(f.r.Get(f.ctx, client.ObjectKeyFromObject(v1Copy), &corev1.ConfigMap{})).
				To(gomega.Succeed(), "a copy referenced by the installer must be retained")
			f.g.Expect(f.r.Get(f.ctx, client.ObjectKeyFromObject(v2Copy), &corev1.ConfigMap{})).
				To(gomega.Succeed(), "the current ClusterInstance copy must be retained")

			live := &unstructured.Unstructured{}
			live.SetAPIVersion(f.apiVersion)
			live.SetKind(f.kind)
			f.g.Expect(f.r.Get(f.ctx, client.ObjectKey{Namespace: "cluster", Name: "cluster"}, live)).To(gomega.Succeed())
			f.g.Expect(unstructured.SetNestedSlice(live.Object, refsOf("v2"), "spec", f.field)).To(gomega.Succeed())
			f.g.Expect(f.r.Update(f.ctx, live)).To(gomega.Succeed())

			f.g.Expect(f.r.cleanupSharedExtraManifests(f.ctx, instance)).To(gomega.Succeed())
			err := f.r.Get(f.ctx, client.ObjectKeyFromObject(v1Copy), &corev1.ConfigMap{})
			f.g.Expect(err).To(gomega.HaveOccurred())
			f.g.Expect(client.IgnoreNotFound(err)).To(gomega.Succeed(), "v1 is no longer referenced")
		})
	}

	t.Run("retains-copy-referenced-by-suppressed-installer", func(t *testing.T) {
		f := newInstallerRepointFixture(t, "AgentClusterInstall", refsOf("v1"), true)
		instance := f.instance
		v1Copy := newOwnedCopy(instance, "v1")
		v2Copy := newOwnedCopy(instance, "v2")
		instance.Spec.SuppressedManifests = []string{"AgentClusterInstall"}
		instance.Status.ManifestsRendered = []v1alpha1.ManifestReference{{
			APIGroup: ptr.To(f.apiVersion), Kind: f.kind, Name: "cluster", Namespace: "cluster",
			SyncWave: 0, Status: v1alpha1.ManifestSuppressed,
		}}
		f.rebuild(v1Copy, v2Copy)

		f.g.Expect(f.r.cleanupSharedExtraManifests(f.ctx, instance)).To(gomega.Succeed())
		f.g.Expect(f.r.Get(f.ctx, client.ObjectKeyFromObject(v1Copy), &corev1.ConfigMap{})).To(gomega.Succeed())
	})

	t.Run("does-not-delete-when-installer-read-fails", func(t *testing.T) {
		f := newInstallerRepointFixture(t, "AgentClusterInstall", refsOf("v1"), true)
		instance := f.instance
		v1Copy := newOwnedCopy(instance, "v1")
		v2Copy := newOwnedCopy(instance, "v2")
		instance.Status.ManifestsRendered = []v1alpha1.ManifestReference{{
			APIGroup: ptr.To(f.apiVersion), Kind: f.kind, Name: "cluster", Namespace: "cluster",
			SyncWave: 0, Status: v1alpha1.ManifestRenderedSuccess,
		}}

		readErr := errors.New("apiserver unavailable")
		c := fake.NewClientBuilder().
			WithScheme(f.scheme).
			WithObjects(f.instance, f.template, f.live, v1Copy, v2Copy,
				&hivev1.ClusterImageSet{ObjectMeta: metav1.ObjectMeta{Name: "image"}}).
			WithStatusSubresource(f.instance).
			WithInterceptorFuncs(interceptor.Funcs{Get: func(
				ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
			) error {
				if obj.GetObjectKind().GroupVersionKind().Kind == f.kind {
					return readErr
				}
				return c.Get(ctx, key, obj, opts...)
			}}).Build()
		f.r.Client = c

		f.g.Expect(f.r.cleanupSharedExtraManifests(f.ctx, instance)).To(gomega.MatchError(readErr))
		f.g.Expect(f.r.Get(f.ctx, client.ObjectKeyFromObject(v1Copy), &corev1.ConfigMap{})).
			To(gomega.Succeed(), "copies must not be deleted when installer references cannot be read")
	})
}

func TestDayNInstallerRepointPreservesReferenceThroughApply(t *testing.T) {
	for _, kind := range []string{"AgentClusterInstall", "ImageClusterInstall"} {
		t.Run(kind, func(t *testing.T) {
			f := newInstallerRepointFixture(t, kind, refsOf("v1"), true)
			ok, err := f.r.handleRenderTemplates(f.ctx, f.r.Log, f.instance)
			f.g.Expect(err).NotTo(gomega.HaveOccurred())
			f.g.Expect(ok).To(gomega.BeTrue())

			live := &unstructured.Unstructured{}
			live.SetAPIVersion(f.apiVersion)
			live.SetKind(f.kind)
			f.g.Expect(f.r.Get(f.ctx, client.ObjectKey{Namespace: "cluster", Name: "cluster"}, live)).To(gomega.Succeed())
			refs, found, err := unstructured.NestedSlice(live.Object, "spec", f.field)
			f.g.Expect(err).NotTo(gomega.HaveOccurred())
			f.g.Expect(found).To(gomega.BeTrue())
			f.g.Expect(refs).To(gomega.Equal(refsOf("v1")),
				"the installer must keep its install-time reference after a repoint")
			f.g.Expect(meta.IsStatusConditionTrue(f.instance.Status.Conditions,
				string(v1alpha1.RenderedTemplatesValidated))).To(gomega.BeTrue())
		})
	}
}
