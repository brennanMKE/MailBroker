package gmailsrc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/option"
)

// fakeGmail is an httptest server standing in for the Gmail API. Tests
// never reach the real API.
func fakeGmail(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func testClient(t *testing.T, srv *httptest.Server) Client {
	t.Helper()
	svc, err := NewAccountService(context.Background(), &oauth2.Config{},
		staticStore{&oauth2.Token{AccessToken: "test", Expiry: time.Now().Add(time.Hour)}}, "me@x.com",
		option.WithEndpoint(srv.URL+"/"), option.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return NewClient(svc)
}

// testClient uses option.WithHTTPClient, which bypasses the token source,
// so it only needs a store that can load a token.
type staticStore struct{ tok *oauth2.Token }

func (s staticStore) LoadToken(string) (*oauth2.Token, error) { return s.tok, nil }
func (s staticStore) SaveToken(string, *oauth2.Token) error   { return nil }

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func gmailError(w http.ResponseWriter, code int, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	fmt.Fprintf(w, `{"error":{"code":%d,"message":"%s","errors":[{"reason":"%s","message":"%s"}]}}`, code, reason, reason, reason)
}

func shortRetry(t *testing.T) {
	old := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = old })
}

func TestSearchPaginatesAndSendsQuery(t *testing.T) {
	const q = "{from:(a@x.com) to:(a@x.com)} after:1700000000"
	pages := map[string]string{
		"":   `{"messages":[{"id":"m1"},{"id":"m2"}],"nextPageToken":"p2"}`,
		"p2": `{"messages":[{"id":"m3"}],"nextPageToken":"p3"}`,
		"p3": `{"messages":[{"id":"m4"}]}`,
	}
	var calls int
	srv := fakeGmail(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/gmail/v1/users/me/messages" {
			t.Errorf("path %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("q"); got != q {
			t.Errorf("q = %q, want %q", got, q)
		}
		if got := r.URL.Query().Get("maxResults"); got != "500" {
			t.Errorf("maxResults = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, pages[r.URL.Query().Get("pageToken")])
	})
	ids, err := testClient(t, srv).Search(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"m1", "m2", "m3", "m4"}; !slices.Equal(ids, want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3 pages", calls)
	}
}

func TestSearchNoResults(t *testing.T) {
	srv := fakeGmail(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"resultSizeEstimate": 0})
	})
	ids, err := testClient(t, srv).Search(context.Background(), "x")
	if err != nil || len(ids) != 0 {
		t.Fatalf("ids = %v, err = %v", ids, err)
	}
}

func TestGetFullRequestsFullFormat(t *testing.T) {
	srv := fakeGmail(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/messages/m1" {
			t.Errorf("path %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("format"); got != "full" {
			t.Errorf("format = %q, want full", got)
		}
		writeJSON(w, map[string]any{
			"id": "m1", "threadId": "t1", "labelIds": []string{"INBOX"}, "historyId": "77",
			"payload": map[string]any{
				"mimeType": "text/plain",
				"headers":  []map[string]string{{"name": "Subject", "value": "Hi"}},
				"body":     map[string]any{"data": "aGVsbG8"},
			},
		})
	})
	m, err := testClient(t, srv).GetFull(context.Background(), "m1")
	if err != nil {
		t.Fatal(err)
	}
	if m.Id != "m1" || m.ThreadId != "t1" || m.HistoryId != 77 || m.Payload == nil ||
		m.Payload.Headers[0].Value != "Hi" || m.Payload.Body.Data != "aGVsbG8" {
		t.Fatalf("unexpected message %+v", m)
	}
}

func TestHistoryCollectsChangesAcrossPages(t *testing.T) {
	pages := map[string]string{
		"": `{"history":[
			{"id":"101","messagesAdded":[{"message":{"id":"a1"}},{"message":{"id":"a2"}}]},
			{"id":"102","labelsAdded":[{"message":{"id":"a1"},"labelIds":["STARRED"]}]}
		],"historyId":"110","nextPageToken":"p2"}`,
		"p2": `{"history":[
			{"id":"103","messagesAdded":[{"message":{"id":"a3"}},{"message":{"id":"a1"}}]},
			{"id":"104","messagesDeleted":[{"message":{"id":"a2"}}]},
			{"id":"105","labelsRemoved":[{"message":{"id":"old"},"labelIds":["INBOX"]}]}
		],"historyId":"120"}`,
	}
	srv := fakeGmail(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/history" {
			t.Errorf("path %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("startHistoryId"); got != "100" {
			t.Errorf("startHistoryId = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, pages[r.URL.Query().Get("pageToken")])
	})
	ch, newID, err := testClient(t, srv).History(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if newID != 120 {
		t.Errorf("newHistoryID = %d, want 120", newID)
	}
	if !slices.Equal(ch.Added, []string{"a1", "a3"}) {
		t.Errorf("Added = %v (a2 was deleted, a1 listed once)", ch.Added)
	}
	if !slices.Equal(ch.Deleted, []string{"a2"}) {
		t.Errorf("Deleted = %v", ch.Deleted)
	}
	if !slices.Equal(ch.LabelsChanged, []string{"a1", "old"}) {
		t.Errorf("LabelsChanged = %v", ch.LabelsChanged)
	}
}

func TestHistoryNoChangesKeepsCurrentID(t *testing.T) {
	srv := fakeGmail(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"historyId": "555"})
	})
	ch, newID, err := testClient(t, srv).History(context.Background(), 500)
	if err != nil {
		t.Fatal(err)
	}
	if newID != 555 || len(ch.Added)+len(ch.Deleted)+len(ch.LabelsChanged) != 0 {
		t.Fatalf("newID = %d, changes = %+v", newID, ch)
	}
}

func TestHistoryExpiredReturnsTypedError(t *testing.T) {
	var calls int
	srv := fakeGmail(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		gmailError(w, http.StatusNotFound, "notFound")
	})
	_, _, err := testClient(t, srv).History(context.Background(), 1)
	if !errors.Is(err, ErrHistoryExpired) {
		t.Fatalf("err = %v, want ErrHistoryExpired", err)
	}
	if calls != 1 {
		t.Fatalf("a 404 must not be retried, got %d calls", calls)
	}
}

func TestOtherNotFoundIsNotHistoryExpired(t *testing.T) {
	srv := fakeGmail(t, func(w http.ResponseWriter, r *http.Request) {
		gmailError(w, http.StatusNotFound, "notFound")
	})
	_, err := testClient(t, srv).GetFull(context.Background(), "gone")
	if err == nil || errors.Is(err, ErrHistoryExpired) {
		t.Fatalf("GetFull 404 err = %v, want a plain error", err)
	}
}

func TestProfile(t *testing.T) {
	srv := fakeGmail(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/profile" {
			t.Errorf("path %s", r.URL.Path)
		}
		writeJSON(w, map[string]any{"emailAddress": "me@x.com", "historyId": "4242", "messagesTotal": 10})
	})
	p, err := testClient(t, srv).Profile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if p.EmailAddress != "me@x.com" || p.HistoryId != 4242 {
		t.Fatalf("profile %+v", p)
	}
}

func TestCallsRetryRateLimits(t *testing.T) {
	shortRetry(t)
	var calls atomic.Int32
	srv := fakeGmail(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			gmailError(w, http.StatusTooManyRequests, "rateLimitExceeded")
		case 2:
			gmailError(w, http.StatusForbidden, "userRateLimitExceeded")
		default:
			writeJSON(w, map[string]any{"messages": []map[string]string{{"id": "m1"}}})
		}
	})
	ids, err := testClient(t, srv).Search(context.Background(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || calls.Load() != 3 {
		t.Fatalf("ids = %v after %d calls, want 1 id after 3", ids, calls.Load())
	}
}

func TestCallsGiveUpAfterRetries(t *testing.T) {
	shortRetry(t)
	var calls atomic.Int32
	srv := fakeGmail(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		gmailError(w, http.StatusTooManyRequests, "rateLimitExceeded")
	})
	if _, err := testClient(t, srv).Profile(context.Background()); err == nil {
		t.Fatal("want an error after repeated rate limits")
	}
	if calls.Load() != 5 {
		t.Fatalf("calls = %d, want 5 (1 + 4 retries)", calls.Load())
	}
}

// fakeOAuth serves a token endpoint and a Gmail profile endpoint on one
// server, recording the bearer token Gmail saw.
func fakeOAuth(t *testing.T, tokenResp func(w http.ResponseWriter), gmailCalls *atomic.Int32, bearer *atomic.Value) *httptest.Server {
	return fakeGmail(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenResp(w)
			return
		}
		gmailCalls.Add(1)
		bearer.Store(r.Header.Get("Authorization"))
		writeJSON(w, map[string]any{"emailAddress": "me@x.com", "historyId": "1"})
	})
}

func expiredTokenStore(t *testing.T) FileTokenStore {
	t.Helper()
	store := FileTokenStore{Dir: t.TempDir()}
	err := store.SaveToken("me@x.com", &oauth2.Token{
		AccessToken: "old", RefreshToken: "refresh", TokenType: "Bearer",
		Expiry: time.Now().Add(-time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestInvalidGrantReturnsErrReauth(t *testing.T) {
	var gmailCalls atomic.Int32
	var bearer atomic.Value
	srv := fakeOAuth(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)
	}, &gmailCalls, &bearer)
	cfg := &oauth2.Config{ClientID: "id", Endpoint: oauth2.Endpoint{TokenURL: srv.URL + "/token"}}
	c, err := NewAccountClient(context.Background(), cfg, expiredTokenStore(t), "me@x.com",
		option.WithEndpoint(srv.URL+"/"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Search(context.Background(), "x")
	if !errors.Is(err, ErrReauth) {
		t.Fatalf("err = %v, want ErrReauth", err)
	}
	if gmailCalls.Load() != 0 {
		t.Fatalf("Gmail was called %d times without a valid token", gmailCalls.Load())
	}
}

func TestRefreshedTokenIsSavedToStore(t *testing.T) {
	var gmailCalls atomic.Int32
	var bearer atomic.Value
	srv := fakeOAuth(t, func(w http.ResponseWriter) {
		writeJSON(w, map[string]any{"access_token": "new", "token_type": "Bearer", "expires_in": 3600})
	}, &gmailCalls, &bearer)
	store := expiredTokenStore(t)
	cfg := &oauth2.Config{ClientID: "id", Endpoint: oauth2.Endpoint{TokenURL: srv.URL + "/token"}}
	c, err := NewAccountClient(context.Background(), cfg, store, "me@x.com", option.WithEndpoint(srv.URL+"/"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Profile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := bearer.Load(); got != "Bearer new" {
		t.Fatalf("Gmail saw Authorization %v, want the refreshed token", got)
	}
	tok, err := store.LoadToken("me@x.com")
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "new" || tok.RefreshToken != "refresh" {
		t.Fatalf("stored token = %+v, want refreshed access token and kept refresh token", tok)
	}
}

func TestNewAccountClientWithoutToken(t *testing.T) {
	_, err := NewAccountClient(context.Background(), &oauth2.Config{}, FileTokenStore{Dir: t.TempDir()}, "nobody@x.com")
	if !errors.Is(err, ErrNoToken) {
		t.Fatalf("err = %v, want ErrNoToken", err)
	}
}

func TestScopeIsReadonly(t *testing.T) {
	if Scope != "https://www.googleapis.com/auth/gmail.readonly" {
		t.Fatalf("Scope = %s", Scope)
	}
	if strings.Contains(Scope, "metadata") {
		t.Fatal("metadata scope cannot search or read bodies")
	}
}

func TestSearchThreadsPaginates(t *testing.T) {
	const q = "{from:(a@x.com) to:(a@x.com) cc:(a@x.com)}"
	pages := map[string]string{
		"":   `{"threads":[{"id":"t1"},{"id":"t2"}],"nextPageToken":"p2"}`,
		"p2": `{"threads":[{"id":"t3"}]}`,
	}
	srv := fakeGmail(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/threads" {
			t.Errorf("path %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("q"); got != q {
			t.Errorf("q = %q, want %q", got, q)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, pages[r.URL.Query().Get("pageToken")])
	})
	ids, err := testClient(t, srv).SearchThreads(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"t1", "t2", "t3"}; !slices.Equal(ids, want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
}

func TestGetThreadMetadataRequestsHeaders(t *testing.T) {
	srv := fakeGmail(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/threads/t1" {
			t.Errorf("path %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("format"); got != "metadata" {
			t.Errorf("format = %q, want metadata", got)
		}
		if got := r.URL.Query()["metadataHeaders"]; !slices.Equal(got, ThreadHeaders) {
			t.Errorf("metadataHeaders = %v, want %v", got, ThreadHeaders)
		}
		writeJSON(w, map[string]any{"id": "t1", "messages": []map[string]any{
			{"id": "m1", "threadId": "t1", "labelIds": []string{"SENT"}, "internalDate": "1700000000000",
				"payload": map[string]any{"headers": []map[string]string{{"name": "From", "value": "me@x.com"}}}},
		}})
	})
	th, err := testClient(t, srv).GetThreadMetadata(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if th.Id != "t1" || len(th.Messages) != 1 || th.Messages[0].InternalDate != 1700000000000 ||
		th.Messages[0].Payload.Headers[0].Value != "me@x.com" {
		t.Fatalf("unexpected thread %+v", th)
	}
}

func TestIsNotFound(t *testing.T) {
	srv := fakeGmail(t, func(w http.ResponseWriter, r *http.Request) {
		gmailError(w, http.StatusNotFound, "notFound")
	})
	_, err := testClient(t, srv).GetFull(context.Background(), "gone")
	if !IsNotFound(err) {
		t.Fatalf("IsNotFound(%v) = false", err)
	}
	if IsNotFound(errors.New("other")) {
		t.Fatal("plain error reported as not found")
	}
}
