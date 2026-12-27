package inquiries

import (
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// SM-INQ-008, SM-INQ-009: how a run's end and its settings check become an outcome (ADR-0130, point 5).
func TestRunEndOutcome(t *testing.T) {
	zero, one := 0, 1
	for _, tc := range []struct {
		name  string
		end   RunEnd
		want  Outcome
		block string
	}{
		{"no settings", RunEnd{State: proto.RunExited, ExitCode: &zero, Settings: proto.InquirySettingsNone, Fetched: true}, RunCompleted, ""},
		{"no settings, failed exit", RunEnd{State: proto.RunExited, ExitCode: &one, Settings: proto.InquirySettingsNone, Fetched: true}, RunCompleted, ""},
		{"no settings, process lost", RunEnd{State: proto.RunLost, Settings: proto.InquirySettingsNone, Fetched: true}, RunDied, ""},
		{"fetch failed", RunEnd{State: proto.RunExited, ExitCode: &zero, Settings: proto.InquirySettingsFetchFailed, Fetched: true}, RunNotCounted, ""},
		{"applied", RunEnd{State: proto.RunExited, ExitCode: &zero, Settings: proto.InquirySettingsUnexpected, Fetched: true}, RunNotVerified, BlockOrgSettings},
		{"applied, killed early", RunEnd{State: proto.RunLost, Settings: proto.InquirySettingsUnexpected}, RunNotVerified, BlockOrgSettings},
		{"a value of a newer node", RunEnd{State: proto.RunExited, ExitCode: &zero, Settings: "new"}, RunNotVerified, BlockOrgSettings},
		{"no log, normal end", RunEnd{State: proto.RunExited, ExitCode: &zero, Settings: proto.InquirySettingsMissing}, RunNotVerified, BlockNoSettingsCheck},
		{"no log, killed after the question", RunEnd{State: proto.RunExited, ExitCode: &one, Settings: proto.InquirySettingsMissing, Fetched: true}, RunNotVerified, BlockNoSettingsCheck},
		{"no log, lost after the question", RunEnd{State: proto.RunLost, Settings: proto.InquirySettingsMissing, Fetched: true}, RunNotVerified, BlockNoSettingsCheck},
		{"no log, died before the question", RunEnd{State: proto.RunExited, ExitCode: &one, Settings: proto.InquirySettingsMissing}, RunNotCounted, ""},
		{"no log, no exit code", RunEnd{State: proto.RunExited, Settings: proto.InquirySettingsMissing}, RunNotCounted, ""},
		{"never started", RunEnd{State: proto.RunFailed}, RunDied, ""},
		{"no repository", RunEnd{State: proto.RunFailed, Error: proto.InquiryNoSource}, RunNoSource, ""},
		{"not checked", RunEnd{State: proto.RunExited, ExitCode: &zero, Fetched: true}, RunDied, ""},
	} {
		if got, block := tc.end.Outcome(); got != tc.want || block != tc.block {
			t.Errorf("%s: outcome %d, block %q; want %d, %q", tc.name, got, block, tc.want, tc.block)
		}
	}
}
