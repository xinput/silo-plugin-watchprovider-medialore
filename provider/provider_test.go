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

// fakeMedialore answers like Medialore's Jellyfin webhook: 401 for an unknown
// token, then the status the test chooses.
type fakeMedialore struct {
	mu       sync.Mutex
	status   int
	requests []recordedRequest
}

func newFakeMedialore(t *testing.T) (*fakeMedialore, *httptest.Server) {
	t.Helper()
	fake := &fakeMedialore{status: http.StatusOK}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		fake.mu.Lock()
		fake.requests = append(fake.requests, recordedRequest{method: r.Method, path: r.URL.Path, payload: payload})
		status := fake.status
		fake.mu.Unlock()
		if r.URL.Path != "/webhook/jellyfin/"+testToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(status)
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
		EventId:         "evt-1",
		Operation:       op,
		OccurredAt:      timestamppb.Now(),
		PositionSeconds: 600,
		DurationSeconds: 6000,
		Media: &pluginv1.WatchSyncMedia{
			MediaItemId: "item-1",
			MediaType:   pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE,
			Title:       "Independence Day",
			Year:        1996,
			ExternalIds: map[string]string{"tmdb": "602", "imdb": "tt0116629"},
		},
	}
}

func episodeEvent(op pluginv1.WatchSyncOperation) *pluginv1.WatchSyncEvent {
	return &pluginv1.WatchSyncEvent{
		EventId:         "evt-2",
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
	if resp.GetAccount().GetExternalSubject() == "" {
		t.Fatal("account has no external subject")
	}
	req := fake.last(t)
	if req.method != http.MethodPost || req.payload["Event"] != eventConnectionCheck {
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

func TestScrobbleStartSendsJellyfinPlay(t *testing.T) {
	t.Parallel()
	fake, server := newFakeMedialore(t)
	s := NewServer(server.Client())
	resp := applyOne(t, s, server.URL, movieEvent(pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_START))
	if got := status(t, resp); got != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED {
		t.Fatalf("status = %v", got)
	}
	p := fake.last(t).payload
	if p["Event"] != "Play" {
		t.Fatalf("Event = %v", p["Event"])
	}
	item := p["Item"].(map[string]any)
	if item["Type"] != "Movie" || item["Name"] != "Independence Day" {
		t.Fatalf("item = %v", item)
	}
	ids := item["ProviderIds"].(map[string]any)
	if ids["Tmdb"] != "602" || ids["Imdb"] != "tt0116629" {
		t.Fatalf("ProviderIds = %v", ids)
	}
	if item["RunTimeTicks"].(float64) != 6000*ticksPerSecond {
		t.Fatalf("RunTimeTicks = %v", item["RunTimeTicks"])
	}
	userData := item["UserData"].(map[string]any)
	if userData["Played"] != false {
		t.Fatalf("Play marked as played: %v", userData)
	}
	session := p["Session"].(map[string]any)
	if session["DeviceName"] != "Silo" || session["PlayState"].(map[string]any)["PositionTicks"].(float64) != 600*ticksPerSecond {
		t.Fatalf("session = %v", session)
	}
}

func TestScrobblePauseSendsPause(t *testing.T) {
	t.Parallel()
	fake, server := newFakeMedialore(t)
	s := NewServer(server.Client())
	status(t, applyOne(t, s, server.URL, movieEvent(pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_PAUSE)))
	p := fake.last(t).payload
	if p["Event"] != "Pause" || p["Session"].(map[string]any)["PlayState"].(map[string]any)["IsPaused"] != true {
		t.Fatalf("payload = %v", p)
	}
}

func TestCompletedStopIsPlayedWithoutResumePosition(t *testing.T) {
	t.Parallel()
	fake, server := newFakeMedialore(t)
	s := NewServer(server.Client())
	status(t, applyOne(t, s, server.URL, episodeEvent(pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP)))
	p := fake.last(t).payload
	if p["Event"] != "Stop" {
		t.Fatalf("Event = %v", p["Event"])
	}
	item := p["Item"].(map[string]any)
	if item["Type"] != "Episode" || item["SeriesName"] != "The King of Queens" ||
		item["ParentIndexNumber"].(float64) != 1 || item["IndexNumber"].(float64) != 1 {
		t.Fatalf("item = %v", item)
	}
	userData := item["UserData"].(map[string]any)
	if userData["Played"] != true || userData["PlaybackPositionTicks"].(float64) != 0 {
		t.Fatalf("UserData = %v, want played with no resume position", userData)
	}
	series := p["Series"].(map[string]any)["ProviderIds"].(map[string]any)
	if series["Tvdb"] != "73641" || series["Tmdb"] != "2708" {
		t.Fatalf("series ids = %v", series)
	}
}

func TestUnfinishedStopKeepsResumePosition(t *testing.T) {
	t.Parallel()
	fake, server := newFakeMedialore(t)
	s := NewServer(server.Client())
	event := movieEvent(pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP)
	status(t, applyOne(t, s, server.URL, event))
	userData := fake.last(t).payload["Item"].(map[string]any)["UserData"].(map[string]any)
	if userData["Played"] != false || userData["PlaybackPositionTicks"].(float64) != 600*ticksPerSecond {
		t.Fatalf("UserData = %v", userData)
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
	if len(fake.requests) != 0 {
		t.Fatalf("stale start reached Medialore: %v", fake.requests)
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
		resp := applyOne(t, s, server.URL, event)
		if got := status(t, resp); got != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED {
			t.Fatalf("status = %v, want REJECTED", got)
		}
	}
	if len(fake.requests) != 0 {
		t.Fatalf("unusable media reached Medialore: %v", fake.requests)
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
	if got, want := client.webhookURL(), "https://media.example.com/lore/webhook/jellyfin/a%2Fb%3Fc"; got != want {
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
