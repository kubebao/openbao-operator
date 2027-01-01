package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portsecurity "github.com/kubebao/openbao-operator/internal/port/security"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

type imageVerificationOptions struct {
	enabled              bool
	imageRef             string
	failurePolicy        string
	failureReason        string
	failureMessagePrefix string
	successMessage       string
}

type resolvedInfraImages struct {
	mainSource string
	mainImage  string
	initImage  string
}

func (r *infraReconciler) verifyImageDigestWithPolicy(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	opts imageVerificationOptions,
	verify func(ctx context.Context) (string, error),
) (string, error) {
	if !opts.enabled {
		return "", nil
	}
	imageRef := strings.TrimSpace(opts.imageRef)
	if imageRef == "" {
		return "", nil
	}
	if verify == nil {
		return "", fmt.Errorf("verify function is required")
	}

	verifyCtx, cancel := context.WithTimeout(ctx, infraImageVerificationTimeout)
	defer cancel()

	digest, err := verify(verifyCtx)
	if err == nil {
		logger.V(1).Info(opts.successMessage, "digest", digest)
		return digest, nil
	}

	if opts.failurePolicy == constants.ImageVerificationFailurePolicyBlock {
		return "", operatorerrors.WithReason(opts.failureReason, fmt.Errorf("%s (policy=Block): %w", opts.failureMessagePrefix, err))
	}

	logger.Error(err, opts.failureMessagePrefix+" but proceeding due to Warn policy", "image", imageRef)
	if r.deps.Events.Recorder != nil {
		r.deps.Events.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, opts.failureReason, opts.failureReason, "%s but proceeding due to Warn policy: %v", opts.failureMessagePrefix, err)
	}
	return "", nil
}

func (r *infraReconciler) verifyMainImageDigest(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, imageRef string) (string, error) {
	opts := imageVerificationOptions{
		enabled:              portsecurity.IsMainImageVerificationEnabled(cluster),
		imageRef:             imageRef,
		failurePolicy:        portsecurity.FailurePolicy(cluster.Spec.ImageVerification),
		failureReason:        constants.ReasonImageVerificationFailed,
		failureMessagePrefix: "Image verification failed",
		successMessage:       "Image verified successfully, using digest",
	}

	return r.verifyImageDigestWithPolicy(ctx, logger, cluster, opts, func(ctx context.Context) (string, error) {
		return portsecurity.VerifyImageForCluster(ctx, r.deps.ImageVerification.ImageVerifier, cluster, imageRef)
	})
}

func (r *infraReconciler) verifyInitContainerImageDigest(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, imageRef string) (string, error) {
	opts := imageVerificationOptions{
		enabled:              portsecurity.IsOperatorImageVerificationEnabled(cluster),
		imageRef:             imageRef,
		failurePolicy:        portsecurity.FailurePolicy(cluster.Spec.OperatorImageVerification),
		failureReason:        constants.ReasonInitContainerImageVerificationFailed,
		failureMessagePrefix: "Init container image verification failed",
		successMessage:       "Operator image verified successfully",
	}
	return r.verifyImageDigestWithPolicy(ctx, logger, cluster, opts, func(ctx context.Context) (string, error) {
		return portsecurity.VerifyOperatorImageForCluster(ctx, r.deps.ImageVerification.OperatorImageVerifier, cluster, imageRef)
	})
}

func (r *infraReconciler) resolveVerifiedImages(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (resolvedInfraImages, error) {
	targetImage := portworkload.RollingInputsFor(cluster).ServerImage()

	verifiedMainImage, err := r.verifyMainImageDigest(ctx, logger, cluster, targetImage)
	if err != nil {
		return resolvedInfraImages{}, err
	}
	if strings.TrimSpace(verifiedMainImage) == "" {
		verifiedMainImage = targetImage
	}

	initImage, err := portworkload.ResolveInitContainerImage(cluster.Spec.InitContainer)
	if err != nil {
		return resolvedInfraImages{}, err
	}

	initImage = strings.TrimSpace(initImage)
	verifiedInitImage, err := r.verifyInitContainerImageDigest(ctx, logger, cluster, initImage)
	if err != nil {
		return resolvedInfraImages{}, err
	}
	if strings.TrimSpace(verifiedInitImage) == "" {
		verifiedInitImage = initImage
	}

	return resolvedInfraImages{
		mainSource: targetImage,
		mainImage:  verifiedMainImage,
		initImage:  verifiedInitImage,
	}, nil
}

// A later request can select different images. Apply the live policy to
// the accepted images and share only this pass's result with Operations.
func (r *infraReconciler) verifyPublishedImages(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, accepted *openbaov1alpha1.RollingUpgradeInputs) error {
	_, mainErr := r.verifyMainImageDigest(ctx, logger, cluster, accepted.ResolvedImage)
	_, initErr := r.verifyInitContainerImageDigest(ctx, logger, cluster, accepted.ResolvedInitImage)
	if err := errors.Join(mainErr, initErr); err != nil {
		return err
	}
	if r.next != nil {
		r.next.RecordVerifiedPublication(cluster)
	}
	return nil
}
