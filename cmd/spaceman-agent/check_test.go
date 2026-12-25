package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/agent"
	"github.com/aurimasniekis/go-spaceman/internal/config"
	"github.com/aurimasniekis/go-spaceman/internal/helperbin"
	"github.com/aurimasniekis/go-spaceman/internal/runner/hc"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// nodeEnv is a node's configuration in a temporary directory; its `hc` only records that it was called.
func nodeEnv(t *testing.T, mode config.RunnerMode) (cfg *config.AgentConfig, hcCalled func() bool) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "smck-") // a short path: unix sockets
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	marker, bin := filepath.Join(dir, "called"), filepath.Join(dir, "fake-hc")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ntouch '"+marker+"'\nexit 1\n"), 0o700); err != nil { //nolint:gosec // executable
		t.Fatal(err)
	}
	cfg = config.DefaultAgent()
	cfg.DataDir = dir
	cfg.Central.CredentialFile = filepath.Join(dir, "node.credential")
	cfg.Runner.Mode, cfg.Runner.HCBinary, cfg.Runner.Socket = mode, bin, filepath.Join(dir, "s.sock")
	if err := os.WriteFile(cfg.Central.CredentialFile, []byte("placeholder\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg, func() bool { _, err := os.Stat(marker); return err == nil }
}

// serveCore answers herdr-core's handshake with the given protocol generation until the test ends.
func serveCore(t *testing.T, socket string, generation int) {
	t.Helper()
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				br := bufio.NewReader(conn)
				if _, err := br.ReadBytes('\n'); err != nil {
					return
				}
				fmt.Fprintf(conn, "{\"jsonrpc\":\"2.0\",\"id\":0,\"result\":{\"generation\":%d,\"version\":\"0.0.1\",\"framed\":true,\"core\":{\"id\":\"core1\"}}}\n", generation)
				_, _ = br.ReadByte()
			}()
		}
	}()
}

func holdCore(t *testing.T, cfg *config.AgentConfig, owner string) {
	t.Helper()
	l, err := hc.LockCore(t.Context(), coreOptions(cfg).Home, hc.CoreOwner{Owner: owner, Version: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Release() })
}

// ADR-0127: an external agent waits for the core and is given no way to start one, not at the start and not when the core
// goes away later.
func TestExternalModeNeverStartsACore(t *testing.T) {
	cfg, hcCalled := nodeEnv(t, config.RunnerExternal)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, _, _, err := openCore(ctx, cfg, slog.New(slog.DiscardHandler)); err == nil || ctx.Err() == nil {
		t.Fatalf("an external agent did not wait for the core: %v", err)
	}
	if hcCalled() {
		t.Fatal("an external agent ran hc")
	}
	serveCore(t, cfg.Runner.Socket, hc.Generation)
	c, ro, release, err := openCore(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	defer c.Close()
	if ro.Start != nil {
		t.Fatal("ReconnectOptions.Start must stay unset in external mode")
	}
	if ro.Problem == nil {
		t.Fatal("an external agent must check where the runner host's core runs")
	}
	if owner, err := hc.ReadCoreOwner(coreOptions(cfg).Home); err != nil || owner != nil {
		t.Fatalf("an external agent took the core lock: %+v %v", owner, err)
	}
	if hcCalled() {
		t.Fatal("an external agent ran hc")
	}
}

// An embedded agent owns the core, and refuses to when a runner host does.
func TestEmbeddedModeOwnsTheCore(t *testing.T) {
	cfg, _ := nodeEnv(t, config.RunnerEmbedded)
	serveCore(t, cfg.Runner.Socket, hc.Generation)
	c, ro, release, err := openCore(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if ro.Start == nil || ro.StartAfter != coreStartAfter {
		t.Fatalf("an embedded agent must start its core again: %+v", ro)
	}
	if ro.Problem != nil {
		t.Fatal("an embedded agent's core runs in its own unit: nothing to check")
	}
	if owner, err := hc.ReadCoreOwner(coreOptions(cfg).Home); err != nil || owner == nil || owner.Owner != hc.OwnerAgent {
		t.Fatalf("owner %+v %v", owner, err)
	}
	release()
	holdCore(t, cfg, hc.OwnerRunnerHost)
	if _, _, _, err := openCore(t.Context(), cfg, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), "runner.mode: external") {
		t.Fatalf("err = %v", err)
	}
}

func TestPreflight(t *testing.T) {
	check := func(cfg *config.AgentConfig) (bool, string) {
		var out bytes.Buffer
		ok := preflight(t.Context(), cfg, &out)
		return ok, out.String()
	}
	want := func(t *testing.T, cfg *config.AgentConfig, pass bool, lines ...string) {
		t.Helper()
		ok, out := check(cfg)
		if ok != pass {
			t.Fatalf("passed = %v, want %v:\n%s", ok, pass, out)
		}
		for _, l := range lines {
			if !strings.Contains(out, l) {
				t.Errorf("missing %q in:\n%s", l, out)
			}
		}
		if strings.Contains(out, "placeholder") {
			t.Fatal("the credential was printed")
		}
	}
	t.Run("external", func(t *testing.T) {
		cfg, hcCalled := nodeEnv(t, config.RunnerExternal)
		cfg.Runner.HelpersDir = filepath.Join(cfg.DataDir, "helpers")
		want(t, cfg, false, "FAIL  helper: ", "spaceman-agent install-helper")
		want(t, cfg, false, "ok    credential", "FAIL  runner: runner.mode is external, but no runner host", "FAIL  herdr-core", "ok    journal: none yet")
		serveCore(t, cfg.Runner.Socket, hc.Generation)
		holdCore(t, cfg, hc.OwnerRunnerHost)
		// The journal of a running agent, held open.
		j, err := agent.OpenJournal(t.Context(), filepath.Join(cfg.DataDir, "journal"), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer j.Close()
		find := findHelper
		t.Cleanup(func() { findHelper = find })
		findHelper = func(dir string, b helperbin.Binary) (string, error) { return b.Path(dir), nil }
		want(t, cfg, true, "ok    helper: runs are launched with "+cfg.Runner.HelpersDir, "ok    runner: external, run by runner-host v1", "ok    herdr-core: version 0.0.1", "no migration needed")
		if hcCalled() {
			t.Fatal("the check ran hc")
		}
	})
	t.Run("external on an embedded agent's core", func(t *testing.T) {
		cfg, _ := nodeEnv(t, config.RunnerExternal)
		serveCore(t, cfg.Runner.Socket, hc.Generation)
		holdCore(t, cfg, hc.OwnerAgent)
		want(t, cfg, false, "FAIL  runner: runner.mode is external, but herdr-core belongs to agent v1")
	})
	t.Run("embedded", func(t *testing.T) {
		cfg, hcCalled := nodeEnv(t, config.RunnerEmbedded)
		want(t, cfg, true, "ok    runner: embedded", "ok    helper: not used", "ok    herdr-core: not running")
		if hcCalled() {
			t.Fatal("the check ran hc")
		}
		cfg.Runner.HCBinary = filepath.Join(cfg.DataDir, "missing")
		want(t, cfg, false, "FAIL  herdr-core: not running, and runner.hc_binary")
		holdCore(t, cfg, hc.OwnerRunnerHost)
		want(t, cfg, false, "FAIL  runner: runner.mode is embedded, but runner-host v1")
	})
	t.Run("another protocol generation", func(t *testing.T) {
		cfg, _ := nodeEnv(t, config.RunnerEmbedded)
		serveCore(t, cfg.Runner.Socket, hc.Generation+1)
		want(t, cfg, false, "FAIL  herdr-core: hc hello: unsupported core")
	})
	t.Run("not enrolled", func(t *testing.T) {
		cfg, _ := nodeEnv(t, config.RunnerEmbedded)
		if err := os.Remove(cfg.Central.CredentialFile); err != nil {
			t.Fatal(err)
		}
		want(t, cfg, false, "FAIL  credential", "spaceman-agent enroll")
	})
}

// An interrupted check removes its copy of the journal.
func TestCheckInterruptedRemovesTheJournalCopy(t *testing.T) {
	cfg, _ := nodeEnv(t, config.RunnerEmbedded)
	journal := filepath.Join(cfg.DataDir, "journal")
	j, err := agent.OpenJournal(t.Context(), journal, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	// An exclusive lock keeps the check waiting for the database, its copy's folder already made.
	db, err := sql.Open("sqlite", filepath.Join(journal, store.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, q := range []string{"PRAGMA locking_mode=EXCLUSIVE", "BEGIN EXCLUSIVE", "COMMIT"} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), self, "check") //nolint:gosec // the test binary itself
	cmd.Env = append(os.Environ(), "SM_TEST_AGENT_MAIN=1", "SPACEMAN_AGENT_CONFIG=",
		"SPACEMAN_AGENT_CENTRAL_URL=https://c.example.com", "SPACEMAN_AGENT_DATA_DIR="+cfg.DataDir,
		"SPACEMAN_AGENT_RUNNER_SOCKET="+cfg.Runner.Socket)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	copies := func() []string {
		m, err := filepath.Glob(filepath.Join(journal, "rehearse-*"))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	for deadline := time.Now().Add(20 * time.Second); len(copies()) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("the check made no copy:\n%s", out.String())
		}
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	if left := copies(); len(left) != 0 {
		t.Fatalf("left %v (%v):\n%s", left, err, out.String())
	}
}
