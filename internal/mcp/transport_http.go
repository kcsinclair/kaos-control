// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// MaxHTTPBodyBytes caps JSON-RPC POST request payloads at 4 MiB.
	MaxHTTPBodyBytes = 4 << 20

	// HeaderMCPSessionID carries the MCP session identifier for Streamable HTTP.
	HeaderMCPSessionID = "Mcp-Session-Id"
)

// SSEKeepaliveInterval controls how often SSE comment keepalives are flushed.
// Var so tests can override it.
var SSEKeepaliveInterval = 25 * time.Second

type mcpSession struct {
	id        string
	caller    CallerContext
	sseCh     chan []byte
	done      chan struct{}
	closeOnce sync.Once
}

func (s *mcpSession) close() {
	s.closeOnce.Do(func() {
		close(s.done)
	})
}

// HTTPTransport exposes an MCP Server over Streamable HTTP (POST/GET/DELETE)
// and SSE (GET /mcp/sse).
type HTTPTransport struct {
	server   *Server
	mu       sync.Mutex
	sessions map[string]*mcpSession
}

// NewHTTPTransport wraps srv with a concurrency-safe HTTP/SSE session manager.
func NewHTTPTransport(srv *Server) *HTTPTransport {
	return &HTTPTransport{
		server:   srv,
		sessions: make(map[string]*mcpSession),
	}
}

// SessionCount returns the number of currently active MCP sessions.
func (t *HTTPTransport) SessionCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.sessions)
}

func (t *HTTPTransport) newSession(caller CallerContext, withSSE bool) (*mcpSession, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("generating session id: %w", err)
	}
	sess := &mcpSession{
		id:     hex.EncodeToString(b),
		caller: caller,
		done:   make(chan struct{}),
	}
	if withSSE {
		sess.sseCh = make(chan []byte, 64)
	}
	t.mu.Lock()
	t.sessions[sess.id] = sess
	t.mu.Unlock()
	return sess, nil
}

func (t *HTTPTransport) getSession(id string) (*mcpSession, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s, ok := t.sessions[id]
	return s, ok
}

func (t *HTTPTransport) closeSession(id string) {
	t.mu.Lock()
	s, ok := t.sessions[id]
	if ok {
		delete(t.sessions, id)
	}
	t.mu.Unlock()
	if ok {
		s.close()
	}
}

// HandlePost handles Streamable HTTP JSON-RPC POST requests (and SSE
// `?sessionId=<id>` POST messages).
func (t *HTTPTransport) HandlePost(w http.ResponseWriter, r *http.Request, caller CallerContext) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, MaxHTTPBodyBytes+1))
	if err != nil {
		writeTransportError(w, http.StatusBadRequest, ErrCodeParse, "reading request body: "+err.Error())
		return
	}
	if len(raw) > MaxHTTPBodyBytes {
		writeTransportError(w, http.StatusRequestEntityTooLarge, ErrCodeInvalidRequest, "request body exceeds 4 MiB limit")
		return
	}

	// Detect initialize method to allocate and advertise a new Mcp-Session-Id.
	var peek struct {
		Method string `json:"method"`
	}
	_ = json.Unmarshal(raw, &peek)

	sessID := strings.TrimSpace(r.Header.Get(HeaderMCPSessionID))
	if peek.Method == "initialize" {
		sess, err := t.newSession(caller, false)
		if err != nil {
			writeTransportError(w, http.StatusInternalServerError, ErrCodeInternal, err.Error())
			return
		}
		sessID = sess.id
		w.Header().Set(HeaderMCPSessionID, sessID)
	} else if sessID != "" {
		if _, ok := t.getSession(sessID); ok {
			w.Header().Set(HeaderMCPSessionID, sessID)
		}
	}

	resp, hasResp := t.server.HandleMessage(r.Context(), caller, raw)
	if !hasResp {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	respBytes, err := json.Marshal(resp)
	if err != nil {
		writeTransportError(w, http.StatusInternalServerError, ErrCodeInternal, "marshaling response: "+err.Error())
		return
	}

	// Legacy SSE bridge: if ?sessionId= targets an active SSE stream, push the
	// JSON-RPC response onto that stream and acknowledge with 202 Accepted.
	if sseSessionID := strings.TrimSpace(r.URL.Query().Get("sessionId")); sseSessionID != "" {
		sess, ok := t.getSession(sseSessionID)
		if !ok || sess.sseCh == nil {
			writeTransportError(w, http.StatusNotFound, ErrCodeInvalidRequest, "unknown or closed SSE session")
			return
		}
		select {
		case sess.sseCh <- respBytes:
			w.WriteHeader(http.StatusAccepted)
		case <-sess.done:
			writeTransportError(w, http.StatusGone, ErrCodeInvalidRequest, "SSE session closed")
		case <-r.Context().Done():
			w.WriteHeader(http.StatusRequestTimeout)
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(respBytes)
}

// HandleSSE establishes a Server-Sent Events stream, emitting an initial
// `event: endpoint` pointing clients to postPath?sessionId=<id>, then
// streaming queued JSON-RPC responses and periodic keepalive comments until
// the client disconnects or DELETE closes the session.
func (t *HTTPTransport) HandleSSE(w http.ResponseWriter, r *http.Request, caller CallerContext, postPath string) {
	// Clear http.Server.WriteTimeout so long-lived SSE streams do not drop at 60s.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeTransportError(w, http.StatusInternalServerError, ErrCodeInternal, "streaming unsupported")
		return
	}

	sess, err := t.newSession(caller, true)
	if err != nil {
		writeTransportError(w, http.StatusInternalServerError, ErrCodeInternal, err.Error())
		return
	}
	defer t.closeSession(sess.id)

	if postPath == "" {
		postPath = "/mcp"
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set(HeaderMCPSessionID, sess.id)
	w.WriteHeader(http.StatusOK)

	_, _ = fmt.Fprintf(w, "event: endpoint\ndata: %s?sessionId=%s\n\n", postPath, sess.id)
	flusher.Flush()

	ticker := time.NewTicker(SSEKeepaliveInterval)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-sess.done:
			return
		case msg := <-sess.sseCh:
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", string(msg))
			flusher.Flush()
		case <-ticker.C:
			_, _ = fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

// HandleDelete terminates the MCP session named in Mcp-Session-Id (or
// ?sessionId=) and returns 204 No Content.
func (t *HTTPTransport) HandleDelete(w http.ResponseWriter, r *http.Request, _ CallerContext) {
	sessID := strings.TrimSpace(r.Header.Get(HeaderMCPSessionID))
	if sessID == "" {
		sessID = strings.TrimSpace(r.URL.Query().Get("sessionId"))
	}
	if sessID != "" {
		t.closeSession(sessID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeTransportError(w http.ResponseWriter, statusCode int, rpcCode int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(NewErrorResponse(nil, rpcCode, message))
}
