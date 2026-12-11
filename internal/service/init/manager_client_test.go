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

func TestNewOpenBaoClientUsesClusterUID(t *testing.T) {
	t.Parallel()
	clients := openbao.NewClientManager(portopenbao.ClientConfig{})
	t.Cleanup(clients.Close)
	manager := newTestManager(t, &rest.Config{}, kubernetesfake.NewClientset(), clients)
	for _, tt := range []struct {
		uid types.UID
		ip  string
		url string
	}{
		{uid: "old-uid", ip: "192.0.2.1", url: "https://192.0.2.1:8200"},
		{uid: "new-uid", ip: "2001:db8::1", url: "https://[2001:db8::1]:8200"},
	} {
		t.Run(string(tt.uid), func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "same-name", UID: tt.uid},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: "same-name-blue-0"},
				Status:     corev1.PodStatus{PodIP: tt.ip},
			}
			client, err := manager.newOpenBaoClient(t.Context(), cluster, pod)
			require.NoError(t, err)
			require.Equal(t, tt.url, client.BaseURL())
		})
	}
	require.ElementsMatch(t, []string{"old-uid", "new-uid"}, clients.ClusterKeys())
}

func TestNewOpenBaoClientWaitsForPodIP(t *testing.T) {
	t.Parallel()
	manager := newTestManager(t, &rest.Config{}, kubernetesfake.NewClientset(), nil)
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "cluster"},
	}
	client, err := manager.newOpenBaoClient(t.Context(), cluster, &corev1.Pod{})
	require.Nil(t, client)
	require.ErrorContains(t, err, "has no valid IP address")
	require.True(t, operatorerrors.IsTransient(err))
}
