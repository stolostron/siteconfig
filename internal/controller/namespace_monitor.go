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

package controller

import (
	"context"
	stderrors "errors"
	"fmt"
	"os"
	"slices"
	"sync/atomic"

	"go.uber.org/zap"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8sretry "k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlbuilder "sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlruntime "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/stolostron/siteconfig/api/v1alpha1"
	"github.com/stolostron/siteconfig/internal/controller/retry"
	"github.com/stolostron/siteconfig/internal/controller/sharedmanifests"
)

// SharedResourcesNamespaceManagedByLabel identifies the shared-resources namespace as managed by the
// SiteConfig operator.
const SharedResourcesNamespaceManagedByLabel = sharedmanifests.SharedNamespaceManagedByLabel

// SharedResourcesNamespaceManagedByValue is the value for the managed-by label on the shared-resources
// namespace.
const SharedResourcesNamespaceManagedByValue = sharedmanifests.SharedNamespaceManagedByValue

const sharedNamespaceEnforceLabel = "pod-security.kubernetes.io/enforce"

const operatorNamespaceEnv = "POD_NAMESPACE"

var multiClusterEngineGVK = schema.GroupVersionKind{
	Group:   "multicluster.openshift.io",
	Version: "v1",
	Kind:    "MultiClusterEngine",
}

var mceManaged atomic.Bool

// SetMCEManaged records whether the MultiClusterEngine API is installed. It is set once at startup
// so the lifetime of the process uses a stable ownership mode even if the API disappears during
// uninstall.
func SetMCEManaged(managed bool) {
	mceManaged.Store(managed)
}

// DetectMCEManaged reports whether the MultiClusterEngine API is installed.
func DetectMCEManaged(mapper meta.RESTMapper) (bool, error) {
	if _, err := mapper.RESTMapping(multiClusterEngineGVK.GroupKind(), multiClusterEngineGVK.Version); err != nil {
		if meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to detect the MultiClusterEngine API: %w", err)
	}
	return true, nil
}

// ErrSharedResourcesNamespaceTerminating indicates the shared-resources namespace is being deleted.
// Callers should requeue rather than treat it as an API failure.
var ErrSharedResourcesNamespaceTerminating = stderrors.New("shared-resources namespace is terminating")

// ErrMultiClusterEngineNotFound indicates the MCE API is installed but no MultiClusterEngine CR
// exists, which happens while ACM/MCE uninstall removes it. The shared-resources namespace must not
// be recreated in that case; garbage collection removes it with its owner.
var ErrMultiClusterEngineNotFound = stderrors.New("MultiClusterEngine not found")

// ErrMultiClusterEngineTerminating indicates the MultiClusterEngine CR is being deleted. As with
// ErrMultiClusterEngineNotFound, the shared-resources namespace must not be recreated.
var ErrMultiClusterEngineTerminating = stderrors.New("MultiClusterEngine is terminating")

// ErrOperatorNamespaceNotFound indicates the namespace running the operator no longer exists, which
// happens while a full ACM/MCE uninstall is removing it. The shared-resources namespace must not be
// recreated in that case; garbage collection removes it with its owner.
var ErrOperatorNamespaceNotFound = stderrors.New("operator namespace not found")

// ErrOperatorNamespaceTerminating indicates the namespace running the operator is being deleted.
// As with ErrOperatorNamespaceNotFound, the shared-resources namespace must not be recreated.
var ErrOperatorNamespaceTerminating = stderrors.New("operator namespace is terminating")

// ErrSharedResourcesNamespaceNotManaged indicates an existing namespace with the shared-resources
// name is not owned by the SiteConfig operator and will not be adopted.
var ErrSharedResourcesNamespaceNotManaged = stderrors.New(
	"shared-resources namespace is not managed by the SiteConfig operator")

// ErrSharedResourcesNamespaceCreated signals that another actor created the namespace between our
// Get and Create calls. Callers should requeue rather than retry inline, so the workqueue's rate
// limiting bounds repeated Create attempts while the cache catches up.
var ErrSharedResourcesNamespaceCreated = stderrors.New("shared-resources namespace created concurrently")

// NamespaceMonitor keeps the shared-resources namespace present and labeled.
type NamespaceMonitor struct {
	client.Client
	Log    *zap.Logger
	Scheme *runtime.Scheme
}

//+kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=multicluster.openshift.io,resources=multiclusterengines,verbs=get;list;watch

// Reconcile ensures the shared-resources namespace exists, reconciles its operator-owned labels,
// and requeues while it is terminating. EnsureSharedResourcesNamespace also handles an
// AlreadyExists creation race.
func (r *NamespaceMonitor) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := r.Log.With(zap.String("name", req.Name))

	// Ignore unrelated namespaces.
	if req.Name != v1alpha1.SharedResourcesNamespace {
		return ctrl.Result{}, nil
	}

	log.Info("Start reconcile")
	defer log.Info("Completed reconcile")

	if err := EnsureSharedResourcesNamespace(ctx, r.Client); err != nil {
		switch {
		case stderrors.Is(err, ErrSharedResourcesNamespaceTerminating):
			log.Info("Shared-resources namespace is terminating, requeuing")
			return ctrl.Result{RequeueAfter: RequeueDelay}, nil
		case stderrors.Is(err, ErrMultiClusterEngineNotFound):
			log.Info("MultiClusterEngine is not available; waiting for its lifecycle event")
			return ctrl.Result{}, nil
		case stderrors.Is(err, ErrMultiClusterEngineTerminating),
			stderrors.Is(err, ErrOperatorNamespaceNotFound),
			stderrors.Is(err, ErrOperatorNamespaceTerminating):
			log.Info("Operator lifecycle resource is being removed; leaving the shared-resources namespace unchanged")
			return ctrl.Result{}, nil
		case stderrors.Is(err, ErrSharedResourcesNamespaceNotManaged):
			log.Info("Shared-resources namespace exists but is not managed by the SiteConfig operator; leaving it unchanged")
			return ctrl.Result{}, nil
		case stderrors.Is(err, ErrSharedResourcesNamespaceCreated):
			log.Info("Shared-resources namespace was created concurrently; requeuing")
			return ctrl.Result{}, err
		default:
			log.Error("Failed to ensure shared-resources namespace", zap.Error(err))
			return ctrl.Result{}, err
		}
	}

	return ctrl.Result{}, nil
}

// sharedNamespaceEventPredicate admits create, update, and delete events for the shared-resources
// namespace. Create is required so a namespace that is already terminating when the manager starts
// is observed and requeued until deletion; update catches a later transition to terminating.
// Reconcile reconciles labels on a healthy namespace and re-creates it when missing.
func sharedNamespaceEventPredicate() predicate.Predicate {
	isSharedNamespace := func(name string) bool {
		return name == v1alpha1.SharedResourcesNamespace
	}

	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return isSharedNamespace(e.Object.GetName()) },
		UpdateFunc:  func(e event.UpdateEvent) bool { return isSharedNamespace(e.ObjectNew.GetName()) },
		GenericFunc: func(e event.GenericEvent) bool { return false },
		DeleteFunc:  func(e event.DeleteEvent) bool { return isSharedNamespace(e.Object.GetName()) },
	}
}

// SetupWithManager configures the controller to watch the shared-resources namespace.
func (r *NamespaceMonitor) SetupWithManager(mgr ctrl.Manager) error {
	controllerBuilder := ctrl.NewControllerManagedBy(mgr).
		Named("NamespaceMonitor").
		For(&corev1.Namespace{}, ctrlbuilder.WithPredicates(sharedNamespaceEventPredicate())).
		WithOptions(ctrlruntime.Options{MaxConcurrentReconciles: 1})

	// The namespace may not exist yet when the manager starts, so a namespace-only
	// watch cannot trigger reconciliation when the MCE resource is created later.
	// Watch MCE lifecycle events as well so the shared namespace is created once
	// its owner becomes available and is not recreated during MCE deletion.
	if mceManaged.Load() {
		mce := &unstructured.Unstructured{}
		mce.SetAPIVersion(multiClusterEngineGVK.GroupVersion().String())
		mce.SetKind(multiClusterEngineGVK.Kind)
		controllerBuilder = controllerBuilder.Watches(
			mce, handler.EnqueueRequestsFromMapFunc(sharedNamespaceReconcileRequest),
		)
	}

	//nolint:wrapcheck
	return controllerBuilder.Complete(r)
}

func sharedNamespaceReconcileRequest(context.Context, client.Object) []reconcile.Request {
	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{Name: v1alpha1.SharedResourcesNamespace},
	}}
}

// EnsureSharedResourcesNamespace creates the shared-resources namespace when missing and reconciles
// its labels and lifecycle ownerReference. An existing namespace without the operator's managed-by
// marker is refused rather than adopted. Kubernetes garbage collection removes the namespace when
// its MCE or operator-namespace owner is deleted.
func EnsureSharedResourcesNamespace(ctx context.Context, c client.Client) error {
	err := retry.RetryOnConflictOrRetriable(k8sretry.DefaultBackoff, func() error {
		owner, err := namespaceOwner(ctx, c)
		if err != nil {
			return err
		}

		ns := &corev1.Namespace{}
		err = c.Get(ctx, types.NamespacedName{Name: v1alpha1.SharedResourcesNamespace}, ns)
		if err != nil {
			if !errors.IsNotFound(err) {
				return fmt.Errorf("failed to get namespace %s: %w", v1alpha1.SharedResourcesNamespace, err)
			}

			ns = &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: v1alpha1.SharedResourcesNamespace,
					Labels: map[string]string{
						SharedResourcesNamespaceManagedByLabel: SharedResourcesNamespaceManagedByValue,
						sharedNamespaceEnforceLabel:            "restricted",
					},
				},
			}
			if owner != nil {
				ns.OwnerReferences = []metav1.OwnerReference{*owner}
			}
			if err := c.Create(ctx, ns); err != nil {
				if errors.IsAlreadyExists(err) {
					// Another actor won the creation race. Re-read it after the retry loop
					// instead of fabricating a Kubernetes conflict.
					return ErrSharedResourcesNamespaceCreated
				}
				return fmt.Errorf("failed to create namespace %s: %w", v1alpha1.SharedResourcesNamespace, err)
			}
			return nil
		}

		if !ns.DeletionTimestamp.IsZero() {
			return fmt.Errorf("%w: %s", ErrSharedResourcesNamespaceTerminating, v1alpha1.SharedResourcesNamespace)
		}
		if ns.Labels[SharedResourcesNamespaceManagedByLabel] != SharedResourcesNamespaceManagedByValue {
			return fmt.Errorf("%w: %s", ErrSharedResourcesNamespaceNotManaged, v1alpha1.SharedResourcesNamespace)
		}

		patch := client.MergeFromWithOptions(ns.DeepCopy(), client.MergeFromWithOptimisticLock{})
		changed := false
		if ns.Labels[sharedNamespaceEnforceLabel] != "restricted" {
			ns.Labels[sharedNamespaceEnforceLabel] = "restricted"
			changed = true
		}
		owners := reconcileNamespaceOwners(ns.OwnerReferences, owner)
		if !ownerReferencesEqual(ns.OwnerReferences, owners) {
			ns.OwnerReferences = owners
			changed = true
		}
		if !changed {
			return nil
		}

		if err := c.Patch(ctx, ns, patch); err != nil {
			return fmt.Errorf("failed to patch namespace %s: %w", v1alpha1.SharedResourcesNamespace, err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to ensure shared-resources namespace: %w", err)
	}
	return nil
}

// namespaceOwner prefers the MultiClusterEngine CR, which ACM/MCE uninstall deletes on both the ACM
// and standalone MCE paths. When the MCE API is not installed (standalone/dev deployments), it falls
// back to the operator namespace.
func namespaceOwner(ctx context.Context, c client.Client) (*metav1.OwnerReference, error) {
	if mceManaged.Load() {
		return multiClusterEngineOwner(ctx, c)
	}
	return operatorNamespaceOwner(ctx, c)
}

// multiClusterEngineOwner returns an ownerReference to the MultiClusterEngine CR. An installed API
// with no CR means uninstall is in progress and returns ErrMultiClusterEngineNotFound so callers do
// not recreate the shared namespace.
func multiClusterEngineOwner(ctx context.Context, c client.Client) (*metav1.OwnerReference, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(multiClusterEngineGVK.GroupVersion().WithKind("MultiClusterEngineList"))
	if err := c.List(ctx, list); err != nil {
		return nil, fmt.Errorf("failed to list MultiClusterEngines: %w", err)
	}

	var selected *unstructured.Unstructured
	for i := range list.Items {
		item := &list.Items[i]
		if item.GetName() == "mce" {
			selected = item
			break
		}
		if selected == nil || item.GetName() < selected.GetName() {
			selected = item
		}
	}
	if selected == nil {
		return nil, ErrMultiClusterEngineNotFound
	}
	if !selected.GetDeletionTimestamp().IsZero() {
		return nil, fmt.Errorf("%w: %s", ErrMultiClusterEngineTerminating, selected.GetName())
	}

	return &metav1.OwnerReference{
		APIVersion: multiClusterEngineGVK.GroupVersion().String(),
		Kind:       multiClusterEngineGVK.Kind,
		Name:       selected.GetName(),
		UID:        selected.GetUID(),
	}, nil
}

// operatorNamespaceOwner returns an ownerReference to the namespace running the operator. Returning
// nil when POD_NAMESPACE is unset keeps out-of-cluster runs working; a missing or terminating
// operator namespace is reported so callers do not recreate the shared namespace during uninstall.
func operatorNamespaceOwner(ctx context.Context, c client.Client) (*metav1.OwnerReference, error) {
	name := os.Getenv(operatorNamespaceEnv)
	if name == "" {
		return nil, nil
	}

	ns := &corev1.Namespace{}
	if err := c.Get(ctx, types.NamespacedName{Name: name}, ns); err != nil {
		if errors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: %s", ErrOperatorNamespaceNotFound, name)
		}
		return nil, fmt.Errorf("failed to get operator namespace %s: %w", name, err)
	}
	if !ns.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("%w: %s", ErrOperatorNamespaceTerminating, name)
	}

	return &metav1.OwnerReference{
		APIVersion: "v1",
		Kind:       "Namespace",
		Name:       ns.Name,
		UID:        ns.UID,
	}, nil
}

// reconcileNamespaceOwners replaces stale SiteConfig lifecycle owners while preserving any
// unrelated owner references. This matters when moving an existing namespace from the operator
// namespace owner to the MCE resource owner: either owner could otherwise trigger garbage
// collection independently.
func reconcileNamespaceOwners(
	existing []metav1.OwnerReference, desired *metav1.OwnerReference,
) []metav1.OwnerReference {
	owners := make([]metav1.OwnerReference, 0, len(existing)+1)
	for _, owner := range existing {
		isMCEOwner := owner.APIVersion == multiClusterEngineGVK.GroupVersion().String() &&
			owner.Kind == multiClusterEngineGVK.Kind
		isOperatorNamespaceOwner := owner.APIVersion == "v1" && owner.Kind == "Namespace" &&
			owner.Name == os.Getenv(operatorNamespaceEnv)
		if isMCEOwner || isOperatorNamespaceOwner {
			continue
		}
		owners = append(owners, owner)
	}
	if desired != nil {
		owners = append(owners, *desired)
	}
	return owners
}

func ownerReferencesEqual(left, right []metav1.OwnerReference) bool {
	return slices.Equal(left, right)
}
