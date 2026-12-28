// Copyright 2024 The Carvel Authors.
// SPDX-License-Identifier: Apache-2.0

// This file is a modified version of
// https://github.com/kubernetes/kubernetes/blob/master/pkg/kubelet/token/token_manager_test.go

package satoken

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	testingclock "k8s.io/utils/clock/testing"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

func TestTokenCachingAndExpiration(t *testing.T) {
	type suite struct {
		clock  *testingclock.FakeClock
		getter *fakeTokenGetter
		mgr    *Manager
	}

	type testCase struct {
		name string
		exp  time.Duration
		f    func(t *testing.T, s *suite)
	}

	testCases := []testCase{
		{
			name: "5 minute token not near expiring",
			exp:  time.Minute * 5,
			f: func(t *testing.T, s *suite) {
				s.clock.SetTime(s.clock.Now())

				_, err := s.mgr.GetServiceAccountToken(context.Background(), "a", "b", getTokenRequest())

				assert.NoErrorf(t, err, "unexpected error getting token")
				assert.Equal(t, 1, s.getter.count, "expected refresh to not be called, call count was %d", s.getter.count)
			},
		},
		{
			name: "rotate 2 hour token after 80% of its lifetime",
			exp:  time.Hour * 2,
			f: func(t *testing.T, s *suite) {
				s.clock.SetTime(s.clock.Now().Add(97 * time.Minute))

				_, err := s.mgr.GetServiceAccountToken(context.Background(), "a", "b", getTokenRequest())

				assert.NoErrorf(t, err, "unexpected error getting token")
				assert.Equal(t, 2, s.getter.count, "expected token to be refreshed, call count was %d", s.getter.count)
			},
		},
		{
			name: "keep 2 hour token before 80% of its lifetime",
			exp:  time.Hour * 2,
			f: func(t *testing.T, s *suite) {
				s.clock.SetTime(s.clock.Now().Add(61 * time.Minute))

				_, err := s.mgr.GetServiceAccountToken(context.Background(), "a", "b", getTokenRequest())

				assert.NoErrorf(t, err, "unexpected error getting token")
				assert.Equal(t, 1, s.getter.count, "expected token to be served from cache, call count was %d", s.getter.count)
			},
		},
		{
			name: "rotate token fails, old token is still valid, doesn't error",
			exp:  time.Hour * 2,
			f: func(t *testing.T, s *suite) {
				oldToken := s.getter.request.Status.Token
				s.clock.SetTime(s.clock.Now().Add(97 * time.Minute))
				tg := &fakeTokenGetter{
					err: fmt.Errorf("err"),
				}
				s.mgr.getToken = tg.getToken
				tr, err := s.mgr.GetServiceAccountToken(context.Background(), "a", "b", getTokenRequest())

				assert.NoErrorf(t, err, "unexpected error getting token")
				assert.Equal(t, oldToken, tr.Status.Token, "unexpected token")
			},
		},
	}

	for _, c := range testCases {
		t.Run(c.name, func(t *testing.T) {
			log := logf.Log.WithName("sa")
			clock := testingclock.NewFakeClock(time.Unix(1_800_000_000, 0))
			s := &suite{
				clock:  clock,
				mgr:    NewManager(nil, log),
				getter: &fakeTokenGetter{request: issuedTokenRequest(clock.Now(), c.exp)},
			}
			s.mgr.getToken = s.getter.getToken
			s.mgr.clock = s.clock

			_, err := s.mgr.GetServiceAccountToken(context.Background(), "a", "b", getTokenRequest())
			assert.NoErrorf(t, err, "unexpected error getting token")
			assert.Equal(t, 1, s.getter.count, "unexpected client call, call count was %d", s.getter.count)

			_, err = s.mgr.GetServiceAccountToken(context.Background(), "a", "b", getTokenRequest())
			assert.NoErrorf(t, err, "unexpected error getting token")
			assert.Equal(t, 1, s.getter.count, "expected token to be served from cache, call count was %d", s.getter.count)

			c.f(t, s)
		})
	}
}

// A valid cached token must be served without any API call. This is the
// steady state of every SecretTemplate reconcile, which used to cost one
// TokenReview (and, because that review was forbidden, one TokenRequest).
func TestValidTokenIsServedWithoutAPICalls(t *testing.T) {
	clock := testingclock.NewFakeClock(time.Unix(1_800_000_000, 0))
	getter := &fakeTokenGetter{request: issuedTokenRequest(clock.Now(), time.Hour)}
	mgr := NewManager(nil, logf.Log.WithName("sa"))
	mgr.getToken = getter.getToken
	mgr.clock = clock

	// One reconcile every 30s for 47 minutes: still under 80% of a 1h token,
	// even with the maximum jitter subtracted.
	for elapsed := time.Duration(0); elapsed <= 47*time.Minute; elapsed += 30 * time.Second {
		clock.SetTime(time.Unix(1_800_000_000, 0).Add(elapsed))
		tr, err := mgr.GetServiceAccountToken(context.Background(), "ns", "sa", getTokenRequest())
		require.NoError(t, err)
		require.Equal(t, getter.request.Status.Token, tr.Status.Token)
	}
	assert.Equal(t, 1, getter.count, "expected exactly one TokenRequest across 95 reconciles")
}

func TestInvalidateForcesNewToken(t *testing.T) {
	clock := testingclock.NewFakeClock(time.Unix(1_800_000_000, 0))
	getter := &fakeTokenGetter{request: issuedTokenRequest(clock.Now(), time.Hour)}
	mgr := NewManager(nil, logf.Log.WithName("sa"))
	mgr.getToken = getter.getToken
	mgr.clock = clock

	_, err := mgr.GetServiceAccountToken(context.Background(), "ns", "sa", getTokenRequest())
	require.NoError(t, err)
	_, err = mgr.GetServiceAccountToken(context.Background(), "other-ns", "sa", getTokenRequest())
	require.NoError(t, err)
	require.Equal(t, 2, getter.count)

	mgr.Invalidate("ns", "sa")

	_, err = mgr.GetServiceAccountToken(context.Background(), "ns", "sa", getTokenRequest())
	require.NoError(t, err)
	assert.Equal(t, 3, getter.count, "expected a new TokenRequest after Invalidate")

	_, err = mgr.GetServiceAccountToken(context.Background(), "other-ns", "sa", getTokenRequest())
	require.NoError(t, err)
	assert.Equal(t, 3, getter.count, "Invalidate must only drop the named ServiceAccount's token")
}

func TestRequiresRefresh(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	seconds := func(d time.Duration) *int64 {
		s := int64(d.Seconds())
		return &s
	}

	testCases := []struct {
		name          string
		exp           time.Time
		expSeconds    *int64
		now           time.Time
		expectRefresh bool
	}{
		{"fresh 1h token", start.Add(time.Hour), seconds(time.Hour), start.Add(time.Minute), false},
		{"1h token just under 80% of its lifetime", start.Add(time.Hour), seconds(time.Hour), start.Add(47 * time.Minute), false},
		{"1h token past 80% of its lifetime", start.Add(time.Hour), seconds(time.Hour), start.Add(49 * time.Minute), true},
		{"expired token", start.Add(time.Hour), seconds(time.Hour), start.Add(2 * time.Hour), true},
		{"long-lived token under maxTTL", start.Add(24 * time.Hour), seconds(24 * time.Hour), start.Add(maxTTL - time.Minute), false},
		{"long-lived token past maxTTL", start.Add(24 * time.Hour), seconds(24 * time.Hour), start.Add(maxTTL + time.Minute), true},
		{"unknown lifetime, not close to expiry", start.Add(time.Hour), nil, start.Add(50 * time.Minute), false},
		{"unknown lifetime, close to expiry", start.Add(time.Hour), nil, start.Add(59 * time.Minute), true},
		{"no expiration timestamp", time.Time{}, seconds(time.Hour), start, true},
	}

	for _, c := range testCases {
		t.Run(c.name, func(t *testing.T) {
			mgr := NewManager(nil, logf.Log.WithName("sa"))
			mgr.clock = testingclock.NewFakeClock(c.now)
			tr := &authenticationv1.TokenRequest{
				Spec:   authenticationv1.TokenRequestSpec{ExpirationSeconds: c.expSeconds},
				Status: authenticationv1.TokenRequestStatus{Token: "foo", ExpirationTimestamp: metav1.Time{Time: c.exp}},
			}

			// Jitter is random: repeat to cover its range.
			for i := 0; i < 50; i++ {
				require.Equal(t, c.expectRefresh, mgr.requiresRefresh(tr), "iteration %d", i)
			}
		})
	}
}

func TestCleanup(t *testing.T) {
	type testCase struct {
		name              string
		relativeExp       time.Duration
		expectedCacheSize int
	}

	testCases := []testCase{
		{
			name:              "don't cleanup unexpired tokens",
			relativeExp:       -1 * time.Hour,
			expectedCacheSize: 0,
		},
		{
			name:              "cleanup expired tokens",
			relativeExp:       time.Hour,
			expectedCacheSize: 1,
		},
	}

	for _, c := range testCases {
		t.Run(c.name, func(t *testing.T) {
			log := logf.Log.WithName("sa")
			clock := testingclock.NewFakeClock(time.Time{}.Add(24 * time.Hour))
			mgr := NewManager(nil, log)
			mgr.clock = clock

			mgr.set("key", &authenticationv1.TokenRequest{
				Status: authenticationv1.TokenRequestStatus{
					ExpirationTimestamp: metav1.Time{Time: mgr.clock.Now().Add(c.relativeExp)},
				},
			})
			mgr.cleanup()

			assert.Equal(t, len(mgr.cache), c.expectedCacheSize, "unexpected number of cache entries after cleanup, got: %d, want: %d", len(mgr.cache), c.expectedCacheSize)
		})
	}
}

type fakeTokenGetter struct {
	count   int
	request *authenticationv1.TokenRequest
	err     error
}

func (ftg *fakeTokenGetter) getToken(_ context.Context, _, _ string, _ *authenticationv1.TokenRequest) (*authenticationv1.TokenRequest, error) {
	ftg.count++
	return ftg.request, ftg.err
}

// issuedTokenRequest returns what the TokenRequest API would return for a
// token issued at iat that is valid for ttl.
func issuedTokenRequest(iat time.Time, ttl time.Duration) *authenticationv1.TokenRequest {
	expSecs := int64(ttl.Seconds())
	exp := iat.Add(ttl)
	return &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			ExpirationSeconds: &expSecs,
		},
		Status: authenticationv1.TokenRequestStatus{
			Token:               "foo",
			ExpirationTimestamp: metav1.Time{Time: exp},
		},
	}
}

func getTokenRequest() *authenticationv1.TokenRequest {
	expiration := int64(2000)
	return &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			Audiences:         []string{"foo1", "foo2"},
			ExpirationSeconds: &expiration,
			BoundObjectRef: &authenticationv1.BoundObjectReference{
				Kind: "pod",
				Name: "foo-pod",
				UID:  "foo-uid",
			},
		},
	}
}
