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
	"reflect"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
	cierrors "github.com/stolostron/siteconfig/internal/controller/errors"
)

const (
	// Annotation holds versioned original values, not an executable
	// patch supplied by the resource. JSON Patch is generated after validation.
	Annotation = v1alpha1.Group + "/revert-patch"
	// ApplyFieldManager is also the fallback for records written before the
	// applying manager was recorded explicitly.
	ApplyFieldManager = "siteconfig-controller"
	// AdoptedAnnotation protects against a lost recovery record being mistaken
	// for a legacy or SiteConfig-created resource.
	AdoptedAnnotation = v1alpha1.Group + "/adopted"
	// InitialPowerFieldManager holds an adopted BareMetalHost's initial spec.online
	// value after the applying manager hands it off. A full release drops it too.
	InitialPowerFieldManager = "siteconfig-initial-power"
	// restoreFieldManager owns the Update operations restoration patches make.
	// Keeping it separate from the applying manager lets a full release drop
	// exactly the ownership SiteConfig acquired, leaving other managers intact.
	restoreFieldManager = "siteconfig-restoration"
	annotationsField    = "annotations"
	metadataField       = "metadata"
)

// Working values retain explicit presence; encoding.go maps this to omitted
// or directly stored values in the annotation.
type value struct {
	Present bool
	Value   any
}

type field struct {
	Path     []string
	Original value
	// Retiring means the template omitted this field; its baseline and field
	// ownership must be restored/released before the next apply can proceed.
	Retiring bool
	// Implicit means the API server, not the template, introduced this change
	// (for example a default in an object the template added). It is restored
	// with the resource but never retired on its own.
	Implicit bool
}

type record struct {
	// Owner identifies the CI by namespace/name, encoded like its ownership
	// label. Recreating that CI resumes recovery independently of its UID.
	Owner      string
	APIVersion string
	Manager    string
	Fields     []field
	// Parents are maps that did not exist before SiteConfig introduced them.
	// Granular maps are removed only if empty, preserving other writers'
	// siblings. Initially empty maps are classified once populated.
	Parents [][]string
}

// HasRecord also detects damaged/lost records using the independent adoption marker.
func HasRecord(obj *unstructured.Unstructured) bool {
	annotations := obj.GetAnnotations()
	_, hasRecord := annotations[Annotation]
	_, adopted := annotations[AdoptedAnnotation]
	return hasRecord || adopted
}

// ValidateTemplate prevents templates from replacing controller bookkeeping.
func ValidateTemplate(obj *unstructured.Unstructured) error {
	if HasRecord(obj) {
		return fmt.Errorf("rendered templates must not set %s or %s", Annotation, AdoptedAnnotation)
	}
	return nil
}

// logger returns the caller's structured logger annotated with the resource.
// Recovery record contents are never logged because they may hold sensitive
// original values.
func logger(ctx context.Context, obj *unstructured.Unstructured) logr.Logger {
	return ctrllog.FromContext(ctx).WithValues("resource",
		ci.GetResourceId(obj.GetName(), obj.GetNamespace(), obj.GetKind()))
}

// conflict identifies the resource and marks an unsafe recovery operation so
// callers can pause reconciliation instead of retrying it blindly.
func conflict(obj *unstructured.Unstructured, reason string) error {
	//nolint:wrapcheck // Constructs the shared typed conflict; callers add operation context.
	return cierrors.NewRestorationConflictError(ci.GetResourceId(obj.GetName(), obj.GetNamespace(), obj.GetKind()), reason)
}

// readRecord decodes the annotation and validates its API group and recovery
// paths, rejecting protected or overlapping fields. Ownership is checked
// separately before applying or restoring the resource.
func readRecord(obj *unstructured.Unstructured) (*record, error) {
	r, err := decodeRecord([]byte(obj.GetAnnotations()[Annotation]))
	if err != nil {
		return nil, conflict(obj, "missing or invalid recovery record")
	}
	version, versionErr := schema.ParseGroupVersion(r.APIVersion)
	if r.Owner == "" || versionErr != nil || version.Version == "" || version.Group != obj.GroupVersionKind().Group {
		return nil, conflict(obj, "unsupported recovery owner or API representation")
	}
	for i, f := range r.Fields {
		if !safePath(f.Path) {
			return nil, conflict(obj, "invalid recovery path "+pointer(f.Path))
		}
		for _, previous := range r.Fields[:i] {
			if prefix(previous.Path, f.Path) || prefix(f.Path, previous.Path) {
				return nil, conflict(obj, "overlapping recovery paths")
			}
		}
	}
	for _, path := range r.Parents {
		metadataMap := len(path) == 2 && path[0] == metadataField &&
			(path[1] == "labels" || path[1] == annotationsField)
		if !safePath(path) && !metadataMap {
			return nil, conflict(obj, "invalid recovery parent "+pointer(path))
		}
	}
	return r, nil
}

// checkOwner ensures the recovery record belongs to this ClusterInstance by
// namespace/name, allowing recovery after the CI is recreated with a new UID.
func (r *record) checkOwner(instance *v1alpha1.ClusterInstance, obj *unstructured.Unstructured) error {
	if r.Owner != ci.GenerateOwnedByLabelValue(instance.Namespace, instance.Name) {
		return conflict(obj, "recovery record belongs to another ClusterInstance")
	}
	return nil
}

// write sets the recovery annotation and adoption marker on the in-memory
// object. The caller persists them together with the resource changes.
func (r *record) write(obj *unstructured.Unstructured) error {
	data, err := encodeRecord(r)
	if err != nil {
		return fmt.Errorf("encode restoration record: %w", err)
	}
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[Annotation] = string(data)
	annotations[AdoptedAnnotation] = "true"
	obj.SetAnnotations(annotations)
	return nil
}

// at reads a nested field without copying it, preserving the distinction between
// absent and explicit null. Missing or untraversable paths are treated as absent.
func at(obj map[string]any, path []string) value {
	v, found, err := unstructured.NestedFieldNoCopy(obj, path...)
	if err != nil {
		return value{}
	}
	return value{Present: found, Value: v}
}

// equal compares both presence and content, so absent and explicit null differ.
func equal(a, b value) bool { return reflect.DeepEqual(a, b) }

// prefix reports whether a is the same field path as b or an ancestor of it.
func prefix(a, b []string) bool { return len(a) <= len(b) && slices.Equal(a, b[:len(a)]) }

// pointer encodes field-path segments as a JSON Pointer, escaping literal '~'
// and '/' characters in keys such as annotation names.
func pointer(path []string) string {
	if len(path) == 0 {
		return ""
	}
	parts := make([]string, len(path))
	for i, p := range path {
		parts[i] = strings.ReplaceAll(strings.ReplaceAll(p, "~", "~0"), "/", "~1")
	}
	return "/" + strings.Join(parts, "/")
}

// safePath limits recovery to resource fields and individual labels or
// annotations, excluding identity, status, system metadata and recovery data.
func safePath(path []string) bool {
	if len(path) == 0 {
		return false
	}
	switch path[0] {
	case "apiVersion", "kind", "status":
		return false
	case metadataField:
		if len(path) != 3 || (path[1] != "labels" && path[1] != annotationsField) {
			return false
		}
		return path[1] != annotationsField || (path[2] != Annotation && path[2] != AdoptedAnnotation)
	default:
		return true
	}
}

// content excludes system metadata/status and our own bookkeeping. The preview
// is an API-server dry-run result, so this diff includes actual SSA effects,
// including defaults and atomic-list replacement, rather than absent live fields
// being confused with removals from a partial rendered manifest.
func content(obj *unstructured.Unstructured) map[string]any {
	copy := obj.DeepCopy()
	annotations := copy.GetAnnotations()
	delete(annotations, Annotation)
	delete(annotations, AdoptedAnnotation)
	copy.SetAnnotations(annotations)
	result := copy.Object
	delete(result, "apiVersion")
	delete(result, "kind")
	delete(result, "status")
	metadata := map[string]any{}
	for _, key := range []string{"labels", annotationsField} {
		v := at(result, []string{metadataField, key})
		if v.Present {
			metadata[key] = v.Value
		}
	}
	result[metadataField] = metadata
	return result
}

// changes appends recoverable differences in stable path order, descending into
// maps and treating lists as whole values. It also records newly introduced maps
// so restoration can remove them if empty; capture handles atomic maps separately.
func changes(before, after map[string]any, path []string, out *[]field, parents *[][]string) {
	keys := make([]string, 0, len(before)+len(after))
	for key := range before {
		keys = append(keys, key)
	}
	for key := range after {
		if _, ok := before[key]; !ok {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	for _, key := range keys {
		p := append(slices.Clone(path), key)
		a, b := at(before, []string{key}), at(after, []string{key})
		if equal(a, b) {
			continue
		}
		am, aMap := a.Value.(map[string]any)
		bm, bMap := b.Value.(map[string]any)
		// Even an empty introduced granular map needs conditional cleanup:
		// another writer may add children before restoration. A removed empty
		// map still needs a field baseline so its presence can be restored.
		if ((aMap || !a.Present) && bMap) || (aMap && !b.Present && len(am) > 0) {
			if !a.Present && bMap {
				*parents = append(*parents, p)
			}
			changes(am, bm, p, out, parents)
		} else if safePath(p) {
			*out = append(*out, field{Path: p, Original: a})
		}
	}
}
