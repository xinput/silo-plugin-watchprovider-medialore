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
	// Medialore answers webhooks with an empty body or a short message. More
	// than this is not read.
	maxResponseBytes = 64 << 10
)

// apiClient posts Jellyfin-format webhook payloads to one Medialore user's
// webhook URL. Medialore identifies the user by the token in the path.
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
	u := *c.baseURL
	u.Path = c.baseURL.Path + "/webhook/jellyfin/" + c.token
	u.RawPath = c.baseURL.EscapedPath() + "/webhook/jellyfin/" + url.PathEscape(c.token)
	return u.String()
}

// post sends payload to the webhook. A nil fault means Medialore accepted it.
func (c *apiClient) post(ctx context.Context, payload any) *pluginv1.WatchSyncFault {
	body, err := json.Marshal(payload)
	if err != nil {
		return invalidRequestFault("could not encode the Medialore webhook payload")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.webhookURL(), bytes.NewReader(body))
	if err != nil {
		return invalidRequestFault("could not build the Medialore webhook request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("User-Agent", "silo-plugin-watchprovider-medialore")

	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return temporaryFault("Medialore did not answer in time", 0)
		}
		return temporaryFault("could not reach the Medialore server", 0)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
	return faultForStatus(resp)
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
		return permanentFault("Medialore webhook endpoint not found (HTTP 404); check the server URL")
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
		return invalidRequestFault(fmt.Sprintf("Medialore refused the playback event (HTTP %d)", status))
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
