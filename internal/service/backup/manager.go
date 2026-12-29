// Package backup provides backup management for OpenBao clusters.
// It handles scheduled snapshots to object storage and retention policy enforcement.
package backup

import (
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

const backupOperationLockHolder = constants.BackupLockHolder

var backupOperationLock = opslifecycle.OperationLock{
	Holder:    backupOperationLockHolder,
	Operation: openbaov1alpha1.ClusterOperationBackup,
}

// Manager reconciles backup configuration and execution for an OpenBaoCluster.
type Manager struct {
	client                client.Client
	reader                client.Reader
	scheme                *runtime.Scheme
	recorder              events.EventRecorder
	clientConfig          portopenbao.ClientConfig
	operatorImageVerifier imageverify.Verifier
	adminOpsMutator       adminops.StatusMutator
	Platform              string
}

// NewManager constructs a Manager that uses the provided Kubernetes client and scheme.
// The scheme is used to set OwnerReferences on created resources for garbage collection.
func NewManager(c client.Client, scheme *runtime.Scheme, clientConfig portopenbao.ClientConfig, operatorImageVerifier imageverify.Verifier, platform string, recorder ...events.EventRecorder) *Manager {
	var eventRecorder events.EventRecorder
	if len(recorder) > 0 {
		eventRecorder = recorder[0]
	}
	return &Manager{
		client:                c,
		reader:                c,
		scheme:                scheme,
		recorder:              eventRecorder,
		clientConfig:          clientConfig,
		operatorImageVerifier: operatorImageVerifier,
		Platform:              platform,
	}
}

// WithReader configures a live reader for operation state and status read-before-write flows.
func (m *Manager) WithReader(reader client.Reader) *Manager {
	if reader != nil {
		m.reader = reader
	}
	return m
}

// WithAdminOpsStatusMutator configures the adminops-plane status persistence hook.
func (m *Manager) WithAdminOpsStatusMutator(mutator adminops.StatusMutator) *Manager {
	if mutator != nil {
		m.adminOpsMutator = mutator
	}
	return m
}

// BackupResult contains the result of a successful backup.
type BackupResult struct {
	// Key is the object storage key where the backup was stored.
	Key string
	// Size is the size of the backup in bytes.
	Size int64
}
