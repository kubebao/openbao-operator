package openbaocluster

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	bao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

func (f *scaleDownResumeFixture) freezeVoters() {
	f.cluster.Generation = 2
	f.cluster.Status.CurrentVersion = "2.6.3"
	sts := f.voters
	sts.Status.UpdateRevision = "pending-version"
	sts.Annotations[constants.AnnotationClusterGeneration] = "2"
	sts.Annotations[constants.AnnotationVoterRolloutTemplate] = strings.Repeat("a", 64)
	sts.Annotations[constants.AnnotationResolvedMainImage] = f.cluster.Spec.Image
	sts.Annotations[constants.AnnotationVoterTemplateVersion] = f.cluster.Spec.Version
	sts.Spec.Template.Spec.Containers[0].Name = constants.ContainerBao
	sts.Spec.Template.Spec.Containers[0].Image = f.cluster.Spec.Image
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
		Type:          appsv1.RollingUpdateStatefulSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(3))},
	}
}

func TestScaleDownResumeFrozenVoterUpgrade(t *testing.T) {
	const unchanged = "unchanged frozen publication"
	const draining = "read pool removed from spec"
	for _, change := range []string{
		unchanged, draining, "draining reader missing from Raft",
		"ordinary rollout", "active upgrade", "new generation", "unobserved generation",
		"released partition", "one updated", "deferred template", "repair", "retry", "missing template",
		"wrong image", "wrong version", "another voter unavailable", "victim ready", "stale victim", "missing retained member",
		"victim changes during observation", "version finishes during observation", "mixed read pool",
	} {
		t.Run(change, func(t *testing.T) {
			f := newScaleDownResumeFixture(t, false, 1)
			f.freezeVoters()
			sts := f.sts
			victim := scaleDownResumeVictim(t, f)
			victim.UID = "victim-uid"
			switch change {
			case draining:
				f.cluster.Spec.ReadReplicas = nil
			case "draining reader missing from Raft":
				f.cluster.Spec.ReadReplicas = nil
				f.membership.config.Config.Servers = f.membership.config.Config.Servers[:2]
			case "ordinary rollout":
				f.cluster.Status.CurrentVersion = f.cluster.Spec.Version
			case "active upgrade":
				f.cluster.Status.Upgrade = &api.UpgradeProgress{}
			case "new generation":
				f.cluster.Generation++
			case "unobserved generation":
				sts.Generation++
			case "released partition":
				*sts.Spec.UpdateStrategy.RollingUpdate.Partition--
			case "one updated":
				sts.Status.UpdatedReplicas++
			case "deferred template":
				sts.Annotations[constants.AnnotationVoterRolloutTemplate] = "deferred:" + sts.Annotations[constants.AnnotationVoterRolloutTemplate]
			case "repair":
				sts.Annotations[constants.AnnotationVoterTemplateRepair] = sts.Annotations[constants.AnnotationVoterRolloutTemplate]
			case "retry":
				sts.Annotations[constants.AnnotationVoterRetryHold] = "held"
			case "missing template":
				delete(sts.Annotations, constants.AnnotationVoterRolloutTemplate)
			case "wrong image":
				sts.Spec.Template.Spec.Containers[0].Image = "unpublished"
			case "wrong version":
				sts.Annotations[constants.AnnotationVoterTemplateVersion] = f.cluster.Status.CurrentVersion
			case "another voter unavailable":
				sts.Status.ReadyReplicas--
			case "victim ready":
				victim.Status.Conditions[0].Status = corev1.ConditionTrue
			case "stale victim":
				victim.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
			case "missing retained member":
				f.membership.config.Config.Servers = f.membership.config.Config.Servers[1:]
			case "mixed read pool":
				for _, obj := range f.objects {
					if reader, ok := obj.(*appsv1.StatefulSet); ok && reader.Name != sts.Name {
						reader.Status.UpdateRevision = "pending-version"
					}
				}
			}
			patches := 0
			c := f.client(t, interceptor.Funcs{Patch: func(
				ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption,
			) error {
				patches++
				return c.Patch(ctx, obj, patch, opts...)
			}})
			f.membership.read = func(call int) (*bao.RaftConfigurationResponse, error) {
				if call == 2 {
					switch change {
					case "victim changes during observation":
						pod := &corev1.Pod{}
						require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(victim), pod))
						pod.UID = "replacement"
						require.NoError(t, c.Update(t.Context(), pod))
					case "version finishes during observation":
						current := &api.OpenBaoCluster{}
						require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(f.cluster), current))
						current.Status.CurrentVersion = current.Spec.Version
						require.NoError(t, c.Status().Update(t.Context(), current))
					}
				}
				return f.membership.config, nil
			}
			r := &infraReconciler{deps: InfraDependencies{
				Kubernetes: InfraKubernetesRuntime{Client: c, APIReader: c},
				ScaleDown:  InfraScaleDownRuntime{Membership: f.membership},
			}}
			resumed, err := r.resumeRemovedPeerScaleDown(t.Context(), logr.Discard(), f.cluster, sts, f.desired, false)
			if change == unchanged || change == draining {
				require.NoError(t, err)
				require.True(t, resumed)
				require.Equal(t, 2, f.membership.calls)
				require.Equal(t, 2, f.membership.healthCalls)
				require.Equal(t, 1, patches)
			} else {
				require.Error(t, err)
				require.False(t, resumed)
				require.Zero(t, patches)
			}
		})
	}
}

func TestResumeReadScaleDownWithFrozenVoters(t *testing.T) {
	started := metav1.NewTime(time.Unix(100, 0))
	for _, tc := range []struct {
		name      string
		setup     func(*scaleDownResumeFixture)
		afterRaft func(client.Object)
		resume    bool
	}{
		{name: "initial checkpoint", resume: true},
		{name: "deferred edit after checkpoint", resume: true, setup: func(f *scaleDownResumeFixture) {
			f.cluster.Generation++
			f.cluster.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 180}}
		}},
		{name: "legacy checkpoint", resume: true, setup: func(f *scaleDownResumeFixture) {
			f.cluster.Status.Upgrade.ExecutionID = "legacy"
		}},
		{name: "new generation at legacy checkpoint", setup: func(f *scaleDownResumeFixture) {
			f.cluster.Status.Upgrade.ExecutionID = "legacy"
			f.cluster.Generation++
		}},
		{name: "new generation before checkpoint", setup: func(f *scaleDownResumeFixture) {
			f.cluster.Status.Upgrade = nil
			f.cluster.Generation++
		}},
		{name: "malformed binding", setup: func(f *scaleDownResumeFixture) { f.cluster.Status.Upgrade.ExecutionID = "vp1.bad" }},
		{name: "changed publication at current generation", setup: func(f *scaleDownResumeFixture) {
			f.voters.Spec.Template.Spec.Containers[0].Args = []string{"-log-level=debug"}
		}},
		{name: "changed publication with deferred edit", setup: func(f *scaleDownResumeFixture) {
			f.cluster.Generation++
			f.voters.Status.UpdateRevision = "different-voter-revision"
		}},
		{name: "publication predates checkpoint", setup: func(f *scaleDownResumeFixture) {
			f.voters.Annotations[constants.AnnotationClusterGeneration] = "1"
		}},
		{name: "changed requested image", setup: func(f *scaleDownResumeFixture) {
			f.cluster.Generation++
			f.cluster.Spec.Image = "mirror/openbao:new"
		}},
		{name: "before checkpoint", resume: true, setup: func(f *scaleDownResumeFixture) { f.cluster.Status.Upgrade = nil }},
		{name: "drain", setup: func(f *scaleDownResumeFixture) { f.desired, f.cluster.Spec.ReadReplicas.Replicas = 0, 0 }},
		{name: "invalid fingerprint", setup: func(f *scaleDownResumeFixture) {
			f.voters.Annotations[constants.AnnotationVoterRolloutTemplate] = "unknown"
		}},
		{name: "different target", setup: func(f *scaleDownResumeFixture) {
			f.voters.Annotations[constants.AnnotationVoterTemplateVersion] = "2.6.5"
		}},
		{name: "ordinary rollout", setup: func(f *scaleDownResumeFixture) {
			f.cluster.Status.CurrentVersion = f.cluster.Spec.Version
			f.cluster.Status.Upgrade.FromVersion = f.cluster.Spec.Version
		}},
		{name: "wrong voter count", setup: func(f *scaleDownResumeFixture) { f.cluster.Spec.Replicas++ }},
		{name: "released partition", setup: func(f *scaleDownResumeFixture) { *f.voters.Spec.UpdateStrategy.RollingUpdate.Partition-- }},
		{name: "updated voter", setup: func(f *scaleDownResumeFixture) { f.voters.Status.UpdatedReplicas++ }},
		{name: "unready voter", setup: func(f *scaleDownResumeFixture) { f.voters.Status.ReadyReplicas-- }},
		{name: "missing execution", setup: func(f *scaleDownResumeFixture) { f.cluster.Status.Upgrade.ExecutionID = "" }},
		{name: "missing start", setup: func(f *scaleDownResumeFixture) { f.cluster.Status.Upgrade.StartedAt = nil }},
		{name: "advanced checkpoint", setup: func(f *scaleDownResumeFixture) { f.cluster.Status.Upgrade.CurrentPartition-- }},
		{name: "completed voter", setup: func(f *scaleDownResumeFixture) { f.cluster.Status.Upgrade.CompletedPods = []int32{2} }},
		{name: "failed upgrade", setup: func(f *scaleDownResumeFixture) {
			f.cluster.Status.Upgrade.Failure = &api.ControllerErrorStatus{Reason: "failed"}
		}},
		{name: "completed upgrade", setup: func(f *scaleDownResumeFixture) { f.cluster.Status.Upgrade.CompletedAt = &started }},
		{name: "unhealthy member", setup: func(f *scaleDownResumeFixture) { delete(f.membership.health.Servers, f.voters.Name+"-1") }},
		{name: "changed membership", setup: func(f *scaleDownResumeFixture) {
			f.membership.read = func(n int) (*bao.RaftConfigurationResponse, error) {
				if n == 2 {
					f.membership.config.Config.Servers = f.membership.config.Config.Servers[:3]
				}
				return f.membership.config, nil
			}
		}},
		{name: "checkpoint changed", afterRaft: func(obj client.Object) {
			if cluster, ok := obj.(*api.OpenBaoCluster); ok {
				cluster.Status.Upgrade.ExecutionID = "retry"
			}
		}},
		{name: "source version changed before checkpoint", setup: func(f *scaleDownResumeFixture) {
			f.cluster.Status.Upgrade = nil
		}, afterRaft: func(obj client.Object) {
			if cluster, ok := obj.(*api.OpenBaoCluster); ok {
				cluster.Status.CurrentVersion = "2.6.2"
			}
		}},
		{name: "step-down started", afterRaft: func(obj client.Object) {
			if cluster, ok := obj.(*api.OpenBaoCluster); ok {
				cluster.Status.Upgrade.LastStepDownTime = &started
			}
		}},
		{name: "changed voter set", afterRaft: func(obj client.Object) {
			if sts, ok := obj.(*appsv1.StatefulSet); ok && sts.Name == "resume" {
				sts.ResourceVersion = "later"
			}
		}},
		{name: "replaced voter", afterRaft: func(obj client.Object) {
			if pod, ok := obj.(*corev1.Pod); ok && pod.Name == "resume-0" {
				pod.UID = "replacement"
			}
		}},
		{name: "replaced departing reader", afterRaft: func(obj client.Object) {
			if pod, ok := obj.(*corev1.Pod); ok && pod.Name == "resume-read-1" {
				pod.UID = "replacement-reader"
			}
		}},
		{name: "departing reader ready again", afterRaft: func(obj client.Object) {
			if pod, ok := obj.(*corev1.Pod); ok && pod.Name == "resume-read-1" {
				pod.Status.Conditions[0].Status = corev1.ConditionTrue
			}
		}},
		{name: "unready retained reader", afterRaft: func(obj client.Object) {
			if pod, ok := obj.(*corev1.Pod); ok && pod.Name == "resume-read-0" {
				pod.Status.Conditions[0].Status = corev1.ConditionFalse
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScaleDownResumeFixture(t, true, 2)
			f.freezeVoters()
			f.desired, f.cluster.Spec.ReadReplicas.Replicas = 1, 1
			publication, observed := (&workload.Manager{}).ObserveVoterUpgrade(f.cluster, f.voters)
			require.True(t, observed)
			id := upgrade.NewRollingPublicationID(f.cluster, f.voters, publication, "initial", upgrade.DefaultPodReadyTimeout)
			require.NotEmpty(t, id)
			f.cluster.Status.Upgrade = &api.UpgradeProgress{
				StartedAt: &started, ExecutionID: id, CurrentPartition: 3,
				FromVersion: f.cluster.Status.CurrentVersion, TargetVersion: f.cluster.Spec.Version,
			}
			for _, obj := range f.objects {
				if pod, ok := obj.(*corev1.Pod); ok {
					pod.UID = types.UID(pod.Name + "-uid")
				}
			}
			if tc.setup != nil {
				tc.setup(f)
			}
			patches := 0
			c := f.client(t, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if tc.afterRaft != nil && f.membership.calls == 2 {
						tc.afterRaft(obj)
					}
					return nil
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					require.Equal(t, f.sts.UID, obj.GetUID())
					return c.Patch(ctx, obj, patch, opts...)
				},
			})
			r := &infraReconciler{deps: InfraDependencies{
				Kubernetes: InfraKubernetesRuntime{Client: c, APIReader: c},
				ScaleDown:  InfraScaleDownRuntime{Membership: f.membership},
			}}
			ok, err := r.resumeRemovedPeerScaleDown(t.Context(), logr.Discard(), f.cluster, f.sts, f.desired, true)
			require.Equal(t, tc.resume, ok)
			if tc.afterRaft != nil || tc.resume {
				require.Equal(t, 2, f.membership.calls)
				require.Equal(t, 2, f.membership.healthCalls)
			}
			if tc.resume {
				require.NoError(t, err)
				require.Equal(t, 1, patches)
			} else {
				require.Error(t, err)
				require.Zero(t, patches)
			}
		})
	}
}
