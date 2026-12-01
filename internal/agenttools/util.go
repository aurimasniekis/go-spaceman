package agenttools

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
)

// AttachmentIDs turns the attachment references an agent gave (bare IDs or spaceman://attachment/<id> links) into IDs.
// The services still check existence, the space and the maximum.
func AttachmentIDs(refs []string) []string {
	if len(refs) == 0 {
		return nil
	}
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = strings.TrimPrefix(strings.TrimSpace(r), attachments.URIScheme)
	}
	return out
}

// RunAttachmentIDs is AttachmentIDs for the IDs a run supplies to attach to something of its own. It refuses an ID the run may
// not read (AttachmentHidden: only a response or comment of an action it is unrelated to refers to the file) with the same
// error as an attachment of another space or an unknown one, so the refusal does not confirm the file exists, and a run cannot
// unhide a file by attaching it. Every tool that takes attachment_ids goes through this.
func (r *Registry) RunAttachmentIDs(ctx context.Context, p *fleet.RunPrincipal, refs []string) ([]string, error) {
	ids := AttachmentIDs(refs)
	if r.d.Human == nil {
		return ids, nil
	}
	for _, id := range ids {
		hidden, err := r.d.Human.AttachmentHidden(ctx, p.SpaceID, viewer(p), id)
		if err != nil {
			return nil, err
		}
		if hidden {
			return nil, apperr.New(apperr.CodeInvalid, "attachment %q is not an attachment of this space", id)
		}
	}
	return ids, nil
}

func marshalOrEmpty(m map[string]any) (json.RawMessage, error) {
	if m == nil {
		return nil, nil
	}
	return json.Marshal(m)
}
