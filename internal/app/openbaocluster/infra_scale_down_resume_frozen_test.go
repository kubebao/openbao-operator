package openbaocluster

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	bao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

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
			f.cluster.Generation = 2
			f.cluster.Status.CurrentVersion = "2.6.3"
			sts := f.sts
			sts.Status.UpdateRevision = "pending-version"
			sts.Annotations[constants.AnnotationClusterGeneration] = "2"
			sts.Annotations[constants.AnnotationVoterRolloutTemplate] = "published"
			sts.Annotations[constants.AnnotationResolvedMainImage] = f.cluster.Spec.Image
			sts.Annotations[constants.AnnotationVoterTemplateVersion] = f.cluster.Spec.Version
			sts.Spec.Template.Spec.Containers[0].Name = constants.ContainerBao
			sts.Spec.Template.Spec.Containers[0].Image = f.cluster.Spec.Image
			sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
				Type:          appsv1.RollingUpdateStatefulSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(3))},
			}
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
				sts.Annotations[constants.AnnotationVoterRolloutTemplate] = "deferred:published"
			case "repair":
				sts.Annotations[constants.AnnotationVoterTemplateRepair] = "published"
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
