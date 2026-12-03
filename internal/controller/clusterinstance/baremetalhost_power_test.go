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
	"errors"
	"testing"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/stolostron/siteconfig/api/v1alpha1"
)

func restoredPowerInstance() *v1alpha1.ClusterInstance {
	return &v1alpha1.ClusterInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster", Namespace: "test", UID: "restored-uid", ResourceVersion: "1",
			Labels:      map[string]string{VeleroRestoreNameLabel: "recovery"},
			Annotations: map[string]string{VeleroRestoreHandledAnnotation: "recovery"},
		},
		Spec: v1alpha1.ClusterInstanceSpec{Reinstall: &v1alpha1.ReinstallSpec{Generation: "next:install"}},
	}
}

func TestBareMetalHostReinstallLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name       string
		checkpoint string
		mutate     func(*v1alpha1.ClusterInstance)
		expected   string
	}{
		{name: "missing checkpoint"},
		{name: "foreign object", checkpoint: "old-uid:recovery:install"},
		{name: "foreign restore", checkpoint: "restored-uid:old-recovery:install"},
		{name: "missing generation", checkpoint: "restored-uid:recovery:"},
		{name: "opaque generation", checkpoint: "restored-uid:recovery:next:install", expected: "restored-uid:next:install"},
		{
			name: "missing UID", checkpoint: "restored-uid:recovery:install",
			mutate: func(c *v1alpha1.ClusterInstance) { c.UID = "" },
		},
		{
			name: "missing restore label", checkpoint: "restored-uid:recovery:install",
			mutate: func(c *v1alpha1.ClusterInstance) { c.Labels = nil },
		},
		{
			name: "unacknowledged restore", checkpoint: "restored-uid:recovery:install",
			mutate: func(c *v1alpha1.ClusterInstance) {
				c.Annotations[VeleroRestoreHandledAnnotation] = "old-restore"
			},
		},
		{
			name: "late restored status", checkpoint: "restored-uid:recovery:next:install",
			mutate: func(c *v1alpha1.ClusterInstance) {
				c.Status.Reinstall = &v1alpha1.ReinstallStatus{ObservedGeneration: "backup-install"}
			},
			expected: "restored-uid:next:install",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			instance := restoredPowerInstance()
			instance.Annotations[BareMetalHostReinstallAnnotation] = tc.checkpoint
			if tc.mutate != nil {
				tc.mutate(instance)
			}
			g.Expect(BareMetalHostReinstallLifecycle(instance)).To(Equal(tc.expected),
				"only the actual reinstall for this restored object may authorize another power initialization")
		})
	}
}

func TestRecordBareMetalHostReinstall(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mutate         func(*v1alpha1.ClusterInstance)
		patchError     error
		expectedWrites int
		expectedError  string
	}{
		{name: "records completed preparation", expectedWrites: 1},
		{name: "idempotent", mutate: func(c *v1alpha1.ClusterInstance) {
			c.Annotations[BareMetalHostReinstallAnnotation] = "restored-uid:recovery:next:install"
		}},
		{name: "ordinary install", mutate: func(c *v1alpha1.ClusterInstance) { c.Labels = nil }},
		{
			name:   "restore not acknowledged",
			mutate: func(c *v1alpha1.ClusterInstance) { delete(c.Annotations, VeleroRestoreHandledAnnotation) },
		},
		{
			name: "missing reinstall", expectedError: "without a reinstall generation",
			mutate: func(c *v1alpha1.ClusterInstance) { c.Spec.Reinstall = nil },
		},
		{
			name: "missing generation", expectedError: "without a reinstall generation",
			mutate: func(c *v1alpha1.ClusterInstance) { c.Spec.Reinstall.Generation = "" },
		},
		{
			name: "patch failure", patchError: errors.New("API unavailable"),
			expectedWrites: 1, expectedError: "failed to record post-restore reinstall",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := context.Background()
			instance := restoredPowerInstance()
			if tc.mutate != nil {
				tc.mutate(instance)
			}
			scheme := runtime.NewScheme()
			g.Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())
			writes := 0
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, base client.WithWatch, object client.Object,
					patch client.Patch, opts ...client.PatchOption,
				) error {
					writes++
					data, err := patch.Data(object)
					g.Expect(err).ToNot(HaveOccurred())
					g.Expect(string(data)).To(ContainSubstring(`"resourceVersion":"1"`),
						"a concurrent restore or spec update must invalidate the checkpoint")
					if tc.patchError != nil {
						return tc.patchError
					}
					return base.Patch(ctx, object, patch, opts...)
				},
			}).Build()
			err := RecordBareMetalHostReinstall(ctx, c, instance)
			if tc.expectedError != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.expectedError)))
				if tc.patchError != nil {
					g.Expect(errors.Is(err, tc.patchError)).To(BeTrue())
					g.Expect(instance.Annotations).ToNot(HaveKey(BareMetalHostReinstallAnnotation),
						"failed persistence must not leave an in-memory authorization for retry")
				}
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
			g.Expect(writes).To(Equal(tc.expectedWrites))
			if writes != 0 && err == nil {
				actual := &v1alpha1.ClusterInstance{}
				g.Expect(c.Get(ctx, client.ObjectKeyFromObject(instance), actual)).To(Succeed())
				g.Expect(BareMetalHostReinstallLifecycle(actual)).To(Equal("restored-uid:next:install"),
					"the authorization must survive a controller restart")
				g.Expect(RecordBareMetalHostReinstall(ctx, c, instance)).To(Succeed())
				g.Expect(writes).To(Equal(1), "retrying a completed checkpoint must not issue another metadata write")
			}
		})
	}
}
