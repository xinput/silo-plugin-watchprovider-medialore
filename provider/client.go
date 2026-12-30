package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

const (
	defaultRequestTimeout = 20 * time.Second
	// Medialore answers an event with a small JSON object. More than this is
	// not read.
	maxResponseBytes = 64 << 10
	// A page of imported state holds up to maxStatePageSize titles.
	maxStateResponseBytes = 8 << 20
)

// apiClient talks to one Medialore user's Silo webhook URL. Medialore
// identifies the user by the token in the path.
type apiClient struct {
	baseURL *url.URL
	token   string
	http    *http.Client
}

func newAPIClient(rawBaseURL, token string, httpClient *http.Client) (*apiClient, *pluginv1.WatchSyncFault) {
	rawBaseURL = strings.TrimSpace(rawBaseURL)
	if rawBaseURL == "" {
		return nil, invalidRequestFault("Medialore server URL is required")
	}
	parsed, err := url.Parse(rawBaseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, invalidRequestFault("Medialore server URL must be an absolute http or https URL")
	}
	if parsed.User != nil {
		return nil, invalidRequestFault("Medialore server URL must not contain credentials")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, invalidRequestFault("Medialore server URL must not contain a query or fragment")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = ""
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, invalidRequestFault("Medialore webhook token is required")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultRequestTimeout}
	}
	// A redirect would turn the POST into a GET, which Medialore answers
	// with 405. Report it instead so the operator fixes the URL.
	noRedirect := *httpClient
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &apiClient{baseURL: parsed, token: token, http: &noRedirect}, nil
}

func (c *apiClient) webhookURL() string {
	return c.endpoint("", nil)
}

// stateURL is where Medialore lists watch state for Silo to import.
func (c *apiClient) stateURL(query url.Values) string {
	return c.endpoint("/state", query)
}

func (c *apiClient) endpoint(suffix string, query url.Values) string {
	u := *c.baseURL
	u.Path = c.baseURL.Path + "/webhook/silo/" + c.token + suffix
	u.RawPath = c.baseURL.EscapedPath() + "/webhook/silo/" + url.PathEscape(c.token) + suffix
	u.RawQuery = query.Encode()
	return u.String()
}

// webhookResult is Medialore's answer to an event.
type webhookResult struct {
	// "applied", or "duplicate" for an event id Medialore already applied.
	Status string `json:"status"`
}

// accountInfo is Medialore's answer to GET on the webhook URL.
type accountInfo struct {
	Username string `json:"username"`
	Version  string `json:"version"`
}

// post sends one event. A nil fault means Medialore accepted it.
func (c *apiClient) post(ctx context.Context, payload any) (webhookResult, *pluginv1.WatchSyncFault) {
	var result webhookResult
	body, err := json.Marshal(payload)
	if err != nil {
		return result, invalidRequestFault("could not encode the Medialore webhook payload")
	}
	fault := c.do(ctx, http.MethodPost, c.webhookURL(), bytes.NewReader(body), &result, maxResponseBytes)
	return result, fault
}

// statePage is Medialore's answer to GET <webhook URL>/state.
type statePage struct {
	Items    []stateItem `json:"items"`
	NextPage *string     `json:"next_page"`
}

type stateItem struct {
	Key      string            `json:"key"`
	Type     string            `json:"type"`
	Title    string            `json:"title"`
	Year     int32             `json:"year"`
	IDs      map[string]string `json:"ids"`
	Series   *siloSeries       `json:"series"`
	Season   *int32            `json:"season"`
	Episode  *int32            `json:"episode"`
	Watched  *stateWatched     `json:"watched"`
	Progress *stateProgress    `json:"progress"`
}

type stateWatched struct {
	PlayCount     int32  `json:"play_count"`
	LastWatchedAt string `json:"last_watched_at"`
}

type stateProgress struct {
	Percent  float64 `json:"percent"`
	PausedAt string  `json:"paused_at"`
}

// state reads one page of the user's watch state of the given kind
// ("watched" or "progress").
func (c *apiClient) state(ctx context.Context, kind, page string, limit int) (statePage, *pluginv1.WatchSyncFault) {
	var result statePage
	query := url.Values{"kind": {kind}, "limit": {strconv.Itoa(limit)}}
	if page != "" {
		query.Set("page", page)
	}
	fault := c.do(ctx, http.MethodGet, c.stateURL(query), nil, &result, maxStateResponseBytes)
	if fault != nil && strings.Contains(fault.GetSafeMessage(), "HTTP 404") {
		fault = permanentFault("Medialore has no Silo import endpoint (HTTP 404); update Medialore")
	}
	return result, fault
}

// account checks the token and returns the Medialore user it belongs to.
func (c *apiClient) account(ctx context.Context) (accountInfo, *pluginv1.WatchSyncFault) {
	var info accountInfo
	fault := c.do(ctx, http.MethodGet, c.webhookURL(), nil, &info, maxResponseBytes)
	return info, fault
}

func (c *apiClient) do(ctx context.Context, method, target string, body io.Reader, out any, limit int64) *pluginv1.WatchSyncFault {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return invalidRequestFault("could not build the Medialore webhook request")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "silo-plugin-watchprovider-medialore")

	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return temporaryFault("Medialore did not answer in time", 0)
		}
		return temporaryFault("could not reach the Medialore server", 0)
	}
	defer func() { _ = resp.Body.Close() }()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, limit))
	if fault := faultForStatus(resp); fault != nil {
		return fault
	}
	if readErr != nil {
		return temporaryFault("could not read Medialore's answer", 0)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return permanentFault("Medialore's answer is not JSON; check the server URL")
	}
	return nil
}

func faultForStatus(resp *http.Response) *pluginv1.WatchSyncFault {
	status := resp.StatusCode
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return &pluginv1.WatchSyncFault{
			Code:        pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL,
			SafeMessage: "Medialore did not accept the webhook token",
		}
	case status == http.StatusNotFound:
		return permanentFault("Medialore Silo webhook not found (HTTP 404); check the server URL and update Medialore")
	case status >= 300 && status < 400:
		return permanentFault(fmt.Sprintf("Medialore server redirected the request (HTTP %d); enter the final URL", status))
	case status == http.StatusTooManyRequests:
		return &pluginv1.WatchSyncFault{
			Code:        pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED,
			SafeMessage: "Medialore rate-limited the request (HTTP 429)",
			RetryAfter:  retryAfter(resp.Header.Get("Retry-After")),
		}
	case status == http.StatusBadRequest || status == http.StatusMethodNotAllowed ||
		status == http.StatusRequestEntityTooLarge || status == http.StatusUnprocessableEntity:
		return invalidRequestFault(fmt.Sprintf("Medialore refused the request (HTTP %d)", status))
	default:
		return temporaryFault(fmt.Sprintf("Medialore answered HTTP %d", status), 0)
	}
}

func retryAfter(value string) *durationpb.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return durationpb.New(time.Minute)
	}
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
		return durationpb.New(time.Duration(seconds) * time.Second)
	}
	if at, err := http.ParseTime(value); err == nil {
		if wait := time.Until(at); wait > 0 {
			return durationpb.New(wait)
		}
	}
	return durationpb.New(time.Minute)
}

func invalidRequestFault(message string) *pluginv1.WatchSyncFault {
	return &pluginv1.WatchSyncFault{
		Code:        pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST,
		SafeMessage: message,
	}
}

func permanentFault(message string) *pluginv1.WatchSyncFault {
	return &pluginv1.WatchSyncFault{
		Code:        pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT,
		SafeMessage: message,
	}
}

func temporaryFault(message string, after time.Duration) *pluginv1.WatchSyncFault {
	fault := &pluginv1.WatchSyncFault{
		Code:        pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
		SafeMessage: message,
	}
	if after > 0 {
		fault.RetryAfter = durationpb.New(after)
	}
	return fault
}
