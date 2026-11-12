//go:build integration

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
	"testing"

	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
)

func TestRenderedResourceIntegration(t *testing.T) {
	g := NewWithT(t)
	cfg := startIntegrationEnv(t)
	c, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	g.Expect(err).NotTo(HaveOccurred())
	ctx := context.Background()
	log := zap.NewNop()
	g.Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "restoration-test"}})).To(Succeed())
	instance := &v1alpha1.ClusterInstance{ObjectMeta: metav1.ObjectMeta{
		Name: "cluster", Namespace: "restoration-test", UID: types.UID("ci-uid"),
	}}
	t.Run("dry-run does not create resources", func(t *testing.T) {
		g := NewWithT(t)
		desired := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]interface{}{"name": "dry-run", "namespace": instance.Namespace},
		}}
		_, err := applyRenderedObject(ctx, client.NewDryRunClient(c), log, instance, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(desired), desired)).To(HaveOccurred())
	})
	t.Run("create-only preserves SSA field removal", func(t *testing.T) {
		g := NewWithT(t)
		desired := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]interface{}{"name": "created", "namespace": instance.Namespace},
			"data":     map[string]interface{}{"key": "value"},
		}}
		_, err := applyRenderedObject(ctx, c, log, instance, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		delete(desired.Object, "data")
		_, err = applyRenderedObject(ctx, c, log, instance, *desired)
		g.Expect(err).NotTo(HaveOccurred())
		live := desired.DeepCopy()
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(live), live)).To(Succeed())
		g.Expect(live.Object).NotTo(HaveKey("data"))
		g.Expect(ci.GetOwner(live)).To(Equal("restoration-test_cluster"))
	})
}

// startIntegrationEnv starts a local API server with the given CRDs and stops it
// when the test ends. An explicit advertise address lets the API server start in
// network namespaces without a default route, such as some CI containers.
func startIntegrationEnv(t *testing.T, crds ...*apiextensionsv1.CustomResourceDefinition) *rest.Config {
	t.Helper()
	g := NewWithT(t)
	env := &envtest.Environment{CRDs: crds}
	env.ControlPlane.GetAPIServer().Configure().Set("advertise-address", "127.0.0.1")
	cfg, err := env.Start()
	g.Expect(err).NotTo(HaveOccurred())
	t.Cleanup(func() { g.Expect(env.Stop()).To(Succeed()) })
	return cfg
}
