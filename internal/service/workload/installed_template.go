package workload

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	appsv1 "k8s.io/api/apps/v1"
	equality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

// CheckGreenTemplate verifies the admitted template and the configuration it
// mounts. If it restores a missing key, the next pass verifies the result.
func (m *Manager) CheckGreenTemplate(ctx context.Context, c *api.OpenBaoCluster, set *appsv1.StatefulSet, content, image, initImage string) error {
	if set == nil || c.Status.BlueGreen == nil || c.Status.BlueGreen.GreenRevision == "" {
		return fmt.Errorf("missing Green voter pool")
	}
	if err := resourceownership.RequireOwnerProof("verify Green template", set, c); err != nil {
		return err
	}
	spec := revisionSpec(c, image, initImage, c.Status.BlueGreen.GreenRevision, true)
	if err := m.checkGreenIdentity(ctx, c, spec, content, set); err != nil {
		return err
	}
	_, ok, err := m.readMountedConfig(ctx, c, set, configMapNameForSpec(c, spec), func() (string, error) {
		if content == "" || configChanged(set, content) {
			return "", portworkload.ErrVoterRolloutWaiting
		}
		if err := m.confirmGreenRepair(ctx, c, set); err != nil {
			return "", err
		}
		return content, nil
	})
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("the Green StatefulSet %s does not mount the accepted configuration", set.Name)
	}
	return nil
}

func (m *Manager) checkGreenIdentity(ctx context.Context, c *api.OpenBaoCluster, spec StatefulSetSpec, content string, set *appsv1.StatefulSet) error {
	if committed := c.Status.BlueGreen.Commitment; committed != nil && committed.GreenTemplateHash != "" {
		fingerprint, err := portworkload.TemplateFingerprint(&set.Spec.Template)
		if err != nil {
			return err
		}
		if committed.GreenUID == "" || committed.GreenUID != set.UID || fingerprint != committed.GreenTemplateHash {
			return fmt.Errorf("the installed Green template changed")
		}
		return nil
	}
	key, err := m.resolveStaticUnsealSource(ctx, logr.Discard(), c, set, spec)
	if err != nil {
		return err
	}
	spec.staticUnsealSecret = key
	desired, err := buildStatefulSetForSpec(c, content, true, spec, m.platform)
	if err != nil {
		return err
	}
	if !matchesInstalledTemplate(c, spec, desired, set) {
		return fmt.Errorf("the Green StatefulSet %s differs from the accepted template", set.Name)
	}
	return nil
}

// A missing projection can block replacement Pods. Restore the exact
// mounted bytes only while this upgrade still owns the same revision.
func (m *Manager) confirmGreenRepair(ctx context.Context, c *api.OpenBaoCluster, set *appsv1.StatefulSet) error {
	if err := m.confirmPoolSnapshot(ctx, set); err != nil {
		return err
	}
	live := &api.OpenBaoCluster{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(c), live); err != nil {
		return err
	}
	lock := live.Status.OperationLock
	if live.UID != c.UID || live.Generation != c.Generation || !portworkload.RepairAllowed(live) ||
		lock == nil || lock.Operation != api.ClusterOperationUpgrade || lock.Holder != constants.UpgradeLockHolder || !lock.SameReservation(c.Status.OperationLock) ||
		!sameGreenWorkload(c.Status.BlueGreen, live.Status.BlueGreen, set) {
		return portworkload.ErrVoterRolloutWaiting
	}
	return nil
}

func sameGreenWorkload(before, now *api.BlueGreenStatus, set *appsv1.StatefulSet) bool {
	return now != nil && now.OperationID != "" && now.OperationID == before.OperationID &&
		now.Phase == before.Phase && now.GreenRevision == before.GreenRevision && now.Commitment != nil && before.Commitment != nil &&
		now.Commitment.TargetHash != "" && now.Commitment.TargetHash == before.Commitment.TargetHash &&
		now.Commitment.GreenTemplateHash == before.Commitment.GreenTemplateHash && now.Commitment.GreenUID == before.Commitment.GreenUID &&
		(now.Commitment.GreenUID == "" || now.Commitment.GreenUID == set.UID)
}

// Compare a fresh render with the stored template before copying any locked
// fields from the existing StatefulSet. Preserve only the bootstrap identity
// and the format of the configuration key chosen at first publication.
func matchesInstalledTemplate(c *api.OpenBaoCluster, spec StatefulSetSpec, desired, actual *appsv1.StatefulSet) bool {
	if actual.Name != desired.Name || actual.Namespace != c.Namespace || !ptr.Equal(actual.Spec.Replicas, desired.Spec.Replicas) || actual.Spec.ServiceName != desired.Spec.ServiceName {
		return false
	}
	if c.Annotations[constants.AnnotationRestoreOrigin] == "" {
		bindConfig(actual, desired, configMapNameForSpec(c, spec))
	}
	expected := &desired.Spec.Template
	if id := actual.Annotations[constants.AnnotationBootstrapCreationID]; id != "" {
		expected.Annotations[constants.AnnotationBootstrapCreationID] = id
	}
	return equality.Semantic.DeepEqual(portworkload.StoredTemplate(expected), portworkload.StoredTemplate(&actual.Spec.Template))
}
