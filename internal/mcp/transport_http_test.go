// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHTTPTransport_StreamablePostAndDelete(t *testing.T) {
	srv := NewServer("2.0.0", newMockBackend())
	tr := NewHTTPTransport(srv)
	caller := CallerContext{Email: "alice@example.com", Transport: "http"}

	// 1. initialize allocates Mcp-Session-Id
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(initBody))
	rec := httptest.NewRecorder()
	tr.HandlePost(rec, req, caller)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST initialize status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	sessID := rec.Header().Get(HeaderMCPSessionID)
	if sessID == "" {
		t.Fatal("expected Mcp-Session-Id header on initialize")
	}
	if tr.SessionCount() != 1 {
		t.Errorf("SessionCount = %d, want 1", tr.SessionCount())
	}

	// 2. Notification returns 202 Accepted with empty body
	notifReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	notifReq.Header.Set(HeaderMCPSessionID, sessID)
	notifRec := httptest.NewRecorder()
	tr.HandlePost(notifRec, notifReq, caller)
	if notifRec.Code != http.StatusAccepted {
		t.Fatalf("notification status = %d, want 202", notifRec.Code)
	}

	// 3. Body size limit (> 4 MiB) returns 413
	huge := bytes.Repeat([]byte("a"), MaxHTTPBodyBytes+10)
	hugeReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(huge))
	hugeRec := httptest.NewRecorder()
	tr.HandlePost(hugeRec, hugeReq, caller)
	if hugeRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", hugeRec.Code)
	}

	// 4. DELETE removes session and returns 204
	delReq := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
	delReq.Header.Set(HeaderMCPSessionID, sessID)
	delRec := httptest.NewRecorder()
	tr.HandleDelete(delRec, delReq, caller)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204", delRec.Code)
	}
	if tr.SessionCount() != 0 {
		t.Errorf("SessionCount after DELETE = %d, want 0", tr.SessionCount())
	}
}

func TestHTTPTransport_SSEEndpointHandshakeAndStreaming(t *testing.T) {
	oldInterval := SSEKeepaliveInterval
	SSEKeepaliveInterval = 50 * time.Millisecond
	t.Cleanup(func() { SSEKeepaliveInterval = oldInterval })

	srv := NewServer("2.0.0", newMockBackend())
	tr := NewHTTPTransport(srv)
	caller := CallerContext{Email: "alice@example.com", Transport: "http"}

	mux := http.NewServeMux()
	mux.HandleFunc("/mcp/sse", func(w http.ResponseWriter, r *http.Request) {
		tr.HandleSSE(w, r, caller, "/mcp")
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			tr.HandlePost(w, r, caller)
		case http.MethodDelete:
			tr.HandleDelete(w, r, caller)
		}
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sseReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/mcp/sse", nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /mcp/sse: %v", err)
	}
	defer sseResp.Body.Close()

	if ct := sseResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	reader := bufio.NewReader(sseResp.Body)
	var eventType, endpointData string
	for endpointData == "" {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading SSE endpoint event: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, "event: ") {
			eventType = strings.TrimPrefix(line, "event: ")
		} else if strings.HasPrefix(line, "data: ") {
			endpointData = strings.TrimPrefix(line, "data: ")
		}
	}
	if eventType != "endpoint" || !strings.HasPrefix(endpointData, "/mcp?sessionId=") {
		t.Fatalf("unexpected endpoint event: event=%q data=%q", eventType, endpointData)
	}

	// POST a ping targeting the SSE sessionId — should return 202 and stream response over SSE.
	postResp, err := http.Post(ts.URL+endpointData, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"ping"}`))
	if err != nil {
		t.Fatalf("POST to SSE endpoint: %v", err)
	}
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST to SSE endpoint status = %d, want 202", postResp.StatusCode)
	}

	var msgData string
	for msgData == "" {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading SSE message event: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, "data: ") {
			msgData = strings.TrimPrefix(line, "data: ")
		}
	}
	var rpcResp Response
	if err := json.Unmarshal([]byte(msgData), &rpcResp); err != nil {
		t.Fatalf("unmarshal streamed JSON-RPC response: %v (raw=%q)", err, msgData)
	}
	if string(rpcResp.ID) != "7" || rpcResp.Error != nil {
		t.Errorf("unexpected streamed response: %+v", rpcResp)
	}

	// Cancel SSE client context and confirm session cleans up.
	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && tr.SessionCount() > 0 {
		time.Sleep(15 * time.Millisecond)
	}
	if tr.SessionCount() != 0 {
		t.Errorf("SSE session did not clean up after disconnect: count=%d", tr.SessionCount())
	}
}
