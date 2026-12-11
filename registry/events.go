package registry

import (
	"net"
	"time"
)

// Event actions.
const (
	ActionPush   = "push"
	ActionDelete = "delete"
	ActionPull   = "pull"
	ActionImport = "import"
	ActionLock   = "lock"
	ActionUnlock = "unlock"
)

// Event is something that happened to a repository, for webhooks.
type Event struct {
	Action     string    `json:"action"`
	Time       time.Time `json:"timestamp"`
	Repository string    `json:"repository"`
	Tag        string    `json:"tag,omitempty"`
	Digest     string    `json:"digest,omitempty"`
	MediaType  string    `json:"mediaType,omitempty"`
	Size       int64     `json:"size,omitempty"`
	// Source is the upstream reference of an import or cache fill.
	Source  string       `json:"source,omitempty"`
	Actor   string       `json:"actor,omitempty"`
	Request EventRequest `json:"request"`
}

// EventRequest describes the request that caused an event.
type EventRequest struct {
	ID        string `json:"id,omitempty"`
	Host      string `json:"host,omitempty"`
	Method    string `json:"method,omitempty"`
	UserAgent string `json:"useragent,omitempty"`
	Addr      string `json:"addr,omitempty"`
}

func (s *Server) notify(q *request, e Event) {
	if s.cfg.Notify == nil {
		return
	}
	e.Time = time.Now().UTC()
	if q.id != nil {
		e.Actor = q.id.Subject
		if q.id.Name != "" {
			e.Actor = q.id.Name
		}
	}
	addr := q.r.Header.Get("X-Forwarded-For")
	if addr == "" {
		addr, _, _ = net.SplitHostPort(q.r.RemoteAddr)
	}
	e.Request = EventRequest{ID: q.r.Header.Get("X-Request-Id"), Host: q.r.Host, Method: q.r.Method,
		UserAgent: q.r.UserAgent(), Addr: addr}
	s.cfg.Notify(e)
}
