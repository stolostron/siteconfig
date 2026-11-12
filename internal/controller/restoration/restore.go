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
	"bytes"
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/wI2L/jsondiff"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
	cierrors "github.com/stolostron/siteconfig/internal/controller/errors"
)

// Restore verifies the committed baseline before releasing the resource claim
// and recovery metadata. Cleanup retries leave the now-unowned resource alone.
func Restore(ctx context.Context, c client.Client, instance *v1alpha1.ClusterInstance,
	live *unstructured.Unstructured,
) (err error) {
	defer func() { err = cierrors.WrapRestorationError(err) }()
	r, err := readRecord(live)
	if err != nil {
		return err
	}
	expectedOwner := ci.GenerateOwnedByLabelValue(instance.Namespace, instance.Name)
	owner := ci.GetOwner(live)
	if r.Owner != expectedOwner && owner == r.Owner {
		// A valid record and matching label identify another CI's claim. Let
		// cleanup discard its stale reference without touching that resource.
		if err := ci.VerifyOwnership(live, expectedOwner); err != nil {
			return fmt.Errorf("resource restored by another ClusterInstance: %w", err)
		}
	}
	if err := r.checkOwner(instance, live); err != nil {
		return err
	}
	if owner != r.Owner {
		return conflict(live, "resource ownership changed before restoration")
	}
	r.excludePaths(instance, live)
	if err := restoreAllFields(ctx, c, live, r, r.applyManager()); err != nil {
		return err
	}
	logger(ctx, live).Info("Restored adopted resource and released its claim", "fields", len(r.Fields))
	return nil
}

// ReleaseUnowned clears SiteConfig recovery metadata when the ownership label
// has been removed. It leaves the resource's fields unchanged and never deletes
// the resource. A record belonging to another ClusterInstance is left alone.
func ReleaseUnowned(ctx context.Context, c client.Client, instance *v1alpha1.ClusterInstance,
	live *unstructured.Unstructured,
) (err error) {
	defer func() { err = cierrors.WrapRestorationError(err) }()
	if ci.GetOwner(live) != "" {
		return conflict(live, "resource still has a SiteConfig owner")
	}
	if !HasRecord(live) {
		return nil
	}
	r, err := readRecord(live)
	if err != nil {
		return err
	}
	expectedOwner := ci.GenerateOwnedByLabelValue(instance.Namespace, instance.Name)
	if r.Owner != expectedOwner {
		return nil
	}

	released := live.DeepCopy()
	releaseClaim(released)
	if err := patchRestoration(ctx, c, live, released, r.applyManager(), nil, nil); err != nil {
		return err
	}
	logger(ctx, live).Info("Released recovery metadata of a resource whose ownership label was removed")
	return nil
}

func (r *record) applyManager() string {
	if r.Manager != "" {
		return r.Manager
	}
	return ApplyFieldManager
}

// restoreRetiredFields restores only fields that the template stopped managing,
// retaining the resource claim and recovery data for fields still managed.
// desired is the current template, which decides which emptied maps stay.
func restoreRetiredFields(ctx context.Context, c client.Client, live, desired *unstructured.Unstructured,
	r *record, manager string,
) error {
	return restoreRetiredFieldsFromPreview(ctx, c, live, live, desired, r, manager)
}

// restoreRetiredFieldsFromPreview is used by validation: preview is the
// unpersisted SSA dry-run result that supplies current values, while the patch
// is still built against the persisted live object.
func restoreRetiredFieldsFromPreview(ctx context.Context, c client.Client,
	preview, live, desired *unstructured.Unstructured, r *record, manager string,
) error {
	var retired, remaining []field
	for _, f := range r.Fields {
		if f.Retiring {
			retired = append(retired, f)
		} else {
			remaining = append(remaining, f)
		}
	}
	if len(retired) == 0 {
		return nil
	}
	retired = r.introducedMapOriginals(preview, retired)
	restored, err := withOriginals(preview, retired)
	if err != nil {
		return err
	}
	next := *r
	next.Fields, next.Parents = remaining, retireEmptyParents(restored, desired, r.Parents, retired)
	if err := next.write(restored); err != nil {
		return err
	}
	if err := patchRestoration(ctx, c, live, restored, manager, retired, absentPaths(retired)); err != nil {
		return err
	}
	logger(ctx, live).Info("Restored fields omitted from the template", "fields", len(retired))
	*r = next
	return nil
}

// restoreAllFields reverts every tracked field and releases the claim and
// recovery metadata. Untracked fields are preserved.
func restoreAllFields(ctx context.Context, c client.Client, live *unstructured.Unstructured,
	r *record, manager string,
) error {
	fields := r.introducedMapOriginals(live, r.Fields)
	restored, err := withOriginals(live, fields)
	if err != nil {
		return err
	}
	// The claim and recovery record are removed together, after the
	// committed field restoration has been verified. Without the claim,
	// normal deletion refuses to delete this resource on a cleanup retry.
	releaseClaim(restored)
	removeEmptyParents(live, restored, r.Parents)
	// A full release must include unchanged and excluded fields, which have SSA
	// ownership but no saved baseline, so every owned field is released.
	return patchRestoration(ctx, c, live, restored, manager, nil, absentPaths(fields))
}

// absentPaths returns the paths of fields whose original value is absent.
func absentPaths(fields []field) [][]string {
	var paths [][]string
	for _, f := range fields {
		if !f.Original.Present {
			paths = append(paths, f.Path)
		}
	}
	return paths
}

// withOriginals returns a copy of source with the saved original values of the
// given fields, removing fields that were originally absent.
func withOriginals(source *unstructured.Unstructured, fields []field) (*unstructured.Unstructured, error) {
	restored := source.DeepCopy()
	for _, f := range fields {
		if !f.Original.Present {
			unstructured.RemoveNestedField(restored.Object, f.Path...)
			continue
		}
		if err := unstructured.SetNestedField(restored.Object, f.Original.Value, f.Path...); err != nil {
			return nil, conflict(source, "cannot restore field "+pointer(f.Path))
		}
	}
	return restored, nil
}

// removeEmptyParents removes maps introduced by SiteConfig once they are empty
// and returns those still present. A parent map is kept if another writer has
// added a sibling. An introduced empty map was ambiguous at capture time; once
// populated, ownership distinguishes atomic maps, which are removed as a unit.
func removeEmptyParents(source, restored *unstructured.Unstructured, parents [][]string) [][]string {
	atomic := atomicMaps(source, "")
	ordered := slices.Clone(parents)
	slices.SortFunc(ordered, func(a, b []string) int { return len(b) - len(a) })
	remaining := make([][]string, 0, len(ordered))
	for _, p := range ordered {
		v := at(restored.Object, p)
		whole := slices.ContainsFunc(atomic, func(path []string) bool { return slices.Equal(path, p) })
		if m, ok := v.Value.(map[string]any); ok && (len(m) == 0 || whole) {
			unstructured.RemoveNestedField(restored.Object, p...)
		} else if v.Present {
			remaining = append(remaining, p)
		}
	}
	return remaining
}

// releaseClaim removes the ownership label and recovery annotations, along with
// label and annotation maps left empty by their removal.
func releaseClaim(obj *unstructured.Unstructured) {
	unstructured.RemoveNestedField(obj.Object, metadataField, "labels", ci.OwnedByLabel)
	unstructured.RemoveNestedField(obj.Object, metadataField, annotationsField, AdoptedAnnotation)
	unstructured.RemoveNestedField(obj.Object, metadataField, annotationsField, Annotation)
	if len(obj.GetAnnotations()) == 0 {
		unstructured.RemoveNestedField(obj.Object, metadataField, annotationsField)
	}
	if len(obj.GetLabels()) == 0 {
		unstructured.RemoveNestedField(obj.Object, metadataField, "labels")
	}
}

// patchRestoration commits restored in place of live with guarded JSON Patches,
// verifying each preview and committed response. While live has a recovery
// record, the restored fields are committed first with the record and claim
// retained; the record is released only after that response is verified. A
// difference in the committed release is reported, but the release is already
// persisted. With a manager, the final patch also releases its field ownership:
// all of it when retired is nil, or only the retired fields, including any
// already restored.
// unset lists paths restored to absent, where a value the API server supplies,
// such as a schema default, is accepted (see acceptUnsetValues).
func patchRestoration(ctx context.Context, c client.Client, live, restored *unstructured.Unstructured,
	manager string, retired []field, unset [][]string,
) error {
	original := live.DeepCopy()
	// Phase 1: commit the restored field values while keeping the claim and the
	// unchanged record, then verify the response. If admission alters the
	// committed values, the original values are still on the resource.
	if HasRecord(live) {
		staged := restored.DeepCopy()
		// Restoring fields must not discard their baselines or the claim until
		// the actual API response, rather than just its preview, is verified.
		if err := retainRestorationRecovery(staged, original); err != nil {
			return err
		}
		if err := patchRestorationStep(ctx, c, live, staged, "", nil, unset); err != nil {
			return err
		}
		// A real commit updates live to the verified response, whose version
		// guards phase 2. A dry-run client leaves the persisted version
		// unchanged, so phase 2 must be previewed against the original object,
		// including the field changes phase 1 only simulated.
		if live.GetResourceVersion() == original.GetResourceVersion() {
			*live = *original
		}
	}
	// Phase 2: write the final object, which releases or updates the record
	// and, with a manager, SiteConfig's field ownership. A separate write is
	// needed because the API server records the manager of any write as the
	// owner of the fields it changes, so the phase 1 write cannot also release
	// ownership of the restored values.
	return patchRestorationStep(ctx, c, live, restored, manager, retired, unset)
}

// retainRestorationRecovery copies the claim and both recovery annotations from
// original onto target, so a write of target keeps the original values
// recoverable.
func retainRestorationRecovery(target, original *unstructured.Unstructured) error {
	for _, key := range []string{Annotation, AdoptedAnnotation} {
		if v := at(original.Object, []string{metadataField, annotationsField, key}); v.Present {
			if err := unstructured.SetNestedField(target.Object, v.Value, metadataField, annotationsField, key); err != nil {
				return fmt.Errorf("retain restoration recovery metadata: %w", err)
			}
		}
	}
	if owner := ci.GetOwner(original); owner != "" {
		if err := unstructured.SetNestedField(target.Object, owner, metadataField, "labels", ci.OwnedByLabel); err != nil {
			return fmt.Errorf("retain restoration claim: %w", err)
		}
	}
	return nil
}

// patchRestorationStep makes one guarded write turning live into restored: it
// builds a JSON Patch from their difference, optionally replaces managedFields
// to release SiteConfig's ownership, dry-runs the exact patch and checks that
// the preview matches restored, then commits it and checks the response the
// same way. Any difference means the API server would not store the intended
// values, so it is reported as a conflict instead of being accepted, except for
// values the server supplies at unset paths, which are adopted into restored.
func patchRestorationStep(ctx context.Context, c client.Client, live, restored *unstructured.Unstructured,
	manager string, retired []field, unset [][]string,
) error {
	before := restorationPatchObject(live)
	after := restorationPatchObject(restored)
	operations, err := compareRestorationObjects(before, after)
	if err != nil {
		return fmt.Errorf("build restoration patch: %w", err)
	}
	if manager != "" {
		entries, changed := releasedOwnership(live, manager)
		if retired != nil {
			if entries, changed, err = retirementOwnership(live, manager, retired); err != nil {
				return err
			}
		}
		if changed {
			operations = append(operations, jsondiff.Operation{Type: jsondiff.OperationReplace,
				Path: "/metadata/managedFields", Value: entries})
		}
	}
	// Setting the observed resourceVersion makes the API update conditional,
	// covering added/removed fields and map-parent cleanup. A competing
	// update yields a normal 409 conflict, which reconciliation can retry.
	guards := jsondiff.Patch{{Type: jsondiff.OperationReplace,
		Path: "/metadata/resourceVersion", Value: live.GetResourceVersion()}}
	if live.GetUID() != "" {
		guards = append(guards, jsondiff.Operation{Type: jsondiff.OperationTest,
			Path: "/metadata/uid", Value: string(live.GetUID())})
	}
	data, err := json.Marshal(append(guards, operations...))
	if err != nil {
		return fmt.Errorf("encode restoration patch: %w", err)
	}
	// Admission and schema pruning can accept a patch without preserving its
	// intended values. Preview the exact patch before releasing recovery data.
	preview := restored.DeepCopy()
	// restored can predate an earlier committed step. A rejected request is
	// classified by comparing the re-read version with this one, so it must be
	// the version the patch is guarded by.
	preview.SetResourceVersion(live.GetResourceVersion())
	if err := sendRestorationPatch(ctx, c, preview, data, client.DryRunAll); err != nil {
		return err
	}
	differences, err := compareRestorationObjects(after, restorationPatchObject(preview))
	if err != nil {
		return fmt.Errorf("compare restoration preview: %w", err)
	}
	if differences, err = acceptUnsetValues(restored, differences, unset); err != nil {
		return err
	}
	if len(differences) > 0 {
		return conflict(live, "API changed the intended restoration at "+differences[0].Path)
	}
	// The commit must now match restored including any adopted server values.
	after = restorationPatchObject(restored)
	if err := sendRestorationPatch(ctx, c, live, data); err != nil {
		return err
	}
	differences, err = compareRestorationObjects(after, restorationPatchObject(live))
	if err != nil {
		return fmt.Errorf("compare committed restoration: %w", err)
	}
	if len(differences) > 0 {
		return conflict(live, "API changed the committed restoration at "+differences[0].Path)
	}
	return nil
}

// acceptUnsetValues adopts into restored the values the API server supplied at
// paths restored to absent and returns the remaining differences. Deleting a
// field whose map still exists can make the API server add it straight back,
// for example a schema default. That is the normal result of unsetting the
// field, not a change to the restoration, so it is accepted. Differences at
// any other path, or that change rather than add a value, are still returned.
func acceptUnsetValues(restored *unstructured.Unstructured, differences jsondiff.Patch,
	unset [][]string,
) (jsondiff.Patch, error) {
	if len(unset) == 0 {
		return differences, nil
	}
	remaining := make(jsondiff.Patch, 0, len(differences))
	for _, op := range differences {
		if op.Type != jsondiff.OperationAdd ||
			!slices.ContainsFunc(unset, func(path []string) bool { return pointer(path) == op.Path }) {
			remaining = append(remaining, op)
			continue
		}
		// Convert jsondiff's json.Number values into unstructured types.
		data, err := json.Marshal(op.Value)
		if err != nil {
			return nil, fmt.Errorf("encode server-supplied value: %w", err)
		}
		var supplied any
		if err := json.Unmarshal(data, &supplied); err != nil {
			return nil, fmt.Errorf("decode server-supplied value: %w", err)
		}
		path, err := parsePointer(op.Path)
		if err != nil {
			return nil, err
		}
		if err := unstructured.SetNestedField(restored.Object, supplied, path...); err != nil {
			return nil, fmt.Errorf("adopt server-supplied value: %w", err)
		}
	}
	return remaining, nil
}

// ownedBySiteConfig reports whether a main-resource ownership entry belongs to
// the applying manager's SSA requests or to restoration writes.
func ownedBySiteConfig(entry metav1.ManagedFieldsEntry, manager string) bool {
	return entry.Subresource == "" && (entry.Manager == restoreFieldManager ||
		(entry.Manager == manager && entry.Operation == metav1.ManagedFieldsOperationApply))
}

// releasedOwnership drops SiteConfig's main-resource ownership entries so a full
// release leaves none behind, including ownership of fields that have no saved
// baseline and the BareMetalHost initial power handoff. Other managers keep
// their ownership.
func releasedOwnership(live *unstructured.Unstructured, manager string) ([]metav1.ManagedFieldsEntry, bool) {
	entries := live.GetManagedFields()
	result := make([]metav1.ManagedFieldsEntry, 0, len(entries))
	for _, entry := range entries {
		initialPower := entry.Manager == InitialPowerFieldManager && entry.Subresource == ""
		if !ownedBySiteConfig(entry, manager) && !initialPower {
			result = append(result, entry)
		}
	}
	return result, len(result) != len(entries)
}

// jsondiff's default float64 decoding loses integer precision above 2^53.
// Use json.Number for both patch values and response verification.
func compareRestorationObjects(before, after map[string]any) (jsondiff.Patch, error) {
	patch, err := jsondiff.Compare(before, after, jsondiff.UnmarshalFunc(func(data []byte, v any) error {
		decoder := stdjson.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		return decoder.Decode(v)
	}))
	if err != nil {
		return nil, fmt.Errorf("compare restoration objects: %w", err)
	}
	return patch, nil
}

// sendRestorationPatch submits a JSON Patch under the restoration field manager.
// Invalid requests against an unchanged resource become restoration conflicts;
// concurrent changes and other API errors remain eligible for normal retry.
// API error messages are replaced by a summary (see redactedAPIError).
func sendRestorationPatch(ctx context.Context, c client.Client, live *unstructured.Unstructured,
	data []byte, opts ...client.PatchOption,
) error {
	opts = append(opts, client.FieldOwner(restoreFieldManager))
	if err := c.Patch(ctx, live, client.RawPatch(types.JSONPatchType, data),
		opts...); err != nil {
		err = redactAPIError(err)
		if apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
			// A failed test can also mean a concurrent write. Let the next
			// read distinguish a stale patch from a stable API rejection.
			current := live.DeepCopy()
			if readErr := c.Get(ctx, client.ObjectKeyFromObject(live), current); readErr == nil &&
				current.GetResourceVersion() == live.GetResourceVersion() {
				return conflict(live, fmt.Sprintf("API rejected restoration: %v", err))
			}
		}
		return fmt.Errorf("patch restored resource: %w", err)
	}
	return nil
}

// restorationPatchObject omits fields controlled by the API server. This is
// especially important for dry-run validation, where the target combines the
// previewed SSA result with restored fields but is patched against the original
// object in one atomic request.
func restorationPatchObject(obj *unstructured.Unstructured) map[string]any {
	copy := make(map[string]any, len(obj.Object))
	for key, value := range obj.Object {
		if key != "status" && key != metadataField {
			copy[key] = value
		}
	}
	if metadata, ok := obj.Object[metadataField].(map[string]any); ok {
		metadataCopy := make(map[string]any, len(metadata))
		maps.Copy(metadataCopy, metadata)
		for _, key := range []string{
			"creationTimestamp", "deletionGracePeriodSeconds", "deletionTimestamp", "finalizers",
			"generation", "managedFields", "ownerReferences", "resourceVersion", "selfLink", "uid",
		} {
			delete(metadataCopy, key)
		}
		copy[metadataField] = metadataCopy
	}
	return copy
}

// redactedAPIError replaces an API error's message, which can quote a rejected
// original value from the recovery record, with its reason, code, and field
// paths. The message would otherwise reach ClusterInstance status and logs,
// whose readers may not have access to the adopted resource. Unwrap keeps the
// original error available for classification.
type redactedAPIError struct {
	err     error
	summary string
}

func (e *redactedAPIError) Error() string { return e.summary }

func (e *redactedAPIError) Unwrap() error { return e.err }

// redactAPIError returns err unchanged unless it carries an API status.
func redactAPIError(err error) error {
	var apiStatus apierrors.APIStatus
	if !errors.As(err, &apiStatus) {
		return err
	}
	status := apiStatus.Status()
	reason := string(status.Reason)
	if reason == "" {
		reason = string(metav1.StatusReasonUnknown)
	}
	summary := fmt.Sprintf("%s (HTTP %d)", reason, status.Code)
	if status.Details != nil {
		var fields []string
		for _, cause := range status.Details.Causes {
			if cause.Field != "" {
				fields = append(fields, cause.Field)
			}
		}
		if len(fields) > 0 {
			summary += " at " + strings.Join(fields, ", ")
		}
	}
	return &redactedAPIError{err: err, summary: summary}
}
