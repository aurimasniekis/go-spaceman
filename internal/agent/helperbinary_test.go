package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// ADR-0127: with a helper, a run and its lease guard call back into it and never into the agent's own binary.
func TestLaunchUsesTheHelperBinary(t *testing.T) {
	const helper = "/opt/spaceman/helpers/v1-abc/spaceman-agent"
	a, f := ccAgent(t, t.TempDir(), nil, func(o *Options) { o.Helper = func() (string, error) { return helper, nil } })
	ccLaunch(a, "run_helper")
	spec, harnessArgv := runSpec(t, f, "run_helper")
	if spec.Argv[0] != helper {
		t.Fatalf("the launch shim is %s", spec.Argv[0])
	}
	if i := slices.IndexFunc(harnessArgv, func(s string) bool { return strings.Contains(s, a.o.AgentBinary) }); i >= 0 {
		t.Fatalf("the harness is given the agent's binary: %s", harnessArgv[i])
	}
	guards := 0
	for _, s := range f.Specs {
		if s.Name == GuardName(ccSpace) {
			guards++
			if s.Argv[0] != helper {
				t.Fatalf("the lease guard is %s", s.Argv[0])
			}
		}
	}
	if guards != 1 {
		t.Fatalf("%d lease guards", guards)
	}
}

func TestLaunchRefusedWithoutAHelper(t *testing.T) {
	a, f := ccAgent(t, t.TempDir(), nil, func(o *Options) { o.Helper = func() (string, error) { return "", errors.New("no entry") } })
	ccLaunch(a, "run_nohelper")
	if len(f.Specs) != 0 {
		t.Fatalf("started %v", f.Specs)
	}
	r, err := a.j.getRun(context.Background(), "run_nohelper")
	if err != nil || r.State != proto.RunFailed || r.Error != "find the helper binary: no entry" {
		t.Fatalf("run %s %q %v", r.State, r.Error, err)
	}
}
