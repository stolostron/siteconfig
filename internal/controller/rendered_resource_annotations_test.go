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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	hivev1 "github.com/openshift/hive/apis/hive/v1"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
	"github.com/stolostron/siteconfig/internal/controller/restoration"
)

var _ = Describe("reserved recovery annotations", func() {
	DescribeTable("rejects extraAnnotations after template rendering without writing the resource",
		func(nodeLevel bool, annotation string) {
			ctx := context.Background()
			log := zap.NewNop()
			instance := &v1alpha1.ClusterInstance{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "test"},
				Spec:       v1alpha1.ClusterInstanceSpec{ClusterImageSetNameRef: "test-images"},
			}
			refs := []v1alpha1.TemplateRef{{Name: "templates", Namespace: "test"}}
			annotations := map[string]map[string]string{"ConfigMap": {annotation: ""}}
			if nodeLevel {
				instance.Spec.Nodes = []v1alpha1.NodeSpec{{TemplateRefs: refs, ExtraAnnotations: annotations}}
			} else {
				instance.Spec.TemplateRefs = refs
				instance.Spec.ExtraAnnotations = annotations
			}
			templates := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "templates", Namespace: "test"},
				Data: map[string]string{"resource": `apiVersion: v1
kind: ConfigMap
metadata:
  name: resource
  namespace: test
data:
  key: rendered
`},
			}
			images := &hivev1.ClusterImageSet{ObjectMeta: metav1.ObjectMeta{Name: "test-images"}}
			c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(templates, images).Build()
			collection, err := ci.NewTemplateEngine().ProcessTemplates(ctx, c, log, *instance)
			Expect(err).NotTo(HaveOccurred())
			objects := collection.GetRenderObjects()
			Expect(objects).To(HaveLen(1))
			rendered := objects[0].GetObject()
			Expect(rendered.GetAnnotations()).To(HaveKeyWithValue(annotation, ""))

			guarded := interceptor.NewClient(c, interceptor.Funcs{
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					Fail("reserved annotations must be rejected before creating a resource")
					return nil
				},
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					Fail("reserved annotations must be rejected before patching a resource")
					return nil
				},
			})
			original := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "resource", Namespace: "test"},
				Data:       map[string]string{"key": "original"},
			}
			for _, exists := range []bool{false, true} {
				if exists {
					Expect(c.Create(ctx, original)).To(Succeed())
				}
				for _, operation := range []renderedObjectOperation{validateRenderedObject, applyRenderedObject} {
					_, err := operation(ctx, guarded, log, instance, rendered)
					Expect(err).To(MatchError(And(ContainSubstring("invalid rendered resource"), ContainSubstring(annotation))))
					actual := &corev1.ConfigMap{}
					err = c.Get(ctx, client.ObjectKeyFromObject(original), actual)
					if exists {
						Expect(err).NotTo(HaveOccurred())
						Expect(actual).To(Equal(original))
					} else {
						Expect(apierrors.IsNotFound(err)).To(BeTrue())
					}
				}
			}
		},
		Entry("cluster-level adopted marker", false, restoration.AdoptedAnnotation),
		Entry("cluster-level recovery record", false, restoration.Annotation),
		Entry("node-level adopted marker", true, restoration.AdoptedAnnotation),
		Entry("node-level recovery record", true, restoration.Annotation),
	)
})
