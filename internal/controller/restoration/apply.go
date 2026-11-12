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
	"strings"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
)

// Apply preserves recovery data and desired fields in the same SSA request. A
// dry-run computes the API representation (defaults and schema-aware merges);
// the resource version binds both requests to the original observation.
func Apply(ctx context.Context, c client.Client, instance *v1alpha1.ClusterInstance,
	live, desired *unstructured.Unstructured, manager string,
) error {
	adopting := !HasRecord(live)
	prepared, r, err := applyWithRecovery(ctx, c, instance, live, desired, manager)
	if err != nil {
		return err
	}
	if adopting {
		logger(ctx, prepared).Info("Adopted pre-existing resource with a recovery record", "fields", len(r.Fields))
	}
	return nil
}

// Validate accepts an ordinary client and previews the adopted-resource update
// without persisting it.
func Validate(ctx context.Context, c client.Client, instance *v1alpha1.ClusterInstance,
	live, desired *unstructured.Unstructured, manager string,
) error {
	c = client.NewDryRunClient(c)
	// Nothing is persisted, so operation logs would misreport the resource state.
	ctx = ctrllog.IntoContext(ctx, logr.Discard())
	_, _, err := applyWithRecovery(ctx, c, instance, live, desired, manager)
	return err
}

// applyWithRecovery runs the adoption sequence for one reconcile:
//
//  1. prepareRecord validates any existing record or starts a new one.
//  2. The SSA request is built from the template and guarded by live's
//     resourceVersion and UID. The current record is attached so the dry-run
//     also accounts for the annotation, such as its size and any admission
//     policy that inspects it.
//  3. The dry-run shows the actual changes, which capture adds to the record.
//  4. The updated record replaces the provisional one and the real request is
//     sent. Its guard matches the dry-run's, so a concurrent write makes it
//     fail without writing anything.
//  5. The committed response is compared with the dry-run for every tracked
//     field, because admission may treat the real request differently from
//     its dry-run. Changes at untracked paths are not compared.
//
// Validate supplies a dry-run client, so every step is only previewed and the
// persisted resource is left unchanged.
func applyWithRecovery(ctx context.Context, c client.Client, instance *v1alpha1.ClusterInstance,
	live, desired *unstructured.Unstructured, manager string,
) (*unstructured.Unstructured, *record, error) {
	if !live.GetDeletionTimestamp().IsZero() {
		return nil, nil, conflict(live, "resource is already being deleted")
	}
	for _, path := range [][]string{{"status"}, {"metadata", "finalizers"}, {"metadata", "ownerReferences"}} {
		if at(desired.Object, path).Present {
			return nil, nil, fmt.Errorf("adopted resource templates must not manage %s", pointer(path))
		}
	}
	r, err := prepareRecord(instance, live, manager)
	if err != nil {
		return nil, nil, err
	}
	prepared := desired.DeepCopy()
	prepared.SetResourceVersion(live.GetResourceVersion())
	// Unlike resourceVersion alone, UID also prevents SSA create-on-update
	// from recreating a deleted resource with stale adoption metadata.
	prepared.SetUID(live.GetUID())
	if err := r.write(prepared); err != nil {
		return nil, nil, err
	}
	preview := prepared.DeepCopy()
	//nolint:staticcheck // Keep the same SSA API as the existing renderer.
	if err := c.Patch(ctx, preview, client.Apply,
		client.FieldOwner(manager), client.ForceOwnership, client.DryRunAll); err != nil {
		return nil, nil, fmt.Errorf("preview adopted resource: %w", err)
	}
	if err := verifyRecoveryMarkers(prepared, preview, "apply preview"); err != nil {
		return nil, nil, err
	}
	// capture compares the preview with live, not with the template: the
	// template is partial and says nothing about fields it does not render.
	if err := r.capture(live, preview, manager); err != nil {
		return nil, nil, err
	}
	if err := r.write(prepared); err != nil {
		return nil, nil, err
	}
	sent := prepared.DeepCopy()
	//nolint:staticcheck // Keep the same SSA API as the existing renderer.
	if err := c.Patch(ctx, prepared, client.Apply, client.FieldOwner(manager), client.ForceOwnership); err != nil {
		return nil, nil, fmt.Errorf("apply adopted resource with recovery data: %w", err)
	}
	// The write is already committed. Compare its response, not a later GET,
	// with the dry-run so that admission behaving differently from its preview
	// is reported rather than silently accepted. The saved baselines remain
	// valid because they were captured before this write.
	for _, f := range r.Fields {
		if !equal(at(prepared.Object, f.Path), at(preview.Object, f.Path)) {
			return nil, nil, conflict(prepared, "API changed the apply preview at "+pointer(f.Path))
		}
	}
	// The record is not a tracked field, so confirm separately that the claim
	// and recovery record were persisted with the changes they describe.
	if err := verifyRecoveryMarkers(sent, prepared, "committed apply"); err != nil {
		return nil, nil, err
	}
	return prepared, r, nil
}

// verifyRecoveryMarkers reports a conflict when the API response to an adopted
// write does not keep the claim label, adoption marker and recovery record that
// were sent with it, for example because admission removed them. Without them
// a later cleanup could not recognize the resource as adopted or restore it.
func verifyRecoveryMarkers(sent, response *unstructured.Unstructured, stage string) error {
	for _, path := range [][]string{
		{metadataField, "labels", ci.OwnedByLabel},
		{metadataField, annotationsField, AdoptedAnnotation},
		{metadataField, annotationsField, Annotation},
	} {
		if !equal(at(sent.Object, path), at(response.Object, path)) {
			return conflict(response, stage+" did not keep "+pointer(path))
		}
	}
	return nil
}

// prepareRecord starts a new recovery record or validates an existing one.
func prepareRecord(instance *v1alpha1.ClusterInstance, live *unstructured.Unstructured, manager string,
) (*record, error) {
	if HasRecord(live) {
		r, err := readRecord(live)
		if err != nil {
			return nil, err
		}
		if err := r.checkOwner(instance, live); err != nil {
			return nil, err
		}
		r.Manager = manager
		return r, nil
	}
	return &record{Owner: ci.GenerateOwnedByLabelValue(instance.Namespace, instance.Name),
		APIVersion: live.GetAPIVersion(), Manager: manager}, nil
}

// capture records the SSA preview's changes while preserving the first original
// value for each tracked field. It tracks atomic maps as units to match SSA
// replacement behavior.
func (r *record) capture(live, preview *unstructured.Unstructured, manager string) error {
	var differences []field
	var parents [][]string
	changes(content(live), content(preview), nil, &differences, &parents)
	// SSA fieldsets identify atomic maps; restore them as a unit just like
	// lists. Treating their children independently would record an atomic
	// replacement as several unrelated field changes.
	// The original ownership also identifies atomic maps emptied by this
	// apply, whose empty preview fieldsets would otherwise be ambiguous.
	atomic := append(atomicMaps(preview, manager), atomicMaps(live, "")...)
	for _, p := range atomic {
		before, after := at(live.Object, p), at(preview.Object, p)
		if equal(before, after) {
			continue
		}
		differences = slices.DeleteFunc(differences, func(f field) bool { return prefix(p, f.Path) })
		parents = slices.DeleteFunc(parents, func(parent []string) bool { return prefix(p, parent) })
		differences = append(differences, field{Path: p, Original: before})
	}
	// Fields already tracked keep their first original value: a later change
	// to the same field, or inside a tracked list or atomic map, is covered by
	// it. A change above a tracked path means the field's shape changed (for
	// example a tracked string became a map) and cannot be reconciled safely.
	for _, changed := range differences {
		covered := false
		for _, existing := range r.Fields {
			if prefix(existing.Path, changed.Path) {
				covered = true
				break
			}
			if prefix(changed.Path, existing.Path) {
				return conflict(live, "field shape changed across tracked paths: "+pointer(changed.Path))
			}
		}
		if covered {
			continue
		}
		r.Fields = append(r.Fields, changed)
	}
	for _, p := range parents {
		if !slices.ContainsFunc(r.Parents, func(existing []string) bool { return slices.Equal(p, existing) }) {
			r.Parents = append(r.Parents, p)
		}
	}
	slices.SortFunc(r.Fields, func(a, b field) int { return slices.Compare(a.Path, b.Path) })
	return nil
}

// ownsPath checks the manager's SSA field ownership, including ownership through
// an atomic parent.
func ownsPath(obj *unstructured.Unstructured, manager string, path []string) bool {
	for _, entry := range obj.GetManagedFields() {
		if entry.Manager != manager || entry.Operation != metav1.ManagedFieldsOperationApply || entry.FieldsV1 == nil {
			continue
		}
		var fields map[string]any
		if json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields) != nil {
			continue
		}
		owned := true
		for _, part := range path {
			if len(fields) == 0 {
				break // An atomic parent owns all its children.
			}
			fields, owned = fields["f:"+part].(map[string]any)
			if !owned {
				break
			}
		}
		if owned {
			return true
		}
	}
	return false
}

// atomicMaps finds recoverable maps owned as whole values in the manager's SSA
// fieldset. Their children must be restored together rather than tracked separately.
//
// Ownership stands in for the schema: SSA records a granular map's ownership per
// key but an atomic map's as a single leaf. A map owned as a leaf whose entries
// no manager owns individually is therefore atomic. This also holds for objects
// whose managedFields were cleared, because the API server assigns their
// existing fields to a before-first-apply manager on the next apply. Empty maps
// cannot be classified this way and are deferred until they have entries.
func atomicMaps(preview *unstructured.Unstructured, manager string) [][]string {
	var paths [][]string
	var visit func(map[string]any, []string)
	visit = func(fields map[string]any, path []string) {
		if len(fields) == 0 && safePath(path) {
			// Empty granular and atomic maps have identical leaf fieldsets.
			// Defer classification until children reveal the map's semantics.
			if m, ok := at(preview.Object, path).Value.(map[string]any); ok && len(m) > 0 &&
				!ownsMapChildren(preview, path) {
				paths = append(paths, path)
			}
		}
		for key, nested := range fields {
			if child, ok := nested.(map[string]any); ok && strings.HasPrefix(key, "f:") {
				visit(child, append(slices.Clone(path), strings.TrimPrefix(key, "f:")))
			}
		}
	}
	for _, entry := range preview.GetManagedFields() {
		if entry.Subresource != "" ||
			(manager != "" && (entry.Manager != manager || entry.Operation != metav1.ManagedFieldsOperationApply)) ||
			entry.FieldsV1 == nil {
			continue
		}
		var fields map[string]any
		if json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields) == nil {
			visit(fields, nil)
		}
	}
	return paths
}

// ownsMapChildren disambiguates a granular map's empty leaf ownership from an
// atomic map. Any manager owning individual children establishes granularity.
func ownsMapChildren(obj *unstructured.Unstructured, path []string) bool {
	for _, entry := range obj.GetManagedFields() {
		if entry.Subresource != "" || entry.FieldsV1 == nil {
			continue
		}
		var fields map[string]any
		if json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields) != nil {
			continue
		}
		for _, segment := range path {
			fields, _ = fields["f:"+segment].(map[string]any)
		}
		for key := range fields {
			if strings.HasPrefix(key, "f:") {
				return true
			}
		}
	}
	return false
}
