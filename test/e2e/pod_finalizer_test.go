//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	e2ehelpers "github.com/kubebao/openbao-operator/test/e2e/helpers"
)

// holdFixturePod prevents replacement of this Pod until the test releases it.
// The controller still decides when to request deletion.
func holdFixturePod(ctx context.Context, cfg *rest.Config, admin client.Client, pod *corev1.Pod, finalizer string) func(context.Context) error {
	GinkgoHelper()
	key, uid := client.ObjectKeyFromObject(pod), pod.UID
	controllerUser := fmt.Sprintf("system:serviceaccount:%s:openbao-operator-controller", operatorNamespace)
	controllerGroups := []string{"system:serviceaccounts", "system:serviceaccounts:" + operatorNamespace, "system:authenticated"}
	setHold := func(callCtx context.Context, held bool) error {
		return e2ehelpers.RunWithImpersonation(callCtx, cfg, admin.Scheme(), controllerUser, controllerGroups,
			func(controller client.Client) error {
				return setFixturePodFinalizer(callCtx, controller, key, uid, finalizer, held)
			})
	}
	// Register cleanup before adding the finalizer. A successful replacement
	// may already have the original name when cleanup runs.
	DeferCleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		current := &corev1.Pod{}
		if err := admin.Get(cleanupCtx, key, current); apierrors.IsNotFound(err) {
			return
		} else {
			Expect(err).NotTo(HaveOccurred())
		}
		if current.UID == uid {
			Expect(setHold(cleanupCtx, false)).To(Succeed())
		}
	})
	Expect(setHold(ctx, true)).To(Succeed())
	return func(ctx context.Context) error { return setHold(ctx, false) }
}

// setFixturePodFinalizer changes only this fixture's finalizer on the pinned
// Pod. Both UID and resourceVersion protect the metadata-only patch.
func setFixturePodFinalizer(ctx context.Context, c client.Client, key client.ObjectKey, uid types.UID, finalizer string, held bool) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		pod := &corev1.Pod{}
		if err := c.Get(ctx, key, pod); err != nil {
			if !held && apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		if pod.UID != uid || uid == "" {
			return fmt.Errorf("fixture Pod identity changed before finalizer update")
		}
		finalizers := make([]string, 0, len(pod.Finalizers)+1)
		for _, existing := range pod.Finalizers {
			if existing != finalizer {
				finalizers = append(finalizers, existing)
			}
		}
		if held {
			finalizers = append(finalizers, finalizer)
		}
		payload, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{
			"uid": string(uid), "resourceVersion": pod.ResourceVersion, "finalizers": finalizers,
		}})
		if err != nil {
			return err
		}
		if err := c.Patch(ctx, pod, client.RawPatch(types.MergePatchType, payload)); !held && apierrors.IsNotFound(err) {
			return nil
		} else {
			return err
		}
	})
}
