// Package provider implements Silo's watch_sync_provider.v1 contract for
// Medialore. It forwards live playback and watched marks to Medialore's Silo
// webhook, which drives Medialore's Now Playing banner and records finished
// watches, and imports Medialore's watch history and resume points.
package provider

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	capabilityID  = "medialore"
	configBaseURL = "medialore.base_url"

	// A start or pause the host delivers this late describes playback that
	// is long over. Sending it would put a stale title in Medialore's Now
	// Playing banner, so it is skipped. Stops are always sent: they carry
	// the finished watch.
	staleLiveEventAge = 10 * time.Minute

	// The host cancels every RPC after two minutes. Work stops this long
	// before the deadline, so the results still reach the host.
	syncBudget         = 90 * time.Second
	syncDeadlineMargin = 5 * time.Second

	// Kinds of Medialore's state endpoint, and the most titles it returns
	// per page.
	stateKindWatched  = "watched"
	stateKindProgress = "progress"
	maxStatePageSize  = 1000
)

// Server serves the WatchSyncProvider service.
type Server struct {
	pluginv1.UnimplementedWatchSyncProviderServer
	http *http.Client
	now  func() time.Time
}

// NewServer returns a Medialore provider that sends requests with
// httpClient, or with a 20-second timeout client when httpClient is nil.
func NewServer(httpClient *http.Client) *Server {
	return &Server{http: httpClient, now: time.Now}
}

// ExchangeAPIKey checks the profile's Medialore URL and webhook token and
// stores both as the connection's credentials.
func (s *Server) ExchangeAPIKey(ctx context.Context, req *pluginv1.WatchSyncExchangeAPIKeyRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	client, fault := s.client(req.GetCapabilityId(), configuredBaseURL(req.GetProviderConfig()), req.GetApiKey())
	if fault != nil {
		return &pluginv1.WatchSyncCredentialResponse{Fault: fault}, nil
	}
	account, fault := checkConnection(ctx, client)
	if fault != nil {
		return &pluginv1.WatchSyncCredentialResponse{Fault: fault}, nil
	}
	return &pluginv1.WatchSyncCredentialResponse{
		Credentials: &pluginv1.WatchSyncCredentials{
			AccessToken:      client.token,
			TokenType:        "Webhook",
			SecretAttributes: map[string]string{configBaseURL: client.baseURL.String()},
		},
		Account: account,
	}, nil
}

// RefreshCredentials re-checks the connection. A Medialore token does not
// expire, so the credentials are returned unchanged.
func (s *Server) RefreshCredentials(ctx context.Context, req *pluginv1.WatchSyncRefreshCredentialsRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	client, fault := s.authenticatedClient(req.GetContext())
	if fault != nil {
		return &pluginv1.WatchSyncCredentialResponse{Fault: fault}, nil
	}
	account, fault := checkConnection(ctx, client)
	if fault != nil {
		return &pluginv1.WatchSyncCredentialResponse{Fault: fault}, nil
	}
	return &pluginv1.WatchSyncCredentialResponse{
		Credentials: cloneCredentials(req.GetContext().GetCredentials()),
		Account:     account,
	}, nil
}

func (s *Server) GetAccount(ctx context.Context, req *pluginv1.WatchSyncGetAccountRequest) (*pluginv1.WatchSyncGetAccountResponse, error) {
	client, fault := s.authenticatedClient(req.GetContext())
	if fault != nil {
		return &pluginv1.WatchSyncGetAccountResponse{Fault: fault}, nil
	}
	account, fault := checkConnection(ctx, client)
	return &pluginv1.WatchSyncGetAccountResponse{Account: account, Fault: fault}, nil
}

// ListRemoteState imports one page of the user's Medialore state: watched
// movies and episodes, or resume points. Medialore lists its whole state on
// every traversal, so each traversal is a delta and keeps no cursor: Silo
// skips titles it already has and never unmarks a title that is missing.
func (s *Server) ListRemoteState(ctx context.Context, req *pluginv1.WatchSyncListRemoteStateRequest) (*pluginv1.WatchSyncListRemoteStateResponse, error) {
	client, fault := s.authenticatedClient(req.GetContext())
	if fault != nil {
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: fault}, nil
	}
	kind, fault := stateKind(req.GetStateKinds())
	if fault != nil {
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: fault}, nil
	}
	limit := int(req.GetPageSize())
	if limit < 1 || limit > maxStatePageSize {
		limit = maxStatePageSize
	}

	ctx, cancel := context.WithTimeout(ctx, defaultRequestTimeout)
	defer cancel()
	page, fault := client.state(ctx, kind, req.GetPageToken(), limit)
	if fault != nil {
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: fault}, nil
	}

	response := &pluginv1.WatchSyncListRemoteStateResponse{
		Items: make([]*pluginv1.WatchSyncRemoteState, 0, len(page.Items)),
	}
	skipped := 0
	for _, item := range page.Items {
		state := remoteState(item, kind)
		if state == nil {
			skipped++
			continue
		}
		response.Items = append(response.Items, state)
	}
	if skipped > 0 {
		response.Warnings = append(response.Warnings,
			fmt.Sprintf("Skipped %d Medialore titles without a usable id or date", skipped))
	}
	if page.NextPage != nil && *page.NextPage != "" {
		if *page.NextPage == req.GetPageToken() {
			return &pluginv1.WatchSyncListRemoteStateResponse{
				Fault: permanentFault("Medialore returned the same page twice"),
			}, nil
		}
		response.NextPageToken = *page.NextPage
	}
	return response, nil
}

// stateKind returns the Medialore kind for the state family the host asks
// for. The host asks for one family per traversal.
func stateKind(kinds []pluginv1.WatchSyncRemoteStateKind) (string, *pluginv1.WatchSyncFault) {
	if len(kinds) == 0 {
		return stateKindWatched, nil
	}
	if len(kinds) > 1 {
		return "", invalidRequestFault("Medialore lists one state kind at a time")
	}
	switch kinds[0] {
	case pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED:
		return stateKindWatched, nil
	case pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_PROGRESS:
		return stateKindProgress, nil
	default:
		return "", invalidRequestFault("Medialore imports watched state and resume points only")
	}
}

// remoteState converts one Medialore title, or returns nil when Silo could
// not use it.
func remoteState(item stateItem, kind string) *pluginv1.WatchSyncRemoteState {
	key := strings.TrimSpace(item.Key)
	if key == "" {
		return nil
	}
	media := &pluginv1.WatchSyncMedia{
		Title:       item.Title,
		ExternalIds: externalIDs(item.IDs),
	}
	switch item.Type {
	case "movie":
		media.MediaType = pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE
		media.Year = item.Year
		if len(media.ExternalIds) == 0 {
			return nil
		}
	case "episode":
		media.MediaType = pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE
		if item.Series != nil {
			media.SeriesTitle = item.Series.Title
			media.SeriesExternalIds = externalIDs(item.Series.IDs)
		}
		if item.Season != nil && item.Episode != nil {
			media.SeasonNumber = *item.Season
			media.EpisodeNumber = *item.Episode
		}
		hasSeriesMatch := len(media.SeriesExternalIds) > 0 && media.EpisodeNumber > 0
		if !hasSeriesMatch && len(media.ExternalIds) == 0 {
			return nil
		}
	default:
		return nil
	}

	state := &pluginv1.WatchSyncRemoteState{ProviderItemKey: key, Media: media}
	switch kind {
	case stateKindWatched:
		at := parseTime(item.Watched.lastWatchedAt())
		if item.Watched == nil || item.Watched.PlayCount < 1 || at == nil {
			return nil
		}
		state.Watched = &pluginv1.WatchSyncRemoteWatchedState{
			PlayCount:     item.Watched.PlayCount,
			LastWatchedAt: at,
		}
	case stateKindProgress:
		if item.Progress == nil {
			return nil
		}
		at := parseTime(item.Progress.PausedAt)
		percent := item.Progress.Percent
		if at == nil || math.IsNaN(percent) || percent <= 0 || percent >= 100 {
			return nil
		}
		state.Progress = &pluginv1.WatchSyncRemoteProgressState{
			ProgressPercent: percent,
			PausedAt:        at,
		}
	}
	return state
}

func (w *stateWatched) lastWatchedAt() string {
	if w == nil {
		return ""
	}
	return w.LastWatchedAt
}

func parseTime(value string) *timestamppb.Timestamp {
	parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
	if err != nil {
		return nil
	}
	return timestamppb.New(parsed)
}

// ApplyEvents sends each playback or mark-watched event to Medialore in
// order, one webhook per event.
func (s *Server) ApplyEvents(ctx context.Context, req *pluginv1.WatchSyncApplyEventsRequest) (*pluginv1.WatchSyncApplyEventsResponse, error) {
	client, fault := s.authenticatedClient(req.GetContext())
	if fault != nil {
		return &pluginv1.WatchSyncApplyEventsResponse{Fault: fault}, nil
	}
	budget := syncBudget
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)-syncDeadlineMargin)
	}
	ctx, cancel := context.WithTimeout(ctx, max(budget, 0))
	defer cancel()

	events := req.GetEvents()
	response := &pluginv1.WatchSyncApplyEventsResponse{
		Results: make([]*pluginv1.WatchSyncApplyResult, 0, len(events)),
	}
	for index, event := range events {
		if ctx.Err() != nil {
			for _, deferred := range events[index:] {
				response.Results = append(response.Results, retry(deferred.GetEventId(),
					temporaryFault("Medialore sync time limit reached; the event will be retried", 0)))
			}
			break
		}
		result, connectionFault := s.applyEvent(ctx, client, event)
		if connectionFault != nil {
			return &pluginv1.WatchSyncApplyEventsResponse{Fault: connectionFault}, nil
		}
		response.Results = append(response.Results, result)
	}
	return response, nil
}

// applyEvent returns the event's result, or a fault that applies to the whole
// connection, such as a revoked token.
func (s *Server) applyEvent(ctx context.Context, client *apiClient, event *pluginv1.WatchSyncEvent) (*pluginv1.WatchSyncApplyResult, *pluginv1.WatchSyncFault) {
	id := event.GetEventId()
	if s.isStaleLiveEvent(event) {
		return noChange(id), nil
	}
	payload, reason := buildScrobblePayload(event)
	if reason != "" {
		return rejected(id, invalidRequestFault(reason)), nil
	}
	result, fault := client.post(ctx, payload)
	switch {
	case fault == nil && result.Status == "duplicate":
		return noChange(id), nil
	case fault == nil:
		return applied(id), nil
	case fault.GetCode() == pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL,
		fault.GetCode() == pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT:
		return nil, fault
	case fault.GetCode() == pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
		fault.GetCode() == pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED:
		return retry(id, fault), nil
	default:
		return rejected(id, fault), nil
	}
}

func (s *Server) isStaleLiveEvent(event *pluginv1.WatchSyncEvent) bool {
	switch event.GetOperation() {
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_START,
		pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_PAUSE:
	default:
		return false
	}
	occurred := event.GetOccurredAt()
	if occurred == nil || !occurred.IsValid() {
		return false
	}
	return s.clock().Sub(occurred.AsTime()) > staleLiveEventAge
}

func (s *Server) clock() time.Time {
	if s.now == nil {
		return time.Now()
	}
	return s.now()
}

// checkConnection asks Medialore which user the token belongs to.
func checkConnection(ctx context.Context, client *apiClient) (*pluginv1.WatchSyncAccount, *pluginv1.WatchSyncFault) {
	ctx, cancel := context.WithTimeout(ctx, defaultRequestTimeout)
	defer cancel()
	info, fault := client.account(ctx)
	if fault != nil {
		return nil, fault
	}
	username := strings.TrimSpace(info.Username)
	if username == "" {
		return nil, permanentFault("Medialore did not name the account; check the server URL")
	}
	return &pluginv1.WatchSyncAccount{
		// One Medialore server can have several users, and one Silo
		// install can connect to several servers.
		ExternalSubject: client.baseURL.Host + client.baseURL.Path + "/" + username,
		Username:        username,
		DisplayName:     username,
		ProfileUrl:      client.baseURL.String(),
	}, nil
}

func configuredBaseURL(config *pluginv1.WatchSyncProviderConfig) string {
	if config == nil {
		return ""
	}
	if value := strings.TrimSpace(config.GetValues()[configBaseURL]); value != "" {
		return value
	}
	return strings.TrimSpace(config.GetSecretValues()[configBaseURL])
}

func (s *Server) authenticatedClient(auth *pluginv1.WatchSyncAuthenticatedContext) (*apiClient, *pluginv1.WatchSyncFault) {
	if auth == nil || auth.GetCredentials() == nil {
		return nil, invalidRequestFault("Medialore credentials are required")
	}
	baseURL := strings.TrimSpace(auth.GetCredentials().GetSecretAttributes()[configBaseURL])
	if baseURL == "" {
		baseURL = configuredBaseURL(auth.GetProviderConfig())
	}
	return s.client(auth.GetCapabilityId(), baseURL, auth.GetCredentials().GetAccessToken())
}

func (s *Server) client(capability, baseURL, token string) (*apiClient, *pluginv1.WatchSyncFault) {
	if capability != capabilityID {
		return nil, invalidRequestFault("Unknown Medialore capability")
	}
	return newAPIClient(baseURL, token, s.http)
}

func cloneCredentials(value *pluginv1.WatchSyncCredentials) *pluginv1.WatchSyncCredentials {
	if value == nil {
		return nil
	}
	attributes := make(map[string]string, len(value.GetSecretAttributes()))
	for key, item := range value.GetSecretAttributes() {
		attributes[key] = item
	}
	return &pluginv1.WatchSyncCredentials{
		AccessToken:      value.GetAccessToken(),
		RefreshToken:     value.GetRefreshToken(),
		ExpiresAt:        value.GetExpiresAt(),
		TokenType:        value.GetTokenType(),
		Scopes:           append([]string(nil), value.GetScopes()...),
		SecretAttributes: attributes,
	}
}

func applied(id string) *pluginv1.WatchSyncApplyResult {
	return &pluginv1.WatchSyncApplyResult{EventId: id, Status: pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED}
}

func noChange(id string) *pluginv1.WatchSyncApplyResult {
	return &pluginv1.WatchSyncApplyResult{EventId: id, Status: pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE}
}

func retry(id string, fault *pluginv1.WatchSyncFault) *pluginv1.WatchSyncApplyResult {
	return &pluginv1.WatchSyncApplyResult{EventId: id, Status: pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY, Fault: fault}
}

func rejected(id string, fault *pluginv1.WatchSyncFault) *pluginv1.WatchSyncApplyResult {
	return &pluginv1.WatchSyncApplyResult{EventId: id, Status: pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED, Fault: fault}
}
