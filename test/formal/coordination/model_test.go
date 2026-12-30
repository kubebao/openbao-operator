// Package coordination checks a bounded design hypothesis for C2. It models
// neither the operator implementation nor the timing of a real installation.
package coordination

type policy uint8

const (
	protected policy = iota
	holdWhileBlocked
	reacquireWhileBlocked
	unsafeHandoff
)

type owner uint8

const (
	free owner = iota
	upgrade
	restore
)

type permission uint8

const (
	allowed permission = iota
	paused
	resumed
)

type sender uint8

const (
	absent sender = iota
	dispatched
	sent
	retired
)

type effect uint8

const (
	none effect = iota
	inFlight
	applied
	confirmed
)

// Each identity occurs once. Acceptance makes the storage restart and an
// independent backup eligible. Both acquire, act and release in one step.
type state struct {
	accepted, storageReady, backupDone bool
	owner                              owner
	permission                         permission
	sender                             sender
	effect                             effect
	restoreRequested, restoreDone      bool
}

func (s state) complete() bool {
	return s.accepted && s.storageReady && s.backupDone && s.sender == retired && s.effect == confirmed &&
		s.restoreRequested && s.restoreDone && s.owner == free
}

type action uint8

const (
	acceptUpgrade action = iota
	runBackup
	restartForResize
	reserveUpgrade
	releaseForResize
	pause
	resume
	dispatchExecutor
	requestRestore
	sendRequest
	retireExecutor
	applyEffect
	confirmEffect
	grantRestore
	finishRestore
	wait
	actionCount
)

func (a action) String() string {
	return [...]string{
		acceptUpgrade: "AcceptUpgrade", runBackup: "RunBackup", restartForResize: "RestartForResize",
		reserveUpgrade: "ReserveUpgrade", releaseForResize: "ReleaseForResize",
		pause: "Pause", resume: "Resume", dispatchExecutor: "DispatchExecutor",
		sendRequest: "SendRequest", retireExecutor: "RetireExecutor",
		applyEffect: "ApplyEffect", confirmEffect: "ConfirmEffect",
		requestRestore: "RequestRestore", grantRestore: "GrantRestore", finishRestore: "FinishRestore",
		wait: "Wait",
	}[a]
}

// step returns a copy. The caller discards the copy when the action is disabled.
func (s state) step(p policy, a action) (state, bool) {
	if a == wait {
		return s, true
	}
	if !s.accepted {
		return state{accepted: true}, a == acceptUpgrade
	}
	if s.complete() {
		return s, false
	}

	var enabled bool
	available := s.owner == free && s.permission != paused
	switch a {
	case runBackup:
		enabled = available && !s.backupDone
		s.backupDone = true
	case restartForResize:
		enabled = available && !s.storageReady
		s.storageReady = true
	case reserveUpgrade:
		early := p == holdWhileBlocked || p == reacquireWhileBlocked
		enabled = available && s.sender == absent && (s.storageReady || early)
		s.owner = upgrade
	case releaseForResize:
		enabled = p == reacquireWhileBlocked && s.owner == upgrade && !s.storageReady
		s.owner = free
	case pause:
		enabled = s.permission == allowed
		s.permission = paused
	case resume:
		enabled = s.permission == paused
		s.permission = resumed
	default:
		return s.execution(p, a)
	}
	return s, enabled
}

// Dispatch is the last permission check. A dispatched executor can still
// send after a pause. Its retirement does not cancel an in-flight request.
func (s state) execution(p policy, a action) (state, bool) {
	var enabled bool
	switch a {
	case dispatchExecutor:
		enabled = s.owner == upgrade && s.storageReady && s.permission != paused && s.sender == absent
		s.sender = dispatched
	case sendRequest:
		enabled = s.sender == dispatched
		s.sender, s.effect = sent, inFlight
	case retireExecutor:
		enabled = s.sender == sent
		s.sender = retired
	case applyEffect:
		enabled = s.effect == inFlight
		s.effect = applied
	case confirmEffect:
		enabled = s.effect == applied
		s.effect = confirmed
	case requestRestore:
		enabled = s.sender != absent && !s.restoreRequested
		s.restoreRequested = true
	case grantRestore:
		resolved := s.sender == retired && s.effect == confirmed
		enabled = s.restoreRequested && s.owner == upgrade && s.permission != paused &&
			(resolved || p == unsafeHandoff)
		s.owner = restore
	case finishRestore:
		enabled = s.owner == restore
		s.owner, s.restoreDone = free, true
	}
	return s, enabled
}
