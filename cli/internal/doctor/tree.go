package doctor

import (
	"fmt"
	"strconv"
	"strings"

	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/cli/internal/render"
)

// ownershipTree shows UID-confirmed related resources under the selected cluster.
// Placement follows recorded owner UIDs only; names and labels never place a node.
func ownershipTree(snapshot evidence.Snapshot, verbose bool) string {
	related := snapshot.Related
	if related == nil || snapshot.Target.UID == "" {
		return ""
	}
	root := render.Node{Label: "OpenBaoCluster " + ui.Bold(snapshot.Target.Name)}
	if verbose {
		root.Label += "  " + ui.Faint("uid "+snapshot.Target.UID)
	}
	placed := map[string]bool{}
	for _, set := range related.StatefulSets {
		if set.Association.OwnerUID != snapshot.Target.UID {
			continue
		}
		node := render.Node{Label: "StatefulSet " + set.Name + "  " + statefulSetState(set)}
		for _, pod := range related.Pods {
			if pod.Association.OwnerUID == set.UID {
				node.Children = append(node.Children, podNode(pod, verbose))
				placed[pod.UID] = true
			}
		}
		root.Children = append(root.Children, node)
	}
	for _, pod := range related.Pods {
		if !placed[pod.UID] {
			root.Children = append(root.Children, podNode(pod, verbose))
		}
	}
	for _, restore := range related.Restores {
		label := "OpenBaoRestore " + restore.Name + "  " + restoreState(restore)
		if verbose && restore.Association.Basis != "" {
			label += "  " + ui.Faint("via "+restore.Association.Basis)
		}
		root.Children = append(root.Children, render.Node{Label: label})
	}
	addCollectionGaps(&root, snapshot)
	if verbose && len(related.Omissions) > 0 {
		omitted := render.Node{Label: ui.Paint(ui.Unknown, "Unverified candidates") + "  " +
			ui.Faint("matched by label or name; ownership not confirmed")}
		for _, o := range related.Omissions {
			omitted.Children = append(omitted.Children, render.Node{Label: fmt.Sprintf("%s %s  %s", o.Reference.Kind, o.Reference.Name,
				ui.Faint(ui.Humanize(o.Reason)))})
		}
		root.Children = append(root.Children, omitted)
	}
	return render.Tree(root, "  ")
}

func statefulSetState(set evidence.StatefulSet) string {
	parts := []string{}
	switch {
	case set.Deleting:
		parts = append(parts, ui.Paint(ui.Warn, "deleting"))
	case set.Ready != nil && set.Desired != nil:
		tone := ui.Good
		if *set.Ready != *set.Desired {
			tone = ui.Warn
		}
		parts = append(parts, ui.Paint(tone, fmt.Sprintf("%d/%d ready", *set.Ready, *set.Desired)))
	default:
		parts = append(parts, ui.Paint(ui.Unknown, "readiness unknown"))
	}
	if set.Generation != nil && set.ObservedGeneration != nil && *set.Generation != *set.ObservedGeneration {
		parts = append(parts, ui.Paint(ui.Warn, "generation "+strconv.FormatInt(*set.Generation, 10)+" not yet observed"))
	}
	return strings.Join(parts, " · ")
}

func podNode(pod evidence.Pod, verbose bool) render.Node {
	state := []string{}
	if pod.Phase != "" {
		state = append(state, pod.Phase)
	}
	switch {
	case pod.Deleting:
		state = append(state, ui.Paint(ui.Warn, "terminating"))
	case pod.Ready == nil:
		state = append(state, ui.Paint(ui.Unknown, "readiness unknown"))
	case *pod.Ready:
		state = append(state, ui.Paint(ui.Good, "ready"))
	default:
		notReady := "not ready"
		if pod.ReadyReason != "" {
			notReady += " (" + pod.ReadyReason + ")"
		}
		state = append(state, ui.Paint(ui.Warn, notReady))
	}
	node := render.Node{Label: "Pod " + pod.Name + "  " + strings.Join(state, " · ")}
	if verbose {
		for _, c := range pod.Containers {
			node.Children = append(node.Children, render.Node{Label: containerState(c)})
		}
	}
	return node
}

func containerState(c evidence.ContainerState) string {
	parts := []string{}
	switch {
	case c.Ready == nil:
		parts = append(parts, ui.Paint(ui.Unknown, "readiness unknown"))
	case *c.Ready:
		parts = append(parts, ui.Paint(ui.Good, "ready"))
	default:
		parts = append(parts, ui.Paint(ui.Warn, "not ready"))
	}
	if c.RestartCount != nil {
		tone := ui.Neutral
		if *c.RestartCount > 0 {
			tone = ui.Warn
		}
		parts = append(parts, ui.Paint(tone, fmt.Sprintf("%d restarts", *c.RestartCount)))
	}
	if c.WaitingReason != "" {
		parts = append(parts, ui.Paint(ui.Warn, "waiting: "+c.WaitingReason))
	}
	if c.TerminatedReason != "" {
		parts = append(parts, "last terminated: "+c.TerminatedReason)
	}
	kind := "container"
	if c.Kind == "init" {
		kind = "init container"
	}
	return ui.Faint(kind) + " " + c.Name + "  " + strings.Join(parts, " · ")
}

func restoreState(restore evidence.Restore) string {
	phase := restore.Phase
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
	if restore.ExecutionStage != "" && restore.ExecutionStage != phase {
		parts = append(parts, "stage "+restore.ExecutionStage)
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
