package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const testToken = "tok-123"

type recordedRequest struct {
	method  string
	path    string
	payload map[string]any
}

// fakeMedialore answers like Medialore's Silo webhook: 401 for an unknown
// token, the username for GET, and "duplicate" for an event id it has seen.
// status, when set, replaces the answer to every POST.
type fakeMedialore struct {
	mu       sync.Mutex
	status   int
	seen     map[string]bool
	requests []recordedRequest
}

func newFakeMedialore(t *testing.T) (*fakeMedialore, *httptest.Server) {
	t.Helper()
	fake := &fakeMedialore{seen: map[string]bool{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		fake.mu.Lock()
		defer fake.mu.Unlock()
		fake.requests = append(fake.requests, recordedRequest{method: r.Method, path: r.URL.Path, payload: payload})
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/webhook/silo/"+testToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error": "invalid token"}`)
			return
		}
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"username": "lore", "version": "2.0.60"}`)
			return
		}
		if fake.status != 0 {
			w.WriteHeader(fake.status)
			_, _ = io.WriteString(w, `{"error": "nope"}`)
			return
		}
		id, _ := payload["event_id"].(string)
		if fake.seen[id] {
			_, _ = io.WriteString(w, `{"status": "duplicate"}`)
			return
		}
		fake.seen[id] = true
		_, _ = io.WriteString(w, `{"status": "applied"}`)
	}))
	t.Cleanup(server.Close)
	return fake, server
}

func (f *fakeMedialore) last(t *testing.T) recordedRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		t.Fatal("no request reached Medialore")
	}
	return f.requests[len(f.requests)-1]
}

func (f *fakeMedialore) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func authContext(baseURL string) *pluginv1.WatchSyncAuthenticatedContext {
	return &pluginv1.WatchSyncAuthenticatedContext{
		CapabilityId: capabilityID,
		Credentials: &pluginv1.WatchSyncCredentials{
			AccessToken:      testToken,
			SecretAttributes: map[string]string{configBaseURL: baseURL},
		},
	}
}

func movieEvent(op pluginv1.WatchSyncOperation) *pluginv1.WatchSyncEvent {
	return &pluginv1.WatchSyncEvent{
		EventId:         "evt-movie-" + op.String(),
		Operation:       op,
		OccurredAt:      timestamppb.Now(),
		PositionSeconds: 600,
		DurationSeconds: 6000,
		Media: &pluginv1.WatchSyncMedia{
			MediaItemId: "item-1",
			MediaType:   pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE,
			Title:       "Independence Day",
			Year:        1996,
			ExternalIds: map[string]string{"tmdb": "602", "imdb": "tt0116629", "plex": "x"},
		},
	}
}

func episodeEvent(op pluginv1.WatchSyncOperation) *pluginv1.WatchSyncEvent {
	return &pluginv1.WatchSyncEvent{
		EventId:         "evt-episode-" + op.String(),
		Operation:       op,
		OccurredAt:      timestamppb.Now(),
		PositionSeconds: 1300,
		DurationSeconds: 1300,
		Completed:       true,
		Media: &pluginv1.WatchSyncMedia{
			MediaItemId:       "item-2",
			MediaType:         pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE,
			Title:             "Pilot",
			ExternalIds:       map[string]string{"tvdb": "349232"},
			SeriesTitle:       "The King of Queens",
			SeriesExternalIds: map[string]string{"tvdb": "73641", "tmdb": "2708"},
			SeasonNumber:      1,
			EpisodeNumber:     1,
		},
	}
}

func applyOne(t *testing.T, s *Server, baseURL string, event *pluginv1.WatchSyncEvent) *pluginv1.WatchSyncApplyEventsResponse {
	t.Helper()
	resp, err := s.ApplyEvents(context.Background(), &pluginv1.WatchSyncApplyEventsRequest{
		Context: authContext(baseURL),
		Events:  []*pluginv1.WatchSyncEvent{event},
	})
	if err != nil {
		t.Fatalf("ApplyEvents: %v", err)
	}
	return resp
}

func status(t *testing.T, resp *pluginv1.WatchSyncApplyEventsResponse) pluginv1.WatchSyncApplyStatus {
	t.Helper()
	if resp.GetFault() != nil {
		t.Fatalf("unexpected connection fault: %v", resp.GetFault())
	}
	if len(resp.GetResults()) != 1 {
		t.Fatalf("results = %d, want 1", len(resp.GetResults()))
	}
	return resp.GetResults()[0].GetStatus()
}

func TestExchangeAPIKeyChecksTokenAndStoresURL(t *testing.T) {
	t.Parallel()
	fake, server := newFakeMedialore(t)
	s := NewServer(server.Client())
	resp, err := s.ExchangeAPIKey(context.Background(), &pluginv1.WatchSyncExchangeAPIKeyRequest{
		CapabilityId:   capabilityID,
		ProviderConfig: &pluginv1.WatchSyncProviderConfig{Values: map[string]string{configBaseURL: server.URL + "/"}},
		ApiKey:         " " + testToken + " ",
	})
	if err != nil || resp.GetFault() != nil {
		t.Fatalf("ExchangeAPIKey = %v, %v", resp.GetFault(), err)
	}
	if got := resp.GetCredentials().GetAccessToken(); got != testToken {
		t.Fatalf("access token = %q", got)
	}
	if got := resp.GetCredentials().GetSecretAttributes()[configBaseURL]; got != server.URL {
		t.Fatalf("stored base URL = %q, want %q", got, server.URL)
	}
	account := resp.GetAccount()
	if account.GetUsername() != "lore" || account.GetExternalSubject() == "" {
		t.Fatalf("account = %v", account)
	}
	if req := fake.last(t); req.method != http.MethodGet || req.path != "/webhook/silo/"+testToken {
		t.Fatalf("check request = %+v", req)
	}
}

func TestExchangeAPIKeyRejectsWrongToken(t *testing.T) {
	t.Parallel()
	_, server := newFakeMedialore(t)
	s := NewServer(server.Client())
	resp, _ := s.ExchangeAPIKey(context.Background(), &pluginv1.WatchSyncExchangeAPIKeyRequest{
		CapabilityId:   capabilityID,
		ProviderConfig: &pluginv1.WatchSyncProviderConfig{Values: map[string]string{configBaseURL: server.URL}},
		ApiKey:         "wrong",
	})
	if resp.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL {
		t.Fatalf("fault = %v, want INVALID_CREDENTIAL", resp.GetFault())
	}
	if resp.GetCredentials() != nil {
		t.Fatal("credentials returned for a rejected token")
	}
}

func TestExchangeAPIKeyRejectsNonMedialoreServer(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "<html>hello</html>")
	}))
	t.Cleanup(server.Close)
	s := NewServer(server.Client())
	resp, _ := s.ExchangeAPIKey(context.Background(), &pluginv1.WatchSyncExchangeAPIKeyRequest{
		CapabilityId:   capabilityID,
		ProviderConfig: &pluginv1.WatchSyncProviderConfig{Values: map[string]string{configBaseURL: server.URL}},
		ApiKey:         testToken,
	})
	if resp.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT {
		t.Fatalf("fault = %v, want PERMANENT", resp.GetFault())
	}
}

func TestExchangeAPIKeyRejectsBadURL(t *testing.T) {
	t.Parallel()
	s := NewServer(nil)
	for _, raw := range []string{"", "ftp://example.com", "example.com", "https://user:pw@example.com", "https://example.com/?a=1"} {
		resp, _ := s.ExchangeAPIKey(context.Background(), &pluginv1.WatchSyncExchangeAPIKeyRequest{
			CapabilityId:   capabilityID,
			ProviderConfig: &pluginv1.WatchSyncProviderConfig{Values: map[string]string{configBaseURL: raw}},
			ApiKey:         testToken,
		})
		if resp.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST {
			t.Errorf("%q: fault = %v, want INVALID_REQUEST", raw, resp.GetFault())
		}
	}
}

func TestScrobbleStartSendsStart(t *testing.T) {
	t.Parallel()
	fake, server := newFakeMedialore(t)
	s := NewServer(server.Client())
	event := movieEvent(pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_START)
	if got := status(t, applyOne(t, s, server.URL, event)); got != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
		t.Fatalf("status = %v", got)
	}
	req := fake.last(t)
	p := req.payload
	if req.method != http.MethodPost || p["event"] != "start" || p["event_id"] != event.GetEventId() || p["completed"] != false {
		t.Fatalf("payload = %v", p)
	}
	if p["occurred_at"] != event.GetOccurredAt().AsTime().UTC().Format(time.RFC3339) {
		t.Fatalf("occurred_at = %v", p["occurred_at"])
	}
	if p["position_seconds"].(float64) != 600 || p["duration_seconds"].(float64) != 6000 {
		t.Fatalf("position = %v / %v", p["position_seconds"], p["duration_seconds"])
	}
	media := p["media"].(map[string]any)
	if media["type"] != "movie" || media["title"] != "Independence Day" || media["year"].(float64) != 1996 {
		t.Fatalf("media = %v", media)
	}
	ids := media["ids"].(map[string]any)
	if len(ids) != 2 || ids["tmdb"] != "602" || ids["imdb"] != "tt0116629" {
		t.Fatalf("ids = %v", ids)
	}
	if _, ok := media["series"]; ok {
		t.Fatal("movie carries a series")
	}
}

func TestPauseAndStopEvents(t *testing.T) {
	t.Parallel()
	fake, server := newFakeMedialore(t)
	s := NewServer(server.Client())

	status(t, applyOne(t, s, server.URL, movieEvent(pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_PAUSE)))
	if p := fake.last(t).payload; p["event"] != "pause" || p["completed"] != false {
		t.Fatalf("pause payload = %v", p)
	}

	status(t, applyOne(t, s, server.URL, movieEvent(pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP)))
	if p := fake.last(t).payload; p["event"] != "stop" || p["completed"] != false {
		t.Fatalf("unfinished stop payload = %v", p)
	}
}

func TestCompletedEpisodeStop(t *testing.T) {
	t.Parallel()
	fake, server := newFakeMedialore(t)
	s := NewServer(server.Client())
	status(t, applyOne(t, s, server.URL, episodeEvent(pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP)))
	p := fake.last(t).payload
	if p["event"] != "stop" || p["completed"] != true {
		t.Fatalf("payload = %v", p)
	}
	media := p["media"].(map[string]any)
	if media["type"] != "episode" || media["season"].(float64) != 1 || media["episode"].(float64) != 1 {
		t.Fatalf("media = %v", media)
	}
	if media["ids"].(map[string]any)["tvdb"] != "349232" {
		t.Fatalf("episode ids = %v", media["ids"])
	}
	series := media["series"].(map[string]any)
	seriesIDs := series["ids"].(map[string]any)
	if series["title"] != "The King of Queens" || seriesIDs["tvdb"] != "73641" || seriesIDs["tmdb"] != "2708" {
		t.Fatalf("series = %v", series)
	}
}

func TestRepeatedEventIsNoChange(t *testing.T) {
	t.Parallel()
	_, server := newFakeMedialore(t)
	s := NewServer(server.Client())
	event := movieEvent(pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP)
	event.Completed = true
	if got := status(t, applyOne(t, s, server.URL, event)); got != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
		t.Fatalf("first delivery = %v, want APPLIED", got)
	}
	if got := status(t, applyOne(t, s, server.URL, event)); got != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE {
		t.Fatalf("second delivery = %v, want NO_CHANGE", got)
	}
}

func TestStaleStartIsSkipped(t *testing.T) {
	t.Parallel()
	fake, server := newFakeMedialore(t)
	s := NewServer(server.Client())
	event := movieEvent(pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_START)
	event.OccurredAt = timestamppb.New(time.Now().Add(-time.Hour))
	if got := status(t, applyOne(t, s, server.URL, event)); got != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE {
		t.Fatalf("status = %v, want NO_CHANGE", got)
	}
	if fake.count() != 0 {
		t.Fatal("stale start reached Medialore")
	}

	stop := movieEvent(pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP)
	stop.OccurredAt = event.OccurredAt
	if got := status(t, applyOne(t, s, server.URL, stop)); got != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
		t.Fatalf("late stop status = %v, want APPLIED", got)
	}
}

func TestMediaWithoutUsableIDIsRejected(t *testing.T) {
	t.Parallel()
	fake, server := newFakeMedialore(t)
	s := NewServer(server.Client())
	movie := movieEvent(pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_START)
	movie.Media.ExternalIds = map[string]string{"tvdb": "1"}
	episode := episodeEvent(pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP)
	episode.Media.ExternalIds = map[string]string{"tmdb": "62085"}
	for _, event := range []*pluginv1.WatchSyncEvent{movie, episode} {
		if got := status(t, applyOne(t, s, server.URL, event)); got != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED {
			t.Fatalf("status = %v, want REJECTED", got)
		}
	}
	if fake.count() != 0 {
		t.Fatal("unusable media reached Medialore")
	}
}

func TestStatusMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		status     int
		wantResult pluginv1.WatchSyncApplyStatus
		wantFault  pluginv1.WatchSyncFaultCode
	}{
		{http.StatusBadRequest, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, 0},
		{http.StatusInternalServerError, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, 0},
		{http.StatusBadGateway, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, 0},
		{http.StatusTooManyRequests, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, 0},
		{http.StatusUnauthorized, 0, pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL},
		{http.StatusNotFound, 0, pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT},
		{http.StatusFound, 0, pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT},
	}
	for _, tc := range cases {
		fake, server := newFakeMedialore(t)
		fake.status = tc.status
		s := NewServer(server.Client())
		resp := applyOne(t, s, server.URL, movieEvent(pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP))
		if tc.wantFault != 0 {
			if resp.GetFault().GetCode() != tc.wantFault {
				t.Errorf("HTTP %d: connection fault = %v, want %v", tc.status, resp.GetFault(), tc.wantFault)
			}
			continue
		}
		if got := status(t, resp); got != tc.wantResult {
			t.Errorf("HTTP %d: status = %v, want %v", tc.status, got, tc.wantResult)
		}
	}
}

func TestTokenIsPathEscaped(t *testing.T) {
	t.Parallel()
	client, fault := newAPIClient("https://media.example.com/lore/", "a/b?c", nil)
	if fault != nil {
		t.Fatal(fault)
	}
	if got, want := client.webhookURL(), "https://media.example.com/lore/webhook/silo/a%2Fb%3Fc"; got != want {
		t.Fatalf("webhook URL = %q, want %q", got, want)
	}
}

func TestOtherOperationsAreRejected(t *testing.T) {
	t.Parallel()
	_, server := newFakeMedialore(t)
	s := NewServer(server.Client())
	event := movieEvent(pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED)
	if got := status(t, applyOne(t, s, server.URL, event)); got != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED {
		t.Fatalf("status = %v, want REJECTED", got)
	}
}
