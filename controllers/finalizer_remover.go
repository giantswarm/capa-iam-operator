package controllers

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// FinalizerPrefix is the prefix of every finalizer that earlier versions of
// this operator put on objects, e.g.
// `capa-iam-operator.finalizers.giantswarm.io/control-plane`.
const FinalizerPrefix = "capa-iam-operator.finalizers.giantswarm.io/"

const (
	listPageSize = 500
	// maxPatchAttempts bounds how often we retry removing the finalizers of
	// one object when another controller changes it at the same time.
	maxPatchAttempts = 5
)

var (
	capaInfrastructure   = schema.GroupVersion{Group: "infrastructure.cluster.x-k8s.io", Version: "v1beta2"}
	karpenterMachinePool = schema.GroupVersion{Group: "infrastructure.cluster.x-k8s.io", Version: "v1alpha1"}
	capaControlPlane     = schema.GroupVersion{Group: "controlplane.cluster.x-k8s.io", Version: "v1beta2"}
)

// FinalizedKinds are all kinds earlier versions of this operator added
// finalizers to.
var FinalizedKinds = []schema.GroupVersionKind{
	capaInfrastructure.WithKind("AWSCluster"),
	capaInfrastructure.WithKind("AWSMachineTemplate"),
	capaInfrastructure.WithKind("AWSMachinePool"),
	karpenterMachinePool.WithKind("KarpenterMachinePool"),
	capaControlPlane.WithKind("AWSManagedControlPlane"),
	corev1.SchemeGroupVersion.WithKind("ConfigMap"),
}

// FinalizerRemover removes the finalizers of this operator from all objects,
// whether they are being deleted or not. It no longer manages IAM roles: the
// roles are managed by Crossplane since release v34, and the operator deleted
// its own roles for releases from v35 on. Once no object carries one of its
// finalizers any more, the operator can be uninstalled safely.
type FinalizerRemover struct {
	// Client is used to patch objects.
	Client client.Client
	// Reader is used to list and get objects. It should read from the API
	// server directly, not from a cache, so that a sweep sees every object.
	Reader client.Reader
	// Interval is the time between two sweeps.
	Interval time.Duration
	// Kinds are the kinds to sweep. Kinds the API server does not serve are
	// skipped.
	Kinds []schema.GroupVersionKind
}

// Start sweeps once and then every Interval until ctx is cancelled. It
// implements manager.Runnable, so the manager only runs it on the leader.
func (r *FinalizerRemover) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("finalizer-remover")
	ctx = log.IntoContext(ctx, logger)

	ticker := time.NewTicker(r.Interval)
	defer ticker.Stop()
	for {
		removed, remaining, err := r.Sweep(ctx)
		if err != nil {
			logger.Error(err, "sweep failed", "removed", removed, "remaining", remaining)
		} else {
			logger.Info("sweep finished", "removed", removed, "remaining", remaining)
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Sweep removes this operator's finalizers from every object of r.Kinds. It
// returns how many objects it cleaned up and how many objects still carry one
// of the finalizers because removing it failed.
func (r *FinalizerRemover) Sweep(ctx context.Context) (removed, remaining int, err error) {
	logger := log.FromContext(ctx)
	var errs []error

	for _, gvk := range r.Kinds {
		objects, err := r.listWithFinalizer(ctx, gvk)
		if isNotServed(err) {
			logger.V(1).Info("kind not served, skipping", "kind", gvk.String())
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("listing %s: %w", gvk.Kind, err))
			continue
		}

		for i := range objects {
			obj := &objects[i]
			l := logger.WithValues("kind", gvk.Kind, "namespace", obj.Namespace, "name", obj.Name)
			if err := r.removeFinalizers(ctx, obj); err != nil {
				l.Error(err, "failed to remove finalizers")
				errs = append(errs, fmt.Errorf("%s %s/%s: %w", gvk.Kind, obj.Namespace, obj.Name, err))
				remaining++
				continue
			}
			l.Info("removed finalizers")
			removed++
		}
	}

	if len(errs) > 0 {
		return removed, remaining, fmt.Errorf("%d errors, first: %w", len(errs), errs[0])
	}
	return removed, remaining, nil
}

// listWithFinalizer lists the metadata of all objects of gvk in all
// namespaces and returns those carrying one of this operator's finalizers.
func (r *FinalizerRemover) listWithFinalizer(ctx context.Context, gvk schema.GroupVersionKind) ([]metav1.PartialObjectMetadata, error) {
	var result []metav1.PartialObjectMetadata

	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	opts := []client.ListOption{client.Limit(listPageSize)}
	for {
		if err := r.Reader.List(ctx, list, opts...); err != nil {
			return nil, err
		}
		for _, item := range list.Items {
			if hasOwnFinalizer(item.Finalizers) {
				item.SetGroupVersionKind(gvk)
				result = append(result, item)
			}
		}
		if list.Continue == "" {
			return result, nil
		}
		opts = []client.ListOption{client.Limit(listPageSize), client.Continue(list.Continue)}
	}
}

// removeFinalizers removes all of this operator's finalizers from obj. The
// merge patch carries the object's resourceVersion: a merge patch replaces the
// whole finalizers list, and without the resourceVersion a patch built from an
// outdated object could add back finalizers other controllers have removed.
// With it, the API server rejects an outdated patch with 409 Conflict, and we
// read the object again and retry.
func (r *FinalizerRemover) removeFinalizers(ctx context.Context, obj *metav1.PartialObjectMetadata) error {
	gvk := obj.GroupVersionKind()

	for attempt := 1; ; attempt++ {
		if !hasOwnFinalizer(obj.Finalizers) {
			return nil
		}

		original := obj.DeepCopy()
		obj.Finalizers = withoutOwnFinalizers(obj.Finalizers)
		err := r.Client.Patch(ctx, obj, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
		if err == nil || k8serrors.IsNotFound(err) {
			return nil
		}

		// 409 Conflict: the object changed since we read it. 422 Invalid:
		// "no new finalizers can be added if the object is being deleted",
		// returned when another controller removed its own finalizer from an
		// object that is being deleted after we read it. In both cases our
		// copy is outdated.
		if !k8serrors.IsConflict(err) && !k8serrors.IsInvalid(err) {
			return err
		}
		if attempt >= maxPatchAttempts {
			return fmt.Errorf("giving up after %d attempts: %w", attempt, err)
		}

		fresh := &metav1.PartialObjectMetadata{}
		fresh.SetGroupVersionKind(gvk)
		if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(obj), fresh); err != nil {
			return client.IgnoreNotFound(err)
		}
		fresh.SetGroupVersionKind(gvk)
		obj = fresh
	}
}

func hasOwnFinalizer(finalizers []string) bool {
	for _, f := range finalizers {
		if strings.HasPrefix(f, FinalizerPrefix) {
			return true
		}
	}
	return false
}

func withoutOwnFinalizers(finalizers []string) []string {
	result := make([]string, 0, len(finalizers))
	for _, f := range finalizers {
		if !strings.HasPrefix(f, FinalizerPrefix) {
			result = append(result, f)
		}
	}
	return result
}

// isNotServed returns whether err says that the API server does not serve the
// requested kind, e.g. because its CRD is not installed.
func isNotServed(err error) bool {
	return meta.IsNoMatchError(err) || k8serrors.IsNotFound(err)
}
