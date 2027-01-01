package workload

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestLegacyOnDeleteHoldRequiresRecoveryBeforeMigration(t *testing.T) {
	for _, marker := range []string{constants.AnnotationVoterTemplateRepair, constants.AnnotationVoterRetryReset} {
		t.Run(marker, func(t *testing.T) {
			m, c, sts, _ := voterTemplateFixture(t)
			sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
			sts.Annotations[marker] = "legacy"
			held, err := m.AdoptVoters(t.Context(), c, sts)
			require.True(t, held)
			require.ErrorContains(t, err, "previous controller")
			require.True(t, VoterRolloutOwnsReplacements(c, sts))
		})
	}
}
