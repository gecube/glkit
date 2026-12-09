// Package webhook receives GitLab's webhooks: it checks X-Gitlab-Token in
// constant time and reads the events tools on merge requests act on.
// Standard library only.
//
// GitLab waits 10 seconds for the answer and disables a webhook that keeps
// failing: answer quickly and do the work after, and answer the events the
// tool does not want with 2xx too. Only a wrong token, or a request that is
// not GitLab's, is refused.
package webhook

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

// MaxBody is the most GitLab sends in one webhook request: 25 MiB.
const MaxBody = 25 << 20

// The reasons a request is refused; a *Rejected wraps one of them, so
// errors.Is tells them apart.
var (
	ErrNoToken    = errors.New("no X-Gitlab-Token")
	ErrBadToken   = errors.New("wrong X-Gitlab-Token")
	ErrNoSecret   = errors.New("no secret token is set")
	ErrTooLarge   = errors.New("the body is too large")
	ErrNoEvent    = errors.New("no X-Gitlab-Event")
	ErrBadPayload = errors.New("the body is not a JSON object")
)

// Rejected is a request the receiver refused. Status is the answer: 401 for
// the token, 413 for the size, 400 for a request that is not GitLab's, 500
// when the receiver has no secret. The text never quotes the token.
type Rejected struct {
	Status int
	Err    error
}

func (r *Rejected) Error() string { return "webhook: " + r.Err.Error() }

func (r *Rejected) Unwrap() error { return r.Err }

func reject(status int, err error) *Rejected { return &Rejected{Status: status, Err: err} }

// Receiver checks and reads GitLab's webhook requests. Make one with New or
// FromFile; it is safe for concurrent use.
type Receiver struct {
	// digests are the SHA-256 of the given secrets.
	digests [][sha256.Size]byte
	// file, if set, holds the secrets, read on every request.
	file string
	// MaxBody refuses bodies over this many bytes; 0 means MaxBody.
	MaxBody int64
	// Logf, if set, gets a line for each request Handler refuses and each
	// error of its function.
	Logf func(format string, args ...any)
}

// New returns a receiver that takes any of secrets as the X-Gitlab-Token:
// one secret, or several while one is rotated (add the new one, change it
// in GitLab, remove the old). Empty ones do not count, and a receiver
// without a secret refuses every request: a webhook without a secret is
// anybody's.
func New(secrets ...string) *Receiver {
	rx := &Receiver{}
	for _, s := range secrets {
		if s != "" {
			rx.digests = append(rx.digests, sha256.Sum256([]byte(s)))
		}
	}
	return rx
}

// FromFile returns a receiver that reads the secrets from a file on every
// request, one a line, as from a mounted secret: a rotated one takes effect
// without a restart. Blank lines and surrounding spaces do not count.
func FromFile(path string) *Receiver {
	return &Receiver{file: path}
}

func (rx *Receiver) secrets() ([][sha256.Size]byte, error) {
	if rx.file == "" {
		return rx.digests, nil
	}
	data, err := os.ReadFile(rx.file)
	if err != nil {
		return nil, fmt.Errorf("%w: reading the secret tokens: %w", ErrNoSecret, err)
	}
	var ds [][sha256.Size]byte
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			ds = append(ds, sha256.Sum256([]byte(line)))
		}
	}
	return ds, nil
}

// CheckToken checks got, the X-Gitlab-Token of a request ("" for none),
// against the secrets. The time it takes does not depend on how much of a
// secret got matches, nor on whether its length does: what is compared are
// SHA-256 digests, every secret's, whichever matches.
func (rx *Receiver) CheckToken(got string) error {
	secrets, err := rx.secrets()
	if err != nil {
		return reject(http.StatusInternalServerError, err)
	}
	if len(secrets) == 0 {
		return reject(http.StatusInternalServerError, ErrNoSecret)
	}
	if got == "" {
		return reject(http.StatusUnauthorized, ErrNoToken)
	}
	d := sha256.Sum256([]byte(got))
	ok := 0
	for _, s := range secrets {
		ok |= subtle.ConstantTimeCompare(d[:], s[:])
	}
	if ok != 1 {
		return reject(http.StatusUnauthorized, ErrBadToken)
	}
	return nil
}

func (rx *Receiver) maxBody() int64 {
	if rx.MaxBody > 0 {
		return rx.MaxBody
	}
	return MaxBody
}

// Receive checks a webhook request and reads it: the token first, before
// anything else of the request is read, then the size, X-Gitlab-Event, and
// the body, a JSON object. An error is a *Rejected.
func (rx *Receiver) Receive(r *http.Request) (*Hook, error) {
	if err := rx.CheckToken(r.Header.Get("X-Gitlab-Token")); err != nil {
		return nil, err
	}
	limit := rx.maxBody()
	tooLarge := reject(http.StatusRequestEntityTooLarge, fmt.Errorf("%w: over %d bytes", ErrTooLarge, limit))
	if r.ContentLength > limit {
		return nil, tooLarge
	}
	event := r.Header.Get("X-Gitlab-Event")
	if event == "" {
		return nil, reject(http.StatusBadRequest, ErrNoEvent)
	}
	var body []byte
	if r.Body != nil {
		var err error
		if body, err = io.ReadAll(io.LimitReader(r.Body, limit+1)); err != nil {
			return nil, reject(http.StatusBadRequest, fmt.Errorf("reading the body: %w", err))
		}
	}
	if int64(len(body)) > limit {
		return nil, tooLarge
	}
	var head struct {
		ObjectKind string `json:"object_kind"`
		EventName  string `json:"event_name"`
	}
	if b := bytes.TrimSpace(body); len(b) == 0 || b[0] != '{' {
		return nil, reject(http.StatusBadRequest, ErrBadPayload)
	}
	if err := json.Unmarshal(body, &head); err != nil {
		return nil, reject(http.StatusBadRequest, fmt.Errorf("%w: %w", ErrBadPayload, err))
	}
	kind := head.ObjectKind
	if kind == "" {
		kind = head.EventName
	}
	return &Hook{
		Event:          event,
		Kind:           kind,
		EventUUID:      r.Header.Get("X-Gitlab-Event-UUID"),
		WebhookUUID:    r.Header.Get("X-Gitlab-Webhook-UUID"),
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
		Instance:       r.Header.Get("X-Gitlab-Instance"),
		Payload:        json.RawMessage(body),
	}, nil
}

// Handler serves webhook requests: a refused one gets its status, one that
// passes goes to fn, and is answered 204 when fn returns nil, 500 when it
// returns an error. fn runs while GitLab waits: it should queue the work
// rather than do it.
func (rx *Receiver) Handler(fn func(*Hook) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, err := rx.Receive(r)
		if err != nil {
			status := http.StatusBadRequest
			var rej *Rejected
			if errors.As(err, &rej) {
				status = rej.Status
			}
			rx.logf("%s %s from %s: %v", r.Method, r.URL.Path, r.RemoteAddr, err)
			http.Error(w, err.Error(), status)
			return
		}
		if err := fn(h); err != nil {
			// The text stays in the log: GitLab shows the answer to the
			// project's maintainers.
			rx.logf("%s %s: %s %s: %v", r.Method, r.URL.Path, h.Event, h.IdempotencyKey, err)
			http.Error(w, "webhook: the hook was not handled", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func (rx *Receiver) logf(format string, args ...any) {
	if rx.Logf != nil {
		rx.Logf(format, args...)
	}
}

// Hook is a webhook request that passed the token check.
type Hook struct {
	// Event is X-Gitlab-Event, such as "Merge Request Hook" or "System Hook".
	Event string
	// Kind is the body's object_kind (event_name in system hooks without
	// one), such as merge_request; empty when it has neither.
	Kind string
	// EventUUID is X-Gitlab-Event-UUID: one event, the same in every hook it
	// sets off.
	EventUUID string
	// WebhookUUID is X-Gitlab-Webhook-UUID: the webhook that sent it.
	WebhookUUID string
	// IdempotencyKey is the same in every retry of one delivery (GitLab 17.4
	// and later): a tool that may get a hook twice skips the repeat.
	IdempotencyKey string
	// Instance is X-Gitlab-Instance: the URL of the instance.
	Instance string
	// Payload is the body.
	Payload json.RawMessage
}

// Decode reads the body into v.
func (h *Hook) Decode(v any) error {
	return json.Unmarshal(h.Payload, v)
}

// Parse reads the event by its kind: a *MergeRequestEvent, *NoteEvent,
// *PipelineEvent or *PushEvent (push and tag_push). For another kind it
// returns nil, nil; Payload is all there is. An error means the body did not
// read as the event: the hook was GitLab's still, and Payload is there.
func (h *Hook) Parse() (any, error) {
	var ev any
	switch h.Kind {
	case "merge_request":
		ev = &MergeRequestEvent{}
	case "note":
		ev = &NoteEvent{}
	case "pipeline":
		ev = &PipelineEvent{}
	case "push", "tag_push":
		ev = &PushEvent{}
	default:
		return nil, nil
	}
	if err := h.Decode(ev); err != nil {
		return nil, fmt.Errorf("webhook: reading the %s event: %w", h.Kind, err)
	}
	return ev, nil
}
