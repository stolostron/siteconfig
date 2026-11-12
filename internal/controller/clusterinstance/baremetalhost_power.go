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

package clusterinstance

import (
	"context"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/stolostron/siteconfig/api/v1alpha1"
)

const (
	// BareMetalHostOnlineInitializedAnnotation records the host's power initialization lifecycle.
	BareMetalHostOnlineInitializedAnnotation = v1alpha1.Group + "/online-initialized"
	// VeleroRestoreNameLabel identifies the restore that created a ClusterInstance.
	VeleroRestoreNameLabel = "velero.io/restore-name"
	// VeleroRestoreHandledAnnotation records a restore acknowledged by SiteConfig.
	VeleroRestoreHandledAnnotation = "clusterinstance." + v1alpha1.Group + "/velero-restore-handled"
	// BareMetalHostReinstallAnnotation records completed reinstall preparation for
	// this restored object, independently of status subsequently written by Velero.
	BareMetalHostReinstallAnnotation = "clusterinstance." + v1alpha1.Group + "/online-reinstall"
)

func handledRestorePrefix(instance *v1alpha1.ClusterInstance) string {
	name := instance.Labels[VeleroRestoreNameLabel]
	if instance.UID == "" || name == "" || instance.Annotations[VeleroRestoreHandledAnnotation] != name {
		return ""
	}
	return string(instance.UID) + ":" + name + ":"
}

// BareMetalHostReinstallLifecycle returns only a reinstall completed for this
// object and restore. Copied metadata and restored status cannot authorize a
// new power initialization. Generation names are opaque and may contain colons.
func BareMetalHostReinstallLifecycle(instance *v1alpha1.ClusterInstance) string {
	prefix := handledRestorePrefix(instance)
	if prefix == "" {
		return ""
	}
	generation, found := strings.CutPrefix(instance.Annotations[BareMetalHostReinstallAnnotation], prefix)
	if !found || generation == "" {
		return ""
	}
	return string(instance.UID) + ":" + generation
}

// RecordBareMetalHostReinstall checkpoints successful teardown and restoration
// before reinstall status advances. On a restored object, status alone cannot
// distinguish a new reinstall from a late status write by Velero.
func RecordBareMetalHostReinstall(ctx context.Context, c client.Client, instance *v1alpha1.ClusterInstance) error {
	prefix := handledRestorePrefix(instance)
	if prefix == "" {
		return nil
	}
	if instance.Spec.Reinstall == nil || instance.Spec.Reinstall.Generation == "" {
		return fmt.Errorf("cannot record power initialization without a reinstall generation")
	}
	checkpoint := prefix + instance.Spec.Reinstall.Generation
	if instance.Annotations[BareMetalHostReinstallAnnotation] == checkpoint {
		return nil
	}
	patch := client.MergeFromWithOptions(instance.DeepCopy(), client.MergeFromWithOptimisticLock{})
	updated := instance.DeepCopy()
	metav1.SetMetaDataAnnotation(&updated.ObjectMeta, BareMetalHostReinstallAnnotation, checkpoint)
	if err := c.Patch(ctx, updated, patch); err != nil {
		return fmt.Errorf("failed to record post-restore reinstall power initialization: %w", err)
	}
	instance.ObjectMeta = updated.ObjectMeta
	return nil
}
