package app

import (
	"context"

	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/messages"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// waitMessages writes event-wait results as messages (ADR-0123 §6): a system notification from event-wait, at most
// one per wait, and routes an ended instance's unread results to control.
type waitMessages struct{ m *messages.Service }

var waitSender = messages.From{Kind: "system", ID: eventwaits.ResultSender, Label: "Event wait"}

func (w waitMessages) SendResultTx(ctx context.Context, tx *store.Tx, spaceID, toKind, toID, subject, body, dedupKey string) (string, error) {
	id, _, err := w.m.SendSystemTx(ctx, tx, spaceID, messages.SystemMessage{From: waitSender, ToKind: toKind, ToID: toID, Subject: subject, Body: body,
		DedupKey: dedupKey})
	return id, err
}

func (w waitMessages) RouteInstanceToControlTx(ctx context.Context, tx *store.Tx, spaceID, instanceID string) (int, error) {
	return w.m.RouteInstanceToControlTx(ctx, tx, spaceID, instanceID, messages.RouteInstanceEnded)
}
