// Package gitlab is a small client of GitLab's REST API v4 for linters and
// bots that work on merge requests: the transport, with retries the caller
// chooses, and the endpoints such tools use. Standard library only.
//
// The token goes only into the PRIVATE-TOKEN header and is replaced by ***
// in every error. A project is named by its numeric id or its full path, as
// the API takes both.
package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Token returns the access token for the next request.
type Token func() (string, error)

// StaticToken is a token given once.
func StaticToken(t string) Token {
	return func() (string, error) { return t, nil }
}

// FileToken reads the token from a file on every request: a mounted secret
// that appears after the start or is rotated takes effect without a restart.
func FileToken(path string) Token {
	return func() (string, error) {
		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("reading the token: %w", err)
		}
		t := strings.TrimSpace(string(b))
		if t == "" {
			return "", fmt.Errorf("reading the token: %s is empty", path)
		}
		return t, nil
	}
}

// Retry says which requests are tried again, and when. A request is tried
// again when GitLab did not answer, or answered with 429 or 5xx.
type Retry struct {
	// Delays are the pauses before each retry; none means no retries.
	Delays []time.Duration
	// Writes retries POST, PUT and DELETE as well as GET. A retried write may
	// land twice when GitLab wrote it and the answer was lost: callers that
	// cannot take that check afterwards.
	Writes bool
	// MaxRetryAfter, when positive, lets GitLab's Retry-After (seconds or an
	// HTTP date) replace the planned pause, up to this long.
	MaxRetryAfter time.Duration
}

// DefaultRetry tries a GET three times, after one and two seconds.
var DefaultRetry = Retry{Delays: []time.Duration{time.Second, 2 * time.Second}}

// Client calls the REST API of one GitLab instance. The zero values of the
// optional fields work: http.DefaultClient, no retries, no log, a timer.
type Client struct {
	// API is the root of the REST API, such as https://gitlab.com/api/v4
	// (CI_API_V4_URL in a pipeline).
	API   string
	Token Token
	HTTP  *http.Client
	Retry Retry
	// Logf, if set, gets one line before each retry.
	Logf func(format string, args ...any)
	// Sleep waits before a retry; nil waits on a timer the context cuts short.
	Sleep func(ctx context.Context, d time.Duration) error
}

// New returns a client for the GitLab instance at instanceURL, such as
// https://gitlab.com, with DefaultRetry and a 30-second timeout.
func New(instanceURL string, token Token) *Client {
	return &Client{
		API:   strings.TrimRight(instanceURL, "/") + "/api/v4",
		Token: token,
		HTTP:  &http.Client{Timeout: 30 * time.Second},
		Retry: DefaultRetry,
	}
}

// APIError is a request that failed: the status GitLab answered, or, with
// Status 0, no answer at all. The token is scrubbed from it.
type APIError struct {
	Method, Path string
	Status       int
	// Detail is the start of GitLab's answer, or what went wrong on the way.
	Detail string
	// Attempts is how many times the request was sent.
	Attempts int
	// Err is the error of a request that got no answer.
	Err error
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("%s %s: %s", e.Method, e.Path, e.Detail)
	if e.Status > 0 {
		s = fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Detail)
	}
	if e.Attempts > 1 {
		s += fmt.Sprintf(" (after %d attempts)", e.Attempts)
	}
	return s
}

func (e *APIError) Unwrap() error { return e.Err }

// retryable: no answer, 429 or 5xx may go differently next time.
func (e *APIError) retryable() bool {
	return e.Status == 0 || e.Status == http.StatusTooManyRequests || e.Status/100 == 5
}

// IsNotFound says whether err is GitLab's 404.
func IsNotFound(err error) bool {
	return HasStatus(err, http.StatusNotFound)
}

// HasStatus says whether err is GitLab's answer with one of the statuses.
func HasStatus(err error, status ...int) bool {
	var e *APIError
	if !errors.As(err, &e) {
		return false
	}
	for _, s := range status {
		if e.Status == s {
			return true
		}
	}
	return false
}

// maxAnswer caps what is read of one answer.
const maxAnswer = 32 << 20

// Do sends one request and decodes GitLab's JSON answer into out, if out is
// not nil; a *[]byte gets the answer as it is. path is relative to API and
// may carry a query; query is added to it. The answer's headers come back,
// for pagination. Requests are retried as c.Retry says.
func (c *Client) Do(ctx context.Context, method, path string, query url.Values, in, out any) (http.Header, error) {
	var data []byte
	if in != nil {
		var err error
		if data, err = json.Marshal(in); err != nil {
			return nil, fmt.Errorf("%s %s: %w", method, path, err)
		}
	}
	u := c.API + path
	if len(query) > 0 {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		u += sep + query.Encode()
	}
	retry := method == http.MethodGet || c.Retry.Writes
	for attempt := 0; ; attempt++ {
		h, err := c.try(ctx, method, path, u, data, out)
		var api *APIError
		if !errors.As(err, &api) {
			return h, err
		}
		api.Attempts = attempt + 1
		if !retry || !api.retryable() || attempt >= len(c.Retry.Delays) || ctx.Err() != nil {
			return h, err
		}
		delay := c.retryDelay(c.Retry.Delays[attempt], h)
		if c.Logf != nil {
			c.Logf("%v; retrying in %s", err, delay)
		}
		if err := c.sleep(ctx, delay); err != nil {
			return nil, err
		}
	}
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// retryDelay is the pause before the next attempt: GitLab's Retry-After when
// the client honours it and GitLab said one, else the planned delay.
func (c *Client) retryDelay(planned time.Duration, h http.Header) time.Duration {
	limit := c.Retry.MaxRetryAfter
	v := strings.TrimSpace(h.Get("Retry-After"))
	if limit <= 0 || v == "" {
		return planned
	}
	d := planned
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		d = time.Duration(n) * time.Second
	} else if when, err := http.ParseTime(v); err == nil {
		d = max(time.Until(when), 0)
	}
	return min(d, limit)
}

// try is one attempt of Do: an *APIError for a failure that another attempt
// might not have. Even then the answer's headers come back, for Retry-After.
func (c *Client) try(ctx context.Context, method, path, u string, data []byte, out any) (http.Header, error) {
	token, err := c.Token()
	if err != nil {
		return nil, err
	}
	scrub := func(s string) string {
		if token == "" {
			return s
		}
		return strings.ReplaceAll(s, token, "***")
	}
	var body io.Reader
	if data != nil {
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, errors.New(scrub(err.Error()))
	}
	req.Header.Set("PRIVATE-TOKEN", token)
	req.Header.Set("Accept", "application/json")
	if data != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, &APIError{Method: method, Path: path, Detail: cut(scrub(networkDetail(err))), Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return resp.Header, &APIError{Method: method, Path: path, Detail: cut(scrub(err.Error())), Err: err}
	}
	if resp.StatusCode/100 != 2 {
		return resp.Header, &APIError{Method: method, Path: path, Status: resp.StatusCode, Detail: cut(scrub(strings.TrimSpace(string(raw))))}
	}
	if out == nil || len(raw) == 0 {
		return resp.Header, nil
	}
	if b, ok := out.(*[]byte); ok {
		*b = raw
		return resp.Header, nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, fmt.Errorf("%s %s: decoding the answer: %w", method, path, err)
	}
	return resp.Header, nil
}

// cut shortens an error's detail to 300 characters.
func cut(s string) string {
	if rs := []rune(s); len(rs) > 300 {
		return string(rs[:300])
	}
	return s
}

// networkDetail is the text of a network error; a timeout says so first.
func networkDetail(err error) string {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timed out: " + err.Error()
	}
	return err.Error()
}

// List collects every page of a list, following X-Next-Page. path may carry
// a query of its own; query is added to it.
func List[T any](ctx context.Context, c *Client, path string, query url.Values) ([]T, error) {
	var all []T
	page := 1
	for {
		q := url.Values{}
		maps.Copy(q, query)
		q.Set("per_page", "100")
		q.Set("page", strconv.Itoa(page))
		var batch []T
		h, err := c.Do(ctx, http.MethodGet, path, q, nil, &batch)
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
		next := strings.TrimSpace(h.Get("X-Next-Page"))
		if next == "" {
			return all, nil
		}
		if page, err = strconv.Atoi(next); err != nil {
			return nil, fmt.Errorf("GET %s: X-Next-Page %q: %w", path, next, err)
		}
	}
}
