package api

import (
	"os/exec"
	"strings"
	"testing"
)

// The curl command (ADR-0134) is one command with exactly these arguments for a POSIX shell, whatever the address holds.
func TestUploadCurlIsSafeToPaste(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no POSIX shell")
	}
	for _, u := range []string{"https://spaceman.example.com/api/v1/attachment-uploads/upl_1", "https://example.com/it's;echo $(id) `id` \"x\"\\/&|>"} {
		cmd := uploadCurl(u, "Bearer spaceman_up_x")
		out, err := exec.CommandContext(t.Context(), sh, "-c", "curl() { for a in \"$@\"; do printf '%s\\n' \"$a\"; done; }\n"+cmd).CombinedOutput() //nolint:gosec // the command under test
		want := []string{"-sS", "--globoff", "-H", "Authorization: Bearer spaceman_up_x", "-T", uploadURLFilePlaceholder, u}
		if got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n"); err != nil || strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s\nran with %q (%v), want %q", cmd, got, err, want)
		}
	}
}

func TestUploadURLBase(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"": "", "spaceman.example.com": "", "https://spaceman.example.com/": "https://spaceman.example.com",
		"https://example.com/sm": "https://example.com/sm", "http://127.0.0.1:8080": "http://127.0.0.1:8080"} {
		if got, ok := uploadURLBase(in); got != want || ok != (want != "") {
			t.Errorf("%q: %q %v, want %q", in, got, ok, want)
		}
	}
}
