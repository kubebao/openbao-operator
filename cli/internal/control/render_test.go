package control

import (
	"bytes"
	"strings"
	"testing"

	"github.com/kubebao/openbao-operator/cli/internal/render"
	"github.com/kubebao/openbao-operator/client/operations"
)

func TestRestartTextPrioritizesRestrictionsAndPendingPartition(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		reason                  operations.AssessmentReason
		state                   operations.AssessmentState
		result, primary, advice string
	}{
		{
			operations.ReasonRestartStrategy, operations.AssessmentBlocked, "observation_blocked",
			"the StatefulSet update strategy", "OnDelete",
		},
		{
			operations.ReasonRestartPartition, operations.AssessmentPending, "wait_incomplete",
			"the rolling update partition", "Do not submit a new restart",
		},
	} {
		report := RestartReport{
			ReadOnly: true, ResultCode: tc.result, ExitCode: 3,
			Assessment: &operations.Assessment{
				State: tc.state, Reasons: []operations.AssessmentReason{operations.ReasonRestartMarker, tc.reason},
			},
		}
		var buffer bytes.Buffer
		if err := WriteRestartText(render.Plain(&buffer), report, TextOptions{}); err != nil {
			t.Fatal(err)
		}
		text := strings.Join(strings.Fields(buffer.String()), " ")
		if !strings.HasPrefix(Reasons(report.Assessment), tc.primary) || !strings.Contains(text, tc.advice) ||
			report.Assessment.Reasons[0] != operations.ReasonRestartMarker {
			t.Fatalf("ranking changed the assessment or obscured the next step: %s", text)
		}
	}
}

func TestRestartGenerationSummaryPreservesConfirmedRestrictions(t *testing.T) {
	t.Parallel()
	a := &operations.Assessment{
		State:   operations.AssessmentInsufficient,
		Reasons: []operations.AssessmentReason{operations.ReasonRestartBlocked, operations.ReasonGeneration},
	}
	if got := Reasons(a); strings.Contains(got, "restriction") || len(a.Reasons) != 2 || a.Reasons[0] != operations.ReasonRestartBlocked {
		t.Fatalf("misreported unconfirmed acknowledgement or changed evidence: %q %+v", got, a)
	}
	a.State = operations.AssessmentBlocked
	if got := Reasons(a); !strings.HasPrefix(got, "a restriction blocks the restart") {
		t.Fatalf("lost confirmed restriction: %q", got)
	}
}
