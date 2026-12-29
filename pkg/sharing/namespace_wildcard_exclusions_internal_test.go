// Copyright 2026 The Carvel Authors.
// SPDX-License-Identifier: Apache-2.0

package sharing

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func Test_enqueueDueToNamespaceChange_Update(t *testing.T) {
	namespace := func(labels, annotations map[string]string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: labels, Annotations: annotations}}
	}
	base := namespace(map[string]string{"team": "a"}, map[string]string{"project": "one"})

	tests := map[string]struct {
		updated  *corev1.Namespace
		enqueued int
	}{
		"nothing changed":      {base.DeepCopy(), 0},
		"label changed":        {namespace(map[string]string{"team": "b"}, base.Annotations), 1},
		"label removed":        {namespace(nil, base.Annotations), 1},
		"annotation changed":   {namespace(base.Labels, map[string]string{"project": "two"}), 1},
		"exclusion added":      {namespace(base.Labels, map[string]string{"project": "one", "secretgen.carvel.dev/excluded-from-wildcard-matching": ""}), 1},
		"other fields changed": {&corev1.Namespace{ObjectMeta: *base.ObjectMeta.DeepCopy(), Status: corev1.NamespaceStatus{Phase: corev1.NamespaceTerminating}}, 0},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer queue.ShutDown()

			enqueue := &enqueueDueToNamespaceChange{
				ToRequests: func(_ context.Context, ns client.Object) []reconcile.Request {
					return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: ns.GetName(), Name: "secret"}}}
				},
			}
			enqueue.Update(context.Background(), event.UpdateEvent{ObjectOld: base, ObjectNew: test.updated}, queue)

			require.Equal(t, test.enqueued, queue.Len())
		})
	}
}
