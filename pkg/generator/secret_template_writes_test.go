// Copyright 2026 The Carvel Authors.
// SPDX-License-Identifier: Apache-2.0

package generator_test

import (
	"context"
	"testing"
	"time"

	sgv1alpha1 "carvel.dev/secretgen-controller/pkg/apis/secretgen/v1alpha1"
	sg2v1alpha1 "carvel.dev/secretgen-controller/pkg/apis/secretgen2/v1alpha1"
	"carvel.dev/secretgen-controller/pkg/client2/clientset/versioned/scheme"
	"carvel.dev/secretgen-controller/pkg/generator"
	"carvel.dev/secretgen-controller/pkg/tracker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeClient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

// writeCounter counts write requests the reconciler sends to the API server.
type writeCounter struct {
	creates, updates, statusUpdates int
}

func (w *writeCounter) funcs() interceptor.Funcs {
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			w.creates++
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			w.updates++
			return c.Update(ctx, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if subResourceName == "status" {
				w.statusUpdates++
			}
			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
	}
}

func newCountingReconciler(t *testing.T, loader generator.ClientLoader, opts []generator.SecretTemplateReconcilerOpt, objects ...client.Object) (*generator.SecretTemplateReconciler, client.Client, *writeCounter) {
	t.Helper()
	require.NoError(t, sg2v1alpha1.AddToScheme(scheme.Scheme))
	require.NoError(t, corev1.AddToScheme(scheme.Scheme))
	counter := &writeCounter{}
	k8sClient := fakeClient.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(objects...).
		WithStatusSubresource(&sg2v1alpha1.SecretTemplate{}).
		WithInterceptorFuncs(counter.funcs()).
		Build()
	if loader == nil {
		loader = &fakeClientLoader{client: k8sClient}
	}
	return generator.NewSecretTemplateReconciler(k8sClient, loader, tracker.NewTracker(), zap.New(zap.UseDevMode(true)), opts...), k8sClient, counter
}

// steadyStateTemplate returns a SecretTemplate whose status already records a
// successful reconcile, as it would after the first reconcile on a cluster.
func steadyStateTemplate(serviceAccount string) *sg2v1alpha1.SecretTemplate {
	return &sg2v1alpha1.SecretTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "secretTemplate",
			Namespace:  "test",
			Generation: 1,
		},
		Spec: sg2v1alpha1.SecretTemplateSpec{
			InputResources: []sg2v1alpha1.InputResource{{
				Name: "creds",
				Ref:  sg2v1alpha1.InputResourceRef{APIVersion: "v1", Kind: "Secret", Name: "creds"},
			}},
			JSONPathTemplate: &sg2v1alpha1.JSONPathTemplate{
				Data:       map[string]string{"key1": "$( .creds.data.inputKey1 )"},
				StringData: map[string]string{"key2": "$( .creds.metadata.name )"},
				Metadata: sg2v1alpha1.SecretTemplateMetadata{
					Labels: map[string]string{"app": "demo"},
				},
			},
			ServiceAccountName: serviceAccount,
		},
		Status: sg2v1alpha1.SecretTemplateStatus{
			Secret: corev1.LocalObjectReference{Name: "secretTemplate"},
			GenericStatus: sgv1alpha1.GenericStatus{
				ObservedGeneration:  1,
				Conditions:          []sgv1alpha1.Condition{{Type: sgv1alpha1.ReconcileSucceeded, Status: corev1.ConditionTrue}},
				FriendlyDescription: "Reconcile succeeded",
			},
		},
	}
}

// generatedSecretAsStored returns the generated Secret the way the API server
// stores it: stringData merged into data and the empty type defaulted to Opaque.
func generatedSecretAsStored() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "secretTemplate",
			Namespace:       "test",
			Labels:          map[string]string{"app": "demo"},
			OwnerReferences: []metav1.OwnerReference{secretTemplateOwnerRef("secretTemplate")},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			"key1": []byte("value1"),
			"key2": []byte("creds"),
		},
	}
}

func Test_SecretTemplate_SteadyStateSendsNoWrites(t *testing.T) {
	for _, sa := range []string{"service-account-client", ""} {
		t.Run("serviceAccountName="+sa, func(t *testing.T) {
			template := steadyStateTemplate(sa)
			recon, _, writes := newCountingReconciler(t, nil, nil,
				template, secret("creds", map[string]string{"inputKey1": "value1"}), generatedSecretAsStored())

			// Several resync periods of an idle cluster.
			for i := 0; i < 5; i++ {
				_, err := reconcileObject(t, recon, template)
				require.NoError(t, err)
			}

			assert.Equal(t, 0, writes.creates, "unexpected Secret create")
			assert.Equal(t, 0, writes.updates, "an unchanged Secret must not be updated")
			assert.Equal(t, 0, writes.statusUpdates, "an unchanged SecretTemplate status must not be updated")
		})
	}
}

func Test_SecretTemplate_ChangedInputStillUpdatesSecret(t *testing.T) {
	template := steadyStateTemplate("service-account-client")
	recon, k8sClient, writes := newCountingReconciler(t, nil, nil,
		template, secret("creds", map[string]string{"inputKey1": "value2"}), generatedSecretAsStored())

	_, err := reconcileObject(t, recon, template)
	require.NoError(t, err)

	assert.Equal(t, 1, writes.updates, "a changed input must update the Secret")
	assert.Equal(t, 0, writes.statusUpdates, "status did not change")

	var got corev1.Secret
	require.NoError(t, k8sClient.Get(context.Background(), namespacedNameFor(template), &got))
	assert.Equal(t, []byte("value2"), got.Data["key1"])
}

func Test_SecretTemplate_ChangedStatusIsWritten(t *testing.T) {
	template := steadyStateTemplate("service-account-client")
	template.Generation = 2 // spec changed since the last reconcile
	recon, k8sClient, writes := newCountingReconciler(t, nil, nil,
		template, secret("creds", map[string]string{"inputKey1": "value1"}), generatedSecretAsStored())

	_, err := reconcileObject(t, recon, template)
	require.NoError(t, err)
	assert.Equal(t, 1, writes.statusUpdates)

	var got sg2v1alpha1.SecretTemplate
	require.NoError(t, k8sClient.Get(context.Background(), namespacedNameFor(template), &got))
	assert.Equal(t, int64(2), got.Status.ObservedGeneration)
}

func Test_SecretTemplate_SyncPeriod(t *testing.T) {
	tests := []struct {
		name string
		opts []generator.SecretTemplateReconcilerOpt
		want time.Duration
	}{
		{name: "default", want: 30 * time.Second},
		{name: "configured", opts: []generator.SecretTemplateReconcilerOpt{generator.WithSyncPeriod(5 * time.Minute)}, want: 5 * time.Minute},
		{name: "non-positive keeps default", opts: []generator.SecretTemplateReconcilerOpt{generator.WithSyncPeriod(0)}, want: 30 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			template := steadyStateTemplate("service-account-client")
			recon, _, _ := newCountingReconciler(t, nil, tc.opts,
				template, secret("creds", map[string]string{"inputKey1": "value1"}), generatedSecretAsStored())

			res, err := reconcileObject(t, recon, template)
			require.NoError(t, err)
			assert.Equal(t, tc.want, res.RequeueAfter)
		})
	}
}

// invalidatingClientLoader hands out a client for a ServiceAccount and records
// token invalidations, like generator.ServiceAccountLoader does.
type invalidatingClientLoader struct {
	client      client.Client
	invalidated []string
}

func (l *invalidatingClientLoader) Client(_ context.Context, _, _ string) (client.Client, error) {
	return l.client, nil
}

func (l *invalidatingClientLoader) InvalidateToken(saName, saNamespace string) {
	l.invalidated = append(l.invalidated, saNamespace+"/"+saName)
}

func Test_SecretTemplate_RejectedTokenIsInvalidated(t *testing.T) {
	tests := []struct {
		name            string
		getErr          error
		wantInvalidated []string
	}{
		{
			name:            "401 drops the cached token",
			getErr:          apierrors.NewUnauthorized("token has been invalidated"),
			wantInvalidated: []string{"test/service-account-client"},
		},
		{
			name:   "403 keeps the token",
			getErr: apierrors.NewForbidden(corev1.Resource("secrets"), "creds", nil),
		},
		{
			name:   "404 keeps the token",
			getErr: apierrors.NewNotFound(corev1.Resource("secrets"), "creds"),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			saClient := fakeClient.NewClientBuilder().WithScheme(scheme.Scheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return tc.getErr
				},
			}).Build()
			loader := &invalidatingClientLoader{client: saClient}
			template := steadyStateTemplate("service-account-client")
			recon, _, _ := newCountingReconciler(t, loader, nil, template)

			_, err := reconcileObject(t, recon, template)
			require.Error(t, err)
			assert.Equal(t, tc.wantInvalidated, loader.invalidated)
		})
	}
}
