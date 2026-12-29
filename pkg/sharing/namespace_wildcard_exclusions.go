// Copyright 2024 The Carvel Authors.
// SPDX-License-Identifier: Apache-2.0

package sharing

import (
	"context"
	"maps"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// makeNamespaceWildcardExclusionCheck returns a function that uses reconciler-level tools (k8s client, logger, context) to
// check the presence of a namespace annotation that we mostly only care about in the inner workings of SecretExport.
func makeNamespaceWildcardExclusionCheck(ctx context.Context,
	kubernetesClient client.Client,
	log logr.Logger) NamespaceWildcardExclusionCheck {
	return func(nsName string) bool {
		query := types.NamespacedName{
			Name: nsName,
		}
		namespace := corev1.Namespace{}
		err := kubernetesClient.Get(ctx, query, &namespace)
		if err != nil {
			log.Error(err, "Called to check annotation on a namespace but couldn't find:", "namespace", nsName)
			return false
		}
		return nsHasExclusionAnnotation(namespace)
	}
}

func nsHasExclusionAnnotation(ns corev1.Namespace) bool {
	_, excluded := ns.Annotations["secretgen.carvel.dev/excluded-from-wildcard-matching"]
	return excluded
}

// enqueueDueToNamespaceChange is a custom handler that is optimized for tracking
// Namespace label and annotation change events. It tries to result in minimum number of
// Secret reconcile requests. Used in both SecretImport and Secret Reconcilers.
type enqueueDueToNamespaceChange struct {
	ToRequests handler.MapFunc
	Log        logr.Logger
}

// Create doesn't do anything
func (e *enqueueDueToNamespaceChange) Create(_ context.Context, _ event.CreateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

// Update queues the secrets in that namespace when its labels or annotations have changed, since they decide
// whether the namespace is excluded from wildcard matches and whether it matches dangerousToNamespacesSelector of a SecretExport
func (e *enqueueDueToNamespaceChange) Update(ctx context.Context, evt event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	typedNsOld, okOld := evt.ObjectOld.(*corev1.Namespace)
	typedNsNew, okNew := evt.ObjectNew.(*corev1.Namespace)
	if okOld && okNew && maps.Equal(typedNsOld.Labels, typedNsNew.Labels) && maps.Equal(typedNsOld.Annotations, typedNsNew.Annotations) {
		return // Skip when labels and annotations did not change
	}

	e.mapAndEnqueue(ctx, q, evt.ObjectNew)
}

// Delete doesn't do anything
func (e *enqueueDueToNamespaceChange) Delete(_ context.Context, _ event.DeleteEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

// Generic doesn't do anything
func (e *enqueueDueToNamespaceChange) Generic(_ context.Context, _ event.GenericEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (e *enqueueDueToNamespaceChange) mapAndEnqueue(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request], object client.Object) {
	for _, req := range e.ToRequests(ctx, object) {
		q.Add(req)
	}
}
