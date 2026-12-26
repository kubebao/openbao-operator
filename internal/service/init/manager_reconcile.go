package init

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
	initmanagerport "github.com/kubebao/openbao-operator/internal/port/initmanager"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

const (
	selfInitConfigMapUpdateReason = "reconcile completed self-init ConfigMap"
)

// Reconcile verifies the first voter before observing native self-init or running
// legacy operator initialization. Workload persists completion before scale-out.
func (m *Manager) Reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	return m.reconcile(ctx, logger, cluster, nil)
}

// RecoverSelfInit observes only the native requests present before a failed
// issuer refresh. It cannot start operator initialization or publish new input.
func (m *Manager) RecoverSelfInit(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, published initmanagerport.PublishedSelfInit,
) (recon.Result, error) {
	if !portauth.OperatorJWTBootstrapEnabled(cluster) || cluster.Status.SelfInitialized ||
		published.ConfigMapUID == "" || published.ConfigMapVersion == "" ||
		published.VoterSetUID == "" || published.CheckCurrent == nil {
		return recon.Result{}, nil
	}
	return m.reconcile(ctx, logger, cluster, &published)
}

func (m *Manager) reconcile(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, published *initmanagerport.PublishedSelfInit,
) (recon.Result, error) {
	if cluster.Status.Initialized {
		logger.V(1).Info("OpenBao cluster is already initialized; skipping initialization")
		return recon.Result{}, nil
	}

	selfInitEnabled := cluster.Spec.SelfInit != nil && cluster.Spec.SelfInit.Enabled
	logger.Info("Checking if OpenBao cluster needs initialization",
		"namespace", cluster.Namespace,
		"name", cluster.Name,
		"selfInitEnabled", selfInitEnabled)

	// Load both records before the voter. A replacement during either
	// lookup must not inherit the previous Pod's positive registration.
	cm, completed, err := m.observeSelfInitConfig(ctx, cluster)
	if err != nil {
		return recon.Result{}, err
	}
	if published != nil {
		if !completed && !ownedSelfInitRequests(cluster, cm) {
			return recon.Result{}, nil
		}
		if completed || cm.UID != published.ConfigMapUID || cm.ResourceVersion != published.ConfigMapVersion {
			// Start a fresh pass for the marker or newer publication.
			return recon.Result{RequeueAfter: constants.RequeueShort}, nil
		}
	}
	checkSelfInit := selfInitEnabled || cluster.Status.SelfInitialized || completed
	if !checkSelfInit && cm != nil {
		// Leave withdrawn requests to Bootstrap until it removes the input.
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}

	// Self-init can be enabled after standard initialization saves its result
	// but before Workload publishes status. A marker only retires the requests.
	var recoverStandard bool
	if checkSelfInit && !cluster.Status.SelfInitialized {
		recoverStandard, err = m.hasStandardInitResult(ctx, cluster)
		if err != nil {
			return recon.Result{}, err
		}
	}

	pod, result, err := m.loadInitializationPod(ctx, logger, cluster)
	if err != nil {
		return recon.Result{}, err
	}
	if result != nil {
		return *result, nil
	}
	if !checkSelfInit {
		return m.reconcileOperatorInit(ctx, logger, cluster, pod, selfInitEnabled)
	}

	if published != nil && !usesPublishedSelfInit(pod, cm.Name, published) {
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	if !m.confirmInitialization(ctx, logger, cluster, pod, recoverStandard) {
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	if published != nil {
		current, err := m.currentSelfInitVoter(ctx, cluster, pod, published)
		if err != nil {
			return recon.Result{}, err
		}
		if !current {
			return recon.Result{RequeueAfter: constants.RequeueShort}, nil
		}
	}
	if cm != nil && !completed {
		if err := m.retireSelfInitRequests(ctx, logger, cluster, cm); err != nil {
			return recon.Result{}, err
		}
	}
	if recoverStandard {
		m.recordOperatorInitCompletion(logger, cluster, selfInitEnabled)
	} else {
		m.recordSelfInitCompletion(ctx, logger, cluster)
	}
	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
}

func ownedSelfInitRequests(cluster *openbaov1alpha1.OpenBaoCluster, cm *corev1.ConfigMap) bool {
	return cm != nil && cm.DeletionTimestamp.IsZero() && cm.UID != "" && cm.ResourceVersion != "" &&
		len(cm.Data) == 1 && len(cm.BinaryData) == 0 && strings.TrimSpace(cm.Data[constants.OpenBaoConfigFileName]) != "" &&
		resourceownership.HasManagedControllerOwnerProof(cm, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))
}

func usesPublishedSelfInit(pod *corev1.Pod, name string, published *initmanagerport.PublishedSelfInit) bool {
	owner := metav1.GetControllerOfNoCopy(pod)
	if owner == nil || owner.UID != published.VoterSetUID || pod.ResourceVersion == "" {
		return false
	}
	for _, v := range pod.Spec.Volumes {
		if v.Name == constants.VolumeConfigInit {
			return v.ConfigMap != nil && v.ConfigMap.Name == name && len(v.ConfigMap.Items) == 0
		}
	}
	return false
}

func (m *Manager) currentSelfInitVoter(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, pod *corev1.Pod, published *initmanagerport.PublishedSelfInit,
) (bool, error) {
	if ok, err := published.CheckCurrent(ctx); err != nil || !ok {
		return false, err
	}
	// Discovery and the health check can both outlive the observed resources.
	// The ConfigMap update below also requires its original resource version.
	current, err := m.findBootstrapPod(ctx, cluster)
	if err != nil {
		return false, fmt.Errorf("recheck bootstrap voter: %w", err)
	}
	return current != nil && current.UID == pod.UID && current.ResourceVersion == pod.ResourceVersion, nil
}

func (m *Manager) confirmInitialization(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pod *corev1.Pod,
	recoverStandard bool,
) bool {
	if recoverStandard {
		// Confirm the stored result over HTTPS. Never submit another init
		// request or overwrite the one-time result during recovery.
		return isUnrevisionedBootstrapPod(cluster, pod) && m.bootstrapHealthConfirmed(ctx, logger, cluster, pod)
	}
	if cluster.Status.SelfInitialized || (cluster.Spec.SelfInit != nil && cluster.Spec.SelfInit.Enabled) {
		emitNormalEvent(m.recorder, cluster, ReasonInitStarted, "Self-initialization in progress for cluster %s", cluster.Name)
	}
	return m.selfInitConfirmed(ctx, logger, cluster, pod)
}

func (m *Manager) loadInitializationPod(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (*corev1.Pod, *recon.Result, error) {
	pod, err := m.findBootstrapPod(ctx, cluster)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to find bootstrap voter Pod for OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}

	if pod == nil {
		logger.Info("Waiting for a verified bootstrap voter Pod with creation provenance")
		result := recon.Result{RequeueAfter: constants.RequeueShort}
		return nil, &result, nil
	}

	logger.Info("Found pod for initialization", "pod", pod.Name, "phase", pod.Status.Phase)
	if !isContainerRunning(pod) {
		logContainerNotReady(logger, pod)
		logger.Info("Container not ready for initialization yet; waiting", "pod", pod.Name, "phase", pod.Status.Phase)
		result := recon.Result{RequeueAfter: constants.RequeueShort}
		return nil, &result, nil
	}

	return pod, nil, nil
}

// selfInitConfirmed uses one observation of the verified voter. Readiness can
// refer to an earlier state and cannot fill gaps in service registration.
func (m *Manager) selfInitConfirmed(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pod *corev1.Pod,
) bool {
	_, hasInit := pod.Labels[portopenbao.LabelInitialized]
	_, hasSeal := pod.Labels[portopenbao.LabelSealed]
	// Fresh restore targets omit service registration until handoff.
	if cluster.Annotations[constants.AnnotationRestoreOrigin] == "" && (hasInit || hasSeal) {
		initialized, initKnown, initErr := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelInitialized)
		sealed, sealKnown, sealErr := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelSealed)
		if initErr != nil || sealErr != nil || !initKnown || !sealKnown {
			logger.Info("Waiting for valid OpenBao initialization and seal labels", "pod", pod.Name)
			return false
		}
		if !initialized {
			return false
		}
		if !sealed {
			return true
		}
		// Registration can retry an older sealed=true update after unseal.
		// Require both states from live health before overriding that label.
	}

	return m.bootstrapHealthConfirmed(ctx, logger, cluster, pod)
}

func (m *Manager) bootstrapHealthConfirmed(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pod *corev1.Pod,
) bool {
	client, err := m.newOpenBaoClient(ctx, cluster, pod)
	if err != nil {
		logger.Info("Waiting for the bootstrap health client", "pod", pod.Name, "error", err)
		return false
	}
	confirmed, err := m.confirmSelfInitHealth(ctx, cluster, pod, client.SelfInitHealth)
	if err != nil {
		logger.Info("Bootstrap health observation failed, will retry", "pod", pod.Name, "error", err)
		return false
	}
	return confirmed
}

func (m *Manager) recordSelfInitCompletion(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) {
	cluster.Status.Initialized = true
	cluster.Status.SelfInitialized = true

	if err := m.raftRuntime.ReconcileAutopilotConfig(ctx, logger, cluster); err != nil {
		if operatorerrors.IsTransient(err) {
			logger.V(1).Info("Raft Autopilot configuration not ready for self-init cluster; will retry via reconciler", "error", err)
		} else {
			logger.Error(err, "Failed to configure Raft Autopilot for self-init cluster; will retry via reconciler")
		}
	}
	emitNormalEvent(m.recorder, cluster, ReasonInitCompleted, "Self-initialization completed for cluster %s", cluster.Name)
}

func (m *Manager) observeSelfInitConfig(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*corev1.ConfigMap, bool, error) {
	if m.clientset == nil {
		return nil, false, fmt.Errorf("kubernetes clientset is required to %s", selfInitConfigMapUpdateReason)
	}
	name := resourceidentity.ConfigInitMapName(cluster)
	cm, err := m.clientset.CoreV1().ConfigMaps(cluster.Namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, operatorerrors.WrapTransientKubernetesAPI(
			fmt.Errorf("read self-init ConfigMap %s/%s: %w", cluster.Namespace, name, err),
		)
	}
	completed, err := resourceownership.CheckSelfInitCompletionMarker(selfInitConfigMapUpdateReason, cm, cluster)
	return cm, completed, err
}

func (m *Manager) retireSelfInitRequests(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	configMap *corev1.ConfigMap,
) error {
	if err := resourceownership.RequireManagedControllerOwnerProof(
		selfInitConfigMapUpdateReason, configMap, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"),
	); err != nil {
		return err
	}

	updated := configMap.DeepCopy()
	updated.Data = map[string]string{
		constants.OpenBaoConfigFileName: constants.CompletedSelfInitConfig,
	}
	if _, err := m.clientset.CoreV1().ConfigMaps(cluster.Namespace).Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
		return operatorerrors.WrapTransientKubernetesAPI(
			fmt.Errorf("failed to update self-init ConfigMap %s/%s while completing self-init: %w", cluster.Namespace, configMap.Name, err),
		)
	}

	logger.Info("Reconciled inert self-init ConfigMap after self-initialization completed", "configmap", configMap.Name)
	return nil
}

func (m *Manager) reconcileOperatorInit(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pod *corev1.Pod,
	selfInitEnabled bool,
) (recon.Result, error) {
	// Legacy operator-driven init addressed only the unrevisioned voter. Do
	// not enable it for revisioned voters while day-2 Autopilot still sends
	// legacy root tokens through Service routing.
	if !isUnrevisionedBootstrapPod(cluster, pod) {
		logger.Info("Waiting for an unrevisioned voter for legacy operator-driven initialization", "pod", pod.Name)
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}

	if result := m.ensureTLSServerSecretReady(ctx, logger, cluster, pod); result != nil {
		return *result, nil
	}

	logger.Info("Attempting to initialize OpenBao cluster using HTTP API")
	emitNormalEvent(m.recorder, cluster, ReasonInitStarted, "Operator initialization started for cluster %s", cluster.Name)

	logging.LogAuditEvent(logger, logging.EventInitStarted, map[string]string{
		"cluster_namespace": cluster.Namespace,
		"cluster_name":      cluster.Name,
		"self_init_enabled": fmt.Sprintf("%t", selfInitEnabled),
	})

	if err := m.initializeCluster(ctx, logger, cluster, pod); err != nil {
		if operatorerrors.IsTransient(err) {
			logger.Info("Initialization will be retried on next reconcile", "cluster", cluster.Name)
			return recon.Result{RequeueAfter: constants.RequeueShort}, nil
		}

		logger.Error(err, "Failed to initialize OpenBao cluster")
		logging.LogAuditEvent(logger, logging.EventInitFailed, map[string]string{
			"cluster_namespace": cluster.Namespace,
			"cluster_name":      cluster.Name,
			"error":             err.Error(),
		})
		emitWarningEvent(m.recorder, cluster, ReasonInitFailed, "Initialization failed for cluster %s: %v", cluster.Name, err)
		return recon.Result{}, fmt.Errorf("failed to initialize OpenBao cluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}

	m.recordOperatorInitCompletion(logger, cluster, selfInitEnabled)
	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
}

func (m *Manager) recordOperatorInitCompletion(logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, selfInitEnabled bool) {
	cluster.Status.Initialized = true
	logger.Info("OpenBao cluster initialized successfully via HTTP API")

	logging.LogAuditEvent(logger, logging.EventInitCompleted, map[string]string{
		"cluster_namespace": cluster.Namespace,
		"cluster_name":      cluster.Name,
		"self_init_enabled": fmt.Sprintf("%t", selfInitEnabled),
	})
	emitNormalEvent(m.recorder, cluster, ReasonInitCompleted, "Initialization completed for cluster %s", cluster.Name)
}

func (m *Manager) ensureTLSServerSecretReady(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pod *corev1.Pod,
) *recon.Result {
	tlsServerSecretName := cluster.Name + constants.SuffixTLSServer
	_, err := m.clientset.CoreV1().Secrets(cluster.Namespace).Get(ctx, tlsServerSecretName, metav1.GetOptions{})
	if err == nil {
		return nil
	}

	if apierrors.IsNotFound(err) {
		logger.Info("TLS server Secret not found yet; waiting for TLS reconciliation", "pod", pod.Name, "secret", tlsServerSecretName)
		result := recon.Result{RequeueAfter: constants.RequeueShort}
		return &result
	}

	logger.Info("Failed to check TLS server Secret (will retry)", "pod", pod.Name, "secret", tlsServerSecretName, "error", err)
	result := recon.Result{RequeueAfter: constants.RequeueShort}
	return &result
}
