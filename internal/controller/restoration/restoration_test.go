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

package restoration

import (
	"context"
	"fmt"
	"slices"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/json"
	validationfield "k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
	cierrors "github.com/stolostron/siteconfig/internal/controller/errors"
)

func TestRestoration(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "RestorationSuite")
}

func resource() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "resource", "namespace": "test"},
		"data":     map[string]interface{}{"key": "new"},
	}}
}

var _ = Describe("restoration records", func() {
	var (
		ctx      = context.Background()
		obj      *unstructured.Unstructured
		instance *v1alpha1.ClusterInstance
		r        *record
		c        client.WithWatch
	)
	BeforeEach(func() {
		obj = resource()
		obj.SetLabels(map[string]string{ci.OwnedByLabel: "test_cluster"})
		instance = &v1alpha1.ClusterInstance{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "test", UID: "ci-uid"}}
		r = &record{Owner: "test_cluster", APIVersion: "v1", Fields: []field{
			{Path: []string{"data", "key"}, Original: value{true, "old"}},
			{Path: []string{"metadata", "labels", ci.OwnedByLabel}, Original: value{}},
		}, Parents: [][]string{{"metadata", "labels"}}}
		Expect(r.write(obj)).To(Succeed())
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		c = fake.NewClientBuilder().WithScheme(scheme).Build()
		Expect(c.Create(ctx, obj)).To(Succeed())
	})

	Describe("releasing an unowned resource", func() {
		BeforeEach(func() {
			obj.SetLabels(map[string]string{"external": "keep"})
			annotations := obj.GetAnnotations()
			annotations["external"] = "keep"
			obj.SetAnnotations(annotations)
			Expect(c.Update(ctx, obj)).To(Succeed())
		})

		It("clears only recovery metadata and permits repeated cleanup", func() {
			for range 2 {
				Expect(ReleaseUnowned(ctx, c, instance, obj)).To(Succeed())
				Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
				Expect(obj.Object["data"]).To(Equal(map[string]interface{}{"key": "new"}))
				Expect(obj.GetLabels()).To(Equal(map[string]string{"external": "keep"}))
				Expect(obj.GetAnnotations()).To(Equal(map[string]string{"external": "keep"}))
			}
		})

		It("leaves another ClusterInstance's recovery metadata unchanged", func() {
			r.Owner = "test_other"
			Expect(r.write(obj)).To(Succeed())
			Expect(c.Update(ctx, obj)).To(Succeed())
			original := obj.DeepCopy()
			Expect(ReleaseUnowned(ctx, c, instance, obj)).To(Succeed())
			Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
			Expect(obj.Object).To(Equal(original.Object))
		})

		DescribeTable("retains damaged recovery metadata and reports a conflict", func(recordValue string) {
			annotations := obj.GetAnnotations()
			if recordValue == "" {
				delete(annotations, Annotation)
			} else {
				annotations[Annotation] = recordValue
			}
			obj.SetAnnotations(annotations)
			Expect(c.Update(ctx, obj)).To(Succeed())
			original := obj.DeepCopy()
			Expect(cierrors.IsRestorationConflictError(ReleaseUnowned(ctx, c, instance, obj))).To(BeTrue())
			Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
			Expect(obj.Object).To(Equal(original.Object))
		},
			Entry("with an invalid record", "invalid"),
			Entry("with only the adoption marker", ""),
		)
	})

	It("restores originals and removes the claim and both recovery annotations", func() {
		Expect(Restore(ctx, c, instance, obj)).To(Succeed())
		Expect(obj.Object["data"]).To(Equal(map[string]interface{}{"key": "old"}))
		Expect(obj.GetLabels()).To(BeEmpty())
		Expect(obj.GetLabels()).NotTo(HaveKey(ci.OwnedByLabel))
		Expect(obj.GetAnnotations()).NotTo(HaveKey(Annotation))
		Expect(obj.GetAnnotations()).NotTo(HaveKey(AdoptedAnnotation))
	})
	It("keeps unrelated keys in maps SiteConfig introduced", func() {
		obj.SetLabels(map[string]string{ci.OwnedByLabel: "test_cluster", "external": "keep"})
		Expect(c.Update(ctx, obj)).To(Succeed())
		Expect(Restore(ctx, c, instance, obj)).To(Succeed())
		Expect(obj.GetLabels()).To(Equal(map[string]string{"external": "keep"}))
	})
	Describe("integer precision", func() {
		const original = int64(9007199254740993)
		BeforeEach(func() {
			// Use an unstructured resource whose schema permits integer fields.
			obj.SetAPIVersion("test.example.com/v1")
			obj.SetKind("Example")
			obj.SetResourceVersion("")
			delete(obj.Object, "data")
			obj.Object["spec"] = map[string]interface{}{"count": int64(9007199254740992)}
			r.APIVersion = obj.GetAPIVersion()
			r.Fields[0] = field{Path: []string{"spec", "count"}, Original: value{true, original}}
			Expect(r.write(obj)).To(Succeed())
			c = fake.NewClientBuilder().WithObjects(obj).Build()
			Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		})
		It("restores the exact original integer above 2^53", func() {
			Expect(Restore(ctx, c, instance, obj)).To(Succeed())
			Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
			Expect(at(obj.Object, []string{"spec", "count"})).To(Equal(value{true, original}))
			Expect(HasRecord(obj)).To(BeFalse())
		})
		DescribeTable("detects precision loss in API responses", func(dryRun bool) {
			mutated := interceptor.NewClient(c, interceptor.Funcs{
				Patch: func(ctx context.Context, inner client.WithWatch, live client.Object, patch client.Patch,
					opts ...client.PatchOption) error {
					if err := inner.Patch(ctx, live, patch, opts...); err != nil {
						return err
					}
					if (len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) > 0) == dryRun {
						Expect(unstructured.SetNestedField(live.(*unstructured.Unstructured).Object,
							original-1, "spec", "count")).To(Succeed())
						if !dryRun {
							return inner.Update(ctx, live)
						}
					}
					return nil
				},
			})
			Expect(cierrors.IsRestorationConflictError(Restore(ctx, mutated, instance, obj))).To(BeTrue())
			Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
			saved, err := readRecord(obj)
			Expect(err).NotTo(HaveOccurred())
			Expect(saved.Fields[0].Original).To(Equal(value{true, original}))
		},
			Entry("preview", true),
			Entry("committed response", false),
		)
	})
	It("verifies committed values before releasing all three markers", func() {
		obj.SetLabels(map[string]string{ci.OwnedByLabel: "test_cluster", "external": "keep"})
		annotations := obj.GetAnnotations()
		annotations["external"] = "keep"
		obj.SetAnnotations(annotations)
		Expect(c.Update(ctx, obj)).To(Succeed())
		patches := 0
		atomic := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, live client.Object, patch client.Patch,
				opts ...client.PatchOption) error {
				Expect(patch.Type()).To(Equal(types.JSONPatchType))
				if err := inner.Patch(ctx, live, patch, opts...); err != nil {
					return err
				}
				if len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) == 0 {
					patches++
					if patches == 1 {
						staged := live.(*unstructured.Unstructured)
						Expect(staged.Object["data"]).To(Equal(map[string]interface{}{"key": "old"}))
						Expect(HasRecord(staged)).To(BeTrue())
						Expect(ci.GetOwner(staged)).To(Equal("test_cluster"))
					}
				}
				return nil
			},
			Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
				Fail("restoration must use conditional patches")
				return nil
			},
		})
		Expect(Restore(ctx, atomic, instance, obj)).To(Succeed())
		Expect(patches).To(Equal(2))
		Expect(obj.Object["data"]).To(Equal(map[string]interface{}{"key": "old"}))
		Expect(obj.GetLabels()).To(Equal(map[string]string{"external": "keep"}))
		Expect(obj.GetAnnotations()).To(Equal(map[string]string{"external": "keep"}))
	})
	It("restores the baseline despite a later change to a tracked field", func() {
		obj.Object["data"] = map[string]interface{}{"key": "changed"}
		Expect(c.Update(ctx, obj)).To(Succeed())
		Expect(Restore(ctx, c, instance, obj)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		Expect(obj.Object["data"]).To(Equal(map[string]interface{}{"key": "old"}))
		Expect(HasRecord(obj)).To(BeFalse())
	})
	It("rejects a changed ownership label", func() {
		obj.SetLabels(map[string]string{ci.OwnedByLabel: "test_other"})
		Expect(cierrors.IsRestorationConflictError(Restore(ctx, c, instance, obj))).To(BeTrue())
	})
	It("restores changed fields alongside fields already at their baseline", func() {
		obj.Object["data"] = map[string]interface{}{"key": "old", "other": "external"}
		r.Fields = append(r.Fields, field{
			Path: []string{"data", "other"}, Original: value{true, "before"},
		})
		Expect(r.write(obj)).To(Succeed())
		Expect(c.Update(ctx, obj)).To(Succeed())
		Expect(Restore(ctx, c, instance, obj)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		Expect(obj.Object["data"]).To(Equal(map[string]interface{}{"key": "old", "other": "before"}))
		Expect(HasRecord(obj)).To(BeFalse())
	})
	DescribeTable("rejects recovery data that cannot be trusted",
		func(mutate func(*record)) {
			mutate(r)
			Expect(r.write(obj)).To(Succeed())
			Expect(cierrors.IsRestorationConflictError(Restore(ctx, c, instance, obj))).To(BeTrue())
		},
		Entry("missing owner", func(r *record) { r.Owner = "" }),
		Entry("another CI", func(r *record) { r.Owner = "test_other" }),
		Entry("another namespace", func(r *record) { r.Owner = "other_cluster" }),
		Entry("API group change", func(r *record) { r.APIVersion = "other.io/v2" }),
		Entry("missing API version", func(r *record) { r.APIVersion = "" }),
		Entry("invalid API version", func(r *record) { r.APIVersion = "group/v1/invalid" }),
		Entry("system metadata", func(r *record) { r.Fields[0].Path = []string{"metadata", "finalizers"} }),
		Entry("status", func(r *record) { r.Fields[0].Path = []string{"status", "ready"} }),
		Entry("root", func(r *record) { r.Fields[0].Path = nil }),
		Entry("recursive record", func(r *record) { r.Fields[0].Path = []string{"metadata", "annotations", Annotation} }),
		Entry("overlapping fields", func(r *record) { r.Fields = append(r.Fields, field{Path: []string{"data"}}) }),
		Entry("invalid parent", func(r *record) { r.Parents = [][]string{{"metadata", "uid"}} }),
	)
	It("detects missing and malformed recovery annotations", func() {
		for _, annotations := range []map[string]string{
			{AdoptedAnnotation: "true"}, {Annotation: "{"}, {Annotation: "null"}, {Annotation: `{"version":3}`},
		} {
			obj.SetAnnotations(annotations)
			Expect(HasRecord(obj)).To(BeTrue())
			Expect(cierrors.IsRestorationConflictError(Restore(ctx, c, instance, obj))).To(BeTrue())
		}
	})
	It("restores for a recreated CI with the same namespace and name without backup labels", func() {
		instance.UID = "restored-ci"
		Expect(Restore(ctx, c, instance, obj)).To(Succeed())
		Expect(obj.Object["data"]).To(Equal(map[string]interface{}{"key": "old"}))
	})
	It("does not require the CI and resource to come from the same restore operation", func() {
		instance.UID = "restored-ci"
		instance.Labels = map[string]string{"velero.io/restore-name": "restore-1"}
		obj.SetLabels(map[string]string{ci.OwnedByLabel: "test_cluster", "velero.io/restore-name": "restore-2"})
		Expect(c.Update(ctx, obj)).To(Succeed())
		Expect(Restore(ctx, c, instance, obj)).To(Succeed())
	})
	It("restores compatible fields despite a different recorded API version", func() {
		r.APIVersion = "v2"
		Expect(r.write(obj)).To(Succeed())
		Expect(c.Update(ctx, obj)).To(Succeed())
		Expect(Restore(ctx, c, instance, obj)).To(Succeed())
		Expect(obj.Object["data"]).To(Equal(map[string]interface{}{"key": "old"}))
		Expect(HasRecord(obj)).To(BeFalse())
	})
	It("preserves recovery data when admission changes the restoration preview", func() {
		before := obj.DeepCopy()
		mutated := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, live client.Object, patch client.Patch,
				opts ...client.PatchOption) error {
				Expect((&client.PatchOptions{}).ApplyOptions(opts).DryRun).To(ContainElement(metav1.DryRunAll))
				return unstructured.SetNestedField(live.(*unstructured.Unstructured).Object, "mutated", "data", "key")
			},
		})
		Expect(cierrors.IsRestorationConflictError(Restore(ctx, mutated, instance, obj))).To(BeTrue())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		Expect(obj.Object).To(Equal(before.Object))
	})
	DescribeTable("retains recovery data when the committed restoration differs from its preview", func(retiringOnly bool, current string) {
		r.Fields[0].Retiring = retiringOnly
		obj.Object["data"] = map[string]interface{}{"key": current}
		Expect(r.write(obj)).To(Succeed())
		Expect(c.Update(ctx, obj)).To(Succeed())
		originalAnnotations := obj.GetAnnotations()
		commits := 0
		mutated := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, live client.Object, patch client.Patch,
				opts ...client.PatchOption) error {
				if err := inner.Patch(ctx, live, patch, opts...); err != nil {
					return err
				}
				if len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) == 0 {
					commits++
					if commits == 1 {
						Expect(unstructured.SetNestedField(live.(*unstructured.Unstructured).Object, "admitted", "data", "key")).To(Succeed())
						return inner.Update(ctx, live, client.FieldOwner("admission"))
					}
				}
				return nil
			},
		})
		var err error
		if retiringOnly {
			err = restoreRetiredFields(ctx, mutated, obj, resource(), r, "manager")
		} else {
			err = Restore(ctx, mutated, instance, obj)
		}
		Expect(cierrors.IsRestorationConflictError(err)).To(BeTrue())
		Expect(err).To(MatchError(ContainSubstring("API changed the committed restoration at /data/key")))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		Expect(obj.Object["data"]).To(Equal(map[string]interface{}{"key": "admitted"}))
		Expect(ci.GetOwner(obj)).To(Equal("test_cluster"))
		Expect(obj.GetAnnotations()).To(Equal(originalAnnotations))
		saved, err := readRecord(obj)
		Expect(err).NotTo(HaveOccurred())
		Expect(saved.Fields[0].Original).To(Equal(value{true, "old"}))
		Expect(saved.Fields[0].Retiring).To(Equal(retiringOnly))
		if retiringOnly {
			Expect(restoreRetiredFields(ctx, c, obj, resource(), saved, "manager")).To(Succeed())
			Expect(HasRecord(obj)).To(BeTrue())
			Expect(saved.Fields).To(HaveLen(1))
		} else {
			Expect(Restore(ctx, c, instance, obj)).To(Succeed())
			Expect(HasRecord(obj)).To(BeFalse())
		}
		Expect(obj.Object["data"]).To(Equal(map[string]interface{}{"key": "old"}))
	},
		Entry("full restoration", false, "new"),
		Entry("full restoration already at baseline", false, "old"),
		Entry("field retirement", true, "new"),
		Entry("field retirement already at baseline", true, "old"),
	)
	It("reports a conflict when admission changes the committed release", func() {
		commits := 0
		mutated := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, live client.Object, patch client.Patch,
				opts ...client.PatchOption) error {
				if err := inner.Patch(ctx, live, patch, opts...); err != nil {
					return err
				}
				if len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) == 0 {
					commits++
					if commits == 2 {
						Expect(unstructured.SetNestedField(live.(*unstructured.Unstructured).Object, "admitted", "data", "key")).To(Succeed())
						return inner.Update(ctx, live, client.FieldOwner("admission"))
					}
				}
				return nil
			},
		})
		err := Restore(ctx, mutated, instance, obj)
		Expect(cierrors.IsRestorationConflictError(err)).To(BeTrue())
		Expect(err).To(MatchError(ContainSubstring("API changed the committed restoration at /data/key")))
		Expect(commits).To(Equal(2))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		Expect(obj.Object["data"]).To(Equal(map[string]interface{}{"key": "admitted"}))
		Expect(HasRecord(obj)).To(BeFalse())
		Expect(ci.GetOwner(obj)).To(BeEmpty())
	})
	It("retains a usable recovery record if release fails after the baseline is committed", func() {
		commits := 0
		interrupted := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, live client.Object, patch client.Patch,
				opts ...client.PatchOption) error {
				if len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) == 0 {
					commits++
					if commits == 2 {
						return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, live.GetName(), fmt.Errorf("interrupted release"))
					}
				}
				return inner.Patch(ctx, live, patch, opts...)
			},
		})
		err := Restore(ctx, interrupted, instance, obj)
		Expect(apierrors.IsConflict(err)).To(BeTrue())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		Expect(obj.Object["data"]).To(Equal(map[string]interface{}{"key": "old"}))
		Expect(ci.GetOwner(obj)).To(Equal("test_cluster"))
		Expect(HasRecord(obj)).To(BeTrue())
		Expect(Restore(ctx, c, instance, obj)).To(Succeed())
		Expect(HasRecord(obj)).To(BeFalse())
	})
	It("retains recovery when a concurrent write races the release", func() {
		commits := 0
		racing := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, live client.Object, patch client.Patch,
				opts ...client.PatchOption) error {
				if len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) == 0 {
					commits++
					if commits == 2 {
						other := live.DeepCopyObject().(*unstructured.Unstructured)
						Expect(inner.Get(ctx, client.ObjectKeyFromObject(other), other)).To(Succeed())
						Expect(unstructured.SetNestedField(other.Object, "keep", "data", "external")).To(Succeed())
						Expect(inner.Update(ctx, other, client.FieldOwner("inventory"))).To(Succeed())
					}
				}
				return inner.Patch(ctx, live, patch, opts...)
			},
		})
		err := Restore(ctx, racing, instance, obj)
		Expect(apierrors.IsConflict(err)).To(BeTrue())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		Expect(HasRecord(obj)).To(BeTrue())
		Expect(ci.GetOwner(obj)).To(Equal("test_cluster"))
		Expect(Restore(ctx, c, instance, obj)).To(Succeed())
		Expect(obj.Object["data"]).To(Equal(map[string]interface{}{"key": "old", "external": "keep"}))
		Expect(HasRecord(obj)).To(BeFalse())
	})
	It("refuses templates supplying internal annotations", func() {
		Expect(ValidateTemplate(obj)).NotTo(Succeed())
		obj.SetAnnotations(nil)
		Expect(ValidateTemplate(obj)).To(Succeed())
		Expect(HasRecord(obj)).To(BeFalse())
	})
	It("does not convert transient patch errors into restoration conflicts", func() {
		failing := interceptor.NewClient(c, interceptor.Funcs{Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), fmt.Errorf("stale version"))
		}})
		err := Restore(ctx, failing, instance, obj)
		Expect(apierrors.IsConflict(err)).To(BeTrue())
		Expect(cierrors.IsRestorationError(err)).To(BeTrue())
		Expect(cierrors.IsRestorationConflictError(err)).To(BeFalse())
	})
	It("pauses on a stable API rejection of restoration", func() {
		before := obj.DeepCopy()
		failing := interceptor.NewClient(c, interceptor.Funcs{Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return apierrors.NewBadRequest("field no longer supported")
		}})
		Expect(cierrors.IsRestorationConflictError(Restore(ctx, failing, instance, obj))).To(BeTrue())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		Expect(obj.Object).To(Equal(before.Object))
	})
	It("omits rejected values from restoration errors", func() {
		invalid := apierrors.NewInvalid(schema.GroupKind{Kind: "ConfigMap"}, obj.GetName(), validationfield.ErrorList{
			validationfield.Invalid(validationfield.NewPath("data", "key"), "saved-original", "not allowed"),
		})
		Expect(invalid.Error()).To(ContainSubstring("saved-original"))
		rejecting := interceptor.NewClient(c, interceptor.Funcs{Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return invalid
		}})
		err := Restore(ctx, rejecting, instance, obj)
		Expect(cierrors.IsRestorationConflictError(err)).To(BeTrue())
		Expect(err).To(MatchError(ContainSubstring("Invalid (HTTP 422) at data.key")))
		Expect(err.Error()).NotTo(ContainSubstring("saved-original"))
		conflicting := interceptor.NewClient(c, interceptor.Funcs{Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), fmt.Errorf("saved-original"))
		}})
		err = Restore(ctx, conflicting, instance, obj)
		Expect(apierrors.IsConflict(err)).To(BeTrue())
		Expect(err.Error()).NotTo(ContainSubstring("saved-original"))
	})
	It("pauses on a stable API rejection of the release after restored fields are committed", func() {
		commits := 0
		failing := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, live client.Object, patch client.Patch,
				opts ...client.PatchOption) error {
				if len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) == 0 {
					commits++
				} else if commits == 1 {
					return apierrors.NewBadRequest("release rejected")
				}
				return inner.Patch(ctx, live, patch, opts...)
			},
		})
		Expect(cierrors.IsRestorationConflictError(Restore(ctx, failing, instance, obj))).To(BeTrue())
		Expect(commits).To(Equal(1))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		Expect(obj.Object["data"]).To(Equal(map[string]interface{}{"key": "old"}))
		Expect(HasRecord(obj)).To(BeTrue())
		Expect(ci.GetOwner(obj)).To(Equal("test_cluster"))
	})
	It("retries a failed patch test when a concurrent update changed the version", func() {
		failing := interceptor.NewClient(c, interceptor.Funcs{Patch: func(ctx context.Context, inner client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
			other := obj.DeepCopy()
			other.SetLabels(map[string]string{ci.OwnedByLabel: "test_cluster", "external": "keep"})
			Expect(inner.Update(ctx, other)).To(Succeed())
			return apierrors.NewBadRequest("test failed")
		}})
		err := Restore(ctx, failing, instance, obj)
		Expect(apierrors.IsBadRequest(err)).To(BeTrue())
		Expect(cierrors.IsRestorationError(err)).To(BeTrue())
		Expect(cierrors.IsRestorationConflictError(err)).To(BeFalse())
	})
	DescribeTable("restores retiring fields without dropping the active baseline", func(current string) {
		r.Fields[0].Retiring = true
		obj.Object["data"] = map[string]interface{}{"key": current}
		Expect(r.write(obj)).To(Succeed())
		Expect(c.Update(ctx, obj)).To(Succeed())
		Expect(restoreRetiredFields(ctx, c, obj, resource(), r, "manager")).To(Succeed())
		Expect(obj.Object["data"]).To(Equal(map[string]interface{}{"key": "old"}))
		Expect(r.Fields).To(HaveLen(1))
		Expect(obj.GetAnnotations()).To(HaveKey(Annotation))
		Expect(obj.GetAnnotations()).To(HaveKeyWithValue(AdoptedAnnotation, "true"))
		Expect(ci.GetOwner(obj)).To(Equal("test_cluster"))
	},
		Entry("still at the applied value", "new"),
		Entry("already at the original value", "old"),
		Entry("changed by another writer", "external"),
	)
	It("rejects an incompatible parent shape", func() {
		r.Fields[0] = field{Path: []string{"data", "key", "child"}, Original: value{true, "old"}}
		Expect(r.write(obj)).To(Succeed())
		Expect(cierrors.IsRestorationConflictError(Restore(ctx, c, instance, obj))).To(BeTrue())
	})
	It("handles an unserializable value without writing", func() {
		r.Fields[0].Original.Value = make(chan bool)
		Expect(r.write(obj)).To(MatchError(ContainSubstring("encode restoration record")))
	})
})

var _ = Describe("tracking changes", func() {
	It("distinguishes absent, null, empty, false and numeric values", func() {
		cases := []value{{}, {true, nil}, {true, ""}, {true, false}, {true, int64(0)}, {true, map[string]interface{}{}}, {true, []interface{}{}}}
		for i, a := range cases {
			for j, b := range cases {
				Expect(equal(a, b)).To(Equal(i == j))
			}
		}
	})
	It("escapes JSON Pointer segments", func() {
		Expect(pointer([]string{"spec", "a~/b"})).To(Equal("/spec/a~0~1b"))
	})
	It("diffs granular map keys but treats arrays as a unit", func() {
		before := map[string]interface{}{"spec": map[string]interface{}{"keep": true, "list": []interface{}{"old"}}}
		after := map[string]interface{}{"spec": map[string]interface{}{"keep": true, "list": []interface{}{"new"}, "map": map[string]interface{}{"a": nil}}}
		var fields []field
		var parents [][]string
		changes(before, after, nil, &fields, &parents)
		Expect(fields).To(HaveLen(2))
		Expect(fields[0].Path).To(Equal([]string{"spec", "list"}))
		Expect(fields[1].Original.Present).To(BeFalse())
		Expect(parents).To(Equal([][]string{{"spec", "map"}}))
	})
	It("excludes server metadata, status, and internal annotations", func() {
		obj := resource()
		obj.SetAnnotations(map[string]string{Annotation: "record", AdoptedAnnotation: "true", "other": "keep"})
		obj.SetFinalizers([]string{"other"})
		obj.SetUID("uid")
		obj.Object["status"] = map[string]interface{}{"ready": true}
		sanitized := content(obj)
		Expect(sanitized).NotTo(HaveKey("status"))
		Expect(sanitized).NotTo(HaveKey("apiVersion"))
		Expect(sanitized["metadata"]).To(Equal(map[string]interface{}{"annotations": map[string]interface{}{"other": "keep"}}))
		Expect(obj.GetAnnotations()).To(HaveKey(Annotation))
	})
	It("keeps the original baseline across repeated updates", func() {
		live := resource()
		live.Object["data"] = map[string]interface{}{"key": "original"}
		desired := resource()
		r := &record{}
		Expect(r.capture(live, desired, desired, "manager")).To(Succeed())
		newer := desired.DeepCopy()
		newer.Object["data"] = map[string]interface{}{"key": "newer"}
		Expect(r.capture(desired, newer, newer, "manager")).To(Succeed())
		Expect(r.Fields).To(HaveLen(1))
		Expect(r.Fields[0].Original).To(Equal(value{true, "original"}))
	})
	It("rejects changes that overlap an existing tracked subtree", func() {
		r := &record{Fields: []field{{Path: []string{"data", "key"}}}}
		live, preview := resource(), resource()
		preview.Object["data"] = "incompatible"
		Expect(cierrors.IsRestorationConflictError(r.capture(live, preview, preview, "manager"))).To(BeTrue())
	})
	It("uses managedFields to keep atomic maps together", func() {
		live, preview := resource(), resource()
		live.Object["spec"] = map[string]interface{}{"atomic": map[string]interface{}{"a": "old", "b": "old"}}
		preview.Object["spec"] = map[string]interface{}{"atomic": map[string]interface{}{"a": "new"}}
		preview.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "manager", Operation: metav1.ManagedFieldsOperationApply,
			FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:atomic":{}}}`)}}})
		r := &record{}
		Expect(r.capture(live, preview, preview, "manager")).To(Succeed())
		Expect(r.Fields).To(HaveLen(1))
		Expect(r.Fields[0].Path).To(Equal([]string{"spec", "atomic"}))
		Expect(r.capture(preview, preview, preview, "manager")).To(Succeed())
		Expect(r.Fields[0].Retiring).To(BeFalse())
	})
	DescribeTable("retires omitted fields unless the API server introduced them",
		func(implicit, rendered, retiring, stillImplicit bool) {
			f := field{Path: []string{"spec", "value"}, Implicit: implicit}
			desired := resource()
			desired.Object["spec"] = map[string]interface{}{}
			if rendered {
				desired.Object["spec"] = map[string]interface{}{"value": "rendered"}
			}
			f.updateRetirement(desired)
			Expect(f.Retiring).To(Equal(retiring))
			Expect(f.Implicit).To(Equal(stillImplicit))
		},
		Entry("a rendered field the template omits", false, false, true, false),
		Entry("a rendered field the template still renders", false, true, false, false),
		Entry("an API-server value the template never renders", true, false, false, true),
		Entry("an API-server value the template starts rendering", true, true, false, false),
	)
	It("marks values introduced by the API server as implicit", func() {
		live := resource()
		live.Object["spec"] = map[string]interface{}{}
		preview := resource()
		preview.Object["spec"] = map[string]interface{}{"sub": map[string]interface{}{"set": "ours", "defaulted": "server"}}
		desired := resource()
		desired.Object["spec"] = map[string]interface{}{"sub": map[string]interface{}{"set": "ours"}}
		r := &record{}
		Expect(r.capture(live, preview, desired, "manager")).To(Succeed())
		Expect(r.Fields).To(ConsistOf(
			HaveField("Path", []string{"spec", "sub", "defaulted"}),
			HaveField("Path", []string{"spec", "sub", "set"}),
		))
		for _, f := range r.Fields {
			Expect(f.Implicit).To(Equal(f.Path[2] == "defaulted"))
			Expect(f.Retiring).To(BeFalse())
		}
		data, err := encodeRecord(r)
		Expect(err).NotTo(HaveOccurred())
		decoded, err := decodeRecord(data)
		Expect(err).NotTo(HaveOccurred())
		Expect(decoded.Fields).To(Equal(r.Fields))
	})
	It("tracks introduced empty granular maps as parents", func() {
		var fields []field
		var parents [][]string
		changes(map[string]interface{}{}, map[string]interface{}{"spec": map[string]interface{}{}}, nil, &fields, &parents)
		Expect(fields).To(BeEmpty())
		Expect(parents).To(Equal([][]string{{"spec"}}))
	})
	It("retains the baseline of a removed empty map", func() {
		var fields []field
		var parents [][]string
		changes(map[string]interface{}{"spec": map[string]interface{}{}}, map[string]interface{}{}, nil, &fields, &parents)
		Expect(fields).To(HaveLen(1))
		Expect(fields[0].Original).To(Equal(value{true, map[string]interface{}{}}))
		Expect(parents).To(BeEmpty())
	})
	It("defers classification of introduced empty maps until populated", func() {
		live, preview := resource(), resource()
		preview.Object["spec"] = map[string]interface{}{"atomic": map[string]interface{}{}}
		preview.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "manager", Operation: metav1.ManagedFieldsOperationApply,
			FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:atomic":{}}}`)}}})
		r := &record{}
		Expect(r.capture(live, preview, preview, "manager")).To(Succeed())
		Expect(r.Fields).To(BeEmpty())
		Expect(r.Parents).To(Equal([][]string{{"spec"}, {"spec", "atomic"}}))
	})
	It("retains whole atomic-map baselines when an apply empties them", func() {
		live, preview := resource(), resource()
		live.Object["spec"] = map[string]interface{}{"atomic": map[string]interface{}{"key": "old"}}
		preview.Object["spec"] = map[string]interface{}{"atomic": map[string]interface{}{}}
		live.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "inventory", Operation: metav1.ManagedFieldsOperationUpdate,
			FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:atomic":{}}}`)}}})
		r := &record{}
		Expect(r.capture(live, preview, preview, "manager")).To(Succeed())
		Expect(r.Fields).To(Equal([]field{{Path: []string{"spec", "atomic"},
			Original: value{true, map[string]interface{}{"key": "old"}}}}))
		Expect(r.Parents).To(BeEmpty())
	})
	It("reports encoding failures while building a restoration patch", func() {
		live, restored := resource(), resource()
		restored.Object["bad"] = make(chan bool)
		Expect(patchRestoration(context.Background(), nil, live, restored, "", nil, nil)).To(MatchError(ContainSubstring("build restoration patch")))
	})
	It("guards restoration with resourceVersion and only tests the UID", func() {
		obj := resource()
		obj.SetUID(types.UID("original"))
		obj.SetResourceVersion("1")
		obj.Object["data"].(map[string]interface{})["added"] = "ours"
		restored := obj.DeepCopy()
		restored.Object["data"] = map[string]interface{}{"key": "old"}
		c := fake.NewClientBuilder().WithObjects(obj.DeepCopy()).WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, object client.Object, patch client.Patch, opts ...client.PatchOption) error {
				data, err := patch.Data(object)
				Expect(err).NotTo(HaveOccurred())
				var operations []map[string]interface{}
				Expect(json.Unmarshal(data, &operations)).To(Succeed())
				Expect(operations).To(ContainElements(
					map[string]interface{}{"op": "replace", "path": "/metadata/resourceVersion", "value": "1"},
					map[string]interface{}{"op": "test", "path": "/metadata/uid", "value": "original"},
					map[string]interface{}{"op": "replace", "path": "/data/key", "value": "old"},
					map[string]interface{}{"op": "remove", "path": "/data/added"},
				))
				for _, operation := range operations {
					if operation["op"] == "test" {
						Expect(operation["path"]).To(Equal("/metadata/uid"))
					}
				}
				return inner.Patch(ctx, object, patch, opts...)
			},
		}).Build()
		Expect(patchRestoration(context.Background(), c, obj, restored, "", nil, nil)).To(Succeed())
	})
})

var _ = Describe("adoption guards", func() {
	var (
		ctx           = context.Background()
		instance      *v1alpha1.ClusterInstance
		live, desired *unstructured.Unstructured
		c             client.WithWatch
	)
	BeforeEach(func() {
		instance = &v1alpha1.ClusterInstance{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "test", UID: "ci-uid"}}
		live = resource()
		desired = resource()
		desired.Object["data"] = map[string]interface{}{"key": "desired"}
		desired.SetLabels(map[string]string{ci.OwnedByLabel: "test_cluster"})
		s := runtime.NewScheme()
		Expect(corev1.AddToScheme(s)).To(Succeed())
		c = fake.NewClientBuilder().WithScheme(s).WithReturnManagedFields().Build()
		Expect(c.Create(ctx, live)).To(Succeed())
	})
	It("releases the initial power handoff ownership during full restoration", func() {
		Expect(Apply(ctx, c, instance, live, desired, "manager")).To(Succeed())
		power := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]interface{}{"name": "resource", "namespace": "test"},
			"data":     map[string]interface{}{"power": "on"},
		}}
		//nolint:staticcheck // Model the BMH initial power handoff with its own SSA manager.
		Expect(c.Patch(ctx, power, client.Apply, client.FieldOwner(InitialPowerFieldManager))).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(live.GetManagedFields()).To(ContainElement(HaveField("Manager", InitialPowerFieldManager)))
		Expect(Restore(ctx, c, instance, live)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(live.GetManagedFields()).NotTo(ContainElement(HaveField("Manager", InitialPowerFieldManager)))
		Expect(live.Object["data"]).To(Equal(map[string]interface{}{"key": "new", "power": "on"}))
	})
	It("does not adopt a terminating resource", func() {
		now := metav1.Now()
		live.SetDeletionTimestamp(&now)
		Expect(cierrors.IsRestorationConflictError(Apply(ctx, c, instance, live, desired, "manager"))).To(BeTrue())
	})
	It("rejects damaged recovery data before applying", func() {
		live.SetAnnotations(map[string]string{AdoptedAnnotation: "true"})
		Expect(cierrors.IsRestorationConflictError(Apply(ctx, c, instance, live, desired, "manager"))).To(BeTrue())
	})
	It("resumes applying for a recreated CI without replacing the original baseline", func() {
		Expect(Apply(ctx, c, instance, live, desired, "manager")).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		instance.UID = "replacement"
		desired.Object["data"] = map[string]interface{}{"key": "subsequent"}
		Expect(Apply(ctx, c, instance, live, desired, "manager")).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(Restore(ctx, c, instance, live)).To(Succeed())
		Expect(live.Object["data"]).To(Equal(map[string]interface{}{"key": "new"}))
	})
	DescribeTable("releases all SSA ownership during full restoration", func(state string) {
		manager := "custom-siteconfig-manager"
		if state == "legacy" {
			manager = ApplyFieldManager
		}
		Expect(c.Delete(ctx, live)).To(Succeed())
		inventory := resource()
		inventory.SetLabels(map[string]string{"inventory": "keep"})
		desired.SetLabels(map[string]string{ci.OwnedByLabel: "test_cluster", "inventory": "keep"})
		//nolint:staticcheck // Exercise actual shared SSA ownership in the fake client.
		Expect(c.Patch(ctx, inventory, client.Apply, client.FieldOwner("inventory"), client.ForceOwnership)).To(Succeed())
		desired.Object["data"] = map[string]interface{}{"key": "new"}
		if state == "excluded" {
			instance.Spec.RestorationExclusions = []v1alpha1.RestorationExclusion{{
				Group: "", Kind: "ConfigMap", Paths: []string{"/data/key"},
			}}
			desired.Object["data"] = map[string]interface{}{"key": "excluded"}
		} else if state == "tracked" {
			desired.Object["data"] = map[string]interface{}{"key": "changed"}
		}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(Apply(ctx, c, instance, live, desired, manager)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		r, err := readRecord(live)
		Expect(err).NotTo(HaveOccurred())
		if state == "tracked" {
			Expect(r.Fields).To(ContainElement(HaveField("Path", Equal([]string{"data", "key"}))))
		} else {
			Expect(r.Fields).NotTo(ContainElement(HaveField("Path", Equal([]string{"data", "key"}))))
		}
		Expect(ownsPath(live, manager, []string{"data", "key"})).To(BeTrue())
		if state == "legacy" {
			before := live.DeepCopy()
			r.Manager = ""
			Expect(r.write(live)).To(Succeed())
			Expect(c.Patch(ctx, live, client.MergeFrom(before), client.FieldOwner("backup"))).To(Succeed())
			Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		}
		data := live.DeepCopy().Object["data"]
		if state == "tracked" {
			data = resource().Object["data"]
		}
		if state == "unowned" {
			before := live.DeepCopy()
			unstructured.RemoveNestedField(live.Object, "metadata", "labels", ci.OwnedByLabel)
			Expect(c.Patch(ctx, live, client.MergeFrom(before), client.FieldOwner("inventory"))).To(Succeed())
			Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
			Expect(ReleaseUnowned(ctx, c, instance, live)).To(Succeed())
		} else {
			Expect(Restore(ctx, c, instance, live)).To(Succeed())
		}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(live.Object["data"]).To(Equal(data))
		Expect(HasRecord(live)).To(BeFalse())
		Expect(ci.GetOwner(live)).To(BeEmpty())
		Expect(live.GetLabels()).To(HaveKeyWithValue("inventory", "keep"))
		Expect(live.GetManagedFields()).NotTo(ContainElement(HaveField("Manager", manager)))
		Expect(live.GetManagedFields()).NotTo(ContainElement(HaveField("Manager", restoreFieldManager)))
		if state != "excluded" && state != "tracked" {
			Expect(ownsPath(live, "inventory", []string{"data", "key"})).To(BeTrue())
		}
		inventory = resource()
		inventory.Object["data"] = map[string]interface{}{"key": "inventory-update"}
		//nolint:staticcheck // Updating without ForceOwnership must no longer conflict with SiteConfig.
		Expect(c.Patch(ctx, inventory, client.Apply, client.FieldOwner("inventory"))).To(Succeed())
	},
		Entry("initially equal and untracked fields", "unchanged"),
		Entry("fields excluded from recovery", "excluded"),
		Entry("records without an explicit manager", "legacy"),
		Entry("an externally removed ownership label", "unowned"),
		Entry("fields restored by a baseline write", "tracked"),
	)
	It("validates field retirement without changing the persisted baseline or recovery record", func() {
		Expect(Apply(ctx, c, instance, live, desired, "manager")).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		before := live.DeepCopy()
		delete(desired.Object, "data")
		validation := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				options := (&client.PatchOptions{}).ApplyOptions(opts)
				if patch.Type() != types.JSONPatchType || len(options.DryRun) == 0 {
					return inner.Patch(ctx, obj, patch, opts...)
				}
				// The fake client skips dry-run patches without populating the
				// response. Apply to an isolated copy to model the API response.
				preview := fake.NewClientBuilder().WithScheme(inner.Scheme()).WithObjects(before.DeepCopy()).Build()
				options.DryRun = nil
				err := preview.Patch(ctx, obj, patch, options)
				obj.SetResourceVersion(before.GetResourceVersion())
				return err
			},
		})
		Expect(Validate(ctx, validation, instance, live.DeepCopy(), desired, "manager")).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(live.Object).To(Equal(before.Object))
	})
	It("releases ownership acquired by committed field retirement", func() {
		Expect(Apply(ctx, c, instance, live, desired, "manager")).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		delete(desired.Object, "data")
		Expect(Apply(ctx, c, instance, live, desired, "manager")).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(live.Object["data"]).To(Equal(map[string]interface{}{"key": "new"}))
		Expect(HasRecord(live)).To(BeTrue())
		inventory := resource()
		inventory.Object["data"] = map[string]interface{}{"key": "after-retirement"}
		//nolint:staticcheck // Neither applying nor restoration ownership may block inventory.
		Expect(c.Patch(ctx, inventory, client.Apply, client.FieldOwner("inventory"))).To(Succeed())
	})
	DescribeTable("rejects another CI before applying", func(name, namespace string) {
		Expect(Apply(ctx, c, instance, live, desired, "manager")).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		before := live.DeepCopy()
		instance.Name, instance.Namespace = name, namespace
		Expect(cierrors.IsRestorationConflictError(Apply(ctx, c, instance, live, desired, "manager"))).To(BeTrue())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(live.Object).To(Equal(before.Object))
	},
		Entry("different name", "other", "test"),
		Entry("different namespace", "cluster", "other"),
	)
	It("finishes interrupted retirement despite a later change before applying again", func() {
		Expect(Apply(ctx, c, instance, live, desired, "manager")).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		r, err := readRecord(live)
		Expect(err).NotTo(HaveOccurred())
		for i := range r.Fields {
			if slices.Equal(r.Fields[i].Path, []string{"data", "key"}) {
				r.Fields[i].Retiring = true
			}
		}
		Expect(r.write(live)).To(Succeed())
		live.Object["data"] = map[string]interface{}{"key": "external"}
		Expect(c.Update(ctx, live)).To(Succeed())
		// The pending retirement must complete before the apply request, so the
		// persisted object already has the baseline and no retiring entry by then.
		applies := 0
		ordered := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch,
				opts ...client.PatchOption) error {
				if patch.Type() == types.ApplyPatchType && len((&client.PatchOptions{}).ApplyOptions(opts).DryRun) == 0 {
					applies++
					if applies == 1 {
						stored := resource()
						Expect(inner.Get(ctx, client.ObjectKeyFromObject(stored), stored)).To(Succeed())
						Expect(stored.Object["data"]).To(Equal(map[string]interface{}{"key": "new"}))
						pending, err := readRecord(stored)
						Expect(err).NotTo(HaveOccurred())
						Expect(pending.Fields).NotTo(ContainElement(HaveField("Path", Equal([]string{"data", "key"}))))
					}
				}
				return inner.Patch(ctx, obj, patch, opts...)
			},
		})
		Expect(Apply(ctx, ordered, instance, live, desired, "manager")).To(Succeed())
		Expect(applies).To(BeNumerically(">=", 1))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(live.Object["data"]).To(Equal(map[string]interface{}{"key": "desired"}))
		Expect(Restore(ctx, c, instance, live)).To(Succeed())
		Expect(live.Object["data"]).To(Equal(map[string]interface{}{"key": "new"}))
	})
	It("leaves the resource unchanged if the apply preview fails", func() {
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		before := live.DeepCopy()
		unavailable := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return fmt.Errorf("preview unavailable")
			},
		})
		Expect(Apply(ctx, unavailable, instance, live, desired, "manager")).To(MatchError(ContainSubstring("preview unavailable")))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(live.Object).To(Equal(before.Object))
	})
	DescribeTable("rejects unrestorable template fields before writing", func(path []string, value interface{}) {
		Expect(unstructured.SetNestedField(desired.Object, value, path...)).To(Succeed())
		Expect(Apply(ctx, c, instance, live, desired, "manager")).To(MatchError(ContainSubstring("must not manage")))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(HasRecord(live)).To(BeFalse())
	},
		Entry("status", []string{"status"}, map[string]interface{}{"ready": true}),
		Entry("finalizers", []string{"metadata", "finalizers"}, []interface{}{"protect"}),
		Entry("owner references", []string{"metadata", "ownerReferences"}, []interface{}{}),
	)
	DescribeTable("fails closed if admission returns a different tracked value from the preview", func(changed string) {
		mutated := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				options := (&client.PatchOptions{}).ApplyOptions(opts)
				if err := inner.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				if len(options.DryRun) == 0 {
					return unstructured.SetNestedField(obj.(*unstructured.Unstructured).Object, changed, "data", "key")
				}
				return nil
			},
		})
		Expect(cierrors.IsRestorationConflictError(Apply(ctx, mutated, instance, live, desired, "manager"))).To(BeTrue())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(HasRecord(live)).To(BeTrue())
	},
		Entry("an unrelated value", "admission"),
		Entry("the original value", "new"),
	)
	DescribeTable("fails closed if admission drops the claim or recovery record", func(dryRun bool, path ...string) {
		committed := false
		stripping := interceptor.NewClient(c, interceptor.Funcs{
			Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				options := (&client.PatchOptions{}).ApplyOptions(opts)
				if len(options.DryRun) == 0 {
					committed = true
				}
				if err := inner.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				if (len(options.DryRun) > 0) == dryRun {
					unstructured.RemoveNestedField(obj.(*unstructured.Unstructured).Object, path...)
				}
				return nil
			},
		})
		err := Apply(ctx, stripping, instance, live, desired, "manager")
		Expect(cierrors.IsRestorationConflictError(err)).To(BeTrue())
		// A preview without the record must stop adoption before anything is written.
		Expect(committed).To(Equal(!dryRun))
	},
		Entry("recovery record in the preview", true, "metadata", "annotations", Annotation),
		Entry("recovery record in the committed response", false, "metadata", "annotations", Annotation),
		Entry("adoption marker in the committed response", false, "metadata", "annotations", AdoptedAnnotation),
		Entry("claim label in the committed response", false, "metadata", "labels", ci.OwnedByLabel),
	)
})

var _ = Describe("recovery record validation", func() {
	var (
		obj      *unstructured.Unstructured
		instance *v1alpha1.ClusterInstance
		r        *record
	)
	BeforeEach(func() {
		obj = resource()
		obj.SetLabels(map[string]string{ci.OwnedByLabel: "test_cluster"})
		instance = &v1alpha1.ClusterInstance{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "test", UID: "ci-uid"}}
		r = &record{Owner: "test_cluster", APIVersion: "v1", Fields: []field{
			{Path: []string{"data", "key"}, Original: value{true, "old"}},
			{Path: []string{"metadata", "labels", ci.OwnedByLabel}, Original: value{}},
		}, Parents: [][]string{{"metadata", "labels"}}}
	})
	readOwned := func() error {
		decoded, err := readRecord(obj)
		if err != nil {
			return err
		}
		return decoded.checkOwner(instance, obj)
	}
	It("writes a record and adoption marker that read back unchanged", func() {
		Expect(r.write(obj)).To(Succeed())
		Expect(HasRecord(obj)).To(BeTrue())
		Expect(obj.GetAnnotations()).To(HaveKeyWithValue(AdoptedAnnotation, "true"))
		decoded, err := readRecord(obj)
		Expect(err).NotTo(HaveOccurred())
		Expect(decoded).To(Equal(r))
		Expect(readOwned()).To(Succeed())
	})
})

var _ = Describe("path exclusions", func() {
	DescribeTable("drop introduced parent maps only for rules matching them or an ancestor",
		func(filter string, kept [][]string) {
			instance := &v1alpha1.ClusterInstance{Spec: v1alpha1.ClusterInstanceSpec{
				RestorationExclusions: []v1alpha1.RestorationExclusion{{Kind: "ConfigMap", Paths: []string{filter}}},
			}}
			r := &record{Parents: [][]string{{"spec"}, {"spec", "extra"}}}
			r.excludePaths(instance, resource())
			Expect(r.Parents).To(Equal(kept))
		},
		Entry("an entry of the map", "/spec/extra/excluded", [][]string{{"spec"}, {"spec", "extra"}}),
		Entry("entries matched by a wildcard", "/spec/extra/*", [][]string{{"spec"}, {"spec", "extra"}}),
		Entry("the map itself", "/spec/extra", [][]string{{"spec"}}),
		Entry("an ancestor", "/spec/**", [][]string{}),
	)
})

var _ = Describe("retiring emptied parent maps", func() {
	DescribeTable("removes only emptied maps of retired fields that the template no longer renders",
		func(retired []string, rendersExtra bool, kept [][]string) {
			restored := resource()
			restored.Object["spec"] = map[string]interface{}{
				"extra": map[string]interface{}{}, "other": map[string]interface{}{}, "atomic": map[string]interface{}{"a": "x"},
			}
			desired := resource()
			if rendersExtra {
				desired.Object["spec"] = map[string]interface{}{"extra": map[string]interface{}{}}
			}
			parents := [][]string{{"spec", "extra"}, {"spec", "other"}, {"spec", "atomic"}}
			Expect(retireEmptyParents(restored, desired, parents, []field{{Path: retired, Retiring: true}})).To(ConsistOf(kept))
			// Every parent starts present, so exactly the kept ones must remain on the object.
			for _, p := range parents {
				wantKept := slices.ContainsFunc(kept, func(k []string) bool { return slices.Equal(k, p) })
				Expect(at(restored.Object, p).Present).To(Equal(wantKept), pointer(p))
			}
		},
		Entry("the emptied parent of the retired field", []string{"spec", "extra", "key"}, false,
			[][]string{{"spec", "other"}, {"spec", "atomic"}}),
		Entry("an emptied parent the template still renders", []string{"spec", "extra", "key"}, true,
			[][]string{{"spec", "extra"}, {"spec", "other"}, {"spec", "atomic"}}),
		Entry("a field outside every recorded parent", []string{"spec", "nullable"}, false,
			[][]string{{"spec", "extra"}, {"spec", "other"}, {"spec", "atomic"}}),
	)
})
