//go:build integration

package integration

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/deletionops"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/backup"
	"github.com/kubebao/openbao-operator/internal/service/provisioner"
	"github.com/kubebao/openbao-operator/internal/service/restore"
)

func TestCRD_RestoreTestVersionPolicy(t *testing.T) {
	namespace := newTestNamespace(t)
	for _, tc := range []struct {
		name, version, image string
		valid                bool
	}{
		{name: "inherit", valid: true},
		{name: "pin", version: "2.7.2", valid: true},
		{name: "future-patch", version: "2.7.99", valid: true},
		{name: "future-minor", version: "2.8.0", valid: true},
		{name: "future-major", version: "3.0.0", valid: true},
		{name: "custom-pinned", version: "2.7.2", image: "registry.example/bao:custom", valid: true},
		{name: "build-missing-image", version: "2.7.2+build.1"},
		{name: "build-blank-image", version: "2.7.2+build.1", image: " "},
		{name: "build-custom-image", version: "2.7.2+build.1", image: "registry.example/bao:custom", valid: true},
		{name: "custom-unpinned", image: "registry.example/bao:custom"},
		{name: "old", version: "2.6.5"},
		{name: "prerelease", version: "2.8.0-rc.1"},
		{name: "malformed", version: "latest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newMinimalClusterObj(namespace, tc.name)
			template := newFreshRestoreRequest(namespace, tc.name).Spec.ClusterTemplate
			template.Version, template.Image = tc.version, tc.image
			cluster.Spec.Backup = &api.BackupSchedule{
				Schedule: "0 0 * * *", Target: api.BackupTarget{Bucket: "snapshots", Endpoint: "https://storage.example"},
				RestoreTest: &api.RestoreTest{EverySuccessfulBackups: 1, Namespace: namespace,
					CredentialsSecretRef: &corev1.LocalObjectReference{Name: "storage"}, ClusterTemplate: *template},
			}
			err := k8sClient.Create(ctx, cluster, client.DryRunAll)
			if tc.valid {
				require.NoError(t, err)
			} else {
				requireInvalidRequest(t, err)
			}
		})
	}
}

func TestSourceDeletionDuringRejectedRestoreTestReleasesReservation(t *testing.T) {
	namespace := newTestNamespace(t)
	cluster := newMinimalClusterObj(namespace, "rejected-restore-test")
	cluster.Finalizers = []string{api.OpenBaoClusterFinalizer}
	cluster.Spec.Backup = &api.BackupSchedule{Schedule: "0 0 1 1 *", Image: "backup:dev", JWTAuthRole: "backup",
		Target: api.BackupTarget{Endpoint: "https://storage.example", Bucket: "snapshots"},
		RestoreTest: &api.RestoreTest{EverySuccessfulBackups: 1, Namespace: namespace,
			CredentialsSecretRef: &corev1.LocalObjectReference{Name: "storage-reader"},
			ClusterTemplate:      *newFreshRestoreRequest(namespace, "template").Spec.ClusterTemplate},
	}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	updateClusterStatus(t, cluster, func(status *api.OpenBaoClusterStatus) {
		status.Initialized = true
		stamp := metav1.Now()
		status.Backup = &api.BackupStatus{SuccessfulBackups: 1, LastBackupName: "snapshot", LastBackupTime: &stamp,
			LatestSnapshot: &api.BackupSnapshotSummary{ClusterID: "source", Version: "2.7.0", Size: 123, Digest: "sha256:" + strings.Repeat("b", 64)}}
	})
	base := newControllerClient(t)
	creates := 0
	wrapped := interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*api.OpenBaoRestore); !ok {
				return c.Create(ctx, obj, opts...)
			}
			if len((&client.CreateOptions{}).ApplyOptions(opts).DryRun) != 0 {
				return nil
			}
			creates++
			live := &api.OpenBaoCluster{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), live))
			require.NotNil(t, live.Status.Backup.RestoreTest.Active)
			require.NoError(t, c.Delete(ctx, live))
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), live))
			require.Greater(t, live.Generation, cluster.Generation, "API-server deletion changes the source generation")
			return apierrors.NewForbidden(schema.GroupResource{Group: "kubebao.org", Resource: "openbaorestores"}, obj.GetName(), fmt.Errorf("destination rejected creation"))
		},
	})
	manager := backup.NewManager(wrapped, k8sScheme, portopenbao.ClientConfig{}, nil, "").WithReader(wrapped).
		WithAdminOpsStatusMutator(adminopsstatus.NewMutator(wrapped, wrapped))
	_, err := manager.Reconcile(ctx, logr.Discard(), cluster)
	require.NoError(t, err)
	require.Equal(t, 1, creates)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Nil(t, cluster.Status.Backup.RestoreTest.Active)
	require.Equal(t, api.RestoreTestFailed, cluster.Status.Backup.RestoreTest.Last.Outcome)
	deletionResult1, deletionErr1 := deletionops.Handle(ctx, logr.Discard(), deletionops.Dependencies{Client: k8sClient}, cluster)
	require.NoError(t, deletionErr1)
	require.Zero(t, deletionResult1.RequeueAfter)
	cluster.Finalizers = nil
	require.NoError(t, k8sClient.Update(ctx, cluster))
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)))
}

type azureRestoreVerifier struct{}

func (azureRestoreVerifier) Verify(context.Context, string, imageverify.VerifyConfig) (string, error) {
	return "registry.example.test/backup@sha256:" + strings.Repeat("a", 64), nil
}

func TestAzureRestoreRechecksReaderBeforeHold(t *testing.T) {
	namespace := newTestNamespace(t)
	cluster := newValidHardenedAdmissionCluster(namespace, "azure-target")
	cluster.Spec.Network = &api.NetworkConfig{EgressRules: []networkingv1.NetworkPolicyEgressRule{{
		To:    []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "192.0.2.10/32"}}},
		Ports: []networkingv1.NetworkPolicyPort{{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(443))}},
	}}}
	cluster.Spec.OperatorImageVerification = &api.ImageVerificationConfig{
		Enabled: true, Issuer: "https://issuer.example.test", Subject: "backup",
		FailurePolicy: constants.ImageVerificationFailurePolicyBlock,
	}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) { s.Initialized = true })
	createRestoreVoterPool(t, cluster)
	reader := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: namespace}}
	require.NoError(t, k8sClient.Create(ctx, reader))
	request := &api.OpenBaoRestore{ObjectMeta: metav1.ObjectMeta{Name: "azure-read", Namespace: namespace},
		Spec: api.OpenBaoRestoreSpec{
			Cluster: cluster.Name, Image: "registry.example.test/backup:dev", JWTAuthRole: "restore",
			Source: api.RestoreSource{AllowUnverifiedSnapshot: true, Key: "snapshot.snap", Target: api.BackupTarget{
				Provider: constants.StorageProviderAzure, Bucket: "snapshots",
				Azure:                &api.AzureTargetConfig{StorageAccount: "reader"},
				CredentialsSecretRef: &corev1.LocalObjectReference{Name: reader.Name},
			}},
		}}
	require.NoError(t, k8sClient.Create(ctx, request))
	controller := newControllerClient(t)
	step := func() {
		t.Helper()
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(request), request))
		manager := restore.NewManager(controller, k8sScheme, nil, azureRestoreVerifier{}, "")
		_, err := manager.Reconcile(ctx, logr.Discard(), request)
		require.NoError(t, err)
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(request), request))
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	}
	step()
	step()
	require.Equal(t, api.RestorePhaseValidating, request.Status.Phase)
	require.Nil(t, cluster.Status.OperationLock)
	require.Empty(t, cluster.Annotations[constants.AnnotationRestoreHold])
	reader.Data = map[string][]byte{"accountKey": []byte("cmVhZGVy")}
	require.NoError(t, k8sClient.Update(ctx, reader))
	step()
	require.NotNil(t, request.Status.Execution)
	require.Equal(t, api.RestoreExecutionStagePrepared, request.Status.Execution.Stage)
	reader.Data = map[string][]byte{"caCert": []byte("trust-only")}
	require.NoError(t, k8sClient.Update(ctx, reader))
	step()
	require.Nil(t, request.Status.Execution.CommittedAt)
	require.Empty(t, cluster.Annotations[constants.AnnotationRestoreHold])
	job := &batchv1.Job{}
	key := client.ObjectKey{Namespace: namespace, Name: request.Status.Execution.JobName}
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, job)))
	reader.Data = map[string][]byte{"connectionString": []byte("AccountName=reader;AccountKey=cmVhZGVy")}
	require.NoError(t, k8sClient.Update(ctx, reader))
	step()
	require.NoError(t, k8sClient.Get(ctx, key, job))
	require.Equal(t, job.UID, request.Status.Execution.JobUID)
	env := envVarMap(job.Spec.Template.Spec.Containers[0].Env)
	require.Equal(t, constants.ExecutorModeRestoreAzureIdentity, env[constants.EnvExecutorMode])
	require.Regexp(t, "^connectionString-key:[0-9a-f]{64}$", env[constants.EnvBackupAzureIdentity])
}

func TestAzureRestoreTestSourceAdmission(t *testing.T) {
	installRestoreExecutionPolicy(t)
	namespace := newTestNamespace(t)
	setRestoreDestinationApproval(t, namespace, "true")
	controller := newPrivilegedImpersonatedClient(t, controllerUsername)
	request := newFreshRestoreRequest(namespace, "azure-test")
	request.Spec.TargetLifecycle = api.RestoreTargetLifecycleDisposable
	request.Spec.Source.Target.Provider = constants.StorageProviderAzure
	request.Spec.Source.Target.Azure = &api.AzureTargetConfig{StorageAccount: "primary"}
	request.Spec.Source.Target.CredentialsSecretRef = &corev1.LocalObjectReference{Name: "reader"}
	request.Annotations = map[string]string{
		constants.AnnotationRestoreTestSource:      "source-uid",
		constants.AnnotationRestoreTestAzureSource: "primary/source/Hardened",
	}
	require.Eventually(t, func() bool {
		err := k8sClient.Create(ctx, request.DeepCopy(), client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), "Only the controller can assign a restore test source")
	}, 10*time.Second, 100*time.Millisecond)
	ordinary := request.DeepCopy()
	ordinary.Annotations = nil
	require.NoError(t, k8sClient.Create(ctx, ordinary.DeepCopy(), client.DryRunAll))
	// An empty value still assigns a protected key. Older requests can
	// retain an empty source UID, but writers cannot add or remove it.
	for _, key := range []string{constants.AnnotationRestoreTestSource, constants.AnnotationRestoreTestAzureSource} {
		empty := ordinary.DeepCopy()
		empty.Annotations = map[string]string{key: ""}
		requireAdmissionDenied(t, k8sClient.Create(ctx, empty, client.DryRunAll))
	}
	legacy := newFreshRestoreRequest(namespace, "legacy-empty-source")
	legacy.Annotations = map[string]string{constants.AnnotationRestoreTestSource: ""}
	require.NoError(t, controller.Create(ctx, legacy))
	requireAdmissionDenied(t, controller.Create(ctx, ordinary, client.DryRunAll))
	require.NoError(t, controller.Create(ctx, request))
	for _, writer := range []client.Client{k8sClient, controller} {
		updated := legacy.DeepCopy()
		updated.Annotations["example.test/note"] = "unchanged legacy source"
		require.NoError(t, writer.Patch(ctx, updated, client.MergeFrom(legacy), client.DryRunAll))
		delete(updated.Annotations, constants.AnnotationRestoreTestSource)
		requireAdmissionDenied(t, writer.Patch(ctx, updated, client.MergeFrom(legacy), client.DryRunAll))
		for _, key := range []string{constants.AnnotationRestoreTestSource, constants.AnnotationRestoreTestAzureSource} {
			changed := request.DeepCopy()
			delete(changed.Annotations, key)
			requireAdmissionDenied(t, writer.Patch(ctx, changed, client.MergeFrom(request), client.DryRunAll))
			changed.Annotations[key] = "primary/source/Development"
			requireAdmissionDenied(t, writer.Patch(ctx, changed, client.MergeFrom(request), client.DryRunAll))
		}
		changed := request.DeepCopy()
		changed.Annotations = nil
		requireAdmissionDenied(t, writer.Patch(ctx, changed, client.MergeFrom(request), client.DryRunAll))
		changed = request.DeepCopy()
		changed.Annotations["example.test/note"] = "unchanged source"
		require.NoError(t, writer.Patch(ctx, changed, client.MergeFrom(request), client.DryRunAll))
	}
	require.NoError(t, controller.Delete(ctx, request))
	require.NoError(t, controller.Delete(ctx, legacy))
}

func TestRestoreTestSourceProfileAdmission(t *testing.T) {
	installRestoreExecutionPolicy(t)
	namespace := newTestNamespace(t)
	waitForOpenBaoClusterAdmissionPolicies(t, namespace)
	for _, provider := range []string{constants.StorageProviderAzure, constants.StorageProviderS3, constants.StorageProviderGCS} {
		t.Run(provider, func(t *testing.T) {
			source := newValidHardenedAdmissionCluster(namespace, "source-"+provider)
			source.Spec.Profile = api.ProfileDevelopment
			source.Spec.Network = &api.NetworkConfig{
				EgressRules: []networkingv1.NetworkPolicyEgressRule{{
					To:    []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "192.0.2.10/32"}}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(443))}},
				}},
			}
			target := api.BackupTarget{Provider: provider, Bucket: "snapshots",
				CredentialsSecretRef: &corev1.LocalObjectReference{Name: "writer"}}
			switch provider {
			case constants.StorageProviderAzure:
				target.Azure = &api.AzureTargetConfig{StorageAccount: "primary"}
			case constants.StorageProviderS3:
				target.Endpoint = "https://storage.example.com"
			case constants.StorageProviderGCS:
				source.Spec.Profile = api.ProfileHardened
			}
			source.Spec.Backup = &api.BackupSchedule{Schedule: "0 0 1 1 *", JWTAuthRole: "backup", Target: target}
			require.NoError(t, k8sClient.Create(ctx, source))
			// Wait for policy activation independently of the source profile check.
			require.Eventually(t, func() bool {
				held := source.DeepCopy()
				held.Annotations = map[string]string{constants.AnnotationRestoreHold: "unrelated"}
				err := k8sClient.Patch(ctx, held, client.MergeFrom(source), client.DryRunAll)
				return err != nil && strings.Contains(err.Error(), "Only the controller can change a restore hold")
			}, 10*time.Second, 100*time.Millisecond)

			// A patch prepared before reservation still sees the live reservation
			// at admission, even after the restore controller's final source read.
			changed := source.DeepCopy()
			changed.Spec.Profile = api.ProfileHardened
			if source.Spec.Profile == api.ProfileHardened {
				changed.Spec.Profile = api.ProfileDevelopment
			}
			patch := client.MergeFrom(source.DeepCopy())
			require.NoError(t, k8sClient.Patch(ctx, changed.DeepCopy(), patch, client.DryRunAll))
			updateClusterStatus(t, source, func(status *api.OpenBaoClusterStatus) {
				status.Backup = &api.BackupStatus{RestoreTest: &api.RestoreTestStatus{Active: &api.RestoreTestRun{
					Namespace: "destination", Name: "restore-test", Key: "snapshot", StartedAt: metav1.Now(),
				}}}
			})
			const denial = "before changing the source profile"
			err := k8sClient.Patch(ctx, changed.DeepCopy(), patch)
			requireAdmissionDenied(t, err)
			require.ErrorContains(t, err, denial)

			// Removing the schedule must neither cancel the run nor unlock the source.
			disabled := source.DeepCopy()
			disabled.Spec.Backup = nil
			require.NoError(t, k8sClient.Patch(ctx, disabled, client.MergeFrom(source)))
			updateClusterStatus(t, source, func(status *api.OpenBaoClusterStatus) {
				status.Backup.RestoreTest.Active.UID = "child-uid"
			})
			for _, writer := range []client.Client{k8sClient, newControllerClient(t)} {
				err = writer.Patch(ctx, changed.DeepCopy(), patch)
				requireAdmissionDenied(t, err)
				require.ErrorContains(t, err, denial)
			}
			updateClusterStatus(t, source, func(status *api.OpenBaoClusterStatus) {
				status.Backup.RestoreTest.Active = nil
			})
			require.NoError(t, k8sClient.Patch(ctx, changed, patch))
			require.Nil(t, changed.Spec.Backup)
		})
	}
}

func recoveryFileAudit() []api.RestoreFileAuditDevice {
	return []api.RestoreFileAuditDevice{{
		Type: "file", Path: "secure-audit", FileOptions: api.FileAuditOptions{FilePath: "/openbao/audit/audit.jsonl", Mode: "0600"},
	}}
}

func TestRestoreAuditClaimRequiresDestinationUse(t *testing.T) {
	installRestoreExecutionPolicy(t)
	source, destination := newTestNamespace(t), newTestNamespace(t)
	waitForOpenBaoClusterAdmissionPolicies(t, source)
	setRestoreDestinationApproval(t, destination, "true")
	username := "audit-claim-" + source
	grantTenantOpenBaoWriteAccess(t, source, username)
	grantNamespacedResourceVerbs(t, destination, username, "restore-author", "kubebao.org", "*", nil, "*")
	grantNamespacedResourceVerbs(t, destination, username, "transit-reader", "", "secrets", []string{"transit", "reader"}, "get")
	grantNamespacedResourceVerbs(t, source, username, "source-audit", "", "persistentvolumeclaims", []string{"audit"}, "use")
	author := newImpersonatedClient(t, username)
	manual := newFreshRestoreRequest(destination, "audit-restore")
	manual.Spec.ClusterTemplate.AuditFileStorage = &api.RestoreAuditFileStorage{
		Mode: api.AuditFileStorageModeExistingPVC, ExistingClaimName: "audit", Devices: recoveryFileAudit(),
	}
	cluster := newMinimalClusterObj(source, "audit-source")
	cluster.Spec.InitContainer = nil
	cluster.Spec.Backup = &api.BackupSchedule{
		Schedule: "0 0 * * *", JWTAuthRole: "backup", Target: manual.Spec.Source.Target,
		RestoreTest: &api.RestoreTest{
			EverySuccessfulBackups: 1, Namespace: destination,
			CredentialsSecretRef: &corev1.LocalObjectReference{Name: "reader"},
			ClusterTemplate:      *manual.Spec.ClusterTemplate.DeepCopy(),
		},
	}
	for _, obj := range []client.Object{manual, cluster} {
		require.ErrorContains(t, author.Create(ctx, obj, client.DryRunAll), "destination audit PVC")
	}
	grantNamespacedResourceVerbs(t, destination, username, "audit-claim", "", "persistentvolumeclaims", []string{"audit"}, "use")
	for _, obj := range []client.Object{manual, cluster} {
		require.NoError(t, author.Create(ctx, obj, client.DryRunAll))
	}
	invalid := manual.DeepCopy()
	invalid.Spec.ClusterTemplate.AuditFileStorage.Mode = api.AuditFileStorageModeManagedPVC
	require.ErrorContains(t, k8sClient.Create(ctx, invalid, client.DryRunAll), "ExistingPVC")
	invalid = manual.DeepCopy()
	invalid.Spec.ClusterTemplate.AuditFileStorage.Devices = nil
	require.ErrorContains(t, k8sClient.Create(ctx, invalid, client.DryRunAll), "auditFileStorage.devices")
	invalid = manual.DeepCopy()
	invalid.Spec.ClusterTemplate.AuditFileStorage.Devices[0].Type = "http"
	require.ErrorContains(t, k8sClient.Create(ctx, invalid, client.DryRunAll), "Unsupported value")
}

func TestRestoreTestReservesOneRequestAcrossRestarts(t *testing.T) {
	installRestoreExecutionPolicy(t)
	namespace := newTestNamespace(t)
	waitForOpenBaoClusterAdmissionPolicies(t, namespace)
	destination := newTestNamespace(t)
	setRestoreDestinationApproval(t, destination, "")
	controller := newImpersonatedClient(t, controllerUsername)
	for _, ns := range []string{namespace, destination} {
		require.NoError(t, newPrivilegedImpersonatedClient(t, provisionerUsername).Create(ctx, provisioner.GenerateTenantRole(ns)))
		require.NoError(t, newPrivilegedImpersonatedClient(t, provisionerUsername).Create(ctx, provisioner.GenerateTenantRoleBinding(ns,
			provisioner.OperatorServiceAccount{Namespace: "openbao-operator-system", Name: "openbao-operator-controller"})))
		waitForResourceAuthorization(t, controllerUsername, ns, "kubebao.org", "openbaorestores", "", "create")
	}
	manager := func() *backup.Manager {
		return backup.NewManager(controller, k8sScheme, portopenbao.ClientConfig{}, nil, "").WithReader(controller).
			WithAdminOpsStatusMutator(adminopsstatus.NewMutator(controller, controller))
	}
	cluster := newMinimalClusterObj(namespace, "restore-test-source")
	cluster.Spec.Backup = &api.BackupSchedule{Schedule: "0 0 1 1 *", Image: "backup:dev", JWTAuthRole: "backup",
		Target: api.BackupTarget{Endpoint: "https://storage.example", Bucket: "snapshots"},
		RestoreTest: &api.RestoreTest{EverySuccessfulBackups: 1, Namespace: destination,
			CredentialsSecretRef: &corev1.LocalObjectReference{Name: "storage-reader"},
			ClusterTemplate: api.RestoreClusterTemplate{
				ImagePullSecrets: []corev1.LocalObjectReference{{Name: "registry-a"}, {Name: "registry-b"}}, Storage: api.StorageConfig{Size: "1Gi"},
				TLS:    api.TLSConfig{Enabled: true, Mode: api.TLSModeOperatorManaged, RotationPeriod: "720h"},
				Unseal: api.UnsealConfig{Type: "transit", Transit: &api.TransitSealConfig{Address: "https://seal.example", KeyName: "recovery", MountPath: "transit"}, CredentialsSecretRef: &corev1.LocalObjectReference{Name: "transit"}}},
		},
	}
	audit := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "recovery-audit", Namespace: destination},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, audit))
	cluster.Spec.Backup.RestoreTest.ClusterTemplate.AuditFileStorage = &api.RestoreAuditFileStorage{
		Mode: api.AuditFileStorageModeExistingPVC, ExistingClaimName: audit.Name, Devices: recoveryFileAudit(),
	}
	// Source write authority does not grant destination restore authority.
	username := "restore-test-source-editor"
	grantTenantOpenBaoWriteAccess(t, namespace, username)
	candidate := cluster.DeepCopy()
	candidate.Spec.InitContainer = nil
	candidate.Spec.Backup.Image = ""
	err := newImpersonatedClient(t, username).Create(ctx, candidate, client.DryRunAll)
	require.ErrorContains(t, err, "create authority for destination openbaorestores")
	require.NoError(t, k8sClient.Create(ctx, cluster))
	grantClusterOpenBaoVerbs(t, namespace, cluster.Name, username, "source-images", "usecustomexecutables")
	// The controller has no destination Secret-reader Role before a child exists.
	require.True(t, apierrors.IsForbidden(controller.Get(ctx, client.ObjectKey{Namespace: destination, Name: "transit"}, &corev1.Secret{})))
	before := cluster.DeepCopy()
	cluster.Finalizers = []string{api.OpenBaoClusterFinalizer}
	require.NoError(t, controller.Patch(ctx, cluster, client.MergeFrom(before)))
	before = cluster.DeepCopy()
	cluster.Annotations = map[string]string{"test": "metadata-only"}
	require.NoError(t, newImpersonatedClient(t, username).Patch(ctx, cluster, client.MergeFrom(before)))
	updateClusterStatus(t, cluster, func(status *api.OpenBaoClusterStatus) {
		status.Initialized = true
		stamp := metav1.Now()
		status.Backup = &api.BackupStatus{SuccessfulBackups: 1, LastBackupName: "snapshot", LastBackupTime: &stamp,
			LatestSnapshot: &api.BackupSnapshotSummary{ClusterID: "native-source", Version: "2.7.2", Size: 123, Digest: "sha256:" + strings.Repeat("a", 64)}}
	})
	_, err = manager().Reconcile(ctx, logr.Discard(), cluster)
	require.NoError(t, err)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Nil(t, cluster.Status.Backup.RestoreTest.Active)
	require.Equal(t, "DestinationRejected", meta.FindStatusCondition(cluster.Status.Backup.RestoreTest.Conditions, "Passed").Reason)
	children := &api.OpenBaoRestoreList{}
	require.NoError(t, k8sClient.List(ctx, children, client.InNamespace(destination)))
	require.Empty(t, children.Items)

	setRestoreDestinationApproval(t, destination, "true")
	for i := 0; i < 4; i++ {
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		// A new Manager models process restart without an in-memory reservation.
		_, err := manager().Reconcile(ctx, logr.Discard(), cluster)
		require.NoError(t, err)
	}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	run := cluster.Status.Backup.RestoreTest.Active
	require.NotNil(t, run)
	require.NotEmpty(t, run.UID)
	require.NoError(t, k8sClient.List(ctx, children, client.InNamespace(destination)))
	require.Len(t, children.Items, 1)
	child := &children.Items[0]
	require.Equal(t, api.RestoreTargetLifecycleDisposable, child.Spec.TargetLifecycle)
	require.Equal(t, cluster.Status.Backup.LatestSnapshot.Digest, child.Spec.Source.ExpectedDigest)
	require.Empty(t, cluster.Spec.Backup.RestoreTest.ClusterTemplate.Version)
	require.Equal(t, "2.7.2", child.Spec.ClusterTemplate.Version)
	require.Equal(t, child.Spec.Source.ExpectedVersion, child.Spec.ClusterTemplate.Version)

	// Target admission must also succeed before the provisioner has granted
	// access to the referenced Secrets. The configuring user already delegated them.
	restoreManager := restore.NewManager(controller, k8sScheme, nil, nil, "").WithReader(controller)
	for range 3 {
		require.NoError(t, controller.Get(ctx, client.ObjectKeyFromObject(child), child))
		_, err := restoreManager.Reconcile(ctx, logr.Discard(), child)
		require.NoError(t, err)
	}
	require.NotNil(t, child.Status.Target)
	require.NotEmpty(t, child.Status.Target.UID)
	target := &api.OpenBaoCluster{}
	require.NoError(t, controller.Get(ctx, client.ObjectKey{Namespace: destination, Name: child.Spec.Cluster}, target))
	require.Equal(t, child.Status.Target.UID, target.UID)
	require.Equal(t, audit.UID, child.Status.Target.AuditPVCUID)
	require.Equal(t, &api.AuditFileStorageConfig{
		Mode: api.AuditFileStorageModeExistingPVC, ExistingClaimName: audit.Name, MountPath: "/openbao/audit",
	}, target.Spec.AuditFileStorage)
	require.Equal(t, []api.AuditDevice{{
		Type: "file", Path: "secure-audit", FileOptions: &api.FileAuditOptions{FilePath: "/openbao/audit/audit.jsonl", Mode: "0600"},
	}}, target.Spec.Audit)
	require.True(t, apierrors.IsForbidden(controller.Get(ctx, client.ObjectKey{Namespace: destination, Name: "transit"}, &corev1.Secret{})))

	// Template StorageClass delegation is checked as the configuring user, even
	// though the controller creates the eventual cluster.
	grantNamespacedResourceVerbs(t, destination, username, "destination-delegation", "*", "*", nil, "*")
	// Blank StorageClass values follow the same default-class rule as cluster storage.
	for _, name := range []string{"", "  "} {
		candidate := cluster.DeepCopy()
		candidate.Spec.Backup.RestoreTest.ClusterTemplate.Storage.StorageClassName = ptr.To(name)
		require.NoError(t, newImpersonatedClient(t, username).Update(ctx, candidate, client.DryRunAll))
		manual := newFreshRestoreRequest(destination, "blank-storage")
		manual.Spec.ClusterTemplate.Storage.StorageClassName = ptr.To(name)
		require.NoError(t, newImpersonatedClient(t, username).Create(ctx, manual, client.DryRunAll))
	}

	candidate = cluster.DeepCopy()
	candidate.Spec.Backup.RestoreTest.ClusterTemplate.Storage.StorageClassName = ptr.To("restricted-test-storage")
	err = newImpersonatedClient(t, username).Patch(ctx, candidate, client.MergeFrom(cluster), client.DryRunAll)
	require.ErrorContains(t, err, "destination StorageClass")
	manual := child.DeepCopy()
	manual.ObjectMeta = metav1.ObjectMeta{Name: "manual-storage-check", Namespace: destination}
	manual.Status = api.OpenBaoRestoreStatus{}
	manual.Spec.ClusterTemplate.Storage.StorageClassName = ptr.To("restricted-test-storage")
	err = newImpersonatedClient(t, username).Create(ctx, manual, client.DryRunAll)
	require.ErrorContains(t, err, "their StorageClass")
	grantClusterScopedResourceVerbs(t, username, "restore-test-storage-"+namespace, "storage.k8s.io", "storageclasses", []string{"restricted-test-storage"}, "use")
	require.NoError(t, newImpersonatedClient(t, username).Create(ctx, manual, client.DryRunAll))
	require.NoError(t, newImpersonatedClient(t, username).Patch(ctx, candidate, client.MergeFrom(cluster), client.DryRunAll))

	setRestoreDestinationApproval(t, destination, "")
	// A finished child's result is saved before it is deleted. The next
	// reconciliation clears the reservation without starting the same count again.
	child.Status.Phase = api.RestorePhaseCompleted
	child.Status.Target.AppliedAt = ptr.To(metav1.Now())
	child.Status.Target.Cleanup = api.RestoreTargetCleanupComplete
	require.NoError(t, k8sClient.Status().Update(ctx, child))
	for i := 0; i < 4; i++ {
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		_, err := manager().Reconcile(ctx, logr.Discard(), cluster)
		require.NoError(t, err)
		if err := controller.Get(ctx, client.ObjectKeyFromObject(child), child); err == nil && child.DeletionTimestamp != nil {
			_, err = restoreManager.Reconcile(ctx, logr.Discard(), child)
			require.NoError(t, err)
		}
	}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Nil(t, cluster.Status.Backup.RestoreTest.Active)
	require.NotNil(t, cluster.Status.Backup.RestoreTest.LastSuccessTime)
	require.Equal(t, api.RestoreTestPassed, cluster.Status.Backup.RestoreTest.Last.Outcome)
	require.NoError(t, k8sClient.List(ctx, children, client.InNamespace(destination)))
	require.Empty(t, children.Items)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(audit), audit))
	require.Equal(t, child.Status.Target.AuditPVCUID, audit.UID)
	before = cluster.DeepCopy()
	cluster.Finalizers = nil
	require.NoError(t, controller.Patch(ctx, cluster, client.MergeFrom(before)))
}

func TestSourceDeletionWaitsForUnboundRestoreTest(t *testing.T) {
	installRestoreExecutionPolicy(t)
	namespace := newTestNamespace(t)
	setRestoreDestinationApproval(t, namespace, "true")
	cluster := createMinimalCluster(t, namespace, "deleting-source")
	cluster.Finalizers = []string{api.OpenBaoClusterFinalizer}
	require.NoError(t, k8sClient.Update(ctx, cluster))
	updateClusterStatus(t, cluster, func(status *api.OpenBaoClusterStatus) {
		status.Backup = &api.BackupStatus{RestoreTest: &api.RestoreTestStatus{
			Active: &api.RestoreTestRun{Name: "late-child", Namespace: namespace, StartedAt: metav1.Now()},
		}}
	})
	require.NoError(t, k8sClient.Delete(ctx, cluster))
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	controller := newControllerClient(t)
	deps := deletionops.Dependencies{Client: controller}
	_, deletionErr3 := deletionops.Handle(ctx, logr.Discard(), deps, cluster)
	require.ErrorContains(t, deletionErr3, "creation is uncertain")

	// The already submitted Create finishes after source deletion has started.
	child := newFreshRestoreRequest(namespace, "late-child")
	child.Annotations = map[string]string{constants.AnnotationRestoreTestSource: string(cluster.UID)}
	child.Finalizers = []string{api.OpenBaoRestoreFinalizer}
	require.NoError(t, controller.Create(ctx, child))
	_, deletionErr4 := deletionops.Handle(ctx, logr.Discard(), deps, cluster)
	require.ErrorContains(t, deletionErr4, "waiting for disposable")
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Equal(t, child.UID, cluster.Status.Backup.RestoreTest.Active.UID)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(child), child))
	require.NotNil(t, child.DeletionTimestamp)
	child.Finalizers = nil
	require.NoError(t, controller.Update(ctx, child))
	deletionResult2, deletionErr2 := deletionops.Handle(ctx, logr.Discard(), deps, cluster)
	require.NoError(t, deletionErr2)
	require.Zero(t, deletionResult2.RequeueAfter)
	cluster.Finalizers = nil
	require.NoError(t, controller.Update(ctx, cluster))
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)))
}
