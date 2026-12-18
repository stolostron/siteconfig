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
	"encoding/json"
	"fmt"
	"slices"

	"github.com/go-logr/zapr"
	"go.uber.org/zap"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
	"github.com/stolostron/siteconfig/internal/controller/restoration"
)

// This manager is used only to bootstrap a create-only request. Its Update
// ownership is migrated to Apply before SSA takes over; otherwise unchanged fields
// would remain co-owned and would not be removed by later SSA omissions.
const renderedResourceCreateManager = "siteconfig-controller-create"

type renderedObjectOperation func(context.Context, client.Client, *zap.Logger,
	*v1alpha1.ClusterInstance, unstructured.Unstructured) (controllerutil.OperationResult, error)

type adoptedResourceOperation func(context.Context, client.Client, *v1alpha1.ClusterInstance,
	*unstructured.Unstructured, *unstructured.Unstructured, string) error

// applyRenderedObject checks the claim against the same resource version that is
// applied. ForceOwnership is still used for fields, but cannot steal another
// ClusterInstance's resource. Create is deliberately not an SSA upsert: a racing
// creator must be observed and checked on the next reconciliation.
func applyRenderedObject(ctx context.Context, c client.Client, log *zap.Logger,
	clusterInstance *v1alpha1.ClusterInstance, rendered unstructured.Unstructured,
) (controllerutil.OperationResult, error) {
	return executeRenderedObject(ctx, c, log, clusterInstance, rendered, restoration.Apply)
}

// validateRenderedObject accepts an ordinary client and prevents resource writes
// on every path, including creation and updates of created or legacy resources.
func validateRenderedObject(ctx context.Context, c client.Client, log *zap.Logger,
	clusterInstance *v1alpha1.ClusterInstance, rendered unstructured.Unstructured,
) (controllerutil.OperationResult, error) {
	return executeRenderedObject(ctx, client.NewDryRunClient(c), log, clusterInstance, rendered, restoration.Validate)
}

// executeRenderedObject shares resource classification and claim checks. The
// entry points supply the client and operation appropriate to their execution.
func executeRenderedObject(ctx context.Context, c client.Client, log *zap.Logger,
	clusterInstance *v1alpha1.ClusterInstance, rendered unstructured.Unstructured,
	adoptedOperation adoptedResourceOperation,
) (controllerutil.OperationResult, error) {
	desired := rendered.DeepCopy()
	if err := restoration.ValidateTemplate(desired); err != nil {
		return controllerutil.OperationResultNone, fmt.Errorf("invalid rendered resource: %w", err)
	}
	owner := ci.GenerateOwnedByLabelValue(clusterInstance.Namespace, clusterInstance.Name)
	labels := desired.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[ci.OwnedByLabel] = owner
	desired.SetLabels(labels)

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(desired.GroupVersionKind())
	exists := true
	if err := c.Get(ctx, client.ObjectKeyFromObject(desired), live); err != nil {
		if !apierrors.IsNotFound(err) {
			return controllerutil.OperationResultNone, fmt.Errorf("read rendered resource: %w", err)
		}
		created := desired.DeepCopy()
		exists = false
		if err := c.Create(ctx, created, client.FieldOwner(renderedResourceCreateManager)); err != nil {
			return controllerutil.OperationResultNone, fmt.Errorf("create rendered resource: %w", err)
		}
		// Admission can rewrite labels on create, so check the returned claim as
		// for an existing resource before handing it over to SSA.
		if claimed := ci.GetOwner(created); claimed != "" && claimed != owner {
			return controllerutil.OperationResultNone,
				fmt.Errorf("resource claim rejected: %w", ci.VerifyOwnership(created, owner))
		}
		// A server-side dry-run create has no persisted resourceVersion. It
		// validates the manifest without leaving an object to hand over to SSA.
		if created.GetResourceVersion() == "" {
			return controllerutil.OperationResultUpdated, nil
		}
		live = created
	} else if ci.GetOwner(live) != "" && ci.GetOwner(live) != owner {
		return controllerutil.OperationResultNone, fmt.Errorf("resource claim rejected: %w", ci.VerifyOwnership(live, owner))
	}
	if exists && shouldUseRestoration(clusterInstance, live, desired) {
		return applyAdoptedResource(ctx, c, log, clusterInstance, live, desired, adoptedOperation)
	}
	if err := migrateCreateOwnership(ctx, c, live); err != nil {
		return controllerutil.OperationResultNone, err
	}
	// The handoff is a separate write that admission can also change, so check
	// the claim again before forced SSA uses its resource version.
	if claimed := ci.GetOwner(live); claimed != "" && claimed != owner {
		return controllerutil.OperationResultNone,
			fmt.Errorf("resource claim rejected: %w", ci.VerifyOwnership(live, owner))
	}
	desired.SetResourceVersion(live.GetResourceVersion())
	return applyObject(ctx, c, log, *desired)
}

func applyAdoptedResource(ctx context.Context, c client.Client, log *zap.Logger,
	clusterInstance *v1alpha1.ClusterInstance, live, desired *unstructured.Unstructured,
	operation adoptedResourceOperation,
) (controllerutil.OperationResult, error) {
	if err := operation(ctrllog.IntoContext(ctx, zapr.NewLogger(log)),
		c, clusterInstance, live, desired, ClusterInstanceFieldManager); err != nil {
		return controllerutil.OperationResultNone, fmt.Errorf("apply adopted resource: %w", err)
	}
	return controllerutil.OperationResultUpdated, nil
}

// shouldUseRestoration selects the resource lifecycle before invoking the engine.
// Immutable core ConfigMaps and Secrets always use apply/delete, even if they
// carry recovery annotations.
func shouldUseRestoration(instance *v1alpha1.ClusterInstance, live, desired *unstructured.Unstructured) bool {
	if ci.IsImmutableConfigMap(live) || ci.IsImmutableConfigMap(desired) {
		return false
	}
	// Never copy original Secret data into diagnostic-visible annotations, even
	// for a Secret whose recovery annotations SiteConfig did not write.
	if ci.IsSecret(live) {
		return false
	}
	// An existing recovery baseline always keeps the restoration lifecycle, so
	// later configuration changes never discard it.
	if restoration.HasRecord(live) {
		return true
	}
	// A matching label without recovery data identifies a created or legacy
	// resource. Never invent an original baseline for it after upgrade.
	if ci.GetOwner(live) != "" {
		return false
	}
	gvk := live.GroupVersionKind()
	return !slices.ContainsFunc(instance.Spec.RestorationExclusions, func(rule v1alpha1.RestorationExclusion) bool {
		return rule.MatchesResource(gvk.Group, gvk.Kind) && rule.Paths == nil
	})
}

// migrateCreateOwnership is a narrowly scoped, restart-safe ownership migration.
// It converts only our temporary Create entry to Apply, never another actor's
// ownership. Simply deleting the last entry would cause Kubernetes to assign
// the existing fields to "before-first-apply", preventing SSA field removal.
// The version test prevents editing a stale managedFields index.
func migrateCreateOwnership(ctx context.Context, c client.Client, live *unstructured.Unstructured) error {
	for i, entry := range live.GetManagedFields() {
		if entry.Manager != renderedResourceCreateManager || entry.Operation != metav1.ManagedFieldsOperationUpdate {
			continue
		}
		data, err := json.Marshal([]map[string]any{
			{"op": "test", "path": "/metadata/resourceVersion", "value": live.GetResourceVersion()},
			{"op": "replace", "path": fmt.Sprintf("/metadata/managedFields/%d/manager", i),
				"value": ClusterInstanceFieldManager},
			{"op": "replace", "path": fmt.Sprintf("/metadata/managedFields/%d/operation", i), "value": "Apply"},
		})
		if err != nil {
			return fmt.Errorf("encode create ownership handoff: %w", err)
		}
		if err := c.Patch(ctx, live, client.RawPatch(types.JSONPatchType, data)); err != nil {
			return fmt.Errorf("release create ownership: %w", err)
		}
		break
	}
	return nil
}
