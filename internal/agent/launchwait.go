package agent

import (
	"log/slog"
	"sync"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/obs"
)

// Launch wait logging. A launch waits at several points before its run starts: the Claude Code channel and download,
// the version cache's lock, the space's guard, repository and worktree locks, and the role memory lock and rename ack.
// Each wait logs one Info line once it has lasted its threshold (a timer per wait, stopped when the wait ends), naming
// the stage and, for the space's own locks, what holds it; and one more when such a wait ends. A wait that ends sooner
// logs nothing. The Claude Code download is logged when it begins.
var (
	launchWaitAfter        = 30 * time.Second
	launchChannelWaitAfter = 5 * time.Second
)

// Wait stages (a fixed set: they are log values).
const (
	stageGuardLock     = "guard lock"
	stageRepoLock      = "repository lock"
	stageWorktreeLock  = "worktree lock"
	stageMemoryLock    = "role memory lock"
	stageMemoryRename  = "role memory rename"
	stageClaudeChannel = "claude code channel"
	stageClaudeDL      = "claude code download"
)

func waitThreshold(stage string) time.Duration {
	switch stage {
	case stageClaudeDL:
		return 0
	case stageClaudeChannel:
		return launchChannelWaitAfter
	}
	return launchWaitAfter
}

// startWait starts a wait at stage and returns its end. holder, when set, names what holds the lock waited for.
func startWait(log *slog.Logger, stage string, holder func() string, attrs ...slog.Attr) (end func()) {
	start := time.Now()
	var (
		mu           sync.Mutex
		noted, ended bool
	)
	note := func() {
		mu.Lock()
		defer mu.Unlock()
		if ended {
			return
		}
		noted = true
		as := []any{slog.String("stage", stage)}
		for _, at := range attrs {
			as = append(as, at)
		}
		if d := time.Since(start); d >= time.Second {
			as = append(as, slog.Duration("waited", d.Round(time.Second)))
		}
		if holder != nil {
			if h := holder(); h != "" {
				as = append(as, slog.String("held_by", h))
			}
		}
		log.Info("launch waiting", as...)
	}
	after := waitThreshold(stage)
	var t *time.Timer
	if after <= 0 {
		note()
	} else {
		t = time.AfterFunc(after, note)
	}
	return func() {
		if t != nil {
			t.Stop()
		}
		mu.Lock()
		defer mu.Unlock()
		ended = true
		if noted {
			log.Info("launch wait over", slog.String("stage", stage), slog.Duration("waited", time.Since(start).Round(time.Second)))
		}
	}
}

// launchWaits is the wait reporter of a launch's context (obs.Wait): the Claude Code cache and the role memory report
// their waits through it.
func launchWaits(log *slog.Logger) obs.WaitReporter {
	return func(stage string, attrs ...slog.Attr) func() { return startWait(log, stage, nil, attrs...) }
}

// Lock holder keys (setHolder) for the space locks a launch waits on.
func guardKey(spaceID string) string    { return "guard/" + spaceID }
func repoKey(spaceID string) string     { return "repo/" + spaceID }
func worktreeKey(spaceID string) string { return "worktrees/" + spaceID }

// setHolder records what holds the lock key (who), or that nothing does (""). It is set right after the lock is taken
// and cleared right before it is released, so it only ever names the current holder. It is for the wait log only.
func (a *Agent) setHolder(key, who string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if who == "" {
		delete(a.holders, key)
		return
	}
	if a.holders == nil {
		a.holders = map[string]string{}
	}
	a.holders[key] = who
}

func (a *Agent) holderOf(key string) func() string {
	return func() string {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.holders[key]
	}
}

// waitLock runs lock (a blocking acquisition of the lock key) as a launch wait at stage, then records who holds it.
func (a *Agent) waitLock(log *slog.Logger, stage, key, who string, lock func()) {
	end := startWait(log, stage, a.holderOf(key))
	lock()
	end()
	a.setHolder(key, who)
}

// launchWorktreeLock is worktreeLock for a launch: it logs a long wait and records the launch as the holder.
func (a *Agent) launchWorktreeLock(log *slog.Logger, spaceID, runID string) (unlock func()) {
	var u func()
	a.waitLock(log, stageWorktreeLock, worktreeKey(spaceID), "launch of run "+runID, func() { u = a.worktreeLock(spaceID) })
	return func() {
		a.setHolder(worktreeKey(spaceID), "")
		u()
	}
}

// lockHeld takes m and records who holds it, for a holder that does not log its own wait; the result unlocks it.
func (a *Agent) lockHeld(m *sync.Mutex, key, who string) (unlock func()) {
	m.Lock()
	a.setHolder(key, who)
	return func() {
		a.setHolder(key, "")
		m.Unlock()
	}
}
