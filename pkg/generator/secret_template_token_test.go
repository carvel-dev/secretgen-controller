// Copyright 2026 The Carvel Authors.
// SPDX-License-Identifier: Apache-2.0

package generator_test

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"carvel.dev/secretgen-controller/pkg/generator"
	"carvel.dev/secretgen-controller/pkg/satoken"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// fakeAPIServer issues service account tokens and accepts only the last one it
// issued, unless revoked.
type fakeAPIServer struct {
	validToken     string
	issued         int
	serviceAccount bool
	// rejectAll keeps rejecting tokens, including newly issued ones.
	rejectAll bool
	// openDiscovery accepts any token for discovery, so that a revoked token is
	// first rejected when reading the input resource.
	openDiscovery bool
}

func (f *fakeAPIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	type obj = map[string]interface{}
	respond := func(code int, o obj) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(o)
	}
	fail := func(code int, reason string) {
		respond(code, obj{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": reason, "message": reason, "code": code})
	}

	if strings.HasSuffix(r.URL.Path, "/serviceaccounts/sa/token") {
		if !f.serviceAccount {
			fail(http.StatusNotFound, "NotFound")
			return
		}
		f.issued++
		f.validToken = fmt.Sprintf("token-%d", f.issued)
		respond(http.StatusCreated, obj{
			"kind": "TokenRequest", "apiVersion": "authentication.k8s.io/v1",
			"spec":   obj{"expirationSeconds": 3600},
			"status": obj{"token": f.validToken, "expirationTimestamp": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)},
		})
		return
	}

	isDiscovery := !strings.Contains(r.URL.Path, "/namespaces/")
	authenticated := !f.rejectAll && r.Header.Get("Authorization") == "Bearer "+f.validToken
	if !authenticated && !(isDiscovery && f.openDiscovery) {
		fail(http.StatusUnauthorized, "Unauthorized")
		return
	}

	switch r.URL.Path {
	case "/api":
		respond(http.StatusOK, obj{"kind": "APIVersions", "versions": []string{"v1"}})
	case "/apis":
		respond(http.StatusOK, obj{"kind": "APIGroupList", "apiVersion": "v1", "groups": []obj{}})
	case "/api/v1":
		respond(http.StatusOK, obj{"kind": "APIResourceList", "groupVersion": "v1", "resources": []obj{
			{"name": "secrets", "namespaced": true, "kind": "Secret", "verbs": []string{"get"}},
		}})
	case "/api/v1/namespaces/test/secrets/creds":
		respond(http.StatusOK, obj{"kind": "Secret", "apiVersion": "v1",
			"metadata": obj{"name": "creds", "namespace": "test"},
			"data":     obj{"inputKey1": "dmFsdWUx"}}) // value1
	default:
		fail(http.StatusNotFound, "NotFound")
	}
}

// Uses the real ServiceAccountLoader, token manager and Kubernetes clients to
// check that tokens are reused, and replaced once the API server rejects them.
func Test_SecretTemplate_ServiceAccountTokenLifecycle(t *testing.T) {
	for _, openDiscovery := range []bool{false, true} {
		t.Run(fmt.Sprintf("openDiscovery=%t", openDiscovery), func(t *testing.T) {
			api := &fakeAPIServer{serviceAccount: true, openDiscovery: openDiscovery}
			server := httptest.NewTLSServer(api)
			defer server.Close()

			ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "ca.crt"), ca, 0600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "kubeconfig"), []byte(fmt.Sprintf(`apiVersion: v1
kind: Config
current-context: test
clusters: [{name: test, cluster: {server: %q, certificate-authority: %q}}]
contexts: [{name: test, context: {cluster: test, user: test}}]
users: [{name: test, user: {}}]
`, server.URL, filepath.Join(dir, "ca.crt"))), 0600))
			t.Setenv("KUBECONFIG", filepath.Join(dir, "kubeconfig"))

			coreClient, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL, TLSClientConfig: rest.TLSClientConfig{CAData: ca}})
			require.NoError(t, err)
			loader := generator.NewServiceAccountLoader(satoken.NewManager(coreClient, logf.Log))
			template := steadyStateTemplate("sa")
			recon, _, writes := newCountingReconciler(t, loader, nil, template, generatedSecretAsStored())

			for i := 0; i < 3; i++ {
				_, err := reconcileObject(t, recon, template)
				require.NoError(t, err)
			}
			assert.Equal(t, 1, api.issued, "token should be reused")

			api.validToken = "revoked"
			_, err = reconcileObject(t, recon, template)
			require.NoError(t, err, "a revoked token should be replaced within the same reconcile")
			assert.Equal(t, 2, api.issued)
			assert.Equal(t, 0, writes.statusUpdates, "a revoked token should not surface in status")

			api.rejectAll = true
			_, err = reconcileObject(t, recon, template)
			require.Error(t, err)
			assert.Equal(t, 3, api.issued, "should retry only once per reconcile")
			api.rejectAll = false

			api.validToken, api.serviceAccount = "revoked", false
			_, err = reconcileObject(t, recon, template)
			require.ErrorContains(t, err, "fetch token")

			api.serviceAccount = true
			_, err = reconcileObject(t, recon, template)
			require.NoError(t, err, "should recover once the service account exists again")
		})
	}
}
