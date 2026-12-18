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

// Package restoration lets SiteConfig adopt a pre-existing rendered resource
// and later hand it back with its original field values instead of deleting it.
//
// # Terminology
//
//   - Adopted resource: an existing resource, claimed by no ClusterInstance,
//     that a rendered manifest modifies. Resources SiteConfig creates are not
//     adopted; they keep the normal apply-and-delete lifecycle.
//   - Claim: the owned-by label naming the ClusterInstance as namespace_name.
//   - Original value (baseline): a field's value immediately before SiteConfig
//     first changed it, including whether the field was absent.
//   - Recovery record: the versioned JSON in the revert-patch annotation that
//     holds the original value of every field SiteConfig changed. It is data,
//     not an executable patch; patches are generated only after validating it.
//   - Adopted marker: the adopted annotation. It is kept separately so that a
//     lost or damaged record is still recognized and is never mistaken for a
//     created resource that may be deleted.
//
// # Adoption
//
// Apply sends one SSA dry-run and one real SSA request, both guarded by the
// observed resourceVersion and UID. The dry-run shows what the API server would
// actually change after schema-aware merging, defaulting and admission. capture
// diffs that preview against the live object and records the original value of
// each newly changed field, keeping the first original value of fields already
// tracked. The real request then persists the desired fields and the updated
// record together. Both requests carry the same guard, so a concurrent write
// fails the request and the next reconcile starts over from a fresh read. The
// guard cannot make admission treat the real request like its dry-run, so the
// committed response is compared with the preview at every tracked path and a
// difference is reported as a conflict. Admission changes that appear only in
// the real request at untracked paths are not detected and have no baseline.
//
// Granular maps, labels and annotations are tracked per entry, so entries other
// writers add survive restoration. Lists and atomic maps are tracked as whole
// values, matching how SSA replaces them. Maps that SiteConfig introduced are
// recorded as parents and removed during restoration only if they end up empty.
//
// # Restoration
//
// Restore builds the object with every tracked field set back to its original
// value, leaving untracked fields, status and other writers' changes alone, and
// commits it through patchRestoration. The record is released only after the
// API server's committed response has been verified, so a failure at any point
// leaves the original values available for a retry. Releasing removes the claim,
// both annotations and SiteConfig's SSA field ownership. A cleanup retry, for
// example after a ClusterInstance status write failed, therefore finds an
// unclaimed resource and leaves it alone rather than deleting it.
//
// Restoring a field whose original is absent deletes it. If its map must stay,
// the API server may add a value straight back, such as a schema default; that
// is the normal result of unsetting the field and is accepted as restored.
//
// Failures that retrying cannot fix, such as untrusted recovery data or an API
// server that rejects or alters the restored values, are returned as typed
// restoration conflicts so callers can pause for manual intervention. Transient
// API errors and concurrent writes are returned as ordinary errors and retried.
//
// # Field retirement
//
// When the template stops rendering a tracked field, the field is restored to
// its original value right away rather than at cleanup ("retired"). Retirement
// takes two reconcile-safe steps:
//
//  1. The SSA request marks the field as retiring in the record but keeps its
//     current value, so required fields stay valid and the intent is durable
//     even if the reconcile is interrupted; prepareRecord finishes pending
//     retirement before the next apply.
//  2. A guarded patch restores the original value, drops the field from the
//     record and removes SiteConfig's SSA ownership of it. Without that last
//     part the next SSA request, which no longer renders the field, would
//     delete the restored value again. A map SiteConfig introduced is removed
//     only if it held the retired field, is now empty and is no longer
//     rendered; other introduced maps are still managed and stay.
//
// Only fields a template rendered are retired. A change the API server made on
// its own, such as a default inside an object the template added, is marked
// implicit: it is restored with the resource at cleanup but never retired,
// because removing it would only make the API server add it back.
//
// # Exclusions
//
// A ClusterInstance can exclude paths of a Kind from recovery with a rule that
// lists paths. Matching fields are applied normally but their original values
// are neither saved nor restored, and they are never retired; the resource is
// still adopted and its other fields are restored. Rules without paths, which
// keep the whole Kind on the apply-and-delete lifecycle, and the built-in
// Secret and immutable ConfigMap exclusions are decided by the controller
// before this package is involved.
package restoration
