// Package requesterfiles is how an agent hands files to whoever asked for a task (ADR-0132). A hand-over names one
// attachment of the space and one task. An inbox item shows the files of the task it is linked to now, and an API token
// with attachment:read_own reads those of the items it filed (attachments.Service.GetFiled). Nothing else of a space
// reaches a requester: attaching or uploading a file hands over nothing.
package requesterfiles

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Limits.
const (
	MaxPerTask = 20
	MaxCaption = 500 // characters
)

// MinRetention is how long a handed-over file stays at least, whatever shorter retention the space has.
const MinRetention = 30 * 24 * time.Hour

// maxAncestors bounds the walk from a worker's task to its ancestors.
const maxAncestors = 100

// File is a file handed to the requester of a task.
type File struct {
	AttachmentID string    `json:"attachment_id"`
	TaskID       string    `json:"task_id" doc:"The task it was handed over for"`
	Name         string    `json:"name"`
	Size         int64     `json:"size"`
	MIME         string    `json:"mime" doc:"Media type sniffed from the content"`
	SHA256       string    `json:"sha256"`
	Caption      string    `json:"caption,omitempty" doc:"The agent's note on the file (plain text, untrusted)"`
	HandedOverAt time.Time `json:"handed_over_at"`
	HandedOverBy string    `json:"handed_over_by,omitempty" doc:"The run that handed it over. Left out for callers without queue:read (on a task) or inbox:read (on an inbox item)"`
}

// TakenBack is a hand-over that was ended. It names the file by its ID only: no name, no caption, not who took it back.
type TakenBack struct {
	TaskID       string    `json:"task_id" doc:"The task it had been handed over for"`
	AttachmentID string    `json:"attachment_id"`
	TakenBackAt  time.Time `json:"taken_back_at"`
}

// HideHandlers removes who handed the files over, for a caller without full read: run IDs are the space's business.
func HideHandlers(files []*File) {
	for _, f := range files {
		f.HandedOverBy = ""
	}
}

// ShareInput hands an attachment over for a task.
type ShareInput struct {
	TaskID, AttachmentID, Caption string
	// WorkerRun limits the call to the unfinished tasks assigned to this run and their unfinished ancestors. Empty for
	// control, which may hand over for any task of its space.
	WorkerRun string
}

// Shared is the outcome of a hand-over.
type Shared struct {
	File *File
	// Created is false when the file was already handed over for the task: nothing changed.
	Created bool
	// LinkedItems is how many inbox items are linked to the task now, so how many requests show the file.
	LinkedItems int
}

// Service hands files over and takes them back.
type Service struct {
	s       *store.Store
	audit   *audit.Writer
	changes *changefeed.Recorder
}

// New returns the service.
func New(s *store.Store, aw *audit.Writer, ch *changefeed.Recorder) *Service {
	return &Service{s: s, audit: aw, changes: ch}
}

var (
	errTaskNotFound = apperr.New(apperr.CodeNotFound, "task not found")
	errFileNotFound = apperr.New(apperr.CodeNotFound, "handed-over file not found")
)

func finished(status string) bool {
	return status == "done" || status == "failed" || status == "cancelled"
}

// cleanCaption makes a caption one line of plain text.
func cleanCaption(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s))
}

// Share hands an attachment of the space to the requester of a task. Doing it again for the same task changes nothing.
func (svc *Service) Share(ctx context.Context, actor audit.Actor, spaceID string, in ShareInput) (*Shared, error) {
	caption := cleanCaption(in.Caption)
	if utf8.RuneCountInString(caption) > MaxCaption {
		return nil, apperr.New(apperr.CodeInvalid, "a caption is at most %d characters", MaxCaption)
	}
	out := &Shared{}
	err := svc.s.W().TxNamed(ctx, "requester_files.share", func(tx *store.Tx) error {
		t, err := taskOf(ctx, tx, spaceID, in.TaskID)
		if err != nil {
			return err
		}
		if in.WorkerRun != "" {
			if err := mayWorkerShare(ctx, tx, spaceID, in.WorkerRun, t); err != nil {
				return err
			}
		}
		a, err := tx.Q.GetAttachment(ctx, in.AttachmentID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && a.SpaceID != spaceID) {
			return apperr.New(apperr.CodeInvalid, "attachment %q is not an attachment of this space", in.AttachmentID)
		} else if err != nil {
			return err
		}
		items, err := tx.Q.ListItemsLinkedToTask(ctx, db.ListItemsLinkedToTaskParams{TaskID: t.ID, SpaceID: spaceID})
		if err != nil {
			return err
		}
		out.LinkedItems = len(items)
		out.File = &File{AttachmentID: a.ID, TaskID: t.ID, Name: a.Name, Size: a.Size, MIME: a.Mime, SHA256: a.Sha256, Caption: caption, HandedOverAt: tx.Now.UTC(), HandedOverBy: actor.ID}
		old, err := tx.Q.GetRequesterFile(ctx, db.GetRequesterFileParams{TaskID: t.ID, AttachmentID: a.ID})
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		case !old.TakenBackAt.Valid:
			out.File.Caption, out.File.HandedOverAt, out.File.HandedOverBy = old.Caption, time.UnixMicro(old.HandedOverAt).UTC(), old.HandedOverBy
			return nil
		}
		if in.WorkerRun != "" {
			// By content, so that uploading the same file again makes no difference.
			back, err := tx.Q.WasContentTakenBack(ctx, db.WasContentTakenBackParams{TaskID: t.ID, Sha256: a.Sha256})
			if err != nil {
				return err
			}
			if back {
				return apperr.New(apperr.CodeForbidden, "this file was taken back from the requester; only control can hand it over again")
			}
		}
		n, err := tx.Q.CountRequesterFiles(ctx, t.ID)
		if err != nil {
			return err
		}
		if n >= MaxPerTask {
			return apperr.New(apperr.CodePrecondition, "at most %d files can be handed over for a task", MaxPerTask)
		}
		if err := tx.Q.PutRequesterFile(ctx, db.PutRequesterFileParams{TaskID: t.ID, AttachmentID: a.ID, Caption: caption, HandedOverBy: actor.ID,
			HandedOverAt: tx.NowMicros()}); err != nil {
			return err
		}
		out.Created = true
		return svc.recordTx(ctx, tx, actor, "attachment.handed_over", t, a, items)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// TakeBack ends a hand-over: the requester no longer sees the file. The attachment stays in the space.
func (svc *Service) TakeBack(ctx context.Context, actor audit.Actor, spaceID, taskID, attachmentID string) error {
	return svc.s.W().TxNamed(ctx, "requester_files.take_back", func(tx *store.Tx) error {
		t, err := taskOf(ctx, tx, spaceID, taskID)
		if errors.Is(err, errTaskNotFound) {
			return errFileNotFound
		} else if err != nil {
			return err
		}
		n, err := tx.Q.TakeBackRequesterFile(ctx, db.TakeBackRequesterFileParams{By: actor.ID, At: sql.NullInt64{Int64: tx.NowMicros(), Valid: true},
			TaskID: t.ID, AttachmentID: attachmentID})
		if err != nil {
			return err
		}
		if n == 0 {
			return errFileNotFound
		}
		a, err := tx.Q.GetAttachment(ctx, attachmentID)
		if err != nil {
			return err
		}
		items, err := tx.Q.ListItemsLinkedToTask(ctx, db.ListItemsLinkedToTaskParams{TaskID: t.ID, SpaceID: spaceID})
		if err != nil {
			return err
		}
		return svc.recordTx(ctx, tx, actor, "attachment.taken_back", t, a, items)
	})
}

// recordTx audits a hand-over or its end and tells open views of the task and its items to read again. Their versions stay:
// a hand-over is no edit of them.
func (svc *Service) recordTx(ctx context.Context, tx *store.Tx, actor audit.Actor, action string, t db.Task, a db.Attachment,
	items []db.ListItemsLinkedToTaskRow) error {
	if err := svc.changes.Record(ctx, tx, t.SpaceID, "task", t.ID, "updated", t.Version); err != nil {
		return err
	}
	for _, it := range items {
		if err := svc.changes.Record(ctx, tx, t.SpaceID, "inbox_item", it.ID, "updated", it.Version); err != nil {
			return err
		}
	}
	_, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: action, Target: audit.Target{Type: "attachment", ID: a.ID},
		Details: map[string]any{"space_id": t.SpaceID, "task_id": t.ID, "name": a.Name, "size": a.Size, "sha256": a.Sha256, "linked_items": len(items)}})
	return err
}

func taskOf(ctx context.Context, tx *store.Tx, spaceID, id string) (db.Task, error) {
	t, err := tx.Q.GetTask(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && t.SpaceID != spaceID) {
		return db.Task{}, errTaskNotFound
	}
	return t, err
}

// mayWorkerShare allows a worker's run its own unfinished tasks and their unfinished ancestors: an inbox item is usually
// linked to the parent of the task a worker does.
func mayWorkerShare(ctx context.Context, tx *store.Tx, spaceID, runID string, t db.Task) error {
	own, err := tx.Q.ListUnfinishedTasksOfRun(ctx, db.ListUnfinishedTasksOfRunParams{SpaceID: spaceID, RunID: runID})
	if err != nil {
		return err
	}
	for _, o := range own {
		id, parent := o.ID, o.ParentID
		for range maxAncestors {
			if id == t.ID {
				if finished(t.Status) {
					return apperr.New(apperr.CodePrecondition, "the task is finished; ask control to hand the file over")
				}
				return nil
			}
			if !parent.Valid || parent.String == "" {
				break
			}
			p, err := tx.Q.GetTask(ctx, parent.String)
			if errors.Is(err, sql.ErrNoRows) {
				break
			} else if err != nil {
				return err
			}
			id, parent = p.ID, p.ParentID
		}
	}
	return apperr.New(apperr.CodeForbidden, "you can hand files over only for your own unfinished task or a task above it; ask control for any other")
}

// ByTask returns the files handed over for one task, oldest first, and those taken back, in the order they were. Neither
// list is nil.
func ByTask(ctx context.Context, q *db.Queries, spaceID, taskID string) ([]*File, []*TakenBack, error) {
	rows, err := q.ListRequesterFileStates(ctx, db.ListRequesterFileStatesParams{SpaceID: spaceID, TaskID: taskID})
	if err != nil {
		return nil, nil, err
	}
	files, back := []*File{}, []*TakenBack{}
	for _, r := range rows {
		if r.TakenBackAt.Valid {
			back = append(back, &TakenBack{TaskID: taskID, AttachmentID: r.AttachmentID, TakenBackAt: time.UnixMicro(r.TakenBackAt.Int64).UTC()})
			continue
		}
		files = append(files, &File{AttachmentID: r.AttachmentID, TaskID: taskID, Name: r.Name, Size: r.Size, MIME: r.Mime,
			SHA256: r.Sha256, Caption: r.Caption, HandedOverBy: r.HandedOverBy, HandedOverAt: time.UnixMicro(r.HandedOverAt).UTC()})
	}
	return files, back, nil
}

// ByTasks returns the files handed over for tasks of a space, oldest first, keyed by task ID, in one query.
func ByTasks(ctx context.Context, q *db.Queries, spaceID string, taskIDs []string) (map[string][]*File, error) {
	out := map[string][]*File{}
	ids := slices.DeleteFunc(slices.Clone(taskIDs), func(id string) bool { return id == "" })
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.ListRequesterFiles(ctx, db.ListRequesterFilesParams{TaskIds: ids, SpaceID: spaceID})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.TaskID] = append(out[r.TaskID], &File{AttachmentID: r.AttachmentID, TaskID: r.TaskID, Name: r.Name, Size: r.Size, MIME: r.Mime,
			SHA256: r.Sha256, Caption: r.Caption, HandedOverBy: r.HandedOverBy, HandedOverAt: time.UnixMicro(r.HandedOverAt).UTC()})
	}
	return out, nil
}
