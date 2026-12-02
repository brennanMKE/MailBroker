package gmailsrc

import (
	"context"
	"sync"
	"time"

	"github.com/brennanMKE/mailbroker/internal/broker"
	"golang.org/x/sync/errgroup"
	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/googleapi"
)

// Source implements broker.Source. The metadata scope does not allow Gmail's
// `q` search, so it lists recent message IDs by label and fetches only the
// From/Subject headers, caching them (headers never change).
type Source struct {
	svc   *gmail.Service
	mu    sync.Mutex
	cache map[string]broker.Header
}

func NewSource(svc *gmail.Service) *Source {
	return &Source{svc: svc, cache: map[string]broker.Header{}}
}

const pageSize = 100

func (s *Source) Recent(ctx context.Context, label string, cutoff time.Time, max int) ([]broker.Header, error) {
	unread, err := s.ids(ctx, []string{label, "UNREAD"}, max)
	if err != nil {
		return nil, err
	}
	var out []broker.Header
	pageToken := ""
	for scanned := 0; scanned < max; {
		req := s.svc.Users.Messages.List("me").LabelIds(label).
			MaxResults(int64(min(pageSize, max-scanned))).
			Fields("messages/id,nextPageToken").Context(ctx)
		if pageToken != "" {
			req = req.PageToken(pageToken)
		}
		var resp *gmail.ListMessagesResponse
		err := call(ctx, func() (err error) { resp, err = req.Do(); return err })
		if err != nil {
			return nil, err
		}
		scanned += len(resp.Messages)
		ids := make([]string, len(resp.Messages))
		for i, m := range resp.Messages {
			ids[i] = m.Id
		}
		hdrs, err := s.headers(ctx, ids)
		if err != nil {
			return nil, err
		}
		passedCutoff := false
		for _, h := range hdrs {
			if h.Date.Before(cutoff) {
				passedCutoff = true
				continue
			}
			h.Unread = unread[h.ID]
			out = append(out, h)
		}
		if passedCutoff || resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	return out, nil
}

func (s *Source) ids(ctx context.Context, labels []string, max int) (map[string]bool, error) {
	set := map[string]bool{}
	err := call(ctx, func() error {
		return s.svc.Users.Messages.List("me").LabelIds(labels...).MaxResults(pageSize).
			Fields("messages/id,nextPageToken").
			Pages(ctx, func(r *gmail.ListMessagesResponse) error {
				for _, m := range r.Messages {
					set[m.Id] = true
				}
				if len(set) >= max {
					return errStop
				}
				return nil
			})
	})
	if err == errStop {
		err = nil
	}
	return set, err
}

type stopErr struct{}

func (stopErr) Error() string { return "stop" }

var errStop error = stopErr{}

func (s *Source) headers(ctx context.Context, ids []string) ([]broker.Header, error) {
	out := make([]broker.Header, len(ids))
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for i, id := range ids {
		s.mu.Lock()
		h, ok := s.cache[id]
		s.mu.Unlock()
		if ok {
			out[i] = h
			continue
		}
		g.Go(func() error {
			var m *gmail.Message
			err := call(ctx, func() (err error) {
				m, err = s.svc.Users.Messages.Get("me", id).Format("metadata").
					MetadataHeaders("From", "Subject").
					Fields(googleapi.Field("id,threadId,internalDate,payload/headers")).
					Context(ctx).Do()
				return err
			})
			if err != nil {
				return err
			}
			h := broker.Header{ID: m.Id, ThreadID: m.ThreadId, Date: time.UnixMilli(m.InternalDate)}
			if m.Payload != nil {
				for _, ph := range m.Payload.Headers {
					switch ph.Name {
					case "From":
						h.From = ph.Value
					case "Subject":
						h.Subject = ph.Value
					}
				}
			}
			s.mu.Lock()
			s.cache[id] = h
			s.mu.Unlock()
			out[i] = h
			return nil
		})
	}
	return out, g.Wait()
}
