package networking

import (
	"cmp"
	"context"
	"fmt"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
)

type optionalResourceOptions struct {
	kind       string
	apiVersion string
	enabled    bool
	name       client.ObjectKey
	logger     logr.Logger
	logKey     string

	deleteDisabledMsg string
	deleteInvalidMsg  string

	newEmpty     func() client.Object
	buildDesired func() (client.Object, bool, error)

	degradeOnCRDMissing bool
	ignoreCRDMissing    bool
}

func (m *Manager) reconcileOptionalResource(
	ctx context.Context, cluster *api.OpenBaoCluster, opts optionalResourceOptions,
) error {
	if !opts.enabled {
		return m.deleteOptionalResource(ctx, cluster, opts, opts.deleteDisabledMsg, allowMissingAPIOnReadOrDelete)
	}

	desired, valid, err := opts.buildDesired()
	if err != nil {
		return err
	}
	if !valid || desired == nil {
		return m.deleteOptionalResource(ctx, cluster, opts, opts.deleteInvalidMsg, allowMissingAPIOnReadOrDelete)
	}

	gvk := schema.FromAPIVersionAndKind(opts.apiVersion, opts.kind)
	desired.GetObjectKind().SetGroupVersionKind(gvk)

	if err := m.applyResource(ctx, desired, cluster); err != nil {
		if operatorerrors.IsCRDMissingError(err) || apierrors.IsNotFound(err) {
			if opts.ignoreCRDMissing {
				opts.logger.V(1).Info("Optional resource CRD missing; skipping reconciliation",
					"kind", opts.kind, "name", opts.name.Name)
				return nil
			}
			if opts.degradeOnCRDMissing {
				return ErrGatewayAPIMissing
			}
		}
		return fmt.Errorf("failed to ensure %s %s: %w", opts.kind, opts.name, err)
	}

	return nil
}

// Cleanup ignores Kubernetes NotFound on both requests. For other discovery
// failures, passthrough tolerates a missing BackendTLSPolicy API only on read.
// Core ConfigMaps require the API on both requests.
type missingAPIPolicy int

const (
	requireAPI missingAPIPolicy = iota
	allowMissingAPIOnRead
	allowMissingAPIOnReadOrDelete
)

func (m *Manager) deleteOptionalResource(ctx context.Context, cluster *api.OpenBaoCluster,
	opts optionalResourceOptions, msg string, missing missingAPIPolicy,
) error {
	obj := opts.newEmpty()
	if obj == nil {
		return fmt.Errorf("optional %s %s: newEmpty returned nil", opts.kind, opts.name)
	}
	if err := m.reader.Get(ctx, opts.name, obj); err != nil {
		if ignoreCleanupError(err, missing != requireAPI) {
			return nil
		}
		return fmt.Errorf("failed to get %s %s: %w", opts.kind, opts.name, err)
	}
	match, err := deletePreconditions(obj, cluster, opts.kind)
	if err != nil {
		return err
	}
	if msg != "" {
		opts.logger.Info(msg, cmp.Or(opts.logKey, "name"), opts.name.Name)
	}
	if err := m.client.Delete(ctx, obj, match); err != nil {
		if ignoreCleanupError(err, missing == allowMissingAPIOnReadOrDelete) {
			return nil
		}
		return fmt.Errorf("failed to delete %s %s: %w", opts.kind, opts.name, err)
	}
	return nil
}

func ignoreCleanupError(err error, allowMissingAPI bool) bool {
	return apierrors.IsNotFound(err) || (allowMissingAPI && operatorerrors.IsCRDMissingError(err))
}
