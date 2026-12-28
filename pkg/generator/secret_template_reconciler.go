// Copyright 2024 The Carvel Authors.
// SPDX-License-Identifier: Apache-2.0

package generator

import (
	"context"
	"encoding/base64"
	"fmt"
	"time"

	sgv1alpha1 "carvel.dev/secretgen-controller/pkg/apis/secretgen/v1alpha1"
	sg2v1alpha1 "carvel.dev/secretgen-controller/pkg/apis/secretgen2/v1alpha1"
	"carvel.dev/secretgen-controller/pkg/client2/clientset/versioned/scheme"
	"carvel.dev/secretgen-controller/pkg/reconciler"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// DefaultSecretTemplateSyncPeriod is how often a SecretTemplate that reads
// its inputs with a ServiceAccount is reconciled when no sync period is set.
const DefaultSecretTemplateSyncPeriod = 30 * time.Second

// ClientLoader allows Kubernetes Clients to be loaded from a Service Account.
type ClientLoader interface {
	Client(ctx context.Context, saName, saNamespace string) (client.Client, error)
}

// Tracker allows a tracking resource to track multiple other resources
type Tracker interface {
	Track(tracking types.NamespacedName, tracked ...types.NamespacedName)
	UntrackAll(tracking types.NamespacedName)
	GetTracking(tracked types.NamespacedName) []types.NamespacedName
}

// tokenInvalidator is implemented by ClientLoaders that cache ServiceAccount tokens.
type tokenInvalidator interface {
	InvalidateToken(saName, saNamespace string)
}

// SecretTemplateReconciler watches for SecretTemplate Resources and generates a new secret from a set of input resources.
type SecretTemplateReconciler struct {
	client        client.Client
	saLoader      ClientLoader
	secretTracker Tracker
	log           logr.Logger
	syncPeriod    time.Duration
}

// SecretTemplateReconcilerOpt configures optional SecretTemplateReconciler settings.
type SecretTemplateReconcilerOpt func(*SecretTemplateReconciler)

// WithSyncPeriod sets how often SecretTemplates that read their inputs with a
// ServiceAccount are reconciled. Those inputs are not watched, so this period
// bounds how long a change to them takes to reach the generated Secret.
// Values <= 0 keep DefaultSecretTemplateSyncPeriod.
func WithSyncPeriod(d time.Duration) SecretTemplateReconcilerOpt {
	return func(r *SecretTemplateReconciler) {
		if d > 0 {
			r.syncPeriod = d
		}
	}
}

var _ reconcile.Reconciler = &SecretTemplateReconciler{}

// NewSecretTemplateReconciler create a new SecretTemplate Reconciler
func NewSecretTemplateReconciler(client client.Client, loader ClientLoader, secretTracker Tracker, log logr.Logger, opts ...SecretTemplateReconcilerOpt) *SecretTemplateReconciler {
	r := &SecretTemplateReconciler{
		client:        client,
		saLoader:      loader,
		secretTracker: secretTracker,
		log:           log,
		syncPeriod:    DefaultSecretTemplateSyncPeriod,
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// AttachWatches adds starts watches this reconciler requires.
func (r *SecretTemplateReconciler) AttachWatches(controller controller.Controller, mgr manager.Manager) error {
	// Watch for changes to created Secrets
	if err := controller.Watch(source.Kind[client.Object](mgr.GetCache(), &corev1.Secret{},
		handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &sg2v1alpha1.SecretTemplate{}, handler.OnlyControllerOwner()),
	)); err != nil {
		return err
	}

	// Watch for secrets that are being Tracked
	err := controller.Watch(source.Kind[client.Object](mgr.GetCache(), &corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(
		func(_ context.Context, a client.Object) []reconcile.Request {
			var requests []reconcile.Request
			secretKey := types.NamespacedName{Namespace: a.GetNamespace(), Name: a.GetName()}
			for _, tracking := range r.secretTracker.GetTracking(secretKey) {
				requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{
					Name:      tracking.Name,
					Namespace: tracking.Namespace,
				}})
			}
			return requests
		},
	)))
	if err != nil {
		return err
	}

	return controller.Watch(source.Kind[client.Object](mgr.GetCache(), &sg2v1alpha1.SecretTemplate{}, &handler.EnqueueRequestForObject{}))
}

// Reconcile is the entrypoint for incoming requests from k8s
func (r *SecretTemplateReconciler) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	log := r.log.WithValues("request", request)
	log.Info("reconciling")

	secretKey := types.NamespacedName{Namespace: request.Namespace, Name: request.Name}
	secretTemplate := sg2v1alpha1.SecretTemplate{}
	if err := r.client.Get(ctx, secretKey, &secretTemplate); err != nil {
		if errors.IsNotFound(err) {
			log.Info("Not found")

			// Clear tracking if the SecretTemplate has been deleted.
			r.secretTracker.UntrackAll(secretKey)
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}

	if secretTemplate.DeletionTimestamp != nil {
		return reconcile.Result{}, nil
	}

	status := &reconciler.Status{
		S:          secretTemplate.Status.GenericStatus,
		UpdateFunc: func(st sgv1alpha1.GenericStatus) { secretTemplate.Status.GenericStatus = st },
	}

	status.SetReconciling(secretTemplate.ObjectMeta)
	defer r.updateStatus(ctx, &secretTemplate)

	return status.WithReconcileCompleted(r.reconcile(ctx, &secretTemplate))
}

func (r *SecretTemplateReconciler) reconcile(ctx context.Context, secretTemplate *sg2v1alpha1.SecretTemplate) (reconcile.Result, error) {
	// Resolve input resources
	inputResources, err := r.resolveInputResources(ctx, secretTemplate)
	if err != nil {
		return reconcile.Result{}, err
	}

	evaluatedTemplateSecret, err := evaluateTemplate(secretTemplate.Spec.JSONPathTemplate, inputResources)
	if err != nil {
		return reconcile.Result{}, err
	}

	// Create/Update Secret
	secret := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretTemplate.GetName(),
			Namespace: secretTemplate.GetNamespace(),
		},
	}

	if _, err = controllerutil.CreateOrUpdate(ctx, r.client, &secret, func() error {
		// CreateOrUpdate sends an Update whenever the mutated object differs
		// from the stored one. Setting the template's raw output always differed
		// (stringData is never returned by the API server and an empty type is
		// stored as Opaque), so an unchanged Secret was updated on every
		// reconcile. Leave it as read when the stored content already matches.
		if secret.ResourceVersion != "" && secretMatchesTemplate(&secret, &evaluatedTemplateSecret) {
			return controllerutil.SetControllerReference(secretTemplate, &secret, scheme.Scheme)
		}

		secret.Data = evaluatedTemplateSecret.Data
		secret.StringData = evaluatedTemplateSecret.StringData
		secret.ObjectMeta.Annotations = evaluatedTemplateSecret.Annotations
		secret.ObjectMeta.Labels = evaluatedTemplateSecret.Labels

		// Secret Type is immutable, so cannot be updated. TODO what to do here?
		secret.Type = evaluatedTemplateSecret.Type

		return controllerutil.SetControllerReference(secretTemplate, &secret, scheme.Scheme)
	}); err != nil {
		return reconcile.Result{}, fmt.Errorf("creating/updating secret: %w", err)
	}

	secretTemplate.Status.Secret.Name = secret.Name

	// If not tracking input resources, periodically requeue
	if !shouldTrackInputResources(secretTemplate) {
		return reconcile.Result{RequeueAfter: r.syncPeriod}, nil
	}

	return reconcile.Result{}, nil
}

func (r *SecretTemplateReconciler) updateStatus(ctx context.Context, secretTemplate *sg2v1alpha1.SecretTemplate) error {
	existingSecretTemplate := sg2v1alpha1.SecretTemplate{}
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: secretTemplate.Namespace, Name: secretTemplate.Name}, &existingSecretTemplate); err != nil {
		return fmt.Errorf("fetching secretTemplate: %w", err)
	}

	// Status is rebuilt on every reconcile and is usually unchanged. The API
	// server still processes and audits an Update that changes nothing, so
	// skip it. GenericStatus has no timestamps, and DeepEqual is insensitive
	// to map ordering and to nil versus empty.
	if equality.Semantic.DeepEqual(existingSecretTemplate.Status, secretTemplate.Status) {
		return nil
	}

	existingSecretTemplate.Status = secretTemplate.Status

	if err := r.client.Status().Update(ctx, &existingSecretTemplate); err != nil {
		return fmt.Errorf("updating secretTemplate status: %w", err)
	}

	return nil
}

// Returns a client that was created using Service Account specified in the SecretTemplate spec.
// If no service account was specified then it returns the same Client as used by the SecretTemplateReconciler.
func (r *SecretTemplateReconciler) clientForSecretTemplate(ctx context.Context, secretTemplate *sg2v1alpha1.SecretTemplate) (client.Client, error) {
	c := r.client
	if secretTemplate.Spec.ServiceAccountName != "" {
		saClient, err := r.saLoader.Client(ctx, secretTemplate.Spec.ServiceAccountName, secretTemplate.Namespace)
		if err != nil {
			return nil, err
		}
		c = saClient
	}
	return c, nil
}

func (r *SecretTemplateReconciler) resolveInputResources(ctx context.Context, secretTemplate *sg2v1alpha1.SecretTemplate) (map[string]interface{}, error) {
	inputResourceclient, err := r.clientForSecretTemplate(ctx, secretTemplate)
	if err != nil {
		return nil, fmt.Errorf("unable to load client for reading input resources: %w", err)
	}

	secretTemplateKey := types.NamespacedName{Namespace: secretTemplate.Namespace, Name: secretTemplate.Name}

	resolvedInputResourceKeys := []types.NamespacedName{}
	resolvedInputResources := map[string]interface{}{}

	// Ensure we track any resources we have resolved, even if we failed to resolve them all.
	defer func() {
		if shouldTrackInputResources(secretTemplate) {
			//Untrack everything first incase input resources have changed.
			r.secretTracker.UntrackAll(secretTemplateKey)
			r.secretTracker.Track(secretTemplateKey, resolvedInputResourceKeys...)
		}
	}()

	for _, inputResource := range secretTemplate.Spec.InputResources {
		// Ensure we only load Secrets if using the default Client.
		if secretTemplate.Spec.ServiceAccountName == "" && (inputResource.Ref.Kind != "Secret" || inputResource.Ref.APIVersion != "v1") {
			return nil, fmt.Errorf("unable to load resources other than Secrets without a specified service account")
		}

		unstructuredResource, err := resolveInputResource(inputResource.Ref, secretTemplate.Namespace, resolvedInputResources)
		if err != nil {
			return nil, fmt.Errorf("unable to resolve input resource %s: %w", inputResource.Name, err)
		}

		key := types.NamespacedName{Namespace: secretTemplate.Namespace, Name: unstructuredResource.GetName()}

		err = inputResourceclient.Get(ctx, key, &unstructuredResource)
		if errors.IsUnauthorized(err) && secretTemplate.Spec.ServiceAccountName != "" {
			// The cached token was rejected, e.g. because the ServiceAccount was
			// recreated. Retry once with a new token, so that a replaceable token
			// is not reported as a failed reconcile.
			r.invalidateServiceAccountToken(secretTemplate)
			inputResourceclient, err = r.clientForSecretTemplate(ctx, secretTemplate)
			if err != nil {
				return nil, fmt.Errorf("unable to load client for reading input resources: %w", err)
			}
			err = inputResourceclient.Get(ctx, key, &unstructuredResource)
		}
		if err != nil {
			return nil, fmt.Errorf("cannot fetch input resource %s: %w", unstructuredResource.GetName(), err)
		}

		resolvedInputResources[inputResource.Name] = unstructuredResource.UnstructuredContent()
		resolvedInputResourceKeys = append(resolvedInputResourceKeys, key)
	}

	return resolvedInputResources, nil
}

func (r *SecretTemplateReconciler) invalidateServiceAccountToken(secretTemplate *sg2v1alpha1.SecretTemplate) {
	if inv, ok := r.saLoader.(tokenInvalidator); ok {
		inv.InvalidateToken(secretTemplate.Spec.ServiceAccountName, secretTemplate.Namespace)
	}
}

// secretMatchesTemplate reports whether a Secret read from the API server
// already holds what the template evaluated to, once the API server's write
// rules are applied: stringData is merged into data (stringData wins on
// conflict) and an empty type is stored as Opaque. Map comparisons ignore
// ordering and treat nil and empty as equal.
func secretMatchesTemplate(existing *corev1.Secret, desired *corev1.Secret) bool {
	if len(existing.StringData) > 0 {
		// Never set on an object read from the API server.
		return false
	}

	desiredType := desired.Type
	if desiredType == "" {
		desiredType = corev1.SecretTypeOpaque
	}
	if existing.Type != desiredType {
		return false
	}

	desiredData := make(map[string][]byte, len(desired.Data)+len(desired.StringData))
	for k, v := range desired.Data {
		desiredData[k] = v
	}
	for k, v := range desired.StringData {
		desiredData[k] = []byte(v)
	}

	return equality.Semantic.DeepEqual(existing.Data, desiredData) &&
		equality.Semantic.DeepEqual(existing.Labels, desired.Labels) &&
		equality.Semantic.DeepEqual(existing.Annotations, desired.Annotations)
}

func resolveInputResource(ref sg2v1alpha1.InputResourceRef, namespace string, inputResources map[string]interface{}) (unstructured.Unstructured, error) {
	// Only support jsonpath for Input Resource Reference Names.
	resolvedName, err := JSONPath(ref.Name).EvaluateWith(inputResources)
	if err != nil {
		return unstructured.Unstructured{}, err
	}

	return toUnstructured(ref.APIVersion, ref.Kind, namespace, resolvedName.String())
}

// Returns whether we should track the resources contained in a SecretTemplate.
// We only track resources when a ServiceAccountName has not been specified. This implicitly means
// we only track Secret resources.
func shouldTrackInputResources(s *sg2v1alpha1.SecretTemplate) bool {
	return s.Spec.ServiceAccountName == ""
}

func toUnstructured(apiVersion, kind, namespace, name string) (unstructured.Unstructured, error) {
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return unstructured.Unstructured{}, err
	}

	gvk := schema.GroupVersionKind{
		Group:   gv.Group,
		Version: gv.Version,
		Kind:    kind,
	}

	obj := unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	obj.SetName(name)
	obj.SetNamespace(namespace)

	return obj, nil
}

func evaluateTemplate(template *sg2v1alpha1.JSONPathTemplate, values map[string]interface{}) (corev1.Secret, error) {
	// Template Secret Data
	data, err := evaluateBytes(template.Data, values)
	if err != nil {
		return corev1.Secret{}, fmt.Errorf("templating data: %w", err)
	}

	// Template Secret StringData
	stringData, err := evaluate(template.StringData, values)
	if err != nil {
		return corev1.Secret{}, fmt.Errorf("templating stringData: %w", err)
	}

	// Template Secret Annotations
	annotations, err := evaluate(template.Metadata.Annotations, values)
	if err != nil {
		return corev1.Secret{}, fmt.Errorf("templating annotations: %w", err)
	}

	// Template Secret Labels
	labels, err := evaluate(template.Metadata.Labels, values)
	if err != nil {
		return corev1.Secret{}, fmt.Errorf("templating labels: %w", err)
	}

	// Template Secret Type
	typeBuffer, err := JSONPath(template.Type).EvaluateWith(values)
	if err != nil {
		return corev1.Secret{}, fmt.Errorf("templating type: %w", err)
	}

	return corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      labels,
			Annotations: annotations,
		},
		Type:       corev1.SecretType(typeBuffer.String()),
		StringData: stringData,
		Data:       data,
	}, nil
}

func evaluate(mapping map[string]string, values map[string]interface{}) (map[string]string, error) {
	evaluatedMapping := map[string]string{}
	for key, expression := range mapping {
		valueBuffer, err := JSONPath(expression).EvaluateWith(values)
		if err != nil {
			return nil, err
		}

		evaluatedMapping[key] = valueBuffer.String()
	}

	return evaluatedMapping, nil
}

func evaluateBytes(mapping map[string]string, values map[string]interface{}) (map[string][]byte, error) {
	evaluatedMapping := map[string][]byte{}
	for key, expression := range mapping {
		valueBuffer, err := JSONPath(expression).EvaluateWith(values)
		if err != nil {
			return nil, err
		}

		decoded, err := base64.StdEncoding.DecodeString(valueBuffer.String())
		if err != nil {
			return nil, fmt.Errorf("failed decoding base64 from a Secret: %w", err)
		}

		evaluatedMapping[key] = decoded
	}

	return evaluatedMapping, nil
}
