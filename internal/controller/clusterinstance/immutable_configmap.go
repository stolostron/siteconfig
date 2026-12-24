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

import "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

// IsImmutableConfigMap identifies core ConfigMaps whose data cannot be restored.
// An immutable field on a custom resource does not have the same meaning.
func IsImmutableConfigMap(obj *unstructured.Unstructured) bool {
	immutable, _, _ := unstructured.NestedBool(obj.Object, "immutable")
	return obj.GroupVersionKind().Group == "" && obj.GetKind() == "ConfigMap" && immutable
}
