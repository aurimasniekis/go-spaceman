package proto

import (
	"errors"
	"regexp"
)

// Agent attachment uploads (ADR-0109). A run's spaceman_attachment_upload is served by the node's MCP bridge: the node
// agent reads the file from the run's own folders and streams it to central in attachment.stage chunks, each answered
// by an attachment.stage_ack before the next is sent. Central authenticates the run on every chunk and writes the
// bytes into its content-addressed blob store; nothing is an attachment yet. The node then makes the ordinary tool call
// (ToolAttachmentUpload with the stage's ID), and central records the staged content as an attachment of the run's
// space, through the same authorization, approval gate, quota and audit as every other tool call.

// MinorAttachmentUpload is the first minor version that carries attachment.stage and attachment.stage_ack.
const MinorAttachmentUpload = 17

// Message types of agent attachment uploads.
const (
	TypeAttachmentStage    = "attachment.stage"     // node → central, minor ≥ 17: part of a file a run uploads
	TypeAttachmentStageAck = "attachment.stage_ack" // central → node, minor ≥ 17: the answer to one attachment.stage
)

// ToolAttachmentUpload is the agent tool that uploads a file the run produced. The node's MCP bridge serves it (it reads
// the file and stages it), then forwards the call to central with Stage set; central records the attachment.
const ToolAttachmentUpload = "spaceman_attachment_upload"

// AttachmentStage is one part of a file a run uploads (node → central). Offset is where Data starts and must be what
// central has received so far; Size is the whole file's size on every part; the last part has Final set and the
// file's SHA-256 (hex). Data is at most AttachmentChunkBytes.
type AttachmentStage struct {
	StageID  string `json:"stage_id"`
	RunID    string `json:"run_id"`
	RunToken string `json:"run_token"`
	Offset   int64  `json:"offset"`
	Size     int64  `json:"size"`
	Data     []byte `json:"data"`
	Final    bool   `json:"final,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
}

// AttachmentStageAck answers one AttachmentStage: Next is how many bytes central holds, Done that the whole file was
// received and checked. Error (with an apperr Code) ends the upload; the node does not retry it.
type AttachmentStageAck struct {
	StageID string `json:"stage_id"`
	Next    int64  `json:"next"`
	Done    bool   `json:"done,omitempty"`
	Error   string `json:"error,omitempty"`
	Code    string `json:"code,omitempty"`
}

var (
	reStageID = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)
	reSHA256  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ValidStageID reports whether id can name an upload stage.
func ValidStageID(id string) bool { return reStageID.MatchString(id) }

// Validate checks the part's shape (not its credential or content).
func (s AttachmentStage) Validate() error {
	switch {
	case !ValidStageID(s.StageID):
		return errors.New("invalid stage_id")
	case s.RunID == "" || s.RunToken == "":
		return errors.New("run_id and run_token are required")
	case s.Offset < 0 || s.Size < 0 || s.Offset+int64(len(s.Data)) > s.Size:
		return errors.New("offset, size and data do not fit")
	case len(s.Data) > AttachmentChunkBytes:
		return errors.New("data is larger than one chunk")
	case s.Final && !reSHA256.MatchString(s.SHA256):
		return errors.New("the final part needs the file's sha256")
	}
	return nil
}
