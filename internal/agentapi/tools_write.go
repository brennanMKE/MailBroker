package agentapi

// The only write agents get: mark a thread "no reply needed". There is
// deliberately no tool that undoes a dismissal or changes anything else; undo
// is in the web UI. The call is audited by the tool plumbing like any other.

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/brennanMKE/mailbroker/internal/store"
	mbsync "github.com/brennanMKE/mailbroker/internal/sync"
)

func init() { addToolGroup(registerWriteTools) }

// maxDismissNote caps the length of a dismissal note, in characters.
const maxDismissNote = 1000

// MarkNoReplyNeededIn is the input of mark_no_reply_needed.
type MarkNoReplyNeededIn struct {
	ThreadID int64 `json:"thread_id" jsonschema:"the thread to mark as not needing a reply"`
	// Group limits the dismissal to one group (name or ID). Empty means every
	// group the key can see that the thread is in.
	Group string `json:"group,omitempty" jsonschema:"optional group name or ID; default is every group your key can see that the thread is in"`
	Note  string `json:"note,omitempty" jsonschema:"optional short reason, shown in the web UI"`
}

// DismissedGroup is one group a thread was dismissed in.
type DismissedGroup struct {
	GroupID     int64        `json:"group_id"`
	Group       string       `json:"group"`
	Status      store.Status `json:"status"`
	DismissedBy string       `json:"dismissed_by"`
	DismissedAt *time.Time   `json:"dismissed_at,omitempty"`
	Note        string       `json:"note,omitempty"`
}

// MarkNoReplyNeededOut is the output of mark_no_reply_needed.
type MarkNoReplyNeededOut struct {
	ThreadID int64            `json:"thread_id"`
	Groups   []DismissedGroup `json:"groups"`
}

func registerWriteTools(r *Registry) {
	Register(r, Tool[MarkNoReplyNeededIn, MarkNoReplyNeededOut]{
		Name: "mark_no_reply_needed",
		Description: "Mark a thread as not needing a reply, in every group your key can see that it is in " +
			"(or only in `group`). This is the only change agents can make. It is recorded in the audit log, " +
			"and only the user can undo it, in the web UI. A new incoming message that needs a reply clears it.",
		REST:    "POST /api/threads/{thread_id}/no-reply-needed",
		Write:   true,
		Handler: markNoReplyNeeded,
	})
}

func markNoReplyNeeded(ctx context.Context, c *Call, in MarkNoReplyNeededIn) (MarkNoReplyNeededOut, error) {
	if in.ThreadID <= 0 {
		return MarkNoReplyNeededOut{}, BadRequest("thread_id is required")
	}
	note := strings.TrimSpace(in.Note)
	if utf8.RuneCountInString(note) > maxDismissNote {
		return MarkNoReplyNeededOut{}, BadRequest("note is longer than %d characters", maxDismissNote)
	}
	_, groupIDs, err := c.Thread(ctx, in.ThreadID)
	if err != nil {
		return MarkNoReplyNeededOut{}, err
	}
	if strings.TrimSpace(in.Group) != "" {
		g, err := c.Group(ctx, in.Group)
		if err != nil {
			return MarkNoReplyNeededOut{}, err
		}
		// A visible group the thread isn't in looks like a missing thread.
		if !slices.Contains(groupIDs, g.ID) {
			return MarkNoReplyNeededOut{}, ErrNotFound
		}
		groupIDs = []int64{g.ID}
	}

	out := MarkNoReplyNeededOut{ThreadID: in.ThreadID, Groups: []DismissedGroup{}}
	by := c.Principal.Actor()
	for _, gid := range groupIDs {
		if err := mbsync.DismissThread(ctx, c.Store, in.ThreadID, gid, by, note); err != nil {
			return MarkNoReplyNeededOut{}, err
		}
		ts, err := c.Store.GetThreadStatus(ctx, in.ThreadID, gid)
		if err != nil {
			return MarkNoReplyNeededOut{}, err
		}
		g, err := c.Store.GetGroup(ctx, gid)
		if err != nil {
			return MarkNoReplyNeededOut{}, err
		}
		out.Groups = append(out.Groups, DismissedGroup{
			GroupID: gid, Group: g.Name, Status: ts.Status,
			DismissedBy: ts.DismissedBy, DismissedAt: ts.DismissedAt, Note: ts.DismissNote,
		})
	}
	return out, nil
}
