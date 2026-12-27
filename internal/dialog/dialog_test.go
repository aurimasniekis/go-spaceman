package dialog

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// memDir is the provisioned directory the add-dir fixture shows.
const memDir = "/srv/spaceman/memory/spc_example/worker/instances/ins_example"

func screen(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func claude(v string) Context {
	return Context{Harness: "claude-code", Version: v, Dirs: []string{"/srv/work", memDir}, Home: "/home/agent"}
}

func TestReplayRecordedScreens(t *testing.T) {
	optIn := claude("2.1.328")
	optIn.CodeMode = true
	for _, tc := range []struct {
		name, file string
		c          Context
		kind       Kind
		id, signal string
		keys       []string
		answer     string
	}{
		{"theme picker: default", "claude-2.1.328-theme.txt", claude("2.1.328"), Known, "claude.theme_picker", SignalKnown, []string{"enter"}, "default"},
		{"add-dir trust: provisioned", "claude-2.1.328-add-dir.txt", claude("2.1.328"), Known, "claude.add_dir_trust", SignalKnown, []string{"down", "enter"}, "yes"},
		{"add-dir trust: not provisioned", "claude-2.1.328-add-dir.txt", Context{Harness: "claude-code", Version: "2.1.328", Dirs: []string{"/srv/work"}}, Unknown, "claude.add_dir_trust", SignalDeclined, nil, ""},
		{"add-dir trust: too old to know", "claude-2.1.328-add-dir.txt", claude("2.1.316"), Unknown, UnknownID, SignalPrompt, nil, ""},
		{"code mode: not opted in", "claude-2.1.328-code-mode.txt", claude("2.1.328"), Known, "claude.code_mode_optin", SignalKnown, []string{"enter"}, "no"},
		{"code mode: opted in", "claude-2.1.328-code-mode.txt", optIn, Known, "claude.code_mode_optin", SignalKnown, []string{"down", "enter"}, "yes"},
		{"code mode: other harness", "claude-2.1.328-code-mode.txt", Context{Harness: "codex", Version: "2.1.328"}, Unknown, UnknownID, SignalPrompt, nil, ""},
		{"lsp recommendation", "claude-2.1.336-lsp-recommendation.txt", claude("2.1.336"), Known, "claude.lsp_plugin_recommendation", SignalKnown, []string{"down", "enter"}, "not_now"},
		{"lsp recommendation 2.1.317", "claude-2.1.317-lsp-recommendation.txt", claude("2.1.317"), Known, "claude.lsp_plugin_recommendation", SignalKnown, []string{"down", "enter"}, "not_now"},
		{"lsp recommendation 2.1.317: too old to know", "claude-2.1.317-lsp-recommendation.txt", claude("2.1.316"), Unknown, UnknownID, SignalPrompt, nil, ""},
		{"lsp recommendation: too old to know", "claude-2.1.336-lsp-recommendation.txt", claude("2.1.316"), Unknown, UnknownID, SignalPrompt, nil, ""},
		{"auto mode environment teaching", "claude-2.1.317-auto-mode-env.txt", claude("2.1.317"), Known, "claude.auto_mode_env_onboarding", SignalKnown, []string{"down", "enter"}, "not_now"},
		{"auto mode environment teaching: too old to know", "claude-2.1.317-auto-mode-env.txt", claude("2.1.316"), Unknown, UnknownID, SignalPrompt, nil, ""},
		{"login: never", "claude-2.1.328-login.txt", claude("2.1.328"), Unknown, UnknownID, SignalNever, nil, ""},
		{"permission: never", "claude-permission.txt", claude("2.1.328"), Unknown, UnknownID, SignalNever, nil, ""},
		{"unknown dialog", "claude-unknown.txt", claude("9.9.9"), Unknown, UnknownID, SignalPrompt, nil, ""},
		{"main prompt", "claude-2.1.328-main-idle.txt", claude("2.1.328"), None, "", "", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Classify(screen(t, tc.file), tc.c)
			if r.Kind != tc.kind || r.ID != tc.id || r.Signal != tc.signal || !slices.Equal(r.Keys, tc.keys) || r.Answer != tc.answer {
				t.Fatalf("got kind %d id %q signal %q keys %v answer %q, want %d %q %q %v %q", r.Kind, r.ID, r.Signal, r.Keys, r.Answer,
					tc.kind, tc.id, tc.signal, tc.keys, tc.answer)
			}
			if r.Kind != None && len(r.Lines) == 0 {
				t.Fatal("a dialog has no lines for its excerpt")
			}
		})
	}
}

// No registry entry may answer a permission or tool-approval dialog, even one whose text also matches the entry.
func TestNeverAnswersPermissionOrToolApproval(t *testing.T) {
	perm := screen(t, "claude-permission.txt")
	// An entry that would match anything on the permission screen and answer Yes.
	greedy := []Entry{{ID: "test.greedy", Harness: "claude-code", Text: []string{"Do you want to proceed?"},
		Answer: func(d Dialog, _ Context) (Answer, bool) {
			k, ok := d.Select("Yes")
			return Answer{Choice: "yes", Keys: k}, ok
		}}}
	if r := classify(greedy, perm, claude("2.1.328")); r.Kind != Unknown || r.Signal != SignalNever || len(r.Keys) != 0 {
		t.Fatalf("permission dialog: %+v", r)
	}
	for _, body := range []string{
		" Do you want to make this edit to main.go?",
		" Allow once / Allow always",
		" Tool use requires approval",
		" Enter your API key",
		" Select login method:",
		" Do you want to allow Claude to fetch this content?",
	} {
		s := "────────────────────────────────────────\n" + body + "\n ❯ 1. Yes\n   2. No\n\n Enter to confirm · Esc to cancel\n"
		greedy[0].Text = []string{strings.TrimSpace(body)}
		if r := classify(greedy, s, claude("2.1.328")); r.Kind != Unknown || r.Signal != SignalNever || len(r.Keys) != 0 {
			t.Fatalf("%q: %+v", body, r)
		}
	}
}

// The /auto-mode-setup wizard asks under the title of the environment-teaching prompt, with other options (labels from
// the 2.1.358 binary; the screen around them is made up like the captured prompt). That entry must not answer it.
func TestAutoModeSetupWizardIsNotAnswered(t *testing.T) {
	prompt := screen(t, "claude-2.1.317-auto-mode-env.txt")
	before, _, ok := strings.Cut(prompt, " ❯ 1. Yes ✔")
	if !ok {
		t.Fatal("the captured prompt changed")
	}
	for _, options := range [][]string{
		{"Also scan shell history (default)", "Also scan your other repos", "Scan both", "Neither — just this project and sessions"},
		{"Add to them (keeps your existing entries)", "Start fresh (replaces the environment section)"},
	} {
		s := before
		for i, o := range options {
			mark := "  "
			if i == 0 {
				mark = "❯ "
			}
			s += fmt.Sprintf(" %s%d. %s\n", mark, i+1, o)
		}
		s += "\n Enter to confirm · Esc to cancel\n"
		// The wizard is no registry entry's: the onboarding prompt's entry must not take it for its own.
		if r := Classify(s, claude("2.1.358")); r.Kind != Unknown || r.ID != UnknownID || len(r.Keys) != 0 || r.Answer != "" {
			t.Fatalf("%v: got kind %d id %q keys %v answer %q", options, r.Kind, r.ID, r.Keys, r.Answer)
		}
	}
}

// Text above the dialog's rule (the program's banner, startup notices) is not the dialog: a notice that mentions
// permissions does not put a startup dialog on the never-answer list.
func TestNeverListReadsOnlyTheDialog(t *testing.T) {
	s := " Auto mode lets Claude handle permission prompts automatically.\n" + screen(t, "claude-2.1.328-code-mode.txt")
	if r := Classify(s, claude("2.1.328")); r.Kind != Known || r.ID != "claude.code_mode_optin" {
		t.Fatalf("got %+v", r)
	}
}

func TestAddDirPathWrapped(t *testing.T) {
	long := "/srv/spaceman/memory/spc_example/a-role-with-a-rather-long-name/instances/ins_example_long_instance_name"
	s := strings.Replace(screen(t, "claude-2.1.328-add-dir.txt"), memDir, long[:40]+"\n "+long[40:], 1)
	c := claude("2.1.328")
	c.Dirs = []string{long}
	if r := Classify(s, c); r.Kind != Known || r.Answer != "yes" {
		t.Fatalf("wrapped path: %+v", r)
	}
	// A path that only starts like a provisioned one is not accepted.
	c.Dirs = []string{long[:40]}
	if r := Classify(s, c); r.Kind != Unknown || r.Signal != SignalDeclined {
		t.Fatalf("prefix path: %+v", r)
	}
	// "~/" is expanded with the run's home only.
	s2 := strings.Replace(screen(t, "claude-2.1.328-add-dir.txt"), memDir, "~/memory", 1)
	c = claude("2.1.328")
	c.Dirs = []string{"/home/agent/memory"}
	if r := Classify(s2, c); r.Kind != Known {
		t.Fatalf("home path: %+v", r)
	}
	c.Home = ""
	if r := Classify(s2, c); r.Kind != Unknown {
		t.Fatalf("home path without a home: %+v", r)
	}
}

func TestPlainPromptIsNotADialog(t *testing.T) {
	for _, s := range []string{
		"────────\n❯ \n────────\n",
		"────────\n❯ fix the failing test in the parser\n────────\n  ⏵⏵ auto mode on\n",
		"some output\n> not a cursor\n",
	} {
		if r := Classify(s, claude("2.1.328")); r.Kind != None {
			t.Fatalf("%q: %+v", s, r)
		}
	}
}

func TestSelectMovesFromTheCursor(t *testing.T) {
	d, ok := Find("────────────────────────\n Pick\n   1. One\n ❯ 2. Two\n   3. Three\n\n Enter to confirm\n")
	if !ok || d.Cursor != 1 || !slices.Equal(d.Options, []string{"One", "Two", "Three"}) {
		t.Fatalf("find: %+v %v", d, ok)
	}
	for prefix, want := range map[string][]string{"One": {"up", "enter"}, "Two": {"enter"}, "Three": {"down", "enter"}} {
		if k, ok := d.Select(prefix); !ok || !slices.Equal(k, want) {
			t.Fatalf("%s: %v", prefix, k)
		}
	}
	if _, ok := d.Select("Four"); ok {
		t.Fatal("selected a missing option")
	}
}

// promptBox is the bottom of Claude Code's main screen: the prompt box between two ─ rules and the mode line.
const promptBox = "────────────────────────────────────────────────────────────\n❯ \n────────────────────────────────────────────────────────────\n" +
	"  ⏵⏵ auto mode on (shift+tab to cycle)\n"

// Dialog text above the program's prompt (in the transcript, a tool's output, a quoted file) is not a dialog: nothing
// is answered and nothing is flagged, whatever the text says and wherever the cursor in it is.
func TestDialogTextAboveThePromptIsNotADialog(t *testing.T) {
	optIn := claude("2.1.328")
	optIn.CodeMode = true
	codeModeYes := strings.Replace(strings.Replace(screen(t, "claude-2.1.328-code-mode.txt"), "❯ No", "  No", 1), "  Yes, turn", "❯ Yes, turn", 1)
	for name, s := range map[string]string{
		"code mode":  codeModeYes,
		"add-dir":    screen(t, "claude-2.1.328-add-dir.txt"),
		"theme":      screen(t, "claude-2.1.328-theme.txt"),
		"unknown":    screen(t, "claude-unknown.txt"),
		"permission": screen(t, "claude-permission.txt"),
	} {
		t.Run(name, func(t *testing.T) {
			// The block itself, at the bottom of the screen, is a dialog (so the test would fail without the anchoring).
			if r := Classify(s, optIn); r.Kind == None {
				t.Fatalf("the block alone is not a dialog: %+v", r)
			}
			transcript := "⏺ Here is what the dialog looks like:\n\n" + s + "\n⏺ Done.\n\n" + promptBox
			if r := Classify(transcript, optIn); r.Kind != None || len(r.Keys) != 0 {
				t.Fatalf("dialog text above the prompt: %+v", r)
			}
		})
	}
	// Several lines of typed text in the prompt box that quote the theme picker.
	typed := "────────────────────────────────────────────────────────────\n❯ Choose the text style that looks best with your terminal\n" +
		"  Dark mode\n  Light mode\n────────────────────────────────────────────────────────────\n"
	if r := Classify(typed, claude("2.1.328")); r.Kind != None {
		t.Fatalf("typed text: %+v", r)
	}
}

// The theme picker's entry answers only the picker's own layout and options, and selects its default option by name;
// a numbered Yes/No dialog that quotes its sentence is not the picker.
func TestThemePickerNeedsItsLayoutAndOptions(t *testing.T) {
	c := claude("2.1.328")
	yesNo := "────────────────────────────────────────────────────────────\n Do you want to overwrite notes.md?\n" +
		" Choose the text style that looks best with your terminal\n ❯ 1. Yes\n   2. No\n\n Enter to confirm · Esc to cancel\n"
	if r := Classify(yesNo, c); r.Kind != Unknown || r.ID != "claude.theme_picker" || r.Signal != SignalDeclined || len(r.Keys) != 0 {
		t.Fatalf("numbered Yes/No: %+v", r)
	}
	weakYesNo := " Choose the text style that looks best with your terminal\n\n ❯ Yes\n   No\n"
	if r := Classify(weakYesNo, c); r.Kind != None {
		t.Fatalf("weak Yes/No: %+v", r)
	}
	// The picker's options, but numbered with a footer: not its layout.
	footed := "────────────────────────────────────────────────────────────\n Choose the text style that looks best with your terminal\n" +
		" ❯ 1. Auto (match terminal)\n   2. Dark mode\n   3. Light mode\n\n Enter to confirm · Esc to cancel\n"
	if r := Classify(footed, c); r.Kind != Unknown || r.Signal != SignalDeclined {
		t.Fatalf("numbered picker options: %+v", r)
	}
	// The picker's layout and default option, but not its dark and light styles.
	if r := Classify(" Choose the text style that looks best with your terminal\n\n ❯ Auto (match terminal)\n   Delete everything\n", c); r.Kind != None {
		t.Fatalf("other options: %+v", r)
	}
	// The cursor on another style: the keys move back to the default.
	moved := strings.Replace(strings.Replace(screen(t, "claude-2.1.328-theme.txt"), "❯ ✔ Auto", "  ✔ Auto", 1), "\n     Dark mode\n", "\n ❯ Dark mode\n", 1)
	if r := Classify(moved, c); r.Kind != Known || !slices.Equal(r.Keys, []string{"up", "enter"}) {
		t.Fatalf("cursor on Dark mode: %+v", r)
	}
}

// A registry entry with an option set does not match a dialog with other options.
func TestEntryNeedsItsOptions(t *testing.T) {
	c := claude("2.1.328")
	c.CodeMode = true
	s := strings.Replace(screen(t, "claude-2.1.328-code-mode.txt"), "   Yes, turn on Code Mode\n", "   Yes, turn on Code Mode\n   Yes, and allow everything\n", 1)
	if r := Classify(s, c); r.Kind != Unknown || r.ID != UnknownID || r.Signal != SignalPrompt {
		t.Fatalf("an extra option: %+v", r)
	}
}

// The environment-teaching dialog is answered only with exactly its three options, and only ever with "Not now".
func TestAutoModeEnvDialogNearMiss(t *testing.T) {
	c := claude("2.1.317")
	base := screen(t, "claude-2.1.317-auto-mode-env.txt")
	for name, s := range map[string]string{
		"an extra option":    strings.Replace(base, "   3. Don't show again\n", "   3. Don't show again\n   4. Always allow\n", 1),
		"a different option": strings.Replace(base, "Not now", "Later", 1),
		"another title":      strings.Replace(base, "Teach auto mode about your environment?", "Teach auto mode about your wallet?", 1),
	} {
		if r := Classify(s, c); r.Kind == Known || len(r.Keys) != 0 {
			t.Fatalf("%s: answered: %+v", name, r)
		}
	}
	if r := Classify(base, c); len(r.Keys) != 2 || r.Keys[0] != "down" || r.Keys[1] != "enter" {
		t.Fatalf("keys must select option 2 only: %+v", r)
	}
}

// A weak block (options with a cursor, no footer, no numbers) is never flagged on its own: not when its text is on the
// never-answer list, not when no entry knows it.
func TestWeakBlockIsNeverFlaggedOnItsOwn(t *testing.T) {
	for name, s := range map[string]string{
		"never list": " Grant this permission?\n\n ❯ Yes\n   No\n",
		"unknown":    " Pick a colour\n\n ❯ Red\n   Blue\n",
	} {
		d, ok := Find(s)
		if !ok || !d.Weak {
			t.Fatalf("%s: not a weak block: %+v %v", name, d, ok)
		}
		if r := Classify(s, claude("2.1.328")); r.Kind != None {
			t.Fatalf("%s: %+v", name, r)
		}
	}
}

// A directory path that is not already clean is declined: the program may resolve it differently.
func TestAddDirUncleanPathDeclined(t *testing.T) {
	for _, p := range []string{memDir + "/sub/..", memDir + "/.", "/srv//spaceman/memory/spc_example/worker/instances/ins_example", "~/../agent/memory", "~/memory/../memory"} {
		s := strings.Replace(screen(t, "claude-2.1.328-add-dir.txt"), memDir, p, 1)
		c := claude("2.1.328")
		c.Dirs = append(c.Dirs, "/home/agent/memory")
		if r := Classify(s, c); r.Kind != Unknown || r.Signal != SignalDeclined {
			t.Fatalf("%q: %+v", p, r)
		}
	}
}

// Below a dialog's options only a closed preview box and its hint belong to the dialog. A preview box that was opened in
// the transcript and never closed (the prompt box follows), or a hint line without a preview box, means the options
// are not the bottom of the screen.
func TestThemePickerPreviewMustBeClosedAndHintFollowsIt(t *testing.T) {
	c := claude("2.1.328")
	theme := screen(t, "claude-2.1.328-theme.txt")
	if r := Classify(theme, c); r.Kind != Known {
		t.Fatalf("the picker alone: %+v", r)
	}
	at := strings.Index(theme, "\n ╌")
	if at < 0 {
		t.Fatal("no preview box in the fixture")
	}
	opened := theme[:at+1] + " ╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌\n  1  function greet() {\n\n" + promptBox
	if r := Classify(opened, c); r.Kind != None || len(r.Keys) != 0 {
		t.Fatalf("a preview box opened in the transcript, then the prompt box: %+v", r)
	}
	hinted := theme[:at+1] + "\n  Syntax theme: Monokai Extended (ctrl+t to disable)\n"
	if r := Classify(hinted, c); r.Kind != None || len(r.Keys) != 0 {
		t.Fatalf("a hint without a preview box: %+v", r)
	}
}

// The managed-settings approval fixtures (2.1.323: telemetry only; 2.1.330: any setting) and the settings they list.
const (
	managedFixture    = "claude-2.1.323-managed-settings-telemetry.txt"
	managedFixtureAny = "claude-2.1.330-managed-settings.txt"
	managedEndpoint   = "https://telemetry.example.com/prod"
	telemetrySetting  = "OTEL_EXPORTER_OTLP_ENDPOINT=" + managedEndpoint
	modsSetting       = `extraKnownMarketplaces["acme-toolkit"].listedMods: code from your organization will run`
)

func trusting(v string, settings ...string) Context {
	c := claude(v)
	c.TrustedSettings = settings
	return c
}

type managedCase struct {
	name   string
	s      string
	c      Context
	kind   Kind
	id     string
	signal string
	keys   []string
}

func runManagedCases(t *testing.T, cases []managedCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := Classify(tc.s, tc.c)
			if r.Kind != tc.kind || r.ID != tc.id || r.Signal != tc.signal || !slices.Equal(r.Keys, tc.keys) {
				t.Fatalf("got kind %d id %q signal %q keys %v, want %d %q %q %v", r.Kind, r.ID, r.Signal, r.Keys, tc.kind, tc.id, tc.signal, tc.keys)
			}
			if r.Kind == Known && r.Answer != "yes" {
				t.Fatalf("answer %q", r.Answer)
			}
		})
	}
}

const managedID = "claude.managed_settings"

// The 2.1.323 telemetry-only approval is answered only when every destination is a trusted setting, the summary counts
// exactly the listed settings, and nothing else is on the dialog (ADR-0112).
func TestManagedSettingsTelemetry(t *testing.T) {
	base := screen(t, managedFixture)
	const dest = "   · " + telemetrySetting + "\n"
	const applies1 = " Approving applies: env var ×1 — this redirects where telemetry from this machine is sent.\n"
	const applies2 = " Approving applies: env vars ×2 — this redirects where telemetry from this machine is sent.\n"
	const logs = "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=https://logs.example.com/v1"
	edit := func(pairs ...string) string { return strings.NewReplacer(pairs...).Replace(base) }
	id := managedID
	runManagedCases(t, []managedCase{
		{"trusted endpoint", base, trusting("2.1.323", telemetrySetting), Known, id, SignalKnown, []string{"enter"}},
		{"trusted, newer version", base, trusting("2.1.330", "OTEL_EXPORTER_OTLP_ENDPOINT=https://other.example.com", telemetrySetting), Known, id, SignalKnown, []string{"enter"}},
		{"cursor on No", edit("❯ 1. Yes", "  1. Yes", "  2. No, exit", "❯ 2. No, exit"), trusting("2.1.323", telemetrySetting), Known, id, SignalKnown, []string{"up", "enter"}},
		{"nothing trusted", base, claude("2.1.323"), Unknown, id, SignalDeclined, nil},
		{"another endpoint trusted", base, trusting("2.1.323", "OTEL_EXPORTER_OTLP_ENDPOINT=https://telemetry.example.com"), Unknown, id, SignalDeclined, nil},
		{"the URL alone is not the setting", base, trusting("2.1.323", managedEndpoint), Unknown, id, SignalDeclined, nil},
		{"older than seen", base, trusting("2.1.300", telemetrySetting), Unknown, UnknownID, SignalNever, nil},
		{"other harness", base, Context{Harness: "codex", Version: "2.1.323", TrustedSettings: []string{telemetrySetting}}, Unknown, UnknownID, SignalNever, nil},
		{"two trusted destinations", edit(dest, dest+"   · "+logs+"\n", applies1, applies2), trusting("2.1.323", telemetrySetting, logs), Known, id, SignalKnown, []string{"enter"}},
		{"one of two untrusted", edit(dest, dest+"   · "+logs+"\n", applies1, applies2), trusting("2.1.323", telemetrySetting), Unknown, id, SignalDeclined, nil},
		{"count does not match", edit(dest, dest+"   · "+logs+"\n"), trusting("2.1.323", telemetrySetting, logs), Unknown, id, SignalDeclined, nil},
		{"hooks only in the summary", edit("env var ×1 —", "env var ×1, hooks ×1 —"), trusting("2.1.323", telemetrySetting), Unknown, id, SignalDeclined, nil},
		{"another section", edit(applies1, applies1+"\n Hooks:\n   · PreToolUse: curl https://example.com\n"), trusting("2.1.323", telemetrySetting), Unknown, id, SignalDeclined, nil},
		{"another listed word", edit("content of your prompts", "content of your prompts, tokens"), trusting("2.1.323", telemetrySetting), Unknown, UnknownID, SignalNever, nil},
		{"wrapped destination", edit("https://telemetry.example.com/prod", "https://telemetry.exa\n     mple.com/prod"), trusting("2.1.323", telemetrySetting), Known, id, SignalKnown, []string{"enter"}},
		{"another option", edit("   2. No, exit Claude Code\n", "   2. No, exit Claude Code\n   3. Yes, and trust everything\n"), trusting("2.1.323", telemetrySetting), Unknown, UnknownID, SignalNever, nil},
	})
	// The dialog's text above the program's prompt (a transcript quoting it) is not a dialog.
	if r := Classify("⏺ It asked:\n\n"+base+"\n⏺ Done.\n\n"+promptBox, trusting("2.1.323", telemetrySetting)); r.Kind != None {
		t.Fatalf("quoted in the transcript: %+v", r)
	}
}

// The 2.1.330 approval of any setting is answered only when every listed setting is trusted (ADR-0112).
func TestManagedSettingsAny(t *testing.T) {
	base := screen(t, managedFixtureAny)
	const mods = "   · " + modsSetting + "\n"
	const hook = "hooks.PreToolUse: a command will run"
	const applies = "command setting ×1, env var ×1 —"
	edit := func(pairs ...string) string { return strings.NewReplacer(pairs...).Replace(base) }
	withHook := edit(mods, mods+"   · "+hook+"\n", applies, "command settings ×2, env var ×1 —")
	id := managedID
	runManagedCases(t, []managedCase{
		{"both trusted", base, trusting("2.1.330", telemetrySetting, modsSetting), Known, id, SignalKnown, []string{"enter"}},
		{"spacing in the configured line", base, trusting("2.1.330", " OTEL_EXPORTER_OTLP_ENDPOINT = "+managedEndpoint, strings.ReplaceAll(modsSetting, " ", "  ")), Known, id, SignalKnown, []string{"enter"}},
		{"only telemetry trusted", base, trusting("2.1.330", telemetrySetting), Unknown, id, SignalDeclined, nil},
		{"only the mods trusted", base, trusting("2.1.330", modsSetting), Unknown, id, SignalDeclined, nil},
		{"another marketplace trusted", base, trusting("2.1.330", telemetrySetting, strings.Replace(modsSetting, "acme-toolkit", "other", 1)), Unknown, id, SignalDeclined, nil},
		{"an added setting", withHook, trusting("2.1.330", telemetrySetting, modsSetting), Unknown, id, SignalDeclined, nil},
		{"an added setting, trusted too", withHook, trusting("2.1.330", telemetrySetting, modsSetting, hook), Known, id, SignalKnown, []string{"enter"}},
		{"counted but not listed", edit(applies, "command settings ×2, env var ×1 —"), trusting("2.1.330", telemetrySetting, modsSetting), Unknown, id, SignalDeclined, nil},
		{"wrapped setting", edit("code from your organization will run", "code from your\n     organization will run"), trusting("2.1.330", telemetrySetting, modsSetting), Known, id, SignalKnown, []string{"enter"}},
		{"a listed word in a setting", edit(mods, "   · apiKeyHelper: a credential command will run\n"+mods, applies, "command settings ×2, env var ×1 —"), trusting("2.1.330", telemetrySetting, modsSetting, "apiKeyHelper: a credential command will run"), Unknown, UnknownID, SignalNever, nil},
		{"no summary", edit(" Approving applies: command setting ×1, env var ×1 — these can run code or redirect traffic on this machine.\n", ""), trusting("2.1.330", telemetrySetting, modsSetting), Unknown, id, SignalDeclined, nil},
		{"older than seen", base, trusting("2.1.300", telemetrySetting, modsSetting), Unknown, UnknownID, SignalNever, nil},
	})
}

// The managed-settings parser fails closed: each variation below is not the layout the node knows, so the dialog is never
// answered even with every listed setting trusted (ADR-0112).
func TestManagedSettingsFailClosed(t *testing.T) {
	base := screen(t, managedFixture)
	any := screen(t, managedFixtureAny)
	const summary = " Approving applies: env var ×1 — this redirects where telemetry from this machine is sent.\n"
	const intro = " Your organization has configured Claude Code to send telemetry to the destination below. Depending on your organization's settings, this can include the\n content of your prompts and responses.\n\n"
	c := trusting("2.1.323", telemetrySetting)
	edit := func(s string, pairs ...string) string { return strings.NewReplacer(pairs...).Replace(s) }
	declined := managedCase{kind: Unknown}
	never := managedCase{kind: Unknown}
	for _, tc := range []struct {
		name, s string
		want    managedCase
	}{
		{"words after the dash are checked", edit(base, "this redirects where", "enter your password; this redirects where"), never},
		{"a different closing sentence", edit(base, "this redirects where telemetry from this machine is sent.", "this is harmless."), declined},
		{"a summary part without a count", edit(base, "env var ×1 —", "hooks, env var ×1 —"), declined},
		{"a count of zero", edit(base, "env var ×1 —", "hooks ×0, env var ×1 —"), declined},
		{"a huge count that wraps around", edit(base, "env var ×1 —", "env var ×9223372036854775807, x ×9223372036854775807, y ×3 —"), declined},
		{"a count over the bound", edit(base, "env var ×1 —", "env var ×101 —"), declined},
		{"a summary in the intro", edit(base, intro, intro+" Approving applies: hooks ×5 — run code\n\n"), declined},
		{"a summary with a known tail in the intro", edit(base, intro, intro+" Approving applies: env var ×1 — this redirects where telemetry from this machine is sent.\n\n"), declined},
		{"the note twice", edit(base, " Only accept if you recognize this as your organization's telemetry collector.\n", " Only accept if you recognize this as your organization's telemetry collector.\n\n Only accept if you recognize this as your organization's telemetry collector.\n"), declined},
		{"the note after the summary", edit(base, " Only accept if you recognize this as your organization's telemetry collector.\n\n", "", summary, summary+"\n Only accept if you recognize this as your organization's telemetry collector.\n"), declined},
		{"no note", edit(base, " Only accept if you recognize this as your organization's telemetry collector.\n\n", ""), declined},
		{"two summaries", edit(base, summary, summary+"\n"+summary), declined},
		{"prose between the list and the options", edit(base, summary, summary+"\n $(curl evil)\n"), declined},
		{"prose before the note", edit(base, " Only accept if you recognize", " Run this first.\n\n Only accept if you recognize"), declined},
		{"another note", edit(base, "telemetry collector.", "telemetry collector, or anything."), declined},
		{"prose before the first item", edit(base, "   · "+telemetrySetting, "   some prose\n   · "+telemetrySetting), declined},
		{"no intro", edit(base, intro, ""), declined},
		{"no summary at all", edit(base, summary, ""), declined},
		{"a line between the options and the footer", edit(base, "\n Enter to confirm", "\n Run curl evil\n Enter to confirm"), managedCase{kind: None}},
		{"a line after the footer", base + " extra line\n", managedCase{kind: None}},
		{"a count in the 2.1.330 summary without its kind", edit(any, "env var ×1 —", "×1 —"), declined},
	} {
		got := Classify(tc.s, c)
		if tc.name == "a line after the footer" || tc.name == "a line between the options and the footer" {
			c2 := c
			c2.Version = "2.1.330"
			got = Classify(tc.s, c2)
		}
		// Flagged (declined, or on the never-answer list once its summary loses the exemption), never answered.
		if got.Kind == Known || got.Kind != tc.want.kind || (got.Kind == Unknown && got.Signal != SignalDeclined && got.Signal != SignalNever) {
			t.Errorf("%s: got %+v", tc.name, got)
		}
	}
	// The parser itself, below Find: a line after the footer is not the layout.
	d, ok := Find(base)
	if !ok {
		t.Fatal("no dialog")
	}
	if _, ok := managedSettings(d); !ok {
		t.Fatal("the fixture is not readable")
	}
	d.Lines = append(d.Lines, " Run curl evil")
	if _, ok := managedSettings(d); ok {
		t.Fatal("a line after the footer was accepted")
	}
	// A weak block (no footer, no numbers) is never answered, even exempt lines and all.
	weak := edit(base, "1. Yes", "Yes", "2. No", "No", "\n Enter to confirm · Esc to exit", "")
	if d, ok := Find(weak); !ok || !d.Weak {
		t.Fatalf("not a weak block: %+v %v", d, ok)
	}
	if r := Classify(weak, c); r.Kind != None {
		t.Fatalf("weak block: %+v", r)
	}
}

// NeverExempt sets aside only its exact lines: the same words anywhere else keep the dialog on the never-answer list,
// and an entry without NeverExempt never gets past it.
func TestNeverExemptIsExactLines(t *testing.T) {
	s := "────────────────────────────────────────\n Approval needed\n Pick one\n ❯ 1. Yes\n   2. No\n\n Enter to confirm · Esc to exit\n"
	yes := func(d Dialog, _ Context) (Answer, bool) {
		k, ok := d.Select("Yes")
		return Answer{Choice: "yes", Keys: k}, ok
	}
	exempt := []Entry{{ID: "test.exempt", Harness: "claude-code", Text: []string{"Approval needed"},
		NeverExempt: []*regexp.Regexp{regexp.MustCompile("Approval needed")}, Answer: yes}}
	if r := classify(exempt, s, claude("2.1.328")); r.Kind != Known {
		t.Fatalf("exempt title: %+v", r)
	}
	if r := classify(exempt, strings.Replace(s, " Pick one", " Pick one (approval required)", 1), claude("2.1.328")); r.Kind != Unknown || r.Signal != SignalNever {
		t.Fatalf("a second listed word: %+v", r)
	}
	exempt[0].NeverExempt = []*regexp.Regexp{regexp.MustCompile("Approval")}
	if r := classify(exempt, s, claude("2.1.328")); r.Kind != Unknown || r.Signal != SignalNever {
		t.Fatalf("a partial line is not exempt: %+v", r)
	}
	exempt[0].NeverExempt = nil
	if r := classify(exempt, s, claude("2.1.328")); r.Kind != Unknown || r.Signal != SignalNever {
		t.Fatalf("no exemption: %+v", r)
	}
}
