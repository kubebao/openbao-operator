//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	bao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/test/e2e/framework"
	"github.com/kubebao/openbao-operator/test/e2e/helpers"
)

// The ordered cases share one cluster. Each case uses the cluster and serving
// pool accepted by the first one, never a new lookup by name alone.
type scalingFixture struct {
	ctx     context.Context
	tenant  *framework.Framework
	cfg     *rest.Config
	request *api.OpenBaoCluster
	poolUID types.UID
}

func (f *scalingFixture) readVoterCluster(g Gomega) *api.OpenBaoCluster {
	GinkgoHelper()
	live := &api.OpenBaoCluster{}
	g.Expect(f.tenant.Client.Get(f.ctx, client.ObjectKeyFromObject(f.request), live)).To(Succeed())
	Expect(live.UID).To(Equal(f.request.UID))
	Expect(live.Generation).To(Equal(f.request.Generation))
	Expect(live.DeletionTimestamp).To(BeNil())
	return live
}

func (f *scalingFixture) readVoterPool(g Gomega) *apps.StatefulSet {
	GinkgoHelper()
	pool := &apps.StatefulSet{}
	g.Expect(f.tenant.Client.Get(f.ctx, client.ObjectKeyFromObject(f.request), pool)).To(Succeed())
	Expect(pool.DeletionTimestamp).To(BeNil())
	Expect(metav1.IsControlledBy(pool, f.request)).To(BeTrue())
	if f.poolUID == "" {
		f.poolUID = pool.UID
	}
	Expect(pool.UID).To(Equal(f.poolUID))
	return pool
}

func (f *scalingFixture) resize(from, to int32) {
	GinkgoHelper()
	Expect(f).NotTo(BeNil(), "this case needs the cluster from the first case in its container")
	Eventually(func(g Gomega) {
		c := f.readVoterCluster(g)
		Expect(c.Spec.Replicas).To(Equal(from))
		before := c.DeepCopy()
		c.Spec.Replicas = to
		c, err := patchClusterOnce(f.ctx, f.tenant.Client, before, c)
		if apierrors.IsConflict(err) {
			g.Expect(err).NotTo(HaveOccurred())
		}
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Generation).To(Equal(before.Generation + 1))
		Expect(c.Spec.Replicas).To(Equal(to))
		f.request = c
	}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
}

// The StatefulSet, the installation record, Raft and Autopilot must agree on
// the accepted size while the serving generation stays the same.
func (f *scalingFixture) verifyServingVoters() {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		c, pool := f.readVoterCluster(g), f.readVoterPool(g)
		want := c.Spec.Replicas
		g.Expect(c.Status.ObservedGeneration).To(Equal(c.Generation))
		g.Expect(pool.Status.ObservedGeneration).To(Equal(pool.Generation))
		g.Expect(pool.Spec.Replicas).To(HaveValue(Equal(want)))
		g.Expect([]int32{pool.Status.Replicas, pool.Status.ReadyReplicas}).To(HaveEach(want))
		installation := c.Status.Installation()
		g.Expect(installation).NotTo(BeNil())
		g.Expect(installation.Voters).NotTo(BeNil())
		g.Expect(installation.Voters.StatefulSetUID).To(Equal(string(pool.UID)))
		g.Expect(installation.Voters.RequestGeneration).To(Equal(c.Generation))
		g.Expect(installation.Voters.Generation).To(Equal(pool.Generation))

		config, health, err := readNativeRaft(f.ctx, f.tenant, c, "read-membership")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(checkRaftVoters(c.Name, int(want), config, health)).To(Succeed())
		g.Expect(f.readVoterPool(g).Generation).To(Equal(pool.Generation), "serving generation changed during native reads")
	}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
}

// Raft and Autopilot answer separately. Counts can agree while an old voter
// or a non-voter remains, so compare the names.
func checkRaftVoters(cluster string, count int, config bao.RaftConfigurationResponse, health bao.RaftAutopilotStateResponse) error {
	want := make([]string, count)
	for i := range want {
		want[i] = fmt.Sprintf("%s-%d", cluster, i)
	}
	var raft []string
	for _, server := range config.Config.Servers {
		if server.Voter {
			raft = append(raft, server.NodeID)
		}
		if server.Leader != (server.NodeID == health.Leader) {
			return fmt.Errorf("leader %q is not the one that Raft reports", health.Leader)
		}
	}
	slices.Sort(raft)
	if len(config.Config.Servers) != count || !slices.Equal(raft, want) {
		return fmt.Errorf("unexpected Raft voters %v, want %v", raft, want)
	}
	if !slices.Equal(slices.Sorted(slices.Values(health.Voters)), want) || len(health.NonVoters) != 0 || !slices.Contains(want, health.Leader) {
		return fmt.Errorf("unexpected Autopilot voters %v, non-voters %v and leader %q, want voters %v", health.Voters, health.NonVoters, health.Leader, want)
	}
	if !health.Healthy || !slices.Equal(slices.Sorted(maps.Keys(health.Servers)), want) {
		return fmt.Errorf("unhealthy Autopilot or unexpected servers %v, want %v", slices.Sorted(maps.Keys(health.Servers)), want)
	}
	for name, server := range health.Servers {
		if !server.Healthy {
			return fmt.Errorf("voter %s is unhealthy", name)
		}
	}
	return nil
}

func TestE2EFixtureRaftVoters(t *testing.T) {
	for name, change := range map[string]func(*bao.RaftConfigurationResponse, *bao.RaftAutopilotStateResponse){
		"": func(*bao.RaftConfigurationResponse, *bao.RaftAutopilotStateResponse) {},
		"removed voter remains in Raft": func(c *bao.RaftConfigurationResponse, _ *bao.RaftAutopilotStateResponse) {
			c.Config.Servers = append(c.Config.Servers, bao.RaftServer{NodeID: "demo-2"})
		},
		"not voting": func(c *bao.RaftConfigurationResponse, _ *bao.RaftAutopilotStateResponse) {
			c.Config.Servers[1].Voter = false
		},
		"split leader":   func(_ *bao.RaftConfigurationResponse, a *bao.RaftAutopilotStateResponse) { a.Leader = "demo-1" },
		"repeated voter": func(_ *bao.RaftConfigurationResponse, a *bao.RaftAutopilotStateResponse) { a.Voters[0] = "demo-0" },
		"non-voter": func(_ *bao.RaftConfigurationResponse, a *bao.RaftAutopilotStateResponse) {
			a.NonVoters = []string{"demo-2"}
		},
		"unhealthy voter": func(_ *bao.RaftConfigurationResponse, a *bao.RaftAutopilotStateResponse) {
			a.Servers["demo-1"] = bao.RaftAutopilotServerState{}
		},
		"unhealthy pool": func(_ *bao.RaftConfigurationResponse, a *bao.RaftAutopilotStateResponse) { a.Healthy = false },
	} {
		t.Run(name, func(t *testing.T) {
			var config bao.RaftConfigurationResponse
			config.Config.Servers = []bao.RaftServer{{NodeID: "demo-0", Voter: true, Leader: true}, {NodeID: "demo-1", Voter: true}}
			health := bao.RaftAutopilotStateResponse{Healthy: true, Leader: "demo-0", Voters: []string{"demo-1", "demo-0"},
				Servers: map[string]bao.RaftAutopilotServerState{"demo-0": {Healthy: true}, "demo-1": {Healthy: true}}}
			change(&config, &health)
			require.Equal(t, name == "", checkRaftVoters("demo", 2, config, health) == nil)
		})
	}
}

func (f *scalingFixture) activeAddress(g Gomega) string {
	GinkgoHelper()
	addr, err := helpers.ResolveActiveOpenBaoAddress(f.ctx, f.tenant.Client, f.request.Namespace, f.request.Name)
	g.Expect(err).NotTo(HaveOccurred())
	return addr
}

// Dispatch once, then verify the value with a separate authenticated read.
func (f *scalingFixture) writeValue(path, value string) {
	GinkgoHelper()
	c := f.request
	phase, err := helpers.RunMutationViaJWT(f.ctx, f.tenant.Client, c.Namespace, c.Spec.Image, f.activeAddress(Default), "default", "e2e-test", map[string]string{"role": "test-verifier"}, fmt.Sprintf("bao kv put %s foo=%s", path, value))
	Expect(err).NotTo(HaveOccurred())
	GinkgoWriter.Printf("write executor phase %s\n", phase)
	f.expectValue(path, value)
}

func (f *scalingFixture) expectValue(path, value string) {
	GinkgoHelper()
	c := f.request
	Eventually(func(g Gomega) {
		v, err := helpers.ReadSecretViaJWT(f.ctx, f.cfg, f.tenant.Client, c.Namespace, c.Spec.Image, f.activeAddress(g), "default", "e2e-test", path, map[string]string{"role": "test-verifier"}, "foo")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(v).To(Equal(value))
	}, framework.DefaultLongWaitTimeout, 10*time.Second).Should(Succeed())
}
