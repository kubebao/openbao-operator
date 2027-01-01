package restore

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

const (
	// RestoreJobNamePrefix is the prefix for restore job names.
	RestoreJobNamePrefix = constants.PrefixRestoreJob
	// RestoreServiceAccountSuffix is appended to cluster name for the restore SA.
	RestoreServiceAccountSuffix = constants.SuffixRestoreServiceAccount
	// RestoreConditionType is the condition type for restore operations.
	RestoreConditionType = constants.RestoreConditionType // This will need to be added to conditions.go if missed

	restoreRequeueImmediately = 1 * time.Second
	restoreRequeueJobPoll     = 15 * time.Second
	restoreRequeueJobCheck    = 10 * time.Second
)

// Manager orchestrates restore operations for OpenBao clusters.
type Manager struct {
	client                client.Client
	reader                client.Reader
	scheme                *runtime.Scheme
	recorder              events.EventRecorder
	operatorImageVerifier imageverify.Verifier
	readHealth            func(context.Context, portopenbao.ClientConfig) (*portopenbao.HealthStatus, error)
	clientConfig          portopenbao.ClientConfig
	recoveryClientFor     RecoveryClientFactory
	prepareRetainedTarget RetainedTargetPreparer
	Platform              string
}

// NewManager creates a new restore Manager.
func NewManager(
	c client.Client,
	scheme *runtime.Scheme,
	recorder events.EventRecorder,
	operatorImageVerifier imageverify.Verifier,
	platform string,
	clientConfigs ...portopenbao.ClientConfig,
) *Manager {
	clientConfig := portopenbao.ClientConfig{}
	if len(clientConfigs) > 0 {
		clientConfig = clientConfigs[0]
	}

	return &Manager{
		client:                c,
		reader:                c,
		scheme:                scheme,
		recorder:              recorder,
		operatorImageVerifier: operatorImageVerifier,
		clientConfig:          clientConfig,
		readHealth:            readTargetHealth,
		Platform:              platform,
	}
}

// WithReader configures a live reader for lock/status read-before-write flows.
func (m *Manager) WithReader(reader client.Reader) *Manager {
	if reader != nil {
		m.reader = reader
	}
	return m
}

// WithRecoveryClientFactory configures authenticated, Pod-local recovery actions.
func (m *Manager) WithRecoveryClientFactory(factory RecoveryClientFactory) *Manager {
	m.recoveryClientFor = factory
	return m
}

// WithRetainedTargetPreparer configures the transition to the normal workload.
func (m *Manager) WithRetainedTargetPreparer(prepare RetainedTargetPreparer) *Manager {
	m.prepareRetainedTarget = prepare
	return m
}
