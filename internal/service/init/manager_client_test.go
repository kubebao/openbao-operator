package init

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/openbao"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func TestNewOpenBaoClientKeepsBootstrapDNSAndClusterUID(t *testing.T) {
	t.Parallel()
	clients := openbao.NewClientManager(portopenbao.ClientConfig{})
	t.Cleanup(clients.Close)
	manager := newTestManager(t, &rest.Config{}, kubernetesfake.NewClientset(), clients)
	for _, uid := range []types.UID{"old-uid", "new-uid"} {
		t.Run(string(uid), func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "same-name", UID: uid},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: "same-name-0"},
				Status:     corev1.PodStatus{PodIP: "192.0.2.1"},
			}
			client, err := manager.newOpenBaoClient(t.Context(), cluster, pod)
			require.NoError(t, err)
			require.Equal(t, "https://same-name-0.same-name.tenant-a.svc:8200", client.BaseURL())
		})
	}
	require.ElementsMatch(t, []string{"old-uid", "new-uid"}, clients.ClusterKeys())
}

func TestNewOpenBaoClientDoesNotAddRevisionedDNSFallback(t *testing.T) {
	t.Parallel()
	manager := newTestManager(t, &rest.Config{}, kubernetesfake.NewClientset(), nil)
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "cluster"},
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: "cluster-blue-0"}}
	client, err := manager.newOpenBaoClient(t.Context(), cluster, pod)
	require.Nil(t, client)
	require.ErrorContains(t, err, "requires an unrevisioned voter")
	require.True(t, operatorerrors.IsTransient(err))
}
