package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
	query   string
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
	// pages answers GET /state, keyed by "<kind>|<page>".
	pages map[string]string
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
		fake.requests = append(fake.requests, recordedRequest{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, payload: payload})
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/webhook/silo/"+testToken+"/state" && r.Method == http.MethodGet {
			answer, ok := fake.pages[r.URL.Query().Get("kind")+"|"+r.URL.Query().Get("page")]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = io.WriteString(w, answer)
			return
		}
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
	event := movieEvent(pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_ADD_FAVORITE)
	if got := status(t, applyOne(t, s, server.URL, event)); got != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED {
		t.Fatalf("status = %v, want REJECTED", got)
	}
}

func TestMarkWatchedSendsWatched(t *testing.T) {
	t.Parallel()
	fake, server := newFakeMedialore(t)
	s := NewServer(server.Client())
	event := movieEvent(pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED)
	// A mark can be old; it is not live playback, so it is still sent.
	event.OccurredAt = timestamppb.New(time.Date(2025, 1, 2, 3, 4, 0, 0, time.UTC))
	if got := status(t, applyOne(t, s, server.URL, event)); got != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
		t.Fatalf("status = %v, want APPLIED", got)
	}
	sent := fake.last(t).payload
	if sent["event"] != "watched" || sent["completed"] != true || sent["occurred_at"] != "2025-01-02T03:04:00Z" {
		t.Fatalf("payload = %v", sent)
	}
}

func listState(t *testing.T, s *Server, baseURL string, kind pluginv1.WatchSyncRemoteStateKind, page string) *pluginv1.WatchSyncListRemoteStateResponse {
	t.Helper()
	resp, err := s.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
		Context:    authContext(baseURL),
		PageToken:  page,
		PageSize:   2,
		StateKinds: []pluginv1.WatchSyncRemoteStateKind{kind},
	})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestListRemoteStateWatchedPages(t *testing.T) {
	t.Parallel()
	fake, server := newFakeMedialore(t)
	fake.pages = map[string]string{
		"watched|": `{"items": [
			{"key": "movie:tmdb:603", "type": "movie", "title": "The Matrix", "year": 1999,
			 "ids": {"tmdb": "603"}, "watched": {"play_count": 2, "last_watched_at": "2026-12-20T21:00:00+00:00"}},
			{"key": "movie:tmdb:604", "type": "movie", "ids": {"tmdb": "604"},
			 "watched": {"play_count": 1, "last_watched_at": null}}
		], "next_page": "episode:0"}`,
		"watched|episode:0": `{"items": [
			{"key": "episode:tmdb:1668:1:2", "type": "episode", "title": "Friends", "ids": {},
			 "series": {"ids": {"tmdb": "1668"}}, "season": 1, "episode": 2,
			 "watched": {"play_count": 1, "last_watched_at": "2026-12-01T20:00:00+00:00"}}
		], "next_page": null}`,
	}
	s := NewServer(server.Client())
	watched := pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED

	first := listState(t, s, server.URL, watched, "")
	if first.GetFault() != nil {
		t.Fatalf("fault = %v", first.GetFault())
	}
	if !strings.Contains(fake.last(t).query, "limit=2") {
		t.Fatalf("query = %q, want the host's page size", fake.last(t).query)
	}
	if len(first.GetItems()) != 1 || len(first.GetWarnings()) != 1 {
		t.Fatalf("items = %v, warnings = %v; want the undated movie skipped", first.GetItems(), first.GetWarnings())
	}
	movie := first.GetItems()[0]
	if movie.GetProviderItemKey() != "movie:tmdb:603" || movie.GetMedia().GetExternalIds()["tmdb"] != "603" ||
		movie.GetWatched().GetPlayCount() != 2 ||
		!movie.GetWatched().GetLastWatchedAt().AsTime().Equal(time.Date(2026, 12, 20, 21, 0, 0, 0, time.UTC)) {
		t.Fatalf("movie = %v", movie)
	}
	if first.GetNextPageToken() != "episode:0" || first.GetCompleteSnapshot() || first.GetNextCursor() != "" {
		t.Fatalf("page = %v, want a delta continuing at episode:0", first)
	}

	second := listState(t, s, server.URL, watched, first.GetNextPageToken())
	if len(second.GetItems()) != 1 || second.GetNextPageToken() != "" {
		t.Fatalf("second page = %v", second)
	}
	episode := second.GetItems()[0].GetMedia()
	if episode.GetMediaType() != pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE ||
		episode.GetSeriesExternalIds()["tmdb"] != "1668" || episode.GetSeasonNumber() != 1 || episode.GetEpisodeNumber() != 2 {
		t.Fatalf("episode = %v", episode)
	}
}

func TestListRemoteStateProgress(t *testing.T) {
	t.Parallel()
	fake, server := newFakeMedialore(t)
	fake.pages = map[string]string{
		"progress|": `{"items": [
			{"key": "movie:tmdb:603", "type": "movie", "ids": {"tmdb": "603"},
			 "progress": {"percent": 42.5, "paused_at": "2026-12-02T18:30:00+00:00"}},
			{"key": "movie:tmdb:604", "type": "movie", "ids": {"tmdb": "604"},
			 "progress": {"percent": 100, "paused_at": "2026-12-02T18:30:00+00:00"}}
		], "next_page": null}`,
	}
	s := NewServer(server.Client())
	resp := listState(t, s, server.URL, pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_PROGRESS, "")
	if resp.GetFault() != nil || len(resp.GetItems()) != 1 {
		t.Fatalf("resp = %v, want one item", resp)
	}
	progress := resp.GetItems()[0].GetProgress()
	if progress.GetProgressPercent() != 42.5 || progress.GetPausedAt() == nil || resp.GetItems()[0].GetWatched() != nil {
		t.Fatalf("progress = %v", progress)
	}
}

func TestListRemoteStateOldMedialore(t *testing.T) {
	t.Parallel()
	_, server := newFakeMedialore(t)
	s := NewServer(server.Client())
	resp := listState(t, s, server.URL, pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED, "")
	if resp.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT ||
		!strings.Contains(resp.GetFault().GetSafeMessage(), "update Medialore") {
		t.Fatalf("fault = %v", resp.GetFault())
	}
}

func TestListRemoteStateRejectsOtherKinds(t *testing.T) {
	t.Parallel()
	_, server := newFakeMedialore(t)
	s := NewServer(server.Client())
	resp := listState(t, s, server.URL, pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_RATING, "")
	if resp.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST {
		t.Fatalf("fault = %v", resp.GetFault())
	}
}
