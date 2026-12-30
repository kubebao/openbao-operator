package raftops

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// ExecutorActionRollingStepDownLeader is the only supported upgrade action.
const ExecutorActionRollingStepDownLeader = "rolling-stepdown-leader"

// ExecutorConfig holds the configuration for the upgrade executor Job.
type ExecutorConfig struct {
	ClusterNamespace string
	ClusterName      string
	ClusterReplicas  int32
	VoterRevision    string
	StepDownPod      string
	Action           string

	JWTAuthRole     string
	JWTAuthStrategy string
	JWTToken        string

	TLSCACert     []byte
	TLSServerName string

	Timeout time.Duration

	ClientQPS                            float64
	ClientBurst                          int
	ClientCircuitBreakerFailureThreshold int
	ClientCircuitBreakerOpenDuration     time.Duration
}

// Validate validates the executor configuration.
func (c *ExecutorConfig) Validate() error {
	if c == nil {
		return fmt.Errorf("config is required")
	}
	if err := validateAction(c.Action); err != nil {
		return err
	}
	if strings.TrimSpace(c.ClusterNamespace) == "" {
		return fmt.Errorf("cluster namespace is required")
	}
	if strings.TrimSpace(c.ClusterName) == "" {
		return fmt.Errorf("cluster name is required")
	}
	if err := c.validateVoters(); err != nil {
		return err
	}
	if strings.TrimSpace(c.JWTAuthRole) == "" {
		return fmt.Errorf("JWT auth role is required")
	}
	if strings.TrimSpace(c.JWTToken) == "" {
		return fmt.Errorf("JWT token is required")
	}
	jwtAuthStrategy, err := portopenbao.NormalizeJWTAuthStrategy(c.JWTAuthStrategy)
	if err != nil {
		return err
	}
	c.JWTAuthStrategy = jwtAuthStrategy

	if c.Timeout <= 0 {
		return fmt.Errorf("timeout must be greater than 0")
	}

	return nil
}

func (c *ExecutorConfig) validateVoters() error {
	if c.ClusterReplicas <= 0 {
		return fmt.Errorf("cluster replicas must be greater than 0")
	}
	if strings.TrimSpace(c.StepDownPod) == "" {
		return fmt.Errorf("%s environment variable is required", constants.EnvUpgradeStepDownPod)
	}
	if err := ValidateStepDownPod(c.voterSetName(), c.StepDownPod, c.ClusterReplicas); err != nil {
		return fmt.Errorf("invalid %s: %w", constants.EnvUpgradeStepDownPod, err)
	}
	return nil
}

func validateAction(action string) error {
	if action != ExecutorActionRollingStepDownLeader {
		return fmt.Errorf("unsupported action: %q", action)
	}
	return nil
}

// LoadExecutorConfig checks the requested action before reading mounted credentials.
func LoadExecutorConfig() (*ExecutorConfig, error) {
	cfg := &ExecutorConfig{
		ClusterNamespace: strings.TrimSpace(os.Getenv(constants.EnvClusterNamespace)),
		ClusterName:      strings.TrimSpace(os.Getenv(constants.EnvClusterName)),
		VoterRevision:    strings.TrimSpace(os.Getenv(constants.EnvUpgradeVoterRevision)),
		StepDownPod:      os.Getenv(constants.EnvUpgradeStepDownPod),
		Action:           strings.TrimSpace(os.Getenv(constants.EnvUpgradeAction)),
		JWTAuthRole:      strings.TrimSpace(os.Getenv(constants.EnvUpgradeJWTAuthRole)),
		TLSServerName:    strings.TrimSpace(os.Getenv(constants.EnvTLSServerName)),
		Timeout:          10 * time.Minute,
	}
	if cfg.Action == "" {
		return nil, fmt.Errorf("%s environment variable is required", constants.EnvUpgradeAction)
	}
	if err := validateAction(cfg.Action); err != nil {
		return nil, err
	}
	if cfg.ClusterNamespace == "" {
		return nil, fmt.Errorf("%s environment variable is required", constants.EnvClusterNamespace)
	}
	if cfg.ClusterName == "" {
		return nil, fmt.Errorf("%s environment variable is required", constants.EnvClusterName)
	}
	replicasStr := strings.TrimSpace(os.Getenv(constants.EnvClusterReplicas))
	if replicasStr == "" {
		return nil, fmt.Errorf("%s environment variable is required", constants.EnvClusterReplicas)
	}
	replicas, err := strconv.ParseInt(replicasStr, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("invalid %s value %q: %w", constants.EnvClusterReplicas, replicasStr, err)
	}
	cfg.ClusterReplicas = int32(replicas)
	if err := cfg.validateVoters(); err != nil {
		return nil, err
	}
	if cfg.JWTAuthRole == "" {
		return nil, fmt.Errorf("%s environment variable is required", constants.EnvUpgradeJWTAuthRole)
	}
	jwtAuthStrategy, err := portopenbao.NormalizeJWTAuthStrategy(os.Getenv(constants.EnvOpenBaoJWTAuthStrategy))
	if err != nil {
		return nil, fmt.Errorf("invalid %s value: %w", constants.EnvOpenBaoJWTAuthStrategy, err)
	}
	cfg.JWTAuthStrategy = jwtAuthStrategy

	if err := cfg.loadLimits(); err != nil {
		return nil, err
	}

	jwtTokenPath := strings.TrimSpace(os.Getenv(constants.EnvJWTTokenPath))
	if jwtTokenPath == "" {
		jwtTokenPath = constants.PathUpgradeJWTToken
	}
	jwtToken, err := os.ReadFile(jwtTokenPath) // #nosec G304 -- Path from constant or environment variable
	if err != nil {
		return nil, fmt.Errorf("failed to read JWT token from %q: %w", jwtTokenPath, err)
	}
	cfg.JWTToken = strings.TrimSpace(string(jwtToken))

	cfg.TLSCACert, err = loadExecutorCA()
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

func loadExecutorCA() ([]byte, error) {
	path, configured := os.LookupEnv(constants.EnvTLSCAPath)
	path = strings.TrimSpace(path)
	if !configured {
		path = constants.PathTLSCACert
	}
	// An explicitly empty path selects system roots.
	if path == "" {
		return nil, nil
	}
	cert, err := os.ReadFile(path) // #nosec G304 -- Path from constant or environment variable
	if !configured && errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read TLS CA certificate from %q: %w", path, err)
	}
	return cert, nil
}

func (cfg *ExecutorConfig) loadLimits() error {
	if timeoutStr := strings.TrimSpace(os.Getenv(constants.EnvUpgradeTimeout)); timeoutStr != "" {
		timeout, err := time.ParseDuration(timeoutStr)
		if err != nil {
			return fmt.Errorf("invalid %s value %q: %w", constants.EnvUpgradeTimeout, timeoutStr, err)
		}
		cfg.Timeout = timeout
	}

	if qpsStr := strings.TrimSpace(os.Getenv(constants.EnvClientQPS)); qpsStr != "" {
		qps, err := strconv.ParseFloat(qpsStr, 64)
		if err != nil {
			return fmt.Errorf("invalid %s value %q: %w", constants.EnvClientQPS, qpsStr, err)
		}
		cfg.ClientQPS = qps
	}

	if burstStr := strings.TrimSpace(os.Getenv(constants.EnvClientBurst)); burstStr != "" {
		burst, err := strconv.Atoi(burstStr)
		if err != nil {
			return fmt.Errorf("invalid %s value %q: %w", constants.EnvClientBurst, burstStr, err)
		}
		cfg.ClientBurst = burst
	}

	if thresholdStr := strings.TrimSpace(os.Getenv(constants.EnvClientCircuitBreakerFailureThreshold)); thresholdStr != "" {
		threshold, err := strconv.Atoi(thresholdStr)
		if err != nil {
			return fmt.Errorf("invalid %s value %q: %w", constants.EnvClientCircuitBreakerFailureThreshold, thresholdStr, err)
		}
		cfg.ClientCircuitBreakerFailureThreshold = threshold
	}

	if durationStr := strings.TrimSpace(os.Getenv(constants.EnvClientCircuitBreakerOpenDuration)); durationStr != "" {
		duration, err := time.ParseDuration(durationStr)
		if err != nil {
			return fmt.Errorf("invalid %s value %q: %w", constants.EnvClientCircuitBreakerOpenDuration, durationStr, err)
		}
		cfg.ClientCircuitBreakerOpenDuration = duration
	}

	return nil
}
