package provisioner

import (
	"context"
	"fmt"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/kubebao/openbao-operator/internal/platform/admission"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
)

func newManagerOptions(
	metricsServerOptions metricsserver.Options,
	probeAddr string,
	enableLeaderElection bool,
) ctrl.Options {
	return ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "openbao-provisioner-leader.openbao.org",
		Client: client.Options{
			Cache: &client.CacheOptions{
				DisableFor: []client.Object{
					&corev1.ServiceAccount{},
					&corev1.Namespace{},
					&corev1.ResourceQuota{},
					&corev1.LimitRange{},
					&rbacv1.Role{},
					&rbacv1.RoleBinding{},
				},
			},
		},
	}
}

func verifyAdmissionCanary(ctx context.Context, config *rest.Config) error {
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		logging.LogAuditEvent(setupLog, logging.EventAdmissionCanaryFailed, map[string]string{
			"component": "provisioner",
			"reason":    "clientset_creation_failed",
		})
		return fmt.Errorf("create Kubernetes clientset for admission canary: %w", err)
	}

	canaryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := admission.VerifyProvisionerRBACEnforcement(canaryCtx, clientset, "default"); err != nil {
		logging.LogAuditEvent(setupLog, logging.EventAdmissionCanaryFailed, map[string]string{
			"component": "provisioner",
			"reason":    "policy_not_enforced",
		})
		return fmt.Errorf("admission canary failed: %w", err)
	}

	setupLog.Info("Admission canary succeeded")
	logging.LogAuditEvent(setupLog, logging.EventAdmissionCanaryPassed, map[string]string{
		"component": "provisioner",
	})
	return nil
}

func operatorNamespaceFromEnv() string {
	operatorNS := os.Getenv("POD_NAMESPACE")
	if operatorNS == "" {
		operatorNS = os.Getenv("OPERATOR_NAMESPACE")
	}
	if operatorNS == "" {
		operatorNS = "openbao-operator-system"
	}

	return operatorNS
}
