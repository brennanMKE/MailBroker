package e2e

// fakeGmail is an httptest server speaking the parts of the Gmail REST API
// that gmailsrc.Client uses, so the end-to-end test exercises the real
// client (URL building, JSON decoding, history paging, auth header) and not
// just the sync engine.

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	gosync "sync"
	"testing"
	"time"

	gmail "google.golang.org/api/gmail/v1"
)

// fakeMsg is one message in the fake mailbox.
type fakeMsg struct {
	id, thread    string
	from, to, cc  string
	subject, body string
	labels        []string
	date          time.Time
}

type fakeGmail struct {
	t     *testing.T
	me    string
	token string // the access token every request must carry

	mu        gosync.Mutex
	msgs      []fakeMsg
	historyID uint64
	// history records, oldest first; each adds one message.
	history []*gmail.History
	calls   map[string]int // by endpoint kind
}

const (
	gmailPrefix = "/gmail/v1/users/me/"
	firstHistID = 1000
)

func newFakeGmail(t *testing.T, me, token string, msgs ...fakeMsg) (*fakeGmail, *httptest.Server) {
	f := &fakeGmail{t: t, me: me, token: token, msgs: msgs, historyID: firstHistID, calls: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

// deliver adds a message to the mailbox and records it in history, as Gmail
// does for both incoming mail and mail you send.
func (f *fakeGmail) deliver(m fakeMsg) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msgs = append(f.msgs, m)
	f.historyID++
	f.history = append(f.history, &gmail.History{Id: f.historyID,
		MessagesAdded: []*gmail.HistoryMessageAdded{{Message: &gmail.Message{Id: m.id, ThreadId: m.thread}}}})
}

func (f *fakeGmail) count(kind string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[kind]
}

func (f *fakeGmail) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := r.Header.Get("Authorization"); got != "Bearer "+f.token {
		writeErr(w, http.StatusUnauthorized, "bad auth "+got)
		return
	}
	if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, gmailPrefix) {
		f.t.Errorf("fake Gmail: unexpected %s %s", r.Method, r.URL.Path)
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, gmailPrefix)
	q := r.URL.Query()
	switch {
	case path == "profile":
		f.calls["profile"]++
		writeJSON(w, &gmail.Profile{EmailAddress: f.me, HistoryId: f.historyID})
	case path == "settings/sendAs":
		f.calls["sendAs"]++
		writeJSON(w, &gmail.ListSendAsResponse{SendAs: []*gmail.SendAs{{SendAsEmail: f.me, IsPrimary: true}}})
	case path == "threads":
		f.calls["threads.list"]++
		writeJSON(w, &gmail.ListThreadsResponse{Threads: f.search(q.Get("q"))})
	case strings.HasPrefix(path, "threads/"):
		f.calls["threads.get"]++
		if q.Get("format") != "metadata" {
			f.t.Errorf("fake Gmail: threads.get format %q", q.Get("format"))
		}
		th := &gmail.Thread{Id: strings.TrimPrefix(path, "threads/")}
		for _, m := range f.msgs {
			if m.thread == th.Id {
				g := f.message(m)
				g.Payload.Parts = nil
				th.Messages = append(th.Messages, g)
			}
		}
		if len(th.Messages) == 0 {
			writeErr(w, http.StatusNotFound, "thread not found")
			return
		}
		writeJSON(w, th)
	case strings.HasPrefix(path, "messages/"):
		f.calls["messages.get"]++
		id := strings.TrimPrefix(path, "messages/")
		for _, m := range f.msgs {
			if m.id == id {
				writeJSON(w, f.message(m))
				return
			}
		}
		writeErr(w, http.StatusNotFound, "message not found")
	case path == "history":
		f.calls["history"]++
		start, err := strconv.ParseUint(q.Get("startHistoryId"), 10, 64)
		if err != nil || start < firstHistID {
			writeErr(w, http.StatusNotFound, "history ID expired")
			return
		}
		resp := &gmail.ListHistoryResponse{HistoryId: f.historyID}
		for _, h := range f.history {
			if h.Id > start {
				resp.History = append(resp.History, h)
			}
		}
		writeJSON(w, resp)
	default:
		f.t.Errorf("fake Gmail: unexpected path %s", r.URL.Path)
		writeErr(w, http.StatusNotFound, "not found")
	}
}

// search is deliberately coarse, like Gmail's: a term of the from:(…) list
// matches as a substring of From, To or Cc. Threads are listed newest first.
func (f *fakeGmail) search(query string) []*gmail.Thread {
	body, afterStr, _ := strings.Cut(query, " after:")
	after, _ := strconv.ParseInt(afterStr, 10, 64)
	list, _, _ := strings.Cut(strings.TrimPrefix(body, "{from:("), ")")
	var terms []string
	for _, t := range strings.Split(list, " OR ") {
		if t = strings.Trim(t, `"`); t != "" {
			terms = append(terms, t)
		}
	}
	var out []*gmail.Thread
	seen := map[string]bool{}
	for i := len(f.msgs) - 1; i >= 0; i-- {
		m := f.msgs[i]
		if m.date.Unix() < after || seen[m.thread] {
			continue
		}
		hay := strings.ToLower(m.from + " " + m.to + " " + m.cc)
		for _, t := range terms {
			if strings.Contains(hay, t) {
				seen[m.thread] = true
				out = append(out, &gmail.Thread{Id: m.thread})
				break
			}
		}
	}
	return out
}

func (f *fakeGmail) message(m fakeMsg) *gmail.Message {
	var hs []*gmail.MessagePartHeader
	add := func(name, v string) {
		if v != "" {
			hs = append(hs, &gmail.MessagePartHeader{Name: name, Value: v})
		}
	}
	add("From", m.from)
	add("To", m.to)
	add("Cc", m.cc)
	add("Subject", m.subject)
	add("Date", m.date.Format(time.RFC1123Z))
	add("Message-ID", "<"+m.id+"@fake>")
	text := &gmail.MessagePart{MimeType: "text/plain",
		Body: &gmail.MessagePartBody{Data: base64.URLEncoding.EncodeToString([]byte(m.body))}}
	return &gmail.Message{Id: m.id, ThreadId: m.thread, LabelIds: append([]string(nil), m.labels...),
		InternalDate: m.date.UnixMilli(),
		Payload:      &gmail.MessagePart{MimeType: "multipart/alternative", Headers: hs, Parts: []*gmail.MessagePart{text}}}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": msg}})
}
