package api

import (
	"net/http"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// mayReadOutput reports whether p may read what a run of the kind wrote: its transcript, recording and terminal. It comes
// on top of the operation's own permission. An inquiry run's output holds the answer, also one held for review, so it
// opens only for a signed-in web session that may review held answers (SM-INQ-015): never for an API or root token, an
// agent, an MCP client or Telegram, whatever else they hold.
func (d *Deps) mayReadOutput(p *auth.Principal, spaceID, kind string) bool {
	if kind != proto.KindInquiry {
		return true
	}
	return p.WebSession() && d.Authz != nil && d.Authz.AllowedAll(p.Subjects(), spaceID, authz.InquiryReview)
}

// mayWatchTerminal is what a live terminal stream checks again while it is open.
func (d *Deps) mayWatchTerminal(p *auth.Principal, spaceID, kind string) bool {
	return d.Authz != nil && d.Authz.AllowedAll(p.Subjects(), spaceID, authz.TerminalWatch) && d.mayReadOutput(p, spaceID, kind)
}

func errInquiryOutput() *Problem {
	return newProblem(http.StatusForbidden, apperr.CodeForbidden,
		"the transcript, recording and terminal of an inquiry run open only in the web UI, for a person who may review inquiry answers", nil)
}
