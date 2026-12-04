// Package mrci writes a CI tool's verdict to the merge request its pipeline
// runs for: one note, one label of a scope, and a bot's approval. Everything
// goes through GitLab's REST API with the token of the approver bot; the MR
// comes from GitLab's predefined CI variables.
//
// What differs between the tools that use it is passed in (FromEnv's program
// name and token variable), never edited in. Requests go through package
// gitlab. Standard library only.
package mrci

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/gecube/glkit/gitlab"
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
type APIError = gitlab.APIError

// IsNotFound says whether err is GitLab's 404.
func IsNotFound(err error) bool { return gitlab.IsNotFound(err) }

// api is the transport for one call, from the client's fields as they are
// now: writes are retried too, Retry-After is honoured, each retry is logged.
func (c *Client) api() *gitlab.Client {
	delays := c.RetryDelays
	if delays == nil {
		delays = RetryDelays
	}
	return &gitlab.Client{
		API:   c.API,
		Token: gitlab.StaticToken(c.Token),
		HTTP:  c.HTTP,
		Retry: gitlab.Retry{Delays: delays, Writes: true, MaxRetryAfter: MaxRetryAfter},
		Logf:  c.logf,
		Sleep: func(_ context.Context, d time.Duration) error { c.sleep(d); return nil },
	}
}

// Do sends one request, retried while GitLab times out or answers 429 or 5xx,
// and decodes the JSON answer into out (if not nil). The token only ever goes
// into the header; errors carry the method, path and status. A retried POST
// may land twice when GitLab wrote it but the answer was lost: callers that
// cannot take that check afterwards (SetApproval, KeepNote).
func (c *Client) Do(method, path string, body, out any) (http.Header, error) {
	return c.api().Do(context.Background(), method, path, nil, body, out)
}

func (c *Client) sleep(d time.Duration) {
	if c.Sleep != nil {
		c.Sleep(d)
		return
	}
	time.Sleep(d)
}

// All collects the pages of a list. path may carry a query already.
func All[T any](c *Client, path string) ([]T, error) {
	return gitlab.List[T](context.Background(), c.api(), path, nil)
}
