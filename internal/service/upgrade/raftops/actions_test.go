package raftops

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

type stepDownFunc func(context.Context) error

func (f stepDownFunc) StepDownLeader(ctx context.Context) error { return f(ctx) }

const (
	firstVoter = "https://vault-rev-0.vault.ns.svc:8200"
	nextVoter  = "https://vault-rev-1.vault.ns.svc:8200"
)

func firstVoterStepDownConfig() *ExecutorConfig {
	return &ExecutorConfig{
		ClusterName: "vault", ClusterNamespace: "ns", VoterRevision: "rev",
		ClusterReplicas: 2, StepDownPod: "vault-rev-0",
	}
}

func TestStepDownAlreadyTransferredBeforeWorkerStarts(t *testing.T) {
	setExecutorTestEnv(t)
	t.Setenv(constants.EnvUpgradeVoterRevision, "rev")
	t.Setenv(constants.EnvUpgradeStepDownPod, "demo-rev-4")
	for range 2 { // A restarted Job worker sees the same election.
		cfg, err := LoadExecutorConfig()
		require.NoError(t, err)
		require.NoError(t, cfg.Validate())
		var verified bool
		probe := func(_ context.Context, url string) (bool, error) {
			verified = url == "https://demo-rev-1.demo.team-a.svc:8200"
			return verified, nil
		}
		prepare := func(_ context.Context, url string) (portopenbao.LeaderStepDown, error) {
			return nil, fmt.Errorf("unexpected step-down login to %s", url)
		}
		require.NoError(t, cfg.transferLeadership(t.Context(), logr.Discard(), probe, prepare))
		require.True(t, verified)
	}
}

func TestStepDownNeedsVerifiedSuccessor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := firstVoterStepDownConfig()
		probe := func(_ context.Context, url string) (bool, error) {
			if url == firstVoter {
				return false, nil
			}
			require.Equal(t, nextVoter, url)
			return true, errors.New("incomplete leadership response")
		}
		prepare := func(_ context.Context, url string) (portopenbao.LeaderStepDown, error) {
			return nil, fmt.Errorf("unexpected step-down login to %s", url)
		}
		err := cfg.transferLeadership(t.Context(), logr.Discard(), probe, prepare)
		require.ErrorContains(t, err, "no leader found")
	})
}

func TestTransferLeadership(t *testing.T) {
	t.Parallel()
	lost := errors.New("connection lost after step-down")
	for _, tc := range []struct {
		name         string
		firstError   error
		afterFirst   string
		wantAttempts int
		wantErr      string
	}{
		{name: "observed successor", afterFirst: nextVoter, wantAttempts: 1},
		{name: "lost reply with observed successor", firstError: lost, afterFirst: nextVoter, wantAttempts: 1},
		{name: "lost reply with no leader", firstError: lost, wantAttempts: 1, wantErr: "no leader found"},
		{name: "same leader gets another attempt", afterFirst: firstVoter, wantAttempts: 2},
		{name: "lost reply with confirmed same leader", firstError: lost, afterFirst: firstVoter, wantAttempts: 2},
		{name: "unauthorized", firstError: portopenbao.NewAPIError("unauthorized", http.StatusUnauthorized, nil),
			wantAttempts: 1, wantErr: "unauthorized"},
		{name: "forbidden", firstError: fmt.Errorf("wrapped: %w", portopenbao.NewAPIError("forbidden", http.StatusForbidden, nil)),
			wantAttempts: 1, wantErr: "forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := firstVoterStepDownConfig()
				leader := firstVoter
				var attempts, preparations int
				probe := func(_ context.Context, url string) (bool, error) {
					require.Contains(t, []string{firstVoter, nextVoter}, url)
					return url == leader, nil
				}
				prepare := func(_ context.Context, url string) (portopenbao.LeaderStepDown, error) {
					require.Equal(t, firstVoter, url, "the successor must never receive a step-down")
					preparations++
					return stepDownFunc(func(context.Context) error {
						attempts++
						if attempts == 1 {
							leader = tc.afterFirst
							return tc.firstError
						}
						leader = nextVoter
						return nil
					}), nil
				}

				err := cfg.transferLeadership(t.Context(), logr.Discard(), probe, prepare)
				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, tc.wantAttempts, attempts)
				require.Equal(t, attempts, preparations)
			})
		})
	}
}

func TestTransferRechecksLeaderAfterLogin(t *testing.T) {
	t.Parallel()
	interrupted := errors.New("read interrupted")
	for _, tc := range []struct {
		name                       string
		loginErr, readErr, wantErr error
		cancel                     bool
	}{
		{name: "successor elected during login"},
		{name: "login failed", loginErr: interrupted, wantErr: interrupted},
		{name: "discard positive answer with error", readErr: interrupted, wantErr: interrupted},
		{name: "interrupted after fresh read", cancel: true, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cfg := firstVoterStepDownConfig()
			loggedIn := false
			probe := func(_ context.Context, url string) (bool, error) {
				if !loggedIn {
					return url == firstVoter, nil
				}
				if tc.cancel {
					cancel()
					return true, nil
				}
				if tc.readErr != nil {
					return true, tc.readErr
				}
				return url == nextVoter, nil
			}
			prepare := func(_ context.Context, url string) (portopenbao.LeaderStepDown, error) {
				require.Equal(t, firstVoter, url)
				loggedIn = true
				return stepDownFunc(func(context.Context) error {
					t.Fatal("sent a step-down without fresh leadership evidence")
					return nil
				}), tc.loginErr
			}
			err := cfg.transferLeadership(ctx, logr.Discard(), probe, prepare)
			require.True(t, loggedIn)
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

func TestTransferStopsAfterTenAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := firstVoterStepDownConfig()
		var attempts int
		probe := func(_ context.Context, url string) (bool, error) { return url == firstVoter, nil }
		prepare := func(context.Context, string) (portopenbao.LeaderStepDown, error) {
			return stepDownFunc(func(context.Context) error {
				attempts++
				return nil
			}), nil
		}
		start := time.Now()
		err := cfg.transferLeadership(t.Context(), logr.Discard(), probe, prepare)
		require.ErrorContains(t, err, "did not transfer leadership after 10 attempts")
		require.Equal(t, 10, attempts)
		require.Equal(t, 50*time.Second, time.Since(start))
	})
}
