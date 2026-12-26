package api

import (
	"context"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
)

// ReadScope is what an own-items read may return (ADR-0117), set by the authorization middleware for operations whose
// rule has an Own permission: everything (Full), or only what one API token of one user filed.
type ReadScope struct {
	Full bool
	// UserID and TokenID name the filer when Full is false; both are set.
	UserID, TokenID string
}

type readScopeKey struct{}

// ReadScopeFrom returns the request's read scope. It fails closed: a request the middleware gave no scope, or an
// own scope without a user or token, is refused, never read in full.
func ReadScopeFrom(ctx context.Context) (ReadScope, error) {
	s, ok := ctx.Value(readScopeKey{}).(ReadScope)
	if !ok || (!s.Full && (s.UserID == "" || s.TokenID == "")) {
		return ReadScope{}, apperr.New(apperr.CodeForbidden, "forbidden")
	}
	return s, nil
}
