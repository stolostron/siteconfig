/*
Copyright 2025 Red Hat, Inc.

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
	"fmt"
	"strings"

	"go.uber.org/zap"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
	"github.com/stolostron/siteconfig/internal/controller/reinstall"
)

const installerAPIGroup = "extensions.hive.openshift.io"

// installerManifestRefFields maps an installer kind to the field that holds its extra-manifest
// ConfigMap references. Installer webhooks reject a post-install change to these fields.
var installerManifestRefFields = map[string][]string{
	"AgentClusterInstall": {"spec", "manifestsConfigMapRefs"},
	"ImageClusterInstall": {"spec", "extraManifestsRefs"},
}

func installerManifestRefField(kind, apiGroup string) ([]string, bool) {
	if apiGroup != installerAPIGroup {
		return nil, false
	}
	fieldPath, ok := installerManifestRefFields[kind]
	return fieldPath, ok
}

// preserveInstallerManifestRefs keeps the installer's manifest-reference field at the value it had
// when the cluster was installed. The ClusterInstance reference still drives the managed copies and
// the extra-manifests policy, and reinstall deletes the installer so its replacement uses the
// current references.
func (r *ClusterInstanceReconciler) preserveInstallerManifestRefs(
	ctx context.Context,
	log *zap.Logger,
	clusterInstance *v1alpha1.ClusterInstance,
	objects ci.RenderedObjectCollection,
) error {
	provisioned := meta.FindStatusCondition(clusterInstance.Status.Conditions, string(v1alpha1.ClusterProvisioned))
	if provisioned == nil || provisioned.Status != metav1.ConditionTrue {
		return nil
	}

	// A pending reinstall tears the installer down before rendering resumes. Never treat the
	// surviving installer as the source of retained references.
	if clusterInstance.Spec.Reinstall != nil && reinstall.IsNewRequest(clusterInstance) {
		return nil
	}

	for _, rendered := range objects.GetRenderObjects() {
		obj := rendered.GetObject()

		fieldPath, ok := installerManifestRefField(obj.GetKind(), obj.GroupVersionKind().Group)
		if !ok {
			continue
		}

		live := &unstructured.Unstructured{}
		live.SetAPIVersion(obj.GetAPIVersion())
		live.SetKind(obj.GetKind())
		key := client.ObjectKey{Namespace: obj.GetNamespace(), Name: obj.GetName()}
		if err := r.Get(ctx, key, live); err != nil {
			if apierrors.IsNotFound(err) {
				// No installer object to preserve; the apply path attempts creation with the
				// current references.
				continue
			}
			return fmt.Errorf("failed to read live %s %s: %w", obj.GetKind(), key, err)
		}

		if !live.GetDeletionTimestamp().IsZero() {
			// A terminating installer is being torn down; do not retain its references.
			continue
		}

		liveRefs, found, err := unstructured.NestedSlice(live.Object, fieldPath...)
		if err != nil {
			return fmt.Errorf("failed to read live %s manifest references: %w", obj.GetKind(), err)
		}
		desiredRefs, _, err := unstructured.NestedSlice(obj.Object, fieldPath...)
		if err != nil {
			return fmt.Errorf("failed to read rendered %s manifest references: %w", obj.GetKind(), err)
		}

		if !found {
			unstructured.RemoveNestedField(obj.Object, fieldPath...)
			log.Info("Removed installer manifest references absent from the live installer",
				zap.String("kind", obj.GetKind()), zap.String("name", obj.GetName()))
			continue
		}

		if err := unstructured.SetNestedSlice(obj.Object, liveRefs, fieldPath...); err != nil {
			return fmt.Errorf("failed to preserve live %s manifest references: %w", obj.GetKind(), err)
		}
		log.Info("Preserved installer manifest references",
			zap.String("kind", obj.GetKind()), zap.String("name", obj.GetName()),
			zap.Any("retained", liveRefs), zap.Any("desired", desiredRefs))
	}

	return nil
}

// installerReferencedExtraManifests returns the names of extra-manifest ConfigMaps referenced by
// the live installer, including a suppressed installer that is not applied. Rendering does not run
// for a suppressed installer, so its references are read from status and from the live object.
func (r *ClusterInstanceReconciler) installerReferencedExtraManifests(
	ctx context.Context,
	clusterInstance *v1alpha1.ClusterInstance,
) (map[string]bool, error) {
	names := map[string]bool{}

	for i := range clusterInstance.Status.ManifestsRendered {
		manifest := &clusterInstance.Status.ManifestsRendered[i]
		if manifest.APIGroup == nil {
			continue
		}
		apiVersion := *manifest.APIGroup
		apiGroup, _, _ := strings.Cut(apiVersion, "/")
		fieldPath, ok := installerManifestRefField(manifest.Kind, apiGroup)
		if !ok {
			continue
		}

		namespace := manifest.Namespace
		if namespace == "" {
			namespace = clusterInstance.Namespace
		}

		live := &unstructured.Unstructured{}
		live.SetAPIVersion(apiVersion)
		live.SetKind(manifest.Kind)
		key := client.ObjectKey{Namespace: namespace, Name: manifest.Name}
		if err := r.Get(ctx, key, live); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("failed to read live %s %s: %w", manifest.Kind, key, err)
		}

		refs, found, err := unstructured.NestedSlice(live.Object, fieldPath...)
		if err != nil {
			return nil, fmt.Errorf("failed to read live %s manifest references: %w", manifest.Kind, err)
		}
		if !found {
			continue
		}
		for _, ref := range refs {
			entry, ok := ref.(map[string]any)
			if !ok {
				continue
			}
			if name, ok := entry["name"].(string); ok && name != "" {
				names[name] = true
			}
		}
	}

	return names, nil
}
