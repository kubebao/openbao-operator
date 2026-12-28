package evidence_test

import (
	"strconv"
	"testing"

	"github.com/kubebao/openbao-operator/client/evidence"
)

func TestObjectStatesRetainNoUnobservedChildFacts(t *testing.T) {
	t.Parallel()
	reason := "Failed"
	states := []evidence.ObjectState{evidence.ObjectUnknown, evidence.ObjectAbsent, evidence.ObjectNull, evidence.ObjectInvalid}
	for _, state := range states {
		value := evidence.ControllerError{
			State:  state,
			Reason: evidence.Text{State: evidence.ValueUnknown},
			At:     evidence.Timestamp{State: evidence.ValueUnknown},
		}
		if value.Validate() != nil {
			t.Fatalf("object state %s rejected", state)
		}
		value.Reason = evidence.Text{State: evidence.ValueReported, Value: &reason}
		if value.Validate() == nil {
			t.Fatalf("unobserved object %s retained a child fact", state)
		}
	}
}

func TestOrdinalSetsValidateCanonicalOrder(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		value evidence.Ordinals
		valid bool
	}{
		{"unknown", evidence.Ordinals{State: evidence.ValueUnknown}, true},
		{"empty", evidence.Ordinals{State: evidence.ValueReported, Values: []int64{}}, true},
		{"ordered", evidence.Ordinals{State: evidence.ValueReported, Values: []int64{0, 2}}, true},
		{"reordered", evidence.Ordinals{State: evidence.ValueReported, Values: []int64{2, 0}}, false},
		{"duplicates", evidence.Ordinals{State: evidence.ValueReported, Values: []int64{2, 2}}, false},
		{"negative", evidence.Ordinals{State: evidence.ValueReported, Values: []int64{-1}}, false},
		{"overflow", evidence.Ordinals{State: evidence.ValueReported, Values: []int64{2147483648}}, false},
		{"null", evidence.Ordinals{State: evidence.ValueReported}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if (tc.value.Validate() == nil) != tc.valid {
				t.Fatal("ordinal evidence changed meaning")
			}
		})
	}
}

func TestRestoreTestResultIsIndependentOfTheActiveTest(t *testing.T) {
	t.Parallel()
	outcome := func(value string) evidence.Text { return evidence.Text{State: evidence.ValueReported, Value: &value} }
	for _, tc := range []struct {
		name string
		last evidence.ObjectState
		text evidence.Text
		want string
	}{
		{"unobserved", evidence.ObjectUnknown, evidence.Text{State: evidence.ValueUnknown}, "unknown"},
		{"malformed", evidence.ObjectInvalid, evidence.Text{State: evidence.ValueUnknown}, "unknown"},
		{"unobserved with outcome", evidence.ObjectUnknown, outcome("Passed"), "unknown"},
		{"malformed with outcome", evidence.ObjectInvalid, outcome("Failed"), "unknown"},
		{"zero state with outcome", "", outcome("Passed"), "unknown"},
		{"omitted", evidence.ObjectAbsent, evidence.Text{State: evidence.ValueUnknown}, "none"},
		{"null", evidence.ObjectNull, evidence.Text{State: evidence.ValueUnknown}, "none"},
		{"passed", evidence.ObjectReported, outcome("Passed"), "passed"},
		{"failed", evidence.ObjectReported, outcome("Failed"), "failed"},
		{"missing outcome", evidence.ObjectReported, evidence.Text{State: evidence.ValueUnknown}, "unknown"},
		{"invalid outcome", evidence.ObjectReported, evidence.Text{State: evidence.ValueInvalid}, "unknown"},
		{"unrecognized outcome", evidence.ObjectReported, outcome("Skipped"), "unknown"},
	} {
		for _, active := range []evidence.ObjectState{evidence.ObjectReported, evidence.ObjectAbsent, evidence.ObjectUnknown} {
			if got := (evidence.RestoreTest{Active: active, Last: tc.last, LastOutcome: tc.text}).Result(); got != tc.want {
				t.Errorf("%s with %s test: %s, want %s", tc.name, active, got, tc.want)
			}
		}
	}
}

func TestPresenceKeepsUnobservedEvidenceUnknown(t *testing.T) {
	t.Parallel()
	for state, want := range map[evidence.ObjectState]string{
		evidence.ObjectReported: "true", evidence.ObjectAbsent: "false", evidence.ObjectNull: "false",
		evidence.ObjectUnknown: "unknown", evidence.ObjectInvalid: "unknown", "": "unknown",
	} {
		got := "unknown"
		if present := state.Present(); present != nil {
			got = strconv.FormatBool(*present)
		}
		if got != want {
			t.Errorf("%q: %s, want %s", state, got, want)
		}
	}
}

func TestAccessorsIgnoreValuesThatWereNotReported(t *testing.T) {
	t.Parallel()
	value := "Ready"
	for _, state := range []evidence.ValueState{evidence.ValueUnknown, evidence.ValueInvalid, evidence.ValueReported} {
		reported := state == evidence.ValueReported
		if got := (evidence.Text{State: state, Value: &value}).Reported(); (got == value) != reported {
			t.Errorf("%s text: %q", state, got)
		}
		conditions := evidence.Conditions{State: state, Values: []evidence.Condition{{Type: "Available"}}}
		if (conditions.Find("Available") != nil) != reported || conditions.Find("Sealed") != nil {
			t.Errorf("%s conditions returned the wrong entry", state)
		}
	}
	if (evidence.Text{State: evidence.ValueReported}).Reported() != "" {
		t.Error("a missing value was reported")
	}
}
