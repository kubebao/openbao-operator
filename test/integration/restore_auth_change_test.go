//go:build integration

package integration

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/restore"
)

func TestRestoreDefaultRoleChangesBeforeHold(t *testing.T) {
	t.Parallel()
	c, scheme, cfg := startIsolatedEnv(t, isolatedEnvOptions{
		crdDirs: []string{filepath.Join("..", "..", "config", "crd", "bases")},
	})
	namespace := createNamespace(t, ctx, c)
	// Only existing Shared-mode clusters can disable OIDC after creation.
	cluster := newMinimalClusterObj(namespace, "legacy")
	cluster.Spec.ControllerJWTMode = api.ControllerJWTModeShared
	require.NoError(t, c.Create(ctx, cluster))
	installControllerJWTAdmission(t, c, namespace)
	cluster.Status.Initialized = true
	require.NoError(t, c.Status().Update(ctx, cluster))
	pool := newScaleAdmissionStatefulSet(namespace, cluster.Name, map[string]string{"app": cluster.Name})
	pool.Spec.Replicas = &cluster.Spec.Replicas
	pool.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster"))}
	require.NoError(t, c.Create(ctx, pool))
	request := &api.OpenBaoRestore{
		ObjectMeta: metav1.ObjectMeta{Name: "default-role", Namespace: namespace},
		Spec: api.OpenBaoRestoreSpec{
			Cluster: cluster.Name, Image: "openbao-backup:dev",
			Source: api.RestoreSource{AllowUnverifiedSnapshot: true, Key: "snapshot.snap", Target: api.BackupTarget{
				Bucket: testBackupBucket, Endpoint: "https://storage.example.com",
			}},
		},
	}
	require.NoError(t, c.Create(ctx, request))
	step := func(reader client.Reader) error {
		t.Helper()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(request), request))
		_, err := restore.NewManager(c, scheme, nil, nil, "").WithReader(reader).Reconcile(ctx, logr.Discard(), request)
		return err
	}
	require.NoError(t, step(c))
	require.NoError(t, step(c))
	require.NotNil(t, request.Status.Execution)
	require.Equal(t, api.RestoreExecutionStagePrepared, request.Status.Execution.Stage)

	// Change the role after rendering the Job, before the live target read.
	reader, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	changed := false
	racing := interceptor.NewClient(reader, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*appsv1.StatefulSet); ok && !changed {
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
				cluster.Spec.SelfInit.OIDC.Enabled = false
				require.NoError(t, c.Update(ctx, cluster))
				changed = true
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	})
	require.ErrorContains(t, step(racing), "authentication changed")
	require.True(t, changed)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Empty(t, cluster.Annotations[constants.AnnotationRestoreHold])
	require.NotNil(t, cluster.Status.OperationLock)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(request), request))
	require.Equal(t, api.RestoreExecutionStagePrepared, request.Status.Execution.Stage)
	require.Nil(t, request.Status.Execution.CommittedAt)

	require.NoError(t, step(c))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(request), request))
	require.Equal(t, api.RestorePhaseFailed, request.Status.Phase)
	require.Nil(t, request.Status.Execution.CommittedAt)
	condition := meta.FindStatusCondition(request.Status.Conditions, restore.RestoreConfigurationConditionType)
	require.NotNil(t, condition)
	require.Equal(t, constants.ReasonAuthenticationRequired, condition.Reason)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Nil(t, cluster.Status.OperationLock)
	require.Empty(t, cluster.Annotations[constants.AnnotationRestoreHold])
	jobs := &batchv1.JobList{}
	require.NoError(t, c.List(ctx, jobs, client.InNamespace(namespace)))
	require.Empty(t, jobs.Items)
}
