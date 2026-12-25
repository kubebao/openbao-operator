package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
)

// eventMergeGroup needs a record of its members, because the event names only the preceding group.
const eventMergeGroup = "merge_group"

// mergeGroup describes a queued revision. Base is the event base, which can already contain
// earlier members. Target is the target branch commit before the first member.
type mergeGroup struct {
	Target  string        `json:"target"`
	Base    string        `json:"base"`
	Head    string        `json:"head"`
	Members []groupMember `json:"members"`
}

// groupMember is one pull request. Commit is the revision it adds to the group.
type groupMember struct {
	Number   int      `json:"number"`
	Head     string   `json:"head"`
	Commit   string   `json:"commit"`
	Fork     *bool    `json:"fork"`
	Requests []string `json:"requests"`
}

// testedCommit records what Git stores for a tested commit, or for each commit of a group.
type testedCommit struct {
	Commit  string   `json:"commit"`
	Tree    string   `json:"tree"`
	Parents []string `json:"parents"`
	// Merged is the tree from merging the member head into the preceding commit. A squashed
	// commit has no other link to that head.
	Merged string `json:"merged,omitempty"`
}

func (p *changePlan) recordSource(sha string) error {
	members := []groupMember{{Commit: sha}}
	if p.Group != nil {
		members = p.Group.Members
	}
	for _, member := range members {
		data, err := gitOutput("show", "-s", "--format=%T %P", member.Commit)
		if err != nil {
			return err
		}
		fields := strings.Fields(data)
		if len(fields) == 0 {
			return fmt.Errorf("commit %s has no tree", member.Commit)
		}
		source := testedCommit{Commit: member.Commit, Tree: fields[0], Parents: fields[1:]}
		if p.Group != nil && len(source.Parents) == 1 {
			if source.Merged, err = mergedTree(source.Parents[0], member.Head); err != nil {
				return err
			}
		}
		p.Source = append(p.Source, source)
	}
	return nil
}

func mergedTree(base, head string) (string, error) {
	tree, err := gitOutput("merge-tree", "--write-tree", base, head)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "conflict", nil
	}
	return strings.TrimSpace(tree), err
}

// collectGroup records the cumulative paths and returns the combined CI requests.
func (p *changePlan) collectGroup(path, sha string) (string, error) {
	p.Paths = []string{}
	if err := p.checkMode(); err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read merge group: %w", err)
	}
	group := &mergeGroup{}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(group); err != nil {
		return "", fmt.Errorf("decode merge group: %w", err)
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return "", errors.New("merge group input must contain one JSON object")
	}
	if err := group.validate(p.Base, sha); err != nil {
		return "", err
	}
	p.Group, p.Base, p.Head = group, group.Target, group.Head
	if err := p.addDiff(group.Target, group.Head); err != nil {
		return "", err
	}
	var requests []string
	previous := group.Target
	for _, member := range group.Members {
		// A later member can revert these paths, so the cumulative diff is not enough.
		if err := p.addDiff(previous, member.Commit); err != nil {
			return "", err
		}
		start, err := gitOutput("merge-base", group.Target, member.Head)
		if err != nil {
			return "", fmt.Errorf("find the start of #%d: %w", member.Number, err)
		}
		if err := p.addDiff(strings.TrimSpace(start), member.Head); err != nil {
			return "", err
		}
		p.Fork = p.Fork || *member.Fork
		for _, request := range member.Requests {
			request = strings.ToLower(request)
			if !slices.Contains(requestLabels, request) {
				return "", fmt.Errorf("member #%d: unknown CI request label %q", member.Number, request)
			}
			requests = append(requests, request)
		}
		previous = member.Commit
	}
	p.sortPaths()
	slices.Sort(requests)
	return strings.Join(slices.Compact(requests), ","), nil
}

// planEventGroup records the CI plan of a merge group. The shell matcher drives CI.
func planEventGroup(path, target, sha string, event eventPayload) (changePlan, error) {
	plan := changePlan{Version: planVersion, Mode: committed, Matcher: shellMatcher, Base: target}
	if head, err := commitSHA("HEAD"); err != nil || head != sha {
		return plan, fmt.Errorf("the checkout is at %q, not at the tested commit %q", head, sha)
	}
	requests, err := plan.collectGroup(path, sha)
	if err != nil {
		return plan, err
	}
	if plan.Group.Base != event.MergeGroup.BaseSHA || plan.Group.Head != event.MergeGroup.HeadSHA {
		return plan, errors.New("the recorded group does not match the base and head of the event")
	}
	err = plan.expect(eventMergeGroup, sha, requests, "")
	return plan, err
}

// broaden selects every route and scenario when a path matches no rule, because its impact is unknown.
func (p *changePlan) broaden(requests string) (string, error) {
	if p.Matcher == shellMatcher {
		// The Go matcher has already reported these paths.
		var err error
		if p.Unrouted, err = selectorUnrouted(".", p.Paths); err != nil {
			return "", err
		}
	}
	if len(p.Unrouted) == 0 {
		return requests, nil
	}
	for key := range routeRules {
		p.Routing[key] = routingTrue
	}
	all := append(strings.FieldsFunc(requests, func(r rune) bool { return r == ',' }), "ci:full-e2e")
	slices.Sort(all)
	return strings.Join(slices.Compact(all), ","), nil
}

// validate requires the caller to pin the original target. A branch name can advance past the first
// member and hide its omission.
func (g *mergeGroup) validate(originalTarget, sha string) error {
	if err := requireCommits(originalTarget); err != nil || g.Target != originalTarget {
		return fmt.Errorf("set the base to the full SHA of the original target commit, got %q for target %q",
			originalTarget, g.Target)
	}
	commits := []string{}
	numbers := map[int]bool{}
	for _, member := range g.Members {
		if member.Number <= 0 || numbers[member.Number] || member.Fork == nil || member.Requests == nil {
			return fmt.Errorf("member #%d is repeated or lacks its number, fork status, or requests", member.Number)
		}
		numbers[member.Number] = true
		commits = append(commits, member.Commit)
		if err := requireCommits(member.Head, member.Commit); err != nil {
			return fmt.Errorf("member #%d: %w", member.Number, err)
		}
	}
	if err := requireCommits(g.Target, g.Base, g.Head); err != nil {
		return err
	}
	if g.Head != sha {
		return errors.New("merge group head must be the tested commit")
	}
	history, err := gitOutput("rev-list", "--first-parent", "--reverse", g.Target+".."+g.Head)
	if err != nil {
		return err
	}
	if len(commits) == 0 || !slices.Equal(strings.Fields(history), commits) {
		return errors.New("members must list every commit between the target and the group head in order")
	}
	if parent, err := commitSHA(commits[0] + "^"); err != nil || parent != g.Target {
		return errors.New("the first member must start at the target")
	}
	if g.Base != g.Target && !slices.Contains(commits[:len(commits)-1], g.Base) {
		return errors.New("event base must be the target or an earlier member")
	}
	return nil
}

// requireCommits rejects abbreviated and symbolic revisions, which can move.
func requireCommits(revisions ...string) error {
	for _, revision := range revisions {
		if sha, err := commitSHA(revision); err != nil || sha != revision {
			return fmt.Errorf("expected an available full commit SHA, got %q", revision)
		}
	}
	return nil
}
