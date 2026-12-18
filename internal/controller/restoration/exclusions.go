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
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stolostron/siteconfig/api/v1alpha1"
)

// pathExcluded reports whether a path rule for obj's group and Kind matches
// path. whole means the value at path is a map or list tracked as one value, so
// a rule matching any part of it excludes all of it; see ExcludesPath.
func pathExcluded(instance *v1alpha1.ClusterInstance, obj *unstructured.Unstructured, path []string, whole bool) bool {
	gvk := obj.GroupVersionKind()
	return slices.ContainsFunc(instance.Spec.RestorationExclusions, func(rule v1alpha1.RestorationExclusion) bool {
		return rule.MatchesResource(gvk.Group, gvk.Kind) && rule.Paths != nil && rule.ExcludesPath(path, whole)
	})
}

// excludePaths removes excluded fields and parents from the record, including
// original values saved before a matching path rule was added. Excluded values
// keep ordinary SSA behavior and are never retired or restored.
//
// A granular parent is dropped only when a rule matches the parent itself or
// one of its ancestors. Granular parents are removed only if they end up empty,
// so a rule for one of their entries must not drop them: an excluded entry that
// is present keeps the map anyway, and an absent one must not leave behind an
// empty map that SiteConfig introduced. A parent that another writer has since
// filled as an atomic map is removed as a unit, so like a whole-value field, a
// rule for any of its entries drops it.
//
// It runs wherever a record is used: in prepareRecord before finishing pending
// retirement, before the provisional record is attached to the SSA dry-run,
// after capture so newly changed excluded fields are never saved, and in
// Restore before building the restored object.
func (r *record) excludePaths(instance *v1alpha1.ClusterInstance, obj *unstructured.Unstructured) {
	r.Fields = slices.DeleteFunc(r.Fields, func(f field) bool {
		return pathExcluded(instance, obj, f.Path, wholeValue(f.Original) || wholeValue(at(obj.Object, f.Path)))
	})
	if len(r.Parents) == 0 {
		return
	}
	atomic := atomicMaps(obj, "")
	r.Parents = slices.DeleteFunc(r.Parents, func(path []string) bool {
		whole := slices.ContainsFunc(atomic, func(p []string) bool { return slices.Equal(p, path) })
		return pathExcluded(instance, obj, path, whole)
	})
}

// wholeValue reports whether v is a map or list. Exclusion matching treats such
// values as units, because lists and atomic maps are restored as whole values.
func wholeValue(v value) bool {
	switch v.Value.(type) {
	case map[string]any, []any:
		return true
	default:
		return false
	}
}
