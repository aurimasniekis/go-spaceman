package dialog

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The managed-settings approval (ADR-0112): Claude Code asks before it applies an organisation's server-managed settings
// that can run code or redirect traffic. With a `claude setup-token` login it asks at every session start (the approval
// is kept for the session only). Two layouts are known, both answered by the same rule:
//
//   - 2.1.323, telemetry only (testdata/claude-2.1.323-managed-settings-telemetry.txt): an intro, "Telemetry
//     destination:", the OTLP endpoint variables, "Only accept if you recognize this as …", "Approving applies: env var
//     ×1 — this redirects …";
//   - 2.1.330, any setting (testdata/claude-2.1.330-managed-settings.txt): an intro, "Settings requiring approval:",
//     each setting (an env var as NAME=VALUE, a command setting such as a marketplace's listedMods), "Only accept if you
//     trust …", "Approving applies: command setting ×1, env var ×1 — …".
//
// The node answers only when every listed setting is one its operator trusts; what the settings are, not the prose
// around them, decides.
const (
	managedTitle = "Managed settings require approval"
	managedYes   = "Yes, I trust these settings"
	managedNo    = "No, exit Claude Code"
)

var (
	// reManagedHeader is the heading of the list of settings the approval is for.
	reManagedHeader = regexp.MustCompile(`^(Settings requiring approval|Telemetry destinations?):$`)
	// reManagedApplies is the summary line below the list: what kinds of settings, and how many ("env var ×1", "command
	// setting ×1, env var ×1"), then a dash and what they can do.
	reManagedApplies = regexp.MustCompile(`^Approving applies: ([^—]+) — \S.*$`)
	// reManagedCount is one count in the summary.
	reManagedCount = regexp.MustCompile(`×(\d+)`)
)

// managedSettings reads a managed-settings approval and returns the settings it lists, each as one line (a setting
// wrapped onto following lines is joined). It returns false for anything that is not exactly that layout: the title,
// at least one line of intro, one list heading, at least one "· " item, prose that holds the "Approving applies:"
// summary and no other list or heading, then nothing but the dialog's options and footer. The summary's counts must add
// up to the number of listed settings, so a setting the summary counts but the list doesn't show is never accepted. A
// second list, a heading it doesn't know or a line after the options makes it unreadable, so it is never answered.
func managedSettings(d Dialog) ([]string, bool) {
	const (
		title = iota
		intro
		items
		after
		options
	)
	state := title
	var (
		list     []string
		hasIntro bool
		counted  = -1 // the summary's total; -1 until it is read
		blank    bool // the previous line was empty
	)
	for _, raw := range d.Lines {
		l := squash(raw)
		if l == "" {
			blank = true
			if state == items && len(list) > 0 {
				state = after
			}
			continue
		}
		prevBlank := blank
		blank = false
		switch state {
		case title:
			if l != managedTitle {
				return nil, false
			}
			state = intro
		case intro:
			if reManagedHeader.MatchString(l) {
				if !hasIntro {
					return nil, false
				}
				state = items
				continue
			}
			if strings.HasPrefix(l, "· ") || strings.HasSuffix(l, ":") || isOptionOrFooter(d, raw) {
				return nil, false
			}
			hasIntro = true
		case items:
			switch {
			case strings.HasPrefix(l, "· "):
				list = append(list, strings.TrimPrefix(l, "· "))
			case len(list) > 0 && !prevBlank:
				list[len(list)-1] += " " + l // a long setting wrapped onto the next line
			default:
				return nil, false
			}
		case after:
			switch {
			case isOptionOrFooter(d, raw):
				if counted < 0 {
					return nil, false
				}
				state = options
			case strings.HasPrefix(l, "· ") || strings.HasSuffix(l, ":"):
				return nil, false
			case strings.HasPrefix(l, "Approving applies:"):
				m := reManagedApplies.FindStringSubmatch(l)
				if m == nil || counted >= 0 {
					return nil, false
				}
				counted = 0
				for _, c := range reManagedCount.FindAllStringSubmatch(m[1], -1) {
					n, err := strconv.Atoi(c[1])
					if err != nil || n < 1 {
						return nil, false
					}
					counted += n
				}
			}
		case options:
			if !isOptionOrFooter(d, raw) {
				return nil, false
			}
		}
	}
	if state != options || len(list) == 0 || counted != len(list) {
		return nil, false
	}
	return list, true
}

// isOptionOrFooter reports whether a dialog line is one of its option lines or its confirm footer.
func isOptionOrFooter(d Dialog, line string) bool {
	if reFooter.MatchString(line) {
		return true
	}
	t := strings.TrimSpace(line)
	if m := reCursor.FindStringSubmatch(line); m != nil {
		t = m[1]
	}
	t = strings.TrimSpace(reNumber.ReplaceAllString(t, ""))
	return slices.Contains(d.Options, t)
}

// compact is a setting without whitespace: a setting wrapped at a space or inside a URL compares equal to its
// configured line.
func compact(s string) string { return strings.Join(strings.Fields(s), "") }

// trustsManagedSettings reports whether every setting a managed-settings approval lists is one of the operator's trusted
// settings. No trusted settings: nothing is trusted.
func (c Context) trustsManagedSettings(d Dialog) bool {
	if len(c.TrustedSettings) == 0 {
		return false
	}
	list, ok := managedSettings(d)
	if !ok {
		return false
	}
	for _, s := range list {
		if !slices.ContainsFunc(c.TrustedSettings, func(t string) bool { return compact(t) == compact(s) }) {
			return false
		}
	}
	return true
}
