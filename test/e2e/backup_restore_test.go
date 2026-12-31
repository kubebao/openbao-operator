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
	k8swait "k8s.io/apimachinery/pkg/util/wait"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/client/config"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/test/e2e/framework"
	e2ehelpers "github.com/kubebao/openbao-operator/test/e2e/helpers"
	"github.com/kubebao/openbao-operator/test/e2e/journey"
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

func beginBackupJourney(source *openbaov1alpha1.OpenBaoCluster, history *journey.Backups) *journey.BackupStep {
	GinkgoHelper()
	var step *journey.BackupStep
	run := beginJourney(string(source.UID), func() error { return step.Check() })
	var err error
	step, err = history.Start(run)
	Expect(err).NotTo(HaveOccurred())
	return step
}

func readBackupSource(ctx context.Context, c client.Reader, source *openbaov1alpha1.OpenBaoCluster, a journey.Artifact) *openbaov1alpha1.OpenBaoCluster {
	GinkgoHelper()
	live := &openbaov1alpha1.OpenBaoCluster{}
	Expect(c.Get(ctx, client.ObjectKeyFromObject(source), live)).To(Succeed())
	Expect(a.CheckCurrent(live)).To(Succeed())
	Expect(idleBackupSource(live)).To(Succeed())
	return live
}

// Capture existing Jobs before sending the trigger so earlier successful or
// failed attempts cannot satisfy the new observation.
func triggerObservedBackup(ctx context.Context, c client.Client, source *openbaov1alpha1.OpenBaoCluster, permit func(*openbaov1alpha1.OpenBaoCluster, string) error) backupObservation {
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

	Expect(patchManualBackupTrigger(ctx, c, source, observation.manualTrigger, func(live *openbaov1alpha1.OpenBaoCluster) error {
		if err := observation.checkSource(live); err != nil {
			return err
		}
		if permit != nil {
			return permit(live, observation.manualTrigger)
		}
		return nil
	})).To(Succeed())
	return observation
}

func waitForBackupJobCreated(ctx context.Context, c client.Client, observation backupObservation) *batchv1.Job {
	GinkgoHelper()
	job, err := observation.awaitJob(ctx, c, framework.DefaultPollInterval, framework.DefaultLongWaitTimeout)
	Expect(err).NotTo(HaveOccurred())
	return job
}

func waitForSuccessfulBackupJob(ctx context.Context, c client.Client,
	observation backupObservation, expected *batchv1.Job) (*openbaov1alpha1.OpenBaoCluster, journey.Artifact) {
	GinkgoHelper()
	cluster, job, err := observation.awaitSuccess(ctx, c, expected, framework.DefaultPollInterval, 15*time.Minute)
	Expect(err).NotTo(HaveOccurred())
	pods, err := listBackupPods(ctx, c, job)
	Expect(err).NotTo(HaveOccurred())
	artifact, err := journey.CaptureBackup(observation.cluster, cluster, job, pods, observation.manualTrigger)
	Expect(err).NotTo(HaveOccurred())
	return cluster, artifact
}

func setBackupDeadline(ctx context.Context, c client.Client, run *journey.Execution, action journey.Action, observation backupObservation, deadline time.Time) *openbaov1alpha1.OpenBaoCluster {
	GinkgoHelper()
	policy := observation.cluster.Spec.Backup.DeepCopy()
	policy.Schedule = fmt.Sprintf("%d %d * * *", deadline.Minute(), deadline.Hour())
	Expect(observation.editPolicy(ctx, c, policy, run, action)).To(Succeed())
	var updated *openbaov1alpha1.OpenBaoCluster
	Eventually(func(g Gomega) {
		updated = &openbaov1alpha1.OpenBaoCluster{}
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(observation.cluster), updated)).To(Succeed())
		Expect(updated.UID).To(Equal(observation.cluster.UID))
		Expect(updated.Generation).To(Equal(observation.cluster.Generation + 1))
		Expect(updated.Spec.Backup.Schedule).To(Equal(policy.Schedule))
		Expect(backupHistory(updated)).To(Equal(backupHistory(observation.cluster)))
		Expect(idleBackupSource(updated)).To(Succeed())
		Expect(time.Now().UTC().Before(deadline)).To(BeTrue())
		g.Expect(updated.Status.Backup.NextScheduledBackup).NotTo(BeNil())
		g.Expect(updated.Status.Backup.NextScheduledBackup.Time.Equal(deadline)).To(BeTrue())
	}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())
	return updated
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
	Expect(journey.CheckGuardedRetention(cluster, source, worker)).To(Succeed())
	return worker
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
			tenantNamespace      string
			tenantFW             *framework.Framework
			drCluster            *openbaov1alpha1.OpenBaoCluster
			credentialsSecret    *corev1.Secret
			backups              journey.Backups
			scheduledCredentials *corev1.Secret
			scheduledDeadline    time.Time
			scheduledBackup      backupObservation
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
			scheduledCredentials = credentialsSecret.DeepCopy()
			scheduledCredentials.Name = "rustfs-scheduled-secret"
			Expect(admin.Create(ctx, scheduledCredentials)).To(Succeed())
			Expect(admin.Create(ctx, credentialsSecret)).To(Succeed())
			Expect(credentialsSecret.UID).NotTo(BeEmpty())

			// Create cluster with S3 backup/restore configuration
			// Using BootstrapJWTAuth to auto-create backup and restore roles
			drCluster = &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "s3-dr-cluster",
					Namespace: tenantNamespace,
				},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					ControllerJWTMode: openbaov1alpha1.ControllerJWTModeTarget,
					Profile:           openbaov1alpha1.ProfileDevelopment,
					Version:           openBaoVersion,
					Image:             openBaoImage,
					Replicas:          3,
					ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{
						Replicas: 1,
					},
					InitContainer: &openbaov1alpha1.InitContainerConfig{
						Enabled: true,
						Image:   configInitImage,
					},
					SelfInit: &openbaov1alpha1.SelfInitConfig{
						Enabled:  true,
						OIDC:     &openbaov1alpha1.SelfInitOIDCConfig{Enabled: true}, // Operator will auto-create backup and restore roles
						Requests: e2ehelpers.CreateE2ERequests(tenantNamespace),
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
					Backup: &openbaov1alpha1.BackupSchedule{
						Schedule: manualBackupSchedule(time.Now()),
						Image:    backupExecutorImage,
						// JWTAuthRole not set - operator will auto-create backup role when OIDC is enabled
						Target: openbaov1alpha1.BackupTarget{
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
						},
						Retention: &openbaov1alpha1.BackupRetention{
							MaxCount: 7,
							MaxAge:   "168h",
						},
					},
					Restore: &openbaov1alpha1.RestoreConfig{
						JWTAuthRole: "restore", // Triggers auto-creation of restore policy/role via bootstrap
					},
					DeletionPolicy: openbaov1alpha1.DeletionPolicyDeleteAll,
				},
			}
			By("starting the independent scheduled source before the main S3 fixture is ready")
			var scheduledCluster *openbaov1alpha1.OpenBaoCluster
			scheduledCluster, scheduledDeadline = newScheduledBackupCluster(drCluster, time.Now())
			scheduledCluster.Spec.Backup.Target.CredentialsSecretRef.Name = scheduledCredentials.Name
			Expect(admin.Create(ctx, scheduledCluster)).To(Succeed())
			Expect(scheduledCluster.Spec.Backup).NotTo(BeNil())
			Expect(scheduledCluster.Spec.Backup.Target.CredentialsSecretRef).To(Equal(&corev1.LocalObjectReference{Name: scheduledCredentials.Name}))
			Expect(scheduledCredentials.Name).NotTo(Equal(credentialsSecret.Name))
			Expect(admin.Create(ctx, newBackupNetworkPolicy(tenantNamespace, scheduledCluster.Name,
				rustfsName, 9000, "backup", "restore"))).To(Succeed())
			// Both sources and their policies are owned by tenantFW.Cleanup.
			scheduledBackup = backupObservation{cluster: scheduledCluster.DeepCopy()}
			By("checking that the first deadline is persisted before any backup attempt")
			Eventually(func(g Gomega) {
				updated := &openbaov1alpha1.OpenBaoCluster{}
				g.Expect(admin.Get(ctx, client.ObjectKeyFromObject(scheduledCluster), updated)).To(Succeed())
				g.Expect(updated.UID).To(Equal(scheduledCluster.UID))
				g.Expect(validateInitialBackupSchedule(updated, scheduledDeadline, time.Now())).To(Succeed())
			}, framework.DefaultWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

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

			// Wait for cluster to be ready
			Eventually(func(g Gomega) {
				_ = tenantFW.TriggerReconcile(ctx, drCluster.Name)

				updated := &openbaov1alpha1.OpenBaoCluster{}
				err := admin.Get(ctx, types.NamespacedName{Name: drCluster.Name, Namespace: tenantNamespace}, updated)
				g.Expect(err).NotTo(HaveOccurred())

				g.Expect(updated.Status.Initialized).To(BeTrue())
				g.Expect(updated.Status.SelfInitialized).To(BeTrue())

				available := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionAvailable))
				g.Expect(available).NotTo(BeNil())
				g.Expect(available.Status).To(Equal(metav1.ConditionTrue))
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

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
		readValue := func(want string) string {
			GinkgoHelper()
			var value string
			Eventually(func(g Gomega) {
				source()
				addr, err := e2ehelpers.ResolveActiveOpenBaoAddress(ctx, admin, tenantNamespace, drCluster.Name)
				g.Expect(err).NotTo(HaveOccurred())
				v, err := e2ehelpers.ReadSecretViaJWT(ctx, cfg, admin, tenantNamespace, openBaoImage, addr, "default", "e2e-test", path, labels(), "foo")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(v).To(Equal(want))
				source()
				value = v
			}, framework.DefaultLongWaitTimeout, 10*time.Second).Should(Succeed())
			return value
		}
		writeValue := func(step *journey.BackupStep, action journey.Action, value string) string {
			GinkgoHelper()
			addr, err := e2ehelpers.ResolveActiveOpenBaoAddress(ctx, admin, tenantNamespace, drCluster.Name)
			Expect(err).NotTo(HaveOccurred())
			live := source()
			Expect(idleBackupSource(live)).To(Succeed())
			Expect(step.Permit(action, string(live.UID))).To(Succeed())
			phase, err := e2ehelpers.RunMutationViaJWT(ctx, admin, tenantNamespace, openBaoImage, addr, "default", "e2e-test", labels(), fmt.Sprintf("bao kv put %s foo=%s version=v1", path, value))
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("%s executor phase %s\n", action, phase)
			return readValue(value)
		}
		upload := func(step *journey.BackupStep, permit func(*openbaov1alpha1.OpenBaoCluster, string) error) *openbaov1alpha1.OpenBaoCluster {
			GinkgoHelper()
			observation := triggerObservedBackup(ctx, admin, drCluster, func(live *openbaov1alpha1.OpenBaoCluster, token string) error {
				if err := checkBackupCredentials(ctx, admin, live, credentialsSecret); err != nil {
					return err
				}
				return permit(live, token)
			})
			Expect(observation.requestReconcile(ctx, admin)).To(Succeed())
			job := waitForBackupJobCreated(ctx, admin, observation)
			updated, uploaded := waitForSuccessfulBackupJob(ctx, admin, observation, job)
			Expect(step.Uploaded(updated, uploaded)).To(Succeed())
			return updated
		}

		It("creates a restorable S3 backup", Label(
			"e2e-anchor",
			"case:dr-s3-restorable-backup",
			"covers:lifecycle-job-owner-proof",
			"read-replicas",
			"read-replicas-restore",
		), func() {
			step := beginBackupJourney(drCluster, &backups)
			By("writing and reading the original value before backup")
			step.BeforeValue = writeValue(step, journey.WriteOriginal, "bar")
			By("verifying a new snapshot from the requested S3 backup Job")
			upload(step, step.Request)
			By("changing the live value after the upload")
			step.AfterValue = writeValue(step, journey.WriteDifferent, "after-first")
		})

		It("restores from S3 backup using OpenBaoRestore CR", Label(
			"e2e-anchor",
			"case:dr-s3-restore-cr",
			"read-replicas",
			"read-replicas-restore",
		), func() {
			step := beginBackupJourney(drCluster, &backups)
			Expect(step.Source().Key).NotTo(BeEmpty())
			By("checking that the source value changed after the selected upload")
			step.BeforeValue = readValue("after-first")

			voterPodUIDsBeforeRestore := map[string]types.UID{}
			By("recording voter Pod identities before restore")
			Eventually(func(g Gomega) {
				pods := &corev1.PodList{}
				err := admin.List(ctx, pods,
					client.InNamespace(tenantNamespace),
					client.MatchingLabels{
						constants.LabelOpenBaoCluster:      drCluster.Name,
						constants.LabelOpenBaoWorkloadPool: constants.LabelValueOpenBaoWorkloadPoolVoter,
					},
				)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(pods.Items).To(HaveLen(int(drCluster.Spec.Replicas)))
				voterPodUIDsBeforeRestore = map[string]types.UID{}
				for i := range pods.Items {
					voterPodUIDsBeforeRestore[pods.Items[i].Name] = pods.Items[i].UID
				}
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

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
						Key: step.Source().Key,
					},
					JWTAuthRole: "restore",
					Image:       backupExecutorImage,
				},
			}

			_, _ = fmt.Fprintf(GinkgoWriter, "Creating OpenBaoRestore CR: %s\n", restore.Name)
			recovery := submitObservedRestore(ctx, admin, step, drCluster, restore)
			By("verifying restore configuration is accepted before execution")
			recovery.awaitRunning(ctx)
			recovery.awaitHold(ctx)

			By("verifying the operator did not restart voters on HTTP acceptance")
			for name, uid := range voterPodUIDsBeforeRestore {
				pod := &corev1.Pod{}
				Expect(admin.Get(ctx, client.ObjectKey{Namespace: tenantNamespace, Name: name}, pod)).To(Succeed())
				Expect(pod.UID).To(Equal(uid))
			}

			By("acknowledging recovery and waiting for managed voter and read-replica restarts")
			recovery.resume(ctx)
			Expect(restore.Status.Restart.Pods).To(HaveLen(4))
			Expect(restore.Status.Restart.CompletedAt).NotTo(BeNil())

			By("verifying the snapshot replaced the newer live value")
			step.AfterValue = readValue("bar")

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
			upload(step, step.Request)

			retained := &openbaov1alpha1.OpenBaoRestore{}
			Expect(admin.Get(ctx, client.ObjectKeyFromObject(restore), retained)).To(Succeed())
			Expect(retained.UID).To(Equal(restore.UID))
			Expect(retained.Status.Phase).To(Equal(openbaov1alpha1.RestorePhaseUnknown))
			Expect(retained.Status.AdministratorDisposition).To(Equal(openbaov1alpha1.RestoreAdministratorResume))
		})

		It("starts the first scheduled S3 backup", Label("e2e-anchor", "case:dr-s3-initial-schedule"), func() {
			var first, next journey.Artifact
			run := beginJourney(string(scheduledBackup.cluster.UID), func() error { return next.Follows(first) })

			By("checking the first scheduled attempt against the deadline recorded during setup")
			observed, first := waitForSuccessfulBackupJob(ctx, admin, scheduledBackup, waitForBackupJobCreated(ctx, admin, scheduledBackup))
			Expect(validateScheduledBackupAttempt(observed, scheduledDeadline)).To(Succeed())
			Expect(observed.Status.Backup.LastBackupSize).To(Equal(first.Summary.Size))
			Expect(observed.Status.Backup.LatestSnapshot.Size).To(Equal(first.Summary.Size))

			By("observing the new daily deadline without consuming another attempt")
			daily := time.Now().UTC().Add(12 * time.Hour).Truncate(time.Minute)
			current := setBackupDeadline(ctx, admin, run, journey.SetDailyDeadline, backupObservation{cluster: observed}, daily)

			By("moving the deadline forward and observing a second scheduled backup")
			follow, err := captureBackupObservation(ctx, admin, current)
			Expect(err).NotTo(HaveOccurred())
			earlier := time.Now().UTC().Add(3 * time.Minute).Truncate(time.Minute)
			setBackupDeadline(ctx, admin, run, journey.AdvanceDeadline, follow, earlier)
			updated, next := waitForSuccessfulBackupJob(ctx, admin, follow, waitForBackupJobCreated(ctx, admin, follow))
			Expect(validateScheduledBackupAttempt(updated, earlier)).To(Succeed())
		})

		It("handles transient S3 auth failure with backup retry after controller restart", Label(
			"case:backup-restore-handles-transient-s3-auth-failure-with-10300347",
			"failure-injection",
		), func() {
			step := beginBackupJourney(drCluster, &backups)
			original := readBackupSource(ctx, admin, drCluster, step.Source())
			Expect(original.Spec.Backup.Target.CredentialsSecretRef.Name).To(Equal(credentialsSecret.Name))
			history, err := watchObject(ctx, admin, original, &openbaov1alpha1.OpenBaoClusterList{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(history.stopWatching)

			By("injecting invalid credentials only on the manual source")
			broken := credentialsSecret.DeepCopy()
			Expect(broken.Data["secretAccessKey"]).NotTo(BeEmpty())
			broken.Data["secretAccessKey"] = []byte("invalid-rustfs-key")
			DeferCleanup(func() {
				Expect(editBackupCredentials(ctx, admin, broken, credentialsSecret, nil)).To(Succeed())
			})
			Expect(editBackupCredentials(ctx, admin, credentialsSecret, broken, func() error {
				live := source()
				if err := (backupObservation{cluster: original}).checkSource(live); err != nil {
					return err
				}
				if err := checkScheduledIsolation(ctx, admin, scheduledBackup.cluster, scheduledCredentials, credentialsSecret); err != nil {
					return err
				}
				return step.Permit(journey.BreakCredentials, string(live.UID))
			})).To(Succeed())

			By("triggering a manual backup with invalid credentials")
			failure := triggerObservedBackup(ctx, admin, drCluster, func(live *openbaov1alpha1.OpenBaoCluster, token string) error {
				if err := checkBackupCredentials(ctx, admin, live, broken); err != nil {
					return err
				}
				return step.FailRequest(live, token)
			})
			Expect(failure.requestReconcile(ctx, admin)).To(Succeed())
			failed := waitForBackupJobCreated(ctx, admin, failure)
			Expect(step.SelectFailedJob(failure.cluster, failed)).To(Succeed())

			By("replacing the controller after observing the failed attempt's Job")
			observe := func(ctx context.Context) (bool, error) { return failure.failedJob(ctx, admin, failed, step, history) }
			_, err = restartControllerDeploymentWithGuards(ctx, admin, operatorNamespace, controllerRestartGuards{
				BeforePatch: func(ctx context.Context) error {
					if _, err := observe(ctx); err != nil {
						return err
					}
					return step.Permit(journey.RestartAfterJob, string(failure.cluster.UID))
				},
				AfterReplacement: func(ctx context.Context) error { _, err := observe(ctx); return err },
			})
			Expect(err).NotTo(HaveOccurred())
			By("verifying exactly one failure and the previous successful snapshot")
			Expect(k8swait.PollUntilContextTimeout(ctx, framework.DefaultPollInterval, 10*time.Minute, true, observe)).To(Succeed())

			By("restoring credentials and writing a distinct value for the retry")
			Expect(editBackupCredentials(ctx, admin, broken, credentialsSecret, func() error {
				ready, err := observe(ctx)
				if err != nil {
					return err
				}
				if !ready {
					return fmt.Errorf("failed attempt no longer settled")
				}
				return step.Permit(journey.RestoreCredentials, string(failure.cluster.UID))
			})).To(Succeed())
			step.BeforeValue = writeValue(step, journey.WriteOriginal, "recovered")

			By("verifying a new Job clears the failure and releases the backup lock")
			recoveryTriggerTime := time.Now().UTC()
			updated := upload(step, func(live *openbaov1alpha1.OpenBaoCluster, token string) error {
				if err := history.through(ctx, live, step.ObserveFailure); err != nil {
					return err
				}
				return step.Request(live, token)
			})
			Expect(history.through(ctx, updated, step.ObserveRetry)).To(Succeed())
			Expect(updated.Status.Backup.LastBackupTime.Time.After(recoveryTriggerTime.Add(-2 * time.Minute))).To(BeTrue())
			Expect(updated.Status.OperationLock).To(BeNil())
			step.AfterValue = writeValue(step, journey.WriteDifferent, "after-retry")
		})

		It("retains the restore hold after controller restart while running", Label(
			"e2e-anchor",
			"case:dr-s3-restore-controller-restart",
			"failure-injection",
		), func() {
			step := beginBackupJourney(drCluster, &backups)
			Expect(step.Source().Key).NotTo(BeEmpty())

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

			step.BeforeValue = readValue("after-retry")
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
						Key: step.Source().Key,
					},
					JWTAuthRole: "restore",
					Image:       backupExecutorImage,
					Force:       true,
				},
			}
			recovery := submitObservedRestore(ctx, admin, step, drCluster, restore)
			By("replacing the controller after observing the restore enter Running")
			recovery.awaitRunning(ctx)
			recovery.restartController(ctx, journey.RestartAfterRunning, recovery.checkExecution)
			recovery.awaitHold(ctx)
			By("replacing the controller during the hold and verifying the original claim for one minute")
			recovery.restartController(ctx, journey.RestartWhileHeld, recovery.checkHold)
			Consistently(func() error { return recovery.checkHold(ctx) }, time.Minute, 10*time.Second).Should(Succeed())
			By("authorizing managed voter and read-replica restarts")
			recovery.resume(ctx)
			Expect(restore.Status.Restart.Pods).To(HaveLen(4))
			Expect(restore.Status.Restart.CompletedAt).NotTo(BeNil())
			By("verifying the recovered upload replaced the live value")
			step.AfterValue = readValue("recovered")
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

			// Create cluster with GCS backup configuration.
			// fake-gcs-server is used as a provider compatibility smoke for backup writes only.
			drCluster = &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "gcs-dr-cluster",
					Namespace: tenantNamespace,
				},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					ControllerJWTMode: openbaov1alpha1.ControllerJWTModeTarget,
					Profile:           openbaov1alpha1.ProfileDevelopment,
					Version:           openBaoVersion,
					Image:             openBaoImage,
					Replicas:          1,
					InitContainer: &openbaov1alpha1.InitContainerConfig{
						Enabled: true,
						Image:   configInitImage,
					},
					SelfInit: &openbaov1alpha1.SelfInitConfig{
						Enabled: true,
						OIDC: &openbaov1alpha1.SelfInitOIDCConfig{
							Enabled: true,
						}, // Operator will auto-create backup role
						Requests: e2ehelpers.CreateE2ERequests(tenantNamespace),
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
					Backup: &openbaov1alpha1.BackupSchedule{
						Schedule: manualBackupSchedule(time.Now()),
						Image:    backupExecutorImage,
						Target: openbaov1alpha1.BackupTarget{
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
						},
						Retention: &openbaov1alpha1.BackupRetention{
							MaxCount: 7,
							MaxAge:   "168h",
						},
					},
					DeletionPolicy: openbaov1alpha1.DeletionPolicyDeleteAll,
				},
			}
			Expect(admin.Create(ctx, drCluster)).To(Succeed())

			backupNetworkPolicy := newBackupNetworkPolicy(
				tenantNamespace,
				drCluster.Name,
				fakeGCSNamespace,
				4443,
				"backup",
			)
			Expect(admin.Create(ctx, backupNetworkPolicy)).To(Succeed())

			// Wait for cluster to be ready
			Eventually(func(g Gomega) {
				_ = tenantFW.TriggerReconcile(ctx, drCluster.Name)

				updated := &openbaov1alpha1.OpenBaoCluster{}
				err := admin.Get(ctx, types.NamespacedName{Name: drCluster.Name, Namespace: tenantNamespace}, updated)
				g.Expect(err).NotTo(HaveOccurred())

				g.Expect(updated.Status.Initialized).To(BeTrue())
				g.Expect(updated.Status.SelfInitialized).To(BeTrue())

				available := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionAvailable))
				g.Expect(available).NotTo(BeNil())
				g.Expect(available.Status).To(Equal(metav1.ConditionTrue))
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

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
			observation := triggerObservedBackup(ctx, admin, drCluster, nil)

			By("forcing a reconcile after the manual GCS backup trigger")
			Expect(tenantFW.TriggerReconcile(ctx, drCluster.Name)).To(Succeed())

			By("waiting for a GCS backup job to be created")
			job := waitForBackupJobCreated(ctx, admin, observation)

			By("waiting for the GCS backup job to complete successfully")
			cluster, _ := waitForSuccessfulBackupJob(ctx, admin, observation, job)
			expectGuardedRetention(ctx, admin, cluster, job)
		})
	})

	Context("Azure Backup & Restore with Azurite", func() {
		var (
			tenantNamespace   string
			tenantFW          *framework.Framework
			drCluster         *openbaov1alpha1.OpenBaoCluster
			credentialsSecret *corev1.Secret
			backups           journey.Backups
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

			// Create cluster with Azure backup/restore configuration
			// Using BootstrapJWTAuth to auto-create backup and restore roles
			drCluster = &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "azure-dr-cluster",
					Namespace: tenantNamespace,
				},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					ControllerJWTMode: openbaov1alpha1.ControllerJWTModeTarget,
					Profile:           openbaov1alpha1.ProfileDevelopment,
					Version:           openBaoVersion,
					Image:             openBaoImage,
					Replicas:          1,
					InitContainer: &openbaov1alpha1.InitContainerConfig{
						Enabled: true,
						Image:   configInitImage,
					},
					SelfInit: &openbaov1alpha1.SelfInitConfig{
						Enabled:  true,
						OIDC:     &openbaov1alpha1.SelfInitOIDCConfig{Enabled: true}, // Operator will auto-create backup and restore roles
						Requests: e2ehelpers.CreateE2ERequests(tenantNamespace),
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
					Backup: &openbaov1alpha1.BackupSchedule{
						Schedule: manualBackupSchedule(time.Now()),
						Image:    backupExecutorImage,
						// JWTAuthRole not set - operator will auto-create backup role when OIDC is enabled
						Target: openbaov1alpha1.BackupTarget{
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
						},
						Retention: &openbaov1alpha1.BackupRetention{
							MaxCount: 7,
							MaxAge:   "168h",
						},
					},
					Restore: &openbaov1alpha1.RestoreConfig{
						JWTAuthRole: "restore", // Triggers auto-creation of restore policy/role via bootstrap
					},
					DeletionPolicy: openbaov1alpha1.DeletionPolicyDeleteAll,
				},
			}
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

			// Wait for cluster to be ready
			Eventually(func(g Gomega) {
				_ = tenantFW.TriggerReconcile(ctx, drCluster.Name)

				updated := &openbaov1alpha1.OpenBaoCluster{}
				err := admin.Get(ctx, types.NamespacedName{Name: drCluster.Name, Namespace: tenantNamespace}, updated)
				g.Expect(err).NotTo(HaveOccurred())

				g.Expect(updated.Status.Initialized).To(BeTrue())
				g.Expect(updated.Status.SelfInitialized).To(BeTrue())

				available := meta.FindStatusCondition(updated.Status.Conditions, string(openbaov1alpha1.ConditionAvailable))
				g.Expect(available).NotTo(BeNil())
				g.Expect(available.Status).To(Equal(metav1.ConditionTrue))
			}, framework.DefaultLongWaitTimeout, framework.DefaultPollInterval).Should(Succeed())

			Expect(tenantFW.TriggerReconcile(ctx, drCluster.Name)).To(Succeed())
		})

		It("executes a manual backup to Azure", Label(
			"e2e-anchor",
			"case:dr-azure-provider-backup-smoke",
			"provider-smoke",
		), func() {
			step := beginBackupJourney(drCluster, &backups)
			By("annotating the cluster to trigger a manual Azure backup")
			observation := triggerObservedBackup(ctx, admin, drCluster, step.Request)

			By("forcing a reconcile after the manual Azure backup trigger")
			Expect(observation.requestReconcile(ctx, admin)).To(Succeed())

			By("waiting for an Azure backup job to be created")
			job := waitForBackupJobCreated(ctx, admin, observation)
			By("keeping the Development emulator path independent of Hardened Azure identity selection")
			env := job.Spec.Template.Spec.Containers[0].Env
			Expect(env).NotTo(ContainElement(HaveField("Name", constants.EnvBackupAzureIdentity)))
			Expect(env).NotTo(ContainElement(HaveField("Name", constants.EnvBackupAzureRequireHTTPS)))
			Expect(env).To(ContainElement(corev1.EnvVar{Name: constants.EnvBackupEndpoint, Value: azuriteEndpoint}))

			By("waiting for the Azure backup job to complete successfully")
			cluster, uploaded := waitForSuccessfulBackupJob(ctx, admin, observation, job)
			expectGuardedRetention(ctx, admin, cluster, job)

			By("retaining the observed Azure Job's backup key for restore")
			Expect(step.Uploaded(cluster, uploaded)).To(Succeed())
		})

		It("applies Azure retention in a separate storage workload", Label("e2e-anchor", "case:dr-azure-retention"), func() {
			step := beginBackupJourney(drCluster, &backups)
			By("waiting for the first backup and retention to release the operation lock")
			original := readBackupSource(ctx, admin, drCluster, step.Source())
			By("retaining one snapshot and creating another verified backup")
			policy := original.Spec.Backup.DeepCopy()
			policy.Retention.MaxCount = 1
			before := backupObservation{cluster: original}
			Expect(before.editPolicy(ctx, admin, policy, step.Execution, journey.LimitRetention)).To(Succeed())
			edited := before.afterPolicy(policy)
			observation := triggerObservedBackup(ctx, admin, drCluster, func(live *openbaov1alpha1.OpenBaoCluster, token string) error {
				if err := edited.checkSource(live); err != nil {
					return err
				}
				return step.Request(live, token)
			})
			Expect(observation.requestReconcile(ctx, admin)).To(Succeed())
			backupJob := waitForBackupJobCreated(ctx, admin, observation)
			updated, uploaded := waitForSuccessfulBackupJob(ctx, admin, observation, backupJob)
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
			Expect(step.Uploaded(updated, uploaded)).To(Succeed())
		})

		It("restores from Azure backup using OpenBaoRestore CR", Label(
			"case:backup-restore-restores-from-azure-backup-using-openbaorestore-b3ea354a",
		), func() {
			step := beginBackupJourney(drCluster, &backups)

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
						Key: step.Source().Key,
					},
					JWTAuthRole: "restore",
					Image:       backupExecutorImage,
					Force:       true,
				},
			}

			_, _ = fmt.Fprintf(GinkgoWriter, "Creating OpenBaoRestore CR: %s\n", restore.Name)
			recovery := submitObservedRestore(ctx, admin, step, drCluster, restore)
			recovery.awaitRunning(ctx)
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
