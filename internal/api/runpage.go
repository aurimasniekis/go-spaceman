package api

import (
	"strconv"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
)

type runPage struct {
	Items      []*fleet.Run `json:"items"`
	NextCursor string       `json:"next_cursor,omitempty" doc:"Set while there are older runs: pass it as cursor"`
}

// maxShownRuns bounds the live runs a run cursor may name: far more than the nodes' capacities let be live.
const maxShownRuns = 1000

// A run cursor is a list cursor (EncodeCursor) positioned after (creation time, ID). Its key also names the older live
// runs the first page returned on top, after the time and separated by commas: the later pages leave them out.
func encodeRunCursor(c *fleet.RunCursor) string {
	if c == nil {
		return ""
	}
	return EncodeCursor(strings.Join(append([]string{strconv.FormatInt(c.CreatedAt, 10)}, c.Shown...), ","), c.ID)
}

func decodeRunCursor(s string) (*fleet.RunCursor, error) {
	if s == "" {
		return nil, nil
	}
	k, id, err := DecodeCursor(s)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(k, ",")
	at, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || at <= 0 || len(parts)-1 > maxShownRuns {
		return nil, apperr.New(apperr.CodeInvalid, "invalid cursor")
	}
	return &fleet.RunCursor{CreatedAt: at, ID: id, Shown: parts[1:]}, nil
}
