package evidence

import "strings"

// ConditionStatus is the status of a Kubernetes condition.
type ConditionStatus string

const (
	// ConditionTrue means the condition holds.
	ConditionTrue ConditionStatus = "True"
	// ConditionFalse means the condition does not hold.
	ConditionFalse ConditionStatus = "False"
	// ConditionUnknown means the producer cannot determine the condition.
	ConditionUnknown ConditionStatus = "Unknown"
)

// Condition excludes provider messages. Reason contains a bounded structured code.
type Condition struct {
	Type               string          `json:"type"`
	Status             ConditionStatus `json:"status"`
	Reason             Text            `json:"reason"`
	ObservedGeneration Integer         `json:"observedGeneration"`
	LastTransitionAt   Timestamp       `json:"lastTransitionAt"`
}

// Validate checks the type, status, and structured fields. The observed generation is never implied.
func (c Condition) Validate() error {
	if !ValidText(c.Type, maxConditionTypeLength) {
		return At("type", ErrInvalidEvidence)
	}
	if err := checkFields(
		fieldCheck{"reason", c.Reason.Validate()},
		fieldCheck{"observedGeneration", c.ObservedGeneration.Validate()},
		fieldCheck{"lastTransitionAt", c.LastTransitionAt.Validate()},
	); err != nil {
		return err
	}
	if c.ObservedGeneration.State == ValueImplied {
		return At("observedGeneration", ErrInvalidEvidence)
	}
	switch c.Status {
	case ConditionTrue, ConditionFalse, ConditionUnknown:
		return nil
	default:
		return At("status", ErrInvalidEvidence)
	}
}

// Acknowledgement compares the condition's observed generation with the resource generation.
func (c Condition) Acknowledgement(generation Integer) GenerationState {
	return compareGenerationFields(generation, c.ObservedGeneration)
}

// Conditions distinguishes uncollected or invalid conditions from an observed empty set.
// Reported entries must have unique types and be sorted by type.
type Conditions struct {
	State  ValueState  `json:"state"`
	Values []Condition `json:"values"`
}

// Validate checks the set's presence contract and that reported conditions are valid, sorted, and unique.
func (c Conditions) Validate() error {
	reported, err := validateSet(c.State, c.Values)
	if !reported {
		return err
	}
	previous := ""
	for i, value := range c.Values {
		if err := value.Validate(); err != nil {
			return At(itemPath("values", i), err)
		}
		if strings.Compare(previous, value.Type) >= 0 {
			return At(itemPath("values", i)+".type", ErrInvalidEvidence)
		}
		previous = value.Type
	}
	return nil
}

// Find returns the reported condition with the given type, or nil.
func (c Conditions) Find(name string) *Condition {
	if c.State != ValueReported {
		return nil
	}
	for _, condition := range c.Values {
		if condition.Type == name {
			return &condition
		}
	}
	return nil
}

// Cluster contains approved facts projected from one OpenBaoCluster read.
// Health, history, process results, and provider messages are not part of this value.
type Cluster struct {
	Voters                  *ActiveVoters   `json:"voters,omitempty"`
	ActiveUpgrade           *UpgradeRecord  `json:"activeUpgrade,omitempty"`
	LastUpgrade             *UpgradeRecord  `json:"lastUpgrade,omitempty"`
	Reference               Reference       `json:"reference"`
	CreatedAt               Timestamp       `json:"createdAt"`
	DeletionTimestamp       Timestamp       `json:"deletionTimestamp"`
	Generation              Integer         `json:"generation"`
	ObservedGeneration      Integer         `json:"observedGeneration"`
	DesiredVersion          Text            `json:"desiredVersion"`
	ObservedVersion         Text            `json:"observedVersion"`
	Phase                   Text            `json:"phase"`
	DesiredReplicas         Integer         `json:"desiredReplicas"`
	ReadyReplicas           Integer         `json:"readyReplicas"`
	Paused                  Boolean         `json:"paused"`
	Conditions              Conditions      `json:"conditions"`
	Backup                  Backup          `json:"backup"`
	Upgrade                 Upgrade         `json:"upgrade"`
	BlueGreen               BlueGreen       `json:"blueGreen"`
	ReadReplicas            ReplicaCounts   `json:"readReplicas"`
	Runtime                 Runtime         `json:"runtime"`
	UpgradeStrategy         Text            `json:"upgradeStrategy"`
	AcceptedUpgradeStrategy Text            `json:"acceptedUpgradeStrategy"`
	Maintenance             Maintenance     `json:"maintenance"`
	RestoreOrigin           Text            `json:"restoreOrigin"`
	RestoreHold             Text            `json:"restoreHold"`
	OperationLock           OperationLock   `json:"operationLock"`
	BreakGlass              BreakGlass      `json:"breakGlass"`
	LegacyRestore           LegacyRestore   `json:"legacyRestore"`
	WorkloadError           ControllerError `json:"workloadError"`
	AdminOpsError           ControllerError `json:"adminOpsError"`
}

// Acknowledgement compares the cluster generation with the status observed generation.
func (c Cluster) Acknowledgement() GenerationState {
	return compareGenerationFields(c.Generation, c.ObservedGeneration)
}

// Validate checks the normalized value, including after serialized replay.
// It does not select an adapter or establish producer freshness.
func (c Cluster) Validate() error {
	if err := checkFields(
		fieldCheck{"reference", c.Reference.Validate()},
		fieldCheck{"createdAt", c.CreatedAt.Validate()},
		fieldCheck{"deletionTimestamp", c.DeletionTimestamp.Validate()},
		fieldCheck{"generation", c.Generation.Validate()},
		fieldCheck{"observedGeneration", c.ObservedGeneration.Validate()},
		fieldCheck{"conditions", c.Conditions.Validate()},
		fieldCheck{"paused", c.Paused.Validate()},
		fieldCheck{"desiredVersion", c.DesiredVersion.Validate()},
		fieldCheck{"observedVersion", c.ObservedVersion.Validate()},
		fieldCheck{"phase", c.Phase.Validate()},
		fieldCheck{"desiredReplicas", validateCount(c.DesiredReplicas)},
		fieldCheck{"readyReplicas", validateReadyCount(c.ReadyReplicas)},
	); err != nil {
		return err
	}
	if c.Reference.Identity.Kind != "OpenBaoCluster" {
		return At("reference.identity.kind", ErrInvalidEvidence)
	}
	if c.Generation.State == ValueImplied {
		return At("generation", ErrInvalidEvidence)
	}
	if c.ObservedGeneration.State == ValueImplied {
		return At("observedGeneration", ErrInvalidEvidence)
	}
	if c.ReadyReplicas.State == ValueImplied &&
		(c.Acknowledgement() != GenerationCurrent || c.DesiredReplicas.State != ValueReported) {
		return At("readyReplicas", ErrInvalidEvidence)
	}
	return checkFields(
		fieldCheck{"publicStatus", c.validatePublicStatus()},
		fieldCheck{"backup", c.Backup.Validate()},
		fieldCheck{"upgrade", c.Upgrade.Validate()},
		fieldCheck{"blueGreen", c.BlueGreen.Validate()},
		fieldCheck{"readReplicas", c.ReadReplicas.Validate()},
		fieldCheck{"maintenance", c.Maintenance.Validate()},
		fieldCheck{"runtime", c.Runtime.Validate()},
		fieldCheck{"upgradeStrategy", validateEnum(c.UpgradeStrategy, "RollingUpdate", "BlueGreen")},
		fieldCheck{"acceptedUpgradeStrategy", validateEnum(c.AcceptedUpgradeStrategy, "RollingUpdate", "BlueGreen")},
		fieldCheck{"restoreOrigin", c.RestoreOrigin.Validate()},
		fieldCheck{"restoreHold", c.RestoreHold.Validate()},
		fieldCheck{"operationLock", c.OperationLock.Validate()},
		fieldCheck{"breakGlass", c.BreakGlass.Validate()},
		fieldCheck{"legacyRestore", c.LegacyRestore.Validate()},
		fieldCheck{"workloadError", c.WorkloadError.Validate()},
		fieldCheck{"adminOpsError", c.AdminOpsError.Validate()},
	)
}
