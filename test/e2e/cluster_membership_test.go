//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apps "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/test/e2e/framework"
	"github.com/kubebao/openbao-operator/test/e2e/helpers"
	"github.com/kubebao/openbao-operator/test/e2e/journey"
)

// Each ordered case keeps its own observations. Later cases use the accepted
// cluster and serving pool identities, never a new lookup by name alone.
type scalingFixture struct {
	ctx     context.Context
	tenant  *framework.Framework
	cfg     *rest.Config
	poolUID types.UID
	stage   *journey.VoterStage
	run     *journey.Execution
}

func (f *scalingFixture) beginVoterStage(request *api.OpenBaoCluster) {
	GinkgoHelper()
	prior, current := f.stage, &journey.VoterStage{Request: request}
	id := installedCaseID(CurrentSpecReport())
	f.run = beginJourney(string(request.UID), func() error { return current.Verify(id, prior) })
	f.stage = current
}

func (f *scalingFixture) readVoterCluster(g Gomega) *api.OpenBaoCluster {
	GinkgoHelper()
	want, live := f.stage.Request, &api.OpenBaoCluster{}
	g.Expect(f.tenant.Client.Get(f.ctx, client.ObjectKeyFromObject(want), live)).To(Succeed())
	Expect(live.UID).To(Equal(want.UID))
	Expect(live.Generation).To(Equal(want.Generation))
	Expect(live.Spec.Replicas).To(Equal(want.Spec.Replicas))
	Expect(live.DeletionTimestamp).To(BeNil())
	return live
}

func (f *scalingFixture) readVoterPool(g Gomega) *apps.StatefulSet {
	GinkgoHelper()
	pool := &apps.StatefulSet{}
	g.Expect(f.tenant.Client.Get(f.ctx, client.ObjectKeyFromObject(f.stage.Request), pool)).To(Succeed())
	Expect(pool.UID).NotTo(BeZero())
	Expect(pool.DeletionTimestamp).To(BeNil())
	Expect(metav1.IsControlledBy(pool, f.stage.Request)).To(BeTrue())
	if f.poolUID == "" {
		f.poolUID = pool.UID
	}
	Expect(pool.UID).To(Equal(f.poolUID))
	return pool
}

// The trigger must remain possible while the installation still describes
// the previous generation. Verify publication after the refresh.
func (f *scalingFixture) editVoters(action journey.Action) {
	GinkgoHelper()
	if action != journey.RefreshQuorum {
		f.beginVoterStage(f.stage.Request)
	}
	target, generation := f.stage.Request.Spec.Replicas, f.stage.Request.Generation
	switch action {
	case journey.IncreaseVoters:
		Expect(target).To(Equal(int32(1)))
		target = 3
		generation++
	case journey.DecreaseVoters:
		Expect(target).To(Equal(int32(3)))
		target = 1
		generation++
	case journey.RefreshQuorum:
		f.stage.Trigger = time.Now().UTC().Format(time.RFC3339Nano)
	default:
		Fail("unknown voter edit")
	}
	Eventually(func(g Gomega) {
		f.readVoterPool(g)
		c := f.readVoterCluster(g)
		before := c.DeepCopy()
		if action == journey.RefreshQuorum {
			if c.Annotations == nil {
				c.Annotations = make(map[string]string)
			}
			c.Annotations[framework.ReconcileTriggerAnnotationKey] = f.stage.Trigger
		} else {
			c.Spec.Replicas = target
		}
		Expect(f.run.Permit(action, string(c.UID))).To(Succeed())
		err := f.tenant.Client.Patch(f.ctx, c, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
		if apierrors.IsConflict(err) {
			g.Expect(err).NotTo(HaveOccurred())
		}
		if err != nil {
			GinkgoWriter.Printf("checking delivery of %s at generation %d\n", action, generation)
			c = &api.OpenBaoCluster{}
			Expect(f.tenant.Client.Get(f.ctx, client.ObjectKeyFromObject(before), c)).To(Succeed())
		}
		Expect(c.UID).To(Equal(before.UID))
		Expect(c.Generation).To(Equal(generation))
		Expect(c.Spec.Replicas).To(Equal(target))
		if action == journey.RefreshQuorum {
			Expect(c.Annotations).To(HaveKeyWithValue(framework.ReconcileTriggerAnnotationKey, f.stage.Trigger))
		} else {
			f.stage.Request = c
		}
	}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
}

func (f *scalingFixture) verifyServingVoters() {
	GinkgoHelper()
	observe := func(g Gomega) int64 {
		f.stage.Observed = f.readVoterCluster(g)
		f.stage.Pool = f.readVoterPool(g)
		g.Expect(f.stage.CheckPool()).To(Succeed())
		return f.stage.Pool.Generation
	}
	Eventually(func(g Gomega) {
		generation := observe(g)
		config, health, err := readNativeRaft(f.ctx, f.tenant, f.stage.Observed, "read-membership")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(observe(g)).To(Equal(generation), "serving generation changed during native reads")
		f.stage.Configuration, f.stage.Autopilot = config, health
		g.Expect(f.stage.CheckRaft()).To(Succeed())
	}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
}

func (f *scalingFixture) readScalingValue(path string, action journey.Action, value string) string {
	GinkgoHelper()
	labels := map[string]string{"role": "test-verifier"}
	c := f.stage.Request
	address := func(g Gomega) string {
		addr, err := helpers.ResolveActiveOpenBaoAddress(f.ctx, f.tenant.Client, c.Namespace, c.Name)
		g.Expect(err).NotTo(HaveOccurred())
		return addr
	}
	if action != "" {
		addr := address(Default)
		f.readVoterPool(Default)
		live := f.readVoterCluster(Default)
		Expect(f.run.Permit(action, string(live.UID))).To(Succeed())
		phase, err := helpers.RunMutationViaJWT(f.ctx, f.tenant.Client, c.Namespace, c.Spec.Image, addr, "default", "e2e-test", labels, fmt.Sprintf("bao kv put %s foo=%s", path, value))
		Expect(err).NotTo(HaveOccurred())
		GinkgoWriter.Printf("%s executor phase %s\n", action, phase)
	}
	var actual string
	Eventually(func(g Gomega) {
		f.readVoterCluster(g)
		v, err := helpers.ReadSecretViaJWT(f.ctx, f.cfg, f.tenant.Client, c.Namespace, c.Spec.Image, address(g), "default", "e2e-test", path, labels, "foo")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(v).To(Equal(value))
		f.readVoterCluster(g)
		actual = v
	}, framework.DefaultLongWaitTimeout, 10*time.Second).Should(Succeed())
	return actual
}
