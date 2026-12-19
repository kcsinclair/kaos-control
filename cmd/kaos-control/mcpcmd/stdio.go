// SPDX-License-Identifier: AGPL-3.0-or-later

package mcpcmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/mcp"
)

const (
	stdioInitialBufBytes = 64 * 1024
	stdioMaxTokenBytes   = 10 * 1024 * 1024 // 10 MiB for large artifact payloads
)

// BridgeConfig configures the newline-delimited stdio JSON-RPC 2.0 bridge.
type BridgeConfig struct {
	BaseURL    string
	MCPPath    string
	Auth       mcpAuth
	HTTPClient *http.Client
	Stdin      io.Reader
	Stdout     io.Writer
	Stderr     io.Writer
}

// RunStdioBridge reads newline-delimited JSON-RPC 2.0 messages from cfg.Stdin,
// forwards each valid message to POST <BaseURL><MCPPath>, and writes single-line
// JSON-RPC 2.0 responses to cfg.Stdout. All diagnostics go strictly to cfg.Stderr.
func RunStdioBridge(ctx context.Context, cfg BridgeConfig) int {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{}
	}
	endpointURL := strings.TrimRight(cfg.BaseURL, "/") + cfg.MCPPath

	type scanResult struct {
		line []byte
		err  error
		eof  bool
	}
	lines := make(chan scanResult, 1)

	go func() {
		sc := bufio.NewScanner(cfg.Stdin)
		sc.Buffer(make([]byte, 0, stdioInitialBufBytes), stdioMaxTokenBytes)
		for sc.Scan() {
			cp := append([]byte(nil), sc.Bytes()...)
			lines <- scanResult{line: cp}
		}
		if err := sc.Err(); err != nil {
			lines <- scanResult{err: err}
			return
		}
		lines <- scanResult{eof: true}
	}()

	var sessionID string
	defer func() {
		if sessionID != "" {
			sendSessionDelete(cfg.HTTPClient, endpointURL, cfg.Auth, sessionID)
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return cliclient.ExitOK
		case res := <-lines:
			if res.eof {
				return cliclient.ExitOK
			}
			if res.err != nil {
				fmt.Fprintf(cfg.Stderr, "mcp stdio read error: %v\n", res.err)
				return cliclient.ExitOpFailed
			}

			trimmed := bytes.TrimSpace(res.line)
			if len(trimmed) == 0 {
				continue
			}

			// Validate JSON syntax locally; immediately emit -32700 Parse Error on stdout.
			if !json.Valid(trimmed) {
				writeJSONLine(cfg.Stdout, mcp.NewErrorResponse(nil, mcp.ErrCodeParse, "parse error: invalid JSON"))
				continue
			}

			respBody, newSessID, statusCode, err := forwardJSONRPC(ctx, cfg.HTTPClient, endpointURL, cfg.Auth, sessionID, trimmed)
			if newSessID != "" {
				sessionID = newSessID
			}
			if err != nil {
				if ctx.Err() != nil {
					return cliclient.ExitOK
				}
				fmt.Fprintf(cfg.Stderr, "mcp daemon request error: %v\n", err)
				if id, hasID := extractRequestID(trimmed); hasID {
					writeJSONLine(cfg.Stdout, mcp.NewErrorResponse(id, mcp.ErrCodeInternal, "daemon communication error: "+err.Error()))
				}
				continue
			}

			// 202 Accepted (notifications): emit no stdout output.
			if statusCode == http.StatusAccepted || len(bytes.TrimSpace(respBody)) == 0 {
				continue
			}

			// Map non-2xx HTTP responses (e.g. 401/403) into clean JSON-RPC error
			// frames when the incoming message had a request id so stdout stays
			// 100% valid JSON-RPC 2.0.
			if statusCode < 200 || statusCode >= 300 {
				fmt.Fprintf(cfg.Stderr, "mcp daemon returned HTTP %d\n", statusCode)
				if id, hasID := extractRequestID(trimmed); hasID {
					msg := fmt.Sprintf("daemon returned HTTP %d", statusCode)
					if statusCode == http.StatusUnauthorized {
						msg = "unauthorized: check kaos-control credentials or active run session"
					}
					writeJSONLine(cfg.Stdout, mcp.NewErrorResponse(id, mcp.ErrCodeInternal, msg))
				}
				continue
			}

			var compact bytes.Buffer
			if err := json.Compact(&compact, bytes.TrimSpace(respBody)); err != nil {
				fmt.Fprintf(cfg.Stderr, "mcp invalid JSON response from daemon: %v\n", err)
				continue
			}
			_, _ = cfg.Stdout.Write(compact.Bytes())
			_, _ = cfg.Stdout.Write([]byte("\n"))
		}
	}
}

func forwardJSONRPC(
	ctx context.Context,
	hc *http.Client,
	endpointURL string,
	authCreds mcpAuth,
	sessionID string,
	payload []byte,
) (respBody []byte, newSessionID string, statusCode int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(payload))
	if err != nil {
		return nil, "", 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Kaos-MCP-Transport", "stdio")
	authCreds.applyHeaders(req)
	if sessionID != "" {
		req.Header.Set(mcp.HeaderMCPSessionID, sessionID)
	}

	resp, err := hc.Do(req)
	if err != nil {
		return nil, "", 0, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", resp.StatusCode, err
	}
	return body, strings.TrimSpace(resp.Header.Get(mcp.HeaderMCPSessionID)), resp.StatusCode, nil
}

func sendSessionDelete(hc *http.Client, endpointURL string, authCreds mcpAuth, sessionID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpointURL, nil)
	if err != nil {
		return
	}
	req.Header.Set("X-Kaos-MCP-Transport", "stdio")
	req.Header.Set(mcp.HeaderMCPSessionID, sessionID)
	authCreds.applyHeaders(req)
	resp, err := hc.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

func writeJSONLine(w io.Writer, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	_, _ = w.Write(b)
	_, _ = w.Write([]byte("\n"))
}

func extractRequestID(raw []byte) (json.RawMessage, bool) {
	var env struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || len(env.ID) == 0 {
		return nil, false
	}
	return env.ID, true
}
