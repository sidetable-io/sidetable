// Package gcp reads inventory data from Google Cloud REST APIs.
//
// The client only ever sends GET requests: sidetable cannot change anything in
// your Google Cloud environment, whatever permissions its credentials have.
package gcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sidetable-io/sidetable/internal/auth"
)

// Default API endpoints. Tests replace them.
var defaultEndpoints = map[string]string{
	"crm":        "https://cloudresourcemanager.googleapis.com/v3",
	"compute":    "https://compute.googleapis.com/compute/v1",
	"storage":    "https://storage.googleapis.com/storage/v1",
	"monitoring": "https://monitoring.googleapis.com/v3",
}

// Client is a small read-only REST client for Google Cloud APIs.
type Client struct {
	HTTP      *http.Client
	Tokens    *auth.Source
	UserAgent string
	// Endpoints overrides API base URLs (keys: crm, compute, storage, monitoring).
	Endpoints map[string]string
	// MaxRetries for 429 and 5xx responses.
	MaxRetries int
}

func (c *Client) endpoint(api string) string {
	if e, ok := c.Endpoints[api]; ok {
		return e
	}
	return defaultEndpoints[api]
}

// APIError is a non-2xx response from a Google API.
type APIError struct {
	Status  int
	Code    string // e.g. PERMISSION_DENIED
	Reason  string // e.g. SERVICE_DISABLED
	Message string
}

func (e *APIError) Error() string {
	msg := e.Message
	if len(msg) > 300 {
		msg = msg[:300] + "..."
	}
	return fmt.Sprintf("HTTP %d %s: %s", e.Status, e.Code, msg)
}

// IsServiceDisabled reports whether err means the API is not enabled in the project.
func IsServiceDisabled(err error) bool {
	var ae *APIError
	if !errors.As(err, &ae) {
		return false
	}
	r := strings.ToUpper(ae.Reason)
	m := strings.ToLower(ae.Message)
	return r == "SERVICE_DISABLED" || r == "ACCESSNOTCONFIGURED" ||
		strings.Contains(m, "has not been used in project") || strings.Contains(m, "it is disabled")
}

// IsPermissionDenied reports a 403 that is not a disabled API.
func IsPermissionDenied(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusForbidden && !IsServiceDisabled(err)
}

// IsNotFound reports a 404.
func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

func parseAPIError(status int, body []byte) *APIError {
	ae := &APIError{Status: status}
	var env struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Status  string `json:"status"`
			Errors  []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
			Details []struct {
				Type   string `json:"@type"`
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && env.Error.Message != "" {
		ae.Message = env.Error.Message
		ae.Code = env.Error.Status
		for _, d := range env.Error.Details {
			if d.Reason != "" {
				ae.Reason = d.Reason
			}
		}
		if ae.Reason == "" && len(env.Error.Errors) > 0 {
			ae.Reason = env.Error.Errors[0].Reason
		}
	} else {
		ae.Message = strings.TrimSpace(string(body))
	}
	if ae.Code == "" {
		ae.Code = http.StatusText(status)
	}
	return ae
}

// Get fetches rawURL with query params and decodes the JSON response into out.
func (c *Client) Get(ctx context.Context, rawURL string, params url.Values, out any) error {
	u := rawURL
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	maxRetries := c.MaxRetries
	if maxRetries == 0 {
		maxRetries = 5
	}
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			wait := backoff(attempt, lastErr)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		body, err := c.do(ctx, u)
		if err == nil {
			if out == nil {
				return nil
			}
			if err := json.Unmarshal(body, out); err != nil {
				return fmt.Errorf("decoding %s: %w", rawURL, err)
			}
			return nil
		}
		lastErr = err
		if !retryable(err) || ctx.Err() != nil {
			return err
		}
	}
	return lastErr
}

type retryAfterError struct {
	*APIError
	after time.Duration
}

func (c *Client) do(ctx context.Context, u string) ([]byte, error) {
	tok, err := c.Tokens.Token(ctx)
	if err != nil {
		return nil, fmt.Errorf("getting access token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	if c.Tokens.QuotaProject != "" {
		req.Header.Set("x-goog-user-project", c.Tokens.QuotaProject)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return body, nil
	}
	ae := parseAPIError(resp.StatusCode, body)
	if s := resp.Header.Get("Retry-After"); s != "" {
		if secs, err := strconv.Atoi(s); err == nil {
			return nil, &retryAfterError{APIError: ae, after: time.Duration(secs) * time.Second}
		}
	}
	return nil, ae
}

func retryable(err error) bool {
	var ra *retryAfterError
	if errors.As(err, &ra) {
		return true
	}
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status == 429 || ae.Status >= 500
	}
	// Network errors.
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func backoff(attempt int, err error) time.Duration {
	var ra *retryAfterError
	if errors.As(err, &ra) && ra.after > 0 && ra.after < 2*time.Minute {
		return ra.after
	}
	d := time.Duration(1<<uint(attempt-1)) * time.Second
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d + time.Duration(rand.Int63n(int64(d/2)+1))
}

// List calls a paginated list endpoint. page decodes one response body and
// returns its nextPageToken.
func (c *Client) List(ctx context.Context, rawURL string, params url.Values, tokenParam string,
	page func(body json.RawMessage) (next string, err error)) error {
	if params == nil {
		params = url.Values{}
	}
	if tokenParam == "" {
		tokenParam = "pageToken"
	}
	seen := map[string]bool{}
	for {
		var raw json.RawMessage
		if err := c.Get(ctx, rawURL, params, &raw); err != nil {
			return err
		}
		next, err := page(raw)
		if err != nil {
			return err
		}
		if next == "" || seen[next] {
			return nil
		}
		seen[next] = true
		params.Set(tokenParam, next)
	}
}

// lastSegment returns the part after the final "/" of a resource URL.
func lastSegment(s string) string {
	if i := strings.LastIndex(s, "/"); i >= 0 {
		return s[i+1:]
	}
	return s
}

func parseInt(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}
