// SPDX-License-Identifier: AGPL-3.0-or-later

package cliclient

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/kaos-control/kaos-control/internal/config"
)

// Response wraps the HTTP status code and raw response body.
type Response struct {
	StatusCode int
	Body       []byte
}

// Client is a thin HTTP client that attaches identity headers to every request
// and maps server HTTP status codes and error payloads to FR-18 exit codes.
type Client struct {
	baseURL    string
	identity   AuthMode
	httpClient *http.Client
	stderr     io.Writer
}

// New builds a Client targeting the local daemon derived from appCfg (or
// KAOS_CONTROL_SERVER if set). Wildcard listen hosts (0.0.0.0, ::, empty) are
// rewritten to 127.0.0.1.
func New(appCfg *config.App, identity AuthMode) *Client {
	if base := strings.TrimSpace(os.Getenv("KAOS_CONTROL_SERVER")); base != "" {
		return &Client{
			baseURL:    strings.TrimRight(base, "/"),
			identity:   identity,
			httpClient: &http.Client{},
			stderr:     os.Stderr,
		}
	}

	scheme := "http"
	listen := "127.0.0.1:8080"
	if appCfg != nil {
		if appCfg.Server.TLS.Enabled {
			scheme = "https"
		}
		if appCfg.Server.Listen != "" {
			listen = appCfg.Server.Listen
		}
	}

	host := listen
	if h, port, err := net.SplitHostPort(host); err == nil {
		if h == "" || h == "0.0.0.0" || h == "::" {
			h = "127.0.0.1"
		}
		host = net.JoinHostPort(h, port)
	} else if strings.HasPrefix(host, ":") {
		host = "127.0.0.1" + host
	}

	return &Client{
		baseURL:    scheme + "://" + host,
		identity:   identity,
		httpClient: &http.Client{},
		stderr:     os.Stderr,
	}
}

// NewWithBaseURL builds a Client against an explicit base URL (primarily for tests).
func NewWithBaseURL(baseURL string, identity AuthMode, hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{}
	}
	return &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		identity:   identity,
		httpClient: hc,
		stderr:     os.Stderr,
	}
}

// BaseURL returns the resolved server base URL.
func (c *Client) BaseURL() string {
	return c.baseURL
}

// SetStderr overrides where diagnostic error messages are written (default os.Stderr).
func (c *Client) SetStderr(w io.Writer) {
	if w == nil {
		w = os.Stderr
	}
	c.stderr = w
}

func (c *Client) errOut() io.Writer {
	if c.stderr != nil {
		return c.stderr
	}
	return os.Stderr
}

// Get performs GET baseURL+path.
func (c *Client) Get(path string) ([]byte, int) {
	resp, code := c.Do(http.MethodGet, path, nil)
	return resp.Body, code
}

// Post performs POST baseURL+path with a JSON-encoded body (when non-nil).
func (c *Client) Post(path string, body any) ([]byte, int) {
	resp, code := c.Do(http.MethodPost, path, body)
	return resp.Body, code
}

// Put performs PUT baseURL+path with a JSON-encoded body (when non-nil).
func (c *Client) Put(path string, body any) ([]byte, int) {
	resp, code := c.Do(http.MethodPut, path, body)
	return resp.Body, code
}

// Delete performs DELETE baseURL+path.
func (c *Client) Delete(path string) ([]byte, int) {
	resp, code := c.Do(http.MethodDelete, path, nil)
	return resp.Body, code
}

// apiErrorPayload decodes both nested {"error":{"code","message"},"missing":[...],"allowed_targets":[...]}
// and flat {"error":"...","message":"..."} server error responses.
type apiErrorPayload struct {
	Error          json.RawMessage `json:"error"`
	Message        string          `json:"message"`
	Missing        []string        `json:"missing"`
	AllowedTargets []string        `json:"allowed_targets"`
}

// DecodeAPIError extracts the structured error code and human-readable message
// from a server JSON error payload (supporting both nested {"error":{"code","message"}}
// and flat {"error":"...","message":"..."} shapes).
func DecodeAPIError(data []byte) (code, msg string) {
	code, msg, _, _ = decodeAPIError(data)
	return code, msg
}

func decodeAPIError(data []byte) (code string, msg string, missing []string, allowed []string) {
	var p apiErrorPayload
	if err := json.Unmarshal(data, &p); err != nil {
		return "", "", nil, nil
	}
	missing = p.Missing
	allowed = p.AllowedTargets

	if len(p.Error) > 0 {
		var nested struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(p.Error, &nested); err == nil && (nested.Code != "" || nested.Message != "") {
			code = nested.Code
			msg = nested.Message
		} else {
			var flat string
			if err := json.Unmarshal(p.Error, &flat); err == nil {
				msg = flat
			}
		}
	}
	if p.Message != "" && msg == "" {
		msg = p.Message
	} else if p.Message != "" && code == "" {
		// Flat payload with both "error" and "message": prefer descriptive "message".
		msg = p.Message
	}
	return code, msg, missing, allowed
}

// Do sends an HTTP request, writes diagnostics to stderr on failure, and maps
// status codes per FR-18:
//   - 2xx → ExitOK (0)
//   - 401 → ExitIdentityUnresolved (3)
//   - 403 → ExitForbidden (4)
//   - 409 with error.code == "gate_not_ready" → ExitForbidden (4)
//   - other non-2xx → ExitOpFailed (1)
func (c *Client) Do(method, path string, body any) (Response, int) {
	return c.do(method, path, body, true)
}

// DoSilent sends an HTTP request and returns the raw Response and FR-18 exit
// code without writing HTTP error responses to stderr, allowing callers to
// inspect status codes / error codes and emit tailored hints. Transport and
// request-encoding errors (StatusCode == 0) are still reported to stderr.
func (c *Client) DoSilent(method, path string, body any) (Response, int) {
	return c.do(method, path, body, false)
}

// PrintError writes the standard diagnostic message for a non-2xx Response to
// stderr, matching Do's error formatting. It is a no-op when resp.StatusCode
// is 0 (already reported as a transport error) or 2xx.
func (c *Client) PrintError(resp Response) {
	if resp.StatusCode == 0 || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return
	}
	c.writeHTTPError(resp.StatusCode, resp.Body)
}

func (c *Client) do(method, path string, body any, printHTTPErrors bool) (Response, int) {
	var bodyReader io.Reader
	if body != nil {
		switch v := body.(type) {
		case []byte:
			bodyReader = bytes.NewReader(v)
		case io.Reader:
			bodyReader = v
		default:
			b, err := json.Marshal(body)
			if err != nil {
				fmt.Fprintf(c.errOut(), "error encoding request body: %v\n", err)
				return Response{}, ExitOpFailed
			}
			bodyReader = bytes.NewReader(b)
		}
	}

	req, err := http.NewRequest(method, c.baseURL+path, bodyReader)
	if err != nil {
		fmt.Fprintf(c.errOut(), "error building request: %v\n", err)
		return Response{}, ExitOpFailed
	}

	// Attach identity headers; token values are never logged or echoed.
	if c.identity.Bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.identity.Bearer)
	} else if c.identity.LocalEmail != "" {
		req.Header.Set("X-Kaos-Local-User", c.identity.LocalEmail)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		fmt.Fprintf(c.errOut(), "error contacting server at %s: %v\n", c.baseURL, err)
		return Response{}, ExitOpFailed
	}
	defer resp.Body.Close()

	data, _ := io.ReadAll(resp.Body)
	out := Response{StatusCode: resp.StatusCode, Body: data}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return out, ExitOK
	}

	code := mapHTTPErrorCode(resp.StatusCode, data)
	if printHTTPErrors {
		c.writeHTTPError(resp.StatusCode, data)
	}
	return out, code
}

func mapHTTPErrorCode(statusCode int, data []byte) int {
	errCode, _, _, _ := decodeAPIError(data)
	switch statusCode {
	case http.StatusUnauthorized:
		return ExitIdentityUnresolved
	case http.StatusForbidden:
		return ExitForbidden
	case http.StatusConflict:
		if errCode == "gate_not_ready" {
			return ExitForbidden
		}
	}
	return ExitOpFailed
}

func (c *Client) writeHTTPError(statusCode int, data []byte) {
	errCode, errMsg, missing, allowed := decodeAPIError(data)

	switch statusCode {
	case http.StatusUnauthorized:
		if errMsg != "" {
			fmt.Fprintf(c.errOut(), "unauthorized: %s\n", errMsg)
		} else {
			fmt.Fprintln(c.errOut(), "unauthorized: identity not accepted by server")
		}
		return

	case http.StatusForbidden:
		if errMsg != "" {
			fmt.Fprintln(c.errOut(), errMsg)
		} else {
			fmt.Fprintln(c.errOut(), "forbidden: insufficient role or disallowed action")
		}
		if len(allowed) > 0 {
			fmt.Fprintf(c.errOut(), "allowed targets: %s\n", strings.Join(allowed, ", "))
		}
		return

	case http.StatusConflict:
		if errCode == "gate_not_ready" {
			if errMsg != "" {
				fmt.Fprintln(c.errOut(), errMsg)
			} else {
				fmt.Fprintln(c.errOut(), "gate_not_ready: required plans are not yet approved")
			}
			if len(missing) > 0 {
				fmt.Fprintf(c.errOut(), "missing required plans: %s\n", strings.Join(missing, ", "))
			}
			return
		}
	}

	if errMsg != "" {
		fmt.Fprintln(c.errOut(), errMsg)
	} else {
		fmt.Fprintf(c.errOut(), "server returned %d: %s\n", statusCode, strings.TrimSpace(string(data)))
	}
}
