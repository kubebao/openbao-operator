package workload

import (
	"context"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

// BlueGreenRuntime defines infrastructure operations needed by the blue/green strategy manager.
type BlueGreenRuntime interface {
	EnsureBlueGreenStatus(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster)
	CheckGreenTemplate(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, set *appsv1.StatefulSet, configContent, image, initImage string) error
	EnsureStatefulSetWithRevision(
		ctx context.Context,
		logger logr.Logger,
		cluster *openbaov1alpha1.OpenBaoCluster,
		configContent string,
		verifiedImageDigest string,
		verifiedInitContainerDigest string,
		revision string,
		disableSelfInit bool,
	) error
}
