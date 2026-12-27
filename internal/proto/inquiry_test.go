package proto

import "testing"

// SM-INQ-009: an older session carries no settings check, and a value this version doesn't know never passes for a good one.
func TestInquirySettingsReport(t *testing.T) {
	r := RunReport{InquirySettings: InquirySettingsNone}
	if got := r.ForMinor(MinorInquiry - 1).InquirySettings; got != "" {
		t.Errorf("below minor %d: %q", MinorInquiry, got)
	}
	if got := r.ForMinor(MinorInquiry).InquirySettings; got != InquirySettingsNone {
		t.Errorf("at minor %d: %q", MinorInquiry, got)
	}
	for v, want := range map[string]string{"": "", InquirySettingsNone: InquirySettingsNone, InquirySettingsFetchFailed: InquirySettingsFetchFailed,
		InquirySettingsMissing: InquirySettingsMissing, InquirySettingsUnexpected: InquirySettingsUnexpected, "None": InquirySettingsUnexpected, "new": InquirySettingsUnexpected} {
		if got := InquirySettings(v); got != want {
			t.Errorf("InquirySettings(%q) = %q, want %q", v, got, want)
		}
	}
}
