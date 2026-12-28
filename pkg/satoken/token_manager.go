// Copyright 2024 The Carvel Authors.
// SPDX-License-Identifier: Apache-2.0

// This file is a modified version of
// https://github.com/kubernetes/kubernetes/blob/master/pkg/kubelet/token/token_manager.go

// Package satoken provides a Service Account Token getter and cache for kubernetes
// ServiceAccount tokens.
package satoken

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"time"

	"carvel.dev/secretgen-controller/pkg/generator"
	"github.com/go-logr/logr"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/utils/clock"
)

const (
	maxTTL    = 2 * time.Hour
	gcPeriod  = time.Hour * 24
	maxJitter = 10 * time.Second

	// refreshLifetimeFraction is the share of a token's lifetime after which
	// it is replaced. The kubelet uses the same value for projected tokens.
	refreshLifetimeFraction = 0.8
	// minRemainingLifetime is a floor: a token with less than this left is
	// replaced whatever its lifetime, so a client built from it does not
	// expire in the middle of a reconcile.
	minRemainingLifetime = 2 * time.Minute
)

var (
	_ generator.TokenManager     = &Manager{}
	_ generator.TokenInvalidator = &Manager{}
)

// NewManager returns a new token manager.
func NewManager(c clientset.Interface, log logr.Logger) *Manager {
	m := &Manager{
		getToken: func(ctx context.Context, name, namespace string, tr *authenticationv1.TokenRequest) (*authenticationv1.TokenRequest, error) {
			return c.CoreV1().ServiceAccounts(namespace).CreateToken(ctx, name, tr, metav1.CreateOptions{})
		},
		cache: make(map[string]*authenticationv1.TokenRequest),
		clock: clock.RealClock{},
		log:   log,
	}
	go wait.Forever(m.cleanup, gcPeriod)
	return m
}

// Manager manages service account tokens for pods.
type Manager struct {

	// cacheMutex guards the cache
	cacheMutex sync.RWMutex
	cache      map[string]*authenticationv1.TokenRequest

	// mocked for testing
	getToken func(ctx context.Context, name, namespace string, tr *authenticationv1.TokenRequest) (*authenticationv1.TokenRequest, error)
	clock    clock.Clock

	log logr.Logger
}

// GetServiceAccountToken gets a service account token from cache or
// from the TokenRequest API. This process is as follows:
// * Check the cache for the current token request.
// * If the token exists and does not require a refresh, return the current token.
// * Attempt to refresh the token.
// * If the token is refreshed successfully, save it in the cache and return the token.
// * If refresh fails and the old token is still valid, log an error and return the old token.
// * If refresh fails and the old token is no longer valid, return an error
func (m *Manager) GetServiceAccountToken(ctx context.Context, namespace, name string, tr *authenticationv1.TokenRequest) (*authenticationv1.TokenRequest, error) {
	key := cacheKey(namespace, name)

	ctr, ok := m.get(key)

	if ok && !m.requiresRefresh(ctr) {
		return ctr, nil
	}

	tr, err := m.getToken(ctx, name, namespace, tr)
	if err != nil {
		switch {
		case !ok:
			return nil, fmt.Errorf("fetch token: %v", err)
		case m.expired(ctr):
			return nil, fmt.Errorf("token for service account '%s/%s' expired and refresh failed: %v", namespace, name, err)
		default:
			m.log.Error(err, "update token", "cacheKey", key)
			return ctr, nil
		}
	}

	m.set(key, tr)
	return tr, nil
}

// Invalidate drops the cached token for a service account, so that the next
// GetServiceAccountToken call requests a new one. It should be called when the
// API server rejects a cached token, e.g. because the service account was recreated.
func (m *Manager) Invalidate(namespace, name string) {
	m.cacheMutex.Lock()
	defer m.cacheMutex.Unlock()
	delete(m.cache, cacheKey(namespace, name))
}

func cacheKey(namespace, name string) string {
	return fmt.Sprintf("%q/%q", name, namespace)
}

func (m *Manager) cleanup() {
	m.cacheMutex.Lock()
	defer m.cacheMutex.Unlock()
	for k, tr := range m.cache {
		if m.expired(tr) {
			delete(m.cache, k)
		}
	}
}

func (m *Manager) get(key string) (*authenticationv1.TokenRequest, bool) {
	m.cacheMutex.RLock()
	defer m.cacheMutex.RUnlock()
	ctr, ok := m.cache[key]
	return ctr, ok
}

func (m *Manager) set(key string, tr *authenticationv1.TokenRequest) {
	m.cacheMutex.Lock()
	defer m.cacheMutex.Unlock()
	m.cache[key] = tr
}

func (m *Manager) expired(t *authenticationv1.TokenRequest) bool {
	return m.clock.Now().After(t.Status.ExpirationTimestamp.Time)
}

// requiresRefresh returns true if the token has used up refreshLifetimeFraction
// of its lifetime, is older than maxTTL, or is about to expire.
//
// It relies on the expiration returned by the TokenRequest API and makes no API
// calls, since it runs on every reconcile. A token that is revoked before it
// expires is handled by Invalidate.
func (m *Manager) requiresRefresh(tr *authenticationv1.TokenRequest) bool {
	now := m.clock.Now()
	exp := tr.Status.ExpirationTimestamp.Time

	if !now.Before(exp.Add(-minRemainingLifetime)) {
		return true
	}

	if tr.Spec.ExpirationSeconds == nil {
		cpy := tr.DeepCopy()
		cpy.Status.Token = ""
		m.log.Info("Expiration seconds was nil for token request", "tokenRequest", cpy)
		return false
	}
	lifetime := time.Duration(*tr.Spec.ExpirationSeconds) * time.Second
	iat := exp.Add(-lifetime)

	jitter := time.Duration(rand.Float64() * float64(maxJitter))
	if now.After(iat.Add(maxTTL - jitter)) {
		return true
	}

	return now.After(iat.Add(time.Duration(float64(lifetime)*refreshLifetimeFraction) - jitter))
}
