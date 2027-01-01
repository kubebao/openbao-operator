//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	nativev1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/client/config"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/test/e2e/framework"
	e2ehelpers "github.com/kubebao/openbao-operator/test/e2e/helpers"
)

const (
	// RustFS (S3) constants
	rustfsName      = "rustfs"
	rustfsEndpoint  = "http://rustfs-svc.rustfs.svc.cluster.local:9000"
	rustfsBucket    = "openbao-backups"
	rustfsAccessKey = "rustfsadmin"
	rustfsSecretKey = "rustfsadmin"

	// fake-gcs-server constants
	fakeGCSName      = "fake-gcs-server"
	fakeGCSNamespace = "gcs"
	fakeGCSEndpoint  = "http://fake-gcs-server.gcs.svc.cluster.local:4443"
	fakeGCSBucket    = "openbao-backups"
	fakeGCSProject   = "test-project"

	// Azurite constants
	azuriteName      = "azurite"
	azuriteNamespace = "azure"
	azuriteEndpoint  = "http://azurite.azure.svc.cluster.local:10000/devstoreaccount1"
	azuriteContainer = "openbao-backups"
)

// ensureFakeGCS deploys fake-gcs-server in the cluster for GCS emulator testing.
func ensureFakeGCS(ctx context.Context, c client.Client, namespace string) error {
	cfg := e2ehelpers.DefaultGCSConfig()
	cfg.Namespace = namespace
	cfg.Name = fakeGCSName
	cfg.Project = fakeGCSProject

	_, _ = fmt.Fprintf(GinkgoWriter, "Deploying fake-gcs-server in namespace %q...\n", namespace)
	if err := e2ehelpers.EnsureFakeGCS(ctx, c, cfg); err != nil {
		return fmt.Errorf("failed to deploy fake-gcs-server: %w", err)
	}

	_, _ = fmt.Fprintf(GinkgoWriter, "fake-gcs-server deployed successfully\n")
	return nil
}

// ensureAzurite deploys Azurite in the cluster for Azure emulator testing.
func ensureAzurite(ctx context.Context, c client.Client, restCfg *rest.Config, existing bool) error {
	cfg := e2ehelpers.DefaultAzuriteConfig()
	cfg.Namespace = azuriteNamespace
	cfg.Name = azuriteName

	_, _ = fmt.Fprintf(GinkgoWriter, "Deploying Azurite in namespace %q...\n", cfg.Namespace)
	if err := e2ehelpers.EnsureAzurite(ctx, c, cfg); err != nil {
		return fmt.Errorf("failed to deploy Azurite: %w", err)
	}

	if existing {
		return e2ehelpers.CreateAzuriteContainerInPod(ctx, restCfg, c, cfg.Namespace, azuriteEndpoint, azuriteContainer)
	}
	return e2ehelpers.CreateAzuriteContainerViaProxy(ctx, restCfg, cfg, azuriteContainer)
}

// createAzureCredentialsSecret creates an Azure credentials Secret with account key.
func createAzureCredentialsSecret(ctx context.Context, c client.Client, namespace, name string) error {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			"accountKey": []byte(e2ehelpers.AzuriteAccountKey),
		},
	}

	if err := c.Create(ctx, secret); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create Azure credentials secret: %w", err)
	}
	return nil
}

// ensureRustFS ensures RustFS is deployed in the cluster.
// It creates the namespace if needed and deploys RustFS using the helper.
func ensureRustFS(ctx context.Context, c client.Client, restCfg *rest.Config) error {
	// Ensure namespace exists
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: rustfsName,
		},
	}
	if err := c.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create RustFS namespace: %w", err)
	}

	// Deploy RustFS using the helper
	cfg := e2ehelpers.DefaultRustFSConfig()
	cfg.Namespace = rustfsName
	cfg.Name = rustfsName
	cfg.AccessKey = rustfsAccessKey
	cfg.SecretKey = rustfsSecretKey
	cfg.Buckets = []string{rustfsBucket} // Create the backup bucket

	_, _ = fmt.Fprintf(GinkgoWriter, "Deploying RustFS in namespace %q...\n", rustfsName)
	if err := e2ehelpers.EnsureRustFS(ctx, c, restCfg, cfg); err != nil {
		return fmt.Errorf("failed to deploy RustFS: %w", err)
	}

	_, _ = fmt.Fprintf(GinkgoWriter, "RustFS deployed successfully\n")
	return nil
}

// Capture existing Jobs before sending the trigger so earlier successful or
// failed attempts cannot satisfy the new observation.
func triggerObservedBackup(ctx context.Context, c client.Client, source *openbaov1alpha1.OpenBaoCluster) backupObservation {
	GinkgoHelper()
	var observation backupObservation
	Eventually(func(g Gomega) {
		cluster := &openbaov1alpha1.OpenBaoCluster{}
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(source), cluster)).To(Succeed())
		Expect(cluster.UID).To(Equal(source.UID))
		g.Expect(idleBackupSource(cluster)).To(Succeed())
		var err error
		observation, err = captureBackupObservation(ctx, c, cluster)
		g.Expect(err).NotTo(HaveOccurred())
	}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
	observation.manualTrigger = time.Now().UTC().Format(time.RFC3339Nano)
	Expect(patchManualBackupTrigger(ctx, c, source, observation.manualTrigger, observation.checkSource)).To(Succeed())
	return observation
}

func waitForBackupJobCreated(ctx context.Context, c client.Client, observation backupObservation) *batchv1.Job {
	GinkgoHelper()
	job, err := observation.awaitJob(ctx, c, framework.DefaultPollInterval, framework.DefaultLongWaitTimeout)
	Expect(err).NotTo(HaveOccurred())
	return job
}

// waitForSuccessfulBackupJob returns the source with exactly one more recorded
// backup, under a key of its own and without a leftover failure.
func waitForSuccessfulBackupJob(ctx context.Context, c client.Client,
	observation backupObservation, expected *batchv1.Job) *openbaov1alpha1.OpenBaoCluster {
	GinkgoHelper()
	cluster, err := observation.awaitSuccess(ctx, c, expected, framework.DefaultPollInterval, 15*time.Minute)
	Expect(err).NotTo(HaveOccurred())
	previous, recorded := backupHistory(observation.cluster), cluster.Status.Backup
	Expect(recorded.SuccessfulBackups).To(Equal(previous.SuccessfulBackups + 1))
	Expect(recorded.LastBackupName).NotTo(Equal(previous.LastBackupName))
	Expect(recorded.ConsecutiveFailures).To(BeZero())
	Expect(recorded.LastFailureReason).To(BeEmpty())
	Expect(recorded.LatestSnapshot).NotTo(BeNil())
	Expect(recorded.LatestSnapshot.Digest).NotTo(BeEmpty())
	return cluster
}

func expectGuardedRetention(ctx context.Context, c client.Reader, cluster *openbaov1alpha1.OpenBaoCluster, source *batchv1.Job) *batchv1.Job {
	GinkgoHelper()
	retention := cluster.Status.Backup.Retention
	Expect(retention).NotTo(BeNil())
	Expect(retention.Last).NotTo(BeNil())
	Expect(retention.Last.SourceJobUID).To(Equal(source.UID))
	Expect(retention.Last.Key).To(Equal(source.Annotations[backupKeyAnnotation]))
	Expect(retention.Active).To(BeNil())
	Expect(retention.Last.Outcome).To(Equal(openbaov1alpha1.BackupRetentionSucceeded), "%s", retention.Last.Message)
	worker := &batchv1.Job{}
	Expect(c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: retention.Last.Name}, worker)).To(Succeed())
	Expect(checkJobOwner(worker, cluster)).To(Succeed())
	Expect(worker.UID).NotTo(Equal(source.UID))
	Expect(kube.JobTerminalCondition(worker)).To(Equal(batchv1.JobComplete))
	return worker
}

func newBackupSourceCluster(
	namespace, name string,
	replicas int32,
	target openbaov1alpha1.BackupTarget,
) *openbaov1alpha1.OpenBaoCluster {
	return &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			ControllerJWTMode: openbaov1alpha1.ControllerJWTModeTarget,
			Profile:           openbaov1alpha1.ProfileDevelopment,
			Version:           openBaoVersion,
			Image:             openBaoImage,
			Replicas:          replicas,
			InitContainer: &openbaov1alpha1.InitContainerConfig{
				Enabled: true,
				Image:   configInitImage,
			},
			SelfInit: &openbaov1alpha1.SelfInitConfig{
				Enabled:  true,
				OIDC:     &openbaov1alpha1.SelfInitOIDCConfig{Enabled: true},
				Requests: e2ehelpers.CreateE2ERequests(namespace),
			},
			TLS: openbaov1alpha1.TLSConfig{
				Enabled:        true,
				Mode:           openbaov1alpha1.TLSModeOperatorManaged,
				RotationPeriod: "720h",
			},
			Storage: openbaov1alpha1.StorageConfig{
				Size: "1Gi",
			},
			Network: &openbaov1alpha1.NetworkConfig{
				APIServerCIDR:        apiServerCIDR,
				APIServerEndpointIPs: apiServerEndpointIPs,
				APIServerEgress:      framework.APIServerEgressForNetworkProfile(),
			},
			// Leave JWTAuthRole unset to exercise automatic backup role creation.
			Backup: &openbaov1alpha1.BackupSchedule{
				Schedule: manualBackupSchedule(time.Now()),
				Image:    backupExecutorImage,
				Target:   target,
				Retention: &openbaov1alpha1.BackupRetention{
					MaxCount: 7,
					MaxAge:   "168h",
				},
			},
			DeletionPolicy: openbaov1alpha1.DeletionPolicyDeleteAll,
		},
	}
}

func waitForBackupSourceAvailable(
	ctx context.Context,
	admin client.Reader,
	tenantFW *framework.Framework,
	namespace, name string,
) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		_ = tenantFW.TriggerReconcile(ctx, name)

		updated := &openbaov1alpha1.OpenBaoCluster{}
		err := admin.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, updated)
		g.Expect(err).NotTo(HaveOccurred())

		g.Expect(updated.Status.Initialized).To(BeTrue())
		g.Expect(updated.Status.SelfInitialized).To(BeTrue())

		available := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionAvailable))
		g.Expect(available).NotTo(BeNil())
		g.Expect(available.Status).To(Equal(metav1.ConditionTrue))
	}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
}

func newBackupNetworkPolicy(
	namespace string,
	clusterName string,
	storageNamespace string,
	storagePort int,
	components ...string,
) *nativev1.NetworkPolicy {
	return &nativev1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-dr-network-policy", clusterName),
			Namespace: namespace,
		},
		Spec: nativev1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					constants.LabelOpenBaoCluster: clusterName,
				},
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      constants.LabelOpenBaoComponent,
						Operator: metav1.LabelSelectorOpIn,
						Values:   components,
					},
				},
			},
			PolicyTypes: []nativev1.PolicyType{
				nativev1.PolicyTypeEgress,
			},
			Egress: []nativev1.NetworkPolicyEgressRule{
				namespaceEgressRule("kube-system", corev1.ProtocolUDP, 53),
				namespaceEgressRule(storageNamespace, corev1.ProtocolTCP, storagePort),
				clusterEgressRule(clusterName, corev1.ProtocolTCP, 8200),
			},
		},
	}
}

func namespaceEgressRule(namespace string, protocol corev1.Protocol, port int) nativev1.NetworkPolicyEgressRule {
	return nativev1.NetworkPolicyEgressRule{
		To: []nativev1.NetworkPolicyPeer{
			{
				NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"kubernetes.io/metadata.name": namespace,
					},
				},
			},
		},
		Ports: []nativev1.NetworkPolicyPort{networkPolicyPort(protocol, port)},
	}
}

func clusterEgressRule(clusterName string, protocol corev1.Protocol, port int) nativev1.NetworkPolicyEgressRule {
	return nativev1.NetworkPolicyEgressRule{
		To: []nativev1.NetworkPolicyPeer{
			{
				PodSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						constants.LabelOpenBaoCluster: clusterName,
					},
				},
			},
		},
		Ports: []nativev1.NetworkPolicyPort{networkPolicyPort(protocol, port)},
	}
}

func networkPolicyPort(protocol corev1.Protocol, port int) nativev1.NetworkPolicyPort {
	return nativev1.NetworkPolicyPort{
		Protocol: ptr.To(protocol),
		Port:     ptr.To(intstr.FromInt(port)),
	}
}

var _ = Describe("DR: Storage Providers Backup & Restore", Label("dr", "backup", "restore", "storage-providers", "nightly", "slow"), Ordered, func() {
	ctx := context.Background()

	var (
		cfg    *rest.Config
		scheme *runtime.Scheme
		admin  client.WithWatch
	)

	BeforeAll(func() {
		var err error

		cfg, err = ctrlconfig.GetConfig()
		Expect(err).NotTo(HaveOccurred())

		scheme = runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
		Expect(openbaov1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		Expect(appsv1.AddToScheme(scheme)).To(Succeed())

		admin, err = client.NewWithWatch(cfg, client.Options{Scheme: scheme})
		Expect(err).NotTo(HaveOccurred())

	})

	Context("S3 Backup & Restore with RustFS", func() {
		var (
			tenantNamespace   string
			tenantFW          *framework.Framework
			drCluster         *openbaov1alpha1.OpenBaoCluster
			credentialsSecret *corev1.Secret
			uploaded          *openbaov1alpha1.BackupStatus // The latest upload, set by the backup cases.
		)

		BeforeAll(func() {
			var err error

			err = ensureRustFS(ctx, admin, cfg)
			Expect(err).NotTo(HaveOccurred(), "RustFS deployment failed")

			tenantFW, err = framework.New(ctx, admin, "tenant-s3-dr", operatorNamespace)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(cleanupRestoreTenant, ctx, tenantFW)
			tenantNamespace = tenantFW.Namespace

			// Create S3 credentials Secret for RustFS
			credentialsSecret = &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "rustfs-secret",
					Namespace: tenantNamespace,
				},
				Type: corev1.SecretTypeOpaque,
				Data: map[string][]byte{
					"accessKeyId":     []byte(rustfsAccessKey),
					"secretAccessKey": []byte(rustfsSecretKey),
				},
			}
			Expect(admin.Create(ctx, credentialsSecret)).To(Succeed())
			Expect(credentialsSecret.UID).NotTo(BeEmpty())

			drCluster = newBackupSourceCluster(tenantNamespace, "s3-dr-cluster", 3, openbaov1alpha1.BackupTarget{
				Provider:   constants.StorageProviderS3,
				Endpoint:   rustfsEndpoint,
				Bucket:     rustfsBucket,
				PathPrefix: "clusters",
				S3: &openbaov1alpha1.S3TargetConfig{
					Region: ptr.To("us-east-1"), UsePathStyle: ptr.To(true),
				},
				CredentialsSecretRef: &corev1.LocalObjectReference{
					Name: credentialsSecret.Name,
				},
			})
			drCluster.Spec.ReadReplicas = &openbaov1alpha1.ReadReplicaConfig{Replicas: 1}
			drCluster.Spec.Restore = &openbaov1alpha1.RestoreConfig{JWTAuthRole: "restore"}

			Expect(admin.Create(ctx, drCluster)).To(Succeed())

			backupNetworkPolicy := newBackupNetworkPolicy(
				tenantNamespace,
				drCluster.Name,
				rustfsName,
				9000,
				"backup",
				"restore",
			)
			Expect(admin.Create(ctx, backupNetworkPolicy)).To(Succeed())

			waitForBackupSourceAvailable(ctx, admin, tenantFW, tenantNamespace, drCluster.Name)

			Eventually(func(g Gomega) {
				updated := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(admin.Get(ctx, types.NamespacedName{Name: drCluster.Name, Namespace: tenantNamespace}, updated)).To(Succeed())
				g.Expect(updated.Status.ReadReplicas).NotTo(BeNil())
				g.Expect(updated.Status.ReadReplicas.DesiredReplicas).To(Equal(int32(1)))
				g.Expect(updated.Status.ReadReplicas.ReadyReplicas).To(HaveValue(Equal(int32(1))))
				g.Expect(updated.Status.ReadReplicas.RegisteredReplicas).To(HaveValue(Equal(int32(1))))

				for _, condType := range []openbaov1alpha1.ConditionType{
					openbaov1alpha1.ConditionReadReplicasReady,
					openbaov1alpha1.ConditionReadServingAvailable,
					openbaov1alpha1.ConditionRaftMembershipReady,
					openbaov1alpha1.ConditionReadReplicaStorageConfigured,
				} {
					cond := meta.FindStatusCondition(updated.Status.Conditions, string(condType))
					g.Expect(cond).NotTo(BeNil(), "expected read-replica condition %s", condType)
					g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), "expected read-replica condition %s to be true", condType)
				}

				readSts := &appsv1.StatefulSet{}
				g.Expect(admin.Get(ctx, types.NamespacedName{
					Name:      resourceidentity.ReadReplicaStatefulSetName(drCluster),
					Namespace: tenantNamespace,
				}, readSts)).To(Succeed())
				g.Expect(readSts.Status.ReadyReplicas).To(Equal(int32(1)))
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

			Expect(tenantFW.TriggerReconcile(ctx, drCluster.Name)).To(Succeed())
			tenantFW.WaitForConditionReason(drCluster.Name, openbaov1alpha1.ConditionBackupConfigurationReady, metav1.ConditionTrue, "Ready")
		})

		// A marker change after the upload distinguishes restored bytes from a
		// successful executor that left the target untouched.
		const path = "secret/backup-test"
		labels := func() map[string]string {
			return map[string]string{
				constants.LabelOpenBaoCluster:   drCluster.Name,
				constants.LabelOpenBaoComponent: "backup",
			}
		}
		source := func() *openbaov1alpha1.OpenBaoCluster {
			GinkgoHelper()
			live := &openbaov1alpha1.OpenBaoCluster{}
			Expect(admin.Get(ctx, client.ObjectKeyFromObject(drCluster), live)).To(Succeed())
			Expect(live.UID).To(Equal(drCluster.UID))
			Expect(live.DeletionTimestamp).To(BeNil())
			return live
		}
		expectValue := func(want string) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				addr, err := e2ehelpers.ResolveActiveOpenBaoAddress(ctx, admin, tenantNamespace, drCluster.Name)
				g.Expect(err).NotTo(HaveOccurred())
				v, err := e2ehelpers.ReadSecretViaJWT(ctx, cfg, admin, tenantNamespace, openBaoImage, addr, "default", "e2e-test", path, labels(), "foo")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(v).To(Equal(want))
			}, framework.DefaultLongWaitTimeout, 10*time.Second).Should(Succeed())
			source()
		}
		writeValue := func(value string) {
			GinkgoHelper()
			addr, err := e2ehelpers.ResolveActiveOpenBaoAddress(ctx, admin, tenantNamespace, drCluster.Name)
			Expect(err).NotTo(HaveOccurred())
			phase, err := e2ehelpers.RunMutationViaJWT(ctx, admin, tenantNamespace, openBaoImage, addr, "default", "e2e-test", labels(), fmt.Sprintf("bao kv put %s foo=%s version=v1", path, value))
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("write executor phase %s\n", phase)
			expectValue(value)
		}
		upload := func() *openbaov1alpha1.OpenBaoCluster {
			GinkgoHelper()
			observation := triggerObservedBackup(ctx, admin, drCluster)
			Expect(tenantFW.TriggerReconcile(ctx, drCluster.Name)).To(Succeed())
			job := waitForBackupJobCreated(ctx, admin, observation)
			updated := waitForSuccessfulBackupJob(ctx, admin, observation, job)
			uploaded = updated.Status.Backup.DeepCopy()
			return updated
		}

		It("creates a restorable S3 backup", Label(
			"e2e-anchor",
			"case:dr-s3-restorable-backup",
			"covers:lifecycle-job-owner-proof",
			"read-replicas",
			"read-replicas-restore",
		), func() {
			By("writing and reading the original value before backup")
			writeValue("bar")
			By("verifying a new snapshot from the requested S3 backup Job")
			upload()
			By("changing the live value after the upload")
			writeValue("after-first")
		})

		It("restores from S3 backup using OpenBaoRestore CR", Label(
			"e2e-anchor",
			"case:dr-s3-restore-cr",
			"read-replicas",
			"read-replicas-restore",
		), func() {
			Expect(uploaded).NotTo(BeNil(), "this case needs the upload from the S3 backup case")
			By("checking that the source value changed after the selected upload")
			expectValue("after-first")

			restore := &openbaov1alpha1.OpenBaoRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "s3-restore",
					Namespace: tenantNamespace,
				},
				Spec: openbaov1alpha1.OpenBaoRestoreSpec{
					Cluster: drCluster.Name,
					Source: openbaov1alpha1.RestoreSource{
						Target: openbaov1alpha1.BackupTarget{
							Provider: constants.StorageProviderS3,
							Endpoint: rustfsEndpoint,
							Bucket:   rustfsBucket,
							S3: &openbaov1alpha1.S3TargetConfig{
								Region: ptr.To("us-east-1"), UsePathStyle: ptr.To(true),
							},
							CredentialsSecretRef: &corev1.LocalObjectReference{
								Name: credentialsSecret.Name,
							},
						},
						Key:            uploaded.LastBackupName,
						ExpectedDigest: uploaded.LatestSnapshot.Digest,
					},
					JWTAuthRole: "restore",
					Image:       backupExecutorImage,
				},
			}

			By("recording voter Pod identities before restore")
			_, _ = fmt.Fprintf(GinkgoWriter, "Creating OpenBaoRestore CR: %s\n", restore.Name)
			recovery := submitObservedRestore(ctx, admin, drCluster, restore)
			By("verifying the operator did not restart voters on HTTP acceptance")
			recovery.awaitHold(ctx)

			By("acknowledging recovery and waiting for managed voter and read-replica restarts")
			recovery.resume(ctx)
			Expect(restore.Status.Restart.Pods).To(HaveLen(4))

			By("verifying the snapshot replaced the newer live value")
			expectValue("bar")

			By("Verifying restore metrics are emitted")
			metricsOutput, metricErr := framework.WaitForControllerMetricSubstrings(
				operatorNamespace,
				2*time.Minute,
				"openbao_restore_total{",
				fmt.Sprintf(`namespace="%s"`, tenantNamespace),
				fmt.Sprintf(`name="%s"`, drCluster.Name),
			)
			Expect(metricErr).NotTo(HaveOccurred(), "Last metrics output:\n%s", metricsOutput)

			By("running a new backup while the released restore remains Unknown")
			upload()

			retained := &openbaov1alpha1.OpenBaoRestore{}
			Expect(admin.Get(ctx, client.ObjectKeyFromObject(restore), retained)).To(Succeed())
			Expect(retained.UID).To(Equal(restore.UID))
			Expect(retained.Status.Phase).To(Equal(openbaov1alpha1.RestorePhaseUnknown))
			Expect(retained.Status.AdministratorDisposition).To(Equal(openbaov1alpha1.RestoreAdministratorResume))
		})

		It("handles transient S3 auth failure with backup retry after controller restart", Label(
			"case:backup-restore-handles-transient-s3-auth-failure-with-10300347",
			"failure-injection",
		), func() {
			Expect(uploaded).NotTo(BeNil(), "this case needs an earlier S3 upload to preserve")
			original := source()
			Expect(original.Status.Backup.LastBackupName).To(Equal(uploaded.LastBackupName))
			history, err := watchObject(ctx, admin, original, &openbaov1alpha1.OpenBaoClusterList{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(history.stopWatching)
			attempts := failedBackup{before: *original.Status.Backup}
			setSecretKey := func(value string) {
				GinkgoHelper()
				patch := fmt.Appendf(nil, `{"stringData":{"secretAccessKey":%q}}`, value)
				Expect(admin.Patch(ctx, credentialsSecret.DeepCopy(), client.RawPatch(types.MergePatchType, patch))).To(Succeed())
			}

			By("injecting invalid credentials only on the manual source")
			DeferCleanup(setSecretKey, rustfsSecretKey)
			setSecretKey("invalid-rustfs-key")

			By("triggering a manual backup with invalid credentials")
			failure := triggerObservedBackup(ctx, admin, drCluster)
			Expect(tenantFW.TriggerReconcile(ctx, drCluster.Name)).To(Succeed())
			failed := waitForBackupJobCreated(ctx, admin, failure)

			By("replacing the controller after observing the failed attempt's Job")
			Expect(restartControllerDeployment(ctx, admin, operatorNamespace)).To(Succeed())
			By("verifying exactly one failure and the previous successful snapshot")
			Eventually(func(g Gomega) {
				live := &openbaov1alpha1.OpenBaoCluster{}
				Expect(history.readThrough(ctx, admin, live, attempts.observe)).To(Succeed())
				g.Expect(live.Status.Backup.ConsecutiveFailures).To(Equal(int32(1)))
				g.Expect(live.Status.Backup.LastHandledManualTrigger).To(Equal(failure.manualTrigger))
				g.Expect(live.Status.Backup.LastFailureReason).NotTo(BeEmpty())
				g.Expect(live.Status.Backup.LastFailureMessage).NotTo(BeEmpty())
				g.Expect(idleBackupSource(live)).To(Succeed())
				job := &batchv1.Job{}
				g.Expect(admin.Get(ctx, client.ObjectKeyFromObject(failed), job)).To(Succeed())
				Expect(failure.sameJob(failed, job)).To(Succeed())
				g.Expect(kube.JobTerminalCondition(job)).To(Equal(batchv1.JobFailed))
				Expect(job.Status.Failed).To(Equal(int32(1)))
			}, 10*time.Minute, framework.DefaultPollInterval).Should(Succeed())

			By("restoring credentials and writing a distinct value for the retry")
			setSecretKey(rustfsSecretKey)
			writeValue("recovered")

			By("verifying a new Job clears the failure and releases the backup lock")
			updated := upload()
			Expect(history.through(ctx, updated, attempts.observe)).To(Succeed())
			Expect(attempts.recovered).To(BeTrue())
			Expect(uploaded.LastBackupName).NotTo(Equal(failed.Annotations[backupKeyAnnotation]))
			writeValue("after-retry")
		})

		It("retains the restore hold after controller restart while running", Label(
			"e2e-anchor",
			"case:dr-s3-restore-controller-restart",
			"failure-injection",
		), func() {
			Expect(uploaded).NotTo(BeNil(), "this case needs the upload from the S3 retry case")

			By("waiting for the previous restore hold to clear and the rolling workload to settle")
			Eventually(func(g Gomega) {
				live := source()
				g.Expect(live.Annotations[constants.AnnotationRestoreHold]).To(BeEmpty())
				g.Expect(live.Status.OperationLock).To(BeNil())
				g.Expect(live.Status.AcceptedUpgradeStrategy).To(Equal(openbaov1alpha1.UpdateStrategyRollingUpdate))
				g.Expect(live.Status.Upgrade).To(BeNil())
				g.Expect(live.Status.ReadyReplicas).To(Equal(live.Spec.Replicas))
				g.Expect(live.Status.ReadReplicas).NotTo(BeNil())
				g.Expect(live.Status.ReadReplicas.ReadyReplicas).To(HaveValue(Equal(int32(1))))
				sts := &appsv1.StatefulSet{}
				g.Expect(admin.Get(ctx, client.ObjectKeyFromObject(live), sts)).To(Succeed())
				Expect(metav1.IsControlledBy(sts, live)).To(BeTrue())
				Expect(sts.DeletionTimestamp).To(BeNil())
				g.Expect(sts.Spec.UpdateStrategy.Type).To(Equal(appsv1.RollingUpdateStatefulSetStrategyType))
				g.Expect(sts.Status.ObservedGeneration).To(Equal(sts.Generation))
				g.Expect(sts.Status.CurrentRevision).NotTo(BeEmpty())
				g.Expect(sts.Status.CurrentRevision).To(Equal(sts.Status.UpdateRevision))
				g.Expect(sts.Status.ReadyReplicas).To(Equal(live.Spec.Replicas))
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

			expectValue("after-retry")
			restoreName := "s3-restore-restart"
			restore := &openbaov1alpha1.OpenBaoRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      restoreName,
					Namespace: tenantNamespace,
				},
				Spec: openbaov1alpha1.OpenBaoRestoreSpec{
					Cluster: drCluster.Name,
					Source: openbaov1alpha1.RestoreSource{
						Target: openbaov1alpha1.BackupTarget{
							Provider:     constants.StorageProviderS3,
							Endpoint:     rustfsEndpoint,
							Bucket:       rustfsBucket,
							UsePathStyle: true,
							CredentialsSecretRef: &corev1.LocalObjectReference{
								Name: credentialsSecret.Name,
							},
						},
						Key:            uploaded.LastBackupName,
						ExpectedDigest: uploaded.LatestSnapshot.Digest,
					},
					JWTAuthRole: "restore",
					Image:       backupExecutorImage,
					Force:       true,
				},
			}
			recovery := submitObservedRestore(ctx, admin, drCluster, restore)
			By("replacing the controller after observing the restore enter Running")
			_, err := restartControllerDeploymentWithGuard(ctx, admin, operatorNamespace, recovery.checkRunning)
			Expect(err).NotTo(HaveOccurred())
			recovery.awaitHold(ctx)
			By("replacing the controller during the hold and verifying the original claim for one minute")
			Expect(restartControllerDeployment(ctx, admin, operatorNamespace)).To(Succeed())
			Consistently(func() error { return recovery.checkHeld(ctx) }, time.Minute, 10*time.Second).Should(Succeed())
			By("authorizing managed voter and read-replica restarts")
			recovery.resume(ctx)
			Expect(restore.Status.Restart.Pods).To(HaveLen(4))
			By("verifying the recovered upload replaced the live value")
			expectValue("recovered")
		})
	})

	Context("GCS Backup with fake-gcs-server", func() {
		var (
			tenantNamespace   string
			tenantFW          *framework.Framework
			drCluster         *openbaov1alpha1.OpenBaoCluster
			credentialsSecret *corev1.Secret
		)

		BeforeAll(func() {
			var err error

			err = ensureFakeGCS(ctx, admin, fakeGCSNamespace)
			Expect(err).NotTo(HaveOccurred(), "fake-gcs-server deployment failed")

			tenantFW, err = framework.New(ctx, admin, "tenant-gcs-dr", operatorNamespace)
			Expect(err).NotTo(HaveOccurred())
			tenantNamespace = tenantFW.Namespace

			// Create GCS credentials Secret
			err = e2ehelpers.CreateGCSCredentialsSecret(ctx, admin, tenantNamespace, "gcs-credentials", fakeGCSProject)
			Expect(err).NotTo(HaveOccurred())
			credentialsSecret = &corev1.Secret{}
			Expect(admin.Get(ctx, types.NamespacedName{Name: "gcs-credentials", Namespace: tenantNamespace}, credentialsSecret)).To(Succeed())

			// Initialize the bucket in fake-gcs-server (required because emulator starts empty)
			err = e2ehelpers.CreateFakeGCSBucket(ctx, cfg, admin, "gcs", fakeGCSEndpoint, fakeGCSBucket)
			Expect(err).NotTo(HaveOccurred(), "Failed to create bucket in fake-gcs-server")

			// The GCS emulator covers backup writes only.
			drCluster = newBackupSourceCluster(tenantNamespace, "gcs-dr-cluster", 1, openbaov1alpha1.BackupTarget{
				Provider:   constants.StorageProviderGCS,
				Endpoint:   fakeGCSEndpoint,
				Bucket:     fakeGCSBucket,
				PathPrefix: "clusters",
				GCS: &openbaov1alpha1.GCSTargetConfig{
					Project: fakeGCSProject,
				},
				CredentialsSecretRef: &corev1.LocalObjectReference{
					Name: credentialsSecret.Name,
				},
			})
			Expect(admin.Create(ctx, drCluster)).To(Succeed())

			backupNetworkPolicy := newBackupNetworkPolicy(
				tenantNamespace,
				drCluster.Name,
				fakeGCSNamespace,
				4443,
				"backup",
			)
			Expect(admin.Create(ctx, backupNetworkPolicy)).To(Succeed())

			waitForBackupSourceAvailable(ctx, admin, tenantFW, tenantNamespace, drCluster.Name)

			Expect(tenantFW.TriggerReconcile(ctx, drCluster.Name)).To(Succeed())
		})

		AfterAll(func() {
			if tenantFW == nil {
				return
			}
			cleanupCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			if err := tenantFW.Cleanup(cleanupCtx); err != nil {
				skipCleanup = true
				Expect(err).NotTo(HaveOccurred(), "retaining the operator and failed backup fixture")
			}
		})

		It("executes a manual backup to GCS", Label(
			"e2e-anchor",
			"case:dr-gcs-provider-backup-smoke",
			"provider-smoke",
		), func() {
			By("annotating the cluster to trigger a manual GCS backup")
			observation := triggerObservedBackup(ctx, admin, drCluster)

			By("forcing a reconcile after the manual GCS backup trigger")
			Expect(tenantFW.TriggerReconcile(ctx, drCluster.Name)).To(Succeed())

			By("waiting for a GCS backup job to be created")
			job := waitForBackupJobCreated(ctx, admin, observation)

			By("waiting for the GCS backup job to complete successfully")
			cluster := waitForSuccessfulBackupJob(ctx, admin, observation, job)
			expectGuardedRetention(ctx, admin, cluster, job)
		})
	})

	Context("Azure Backup & Restore with Azurite", func() {
		var (
			tenantNamespace   string
			tenantFW          *framework.Framework
			drCluster         *openbaov1alpha1.OpenBaoCluster
			credentialsSecret *corev1.Secret
			uploaded          *openbaov1alpha1.BackupStatus // The latest upload, set by the backup cases.
		)

		BeforeAll(func() {
			var err error

			err = ensureAzurite(ctx, admin, cfg, useExistingCluster)
			Expect(err).NotTo(HaveOccurred(), "Azurite setup failed")

			tenantFW, err = framework.New(ctx, admin, "tenant-azure-dr", operatorNamespace)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(cleanupRestoreTenant, ctx, tenantFW)
			tenantNamespace = tenantFW.Namespace

			// Create Azure credentials Secret
			err = createAzureCredentialsSecret(ctx, admin, tenantNamespace, "azure-credentials")
			Expect(err).NotTo(HaveOccurred())
			credentialsSecret = &corev1.Secret{}
			Expect(admin.Get(ctx, types.NamespacedName{Name: "azure-credentials", Namespace: tenantNamespace}, credentialsSecret)).To(Succeed())

			drCluster = newBackupSourceCluster(tenantNamespace, "azure-dr-cluster", 1, openbaov1alpha1.BackupTarget{
				Provider:   constants.StorageProviderAzure,
				Endpoint:   azuriteEndpoint,
				Bucket:     "unused-legacy-container", // azure.container selects the actual destination.
				PathPrefix: "clusters",
				Azure: &openbaov1alpha1.AzureTargetConfig{
					StorageAccount: e2ehelpers.AzuriteAccountName,
					Container:      azuriteContainer,
				},
				CredentialsSecretRef: &corev1.LocalObjectReference{
					Name: credentialsSecret.Name,
				},
			})
			drCluster.Spec.Restore = &openbaov1alpha1.RestoreConfig{JWTAuthRole: "restore"}
			Expect(admin.Create(ctx, drCluster)).To(Succeed())

			backupNetworkPolicy := newBackupNetworkPolicy(
				tenantNamespace,
				drCluster.Name,
				azuriteNamespace,
				10000,
				"backup",
				"restore",
			)
			Expect(admin.Create(ctx, backupNetworkPolicy)).To(Succeed())

			waitForBackupSourceAvailable(ctx, admin, tenantFW, tenantNamespace, drCluster.Name)

			Expect(tenantFW.TriggerReconcile(ctx, drCluster.Name)).To(Succeed())
		})

		It("executes a manual backup to Azure", Label(
			"e2e-anchor",
			"case:dr-azure-provider-backup-smoke",
			"provider-smoke",
		), func() {
			By("annotating the cluster to trigger a manual Azure backup")
			observation := triggerObservedBackup(ctx, admin, drCluster)

			By("forcing a reconcile after the manual Azure backup trigger")
			Expect(tenantFW.TriggerReconcile(ctx, drCluster.Name)).To(Succeed())

			By("waiting for an Azure backup job to be created")
			job := waitForBackupJobCreated(ctx, admin, observation)
			By("keeping the Development emulator path independent of Hardened Azure identity selection")
			env := job.Spec.Template.Spec.Containers[0].Env
			Expect(env).NotTo(ContainElement(HaveField("Name", constants.EnvBackupAzureIdentity)))
			Expect(env).NotTo(ContainElement(HaveField("Name", constants.EnvBackupAzureRequireHTTPS)))
			Expect(env).To(ContainElement(corev1.EnvVar{Name: constants.EnvBackupEndpoint, Value: azuriteEndpoint}))

			By("waiting for the Azure backup job to complete successfully")
			cluster := waitForSuccessfulBackupJob(ctx, admin, observation, job)
			expectGuardedRetention(ctx, admin, cluster, job)
			uploaded = cluster.Status.Backup
		})

		It("applies Azure retention in a separate storage workload", Label("e2e-anchor", "case:dr-azure-retention"), func() {
			Expect(uploaded).NotTo(BeNil(), "this case needs the upload from the Azure backup case")
			By("retaining one snapshot and creating another verified backup")
			Eventually(func(g Gomega) {
				live := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(admin.Get(ctx, client.ObjectKeyFromObject(drCluster), live)).To(Succeed())
				before := live.DeepCopy()
				live.Spec.Backup.Retention.MaxCount = 1
				g.Expect(admin.Patch(ctx, live, client.MergeFrom(before))).To(Succeed())
			}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
			observation := triggerObservedBackup(ctx, admin, drCluster)
			Expect(tenantFW.TriggerReconcile(ctx, drCluster.Name)).To(Succeed())
			backupJob := waitForBackupJobCreated(ctx, admin, observation)
			updated := waitForSuccessfulBackupJob(ctx, admin, observation, backupJob)
			Expect(updated.Spec.Backup.Retention.MaxCount).To(BeNumerically("==", 1))
			By("checking that the worker retains storage identity without OpenBao authentication")
			worker := expectGuardedRetention(ctx, admin, updated, backupJob)
			Expect(updated.Status.Backup.Retention.Last.DeletedByCount).To(BeNumerically(">=", 1))
			Expect(worker.Spec.Template.Spec.ServiceAccountName).To(Equal(drCluster.Name + constants.SuffixBackupServiceAccount))
			Expect(worker.Spec.Template.Labels[constants.LabelOpenBaoBackupType]).To(Equal("retention"))
			Expect(worker.Spec.Template.Spec.Volumes).To(HaveLen(1))
			volume := worker.Spec.Template.Spec.Volumes[0]
			Expect(volume.Name).To(Equal("backup-credentials"))
			Expect(volume.Secret).NotTo(BeNil())
			Expect(volume.Secret.SecretName).To(Equal(credentialsSecret.Name))
			uploaded = updated.Status.Backup
		})

		It("restores from Azure backup using OpenBaoRestore CR", Label(
			"case:backup-restore-restores-from-azure-backup-using-openbaorestore-b3ea354a",
		), func() {
			Expect(uploaded).NotTo(BeNil(), "this case needs an upload from an earlier Azure case")

			By("creating an OpenBaoRestore resource from the Azure backup key")
			restore := &openbaov1alpha1.OpenBaoRestore{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "azure-restore",
					Namespace: tenantNamespace,
				},
				Spec: openbaov1alpha1.OpenBaoRestoreSpec{
					Cluster: drCluster.Name,
					Source: openbaov1alpha1.RestoreSource{
						Target: openbaov1alpha1.BackupTarget{
							Provider:   constants.StorageProviderAzure,
							Endpoint:   azuriteEndpoint,
							Bucket:     "unused-legacy-container", // Preserve the Azure container alias for restores.
							PathPrefix: "clusters",
							Azure: &openbaov1alpha1.AzureTargetConfig{
								StorageAccount: e2ehelpers.AzuriteAccountName,
								Container:      azuriteContainer,
							},
							CredentialsSecretRef: &corev1.LocalObjectReference{
								Name: credentialsSecret.Name,
							},
						},
						Key:            uploaded.LastBackupName,
						ExpectedDigest: uploaded.LatestSnapshot.Digest,
					},
					JWTAuthRole: "restore",
					Image:       backupExecutorImage,
					Force:       true,
				},
			}

			_, _ = fmt.Fprintf(GinkgoWriter, "Creating OpenBaoRestore CR: %s\n", restore.Name)
			recovery := submitObservedRestore(ctx, admin, drCluster, restore)
			recovery.awaitHold(ctx)
			recovery.resume(ctx)
		})
	})
})

// Register tenant cleanup in BeforeAll. Ginkgo runs per-spec restore cleanup
// before this callback, even when the restore is the last selected spec.
func cleanupRestoreTenant(ctx context.Context, tenant *framework.Framework) {
	cleanupCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := tenant.Cleanup(cleanupCtx); err != nil {
		// Keep the operator available to inspect and recover an unresolved hold.
		skipCleanup = true
		Expect(err).NotTo(HaveOccurred(), "retaining the operator and failed restore fixture")
	}
}

// Both administrator recovery and disposable cleanup start from a held target.
func waitForHeldRestore(ctx context.Context, c client.Client, request *openbaov1alpha1.OpenBaoRestore) {
	GinkgoHelper()
	uid, key := request.UID, client.ObjectKeyFromObject(request)
	Expect(uid).NotTo(BeEmpty())
	Eventually(func(g Gomega) {
		current := &openbaov1alpha1.OpenBaoRestore{}
		g.Expect(c.Get(ctx, key, current)).To(Succeed())
		Expect(current.UID).To(Equal(uid))
		Expect(current.DeletionTimestamp).To(BeNil())
		*request = *current
		g.Expect(request.Status.Phase).To(Equal(openbaov1alpha1.RestorePhaseUnknown))
		g.Expect(request.Status.SubmissionClaim).NotTo(BeNil())
		g.Expect(request.Status.Execution).NotTo(BeNil())
		g.Expect(request.Status.Execution.Stage).To(Equal(openbaov1alpha1.RestoreExecutionStageUnknown))
		g.Expect(request.Status.Execution.TerminalObservedAt).NotTo(BeNil())
		g.Expect(request.Status.Execution.TerminalResult).To(Equal(openbaov1alpha1.RestoreExecutionResultSucceeded))
		cluster := &openbaov1alpha1.OpenBaoCluster{}
		g.Expect(c.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Spec.Cluster}, cluster)).To(Succeed())
		g.Expect(request.Status.Execution.TargetUID).To(Equal(cluster.UID))
		g.Expect(cluster.Annotations[constants.AnnotationRestoreHold]).To(Equal(string(request.UID)))
	}, 15*time.Minute, 10*time.Second).Should(Succeed())
}

func verifyReleaseAndDelete(ctx context.Context, c client.Client, request *openbaov1alpha1.OpenBaoRestore) {
	GinkgoHelper()
	// Keep the request for the rest of the spec. Delete it before tenant
	// teardown removes the controller's permission to finish its finalizer.
	DeferCleanup(func() {
		Expect(deleteMinimalFixtureObject(ctx, c, request)).To(Succeed())
	})

	metricsOutput, metricErr := framework.WaitForControllerMetricSubstrings(operatorNamespace, time.Minute,
		fmt.Sprintf(`openbao_restore_state{name="%s",namespace="%s"} 6`, request.Spec.Cluster, request.Namespace))
	Expect(metricErr).NotTo(HaveOccurred(), "Last metrics output:\n%s", metricsOutput)

	// A new decision cannot silently overwrite an already released recovery.
	released := &openbaov1alpha1.OpenBaoRestore{}
	Expect(c.Get(ctx, client.ObjectKeyFromObject(request), released)).To(Succeed())
	Expect(released.UID).To(Equal(request.UID))
	Expect(released.Status.AdministratorDisposition).To(Equal(openbaov1alpha1.RestoreAdministratorResume))
	conflicting := restoreDecision(released, "Abandon")
	Expect(c.Patch(ctx, conflicting, client.MergeFromWithOptions(released, client.MergeFromWithOptimisticLock{}), client.DryRunAll)).To(MatchError(ContainSubstring("Recovery has already been released")))
}
