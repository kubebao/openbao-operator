package raftops

import (
	"context"
	"fmt"
	"net/http"

	"github.com/go-logr/logr"

	"github.com/kubebao/openbao-operator/internal/adapter/openbao"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

const maxStepDownAttempts = 10

// RunRollingStepDownLeader transfers leadership within the accepted voter pool.
func RunRollingStepDownLeader(ctx context.Context, logger logr.Logger, cfg *ExecutorConfig) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	factory, closeClients := cfg.executorClients()
	defer closeClients()

	probe := func(ctx context.Context, url string) (bool, error) {
		client, err := factory.New(url)
		if err != nil {
			return false, err
		}
		return client.IsLeader(ctx)
	}
	prepare := func(ctx context.Context, url string) (portopenbao.LeaderStepDown, error) {
		client, err := factory.NewWithJWT(ctx, url, cfg.JWTAuthRole, cfg.JWTToken)
		if err != nil {
			return nil, fmt.Errorf("authenticate to the leader: %w", err)
		}
		return client.PrepareLocalStepDown(ctx)
	}
	return cfg.transferLeadership(ctx, logger, probe, prepare)
}

func (cfg *ExecutorConfig) executorClients() (*openbao.ClientFactory, func()) {
	manager := openbao.NewClientManager(portopenbao.ClientConfig{
		RateLimitQPS:                   cfg.ClientQPS,
		RateLimitBurst:                 cfg.ClientBurst,
		CircuitBreakerFailureThreshold: cfg.ClientCircuitBreakerFailureThreshold,
		CircuitBreakerOpenDuration:     cfg.ClientCircuitBreakerOpenDuration,
		JWTAuthStrategy:                cfg.JWTAuthStrategy,
	})
	key := cfg.ClusterNamespace + "/" + cfg.ClusterName
	// A redirect could report another Pod's leadership or send the request to its successor.
	factory := manager.FactoryFor(key, cfg.TLSCACert, cfg.TLSServerName)
	return factory.WithoutRedirects(), manager.Close
}

func (cfg *ExecutorConfig) transferLeadership(
	ctx context.Context,
	logger logr.Logger,
	probe leaderProbe,
	prepare func(context.Context, string) (portopenbao.LeaderStepDown, error),
) error {
	leader, err := cfg.findLeader(ctx, probe)
	if err != nil {
		return fmt.Errorf("failed to find leader: %w", err)
	}
	for attempt := 1; attempt <= maxStepDownAttempts; attempt++ {
		log := logger.WithValues("leader_url", leader, "attempt", attempt, "max_attempts", maxStepDownAttempts)
		request, err := prepare(ctx, leader)
		if err != nil {
			return fmt.Errorf("prepare leader step-down: %w", err)
		}
		if err := stepDownIfLeader(ctx, log, leader, probe, request); err != nil {
			return err
		}

		// A lost response can follow a successful transfer. Never step down the successor.
		next, err := cfg.waitForNewLeader(ctx, leader, probe)
		if err != nil {
			return fmt.Errorf("failed to wait for a new leader after step-down: %w", err)
		}
		if next != leader {
			log.Info("Leader transferred successfully", "new_leader_url", next)
			return nil
		}
	}
	return fmt.Errorf("leader step-down did not transfer leadership after %d attempts", maxStepDownAttempts)
}

func stepDownIfLeader(
	ctx context.Context, logger logr.Logger, leader string, probe leaderProbe, request portopenbao.LeaderStepDown,
) error {
	// Login can outlive the election. Check the same Pod again immediately before the PUT.
	current, err := probe(ctx, leader)
	if err != nil {
		return fmt.Errorf("recheck leadership before step-down: %w", err)
	}
	if err := ctx.Err(); err != nil || !current {
		return err
	}

	err = request.StepDownLeader(ctx)
	if portopenbao.IsStatus(err, http.StatusUnauthorized) || portopenbao.IsStatus(err, http.StatusForbidden) {
		return fmt.Errorf("failed to step down leader: %w", err)
	}
	if err != nil {
		logger.Error(err, "Step-down outcome unknown, checking the election")
	}
	return ctx.Err()
}
