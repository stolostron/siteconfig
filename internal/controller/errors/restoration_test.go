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

func TestRestorationErrors(t *testing.T) {
	conflict := NewRestorationConflictError("resource", "changed field")
	transient := apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, "resource", fmt.Errorf("race"))
	for _, tt := range []struct {
		name                        string
		err                         error
		restoration, conflict, only bool
	}{
		{name: "nil"},
		{name: "ordinary", err: fmt.Errorf("other")},
		{name: "unrelated aggregate", err: utilerrors.NewAggregate([]error{fmt.Errorf("other")})},
		{name: "field conflict", err: WrapRestorationError(conflict), restoration: true, conflict: true, only: true},
		{name: "API conflict", err: WrapRestorationError(transient), restoration: true, only: true},
		{name: "restoration-only aggregate", err: fmt.Errorf("cleanup: %w", utilerrors.NewAggregate([]error{
			WrapRestorationError(transient), fmt.Errorf("restore: %w", WrapRestorationError(transient)),
		})), restoration: true, only: true},
		{name: "mixed aggregate", err: utilerrors.NewAggregate([]error{
			WrapRestorationError(transient), fmt.Errorf("forbidden"),
		}), restoration: true},
		{name: "wrapped aggregate", err: fmt.Errorf("cleanup: %w", utilerrors.NewAggregate([]error{
			fmt.Errorf("other"), fmt.Errorf("restore: %w", WrapRestorationError(conflict)),
		})), restoration: true, conflict: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsRestorationError(tt.err); got != tt.restoration {
				t.Errorf("restoration = %t, want %t", got, tt.restoration)
			}
			if got := IsRestorationConflictError(tt.err); got != tt.conflict {
				t.Errorf("conflict = %t, want %t", got, tt.conflict)
			}
			if got := IsOnlyRestorationError(tt.err); got != tt.only {
				t.Errorf("only restoration = %t, want %t", got, tt.only)
			}
		})
	}
	if WrapRestorationError(nil) != nil {
		t.Fatal("wrapping nil must return nil")
	}
	if !apierrors.IsConflict(WrapRestorationError(transient)) {
		t.Fatal("lost underlying API conflict")
	}
	if got := WrapRestorationError(conflict).Error(); got != conflict.Error() {
		t.Fatalf("lost error detail: %s", got)
	}
}
