package agenttools

import (
	"context"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/requesterfiles"
)

type requesterFileIn struct {
	TaskID     string `json:"task_id" jsonschema:"the task the file was handed over for"`
	Attachment string `json:"attachment" jsonschema:"an attachment ID or a spaceman://attachment/<id> reference"`
}

type requesterFileShareIn struct {
	TaskID     string `json:"task_id" jsonschema:"the task whose requester gets the file: your own task, or the parent task the request is linked to"`
	Attachment string `json:"attachment" jsonschema:"an attachment ID or a spaceman://attachment/<id> reference"`
	Caption    string `json:"caption,omitempty" jsonschema:"what the file shows, for the requester: plain text, at most 500 characters"`
}

// RequesterFileShared is spaceman_requester_file_share's result.
type RequesterFileShared struct {
	*requesterfiles.File
	Created     bool   `json:"created"`
	LinkedItems int    `json:"linked_items"`
	Note        string `json:"note,omitempty"`
}

// registerRequesterFiles registers handing files to requesters (ADR-0132): the only way a file reaches one.
func (r *Registry) registerRequesterFiles() {
	if r.d.RequesterFiles == nil {
		return
	}
	Add(r, "spaceman_requester_file_share", "Hand a file to whoever requested a task: a screenshot, a report, a result they asked for. PEOPLE OUTSIDE THIS SPACE MAY SEE AND DOWNLOAD IT, "+
		"so never hand over secrets, credentials, internal files or logs you have not read. Nothing is handed over without this step: uploading or attaching a file, "+
		"or mentioning it in a result, does not show it to the requester. Upload the file first (spaceman_attachment_upload). Everyone with a request linked to the task, now or later, "+
		"sees all files of the task. A worker may name its own unfinished task or a task above it (requests are often linked to the parent task); control any task of the space. "+
		"At most 20 files per task; the same file again changes nothing. linked_items says how many requests are linked to the task now.",
		[]string{KindControl, KindWorker}, false, func(ctx context.Context, p *fleet.RunPrincipal, in requesterFileShareIn) (any, error) {
			ids, err := r.RunAttachmentIDs(ctx, p, []string{in.Attachment})
			if err != nil {
				return nil, err
			}
			si := requesterfiles.ShareInput{TaskID: in.TaskID, AttachmentID: ids[0], Caption: in.Caption}
			if p.Kind != KindControl {
				si.WorkerRun = p.RunID
			}
			res, err := r.d.RequesterFiles.Share(ctx, actor(p), p.SpaceID, si)
			if err != nil {
				return nil, err
			}
			out := RequesterFileShared{File: res.File, Created: res.Created, LinkedItems: res.LinkedItems}
			switch {
			case !res.Created:
				out.Note = "already handed over for this task; nothing changed, its caption included"
			case res.LinkedItems == 0:
				out.Note = "no inbox item is linked to this task, so no requester sees the file yet; if the request is linked to a task above it, hand the file over for that one"
			}
			return out, nil
		})
	Add(r, "spaceman_requester_file_take_back", "Take back a file handed to the requester of a task (control only): they no longer see it, but keep what they already downloaded. "+
		"The attachment stays in the space. A worker cannot hand the same file over for that task again, also not uploaded anew; you can.",
		control, false, func(ctx context.Context, p *fleet.RunPrincipal, in requesterFileIn) (any, error) {
			id := AttachmentIDs([]string{in.Attachment})[0]
			if err := r.d.RequesterFiles.TakeBack(ctx, actor(p), p.SpaceID, in.TaskID, id); err != nil {
				return nil, err
			}
			return map[string]any{"task_id": in.TaskID, "attachment_id": id, "taken_back": true}, nil
		})
}
