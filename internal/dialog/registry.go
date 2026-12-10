package dialog

import "regexp"

// CodeModeEnv is the settings env variable that turns Claude Code's experimental Code Mode on: a session started with
// it asks the "Code Mode (experimental)" opt-in question (docs/contracts/harnesses.md).
const CodeModeEnv = "CLAUDE_CODE_EXPERIMENTAL_CODE_MODE"

// themeDefault is the theme picker's default option (2.1.328), the one SpaceMan selects.
const themeDefault = "Auto (match terminal)"

// The options of Claude Code's LSP plugin recommendation, as the dialog shows them (numbers stripped), read from the
// strings of the 2.1.317 and 2.1.336 binaries. "Not now" is worded "No, not now" on 2.1.317 and "Not now" on 2.1.336.
const (
	lspYes       = "Yes, install"
	lspNotNow    = "Not now"
	lspNotNowOld = "No, not now"
	lspNever     = "Never for this plugin"
	lspDisable   = "Disable all LSP recommendations"
)

// Registry is the known dialogs SpaceMan answers (ADR-0102). An entry is added only for a dialog whose screen text was
// seen or read from the harness, with an answer that grants nothing SpaceMan did not already provision. The never-answer
// list (Never) is checked before any entry, so an entry can never answer a permission, tool-approval or login dialog.
var Registry = []Entry{
	{
		// Claude Code's first-run theme picker (a fresh config directory). SpaceMan seeds a theme (ADR-0021), so this is
		// the safety net: it selects the default text style, "Auto (match terminal)". Only the picker's own layout
		// matches: a block of options without footer or numbers (Weak) that offers the dark and light styles. A numbered
		// or footed dialog that quotes the sentence is not the picker.
		ID: "claude.theme_picker", Harness: "claude-code", MinVersion: "2.1.316",
		Text: []string{"Choose the text style that looks best with your terminal"},
		Answer: func(d Dialog, _ Context) (Answer, bool) {
			if !d.Weak || !d.hasOptions(themeDefault, "Dark mode", "Light mode") {
				return Answer{}, false
			}
			keys, ok := d.Select(themeDefault)
			return Answer{Choice: "default", Keys: keys}, ok
		},
	},
	{
		// "Adding a new directory" for a directory passed with --add-dir that is not trusted (from 2.1.326). Accepted
		// only for a directory SpaceMan provisioned for the run (its memory folder): any other path is flagged.
		ID: "claude.add_dir_trust", Harness: "claude-code", MinVersion: "2.1.326",
		Text:    []string{"Adding a new directory:", "This session hasn't worked here before"},
		Options: []string{"No, exit", "Yes, add it"},
		Answer: func(d Dialog, c Context) (Answer, bool) {
			path, ok := d.Between("Adding a new directory:", "This session hasn't worked here before")
			if !ok || !c.provisioned(path) {
				return Answer{}, false
			}
			keys, ok := d.Select("Yes, add it")
			return Answer{Choice: "yes", Keys: keys}, ok
		},
	},
	{
		// The Code Mode opt-in (CLAUDE_CODE_EXPERIMENTAL_CODE_MODE set). Turned on only when the run's own profile set the
		// variable; otherwise the session starts without it.
		ID: "claude.code_mode_optin", Harness: "claude-code", MinVersion: "2.1.325",
		Text:    []string{"Code Mode (experimental)", "start without it"},
		Options: []string{"No, start without it", "Yes, turn on Code Mode"},
		Answer: func(d Dialog, c Context) (Answer, bool) {
			if c.CodeMode {
				keys, ok := d.Select("Yes, turn on Code Mode")
				return Answer{Choice: "yes", Keys: keys}, ok
			}
			keys, ok := d.Select("No, start without it")
			return Answer{Choice: "no", Keys: keys}, ok
		},
	},
	lspEntry(lspNotNowOld),
	lspEntry(lspNotNow),
	{
		// "Teach auto mode about your environment?" (auto mode, after repeated denials; strings of the 2.1.317 binary).
		// A safety net for the .claude.json autoModeEnvSetup.dismissed seed. It answers "Not now", the one choice that
		// starts nothing and stores only a snooze; never "Yes" (it starts the interactive environment-teaching flow, which
		// scans sessions and the repo) or "Don't show again" (it writes the config). Esc also means "Not now". The fixed
		// choice does not depend on screen text, and no never-answer line is exempted.
		ID: "claude.auto_mode_env_onboarding", Harness: "claude-code", MinVersion: "2.1.317",
		Text:    []string{"Teach auto mode about your environment?"},
		Options: []string{"Yes ✔", "Not now", "Don't show again"}, // the default option carries a trailing check mark
		Answer: func(d Dialog, _ Context) (Answer, bool) {
			keys, ok := d.Select("Not now")
			return Answer{Choice: "not_now", Keys: keys}, ok
		},
	},
	{
		// "Managed settings require approval" for an organisation's server-managed settings (ADR-0112, managed.go).
		// Accepted only when every setting it lists is one the node's operator trusts
		// (harness.claude.trusted_managed_settings) and the dialog is exactly a managed-settings approval; otherwise it
		// is flagged. Three of its lines are on the never-answer list ("approval", "Approving"): its title, the list
		// heading and the summary line are exempt in full, and any other listed word on the dialog (in a setting, say)
		// still flags it.
		ID: "claude.managed_settings", Harness: "claude-code", MinVersion: "2.1.323",
		Text:    []string{managedTitle},
		Options: []string{managedYes, managedNo},
		NeverExempt: []*regexp.Regexp{regexp.MustCompile(regexp.QuoteMeta(managedTitle)), reManagedHeader,
			reManagedApplies},
		Answer: func(d Dialog, c Context) (Answer, bool) {
			if !c.trustsManagedSettings(d) {
				return Answer{}, false
			}
			keys, ok := d.Select(managedYes)
			return Answer{Choice: "yes", Keys: keys}, ok
		},
	},
}

// lspEntry is the LSP plugin recommendation entry for one wording of the "not now" option (2.1.317 says "No, not now",
// 2.1.336 "Not now"; the Options check tells the two apart), answered with that option.
func lspEntry(notNow string) Entry {
	return Entry{
		// "LSP plugin recommendation" (a file of a language with an LSP plugin was opened): Claude Code offers to install
		// the plugin, and this is the safety net for the .claude.json lspRecommendationDisabled seed. It answers "not
		// now", the one choice that installs nothing and stores nothing; never "Yes, install" (it installs a plugin),
		// "Never" or "Disable" (they write the config). The fixed choice does not depend on screen text, and no
		// never-answer line is exempted. It classifies the dialog as known mid-session, but dialogCheck still withholds
		// answers while a status is shown, so it may not be answered there.
		ID: "claude.lsp_plugin_recommendation", Harness: "claude-code", MinVersion: "2.1.317",
		Text:    []string{"LSP plugin recommendation"},
		Options: []string{lspYes, notNow, lspNever, lspDisable},
		Answer: func(d Dialog, _ Context) (Answer, bool) {
			keys, ok := d.Select(notNow)
			return Answer{Choice: "not_now", Keys: keys}, ok
		},
	}
}
