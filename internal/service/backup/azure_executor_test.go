package backup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/storageenv"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portbackup "github.com/kubebao/openbao-operator/internal/port/backup"
)

func TestGuardedRetentionMode(t *testing.T) {
	require.Equal(t, "retention-azure-identity", GuardedRetentionMode(constants.StorageProviderAzure, true))
	require.Equal(t, "retention-guarded-storage", GuardedRetentionMode(constants.StorageProviderAzure, false))
	require.Equal(t, "retention-guarded-storage", GuardedRetentionMode(constants.StorageProviderGCS, false))
}

func TestAzureHTTPSExecutorRequiresMatchingStorageSettings(t *testing.T) {
	for _, mode := range []string{"backup-azure-identity", "restore-azure-identity", "retention-azure-identity"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv(constants.EnvExecutorMode, mode)
			t.Setenv(constants.EnvBackupBucket, "snapshots")
			t.Setenv(constants.EnvBackupCredentialsPath, t.TempDir())
			t.Setenv(constants.EnvBackupAzureStorageAccount, "writer")
			t.Setenv(constants.EnvBackupEndpoint, "")
			t.Setenv(constants.EnvBackupAzureContainer, "")
			id, err := storageenv.SelectAzureIdentity(storageenv.AzureIdentityConfig{
				StorageAccount: "writer", Container: "snapshots", AllowWorkloadIdentity: true,
			})
			require.NoError(t, err)
			t.Setenv(constants.EnvBackupAzureIdentity, id)
			for _, tc := range []struct {
				provider, flag, skip string
				valid                bool
			}{
				{"azure", "true", "", true},
				{"azure", "true", "false", true},
				{"azure", "", "", false},
				{"azure", "false", "", false},
				{"azure", "true", "1", false},
				{"azure", "true", "invalid", false},
				{"s3", "true", "", false},
				{"gcs", "true", "", false},
			} {
				t.Setenv(constants.EnvBackupProvider, tc.provider)
				t.Setenv(constants.EnvBackupAzureRequireHTTPS, tc.flag)
				t.Setenv(constants.EnvBackupInsecureSkipVerify, tc.skip)
				cfg := &ExecutorConfig{}
				err := loadStorageConfig(cfg)
				if tc.valid {
					require.NoError(t, err)
					require.True(t, cfg.AzureRequireHTTPS)
				} else {
					require.ErrorContains(t, err, "Azure HTTPS", "%+v", tc)
				}
			}
		})
	}
}

func TestAzureBackupWaitsForWriterAndRechecksBeforeSubmission(t *testing.T) {
	for _, trigger := range []string{"scheduled", "manual"} {
		t.Run(trigger, func(t *testing.T) {
			cluster := newTestClusterWithBackup("source", "default")
			cluster.Spec.Profile = api.ProfileHardened
			cluster.Spec.Network = &api.NetworkConfig{EgressRules: []networkingv1.NetworkPolicyEgressRule{{
				To:    []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "192.0.2.10/32"}}},
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(443))}},
			}}}
			cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			cluster.Spec.Backup.Target = api.BackupTarget{Provider: constants.StorageProviderAzure, Bucket: "snapshots",
				Azure:                &api.AzureTargetConfig{StorageAccount: "writer"},
				CredentialsSecretRef: &corev1.LocalObjectReference{Name: "writer"}}
			cluster.Status.Initialized = true
			now := time.Date(2026, 10, 23, 4, 0, 0, 0, time.UTC)
			cluster.Status.Backup.NextScheduledBackup = ptrToTime(now.Add(-time.Hour))
			if trigger == "manual" {
				cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "request"}
				cluster.Status.Backup.NextScheduledBackup = nil
			}
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "writer", Namespace: cluster.Namespace}}
			c := newTestClient(t, cluster, secret)
			m := newBackupManager(c)
			observation, err := m.observeBackup(t.Context(), logr.Discard(), cluster, now)
			require.NoError(t, err)
			require.True(t, observation.due)
			require.Equal(t, backupDecisionBlocked, decideBackup(observation).kind)
			require.NotNil(t, observation.precondition)
			require.Equal(t, constants.ReasonCredentialsSecretInvalid, observation.precondition.reason)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(secret), secret))
			secret.Data = map[string][]byte{"accountKey": []byte("d3JpdGVy")}
			require.NoError(t, c.Update(t.Context(), secret))
			observation, err = m.observeBackup(t.Context(), logr.Discard(), cluster, now)
			require.NoError(t, err)
			require.Equal(t, backupDecisionCreate, decideBackup(observation).kind)
			secret.Data = nil
			require.NoError(t, c.Update(t.Context(), secret))
			_, err = m.buildPreparedJob(t.Context(), cluster, JobOptions{JobName: "scheduled"})
			require.ErrorContains(t, err, "accountKey")
			_, err = m.BuildPreUpgradeJob(t.Context(), cluster, portbackup.JobBuildOptions{JobName: "upgrade"})
			require.ErrorContains(t, err, "accountKey")
		})
	}
}

func TestAzurePreUpgradeUsesLiveWriter(t *testing.T) {
	cluster := newTestClusterWithBackup("source", "default")
	cluster.Spec.Profile = api.ProfileHardened
	cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
	cluster.Spec.Backup.Target = api.BackupTarget{Provider: constants.StorageProviderAzure, Bucket: "snapshots",
		Azure:                &api.AzureTargetConfig{StorageAccount: "writer"},
		CredentialsSecretRef: &corev1.LocalObjectReference{Name: "writer"}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "writer", Namespace: cluster.Namespace}}
	secret.Data = map[string][]byte{"accountKey": []byte("d3JpdGVy")}
	cached := newTestClient(t, secret.DeepCopy())
	secret.Data = map[string][]byte{"connectionString": []byte("AccountName=writer;AccountKey=bmV3")}
	live := newTestClient(t, secret)
	snapshots := newBackupManager(cached).WithReader(live)
	opts := portbackup.JobBuildOptions{JobName: "snapshot"}
	job, err := snapshots.BuildPreUpgradeJob(t.Context(), cluster, opts)
	require.NoError(t, err)
	env := job.Spec.Template.Spec.Containers[0].Env
	require.Contains(t, env, corev1.EnvVar{Name: constants.EnvBackupAzureRequireHTTPS, Value: "true"})
	var method string
	for _, v := range env {
		if v.Name == constants.EnvBackupAzureIdentity {
			method, _, _ = strings.Cut(v.Value, ":")
		}
	}
	require.Equal(t, "connectionString-key", method)

	require.NoError(t, live.Delete(t.Context(), secret))
	job, err = snapshots.BuildPreUpgradeJob(t.Context(), cluster, opts)
	require.Error(t, err)
	require.Nil(t, job, "the usable cached Secret cannot authorize a Job")
}

func TestAzureHTTPSPreUpgradeJobs(t *testing.T) {
	const mirror = "registry.example.test/backup:0.7.1"
	t.Setenv(constants.EnvOperatorBackupImage, mirror)
	for _, tc := range []struct {
		name, override, digest, wantImage string
	}{
		{"default mirror", "", "", mirror},
		{"explicit older executor", "backup:0.7.0", "", "backup:0.7.0"},
		{"verified mirror", mirror, "registry.example.test/backup@sha256:verified", "registry.example.test/backup@sha256:verified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newTestClusterWithBackup("source", "default")
			cluster.Spec.Profile = api.ProfileHardened
			cluster.Spec.Backup.Image = tc.override
			cluster.Spec.Backup.Target = api.BackupTarget{Provider: constants.StorageProviderAzure, Bucket: "snapshots",
				Azure:            &api.AzureTargetConfig{StorageAccount: "writer"},
				WorkloadIdentity: &api.WorkloadIdentityConfig{PodLabels: map[string]string{"identity": "writer"}}}
			cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			manager := &Manager{}
			job, err := manager.BuildPreUpgradeJob(t.Context(), cluster, portbackup.JobBuildOptions{
				JobName: "snapshot", FilenamePrefix: constants.BackupTypePreUpgrade,
				TargetStatefulSetName: "source-blue", VerifiedExecutorDigest: tc.digest,
			})
			require.NoError(t, err)
			container := job.Spec.Template.Spec.Containers[0]
			require.Equal(t, tc.wantImage, container.Image)
			require.Equal(t, []string{"backup-azure-identity"}, executorModes(container.Env))
			id, err := storageenv.SelectAzureIdentity(storageenv.AzureIdentityConfig{
				StorageAccount: "writer", Container: "snapshots", AllowWorkloadIdentity: true,
			})
			require.NoError(t, err)
			require.Contains(t, container.Env, corev1.EnvVar{Name: constants.EnvBackupAzureIdentity, Value: id})
			require.Contains(t, container.Env, corev1.EnvVar{Name: constants.EnvBackupAzureRequireHTTPS, Value: "true"})
			require.Contains(t, container.Env, corev1.EnvVar{Name: constants.EnvStatefulSetName, Value: "source-blue"})
		})
	}
}

func TestAzureExecutorRejectsUnboundModes(t *testing.T) {
	for _, mode := range []string{"backup-azure-https", "restore-azure-https", "retention-azure-https",
		"backup-azure-identity", "restore-azure-identity", "retention-azure-identity"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv(constants.EnvExecutorMode, mode)
			t.Setenv(constants.EnvBackupProvider, "azure")
			t.Setenv(constants.EnvBackupAzureRequireHTTPS, "true")
			t.Setenv(constants.EnvBackupAzureIdentity, "")
			t.Setenv(constants.EnvBackupInsecureSkipVerify, "")
			require.ErrorContains(t, loadStorageConfig(&ExecutorConfig{}), "identity selection")
		})
	}
}

func TestAzureExecutorChecksMountedIdentity(t *testing.T) {
	const key = "c3ludGhldGlj"
	const connection = "AccountName=writer;AccountKey=" + key
	const rotated = "AccountName=writer;AccountKey=bmV3"
	for _, tc := range []struct {
		name, selectedConnection, selectedKey, mountedConnection, mountedKey string
		valid                                                                bool
	}{
		{"rotated connection", connection, key, rotated, "invalid!", true},
		{"rotated key", "", key, "", "bmV3", true},
		{"workload", "", "", "", "", true},
		{"lost connection", connection, key, "", key, false},
		{"lost key", "", key, "", "", false},
		{"blank key", "", key, "", " ", false},
		{"unreadable key", "", key, "", "directory", false},
		{"unreadable connection", connection, key, "directory", key, false},
		{"unreadable higher priority", "", key, "directory", key, false},
		{"added connection", "", key, connection, key, false},
		{"added key", "", "", "", key, false},
		{"invalid connection", connection, key, "invalid!", key, false},
		{"invalid key", "", key, "", "invalid!", false},
		{"changed account", connection, "", "AccountName=other;AccountKey=" + key, "", false},
		{"changed destination", connection, "", connection + ";BlobEndpoint=https://objects.example.test", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, value := range map[string]string{"connectionString": tc.mountedConnection, "accountKey": tc.mountedKey} {
				if value == "directory" {
					require.NoError(t, os.Mkdir(filepath.Join(dir, name), 0o700))
				} else if value != "" {
					require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600))
				}
			}
			id, err := storageenv.SelectAzureIdentity(storageenv.AzureIdentityConfig{
				StorageAccount: "writer", Container: "snapshots", AllowWorkloadIdentity: true,
				AccountKey: tc.selectedKey, ConnectionString: tc.selectedConnection,
			})
			require.NoError(t, err)
			t.Setenv(constants.EnvBackupCredentialsPath, dir)
			t.Setenv(constants.EnvBackupProvider, "azure")
			t.Setenv(constants.EnvBackupBucket, "legacy")
			t.Setenv(constants.EnvBackupAzureContainer, "snapshots")
			t.Setenv(constants.EnvBackupAzureStorageAccount, "writer")
			t.Setenv(constants.EnvBackupEndpoint, "")
			t.Setenv(constants.EnvBackupAzureRequireHTTPS, "true")
			t.Setenv(constants.EnvBackupAzureIdentity, id)
			t.Setenv(constants.EnvBackupInsecureSkipVerify, "false")
			for _, mode := range []string{"backup-azure-identity", "restore-azure-identity", "retention-azure-identity"} {
				t.Setenv(constants.EnvExecutorMode, mode)
				cfg := &ExecutorConfig{}
				err := loadStorageConfig(cfg)
				if tc.valid {
					require.NoError(t, err)
					require.Equal(t, tc.mountedConnection, cfg.AzureConnectionString)
					continue
				}
				require.Error(t, err)
				require.NotContains(t, err.Error(), key)
				require.NotContains(t, err.Error(), "invalid!")
			}
		})
	}
}
