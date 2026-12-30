// Package provider implements Silo's watch_sync_provider.v1 contract for
// Medialore. It forwards live playback to Medialore's Jellyfin webhook, which
// drives Medialore's Now Playing banner and records finished watches.
package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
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

// ListRemoteState is not supported: Medialore offers no API to read watch
// history back, and the manifest advertises no import.
func (s *Server) ListRemoteState(context.Context, *pluginv1.WatchSyncListRemoteStateRequest) (*pluginv1.WatchSyncListRemoteStateResponse, error) {
	return &pluginv1.WatchSyncListRemoteStateResponse{
		Fault: invalidRequestFault("Medialore does not support importing state"),
	}, nil
}

// ApplyEvents sends each playback event to Medialore in order, one webhook
// per event.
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
	fault := client.post(ctx, payload)
	switch {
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

// checkConnection sends an event Medialore ignores. Medialore checks the
// token first, so a 200 proves the URL and token are right.
func checkConnection(ctx context.Context, client *apiClient) (*pluginv1.WatchSyncAccount, *pluginv1.WatchSyncFault) {
	ctx, cancel := context.WithTimeout(ctx, defaultRequestTimeout)
	defer cancel()
	if fault := client.post(ctx, jellyfinPayload{Event: eventConnectionCheck}); fault != nil {
		return nil, fault
	}
	return accountFor(client), nil
}

// accountFor describes the connection. Medialore's webhook does not reveal
// the username, so the subject is derived from the server and token: it is
// stable for one connection and changes when the token is regenerated.
func accountFor(client *apiClient) *pluginv1.WatchSyncAccount {
	sum := sha256.Sum256([]byte(client.baseURL.String() + "\x00" + client.token))
	host := client.baseURL.Host
	return &pluginv1.WatchSyncAccount{
		ExternalSubject: "medialore-" + hex.EncodeToString(sum[:12]),
		DisplayName:     "Medialore (" + host + ")",
		ProfileUrl:      client.baseURL.String(),
	}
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
