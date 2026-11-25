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

package sharedmanifests

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/stolostron/siteconfig/api/v1alpha1"
)

// SharedNamespaceManagedByLabel and SharedNamespaceManagedByValue identify the shared-resources
// namespace as owned by the SiteConfig operator.
const (
	SharedNamespaceManagedByLabel = "app.kubernetes.io/managed-by"
	SharedNamespaceManagedByValue = "siteconfig-operator"
)

// ErrSharedNamespaceNotManaged indicates that the shared-resources namespace exists but is not
// marked as operator-managed, so it must not be used as a source for spoke manifests.
var ErrSharedNamespaceNotManaged = errors.New(
	"shared-resources namespace is not managed by the SiteConfig operator; refusing to use it as a shared source")

// CheckSharedNamespaceManaged returns ErrSharedNamespaceNotManaged when the shared-resources
// namespace exists without the operator's managed-by label. A missing namespace is not an error:
// the source lookup fails on its own or the namespace monitor recreates a managed namespace.
func CheckSharedNamespaceManaged(ctx context.Context, c client.Client) error {
	ns := &corev1.Namespace{}
	err := c.Get(ctx, client.ObjectKey{Name: v1alpha1.SharedResourcesNamespace}, ns)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get shared-resources namespace %s: %w",
			v1alpha1.SharedResourcesNamespace, err)
	}
	if ns.Labels[SharedNamespaceManagedByLabel] != SharedNamespaceManagedByValue {
		return ErrSharedNamespaceNotManaged
	}
	return nil
}
