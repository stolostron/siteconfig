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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/util/json"

	cierrors "github.com/stolostron/siteconfig/internal/controller/errors"
)

var _ = Describe("compact recovery encoding", func() {
	It("stores direct values and omits only absent fields", func() {
		r := &record{Owner: "test_cluster", APIVersion: "v1", Fields: []field{
			{Path: []string{"spec", "online"}, Original: value{true, false}},
			{Path: []string{"spec", "added"}},
			{Path: []string{"spec", "removed"}, Original: value{true, "old"}, Retiring: true},
			{Path: []string{"spec", "nullable"}, Original: value{true, nil}},
			{Path: []string{"spec", "transient"}, Retiring: true},
		}, Parents: [][]string{{"metadata", "labels"}}}
		data, err := encodeRecord(r)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(MatchJSON(`{
   "version":1,"owner":"test_cluster","apiVersion":"v1",
   "fields":[
    {"path":"/spec/online","original":false},
    {"path":"/spec/added"},
    {"path":"/spec/removed","original":"old","retiring":true},
    {"path":"/spec/nullable","original":null},
    {"path":"/spec/transient","retiring":true}
   ],"parents":["/metadata/labels"]
  }`))
	})
	It("round trips absence, null, zero values, large integers, and arbitrary user objects", func() {
		cases := []value{{}, {true, nil}, {true, false}, {true, true}, {true, int64(0)},
			{true, int64(9223372036854775807)}, {true, int64(-9223372036854775808)}, {true, 0.25},
			{true, ""}, {true, map[string]interface{}{}}, {true, []interface{}{}},
			{true, map[string]interface{}{"present": false, "value": nil}},
		}
		for _, original := range cases {
			r := &record{Owner: "test_cluster", APIVersion: "v1", Manager: "manager", Fields: []field{
				{Path: []string{"spec", "a~/b", ""}, Original: original, Retiring: true},
			}, Parents: [][]string{{"spec", "a~/b"}}}
			data, err := encodeRecord(r)
			Expect(err).NotTo(HaveOccurred())
			decoded, err := decodeRecord(data)
			Expect(err).NotTo(HaveOccurred())
			Expect(decoded).To(Equal(r))
		}
	})
	DescribeTable("round trips JSON Pointer segments", func(path []string) {
		decoded, err := parsePointer(pointer(path))
		Expect(err).NotTo(HaveOccurred())
		Expect(decoded).To(Equal(path))
	},
		Entry("root", []string(nil)),
		Entry("empty key", []string{""}),
		Entry("escaped annotation", []string{"metadata", "annotations", "example.org/a~b"}),
		Entry("literal escape sequences", []string{"spec", "~01", "~10", "~1~0"}),
		Entry("unicode", []string{"spec", "日本語"}),
	)
	DescribeTable("rejects malformed or unsupported encodings", func(data string) {
		_, err := decodeRecord([]byte(data))
		Expect(err).To(HaveOccurred())
	},
		Entry("invalid JSON", "{"),
		Entry("unknown version", `{"version":3}`),
		Entry("unsupported version", `{"version":2}`),
		Entry("missing version", `{}`),
		Entry("wrong version type", `{"version":"1"}`),
		Entry("wrong path type", `{"version":1,"fields":[{"path":["data","key"]}]}`),
		Entry("non-pointer path", `{"version":1,"fields":[{"path":"data/key"}]}`),
		Entry("invalid escape", `{"version":1,"fields":[{"path":"/data/~2key"}]}`),
		Entry("trailing escape", `{"version":1,"fields":[{"path":"/data/key~"}]}`),
		Entry("invalid parent", `{"version":1,"parents":["spec"]}`),
		Entry("invalid original number", `{"version":1,"fields":[{"path":"/spec/key","original":1e999}]}`),
	)
	It("keeps path validation after decoding compact records", func() {
		for _, path := range []string{"", "/metadata/uid", "/status/ready", "/metadata/annotations/" + pointer([]string{Annotation})[1:]} {
			obj := resource()
			raw, err := json.Marshal(map[string]interface{}{
				"version": int64(recordVersion), "owner": "test_cluster", "apiVersion": "v1",
				"fields": []interface{}{map[string]interface{}{"path": path, "original": "bad"}},
			})
			Expect(err).NotTo(HaveOccurred())
			obj.SetAnnotations(map[string]string{Annotation: string(raw)})
			_, err = readRecord(obj)
			Expect(cierrors.IsRestorationConflictError(err)).To(BeTrue())
		}
	})
	It("reports errors encoding the original value", func() {
		_, err := encodeRecord(&record{Fields: []field{
			{Path: []string{"spec", "key"}, Original: value{true, make(chan bool)}},
		}})
		Expect(err).To(HaveOccurred())
	})
})
