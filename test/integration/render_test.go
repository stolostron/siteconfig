//go:build integration

/*
Copyright 2026.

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

package integration

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	bmhv1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	. "github.com/onsi/gomega"
	aiv1beta1 "github.com/openshift/assisted-service/api/v1beta1"
	hivev1 "github.com/openshift/hive/apis/hive/v1"
	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrlruntimezap "sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	"github.com/stolostron/siteconfig/internal/controller"
	ci "github.com/stolostron/siteconfig/internal/controller/clusterinstance"
	"github.com/stolostron/siteconfig/internal/controller/configuration"
	"github.com/stolostron/siteconfig/internal/controller/deletion"
	"github.com/stolostron/siteconfig/internal/controller/reinstall"
	aitemplates "github.com/stolostron/siteconfig/internal/templates/assisted-installer"
	hcptemplates "github.com/stolostron/siteconfig/internal/templates/hosted-cluster"
	ibitemplates "github.com/stolostron/siteconfig/internal/templates/image-based-installer"
)

const (
	renderOperatorNamespace = "siteconfig-operator"
	renderReleaseImage      = "quay.io/openshift-release-dev/ocp-release:4.16.0-x86_64"
	// The Makefile generates these CRDs from the vendored API types.
	renderCRDDirEnv = "RENDER_CRD_DIR"
	// Set to rewrite the expected files with what the operator rendered.
	renderUpdateEnv = "UPDATE_GOLDEN"
)

// TestRenderedManifests reconciles each sample ClusterInstance with the real controller
// and compares the objects stored by the API server with the files in testdata/render/golden.
func TestRenderedManifests(t *testing.T) {
	testdata := filepath.Join("testdata", "render")
	samples := filepath.Join("..", "..", "config", "samples")

	cfg, c := startRenderCluster(t)
	cached, running := startRenderManager(t, cfg, c.Scheme())

	for _, tc := range []struct{ name, path string }{
		{"ai-sno", filepath.Join(samples, "assisted-installer", "example-sno.yaml")},
		{"ai-3node", filepath.Join(samples, "assisted-installer", "example-3node.yaml")},
		{"ai-standard", filepath.Join(samples, "assisted-installer", "example-standard.yaml")},
		{"ai-2node-with-arbiter", filepath.Join(samples, "assisted-installer", "example-2node-with-arbiter.yaml")},
		{"ibi-sno", filepath.Join(samples, "image-based-installer", "example-sno.yaml")},
		{"hosted-cluster", filepath.Join(testdata, "hosted-cluster.yaml")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx, cancel := context.WithTimeout(running, time.Minute)
			defer cancel()

			data, err := os.ReadFile(tc.path)
			g.Expect(err).To(Succeed())
			instance := &v1alpha1.ClusterInstance{}
			g.Expect(yaml.UnmarshalStrict(data, instance)).To(Succeed(), "decode %s", tc.path)
			createRenderPrerequisites(ctx, g, c, cached, instance)
			// Typed decoding would hide values the API server rejects, such as unquoted boolean labels.
			raw := &unstructured.Unstructured{}
			g.Expect(yaml.Unmarshal(data, &raw.Object)).To(Succeed())
			g.Expect(c.Create(ctx, raw)).To(Succeed(), "create ClusterInstance from %s", tc.path)

			describe := func() string { return renderConditions(instance) }
			g.Eventually(ctx, func(g Gomega) {
				g.Expect(c.Get(ctx, client.ObjectKeyFromObject(instance), instance)).To(Succeed())
				g.Expect(instance.Generation).NotTo(BeZero())
				g.Expect(instance.Status.ObservedGeneration).To(Equal(instance.Generation))
			}, 30*time.Second, 100*time.Millisecond).Should(Succeed(), describe)

			g.Expect(instance.Status.ManifestsRendered).NotTo(BeEmpty(), "no manifests rendered")
			var docs []map[string]any
			for _, ref := range instance.Status.ManifestsRendered {
				g.Expect(ref.Status).To(Equal(v1alpha1.ManifestRenderedSuccess), "manifest %s/%s", ref.Kind, ref.Name)
				obj := &unstructured.Unstructured{}
				obj.SetAPIVersion(*ref.APIGroup)
				obj.SetKind(ref.Kind)
				key := client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}
				g.Expect(c.Get(ctx, key, obj)).To(Succeed(), "read rendered %s %s", ref.Kind, key)
				for _, field := range []string{"uid", "resourceVersion", "creationTimestamp", "generation", "managedFields"} {
					unstructured.RemoveNestedField(obj.Object, "metadata", field)
				}
				docs = append(docs, obj.Object)
			}
			sort.Slice(docs, func(i, j int) bool { return renderSortKey(docs[i]) < renderSortKey(docs[j]) })

			var rendered bytes.Buffer
			for _, doc := range docs {
				out, err := yaml.Marshal(doc)
				g.Expect(err).To(Succeed())
				rendered.WriteString("---\n")
				rendered.Write(out)
			}
			// The BareMetalHost records the UID of the ClusterInstance that initialized it.
			got := bytes.ReplaceAll(rendered.Bytes(), []byte(instance.UID), []byte("<clusterinstance-uid>"))
			compareRenderGolden(t, filepath.Join(testdata, "golden", tc.name+".yaml"), got)
		})
	}
}

// startRenderCluster starts an API server with the CRDs and the operator's template ConfigMaps.
func startRenderCluster(t *testing.T) (*rest.Config, client.Client) {
	t.Helper()
	g := NewWithT(t)
	repo := filepath.Join("..", "..")

	generated := os.Getenv(renderCRDDirEnv)
	g.Expect(generated).NotTo(BeEmpty(), "%s is not set; run make test-integration", renderCRDDirEnv)
	crds := []string{
		filepath.Join(repo, "config", "crd", "bases"),
		filepath.Join("testdata", "render", "crds"),
		filepath.Join(repo, "vendor", "open-cluster-management.io", "api", "cluster", "v1",
			"0000_00_clusters.open-cluster-management.io_managedclusters.crd.yaml"),
	}
	for _, name := range []string{
		"hive.openshift.io_clusterdeployments",
		"hive.openshift.io_clusterimagesets",
		"extensions.hive.openshift.io_agentclusterinstalls",
		"agent-install.openshift.io_infraenvs",
		"agent-install.openshift.io_nmstateconfigs",
		"metal3.io_baremetalhosts",
		"metal3.io_hostnetworkattachments",
	} {
		crds = append(crds, filepath.Join(generated, name+".yaml"))
	}

	env := &envtest.Environment{
		UseExistingCluster:    new(false),
		CRDDirectoryPaths:     crds,
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	t.Cleanup(func() { g.Expect(env.Stop()).To(Succeed(), "stop envtest control plane") })
	g.Expect(err).To(Succeed(), "start envtest and install the CRDs")

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme, v1alpha1.AddToScheme, hivev1.AddToScheme,
		aiv1beta1.AddToScheme, clusterv1.Install, bmhv1alpha1.AddToScheme,
	} {
		g.Expect(add(scheme)).To(Succeed())
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	g.Expect(err).To(Succeed(), "create envtest API client")

	setupCtx, cancelSetup := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancelSetup)
	g.Expect(c.Create(setupCtx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: renderOperatorNamespace},
	})).To(Succeed())
	for name, data := range map[string]map[string]string{
		aitemplates.ClusterLevelInstallTemplates:  aitemplates.GetClusterTemplates(),
		aitemplates.NodeLevelInstallTemplates:     aitemplates.GetNodeTemplates(),
		ibitemplates.ClusterLevelInstallTemplates: ibitemplates.GetClusterTemplates(),
		ibitemplates.NodeLevelInstallTemplates:    ibitemplates.GetNodeTemplates(),
		hcptemplates.ClusterLevelInstallTemplates: hcptemplates.GetClusterTemplates(),
		hcptemplates.NodeLevelInstallTemplates:    hcptemplates.GetNodeTemplates(),
	} {
		g.Expect(c.Create(setupCtx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: renderOperatorNamespace},
			Immutable:  new(true),
			Data:       data,
		})).To(Succeed(), "create template ConfigMap %s", name)
	}
	return cfg, c
}

// startRenderManager runs only the ClusterInstance controller, with the handlers cmd/main.go gives it.
// It returns the client that reads from the manager's cache and a context that ends when the manager stops.
func startRenderManager(
	t *testing.T, cfg *rest.Config, scheme *runtime.Scheme,
) (client.Client, context.Context) {
	t.Helper()
	g := NewWithT(t)
	t.Setenv("POD_NAMESPACE", renderOperatorNamespace)

	ctrl.SetLogger(ctrlruntimezap.New(ctrlruntimezap.Level(zap.WarnLevel)))
	log := zap.Must(zap.NewDevelopment(zap.IncreaseLevel(zap.WarnLevel)))

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		// Lets go test -count=N start the controller again in the same process.
		Controller: config.Controller{SkipNameValidation: new(true)},
	})
	g.Expect(err).To(Succeed(), "create manager")
	configStore, err := configuration.NewConfigurationStore(configuration.NewDefaultConfiguration())
	g.Expect(err).To(Succeed())
	deletionHandler := &deletion.DeletionHandler{Client: mgr.GetClient(), Logger: log}
	g.Expect((&controller.ClusterInstanceReconciler{
		Client:          mgr.GetClient(),
		APIReader:       mgr.GetAPIReader(),
		Scheme:          mgr.GetScheme(),
		Log:             log,
		TmplEngine:      ci.NewTemplateEngine(),
		ConfigStore:     configStore,
		DeletionHandler: deletionHandler,
		ReinstallHandler: &reinstall.ReinstallHandler{
			Client:             mgr.GetClient(),
			Logger:             log,
			ConfigStore:        configStore,
			DeletionHandler:    deletionHandler,
			SpokeClientFactory: &reinstall.DefaultSpokeClientFactory{},
		},
	}).SetupWithManager(mgr)).To(Succeed(), "set up the ClusterInstance controller")

	ctx, cancel := context.WithCancel(context.Background())
	running, stop := context.WithCancel(ctx)
	stopped := make(chan error, 1)
	go func() {
		defer stop()
		stopped <- mgr.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		g.Expect(<-stopped).To(Succeed(), "stop manager")
	})
	syncCtx, cancelSync := context.WithTimeout(running, 30*time.Second)
	defer cancelSync()
	g.Expect(mgr.GetCache().WaitForCacheSync(syncCtx)).To(BeTrue(), "start the manager and sync its cache")
	return mgr.GetClient(), running
}

// createRenderPrerequisites creates the objects ClusterInstance validation looks up and waits until
// the manager's cache has them, so the first reconcile does not fail validation.
func createRenderPrerequisites(
	ctx context.Context, g Gomega, c, cached client.Client, instance *v1alpha1.ClusterInstance,
) {
	namespace := instance.Namespace
	objects := []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}},
		&hivev1.ClusterImageSet{
			ObjectMeta: metav1.ObjectMeta{Name: instance.Spec.ClusterImageSetNameRef},
			Spec:       hivev1.ClusterImageSetSpec{ReleaseImage: renderReleaseImage},
		},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: instance.Spec.PullSecretRef.Name, Namespace: namespace}},
	}
	for _, ref := range instance.Spec.ExtraManifestsRefs {
		objects = append(objects, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: ref.Name, Namespace: namespace}})
	}
	for _, node := range instance.Spec.Nodes {
		objects = append(objects, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: node.BmcCredentialsName.Name, Namespace: namespace},
		})
	}
	for _, object := range objects {
		key := client.ObjectKeyFromObject(object)
		g.Expect(client.IgnoreAlreadyExists(c.Create(ctx, object))).To(Succeed(), "create %T %s", object, key)
		g.Eventually(ctx, func() error { return cached.Get(ctx, key, object) }, 30*time.Second, 20*time.Millisecond).
			Should(Succeed(), "%T %s in the manager cache", object, key)
	}
}

func renderConditions(instance *v1alpha1.ClusterInstance) string {
	var b strings.Builder
	for _, cond := range instance.Status.Conditions {
		fmt.Fprintf(&b, "\n%s=%s (%s): %s", cond.Type, cond.Status, cond.Reason, cond.Message)
	}
	return "ClusterInstance conditions:" + b.String()
}

func renderSortKey(doc map[string]any) string {
	obj := unstructured.Unstructured{Object: doc}
	return strings.Join([]string{obj.GetAPIVersion(), obj.GetKind(), obj.GetNamespace(), obj.GetName()}, "\x00")
}

func compareRenderGolden(t *testing.T, path string, got []byte) {
	t.Helper()
	g := NewWithT(t)
	if os.Getenv(renderUpdateEnv) == "1" {
		g.Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
		g.Expect(os.WriteFile(path, got, 0o644)).To(Succeed())
		return
	}
	want, err := os.ReadFile(path)
	g.Expect(err).To(Succeed(), "read expected manifests; create them with %s=1 make test-integration", renderUpdateEnv)
	assert.Equal(t, string(want), string(got),
		"rendered manifests changed. If this is intended, run %s=1 make test-integration", renderUpdateEnv)
}
