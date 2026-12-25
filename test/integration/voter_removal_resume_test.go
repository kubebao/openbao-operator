//go:build integration

package integration

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/raft"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	bao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// removalAPI simulates the OpenBao API behind the real Raft adapter.
type removalAPI struct {
	raft.Client
	cluster, service    string
	peers               int
	autopilot           bao.AutopilotConfig
	beforeAutopilotRead func()
	configured, removed int
	autopilotReads      int
}

func (r *removalAPI) FactoryFor(string, []byte, string) raft.ClientFactory { return r }

func (r *removalAPI) NewWithToken(string, string) (raft.Client, error) { return r, nil }

func (r *removalAPI) NewWithJWT(context.Context, string, string, string) (raft.Client, error) {
	return r, nil
}

// Token implements the controller token provider used for self-init clusters.
func (r *removalAPI) Token(context.Context, *api.OpenBaoCluster) (string, error) {
	return "fixture", nil
}

func (r *removalAPI) ReadRaftAutopilotConfig(context.Context) (*bao.AutopilotConfig, error) {
	r.autopilotReads++
	if r.beforeAutopilotRead != nil {
		r.beforeAutopilotRead()
	}
	current := r.autopilot
	return &current, nil
}

func (r *removalAPI) ConfigureRaftAutopilot(_ context.Context, config bao.AutopilotConfig) error {
	r.configured++
	r.autopilot = config
	return nil
}

func (r *removalAPI) ReadRaftConfiguration(context.Context) (*bao.RaftConfigurationResponse, error) {
	config := &bao.RaftConfigurationResponse{}
	for i := range r.peers {
		name := fmt.Sprintf("%s-%d", r.cluster, i)
		config.Config.Servers = append(config.Config.Servers,
			bao.RaftServer{NodeID: name, Address: name + r.service, Voter: true, Leader: i == 0})
	}
	return config, nil
}

func (r *removalAPI) RemoveRaftPeer(context.Context, string) error {
	r.removed++
	r.peers--
	return nil
}

// useRaftAdapter requests one voter and starts with the Autopilot settings for
// the next step, so only a test that changes them needs an Autopilot write.
func (f *restoreScaleDownFixture) useRaftAdapter(t *testing.T, peers int) *removalAPI {
	t.Helper()
	f.requestScaleDown(t)
	c := f.cluster
	secret := func(name string, data map[string][]byte) *corev1.Secret {
		return &corev1.Secret{Data: data, ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: c.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(c, api.GroupVersion.WithKind("OpenBaoCluster"))},
			Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(c.UID)},
		}}
	}
	trust, err := bao.ResolveClientTrustBundle(c)
	require.NoError(t, err)
	step := c.DeepCopy()
	step.Spec.Replicas = *f.target.Spec.Replicas - 1
	service := fmt.Sprintf(".%s.%s.svc:%d", c.Name, c.Namespace, constants.PortCluster)
	r := &removalAPI{cluster: c.Name, service: service, peers: peers, autopilot: bao.BuildAutopilotConfig(step)}
	f.deps.ScaleDown.Runtime = raft.NewManager(k8sfake.NewClientset(
		secret(c.Name+constants.SuffixRootToken, map[string][]byte{"token": []byte("fixture")}),
		secret(trust.SecretName, map[string][]byte{trust.SecretKey: []byte("fixture")}),
	), r, r)
	return r
}

// deferPromotion records a deferred template that the voters already run and
// requests a configuration change.
func (f *restoreScaleDownFixture) deferPromotion(t *testing.T) {
	t.Helper()
	live := f.liveTarget(t)
	before := live.DeepCopy()
	live.Annotations[constants.AnnotationVoterRolloutTemplate] = portworkload.DeferredVoterTemplatePrefix + live.Annotations[constants.AnnotationVoterRolloutTemplate]
	*live.Spec.UpdateStrategy.RollingUpdate.Partition = *live.Spec.Replicas
	require.NoError(t, f.operator.Patch(ctx, live, client.MergeFrom(before)))
	live.Status.ObservedGeneration = live.Generation
	require.NoError(t, k8sClient.Status().Update(ctx, live))
	f.target = live
	f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
}

// The removed voter's Pod is still Ready, so only a Raft membership read can
// show that an earlier pass removed the peer.
func TestInterruptedVoterRemovalWithMissingInput(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	for _, state := range []string{"changed Autopilot", "current Autopilot", "deferred promotion"} {
		for _, in := range voterStartupInputs() {
			if in.recover {
				continue
			}
			for _, tc := range []struct {
				name   string
				voters int32
				peers  int
			}{
				{"absent peer", 3, 2},
				{"present peer", 3, 3},
				{"missing retained voter", 3, 1},
				{"empty membership", 3, 0},
				{"absent peer of two", 2, 1}, // cannot prove the original majority
			} {
				if state == "current Autopilot" && tc.voters == 2 {
					continue // see TestUnconfirmedRemovalWithMissingInput
				}
				t.Run(state+"/"+in.name+"/"+tc.name, func(t *testing.T) {
					f := newRestoreScaleDown(t, tc.voters, false)
					r := f.useRaftAdapter(t, tc.peers)
					switch state {
					case "changed Autopilot":
						r.autopilot.MaxTrailingLogs++
					case "deferred promotion":
						f.deferPromotion(t)
					}
					restore := in.remove(t, f)
					err := f.pass(t)
					if state == "changed Autopilot" {
						require.Equal(t, 1, r.autopilotReads)
					}
					require.Zero(t, r.configured)
					require.Zero(t, r.removed)
					if tc.name == "absent peer" {
						require.NoError(t, err)
						f.checkCount(t, 2)
						return
					}
					// Without a pending Raft change, only the membership holds the count.
					incomplete := tc.peers < int(tc.voters)-1
					if !incomplete || state == "changed Autopilot" {
						reason, _ := operatorerrors.Reason(err)
						require.Equal(t, constants.ReasonVoterStartupInputsMissing, reason, "%v", err)
					}
					f.checkCount(t, tc.voters)
					if tc.voters == 2 {
						return
					}
					if incomplete {
						r.peers = 2
						require.NoError(t, f.pass(t))
						require.Zero(t, r.configured)
						require.Zero(t, r.removed)
						f.checkCount(t, 2)
						return
					}
					restore()
					require.NoError(t, f.pass(t))
					require.Equal(t, 1, r.removed)
					require.Equal(t, state == "changed Autopilot", r.configured == 1)
					f.checkCount(t, 2)
				})
			}
		}
	}
}

// An unconfirmed two-to-one removal permits a maintenance grant. A refused
// Autopilot change must report the missing input before that hold applies.
func TestUnconfirmedRemovalWithMissingInput(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	for _, in := range voterStartupInputs() {
		if in.recover {
			continue
		}
		for _, changed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/changed Autopilot %t", in.name, changed), func(t *testing.T) {
				f := newRestoreScaleDown(t, 2, false)
				r := f.useRaftAdapter(t, 1)
				if changed {
					r.autopilot.MaxTrailingLogs++
				}
				f.cluster.Spec.Maintenance = &api.MaintenanceConfig{Enabled: true}
				require.NoError(t, k8sClient.Update(ctx, f.cluster))
				restore := in.remove(t, f)
				err := f.pass(t)
				if changed {
					reason, _ := operatorerrors.Reason(err)
					require.Equal(t, constants.ReasonVoterStartupInputsMissing, reason, "%v", err)
					require.NotContains(t, f.liveTarget(t).Annotations, constants.AnnotationMaintenance)
					require.Zero(t, r.configured)
					restore()
					err = f.pass(t)
				}
				require.NoError(t, err)
				require.Equal(t, "true", f.liveTarget(t).Annotations[constants.AnnotationMaintenance])
				require.Zero(t, r.removed)
				f.checkCount(t, 2)
			})
		}
	}
}

// A restore can take the lock while the operator prepares a removal. The
// operator must then neither repair an input nor write the count.
func TestRestoreStopsVoterRemovalAndInputRepair(t *testing.T) {
	installRestoreExecutionPolicy(t)
	installStatefulSetMutationPolicy(t)
	for _, in := range voterStartupInputs() {
		if !in.recover {
			continue
		}
		for _, peers := range []int{2, 3} {
			t.Run(fmt.Sprintf("%s/%d peers", in.name, peers), func(t *testing.T) {
				f := newRestoreScaleDown(t, 3, false)
				r := f.useRaftAdapter(t, peers)
				r.autopilot.MaxTrailingLogs++
				r.beforeAutopilotRead = func() {
					r.beforeAutopilotRead = nil
					in.remove(t, f)
					f.prepareRestore(t)
				}
				require.NoError(t, f.pass(t))
				require.NotNil(t, f.request)
				require.Zero(t, r.configured)
				require.Zero(t, r.removed)
				f.checkCount(t, 3)
				key := client.ObjectKey{Namespace: f.cluster.Namespace, Name: in.key(f.cluster)}
				require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, in.object())), "input repaired after the restore took the lock")
			})
		}
	}
}
