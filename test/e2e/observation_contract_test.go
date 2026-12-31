//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/kubebao/openbao-operator/test/e2e/framework"
)

// objectHistory watches one existing object. A caller advances it to a
// fresh read of that same object. Resource versions are opaque and are
// never compared across resources.
type objectHistory[T client.Object] struct {
	stream  watch.Interface
	key     client.ObjectKey
	uid     types.UID
	version string
	err     error
}

// watchObject reserves the interval before the caller changes any inputs.
func watchObject[T client.Object](ctx context.Context, c client.WithWatch, initial T, list client.ObjectList) (*objectHistory[T], error) {
	key := client.ObjectKeyFromObject(initial)
	rv := initial.GetResourceVersion()
	if initial.GetUID() == "" || rv == "" || rv == "0" || initial.GetDeletionTimestamp() != nil {
		return nil, fmt.Errorf("cannot watch %s without a live UID and resource version", key)
	}
	stream, err := c.Watch(ctx, list, client.InNamespace(key.Namespace), client.MatchingFields{"metadata.name": key.Name}, &client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: rv}})
	if err != nil {
		return nil, fmt.Errorf("watch %s: %w", key, err)
	}
	return &objectHistory[T]{stream: stream, key: key, uid: initial.GetUID(), version: rv}, nil
}

func (h *objectHistory[T]) stopWatching() { h.stream.Stop() }

// through visits each update once through the supplied uncached read.
// A gap or a violation cannot be repaired by a later successful read.
func (h *objectHistory[T]) through(ctx context.Context, current T, observe func(T) error) error {
	if h.err == nil {
		h.err = h.advance(ctx, current, observe)
	}
	return h.err
}

func (h *objectHistory[T]) live(obj T) bool {
	return obj.GetUID() == h.uid && client.ObjectKeyFromObject(obj) == h.key && obj.GetDeletionTimestamp() == nil && obj.GetResourceVersion() != ""
}

func (h *objectHistory[T]) advance(ctx context.Context, current T, observe func(T) error) error {
	if !h.live(current) {
		return fmt.Errorf("lost identity of %s", h.key)
	}
	wait, cancel := context.WithTimeout(ctx, framework.DefaultWaitTimeout)
	defer cancel()
	for h.version != current.GetResourceVersion() {
		select {
		case <-wait.Done():
			return fmt.Errorf("incomplete watch of %s after %s: %w", h.key, h.version, wait.Err())
		case event, ok := <-h.stream.ResultChan():
			if !ok {
				return fmt.Errorf("watch of %s closed after %s", h.key, h.version)
			}
			if event.Type == watch.Bookmark {
				continue
			}
			if event.Type == watch.Error {
				return fmt.Errorf("watch of %s: %w", h.key, apierrors.FromObject(event.Object))
			}
			obj, ok := event.Object.(T)
			if !ok || event.Type != watch.Modified || !h.live(obj) {
				return fmt.Errorf("unexpected %s of %T while watching %s", event.Type, event.Object, h.key)
			}
			if err := observe(obj); err != nil {
				return fmt.Errorf("%s at %s: %w", h.key, obj.GetResourceVersion(), err)
			}
			h.version = obj.GetResourceVersion()
		}
	}
	return nil
}

func TestE2EFixtureObjectHistory(t *testing.T) {
	for _, name := range []string{"through read only", "temporary violation", "closed", "expired", "replaced", "deleted", "wrong kind", "wrong key", "canceled"} {
		t.Run(name, func(t *testing.T) {
			start := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config", Namespace: "tenant", UID: "original", ResourceVersion: "before"}}
			middle := start.DeepCopy()
			middle.ResourceVersion = "middle"
			end := start.DeepCopy()
			end.ResourceVersion = "after"
			stream := watch.NewRaceFreeFake()
			c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Watch: func(_ context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
					options := (&client.ListOptions{}).ApplyOptions(opts)
					require.IsType(t, &core.ConfigMapList{}, list)
					require.Equal(t, "tenant", options.Namespace)
					require.Equal(t, "metadata.name=config", options.AsListOptions().FieldSelector)
					require.Equal(t, "before", options.Raw.ResourceVersion)
					return stream, nil
				},
			}).Build()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h, err := watchObject(ctx, c, start, &core.ConfigMapList{})
			require.NoError(t, err)
			defer h.stopWatching()
			switch name {
			case "closed":
				stream.Stop()
			case "expired":
				stream.Error(&metav1.Status{Code: 410, Reason: metav1.StatusReasonExpired})
			case "deleted":
				stream.Delete(middle)
			case "wrong kind":
				stream.Modify(&core.Pod{})
			case "canceled":
				cancel()
			default:
				if name == "replaced" {
					middle.UID = "new-config"
				}
				if name == "wrong key" {
					middle.Namespace = "other-tenant"
				}
				stream.Modify(middle)
				stream.Modify(end)
				stream.Delete(end)
			}
			var seen []string
			observe := func(c *core.ConfigMap) error {
				seen = append(seen, c.ResourceVersion)
				if name == "temporary violation" && c.ResourceVersion == "middle" {
					return errors.New("serving config changed")
				}
				return nil
			}
			require.NoError(t, h.through(ctx, start, observe))
			err = h.through(ctx, end, observe)
			if name == "through read only" {
				require.NoError(t, err)
				require.NoError(t, h.through(ctx, end, observe))
				require.Equal(t, []string{"middle", "after"}, seen)
				return
			}
			require.Error(t, err)
			require.ErrorIs(t, h.through(ctx, start, observe), err)
		})
	}
}
