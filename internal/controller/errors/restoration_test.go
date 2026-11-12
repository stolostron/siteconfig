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

package errors

import (
	"fmt"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
)

func TestRestorationConflictErrors(t *testing.T) {
	conflict := NewRestorationConflictError("resource", "changed field")
	for _, tt := range []struct {
		name     string
		err      error
		conflict bool
	}{
		{name: "nil"},
		{name: "ordinary", err: fmt.Errorf("other")},
		{name: "API conflict", err: apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, "resource", fmt.Errorf("race"))},
		{name: "unrelated aggregate", err: utilerrors.NewAggregate([]error{fmt.Errorf("other")})},
		{name: "field conflict", err: conflict, conflict: true},
		{name: "wrapped aggregate", err: fmt.Errorf("cleanup: %w", utilerrors.NewAggregate([]error{
			fmt.Errorf("other"), fmt.Errorf("restore: %w", conflict),
		})), conflict: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsRestorationConflictError(tt.err); got != tt.conflict {
				t.Errorf("conflict = %t, want %t", got, tt.conflict)
			}
		})
	}
	if got := conflict.Error(); got != "cannot restore resource (resource): changed field" {
		t.Fatalf("unexpected conflict message: %s", got)
	}
}
