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
	"go.uber.org/zap"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
	"github.com/stolostron/siteconfig/internal/controller/deletion"
	"github.com/stolostron/siteconfig/internal/controller/restoration"
)

var _ = Describe("Secrets carrying recovery annotations", func() {
	var (
		ctx      = context.Background()
		log      = zap.NewNop()
		c        client.WithWatch
		instance *v1alpha1.ClusterInstance
		secret   *unstructured.Unstructured
	)
	// A record SiteConfig did not write: Secrets are never adopted.
	foreignRecord := map[string]string{
		restoration.Annotation: `{"version":1,"owner":"test_cluster","apiVersion":"v1",` +
			`"fields":[{"path":"/data/key","original":"c2VjcmV0"}]}`,
		restoration.AdoptedAnnotation: "true",
	}
	BeforeEach(func() {
		instance = &v1alpha1.ClusterInstance{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "test"}}
		secret = &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "Secret",
			"metadata": map[string]interface{}{"name": "credentials", "namespace": "test"},
			"data":     map[string]interface{}{"key": "b2xk"},
		}}
		c = fake.NewClientBuilder().WithScheme(scheme.Scheme).WithReturnManagedFields().Build()
	})

	It("applies the Secret normally instead of reading or rewriting the record", func() {
		existing := secret.DeepCopy()
		existing.SetAnnotations(foreignRecord)
		Expect(c.Create(ctx, existing)).To(Succeed())
		desired := secret.DeepCopy()
		desired.Object["data"] = map[string]interface{}{"key": "bmV3"}
		_, err := applyRenderedObject(ctx, c, log, instance, *desired)
		Expect(err).NotTo(HaveOccurred())
		live := secret.DeepCopy()
		Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		Expect(live.Object["data"]).To(Equal(map[string]interface{}{"key": "bmV3"}))
		Expect(ci.GetOwner(live)).To(Equal("test_cluster"))
		Expect(live.GetAnnotations()).To(Equal(foreignRecord))
	})

	It("deletes the Secret during cleanup instead of restoring it from the record", func() {
		owned := secret.DeepCopy()
		owned.SetAnnotations(foreignRecord)
		owned.SetLabels(map[string]string{ci.OwnedByLabel: "test_cluster"})
		Expect(c.Create(ctx, owned)).To(Succeed())
		rendered, err := ci.NewRenderedObject(secret.Object)
		Expect(err).NotTo(HaveOccurred())
		handler := &deletion.DeletionHandler{Client: c, Logger: log}
		_, err = handler.DeleteObject(ctx, instance, *rendered, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(owned), owned))).To(BeTrue())
	})
})
