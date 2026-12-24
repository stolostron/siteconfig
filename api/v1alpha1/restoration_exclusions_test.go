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

package v1alpha1

import "testing"

func TestRestorationExclusionFilters(t *testing.T) {
	for _, test := range []struct {
		name, filter string
		path         []string
		want         bool
	}{
		{"exact", "/spec/online", []string{"spec", "online"}, true},
		{"sibling", "/spec/online", []string{"spec", "other"}, false},
		{"ancestor", "/spec", []string{"spec", "online"}, true},
		{"whole atomic map", "/spec/settings/password", []string{"spec", "settings"}, true},
		{"whole list", "/spec/interfaces/*/target", []string{"spec", "interfaces"}, true},
		{"descendants", "/spec/**", []string{"spec", "extra", "field"}, true},
		{"recursive middle", "/spec/**/password", []string{"spec", "extra", "password"}, true},
		{"recursive zero segments", "/spec/**/password", []string{"spec", "password"}, true},
		{"recursive mismatch", "/spec/**/password", []string{"spec", "extra", "other"}, false},
		{"recursive suffix", "/**/password", []string{"data", "password"}, true},
		{"escaped annotation prefix", "/metadata/annotations/example.org~1*", []string{"metadata", "annotations", "example.org/key"}, true},
		{"annotation sibling", "/metadata/annotations/example.org~1*", []string{"metadata", "annotations", "other.org/key"}, false},
		{"escaped tilde", "/spec/extra/a~0~1b", []string{"spec", "extra", "a~/b"}, true},
		{"literal metacharacters", "/data/[key]?", []string{"data", "[key]?"}, true},
		{"glob within segment", "/data/pre*mid*suffix", []string{"data", "premiddle-suffix"}, true},
		{"glob cannot cross segments", "/data/pre*suffix", []string{"data", "prefix", "suffix"}, false},
		{"glob prefix suffix overlap", "/data/ab*bc", []string{"data", "abc"}, false},
		{"empty key", "/data/", []string{"data", ""}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			rule := RestorationExclusion{Group: "", Kind: "ConfigMap", Paths: []string{test.filter}}
			if err := ValidateRestorationExclusions([]RestorationExclusion{rule}); err != nil {
				t.Fatal(err)
			}
			if got := rule.ExcludesPath(test.path, test.name == "whole atomic map" || test.name == "whole list"); got != test.want {
				t.Fatalf("filter %q, path %q: got %t, want %t", test.filter, test.path, got, test.want)
			}
		})
	}
}

func TestValidateRestorationExclusions(t *testing.T) {
	for _, test := range []struct {
		name string
		rule RestorationExclusion
		bad  bool
	}{
		{"whole Kind", RestorationExclusion{Group: "", Kind: "Secret"}, false},
		{"custom group", RestorationExclusion{Group: "metal3.io", Kind: "BareMetalHost", Paths: []string{"/spec/**"}}, false},
		{"invalid group", RestorationExclusion{Group: "apps/v1", Kind: "Deployment"}, true},
		{"missing Kind", RestorationExclusion{}, true},
		{"wildcard Kind", RestorationExclusion{Kind: "*"}, true},
		{"empty paths", RestorationExclusion{Kind: "ConfigMap", Paths: []string{}}, true},
		{"empty filter", RestorationExclusion{Kind: "ConfigMap", Paths: []string{""}}, true},
		{"relative filter", RestorationExclusion{Kind: "ConfigMap", Paths: []string{"spec/*"}}, true},
		{"trailing escape", RestorationExclusion{Kind: "ConfigMap", Paths: []string{"/data/a~"}}, true},
		{"invalid escape", RestorationExclusion{Kind: "ConfigMap", Paths: []string{"/data/a~2"}}, true},
		{"embedded recursive glob", RestorationExclusion{Kind: "ConfigMap", Paths: []string{"/data/a**"}}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateRestorationExclusions([]RestorationExclusion{test.rule})
			if (err != nil) != test.bad {
				t.Fatalf("validation returned %v, want invalid=%t", err, test.bad)
			}
		})
	}
}

// The validating webhook rejects invalid filters, so the controller does not
// revalidate them. A filter that cannot be parsed still fails safe: it excludes
// nothing, leaving the path tracked and restored.
func TestUnparsableRestorationFilterExcludesNothing(t *testing.T) {
	rule := RestorationExclusion{Kind: "ConfigMap", Paths: []string{"data/key", "/data/a~2"}}
	for _, whole := range []bool{false, true} {
		if rule.ExcludesPath([]string{"data", "key"}, whole) || rule.ExcludesPath([]string{"data", "a~2"}, whole) {
			t.Fatalf("unparsable filters must not exclude paths (whole value %t)", whole)
		}
	}
}
