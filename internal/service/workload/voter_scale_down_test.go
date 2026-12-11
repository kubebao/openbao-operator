package workload

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestPlanVoterScaleDown(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*api.OpenBaoCluster, *appsv1.StatefulSet)
		want   voterScaleDownAction
	}{
		{name: "published ordinary rollout", want: continueVoterRollout},
		{name: "settled rollout", want: checkScaleDownSafety, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Status.CurrentRevision = s.Status.UpdateRevision
		}},
		{name: "frozen version", want: checkScaleDownSafety, mutate: func(c *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			c.Status.CurrentVersion = "2.4.3"
			s.Annotations[constants.AnnotationClusterGeneration] = "2"
			*s.Spec.UpdateStrategy.RollingUpdate.Partition = 3
			s.Status.Replicas, s.Status.CurrentReplicas, s.Status.ReadyReplicas = 3, 3, 3
		}},
		{name: "active upgrade", want: waitForVoterPublication, mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.Upgrade = &api.UpgradeProgress{}
		}},
		{name: "pending version", want: verifyCurrentVoterImage, mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Spec.Version = "2.4.5"
		}},
		{name: "pending image", want: verifyCurrentVoterImage, mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Spec.Image = "mirror.example.com/openbao/openbao:" + c.Spec.Version
		}},
		{name: "unknown version", want: waitForVoterPublication, mutate: func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.CurrentVersion = ""
		}},
		{name: "unobserved write", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Generation++
		}},
		{name: "future source", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationClusterGeneration] = "3"
		}},
		{name: "wrong owner", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.OwnerReferences[0].UID = "previous-cluster"
		}},
		{name: "different image", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Spec.Template.Spec.Containers[0].Image = "unpublished"
		}},
		{name: "deferred", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + "template"
		}},
		{name: "repair", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterTemplateRepair] = "template"
		}},
		{name: "retry", want: waitForVoterPublication, mutate: func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRetryHold] = "held"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, cluster, sts, _ := voterTemplateFixture(t)
			cluster.Generation++
			cluster.Spec.Replicas = 1
			sts.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
			sts.Annotations[constants.AnnotationClusterGeneration] = "1"
			sts.Annotations[constants.AnnotationResolvedMainImage] = cluster.Spec.Image
			sts.Spec.Template.Spec.Containers[0].Image = cluster.Spec.Image
			if tt.mutate != nil {
				tt.mutate(cluster, sts)
			}
			spec := StatefulSetSpec{Name: cluster.Name, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 1}
			require.Equal(t, tt.want, planVoterScaleDown(cluster, spec, sts))
		})
	}
}

func TestCurrentVotersMatchPublication(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func([]*corev1.Pod)
		want   bool
	}{
		{name: "same image across revisions", want: true},
		{name: "prior frozen upgrade", mutate: func(pods []*corev1.Pod) {
			current := pods[0].Labels[appsv1.StatefulSetRevisionLabel]
			for _, pod := range pods {
				pod.Labels[appsv1.StatefulSetRevisionLabel] = current
				pod.Spec.Containers[0].Image = "previous"
			}
		}},
		{name: "mixed current images", mutate: func(pods []*corev1.Pod) {
			pods[1].Spec.Containers[0].Image = "other"
		}},
		{name: "updated image differs", mutate: func(pods []*corev1.Pod) {
			pods[2].Spec.Containers[0].Image = "other"
		}},
		{name: "no current voters", mutate: func(pods []*corev1.Pod) {
			for _, pod := range pods {
				pod.Labels[appsv1.StatefulSetRevisionLabel] = rolloutNewRevision
			}
		}},
		{name: "missing revision", mutate: func(pods []*corev1.Pod) {
			delete(pods[1].Labels, appsv1.StatefulSetRevisionLabel)
		}},
		{name: "unrelated owner", mutate: func(pods []*corev1.Pod) {
			pods[0].OwnerReferences[0].UID = "foreign-set"
		}},
		{name: "missing main container", mutate: func(pods []*corev1.Pod) {
			pods[1].Spec.Containers[0].Name = "sidecar"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, _, sts, _ := voterTemplateFixture(t)
			sts.Annotations[constants.AnnotationResolvedMainImage] = "published"
			pods := make([]*corev1.Pod, *sts.Spec.Replicas)
			for i := range pods {
				pods[i] = &corev1.Pod{}
				key := client.ObjectKey{Namespace: sts.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, i)}
				require.NoError(t, m.reader.Get(t.Context(), key, pods[i]))
				pods[i].Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: "published"}}
			}
			if tt.mutate != nil {
				tt.mutate(pods)
			}
			for _, pod := range pods {
				require.NoError(t, m.client.Update(t.Context(), pod))
			}
			matches, err := m.currentVotersMatchPublication(t.Context(), sts)
			require.NoError(t, err)
			require.Equal(t, tt.want, matches)
		})
	}
}
