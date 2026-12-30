package backup

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/testutil/robustness"
)

func basePreconditionsCluster() *openbaov1alpha1.OpenBaoCluster {
	return &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cluster-a",
			Namespace: "tenant-a",
			UID:       "cluster-a-uid",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version: "2.4.4",
			Backup: &openbaov1alpha1.BackupSchedule{
				JWTAuthRole: testBackupJWTAuthRole,
				Target: openbaov1alpha1.BackupTarget{
					Provider: "s3",
					Bucket:   "bucket-a",
				},
			},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized:    true,
			Phase:          openbaov1alpha1.ClusterPhaseRunning,
			CurrentVersion: "2.4.4",
		},
	}
}

func backupJobForCluster(cluster *openbaov1alpha1.OpenBaoCluster, name string, preUpgrade bool) *batchv1.Job {
	labels := map[string]string{
		constants.LabelAppInstance:      cluster.Name,
		constants.LabelAppManagedBy:     constants.LabelValueAppManagedByOpenBaoOperator,
		constants.LabelOpenBaoCluster:   cluster.Name,
		constants.LabelOpenBaoComponent: ComponentBackup,
	}
	if preUpgrade {
		labels[constants.LabelOpenBaoBackupType] = "pre-upgrade"
	}

	return managedBackupJobForCluster(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         cluster.Namespace,
			Labels:            labels,
			CreationTimestamp: metav1.NewTime(time.Now().UTC()),
		},
	}, cluster)
}

func newManagerWithClient(c client.Client) *Manager {
	return &Manager{
		client: c,
		reader: c,
		scheme: testScheme,
	}
}

func TestCheckPreconditions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		mutate    func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object
		wantErr   string
		exactErr  bool
		expectNil bool
	}{
		{
			name: "fails when cluster is not initialized",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Status.Initialized = false
				return nil
			},
			wantErr: "cluster is not initialized",
		},
		{
			name: "fails when cluster is initializing",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Status.Phase = openbaov1alpha1.ClusterPhaseInitializing
				return nil
			},
			wantErr: "cluster is initializing",
		},
		{
			name: "fails when upgrade is pending with pre-upgrade snapshot",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Spec.Version = testPendingUpgradeVersion
				cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{PreUpgradeSnapshot: true}
				return nil
			},
			wantErr: "upgrade pending with pre-upgrade snapshot enabled",
		},
		{
			name: "fails when upgrade is pending",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Spec.Version = testPendingUpgradeVersion
				cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{PreUpgradeSnapshot: false}
				return nil
			},
			wantErr:  "upgrade pending",
			exactErr: true,
		},
		{
			name: "fails when upgrade is pending and upgrade config is nil",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Spec.Version = testPendingUpgradeVersion
				cluster.Spec.Upgrade = nil
				return nil
			},
			wantErr:  "upgrade pending",
			exactErr: true,
		},
		{
			name: "fails when downgrade is pending",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Spec.Version = "2.4.3"
				cluster.Spec.Upgrade = nil
				return nil
			},
			wantErr:  "upgrade pending",
			exactErr: true,
		},
		{
			name: "passes when rolling versions differ only by a leading v and the images match",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				return prefixBackupVoters(cluster, 0, true)
			},
			expectNil: true,
		},
		{
			name: "passes for an original voter held across a completed handoff on the same image",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{ControllerRevision: "retained"})
				cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
				objects := prefixBackupVoters(cluster, 1, true)
				sts := objects[0].(*appsv1.StatefulSet)
				sts.Status.CurrentRevision, sts.Status.UpdateRevision = "retained", "configuration"
				return objects
			},
			expectNil: true,
		},
		{
			name: "compares the retained voter's image after a prefix edit",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
				cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "promoted"})
				objects := prefixBackupVoters(cluster, 1, true)
				sts := objects[0].(*appsv1.StatefulSet)
				sts.Name = cluster.Name + "-promoted"
				sts.Status.CurrentRevision, sts.Status.UpdateRevision = "retained", "configuration"
				pod := objects[1].(*corev1.Pod)
				pod.Name, pod.OwnerReferences[0].Name = sts.Name+"-0", sts.Name
				return objects
			},
			expectNil: true,
		},
		{
			name:     "waits for a prefix removal before status corrects the registration spelling",
			mutate:   prefixRemovalBeforeCorrection,
			wantErr:  "upgrade pending",
			exactErr: true,
		},
		{
			name: "holds a regular backup during prefix removal while a configuration rolls out",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				objects := prefixRemovalBeforeCorrection(cluster)
				objects[0].(*appsv1.StatefulSet).Status.UpdateRevision = "config-change"
				cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{PreUpgradeSnapshot: true}
				return objects
			},
			wantErr:  "upgrade pending with pre-upgrade snapshot enabled",
			exactErr: true,
		},
		{
			name: "holds a regular backup during a legacy digest change at the same version",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				objects := prefixBackupVoters(cluster, 1, false)
				cluster.Spec.Version = cluster.Status.CurrentVersion
				cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{PreUpgradeSnapshot: true}
				sts := objects[0].(*appsv1.StatefulSet)
				old := "openbao/openbao@sha256:" + strings.Repeat("a", 64)
				sts.Annotations[constants.AnnotationVoterDigestSource] = old
				objects[1].(*corev1.Pod).Spec.Containers[0].Image = old
				return objects
			},
			wantErr:  "upgrade pending with pre-upgrade snapshot enabled",
			exactErr: true,
		},
		{
			name: "waits for a prefix edit that changes the default tag",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				return prefixBackupVoters(cluster, 0, false)
			},
			wantErr:  "upgrade pending",
			exactErr: true,
		},
		{
			name: "waits for a previous single voter lock even if the images match",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				return prefixBackupVoters(cluster, 1, true)
			},
			wantErr:  "upgrade pending",
			exactErr: true,
		},
		{
			name: "fails when rolling spec version differs in build metadata",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Spec.Version = cluster.Status.CurrentVersion + "+build.1"
				return nil
			},
			wantErr:  "upgrade pending",
			exactErr: true,
		},
		{
			name: "matching images do not verify a pending handoff after a prefix edit",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
				cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseIdle}
				return prefixBackupVoters(cluster, 0, true)
			},
			wantErr:  "upgrade pending",
			exactErr: true,
		},
		{
			name: "missing retained voters cannot be replaced by original pool evidence after a prefix edit",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
				cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "promoted"})
				return prefixBackupVoters(cluster, 0, true)
			},
			wantErr:  "upgrade pending",
			exactErr: true,
		},
		{
			name: "fails when upgrade already in progress",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{}
				return nil
			},
			wantErr: "upgrade in progress",
		},
		{
			name: "fails when pre-upgrade backup job is active",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				return []client.Object{backupJobForCluster(cluster, "pre-upgrade-job", true)}
			},
			wantErr: "pre-upgrade backup in progress",
		},
		{
			name: "passes when regular backup job is active",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				return []client.Object{backupJobForCluster(cluster, "backup-job", false)}
			},
			expectNil: true,
		},
		{
			name: "fails when backup auth is not configured",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Spec.Backup.JWTAuthRole = ""
				cluster.Spec.Backup.TokenSecretRef = nil
				cluster.Spec.SelfInit = nil
				return nil
			},
			wantErr: "configure jwtAuthRole or tokenSecretRef",
		},
		{
			name: "fails when token secret name is empty and jwt auth is not configured",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Spec.Backup.JWTAuthRole = ""
				cluster.Spec.Backup.TokenSecretRef = &corev1.LocalObjectReference{Name: ""}
				cluster.Spec.SelfInit = nil
				return nil
			},
			wantErr: "configure jwtAuthRole or tokenSecretRef",
		},
		{
			name: "fails when token secret is missing",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Spec.Backup.JWTAuthRole = ""
				cluster.Spec.Backup.TokenSecretRef = &corev1.LocalObjectReference{Name: "missing-token"}
				return nil
			},
			wantErr: "not found",
		},
		{
			name: "passes when token secret exists",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Spec.Backup.JWTAuthRole = ""
				cluster.Spec.Backup.TokenSecretRef = &corev1.LocalObjectReference{Name: "backup-token"}
				return []client.Object{
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "backup-token",
							Namespace: cluster.Namespace,
						},
					},
				}
			},
			expectNil: true,
		},
		{
			name: "passes when jwt auth role is configured",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
				cluster.Spec.Backup.TokenSecretRef = nil
				return nil
			},
			expectNil: true,
		},
		{
			name: "passes when oidc self-init is enabled without explicit jwt role",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Spec.Backup.JWTAuthRole = ""
				cluster.Spec.Backup.TokenSecretRef = nil
				cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{
					Enabled: true,
					OIDC: &openbaov1alpha1.SelfInitOIDCConfig{
						Enabled: true,
					},
				}
				return nil
			},
			expectNil: true,
		},
		{
			name: "passes when current version is empty and desired version differs",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Status.CurrentVersion = ""
				cluster.Spec.Version = testPendingUpgradeVersion
				return nil
			},
			expectNil: true,
		},
		{
			name: "passes when cluster phase is failed",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Status.Phase = openbaov1alpha1.ClusterPhaseFailed
				return nil
			},
			expectNil: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cluster := basePreconditionsCluster()
			objs := tt.mutate(cluster)

			fakeClient := fake.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(objs...).
				Build()

			mgr := newManagerWithClient(fakeClient)
			err := mgr.checkPreconditions(context.Background(), logr.Discard(), cluster)

			if tt.expectNil {
				if err != nil {
					t.Fatalf("checkPreconditions() unexpected error: %v", err)
				}
				return
			}

			if err == nil {
				t.Fatalf("checkPreconditions() error = nil, want substring %q", tt.wantErr)
			}
			if tt.exactErr {
				if err.Error() != tt.wantErr {
					t.Fatalf("checkPreconditions() error = %q, want exact %q", err.Error(), tt.wantErr)
				}
				return
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("checkPreconditions() error = %q, want substring %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestHasInProgressRestore(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		buildClient  func(cluster *openbaov1alpha1.OpenBaoCluster) client.Client
		wantInFlight bool
		wantErr      string
	}{
		{
			name: "returns false when no restores exist",
			buildClient: func(_ *openbaov1alpha1.OpenBaoCluster) client.Client {
				return fake.NewClientBuilder().WithScheme(testScheme).Build()
			},
			wantInFlight: false,
		},
		{
			name: "returns true when restore is running for this cluster",
			buildClient: func(cluster *openbaov1alpha1.OpenBaoCluster) client.Client {
				restore := &openbaov1alpha1.OpenBaoRestore{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-a",
						Namespace: cluster.Namespace,
					},
					Spec: openbaov1alpha1.OpenBaoRestoreSpec{
						Cluster: cluster.Name,
						Source: openbaov1alpha1.RestoreSource{
							Target: openbaov1alpha1.BackupTarget{Bucket: "bucket-a"},
							Key:    "snap.snap",
						},
					},
					Status: openbaov1alpha1.OpenBaoRestoreStatus{Phase: openbaov1alpha1.RestorePhaseRunning},
				}
				return fake.NewClientBuilder().WithScheme(testScheme).WithObjects(restore).Build()
			},
			wantInFlight: true,
		},
		{
			name: "ignores running restore for different cluster",
			buildClient: func(cluster *openbaov1alpha1.OpenBaoCluster) client.Client {
				restore := &openbaov1alpha1.OpenBaoRestore{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-other-cluster",
						Namespace: cluster.Namespace,
					},
					Spec: openbaov1alpha1.OpenBaoRestoreSpec{
						Cluster: "other-cluster",
						Source: openbaov1alpha1.RestoreSource{
							Target: openbaov1alpha1.BackupTarget{Bucket: "bucket-a"},
							Key:    "snap.snap",
						},
					},
					Status: openbaov1alpha1.OpenBaoRestoreStatus{Phase: openbaov1alpha1.RestorePhaseRunning},
				}
				return fake.NewClientBuilder().WithScheme(testScheme).WithObjects(restore).Build()
			},
			wantInFlight: false,
		},
		{
			name: "ignores completed restore for this cluster",
			buildClient: func(cluster *openbaov1alpha1.OpenBaoCluster) client.Client {
				restore := &openbaov1alpha1.OpenBaoRestore{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-completed",
						Namespace: cluster.Namespace,
					},
					Spec: openbaov1alpha1.OpenBaoRestoreSpec{
						Cluster: cluster.Name,
						Source: openbaov1alpha1.RestoreSource{
							Target: openbaov1alpha1.BackupTarget{Bucket: "bucket-a"},
							Key:    "snap.snap",
						},
					},
					Status: openbaov1alpha1.OpenBaoRestoreStatus{Phase: openbaov1alpha1.RestorePhaseCompleted},
				}
				return fake.NewClientBuilder().WithScheme(testScheme).WithObjects(restore).Build()
			},
			wantInFlight: false,
		},
		{
			name: "ignores failed restore for this cluster",
			buildClient: func(cluster *openbaov1alpha1.OpenBaoCluster) client.Client {
				restore := &openbaov1alpha1.OpenBaoRestore{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "restore-failed",
						Namespace: cluster.Namespace,
					},
					Spec: openbaov1alpha1.OpenBaoRestoreSpec{
						Cluster: cluster.Name,
						Source: openbaov1alpha1.RestoreSource{
							Target: openbaov1alpha1.BackupTarget{Bucket: "bucket-a"},
							Key:    "snap.snap",
						},
					},
					Status: openbaov1alpha1.OpenBaoRestoreStatus{Phase: openbaov1alpha1.RestorePhaseFailed},
				}
				return fake.NewClientBuilder().WithScheme(testScheme).WithObjects(restore).Build()
			},
			wantInFlight: false,
		},
		{
			name: "treats forbidden list as no restore in progress",
			buildClient: func(_ *openbaov1alpha1.OpenBaoCluster) client.Client {
				injector := robustness.NewInjector(map[robustness.Operation]robustness.Rule{
					robustness.OpList: robustness.Always(
						apierrors.NewForbidden(
							schema.GroupResource{Group: openbaov1alpha1.GroupVersion.Group, Resource: "openbaorestores"},
							"",
							fmt.Errorf("forbidden"),
						),
					),
				})
				return fake.NewClientBuilder().
					WithScheme(testScheme).
					WithInterceptorFuncs(injector.InterceptorFuncs()).
					Build()
			},
			wantInFlight: false,
		},
		{
			name: "returns error when restore list fails unexpectedly",
			buildClient: func(_ *openbaov1alpha1.OpenBaoCluster) client.Client {
				injector := robustness.NewInjector(map[robustness.Operation]robustness.Rule{
					robustness.OpList: robustness.Always(fmt.Errorf("boom")),
				})
				return fake.NewClientBuilder().
					WithScheme(testScheme).
					WithInterceptorFuncs(injector.InterceptorFuncs()).
					Build()
			},
			wantErr: "failed to list OpenBaoRestore resources",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cluster := basePreconditionsCluster()
			mgr := newManagerWithClient(tt.buildClient(cluster))

			got, err := mgr.hasInProgressRestore(context.Background(), logr.Discard(), cluster)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("hasInProgressRestore() unexpected error: %v", err)
				}
			} else {
				if err == nil {
					t.Fatalf("hasInProgressRestore() error = nil, want substring %q", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("hasInProgressRestore() error = %q, want substring %q", err.Error(), tt.wantErr)
				}
			}

			if got != tt.wantInFlight {
				t.Fatalf("hasInProgressRestore() = %v, want %v", got, tt.wantInFlight)
			}
		})
	}
}

func TestCheckPreconditions_Idempotent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		mutate  func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object
		wantErr string
	}{
		{
			name: "pending upgrade stays stable across retries",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Spec.Version = testPendingUpgradeVersion
				cluster.Spec.Upgrade = nil
				return nil
			},
			wantErr: "upgrade pending",
		},
		{
			name: "ready cluster stays successful across retries",
			mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
				cluster.Spec.Backup.JWTAuthRole = ""
				cluster.Spec.Backup.TokenSecretRef = &corev1.LocalObjectReference{Name: "backup-token"}
				return []client.Object{
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "backup-token",
							Namespace: cluster.Namespace,
						},
					},
				}
			},
			wantErr: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cluster := basePreconditionsCluster()
			objs := tt.mutate(cluster)
			mgr := newManagerWithClient(fake.NewClientBuilder().WithScheme(testScheme).WithObjects(objs...).Build())

			firstErr := mgr.checkPreconditions(context.Background(), logr.Discard(), cluster)
			secondErr := mgr.checkPreconditions(context.Background(), logr.Discard(), cluster)

			if tt.wantErr == "" {
				if firstErr != nil || secondErr != nil {
					t.Fatalf("expected both calls to succeed, got first=%v second=%v", firstErr, secondErr)
				}
				return
			}

			if firstErr == nil || secondErr == nil {
				t.Fatalf("expected both calls to fail, got first=%v second=%v", firstErr, secondErr)
			}
			if firstErr.Error() != secondErr.Error() {
				t.Fatalf("expected stable error across retries, got first=%q second=%q", firstErr.Error(), secondErr.Error())
			}
			if !strings.Contains(firstErr.Error(), tt.wantErr) {
				t.Fatalf("error=%q, want contains %q", firstErr.Error(), tt.wantErr)
			}
		})
	}
}

func TestRestoreReleaseForBackup(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		mutate        func(*openbaov1alpha1.OpenBaoRestoreStatus)
		anotherActive bool
		wantBlocked   bool
	}{
		{name: "resumed"},
		{name: "abandoned", mutate: func(s *openbaov1alpha1.OpenBaoRestoreStatus) {
			s.AdministratorDisposition = openbaov1alpha1.RestoreAdministratorAbandon
		}},
		{name: "another restore is active", anotherActive: true, wantBlocked: true},
		{name: "running", wantBlocked: true, mutate: func(s *openbaov1alpha1.OpenBaoRestoreStatus) {
			s.Phase = openbaov1alpha1.RestorePhaseRunning
		}},
		{name: "missing completion", wantBlocked: true, mutate: func(s *openbaov1alpha1.OpenBaoRestoreStatus) {
			s.CompletionTime = nil
		}},
		{name: "missing disposition", wantBlocked: true, mutate: func(s *openbaov1alpha1.OpenBaoRestoreStatus) {
			s.AdministratorDisposition = ""
		}},
		{name: "unrecognized disposition", wantBlocked: true, mutate: func(s *openbaov1alpha1.OpenBaoRestoreStatus) {
			s.AdministratorDisposition = "Other"
		}},
		{name: "missing condition", wantBlocked: true, mutate: func(s *openbaov1alpha1.OpenBaoRestoreStatus) {
			s.Conditions = nil
		}},
		{name: "recovery blocked", wantBlocked: true, mutate: func(s *openbaov1alpha1.OpenBaoRestoreStatus) {
			s.Conditions[0].Status = metav1.ConditionFalse
		}},
		{name: "uncertain release", wantBlocked: true, mutate: func(s *openbaov1alpha1.OpenBaoRestoreStatus) {
			s.Conditions[0].Status = metav1.ConditionUnknown
		}},
		{name: "stale release", wantBlocked: true, mutate: func(s *openbaov1alpha1.OpenBaoRestoreStatus) {
			s.Conditions[0].ObservedGeneration--
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cluster := basePreconditionsCluster()
			now := metav1.Now()
			request := &openbaov1alpha1.OpenBaoRestore{
				ObjectMeta: metav1.ObjectMeta{Name: "retained", Namespace: cluster.Namespace, Generation: 2},
				Spec:       openbaov1alpha1.OpenBaoRestoreSpec{Cluster: cluster.Name},
				Status: openbaov1alpha1.OpenBaoRestoreStatus{
					Phase:                    openbaov1alpha1.RestorePhaseUnknown,
					CompletionTime:           &now,
					AdministratorDisposition: openbaov1alpha1.RestoreAdministratorResume,
					Conditions: []metav1.Condition{{
						Type: constants.RestoreRecoveryReleasedConditionType, Status: metav1.ConditionTrue, ObservedGeneration: 2,
					}},
				},
			}
			if tc.mutate != nil {
				tc.mutate(&request.Status)
			}
			builder := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(request)
			if tc.anotherActive {
				active := request.DeepCopy()
				active.Name = "second"
				active.Status = openbaov1alpha1.OpenBaoRestoreStatus{Phase: openbaov1alpha1.RestorePhaseRunning}
				builder.WithObjects(active)
			}
			mgr := newManagerWithClient(builder.Build())
			blocked, err := mgr.hasInProgressRestore(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.Equal(t, tc.wantBlocked, blocked)
		})
	}
}

func prefixRemovalBeforeCorrection(cluster *openbaov1alpha1.OpenBaoCluster) []client.Object {
	objects := prefixBackupVoters(cluster, 0, true)
	sts := objects[0].(*appsv1.StatefulSet)
	sts.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
	sts.Status = appsv1.StatefulSetStatus{Replicas: 1, ReadyReplicas: 1, CurrentRevision: "old", UpdateRevision: "old"}
	cluster.Spec.Version = cluster.Status.CurrentVersion
	cluster.Generation++
	return objects
}

func prefixBackupVoters(cluster *openbaov1alpha1.OpenBaoCluster, partition int32, sameImage bool) []client.Object {
	cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
	cluster.Spec.Replicas = 1
	cluster.Generation = 2
	target := constants.GetOpenBaoImage(cluster.Spec.Version)
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: cluster.Name, Namespace: cluster.Namespace, UID: "set",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
			Annotations:     map[string]string{constants.AnnotationClusterGeneration: "2", constants.AnnotationResolvedMainImage: target},
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To(int32(1)),
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
				Type:          appsv1.RollingUpdateStatefulSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: &partition},
			},
		},
	}
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: target}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: cluster.Name + "-0", Namespace: cluster.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
		},
		Spec: *sts.Spec.Template.Spec.DeepCopy(),
	}
	if !sameImage {
		pod.Spec.Containers[0].Image = constants.GetOpenBaoImage(cluster.Status.CurrentVersion)
	}
	return []client.Object{sts, pod}
}
