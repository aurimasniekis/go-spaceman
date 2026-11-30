package agenttools

import (
	"encoding/json"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/attachments"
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

func marshalOrEmpty(m map[string]any) (json.RawMessage, error) {
	if m == nil {
		return nil, nil
	}
	return json.Marshal(m)
}
