// SPDX-License-Identifier: AGPL-3.0-or-later

package cliclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/coder/websocket"
)

// DialWS opens an authenticated WebSocket connection to c.baseURL+path.
// It converts http:// → ws:// and https:// → wss://, attaches the resolved
// Bearer or X-Kaos-Local-User header (never logging or echoing token values),
// and sets Origin to c.baseURL so loopback connections satisfy
// Server.allowedWSOrigins().
func (c *Client) DialWS(ctx context.Context, path string) (*websocket.Conn, *http.Response, error) {
	wsURL, err := wsURLFromBase(c.baseURL, path)
	if err != nil {
		return nil, nil, err
	}

	headers := make(http.Header)
	if c.identity.Bearer != "" {
		headers.Set("Authorization", "Bearer "+c.identity.Bearer)
	} else if c.identity.LocalEmail != "" {
		headers.Set("X-Kaos-Local-User", c.identity.LocalEmail)
	}
	headers.Set("Origin", c.baseURL)

	opts := &websocket.DialOptions{
		HTTPClient: c.httpClient,
		HTTPHeader: headers,
	}

	conn, resp, err := websocket.Dial(ctx, wsURL, opts)
	if err != nil {
		// Defensive secret hygiene: never leak a bearer token in an error string.
		if c.identity.Bearer != "" && strings.Contains(err.Error(), c.identity.Bearer) {
			return nil, resp, errors.New(strings.ReplaceAll(err.Error(), c.identity.Bearer, "[REDACTED]"))
		}
		return nil, resp, err
	}
	return conn, resp, nil
}

func wsURLFromBase(baseURL, path string) (string, error) {
	switch {
	case strings.HasPrefix(baseURL, "http://"):
		return "ws://" + strings.TrimPrefix(baseURL, "http://") + path, nil
	case strings.HasPrefix(baseURL, "https://"):
		return "wss://" + strings.TrimPrefix(baseURL, "https://") + path, nil
	case strings.HasPrefix(baseURL, "ws://"), strings.HasPrefix(baseURL, "wss://"):
		return baseURL + path, nil
	default:
		return "", fmt.Errorf("unsupported server URL scheme in %q", baseURL)
	}
}
