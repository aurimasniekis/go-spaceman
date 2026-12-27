package inquiries

import "github.com/aurimasniekis/go-spaceman/internal/proto"

// Why an account is blocked for inquiries (BlockAccount).
const (
	// BlockOrgSettings: a run's log shows settings of the account's organisation, or a line about them that is not known.
	BlockOrgSettings = "organisation_settings"
	// BlockNoSettingsCheck: a run that got past its start has no log, or one that does not say whether there are settings.
	BlockNoSettingsCheck = "settings_not_confirmed"
)

// RunEnd is how an inquiry's run ended, as its node reported it.
type RunEnd struct {
	State    string // the run's final state (proto.RunExited, RunFailed or RunLost)
	ExitCode *int
	Error    string // of a run that failed to start; one of the node's fixed texts
	Settings string // the settings check (one of proto.InquirySettings*; "" when none was made)
	Fetched  bool   // the run was given its question (RecordFetch)
}

// Outcome maps the end to what Finish takes, and says why the account must be blocked ("" when it must not). It is the
// rule of ADR-0130, point 5. Only an exited process whose log says that there are no settings completes a run. A usage
// limit or a refused account is not looked at here.
func (e RunEnd) Outcome() (o Outcome, block string) {
	switch e.Settings {
	case proto.InquirySettingsNone:
		if e.State == proto.RunExited {
			return RunCompleted, ""
		}
		return RunDied, "" // whether its process has exited is not known
	case proto.InquirySettingsFetchFailed:
		return RunNotCounted, ""
	case proto.InquirySettingsMissing:
		if e.Fetched || e.State == proto.RunExited && e.ExitCode != nil && *e.ExitCode == 0 {
			return RunNotVerified, BlockNoSettingsCheck
		}
		return RunNotCounted, ""
	case "": // it never started, or its node could not look
		if e.State == proto.RunFailed && e.Error == proto.InquiryNoSource {
			return RunNoSource, ""
		}
		return RunDied, ""
	}
	return RunNotVerified, BlockOrgSettings
}
