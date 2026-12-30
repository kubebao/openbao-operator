package bluegreen

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func requiresApproval(c *api.OpenBaoCluster) bool {
	bg, u := c.Status.BlueGreen, c.Spec.Upgrade
	return bg.ManualPromotionRequired || bg.Commitment != nil && u != nil && u.BlueGreen != nil && !u.BlueGreen.AutoPromote
}

func withdrawOffer(bg *api.BlueGreenStatus) {
	if bg != nil && bg.Commitment != nil && bg.Commitment.Promotion != nil && !bg.Commitment.Promotion.Accepted {
		bg.Commitment.Promotion = nil
	}
}

// Include the successful Job UID even when the name and Pods are unchanged.
// Keep it with the decision so a restart can verify the accepted checks after
// the Job expires without running synchronization again.
func promotionBinding(commit *api.BlueGreenCommitment, jobUID types.UID) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q", []string{commit.SyncBinding, commit.HookSpecHash, commit.MinSyncDuration, string(jobUID)}))
	return hex.EncodeToString(sum[:]) + "/" + string(jobUID)
}

// A handled token can mean rejection. Only an accepted decision paired with
// the transition to Promoting permits a new attempt to change membership.
func (m *Manager) decideSyncPromotion(logger logr.Logger, c *api.OpenBaoCluster, binding string, jobUID types.UID) (phaseOutcome, error) {
	bg := c.Status.BlueGreen
	request := upgrade.PendingRequests(c).Promote
	if commit := bg.Commitment; commit != nil {
		if binding == "" || binding != commit.SyncBinding || jobUID == "" {
			return phaseOutcome{}, fmt.Errorf("missing candidate evidence for promotion")
		}
		binding = promotionBinding(commit, jobUID)
	}
	published := upgrade.PublishedPromotion(c, binding)
	approved := !requiresApproval(c)
	if accepted := bg.Commitment; accepted != nil {
		switch {
		case approved:
			accepted.Promotion = &api.BlueGreenPromotion{ID: "auto-" + bg.OperationID, Binding: binding, Accepted: true}
		case published == "":
			accepted.Promotion = &api.BlueGreenPromotion{ID: upgrade.PromotionPrefix + string(uuid.NewUUID()), Binding: binding}
		case request == published:
			accepted.Promotion.Accepted = true
			approved = true
		}
	} else if request != "" && !strings.HasPrefix(request, upgrade.PromotionPrefix) {
		approved = true
	}

	outcome := hold()
	outcome.acknowledgements.Promote = request
	if approved {
		m.emitNormalEvent(c, ReasonBlueGreenPromotionApproved, "Promotion approved for Green revision %s", bg.GreenRevision)
		outcome.kind, outcome.nextPhase = phaseOutcomeAdvance, api.PhasePromoting
		return outcome, nil
	}
	logger.V(1).Info("Waiting for Green promotion", "greenRevision", bg.GreenRevision)
	if published == "" {
		m.emitNormalEvent(c, ReasonBlueGreenHoldEntered, "Blue/green upgrade is waiting for promotion approval for Green revision %s", bg.GreenRevision)
	}
	outcome.observation.AwaitingPromotion = true
	return outcome, nil
}

func checkAcceptedPromotion(bg *api.BlueGreenStatus) error {
	p := bg.Commitment.Promotion
	if p == nil || !p.Accepted || bg.Commitment.SyncBinding == "" {
		return fmt.Errorf("the Green promotion has no accepted decision")
	}
	_, uid, _ := strings.Cut(p.Binding, "/")
	if uid == "" || p.Binding != promotionBinding(bg.Commitment, types.UID(uid)) {
		return fmt.Errorf("the Green promotion does not match the accepted checks")
	}
	if strings.HasPrefix(p.ID, upgrade.PromotionPrefix) && len(p.ID) > len(upgrade.PromotionPrefix) {
		return nil
	}
	if !bg.ManualPromotionRequired && p.ID == "auto-"+bg.OperationID {
		return nil
	}
	return fmt.Errorf("invalid promotion decision for %s", bg.OperationID)
}
