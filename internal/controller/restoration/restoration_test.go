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
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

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
	DescribeTable("rejects recovery data that cannot be trusted",
		func(mutate func(*record)) {
			mutate(r)
			Expect(r.write(obj)).To(Succeed())
			Expect(cierrors.IsRestorationConflictError(readOwned())).To(BeTrue())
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
			Expect(cierrors.IsRestorationConflictError(readOwned())).To(BeTrue())
		}
	})
	It("refuses templates supplying internal annotations", func() {
		Expect(r.write(obj)).To(Succeed())
		Expect(ValidateTemplate(obj)).NotTo(Succeed())
		obj.SetAnnotations(nil)
		Expect(ValidateTemplate(obj)).To(Succeed())
		Expect(HasRecord(obj)).To(BeFalse())
	})
})
