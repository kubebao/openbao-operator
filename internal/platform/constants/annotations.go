package constants

// Annotation keys used by the operator.
const (
	// AnnotationTriggerBackup is the annotation key used to trigger an immediate manual backup.
	AnnotationTriggerBackup = "openbao.org/trigger-backup"
	// AnnotationConfigHash is the annotation key used to track ConfigMap/Secret changes.
	AnnotationConfigHash = "openbao.org/config-hash"
	// AnnotationClusterGeneration records the OpenBaoCluster generation used to render a StatefulSet.
	AnnotationClusterGeneration = "openbao.org/cluster-generation"
	// AnnotationResolvedMainImage records the main image published with the StatefulSet template.
	AnnotationResolvedMainImage = "openbao.org/resolved-main-image"
	// AnnotationVoterPreviousImage records the image of the retained voter
	// revision when the template uses a different image reference.
	AnnotationVoterPreviousImage = "openbao.org/voter-previous-image"
	// AnnotationVoterHandoffGeneration records the requested switch until
	// Workload publishes the rolling template and its cluster generation.
	AnnotationVoterHandoffGeneration = "openbao.org/voter-handoff-generation"
	// AnnotationVoterTemplateVersion records the declared OpenBao version of the published voter template.
	AnnotationVoterTemplateVersion = "openbao.org/voter-template-version"
	// AnnotationVoterTemplateSource identifies the image reference resolved for the steady voter template.
	AnnotationVoterTemplateSource = "openbao.org/voter-template-source"
	// AnnotationVoterRolloutTemplate identifies the rendered template protected by a partition.
	AnnotationVoterRolloutTemplate = "openbao.org/voter-rollout-template"
	// AnnotationVoterDigestSource records the previous image during a legacy digest handoff.
	AnnotationVoterDigestSource = "openbao.org/voter-digest-source"
	// AnnotationVoterPrefixHold identifies a rolling partition acquired for a version prefix edit.
	AnnotationVoterPrefixHold = "openbao.org/voter-prefix-hold"
	// AnnotationVoterRolloutObservation binds a Raft catch-up observation to the current Pods.
	AnnotationVoterRolloutObservation = "openbao.org/voter-rollout-observation"
	// AnnotationVoterTemplateRepair holds an ordinary template correction under OnDelete.
	AnnotationVoterTemplateRepair = "openbao.org/voter-template-repair"
	// AnnotationVoterRetryHold freezes automatic replacement while rolling retry repairs voters.
	AnnotationVoterRetryHold = "openbao.org/voter-retry-hold"
	// AnnotationVoterRetryPartition records whether the partition released a voter before a retry hold.
	AnnotationVoterRetryPartition = "openbao.org/voter-retry-partition"
	// AnnotationSnapshotTransition binds a generation-only Job to the rolling transition that used it.
	AnnotationSnapshotTransition = "openbao.org/snapshot-transition"
	// AnnotationVoterRetryReset records the Pod identities selected for one retry.
	AnnotationVoterRetryReset = "openbao.org/voter-retry-reset"
	// AnnotationMaintenance is the annotation key used to put a cluster into maintenance mode.
	AnnotationMaintenance = "openbao.org/maintenance"
	// AnnotationMaintenanceAllowed is the annotation key used to check if maintenance is allowed.
	AnnotationMaintenanceAllowed = "openbao.org/maintenance-allowed"
	// AnnotationRestartAt is the annotation key used to trigger a rolling restart via Pod template updates.
	AnnotationRestartAt = "openbao.org/restart-at"

	// AnnotationRestoreRevision preserves the Pod template value written by legacy restores.
	AnnotationRestoreRevision = "openbao.org/restore-revision"
	// AnnotationOpenBaoOwnerUID ties retained operator-managed resources to the owning OpenBaoCluster UID.
	AnnotationOpenBaoOwnerUID = "openbao.org/owner-uid"
)

// AnnotationRestoreOrigin binds restricted fresh-target workloads to a restore request.
const AnnotationRestoreOrigin = "openbao.org/restore-origin"

// AnnotationMigrationSourceUID names the openbao.org object an API group
// migration import continues. Admission reserves it for principals granted the
// migrate verb and makes it immutable once set.
const AnnotationMigrationSourceUID = "migration.kubebao.org/source-uid"

// AnnotationRestoreTestSource binds a scheduled restore to the source cluster UID.
const AnnotationRestoreTestSource = "openbao.org/restore-test-source"

// AnnotationRestoreTestAzureSource records the scheduled source namespace,
// name and storage profile alongside the existing source UID.
const AnnotationRestoreTestAzureSource = "openbao.org/restore-test-azure-source"
