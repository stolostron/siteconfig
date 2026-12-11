//go:build envtest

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
	"fmt"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
)

func (f *bareMetalHostOnlineEnvtestFixture) restoredInstance(
	t *testing.T, desired *unstructured.Unstructured,
) *v1alpha1.ClusterInstance {
	t.Helper()
	name := desired.GetName()
	instance := &v1alpha1.ClusterInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: f.cluster.Namespace, Finalizers: []string{clusterInstanceFinalizer},
			Labels:      map[string]string{veleroRestoreNameLabel: "recovery"},
			Annotations: map[string]string{veleroRestoreStatusAnnotation: "true"},
		},
		Spec: v1alpha1.ClusterInstanceSpec{
			ClusterName: name, BaseDomain: "example.com", ClusterType: v1alpha1.ClusterTypeSNO,
			ClusterImageSetNameRef: "unused", PullSecretRef: corev1.LocalObjectReference{Name: "pull-secret"},
			TemplateRefs: []v1alpha1.TemplateRef{{Name: "cluster-template", Namespace: f.cluster.Namespace}},
			Nodes: []v1alpha1.NodeSpec{{
				HostName: name, Role: "master", BmcAddress: "redfish+https://192.0.2.1/redfish/v1/Systems/1",
				BmcCredentialsName: v1alpha1.BmcCredentialsName{Name: "bmc-credentials"},
				BootMACAddress:     "02:00:00:00:00:01",
				TemplateRefs:       []v1alpha1.TemplateRef{{Name: "node-template", Namespace: f.cluster.Namespace}},
			}},
		},
	}
	createBareMetalHostOnlineEnvtestResource(t, f.c, instance)
	desired.SetLabels(map[string]string{ci.OwnedByLabel: ci.GenerateOwnedByLabelValue(instance.Namespace, name)})
	return instance
}

func TestBareMetalHostOnlineEnvtestDelayedRestoreStatus(t *testing.T) {
	f := newBareMetalHostOnlineEnvtestFixture(t)
	for _, initial := range []bool{false, true} {
		for _, adoptFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("initial-%t-adopt-before-status-%t", initial, adoptFirst), func(t *testing.T) {
				g := NewWithT(t)
				desired := f.host(initial)
				instance := f.restoredInstance(t, desired)
				original := instance.DeepCopy()
				original.UID = types.UID("old-uid")
				original.Labels = nil
				original.Status.Reinstall = &v1alpha1.ReinstallStatus{ObservedGeneration: "host-install"}
				_, err := f.r.applyRenderedObject(f.ctx, f.c, f.log, original, *desired, false)
				g.Expect(err).ToNot(HaveOccurred(), "establish the surviving host before restore")
				f.power(t, desired, !initial)
				restored := &ClusterInstanceReconciler{Client: f.c, APIReader: f.c, Log: f.log}
				_, err = restored.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(instance)})
				g.Expect(err).ToNot(HaveOccurred(), "acknowledge restore before its status is written")
				g.Expect(f.c.Get(f.ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed())
				g.Expect(instance.Annotations).To(HaveKeyWithValue(veleroRestoreHandledAnnotation, "recovery"))
				if adoptFirst {
					_, err = restored.applyRenderedObject(f.ctx, f.c, f.log, instance, *desired, false)
					g.Expect(err).ToNot(HaveOccurred(), "adopt the host while restored status is still absent")
					f.assertOnline(t, desired, !initial)
				}
				instance.Status.Reinstall = &v1alpha1.ReinstallStatus{ObservedGeneration: "backup-install"}
				g.Expect(f.c.Status().Update(f.ctx, instance)).To(Succeed(), "Velero writes restored status separately")
				for _, note := range []string{"late-status", "after-restart"} {
					desired.SetAnnotations(map[string]string{"example.com/note": note})
					restarted := &ClusterInstanceReconciler{Client: f.c, APIReader: f.c}
					_, err = restarted.applyRenderedObject(f.ctx, f.c, f.log, instance, *desired, false)
					g.Expect(err).ToNot(HaveOccurred(), "late restored status must not authorize power initialization")
					f.assertOnline(t, desired, !initial)
					g.Expect(f.read(t, desired).GetAnnotations()).To(HaveKeyWithValue("example.com/note", note),
						"preserving power must still allow metadata updates")
				}
			})
		}
	}
}

func TestBareMetalHostOnlineEnvtestCopiedRestoreBaseline(t *testing.T) {
	f := newBareMetalHostOnlineEnvtestFixture(t)
	for _, initial := range []bool{false, true} {
		t.Run(fmt.Sprintf("initial-%t", initial), func(t *testing.T) {
			g := NewWithT(t)
			desired := f.host(initial)
			instance := f.restoredInstance(t, desired)
			instance.Annotations[veleroRestoreHandledAnnotation] = "recovery"
			instance.Annotations[bmhOnlineRestoreBaselineAnnotation] = "old-uid:backup-install"
			g.Expect(f.c.Update(f.ctx, instance)).To(Succeed(), "copy previously handled metadata using the same restore name")
			instance.Status.Reinstall = &v1alpha1.ReinstallStatus{ObservedGeneration: "backup-install"}
			g.Expect(f.c.Status().Update(f.ctx, instance)).To(Succeed())
			original := instance.DeepCopy()
			original.UID = types.UID("old-uid")
			original.Labels = nil
			_, err := f.r.applyRenderedObject(f.ctx, f.c, f.log, original, *desired, false)
			g.Expect(err).ToNot(HaveOccurred(), "establish the host's old association")
			f.power(t, desired, !initial)
			_, err = f.r.ensureBareMetalHostOnlineRestoreBaseline(f.ctx, instance)
			g.Expect(err).ToNot(HaveOccurred(), "validate copied baseline before any reinstall can run")
			g.Expect(f.c.Get(f.ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed())
			_, err = f.r.applyRenderedObject(f.ctx, f.c, f.log, instance, *desired, false)
			g.Expect(err).ToNot(HaveOccurred(), "adopt surviving power under the recreated ClusterInstance")
			f.assertOnline(t, desired, !initial)
			g.Expect(instance.Annotations[bmhOnlineRestoreBaselineAnnotation]).To(Equal(
				string(instance.UID)+":backup-install"), "a copied UID must not be accepted as the new restore baseline")
		})
	}
}
