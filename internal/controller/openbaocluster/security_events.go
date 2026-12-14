package openbaocluster

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	appopenbaocluster "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/admission"
)

type securityWarning struct {
	annotationKey string
	eventType     string
	reason        string
	message       string
}

func (r *OpenBaoClusterReconciler) emitSecurityWarningEvents(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if r.Recorder == nil {
		return nil
	}

	now := time.Now().UTC()
	current := cluster
	refresh := func() error {
		reader := r.APIReader
		if reader == nil {
			reader = r.Client
		}
		var live openbaov1alpha1.OpenBaoCluster
		if err := reader.Get(ctx, client.ObjectKeyFromObject(cluster), &live); err != nil {
			return err
		}
		if live.UID != cluster.UID || live.Generation != cluster.Generation || !live.DeletionTimestamp.IsZero() {
			return fmt.Errorf("cluster changed before recording warning timestamps")
		}
		current = &live
		return nil
	}
	var pending []securityWarning
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if current == nil {
			if err := refresh(); err != nil {
				return err
			}
		}
		pending = dueSecurityWarnings(current, now)
		if len(pending) == 0 {
			return nil
		}
		updated := current.DeepCopy()
		if updated.Annotations == nil {
			updated.Annotations = make(map[string]string)
		}
		for _, warning := range pending {
			updated.Annotations[warning.annotationKey] = now.Format(time.RFC3339Nano)
		}
		patch := client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{})
		if err := r.Patch(ctx, updated, patch); err != nil {
			current = nil
			cause, ok := apierrors.StatusCause(err, metav1.CauseTypeTooLong)
			if !apierrors.IsInvalid(err) || !ok || cause.Field != "metadata.annotations" {
				return err
			}
			// The API server rejected the timestamps. Check the target and
			// any concurrent timestamps before queuing unthrottled warnings.
			if refreshErr := refresh(); refreshErr != nil {
				return refreshErr
			}
			pending = dueSecurityWarnings(current, now)
			logger.Error(err, "Warning timestamps exceed the annotation limit. Warnings can repeat")
			return nil
		}
		// Only an uncontested patch can advance the original observation.
		// Status must validate its own projection after a concurrent edit.
		if current == cluster && updated.UID == cluster.UID && updated.Generation == cluster.Generation {
			cluster.Annotations = updated.Annotations
			cluster.ResourceVersion = updated.ResourceVersion
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to persist security warning timestamps on OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}
	for _, warning := range pending {
		r.Recorder.Eventf(current, nil, warning.eventType, warning.reason, warning.reason, "%s", warning.message)
	}
	if len(pending) > 0 {
		logger.V(1).Info("Emitted security warning events", "count", len(pending))
	}
	return nil
}

func dueSecurityWarnings(cluster *openbaov1alpha1.OpenBaoCluster, now time.Time) []securityWarning {
	var pending []securityWarning
	maybeEvent := func(annotationKey, eventType, reason, message string) {
		if shouldEmitSecurityWarning(cluster.Annotations, annotationKey, now) {
			pending = append(pending, securityWarning{annotationKey, eventType, reason, message})
		}
	}
	maybeWarn := func(annotationKey, reason, message string) {
		maybeEvent(annotationKey, corev1.EventTypeWarning, reason, message)
	}

	if cluster.Spec.Profile == "" {
		maybeWarn(annotationLastProfileNotSetWarning, ReasonProfileNotSet, "spec.profile is not set; reconciliation is blocked until spec.profile is explicitly set to Hardened or Development")
	}

	if cluster.Spec.Profile == openbaov1alpha1.ProfileDevelopment {
		maybeWarn(annotationLastDevelopmentWarning, ReasonDevelopmentProfile, "Cluster is using Development profile; this is not suitable for production")
	}

	if admission.UnsafeAdmissionDisabled() {
		maybeWarn(annotationLastUnsafeAdmissionWarning, ReasonUnsafeAdmissionDisabled, "Unsafe admission mode is active; required admission guardrails are not enforced and Hardened clusters are not production-ready")
	}

	if appopenbaocluster.IsStaticUnseal(cluster) {
		maybeWarn(annotationLastStaticUnsealWarning, ReasonStaticUnsealInUse, "Cluster is using static auto-unseal; the unseal key is stored in a Kubernetes Secret and is not suitable for production without etcd encryption at rest and strict RBAC")
	}

	selfInitEnabled := cluster.Spec.SelfInit != nil && cluster.Spec.SelfInit.Enabled
	if !selfInitEnabled {
		maybeWarn(annotationLastRootTokenWarning, ReasonRootTokenStored, "SelfInit is disabled; the operator will store a root token in a Kubernetes Secret during bootstrap, which is not suitable for production")
	}

	if message, ok := appopenbaocluster.AmbientCloudUnsealIdentityMessage(cluster); ok {
		maybeEvent(
			annotationLastAmbientUnsealNote,
			corev1.EventTypeNormal,
			ReasonAmbientUnsealIdentity,
			message,
		)
	}

	return pending
}

func shouldEmitSecurityWarning(annotations map[string]string, annotationKey string, now time.Time) bool {
	if len(annotations) == 0 {
		return true
	}

	raw, ok := annotations[annotationKey]
	if !ok || strings.TrimSpace(raw) == "" {
		return true
	}

	last, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return true
	}

	return now.Sub(last) >= securityWarningInterval
}
