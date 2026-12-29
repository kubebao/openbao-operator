package rolling

import (
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubebao/openbao-operator/internal/port/backup"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/raftops"
)

func newManagerWithClientFactory(
	c client.Client,
	scheme *runtime.Scheme,
	backupRuntime backup.PreUpgradeSnapshotRuntime,
	factory raftops.OpenBaoClientFactory,
	operatorImageVerifier imageverify.Verifier,
) *Manager {
	manager := NewManager(c, scheme, backupRuntime, portopenbao.ClientConfig{}, operatorImageVerifier, "")
	if factory != nil {
		manager.clientFactory = factory
	}
	return manager
}
