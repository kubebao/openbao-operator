package doctor

import (
	"fmt"
	"strings"

	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/cli/internal/render"
	"github.com/kubebao/openbao-operator/client/diagnose"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

// ownershipTree uses the same validated observations as diagnosis. The live
// collector confirms controller UIDs. It never uses names to attach children.
func ownershipTree(snapshot evidence.Snapshot, verbose bool) string {
	if snapshot.Associations == nil || snapshot.Target.UID == "" || snapshot.NormalizedEvidence == nil ||
		len(snapshot.NormalizedEvidence.Clusters) != 1 {
		return ""
	}
	input := snapshot.NormalizedEvidence.Clusters[0]
	root := render.Node{Label: "OpenBaoCluster " + ui.Bold(snapshot.Target.Name)}
	if verbose {
		root.Label += "  " + ui.Faint("uid "+snapshot.Target.UID)
	}
	owners := map[shared.Identity]shared.Association{}
	omitted := render.Node{Label: ui.Paint(ui.Unknown, "Unverified candidates") + "  " + ui.Faint("ownership not confirmed")}
	for _, a := range snapshot.Associations {
		if a.State == shared.AssociationConfirmed {
			owners[a.Subject] = a
		} else if verbose && a.State != shared.AssociationForeign {
			omitted.Children = append(
				omitted.Children,
				render.Node{Label: a.Subject.Kind + " " + a.Subject.Name + "  " + ui.Faint(ui.Humanize(string(a.State)))},
			)
		}
	}
	addWorkloads(&root, input, owners, verbose)
	if input.Restores != nil {
		for _, r := range input.Restores.Observations {
			a, ok := owners[r.Reference.Identity]
			if !ok || a.Target != input.Subject {
				continue
			}
			label := "OpenBaoRestore " + r.Reference.Identity.Name + "  " + restoreState(r)
			if verbose {
				label += "  " + ui.Faint("via "+string(a.Basis))
			}
			root.Children = append(root.Children, render.Node{Label: label})
		}
	}
	addCollectionGaps(&root, snapshot)
	if len(omitted.Children) > 0 {
		root.Children = append(root.Children, omitted)
	}
	return render.Tree(root, "  ")
}

func addWorkloads(root *render.Node, input diagnose.ClusterInput, owners map[shared.Identity]shared.Association, verbose bool) {
	if input.StatefulSets == nil {
		return
	}
	pods := map[shared.Identity][]render.Node{}
	if input.Pods != nil {
		for _, p := range input.Pods.Observations {
			if a, ok := owners[p.Metadata.Reference.Identity]; ok {
				pods[a.Target] = append(pods[a.Target], podNode(p, verbose))
			}
		}
	}
	for _, set := range input.StatefulSets.Observations {
		id := set.Metadata.Reference.Identity
		if a, ok := owners[id]; ok && a.Target == input.Subject {
			root.Children = append(
				root.Children,
				render.Node{Label: "StatefulSet " + id.Name + "  " + statefulSetState(set), Children: pods[id]},
			)
		}
	}
}

func statefulSetState(set shared.StatefulSet) string {
	ready, desired := set.ReadyReplicas.Value, set.DesiredReplicas.Value
	switch {
	case set.Metadata.DeletionTimestamp.State == shared.ValueReported:
		return ui.Paint(ui.Warn, "deleting")
	case set.Acknowledgement() != shared.GenerationCurrent:
		return ui.Paint(ui.Unknown, "generation not confirmed")
	case ready == nil || desired == nil:
		return ui.Paint(ui.Unknown, "readiness unknown")
	}
	tone := ui.Good
	if *ready != *desired {
		tone = ui.Warn
	}
	return ui.Paint(tone, fmt.Sprintf("%d/%d ready", *ready, *desired))
}

func podNode(pod shared.Pod, verbose bool) render.Node {
	state := []string{}
	if phase := pod.Phase.Reported(); phase != "" {
		state = append(state, phase)
	}
	ready := pod.Conditions.Find("Ready")
	switch {
	case pod.Metadata.DeletionTimestamp.State == shared.ValueReported:
		state = append(state, ui.Paint(ui.Warn, "terminating"))
	case ready == nil || ready.Status == shared.ConditionUnknown:
		state = append(state, ui.Paint(ui.Unknown, "readiness unknown"))
	case ready.Status == shared.ConditionTrue:
		state = append(state, ui.Paint(ui.Good, "ready"))
	default:
		label := "not ready"
		if reason := ready.Reason.Reported(); reason != "" {
			label += " (" + reason + ")"
		}
		state = append(state, ui.Paint(ui.Warn, label))
	}
	node := render.Node{Label: "Pod " + pod.Metadata.Reference.Identity.Name + "  " + strings.Join(state, " · ")}
	if verbose {
		for _, list := range []shared.Containers{pod.InitContainers, pod.Containers} {
			for _, c := range list.Values {
				node.Children = append(node.Children, render.Node{Label: containerState(c)})
			}
		}
	}
	return node
}

func containerState(c shared.ContainerStatus) string {
	parts := []string{}
	switch {
	case c.Ready.Value == nil:
		parts = append(parts, ui.Paint(ui.Unknown, "readiness unknown"))
	case *c.Ready.Value:
		parts = append(parts, ui.Paint(ui.Good, "ready"))
	default:
		parts = append(parts, ui.Paint(ui.Warn, "not ready"))
	}
	if c.RestartCount.Value != nil {
		tone := ui.Neutral
		if *c.RestartCount.Value > 0 {
			tone = ui.Warn
		}
		parts = append(parts, ui.Paint(tone, fmt.Sprintf("%d restarts", *c.RestartCount.Value)))
	}
	if reason := c.WaitingReason.Reported(); reason != "" {
		parts = append(parts, ui.Paint(ui.Warn, "waiting: "+reason))
	}
	if reason := c.TerminatedReason.Reported(); reason != "" {
		parts = append(parts, "last terminated: "+reason)
	}
	kind := "container"
	if c.Kind == shared.ContainerInit {
		kind = "init container"
	}
	return ui.Faint(kind) + " " + c.Name + "  " + strings.Join(parts, " · ")
}

func restoreState(restore shared.Restore) string {
	phase := restore.Phase.Reported()
	if phase == "" {
		phase = "phase not reported"
	}
	tone := ui.Neutral
	switch phase {
	case "Completed":
		tone = ui.Good
	case "Failed":
		tone = ui.Bad
	case "Unknown":
		tone = ui.Unknown
	}
	parts := []string{ui.Paint(tone, phase)}
	if stage := restore.Execution.Stage.Reported(); stage != "" && stage != phase {
		parts = append(parts, "stage "+stage)
	}
	return strings.Join(parts, " · ")
}

func addCollectionGaps(root *render.Node, snapshot evidence.Snapshot) {
	for _, step := range snapshot.Collection {
		if step.Action != "list" || step.Outcome == "collected" {
			continue
		}
		label := step.Resource + " · " + render.CollectionOutcome(step.Outcome)
		root.Children = append(root.Children, render.Node{Label: ui.Paint(ui.Unknown, label)})
	}
	if len(root.Children) == 0 && snapshot.ResultCode != "completed" {
		root.Children = append(root.Children, render.Node{Label: ui.Paint(ui.Unknown, "Resource coverage incomplete")})
	}
	if len(root.Children) == 0 {
		root.Children = append(root.Children, render.Node{Label: ui.Faint("no owned StatefulSets, Pods, or restores observed")})
	}
}
