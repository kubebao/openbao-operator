package journey

import (
	"encoding/json"
	"errors"
	"os"
	"testing"
)

func TestJourneyCatalog(t *testing.T) {
	data, err := os.ReadFile("../catalog/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var entries []struct{ ID, CaseLabel string }
	if err := json.Unmarshal(data, &entries); err != nil {
		t.Fatal(err)
	}
	inventory := make([]Registration, 0, len(entries))
	for _, entry := range entries {
		if entry.ID != entry.CaseLabel {
			t.Errorf("ID %s disagrees with case label %s", entry.ID, entry.CaseLabel)
		}
		inventory = append(inventory, Registration{ID: entry.ID})
	}
	if _, err := PlanCases(inventory); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d of %d installed cases have contracts", len(contracts(nil)), len(inventory))
}

func withFilteredCases(cases ...Registration) []Registration {
	seen := map[string]bool{}
	for _, c := range cases {
		seen[c.ID] = true
	}
	for _, c := range contracts(nil) {
		if !seen[c.id] {
			cases = append(cases, Registration{ID: c.id})
		}
	}
	return cases
}

func TestJourneyExecution(t *testing.T) {
	registrations := withFilteredCases(Registration{ID: RollingSnapshot, Selected: true}, Registration{ID: "neighbor"})
	for _, reg := range [][]Registration{nil, append(registrations, registrations[0]), append(registrations, Registration{})} {
		if _, err := PlanCases(reg); err == nil {
			t.Errorf("accepted incomplete or duplicate inventory %v", reg)
		}
	}
	p, err := PlanCases(registrations)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.BeginCase("neighbor", "subject"); err == nil {
		t.Fatal("started an unselected case")
	}
	if _, err := p.BeginCase(RollingSnapshot, ""); err == nil {
		t.Fatal("started without a subject")
	}
	for _, tc := range []struct {
		name   string
		bad    Action
		target string
		omit   Action
		gap    bool
	}{
		{name: "complete"},
		{name: "wrong subject", bad: RequestUpgrade, target: "replacement"},
		{name: "undeclared disruption", bad: "restart", target: "subject"},
		{name: "skipped fault repair", omit: RepairPolicy},
		{name: "unobserved effect", gap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, err := p.BeginCase(RollingSnapshot, "subject")
			if err != nil {
				t.Fatal(err)
			}
			if tc.bad != "" && e.Permit(tc.bad, tc.target) == nil {
				t.Fatal("unauthorized action admitted")
			}
			for _, action := range []Action{RequestUpgrade, RepairPolicy, WithdrawUpgrade, RetryUpgrade} {
				if action != tc.omit {
					_ = e.Permit(action, "subject")
				}
			}
			checked := false
			err = e.Finalize(func() error {
				checked = true
				if tc.gap {
					return errors.New("recording gap")
				}
				return nil
			})
			if !checked || (err == nil) != (tc.name == "complete") {
				t.Fatalf("checked %t, verdict %v", checked, err)
			}
		})
	}
}

func TestJourneyMissingResults(t *testing.T) {
	p, err := PlanCases(withFilteredCases(Registration{ID: RollingSnapshot, Selected: true}, Registration{ID: "neighbor"}))
	if err != nil {
		t.Fatal(err)
	}
	filtered, err := PlanCases(withFilteredCases())
	if err != nil {
		t.Fatal(err)
	}
	if filtered.CheckResults([]Result{{ID: RollingSnapshot, Attempts: 1, Passed: true}}) == nil {
		t.Fatal("ignored an executed filtered case")
	}
	receipt := CompletionPrefix + RollingSnapshot
	pass := Result{ID: RollingSnapshot, Passed: true, Attempts: 1, Completions: []string{receipt}}
	if err := p.CheckResults([]Result{pass, {ID: "neighbor", Passed: true, Attempts: 1}}); err != nil {
		t.Fatal(err)
	}
	for name, results := range map[string][]Result{
		"missing": nil, "duplicate": {pass, pass},
		"skipped":      {{ID: RollingSnapshot}},
		"dry run":      {{ID: RollingSnapshot, Passed: true, Completions: []string{receipt}}},
		"retried":      {{ID: RollingSnapshot, Passed: true, Attempts: 2, Completions: []string{receipt}}},
		"no cleanup":   {{ID: RollingSnapshot, Passed: true, Attempts: 1}},
		"other case":   {{ID: RollingSnapshot, Passed: true, Attempts: 1, Completions: []string{CompletionPrefix + "neighbor"}}},
		"two cleanups": {{ID: RollingSnapshot, Passed: true, Attempts: 1, Completions: []string{receipt, receipt}}},
		"unexpected":   {pass, {ID: "neighbor", Passed: true, Attempts: 1, Completions: []string{CompletionPrefix + "neighbor"}}},
	} {
		t.Run(name, func(t *testing.T) {
			if err := p.CheckResults(results); err == nil {
				t.Fatal("unearned credit")
			}
		})
	}
}
