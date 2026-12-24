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
	"errors"
	"slices"

	bmo "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
	"github.com/stolostron/siteconfig/internal/controller/deletion"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("Rendered manifest lifecycle", func() {
	var (
		ctx        = context.Background()
		log        = zap.NewNop()
		c          client.WithWatch
		r          *ClusterInstanceReconciler
		cluster    *v1alpha1.ClusterInstance
		templates  *corev1.ConfigMap
		operations []string
		missingCRD bool
		rejectHost bool
	)
	missingKind := func() error {
		return &meta.NoKindMatchError{
			GroupKind:        schema.GroupKind{Group: "metal3.io", Kind: "BareMetalHost"},
			SearchedVersions: []string{"v1alpha1"},
		}
	}
	BeforeEach(func() {
		operations = nil
		missingCRD, rejectHost = false, false
		c = interceptor.NewClient(createSSAMockClient().(client.WithWatch), interceptor.Funcs{
			Create: func(ctx context.Context, base client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				options := (&client.CreateOptions{}).ApplyOptions(opts)
				if len(options.DryRun) > 0 {
					operations = append(operations, "validate:"+obj.GetObjectKind().GroupVersionKind().Kind+"/"+obj.GetName())
				}
				return base.Create(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, base client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if patch.Type() == types.ApplyPatchType {
					options := &client.PatchOptions{}
					for _, opt := range opts {
						opt.ApplyToPatch(options)
					}
					kind := obj.GetObjectKind().GroupVersionKind().Kind
					identity := kind + "/" + obj.GetName()
					if len(options.DryRun) > 0 {
						operations = append(operations, "validate:"+identity)
						if kind == "BareMetalHost" && rejectHost {
							return errors.New("simulated BareMetalHost admission rejection")
						}
						return nil
					}
					operations = append(operations, "apply:"+identity)
				}
				return base.Patch(ctx, obj, patch, opts...)
			},
			Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if missingCRD && obj.GetObjectKind().GroupVersionKind().Kind == "BareMetalHost" {
					operations = append(operations, "lookup:BareMetalHost/"+key.Name)
					return missingKind()
				}
				return base.Get(ctx, key, obj, opts...)
			},
			Delete: func(ctx context.Context, base client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				operations = append(operations, "delete:"+obj.GetName())
				return base.Delete(ctx, obj, opts...)
			},
		})
		r = &ClusterInstanceReconciler{Client: c, Log: log, TmplEngine: ci.NewTemplateEngine(),
			DeletionHandler: &deletion.DeletionHandler{Client: c, Logger: log}}
		cluster = &v1alpha1.ClusterInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:       TestClusterInstanceName,
				Namespace:  TestClusterInstanceNamespace,
				UID:        "test-cluster-uid",
				Finalizers: []string{clusterInstanceFinalizer},
			},
			Spec: v1alpha1.ClusterInstanceSpec{ClusterName: TestClusterInstanceName, ClusterImageSetNameRef: "release",
				TemplateRefs: []v1alpha1.TemplateRef{{Name: "cluster-templates", Namespace: TestClusterInstanceNamespace}},
				Nodes: []v1alpha1.NodeSpec{{HostName: "host", Role: "master",
					TemplateRefs: []v1alpha1.TemplateRef{{Name: "node-templates", Namespace: TestClusterInstanceNamespace}}}},
			},
		}
		templates = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cluster-templates", Namespace: cluster.Namespace},
			Data: map[string]string{}}
		nodeTemplates := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "node-templates", Namespace: cluster.Namespace},
			Data: map[string]string{"BareMetalHost": `apiVersion: metal3.io/v1alpha1
kind: BareMetalHost
metadata:
  name: "{{ .SpecialVars.CurrentNode.HostName }}"
  namespace: "{{ .Spec.ClusterName }}"
  annotations:
    siteconfig.open-cluster-management.io/sync-wave: "1"
spec:
  online: false
`}}
		Expect(c.Create(ctx, ci.GetMockClusterImageSet("release", "image"))).To(Succeed())
		Expect(c.Create(ctx, templates)).To(Succeed())
		Expect(c.Create(ctx, nodeTemplates)).To(Succeed())
		Expect(c.Create(ctx, cluster)).To(Succeed())
	})

	DescribeTable("validates the remaining manifests after a validation failure and applies on retry",
		func(absent bool, hostOperation string) {
			templates.Data["settings"] = `apiVersion: v1
kind: ConfigMap
metadata:
  name: settings
  namespace: "{{ .Spec.ClusterName }}"
  annotations:
    siteconfig.open-cluster-management.io/sync-wave: "2"
`
			Expect(c.Update(ctx, templates)).To(Succeed())
			missingCRD, rejectHost = absent, !absent

			ok, err := r.handleRenderTemplates(ctx, log, cluster)
			Expect(err).To(HaveOccurred())
			Expect(ok).To(BeFalse())
			Expect(operations).To(Equal([]string{hostOperation, "validate:ConfigMap/settings"}),
				"the later manifest must still be validated and neither resource applied")
			hostKey := client.ObjectKey{Name: "host", Namespace: cluster.Namespace}
			settingsKey := client.ObjectKey{Name: "settings", Namespace: cluster.Namespace}
			Expect(apierrors.IsNotFound(c.Get(ctx, hostKey, &bmo.BareMetalHost{}))).To(BeTrue())
			Expect(apierrors.IsNotFound(c.Get(ctx, settingsKey, &corev1.ConfigMap{}))).To(BeTrue())

			Expect(c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
			condition := meta.FindStatusCondition(cluster.Status.Conditions, string(v1alpha1.RenderedTemplatesValidated))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(string(v1alpha1.Failed)))
			Expect(cluster.Status.ManifestsRendered).To(HaveLen(2))
			hostIndex := slices.IndexFunc(cluster.Status.ManifestsRendered, func(manifest v1alpha1.ManifestReference) bool {
				return manifest.Kind == "BareMetalHost" && manifest.Name == "host"
			})
			Expect(hostIndex).To(BeNumerically(">=", 0))
			hostManifest := cluster.Status.ManifestsRendered[hostIndex]
			Expect(hostManifest.Status).To(Equal(v1alpha1.ManifestRenderedFailure))
			Expect(hostManifest.Message).NotTo(BeEmpty())

			missingCRD, rejectHost = false, false
			operations = nil
			ok, err = r.handleRenderTemplates(ctx, log, cluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
			Expect(operations).To(Equal([]string{"validate:BareMetalHost/host", "validate:ConfigMap/settings",
				"apply:BareMetalHost/host", "apply:ConfigMap/settings"}))
			Expect(meta.IsStatusConditionTrue(cluster.Status.Conditions, string(v1alpha1.RenderedTemplatesValidated))).To(BeTrue())
			Expect(c.Get(ctx, hostKey, &bmo.BareMetalHost{})).To(Succeed())
			Expect(c.Get(ctx, settingsKey, &corev1.ConfigMap{})).To(Succeed())
		},
		Entry("missing BareMetalHost CRD", true, "lookup:BareMetalHost/host"),
		Entry("BareMetalHost admission rejects the dry-run apply", false, "validate:BareMetalHost/host"),
	)

	It("retains the finalizer on a missing-kind error and completes cleanup when the CRD is available", func() {
		missingCRD = true
		ok, err := r.handleRenderTemplates(ctx, log, cluster)
		Expect(err).To(HaveOccurred())
		Expect(meta.IsNoMatchError(err)).To(BeTrue())
		Expect(ok).To(BeFalse())
		// A missing API fails the initial read before a dry-run write.
		Expect(operations).To(Equal([]string{"lookup:BareMetalHost/host"}))
		Expect(c.Delete(ctx, cluster)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
		Expect(cluster.Status.ManifestsRendered).To(HaveLen(1))
		Expect(cluster.Status.ManifestsRendered[0].Status).To(Equal(v1alpha1.ManifestRenderedFailure))
		_, err = r.handleFinalizer(ctx, log, cluster)
		Expect(err).To(HaveOccurred())
		Expect(meta.IsNoMatchError(err)).To(BeTrue())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
		Expect(cluster.Finalizers).To(ContainElement(clusterInstanceFinalizer))
		Expect(cluster.Status.ManifestsRendered).To(HaveLen(1))
		Expect(cluster.Status.ManifestsRendered[0].Kind).To(Equal("BareMetalHost"))
		Expect(cluster.Status.ManifestsRendered[0].Status).To(Equal(v1alpha1.ManifestDeletionFailure))
		missingCRD = false
		_, err = r.handleFinalizer(ctx, log, cluster)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))).To(BeTrue())
	})

	It("prunes explicit candidates before dry-run validation", func() {
		templates.Data["prune"] = `apiVersion: v1
kind: ConfigMap
metadata:
  name: old-config
  namespace: "{{ .Spec.ClusterName }}"
  annotations:
    siteconfig.open-cluster-management.io/sync-wave: "0"
`
		Expect(c.Update(ctx, templates)).To(Succeed())
		cluster.Spec.PruneManifests = []v1alpha1.ResourceRef{{APIVersion: "v1", Kind: "ConfigMap"}}
		Expect(c.Update(ctx, cluster)).To(Succeed())
		candidate := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "old-config", Namespace: cluster.Namespace,
			Labels: map[string]string{ci.OwnedByLabel: ci.GenerateOwnedByLabelValue(cluster.Namespace, cluster.Name)}}}
		Expect(c.Create(ctx, candidate)).To(Succeed())
		cluster.Status.ManifestsRendered = []v1alpha1.ManifestReference{{APIGroup: ptr.To("v1"), Kind: "ConfigMap",
			Name: candidate.Name, Namespace: candidate.Namespace, Status: v1alpha1.ManifestRenderedSuccess}}
		Expect(c.Status().Update(ctx, cluster)).To(Succeed())
		missingCRD = true
		ok, err := r.handleRenderTemplates(ctx, log, cluster)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse())
		Expect(operations).To(Equal([]string{"delete:old-config"}))
		ok, err = r.handleRenderTemplates(ctx, log, cluster)
		Expect(err).To(HaveOccurred())
		Expect(meta.IsNoMatchError(err)).To(BeTrue())
		Expect(ok).To(BeFalse())
		Expect(operations).To(Equal([]string{"delete:old-config", "lookup:BareMetalHost/host"}))
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(candidate), candidate))).To(BeTrue())
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Name: "host", Namespace: cluster.Namespace},
			&bmo.BareMetalHost{}))).To(BeTrue(), "failed validation must not apply the host")
	})
})
