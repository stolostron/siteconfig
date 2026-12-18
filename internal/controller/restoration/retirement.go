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
	"fmt"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/json"

	"github.com/stolostron/siteconfig/api/v1alpha1"
)

// prepareRetirement marks tracked fields the template no longer renders as
// retiring and copies their current values into the prepared SSA request.
// Keeping the value in this request avoids two problems: SSA would otherwise
// remove the field before its retirement is recorded, and a required field
// would fail validation. The guarded retirement patch restores it afterwards.
//
// It also handles initially equal fields: fields the template set to the value
// they already had, so capture saw no change and saved no original value. The
// apply manager still owns them, and if no other manager does, omitting one
// from the template would make SSA remove it: a change with no saved original.
// That ownership reveals these fields, and their current value is the original.
func (r *record) prepareRetirement(instance *v1alpha1.ClusterInstance,
	live, desired, prepared *unstructured.Unstructured, manager string,
) error {
	for _, entry := range live.GetManagedFields() {
		if entry.Manager != manager || entry.Operation != metav1.ManagedFieldsOperationApply || entry.FieldsV1 == nil {
			continue
		}
		var fields map[string]any
		if err := json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields); err != nil {
			return conflict(live, "invalid managed fields for retirement")
		}
		var visit func(map[string]any, []string)
		visit = func(fields map[string]any, path []string) {
			hasChildren := false
			for key, nested := range fields {
				if strings.HasPrefix(key, "f:") {
					hasChildren = true
					if child, ok := nested.(map[string]any); ok {
						visit(child, append(slices.Clone(path), strings.TrimPrefix(key, "f:")))
					}
				}
			}
			// Associative/set lists have non-field children. Their recoverable scope,
			// like atomic maps and lists, is the entire value at this path.
			if hasChildren || !safePath(path) || renders(desired, path) ||
				pathExcluded(instance, live, path, wholeValue(at(live.Object, path))) {
				return
			}
			for _, f := range r.Fields {
				if prefix(f.Path, path) || prefix(path, f.Path) {
					return
				}
			}
			// A field another manager also owns keeps its value when omitted, so it
			// gets no baseline; a retry must not restore it over that manager's
			// later writes.
			if ownedByOtherManager(live, manager, path) {
				return
			}
			r.Fields = append(r.Fields, field{Path: path, Original: at(live.Object, path)})
		}
		visit(fields, nil)
	}
	for i := range r.Fields {
		f := &r.Fields[i]
		f.updateRetirement(desired)
		if !f.Retiring {
			continue
		}
		if current := at(live.Object, f.Path); current.Present {
			if err := unstructured.SetNestedField(prepared.Object, current.Value, f.Path...); err != nil {
				return conflict(live, "cannot retain retiring field "+pointer(f.Path))
			}
		}
	}
	return nil
}

// retireEmptyParents removes maps SiteConfig introduced that held a retired
// field and are now empty, unless the template still renders them, and returns
// the parents that remain recorded. Unlike full restoration, retirement leaves
// every other introduced map alone: an empty map the template renders, or an
// atomic map it filled in later, is still managed and must not be deleted.
func retireEmptyParents(restored, desired *unstructured.Unstructured, parents [][]string,
	retired []field,
) [][]string {
	ordered := slices.Clone(parents)
	slices.SortFunc(ordered, func(a, b []string) int { return len(b) - len(a) })
	remaining := make([][]string, 0, len(ordered))
	for _, p := range ordered {
		v := at(restored.Object, p)
		heldRetired := slices.ContainsFunc(retired, func(f field) bool { return len(p) < len(f.Path) && prefix(p, f.Path) })
		if m, ok := v.Value.(map[string]any); ok && len(m) == 0 && heldRetired && !renders(desired, p) {
			unstructured.RemoveNestedField(restored.Object, p...)
		} else if v.Present {
			remaining = append(remaining, p)
		}
	}
	return remaining
}

// retirementOwnership removes the retired paths from the ownership entries of
// the applying manager and of restoration writes, returning the edited
// managedFields. This matters even when the field already has its original
// value: while SiteConfig's Apply entry still owns a path that the next SSA
// request omits, SSA deletes that field. Other managers and paths still
// rendered are left untouched.
func retirementOwnership(live *unstructured.Unstructured, manager string,
	retired []field,
) ([]metav1.ManagedFieldsEntry, bool, error) {
	entries := live.GetManagedFields()
	result := make([]metav1.ManagedFieldsEntry, 0, len(entries))
	changed := false
	for _, entry := range entries {
		if ownedBySiteConfig(entry, manager) && entry.FieldsV1 != nil {
			var fields map[string]any
			if err := json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields); err != nil {
				return nil, false, conflict(live, "invalid managed fields for retirement")
			}
			entryChanged := false
			for _, f := range retired {
				if f.Retiring && removeOwnedPath(fields, f.Path) {
					entryChanged = true
				}
			}
			if entryChanged {
				changed = true
				if len(fields) == 0 {
					continue
				}
				raw, err := json.Marshal(fields)
				if err != nil {
					return nil, false, fmt.Errorf("encode retired field ownership: %w", err)
				}
				entry.FieldsV1 = &metav1.FieldsV1{Raw: raw}
			}
		}
		result = append(result, entry)
	}
	return result, changed, nil
}

// removeOwnedPath deletes path from a FieldsV1 ownership tree, pruning parents
// left empty. Ownership of a whole list or atomic map is a single leaf, so
// retiring such a value removes it as one path.
func removeOwnedPath(fields map[string]any, path []string) bool {
	if len(path) == 0 {
		return false
	}
	key := "f:" + path[0]
	nested, exists := fields[key]
	if !exists {
		return false
	}
	if len(path) == 1 {
		delete(fields, key)
		return true
	}
	child, ok := nested.(map[string]any)
	if !ok || !removeOwnedPath(child, path[1:]) {
		return false
	}
	if len(child) == 0 {
		delete(fields, key)
	}
	return true
}

// introduced reports whether SiteConfig created the map at path.
func (r *record) introduced(path []string) bool {
	return slices.ContainsFunc(r.Parents, func(p []string) bool { return slices.Equal(p, path) })
}

// introducedMapOriginals returns fields with the originals of maps SiteConfig
// introduced corrected from source. Such a map was absent before adoption, but
// its recorded original can be the empty or populated map SiteConfig created,
// captured when the map was tracked as a whole. An atomic map is restored as a
// unit, so it is removed. A granular map keeps only the entries another writer
// owns, so those survive, and is removed when none remain.
func (r *record) introducedMapOriginals(source *unstructured.Unstructured, fields []field) []field {
	atomic := atomicMaps(source, "")
	adjusted := slices.Clone(fields)
	for i := range adjusted {
		f := &adjusted[i]
		if !r.introduced(f.Path) {
			continue
		}
		current := at(source.Object, f.Path)
		m, isMap := current.Value.(map[string]any)
		switch {
		case !current.Present:
			f.Original = value{}
		case !isMap:
			// Not a map in this representation; keep the recorded original.
		case slices.ContainsFunc(atomic, func(p []string) bool { return slices.Equal(p, f.Path) }):
			f.Original = value{}
		default:
			kept := map[string]any{}
			for key, entry := range m {
				if ownedByOtherManager(source, r.applyManager(), append(slices.Clone(f.Path), key)) {
					kept[key] = entry
				}
			}
			f.Original = value{}
			if len(kept) > 0 {
				f.Original = value{true, kept}
			}
		}
	}
	return adjusted
}

// ownedByOtherManager reports whether a manager other than SiteConfig owns path
// itself, rather than only through an atomic parent.
func ownedByOtherManager(obj *unstructured.Unstructured, manager string, path []string) bool {
	for _, entry := range obj.GetManagedFields() {
		if entry.Subresource != "" || entry.FieldsV1 == nil || ownedBySiteConfig(entry, manager) ||
			entry.Manager == InitialPowerFieldManager {
			continue
		}
		var fields map[string]any
		if json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields) != nil {
			continue
		}
		owned := true
		for _, segment := range path {
			if fields, owned = fields["f:"+segment].(map[string]any); !owned {
				break
			}
		}
		if owned {
			return true
		}
	}
	return false
}
