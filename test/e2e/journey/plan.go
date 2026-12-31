// Package journey checks the installed cases that have migrated to typed
// evidence. Ginkgo still owns registration, filtering and execution.
package journey

import (
	"errors"
	"fmt"
	"slices"
)

const (
	AzureSmoke      = "dr-azure-provider-backup-smoke"
	AzureRetention  = "dr-azure-retention"
	AzureRestore    = "backup-restore-restores-from-azure-backup-using-openbaorestore-b3ea354a"
	CreateVoters    = "cluster-lifecycle-creates-a-cluster-with-1-replica-9792a98c"
	GrowVoters      = "cluster-lifecycle-scales-up-to-3-replicas-and-9bd63a38"
	ReduceVoters    = "cluster-lifecycle-scales-down-to-1-replica-remains-f03c312f"
	S3Initial       = "dr-s3-restorable-backup"
	S3Restore       = "dr-s3-restore-cr"
	S3Recovered     = "backup-restore-handles-transient-s3-auth-failure-with-10300347"
	S3Interrupted   = "dr-s3-restore-controller-restart"
	ScheduledS3     = "dr-s3-initial-schedule"
	RollingSnapshot = "upgrade-strategies-retries-a-failed-rolling-pre-upgrade-fade7ad8"
)

// Action identifies a privileged change. Permission never substitutes for
// evidence that the change took effect.
type Action string

const (
	RequestBackup       Action = "trigger a manual backup"
	WriteOriginal       Action = "write a value before backup"
	WriteDifferent      Action = "change the value after backup"
	BreakCredentials    Action = "invalidate fixture credentials"
	FailBackup          Action = "request a backup with invalid credentials"
	RestoreCredentials  Action = "repair fixture credentials"
	RestartAfterJob     Action = "replace controller after observing the backup Job"
	RestartAfterRunning Action = "replace controller after observing Running"
	RestartWhileHeld    Action = "replace controller during the recovery hold"
	LimitRetention      Action = "retain one Azure backup"
	SubmitRestore       Action = "submit a restore"
	ResumeRestore       Action = "acknowledge a held restore"
	SetDailyDeadline    Action = "set a new daily deadline"
	AdvanceDeadline     Action = "advance the next deadline"
	WriteMarker         Action = "write pre-resize value"
	IncreaseVoters      Action = "grow to three voters"
	DecreaseVoters      Action = "reduce to one voter"
	RefreshQuorum       Action = "refresh Autopilot"
	WriteSmoke          Action = "write after reduction"
	RequestUpgrade      Action = "request upgrade"
	RepairPolicy        Action = "repair snapshot policy"
	WithdrawUpgrade     Action = "withdraw upgrade"
	RetryUpgrade        Action = "retry upgrade"
)

type contract struct {
	id       string
	source   string // earlier case supplying this operation’s input
	requires []string
	actions  []Action
}

func contracts(selected map[string]bool) []contract {
	// The IPv6 profiles select smoke and restore without the retention edit.
	// Resolve from the entire filter, before validating registration order.
	azureSource := AzureSmoke
	if selected[AzureRetention] {
		azureSource = AzureRetention
	}
	// The first restore takes a new backup after release. When selected,
	// that upload is the last success the failure case must preserve.
	beforeFailure := S3Initial
	if selected[S3Restore] {
		beforeFailure = S3Restore
	}
	return []contract{
		{id: S3Initial, actions: []Action{WriteOriginal, RequestBackup, WriteDifferent}},
		{id: S3Restore, source: S3Initial, actions: []Action{SubmitRestore, ResumeRestore, RequestBackup}},
		{id: S3Recovered, source: beforeFailure, actions: []Action{BreakCredentials, FailBackup, RestartAfterJob, RestoreCredentials, WriteOriginal, RequestBackup, WriteDifferent}},
		{id: S3Interrupted, source: S3Recovered, requires: []string{S3Restore}, actions: []Action{SubmitRestore, RestartAfterRunning, RestartWhileHeld, ResumeRestore}},
		{id: AzureSmoke, actions: []Action{RequestBackup}},
		{id: AzureRetention, source: AzureSmoke, actions: []Action{LimitRetention, RequestBackup}},
		{id: AzureRestore, source: azureSource, actions: []Action{SubmitRestore, ResumeRestore}},
		{id: CreateVoters, actions: []Action{WriteMarker}},
		{id: GrowVoters, requires: []string{CreateVoters}, actions: []Action{IncreaseVoters, RefreshQuorum}},
		{id: ReduceVoters, requires: []string{GrowVoters}, actions: []Action{DecreaseVoters, RefreshQuorum, WriteSmoke}},
		{id: ScheduledS3, actions: []Action{SetDailyDeadline, AdvanceDeadline}},
		{id: RollingSnapshot, actions: []Action{RequestUpgrade, RepairPolicy, WithdrawUpgrade, RetryUpgrade}},
	}
}

// Registration comes from the actual filtered Ginkgo tree. Filtered cases
// remain in the inventory so a missing registration is detectable.
type Registration struct {
	ID       string
	Selected bool
}

type Plan struct {
	selected map[string]contract
	filtered map[string]bool
	// Ordered cases share a worker. Only a completed observation of this
	// cluster can supply the history required by its next case.
	completed map[string]*Execution
}

// PlanCases verifies the ordered history before suite setup. Never silently
// widen a user's filter or substitute a different producer on a rerun.
func PlanCases(cases []Registration) (*Plan, error) {
	selected := make(map[string]bool, len(cases))
	for _, item := range cases {
		if _, ok := selected[item.ID]; item.ID == "" || ok {
			return nil, fmt.Errorf("missing or duplicate registered case %q", item.ID)
		}
		selected[item.ID] = item.Selected
	}
	byID := make(map[string]contract)
	for _, c := range contracts(selected) {
		if c.source != "" {
			c.requires = append(c.requires, c.source)
		}
		if _, ok := byID[c.id]; ok || c.id == "" || len(c.actions) == 0 {
			return nil, fmt.Errorf("invalid or duplicate journey contract %q", c.id)
		}
		byID[c.id] = c
	}
	p := &Plan{selected: make(map[string]contract), filtered: make(map[string]bool), completed: make(map[string]*Execution)}
	for _, item := range cases {
		c, ok := byID[item.ID]
		if !ok {
			continue
		}
		delete(byID, item.ID)
		if !item.Selected {
			p.filtered[item.ID] = true
			continue
		}
		for _, id := range c.requires {
			if _, ok := p.selected[id]; !ok {
				return nil, fmt.Errorf("case %s requires earlier case %s", c.id, id)
			}
		}
		p.selected[c.id] = c
	}
	for id := range byID {
		return nil, fmt.Errorf("journey %s has no registered case", id)
	}
	return p, nil
}

// Execution is local to one invocation. A rejected action stays rejected
// across Eventually retries, even when the caller ignores the error.
type Execution struct {
	plan     *Plan
	contract contract
	uid      string
	attempts map[Action]int
	rejected error
}

func (p *Plan) BeginCase(id, clusterUID string) (*Execution, error) {
	c, ok := p.selected[id]
	if !ok || clusterUID == "" {
		return nil, fmt.Errorf("case %q needs a selected contract and a cluster UID", id)
	}
	for _, producer := range c.requires {
		if prior := p.completed[producer]; prior == nil || prior.uid != clusterUID {
			return nil, fmt.Errorf("case %s needs completed %s on cluster UID %q", id, producer, clusterUID)
		}
	}
	return &Execution{plan: p, contract: c, uid: clusterUID, attempts: make(map[Action]int)}, nil
}

// Permit checks the fresh subject on every write attempt. The caller also
// checks the operation-specific preconditions on the same live read.
func (e *Execution) Permit(action Action, clusterUID string) error {
	if e.rejected != nil {
		return e.rejected
	}
	if clusterUID != e.uid || !slices.Contains(e.contract.actions, action) {
		e.rejected = fmt.Errorf("case %s cannot %s on cluster UID %q", e.contract.id, action, clusterUID)
		return e.rejected
	}
	e.attempts[action]++
	return nil
}

// Finalize runs the domain check even if a step was skipped. It never gives
// credit for an attempted action without evidence of its result.
func (e *Execution) Finalize(check func() error) error {
	problems := []error{e.rejected, check()}
	for _, a := range e.contract.actions {
		if e.attempts[a] == 0 {
			problems = append(problems, fmt.Errorf("missing action %q", a))
		}
	}
	if err := errors.Join(problems...); err != nil {
		return err
	}
	e.plan.completed[e.contract.id] = e
	return nil
}

// A completion travels in the report of the It that produced it. A string
// survives transport from a parallel Ginkgo worker without a type assertion.
const CompletionPrefix = "journey/v1/"

type Result struct {
	ID          string
	Passed      bool
	Attempts    int
	Completions []string
}

// CheckResults is separate from case cleanup. A selected case that skipped
// setup, omitted BeginCase or failed to register cleanup has no valid receipt.
func (p *Plan) CheckResults(results []Result) error {
	seen := make(map[string]bool)
	var problems []error
	for _, r := range results {
		_, selected := p.selected[r.ID]
		unexpected := p.filtered[r.ID] && (r.Passed || r.Attempts > 0)
		if !selected && !unexpected && len(r.Completions) == 0 {
			continue
		}
		if !selected || seen[r.ID] || !r.Passed || r.Attempts != 1 || !slices.Equal(r.Completions, []string{CompletionPrefix + r.ID}) {
			problems = append(problems, fmt.Errorf("case %s needs one successful attempt and its own completion (selected=%t, passed=%t, attempts=%d, completions=%v)", r.ID, selected, r.Passed, r.Attempts, r.Completions))
		}
		seen[r.ID] = true
	}
	for id := range p.selected {
		if !seen[id] {
			problems = append(problems, fmt.Errorf("missing execution of case %s", id))
		}
	}
	return errors.Join(problems...)
}
