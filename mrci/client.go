// Package mrci writes a CI tool's verdict to the merge request its pipeline
// runs for: one note, one label of a scope, and a bot's approval. Everything
// goes through GitLab's REST API with the token of the approver bot; the MR
// comes from GitLab's predefined CI variables.
//
// What differs between the tools that use it is passed in (FromEnv's program
// name and token variable), never edited in. Standard library only.
package mrci

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Client is the MR the pipeline runs for and the token the tool writes with.
type Client struct {
	API, Token, Project, IID string
	// Prog names the tool in the lines it writes to stderr.
	Prog string
	HTTP *http.Client
	// Sleep waits between retries; tests replace it.
	Sleep func(time.Duration)
	// RetryDelays are this client's pauses before each retry; nil means the
	// package's RetryDelays. An empty, non-nil slice means no retries.
	RetryDelays []time.Duration
	me          *int
}

// FromEnv returns the MR to write to, or why there is none. tokenVar is the
// CI/CD variable holding the approver bot's token.
func FromEnv(prog, tokenVar string) (*Client, error) {
	c := &Client{
		API:     strings.TrimRight(os.Getenv("CI_API_V4_URL"), "/"),
		Token:   os.Getenv(tokenVar),
		Project: os.Getenv("CI_PROJECT_ID"),
		IID:     os.Getenv("CI_MERGE_REQUEST_IID"),
		Prog:    prog,
		HTTP:    &http.Client{Timeout: 30 * time.Second},
		Sleep:   time.Sleep,
	}
	switch {
	case c.Token == "":
		return nil, errors.New(tokenVar + " is not set")
	case c.API == "" || c.Project == "" || c.IID == "":
		return nil, errors.New("not a merge request pipeline (CI_API_V4_URL, CI_PROJECT_ID, CI_MERGE_REQUEST_IID)")
	}
	return c, nil
}

// Head is the commit the author pushed: in a merged-results pipeline the
// checkout is GitLab's merge commit, which the author has never seen and
// GitLab will not take an approval for.
func Head() string {
	if sha := os.Getenv("CI_MERGE_REQUEST_SOURCE_BRANCH_SHA"); sha != "" {
		return sha
	}
	return os.Getenv("CI_COMMIT_SHA")
}

func (c *Client) mrPath() string {
	return "/projects/" + url.PathEscape(c.Project) + "/merge_requests/" + url.PathEscape(c.IID)
}

func (c *Client) logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, c.Prog+": "+format+"\n", args...)
}

// RetryDelays are the default pauses before each retry of a request GitLab did
// not answer or answered with 429 or 5xx; Client.RetryDelays overrides them
// for one client. A Retry-After header wins, up to MaxRetryAfter.
var RetryDelays = []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second}

// MaxRetryAfter caps the pause GitLab's Retry-After asks for.
const MaxRetryAfter = 60 * time.Second

// APIError is a request that failed: the status GitLab answered, or, with
// Status 0, a network error. The token is scrubbed from it.
type APIError struct {
	Method, Path string
	Status       int
	// Detail is the start of the response body or the network error.
	Detail string
	// Attempts is how many times the request was sent.
	Attempts int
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

// retryable: a network error, 429 or 5xx may go differently next time.
func (e *APIError) retryable() bool {
	return e.Status == 0 || e.Status == http.StatusTooManyRequests || e.Status/100 == 5
}

// IsNotFound says whether err is GitLab's 404.
func IsNotFound(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

// Do sends one request, retried while GitLab times out or answers 429 or 5xx,
// and decodes the JSON answer into out (if not nil). The token only ever goes
// into the header; errors carry the method, path and status. A retried POST
// may land twice when GitLab wrote it but the answer was lost: callers that
// cannot take that check afterwards (SetApproval, KeepNote).
func (c *Client) Do(method, path string, body, out any) (http.Header, error) {
	var data []byte
	if body != nil {
		var err error
		if data, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	delays := c.RetryDelays
	if delays == nil {
		delays = RetryDelays
	}
	for attempt := 0; ; attempt++ {
		h, err := c.try(method, path, data, out)
		var api *APIError
		if !errors.As(err, &api) {
			return h, err
		}
		api.Attempts = attempt + 1
		if !api.retryable() || attempt == len(delays) {
			return h, err
		}
		delay := retryDelay(delays[attempt], h)
		c.logf("%v; retrying in %s", err, delay)
		c.sleep(delay)
	}
}

func (c *Client) sleep(d time.Duration) {
	if c.Sleep != nil {
		c.Sleep(d)
		return
	}
	time.Sleep(d)
}

// retryDelay is the pause before the next attempt: GitLab's Retry-After
// (seconds or an HTTP date) when it said one, else the planned delay.
func retryDelay(planned time.Duration, h http.Header) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return planned
	}
	d := planned
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		d = time.Duration(n) * time.Second
	} else if when, err := http.ParseTime(v); err == nil {
		d = max(time.Until(when), 0)
	}
	return min(d, MaxRetryAfter)
}

// try is one attempt of Do: an *APIError for a failure, whose Status and
// Detail say whether another attempt may succeed. Even then the response's
// headers come back, for Retry-After.
func (c *Client) try(method, path string, data []byte, out any) (http.Header, error) {
	var r io.Reader
	if data != nil {
		r = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, c.API+path, r)
	if err != nil {
		return nil, c.scrub(err)
	}
	req.Header.Set("PRIVATE-TOKEN", c.Token)
	req.Header.Set("Accept", "application/json")
	if data != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, c.fail(method, path, 0, networkDetail(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return resp.Header, c.fail(method, path, 0, err.Error())
	}
	if resp.StatusCode/100 != 2 {
		return resp.Header, c.fail(method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return nil, fmt.Errorf("%s %s: %w", method, path, err)
		}
	}
	return resp.Header, nil
}

// fail builds the error of a request, the detail cut to 300 characters and
// the token scrubbed.
func (c *Client) fail(method, path string, status int, detail string) *APIError {
	if rs := []rune(detail); len(rs) > 300 {
		detail = string(rs[:300])
	}
	return &APIError{Method: method, Path: path, Status: status, Detail: c.scrubText(detail)}
}

func (c *Client) scrub(err error) error { return errors.New(c.scrubText(err.Error())) }

func (c *Client) scrubText(s string) string {
	if c.Token == "" {
		return s
	}
	return strings.ReplaceAll(s, c.Token, "***")
}

// networkDetail is the text of a network error; a timeout says so first.
func networkDetail(err error) string {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timed out: " + err.Error()
	}
	return err.Error()
}

// All collects the pages of a list. path may carry a query already.
func All[T any](c *Client, path string) ([]T, error) {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	var out []T
	for page := "1"; page != ""; {
		var items []T
		h, err := c.Do(http.MethodGet, path+sep+"per_page=100&page="+page, nil, &items)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
		page = strings.TrimSpace(h.Get("X-Next-Page"))
	}
	return out, nil
}
