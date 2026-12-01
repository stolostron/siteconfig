/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
*/

package clusterinstance

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/stolostron/siteconfig/api/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	doesNotExist = "does-not-exist"
)

var _ = Describe("Validate", func() {
	var (
		c          client.Client
		ctx        = context.Background()
		testParams = &TestParams{
			BmcCredentialsName:  "bmh-secret",
			ClusterName:         "test-cluster",
			ClusterNamespace:    "test-cluster",
			ClusterImageSetName: "testimage:foobar",
			ExtraManifestName:   "extra-manifest",
			ClusterTemplateRef:  "cluster-template-ref",
			NodeTemplateRef:     "node-template-ref",
			PullSecret:          "pull-secret",
		}
		clusterInstance *v1alpha1.ClusterInstance
	)

	BeforeEach(func() {
		c = fakeclient.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithStatusSubresource(&v1alpha1.ClusterInstance{}).
			Build()

		SetupTestResources(ctx, c, testParams)
		clusterInstance = testParams.GenerateSNOClusterInstance()
	})

	AfterEach(func() {
		TeardownTestResources(ctx, c, testParams)
	})

	It("successfully validates a well-defined ClusterInstance", func() {
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())

		err := Validate(ctx, c, clusterInstance)
		Expect(err).ToNot(HaveOccurred())
	})

	It("successfully validates a well-defined ClusterInstance with a BMC credential defined in a separate Node namespace", func() {

		bmcCredential := GetMockBmcSecret("node1-bmc", "foobar")
		Expect(c.Create(ctx, bmcCredential)).To(Succeed())

		clusterInstance.Spec.Nodes[0].BmcCredentialsName = v1alpha1.BmcCredentialsName{Name: bmcCredential.Name}
		clusterInstance.Spec.Nodes[0].HostRef = &v1alpha1.HostRef{Name: "node1", Namespace: bmcCredential.Namespace}
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())

		Expect(Validate(ctx, c, clusterInstance)).To(Succeed())
	})

	It("fails validation when cluster name is not defined", func() {
		clusterInstance.Spec.ClusterName = ""
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())

		err := Validate(ctx, c, clusterInstance)
		Expect(err).To(MatchError(ContainSubstring("missing cluster name")))
	})

	It("fails validation when clusterImageSetName reference is not defined", func() {
		clusterInstance.Spec.ClusterImageSetNameRef = ""
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())

		err := Validate(ctx, c, clusterInstance)
		Expect(err).To(MatchError(ContainSubstring("clusterImageSetNameRef cannot be empty")))
	})

	It("fails validation when clusterImageSet resource does not exist", func() {
		clusterInstance.Spec.ClusterImageSetNameRef = doesNotExist
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())

		err := Validate(ctx, c, clusterInstance)
		Expect(err.Error()).To(ContainSubstring("encountered error validating ClusterImageSetNameRef"))
	})

	It("fails validation when cluster-level template refs are not defined", func() {
		clusterInstance.Spec.TemplateRefs = []v1alpha1.TemplateRef{}
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())

		err := Validate(ctx, c, clusterInstance)
		Expect(err.Error()).To(ContainSubstring("missing cluster-level TemplateRefs"))
	})

	It("fails validation due to missing pull secret", func() {
		clusterInstance.Spec.PullSecretRef = corev1.LocalObjectReference{Name: doesNotExist}
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())

		err := Validate(ctx, c, clusterInstance)
		Expect(err).To(MatchError(ContainSubstring("failed to validate Pull Secret")))
	})

	It("fails validation due to invalid cluster-level installConfigOverrides JSON-formatted strings", func() {
		clusterInstance.Spec.InstallConfigOverrides = "foobar"
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())
		err := Validate(ctx, c, clusterInstance)
		Expect(err).To(MatchError(ContainSubstring("installConfigOverrides is not a valid JSON-formatted string")))
	})

	It("fails validation due to invalid cluster-level ignitionConfigOverride JSON-formatted strings", func() {
		clusterInstance.Spec.IgnitionConfigOverride = "{foo:bar}"
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())
		err := Validate(ctx, c, clusterInstance)
		Expect(err).To(MatchError(ContainSubstring("cluster-level ignitionConfigOverride is not a valid JSON-formatted string")))
	})

	It("rejects shared references with a mismatching cluster name", func() {
		clusterInstance.Spec.ClusterName = "other"
		clusterInstance.Spec.ExtraManifestsRefs = []v1alpha1.ExtraManifestReference{{Name: "shared", Namespace: v1alpha1.SharedResourcesNamespace}}
		Expect(Validate(ctx, c, clusterInstance)).To(MatchError(ContainSubstring("spec.clusterName")))
	})

	It("rejects a local reference that is a managed shared copy", func() {
		clusterInstance.UID = "ci-uid"
		local := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name:      "local-managed",
			Namespace: clusterInstance.Namespace,
			Labels:    map[string]string{v1alpha1.ManagedCopyLabel: v1alpha1.ManagedCopyLabelValue},
			Annotations: map[string]string{
				v1alpha1.SourceNamespaceAnnotation: v1alpha1.SharedResourcesNamespace,
			},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(
				clusterInstance, v1alpha1.GroupVersion.WithKind(v1alpha1.ClusterInstanceKind))},
		}}
		Expect(c.Create(ctx, local)).To(Succeed())
		clusterInstance.Spec.ExtraManifestsRefs = []v1alpha1.ExtraManifestReference{{Name: local.Name}}
		Expect(Validate(ctx, c, clusterInstance)).To(MatchError(ContainSubstring("local extra-manifest")))
	})

	It("rejects a shared reference whose local name is a user-created ConfigMap", func() {
		source := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name:      "shared-collision",
			Namespace: v1alpha1.SharedResourcesNamespace,
		}}
		Expect(c.Create(ctx, source)).To(Succeed())
		userCM := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name:      source.Name,
			Namespace: clusterInstance.Namespace,
		}}
		Expect(c.Create(ctx, userCM)).To(Succeed())
		clusterInstance.Spec.ExtraManifestsRefs = []v1alpha1.ExtraManifestReference{
			{Name: source.Name, Namespace: v1alpha1.SharedResourcesNamespace}}
		Expect(Validate(ctx, c, clusterInstance)).To(MatchError(ContainSubstring("name collision")))
	})

	It("rejects a shared reference when the shared namespace is not operator-managed", func() {
		source := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name:      "shared-untrusted",
			Namespace: v1alpha1.SharedResourcesNamespace,
		}}
		Expect(c.Create(ctx, source)).To(Succeed())
		Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: v1alpha1.SharedResourcesNamespace,
		}})).To(Succeed())
		clusterInstance.Spec.ExtraManifestsRefs = []v1alpha1.ExtraManifestReference{
			{Name: source.Name, Namespace: v1alpha1.SharedResourcesNamespace}}
		Expect(Validate(ctx, c, clusterInstance)).To(MatchError(ContainSubstring("not managed")))
	})

	It("accepts an ownerless managed copy awaiting adoption", func() {
		source := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name:      "shared-adoptable",
			Namespace: v1alpha1.SharedResourcesNamespace,
		}}
		Expect(c.Create(ctx, source)).To(Succeed())
		Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name:   v1alpha1.SharedResourcesNamespace,
			Labels: map[string]string{"app.kubernetes.io/managed-by": "siteconfig-operator"},
		}})).To(Succeed())
		adoptable := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name:      source.Name,
			Namespace: clusterInstance.Namespace,
			Labels:    map[string]string{v1alpha1.ManagedCopyLabel: v1alpha1.ManagedCopyLabelValue},
		}}
		Expect(c.Create(ctx, adoptable)).To(Succeed())
		clusterInstance.Spec.ExtraManifestsRefs = []v1alpha1.ExtraManifestReference{
			{Name: source.Name, Namespace: v1alpha1.SharedResourcesNamespace}}
		Expect(Validate(ctx, c, clusterInstance)).To(Succeed())
	})

	It("fails validation when an ExtraManifest reference does not exist", func() {
		clusterInstance.Spec.ExtraManifestsRefs = []v1alpha1.ExtraManifestReference{{Name: doesNotExist}}
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())
		err := Validate(ctx, c, clusterInstance)
		Expect(err).To(MatchError(ContainSubstring("failed to retrieve ExtraManifest")))
	})

	It("fails validation when node-level template refs are not defined", func() {
		clusterInstance.Spec.Nodes[0].TemplateRefs = []v1alpha1.TemplateRef{}
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())

		err := Validate(ctx, c, clusterInstance)
		Expect(err).To(MatchError(ContainSubstring("missing node-level template refs")))
	})

	It("fails validation when a node-level template ref does not exist", func() {
		clusterInstance.Spec.Nodes[0].TemplateRefs = []v1alpha1.TemplateRef{
			{Name: doesNotExist, Namespace: testParams.ClusterName}}
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())

		err := Validate(ctx, c, clusterInstance)
		Expect(err).To(MatchError(ContainSubstring("failed to validate node-level TemplateRef")))
	})

	It("fails validation due to missing BMC credential secret", func() {
		clusterInstance.Spec.Nodes[0].BmcCredentialsName = v1alpha1.BmcCredentialsName{Name: doesNotExist}
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())

		err := Validate(ctx, c, clusterInstance)
		Expect(err).To(MatchError(ContainSubstring("failed to validate BMC credentials")))
	})

	It("fails validation due to missing BMC credential secret in referenced Node namespace", func() {
		clusterInstance.Spec.Nodes[0].BmcCredentialsName = v1alpha1.BmcCredentialsName{Name: doesNotExist}
		clusterInstance.Spec.Nodes[0].HostRef = &v1alpha1.HostRef{Name: "node1", Namespace: "foobar"}
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())

		err := Validate(ctx, c, clusterInstance)
		Expect(err).To(MatchError(ContainSubstring("failed to validate BMC credentials")))
	})

	It("fails validation due to invalid node-level installerArgs JSON-formatted strings", func() {
		clusterInstance.Spec.Nodes[0].InstallerArgs = "{foo:bar}"
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())

		err := Validate(ctx, c, clusterInstance)
		Expect(err).To(MatchError(ContainSubstring("installerArgs is not a valid JSON-formatted string")))
	})

	It("fails validation due to invalid node-level ignitionConfigOverride JSON-formatted strings", func() {
		clusterInstance.Spec.Nodes[0].IgnitionConfigOverride = "{foo:bar}"
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())
		err := Validate(ctx, c, clusterInstance)

		Expect(err).To(MatchError(ContainSubstring("ignitionConfigOverride is not a valid JSON-formatted string")))
	})

	It("fails validation when no control-plane agents are configured", func() {
		clusterInstance.Spec.Nodes[0].Role = "worker"
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())

		err := Validate(ctx, c, clusterInstance)
		Expect(err).To(MatchError(ContainSubstring("at least 1 control-plane agent is required")))
	})

	It("fails validation when more than 1 ControlPlane agent is defined for SNO-based cluster-type", func() {
		clusterInstance.Spec.Nodes = []v1alpha1.NodeSpec{
			{
				Role:               "master",
				BmcAddress:         "192.0.2.1",
				BmcCredentialsName: v1alpha1.BmcCredentialsName{Name: testParams.BmcCredentialsName},
				TemplateRefs: []v1alpha1.TemplateRef{
					{Name: testParams.NodeTemplateRef, Namespace: testParams.ClusterName}}},
			{
				Role:               "master",
				BmcAddress:         "192.0.2.2",
				BmcCredentialsName: v1alpha1.BmcCredentialsName{Name: testParams.BmcCredentialsName},
				TemplateRefs: []v1alpha1.TemplateRef{
					{Name: testParams.NodeTemplateRef, Namespace: testParams.ClusterName}}}}
		Expect(c.Create(ctx, clusterInstance)).To(Succeed())

		err := Validate(ctx, c, clusterInstance)
		Expect(err.Error()).To(ContainSubstring("single node OpenShift cluster-type must have exactly 1 control-plane agent"))
	})
})
