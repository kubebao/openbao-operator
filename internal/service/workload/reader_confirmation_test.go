package workload

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestReaderWithdrawalVersionEvidence(t *testing.T) {
	const (
		build      = "2.7.3+build.5"
		prerelease = "2.7.3-build.5"
	)
	unavailable := errors.New("reader unavailable")
	for _, tt := range []struct {
		name, current, full string
		readErr             error
		allow               bool
	}{
		{"build", build, "v" + build, nil, true},
		{"prerelease", prerelease, prerelease, nil, true},
		{"build label matches a prerelease", build, prerelease, nil, false},
		{"prerelease label matches a build", prerelease, build, nil, false},
		{"no server version", build, "", nil, false},
		{"unavailable", build, "", unavailable, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &api.OpenBaoCluster{}
			cluster.Status.CurrentVersion = tt.current
			reader := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "bao-read-1", Labels: map[string]string{
				portopenbao.LabelVersion: prerelease,
			}}}
			require.True(t, portopenbao.MatchesVersionLabel(prerelease, tt.current))
			pods := []*corev1.Pod{nil, reader}
			m := &Manager{}
			require.ErrorIs(t, m.verifyReaderVersions(t.Context(), cluster, pods), portworkload.ErrVoterTemplateRolloutPending)
			checked := false
			m.WithPodVersionReader(func(ctx context.Context, _ client.Reader, c *api.OpenBaoCluster, name string) (string, error) {
				require.Same(t, cluster, c)
				require.Equal(t, reader.Name, name)
				_, bounded := ctx.Deadline()
				require.True(t, bounded)
				checked = true
				return tt.full, tt.readErr
			})
			err := m.verifyReaderVersions(t.Context(), cluster, pods)
			require.True(t, checked)
			switch {
			case tt.allow:
				require.NoError(t, err)
			case tt.readErr != nil:
				require.ErrorIs(t, err, tt.readErr)
			default:
				require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending)
			}
		})
	}
}

func TestReaderWithdrawalRechecksEachOrdinal(t *testing.T) {
	reads := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "bao-read", Namespace: "test"}}
	reads.Spec.Replicas = ptr.To(int32(1))
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: reads.Namespace, Name: reads.Name + "-0", UID: "reader", ResourceVersion: "11"}}
	for _, change := range []string{"unchanged", "still missing", "created", "removed", "replaced", "updated", "unchecked"} {
		t.Run(change, func(t *testing.T) {
			before, live := []*corev1.Pod{pod}, pod.DeepCopy()
			switch change {
			case "still missing":
				before[0], live = nil, nil
			case "created":
				before[0] = nil
			case "removed":
				live = nil
			case "replaced":
				live.UID = "replacement-reader"
			case "updated":
				live.ResourceVersion = "12"
			case "unchecked":
				before = nil
			}
			builder := fake.NewClientBuilder().WithScheme(testScheme)
			if live != nil {
				builder.WithObjects(live)
			}
			m := &Manager{reader: builder.Build()}
			err := m.recheckReaderPods(t.Context(), reads, before)
			if change == "unchanged" || change == "still missing" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending)
			}
		})
	}
}
