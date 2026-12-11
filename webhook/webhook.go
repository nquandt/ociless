// Package webhook delivers registry events (push, delete, pull, import,
// lock, unlock) to HTTP endpoints.
//
// The payload follows Azure Container Registry's webhook format (id,
// timestamp, action, target, request), so receivers written for ACR work,
// plus an actor and, for imports, the source. With a secret each delivery is
// signed like GitHub's: X-Ociless-Signature-256: sha256=<hex HMAC of the body>.
//
// Deliveries are asynchronous and best effort: a bounded queue, three
// attempts per delivery, and a drain on shutdown. A scale-to-zero replica
// stays up for its cool-down period after the request that caused the
// event, which is ample time to deliver it.
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/nquandt/ociless/auth"
	"github.com/nquandt/ociless/registry"
)

// Hook is one endpoint.
type Hook struct {
	Name string `json:"name,omitempty"`
	URL  string `json:"url"`
	// Secret signs deliveries (optional).
	Secret string `json:"secret,omitempty"`
	// Events to send (default push and delete). Also: pull, import, lock,
	// unlock, or "*".
	Events []string `json:"events,omitempty"`
	// Repos are repository patterns (*, acme/*, acme/api; default *).
	Repos []string `json:"repos,omitempty"`
	// Headers are sent with every delivery (an API key, for instance).
	Headers map[string]string `json:"headers,omitempty"`
}

func (h *Hook) wants(e registry.Event) bool {
	if !slices.Contains(h.Events, "*") && !slices.Contains(h.Events, e.Action) {
		return false
	}
	for _, p := range h.Repos {
		if auth.Match(p, e.Repository) {
			return true
		}
	}
	return false
}

// Payload is what a hook receives.
type Payload struct {
	ID        string    `json:"id"`
	Timestamp time.Time `json:"timestamp"`
	Action    string    `json:"action"`
	Target    Target    `json:"target"`
	Source    string    `json:"source,omitempty"`
	Actor     *Actor    `json:"actor,omitempty"`
	Request   Request   `json:"request"`
}

// Target is what the event is about.
type Target struct {
	MediaType  string `json:"mediaType,omitempty"`
	Size       int64  `json:"size,omitempty"`
	Digest     string `json:"digest,omitempty"`
	Length     int64  `json:"length,omitempty"`
	Repository string `json:"repository"`
	Tag        string `json:"tag,omitempty"`
}

// Actor is who caused the event.
type Actor struct {
	Name string `json:"name"`
}

// Request is the request that caused the event.
type Request struct {
	ID        string `json:"id,omitempty"`
	Host      string `json:"host,omitempty"`
	Method    string `json:"method,omitempty"`
	UserAgent string `json:"useragent,omitempty"`
	Addr      string `json:"addr,omitempty"`
}

// NewPayload converts an event.
func NewPayload(e registry.Event) Payload {
	p := Payload{ID: newID(), Timestamp: e.Time, Action: e.Action, Source: e.Source,
		Target:  Target{MediaType: e.MediaType, Size: e.Size, Length: e.Size, Digest: e.Digest, Repository: e.Repository, Tag: e.Tag},
		Request: Request{ID: e.Request.ID, Host: e.Request.Host, Method: e.Request.Method, UserAgent: e.Request.UserAgent, Addr: e.Request.Addr}}
	if e.Actor != "" {
		p.Actor = &Actor{Name: e.Actor}
	}
	return p
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

type job struct {
	hook *Hook
	p    Payload
}

// Dispatcher queues and delivers events.
type Dispatcher struct {
	hooks   []Hook
	q       chan job
	client  *http.Client
	log     *slog.Logger
	wg      sync.WaitGroup
	backoff []time.Duration
	mu      sync.Mutex
	closed  bool
}

// New validates hooks and starts the delivery workers.
func New(hooks []Hook, log *slog.Logger) (*Dispatcher, error) {
	if log == nil {
		log = slog.Default()
	}
	for i := range hooks {
		h := &hooks[i]
		u, err := url.Parse(h.URL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return nil, fmt.Errorf("webhook %d: invalid url %q", i, h.URL)
		}
		if h.Name == "" {
			h.Name = u.Host
		}
		if len(h.Events) == 0 {
			h.Events = []string{registry.ActionPush, registry.ActionDelete}
		}
		if len(h.Repos) == 0 {
			h.Repos = []string{"*"}
		}
	}
	d := &Dispatcher{hooks: hooks, q: make(chan job, 1000), client: &http.Client{Timeout: 15 * time.Second},
		log: log, backoff: []time.Duration{time.Second, 5 * time.Second}}
	for range 4 {
		d.wg.Add(1)
		go d.work()
	}
	return d, nil
}

// Notify queues an event for every hook that wants it. It never blocks: when
// the queue is full the event is dropped and logged.
func (d *Dispatcher) Notify(e registry.Event) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	for i := range d.hooks {
		h := &d.hooks[i]
		if !h.wants(e) {
			continue
		}
		select {
		case d.q <- job{hook: h, p: NewPayload(e)}:
		default:
			d.log.Warn("webhook queue full; event dropped", "hook", h.Name, "action", e.Action, "repo", e.Repository)
		}
	}
}

// Close stops accepting events and waits for queued deliveries until ctx
// ends.
func (d *Dispatcher) Close(ctx context.Context) error {
	d.mu.Lock()
	if !d.closed {
		d.closed = true
		close(d.q)
	}
	d.mu.Unlock()
	done := make(chan struct{})
	go func() { d.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *Dispatcher) work() {
	defer d.wg.Done()
	for j := range d.q {
		d.deliver(j)
	}
}

func (d *Dispatcher) deliver(j job) {
	body, _ := json.Marshal(j.p)
	var err error
	for attempt := 0; attempt <= len(d.backoff); attempt++ {
		if attempt > 0 {
			time.Sleep(d.backoff[attempt-1])
		}
		if err = d.post(j, body); err == nil {
			d.log.Debug("webhook delivered", "hook", j.hook.Name, "action", j.p.Action, "repo", j.p.Target.Repository)
			return
		}
	}
	d.log.Warn("webhook delivery failed", "hook", j.hook.Name, "action", j.p.Action, "repo", j.p.Target.Repository, "err", err)
}

func (d *Dispatcher) post(j job, body []byte) error {
	req, err := http.NewRequest(http.MethodPost, j.hook.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ociless-webhook")
	req.Header.Set("X-Ociless-Event", j.p.Action)
	req.Header.Set("X-Ociless-Delivery", j.p.ID)
	if j.hook.Secret != "" {
		req.Header.Set("X-Ociless-Signature-256", Sign(j.hook.Secret, body))
	}
	for k, v := range j.hook.Headers {
		req.Header.Set(k, v)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("status %s", resp.Status)
	}
	return nil
}

// Sign is the signature header value for body: "sha256=<hex HMAC-SHA256>".
func Sign(secret string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// Verify checks a signature header (for receivers written in Go).
func Verify(secret string, body []byte, header string) bool {
	return hmac.Equal([]byte(Sign(secret, body)), []byte(header))
}
