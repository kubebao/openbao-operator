package statusapply

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

// WriteOutcome distinguishes a failed write from a lost response or a failed
// read after an acknowledged write.
type WriteOutcome int

const (
	NotWritten WriteOutcome = iota
	WriteUnconfirmed
	WriteAccepted
)

// OpenBaoClusterAdminOpsStatusMutator updates adminops-owned status fields on
// the provided desired cluster object before the apply is persisted.
type OpenBaoClusterAdminOpsStatusMutator func(*openbaov1alpha1.OpenBaoCluster) error

// MutateAndApplyOpenBaoClusterAdminOpsStatusWithReader safely persists the full
// adminops status plane with a read-mutate-apply flow using reader for
// read-before-write and read-after-write freshness. A resource-version conflict
// repeats the fresh read and mutation before another apply attempt. Callers
// should pass an uncached APIReader when immediate apiserver visibility matters.
// The result is the object read after the apply, which can include concurrent
// updates. Every read must match the observed cluster UID. The write outcome
// is independent of the subsequent read.
func MutateAndApplyOpenBaoClusterAdminOpsStatusWithReader(
	ctx context.Context,
	reader client.Reader,
	c client.Client,
	observed *openbaov1alpha1.OpenBaoCluster,
	mutate OpenBaoClusterAdminOpsStatusMutator,
	opts OpenBaoClusterAdminOpsStatusApplyOptions,
) (*openbaov1alpha1.OpenBaoCluster, WriteOutcome, error) {
	return mutateAdminOpsStatus(ctx, reader, c, observed, mutate, func(current, desired *openbaov1alpha1.OpenBaoCluster) error {
		// The mutation supplies status. The read supplies the write precondition.
		current.Status = desired.Status
		return ApplyOpenBaoClusterAdminOpsStatus(ctx, c, current, opts)
	})
}

// MutateAndPatchRollingCheckpointWithReader writes a rolling checkpoint with
// the same conflict and read-back checks as the AdminOps apply path. Omitting
// a field from an apply cannot reliably clear a value owned by another writer.
// The write outcome is independent of the subsequent read.
func MutateAndPatchRollingCheckpointWithReader(
	ctx context.Context,
	reader client.Reader,
	c client.Client,
	observed *openbaov1alpha1.OpenBaoCluster,
	mutate OpenBaoClusterAdminOpsStatusMutator,
) (*openbaov1alpha1.OpenBaoCluster, WriteOutcome, error) {
	return mutateAdminOpsStatus(ctx, reader, c, observed, mutate, func(current, desired *openbaov1alpha1.OpenBaoCluster) error {
		next := current.DeepCopy()
		next.Status.SetRollingPreparation(desired.Status.RollingPreparation())
		next.Status.Upgrade = desired.Status.Upgrade
		next.Status.Operations = desired.Status.Operations
		if requests := desired.Status.UpgradeRequests; requests != nil {
			if next.Status.UpgradeRequests == nil {
				next.Status.UpgradeRequests = &openbaov1alpha1.UpgradeRequestStatus{}
			}
			next.Status.UpgradeRequests.LastHandledRetry = requests.LastHandledRetry
		}
		patch := client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{})
		return c.Status().Patch(ctx, next, patch, client.FieldOwner(constants.FieldOwnerAdminOpsStatus))
	})
}

func mutateAdminOpsStatus(
	ctx context.Context,
	reader client.Reader,
	c client.Client,
	observed *openbaov1alpha1.OpenBaoCluster,
	mutate OpenBaoClusterAdminOpsStatusMutator,
	write func(current, desired *openbaov1alpha1.OpenBaoCluster) error,
) (*openbaov1alpha1.OpenBaoCluster, WriteOutcome, error) {
	if c == nil {
		return nil, NotWritten, fmt.Errorf("client is required")
	}
	if observed == nil || observed.Name == "" {
		return nil, NotWritten, fmt.Errorf("cluster name is required")
	}
	if mutate == nil {
		return nil, NotWritten, fmt.Errorf("mutate function is required")
	}
	if reader == nil {
		reader = c
	}

	key, uid := client.ObjectKeyFromObject(observed), observed.UID
	read := func() (*openbaov1alpha1.OpenBaoCluster, error) {
		var current openbaov1alpha1.OpenBaoCluster
		if err := reader.Get(ctx, key, &current); err != nil {
			return nil, err
		}
		if current.UID != uid {
			return nil, fmt.Errorf("cluster UID changed")
		}
		if current.ResourceVersion == "" {
			return nil, fmt.Errorf("cluster resource version is missing")
		}
		return &current, nil
	}

	var outcome WriteOutcome
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		outcome = NotWritten
		current, err := read()
		if err != nil {
			return fmt.Errorf("read cluster before adminops status write: %w", err)
		}

		desired := current.DeepCopy()
		if err := mutate(desired); err != nil {
			return err
		}

		// Only the write can leave the outcome unknown. A client error
		// response, including a version conflict, rejects this attempt.
		err = write(current, desired)
		var status apierrors.APIStatus
		if err != nil && (!errors.As(err, &status) || status.Status().Code >= 500) {
			outcome = WriteUnconfirmed
		}
		return err
	}); err != nil {
		return nil, outcome, fmt.Errorf("failed to write adminops status for cluster %s/%s: %w", key.Namespace, key.Name, err)
	}

	updated, err := read()
	if err != nil {
		return nil, WriteAccepted, fmt.Errorf("failed to get cluster %s/%s after adminops status write: %w", key.Namespace, key.Name, err)
	}
	return updated, WriteAccepted, nil
}
