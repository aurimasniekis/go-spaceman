package obs

import (
	"context"
	"log/slog"
)

// WaitReporter is told when a step that can wait a long time starts; it returns the function that ends the wait. The
// agent sets one on a launch's context so an operator can see what a starting run waits on (the Claude Code channel and
// download, the version cache lock, the role memory lock). stage names come from a fixed set in the code.
type WaitReporter func(stage string, attrs ...slog.Attr) (end func())

type waitKey struct{}

// WithWaitReporter returns ctx with r as its wait reporter.
func WithWaitReporter(ctx context.Context, r WaitReporter) context.Context {
	return context.WithValue(ctx, waitKey{}, r)
}

// Wait reports the start of a wait at stage to ctx's reporter and returns the function that ends it. Without a reporter
// it does nothing.
func Wait(ctx context.Context, stage string, attrs ...slog.Attr) (end func()) {
	if r, ok := ctx.Value(waitKey{}).(WaitReporter); ok && r != nil {
		return r(stage, attrs...)
	}
	return func() {}
}
