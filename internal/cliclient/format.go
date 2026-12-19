// SPDX-License-Identifier: AGPL-3.0-or-later

package cliclient

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// WriteTable writes an aligned table with headers and rows to w.
func WriteTable(w io.Writer, headers []string, rows [][]string) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if len(headers) > 0 {
		if _, err := fmt.Fprintln(tw, strings.Join(headers, "\t")); err != nil {
			return err
		}
	}
	for _, row := range rows {
		if _, err := fmt.Fprintln(tw, strings.Join(row, "\t")); err != nil {
			return err
		}
	}
	return tw.Flush()
}

// WriteJSON writes v as unadorned indented JSON to w.
func WriteJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// FormatUSD formats a USD amount to two decimal places (e.g. "$1.25", "-$0.50").
func FormatUSD(amount float64) string {
	// Round to cents first to avoid "-$0.00".
	cents := math.Round(amount * 100)
	if cents == 0 {
		return "$0.00"
	}
	if cents < 0 {
		return fmt.Sprintf("-$%.2f", -cents/100)
	}
	return fmt.Sprintf("$%.2f", cents/100)
}

// FormatIntComma formats an integer with comma thousand-separators (e.g. 1234567 → "1,234,567").
func FormatIntComma(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	}
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}

	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		b.WriteByte(',')
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

// FormatLocalTime formats t in local time as "2006-01-02 15:04:05", or "-" when zero.
func FormatLocalTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

// FormatDuration formats a duration into a compact human-readable form
// (e.g. "0s", "42s", "1m 24s", "1h 2m").
func FormatDuration(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	totalSec := int64(d / time.Second)
	if totalSec < 60 {
		return fmt.Sprintf("%ds", totalSec)
	}
	if totalSec < 3600 {
		m := totalSec / 60
		s := totalSec % 60
		if s == 0 {
			return fmt.Sprintf("%dm", m)
		}
		return fmt.Sprintf("%dm %ds", m, s)
	}
	h := totalSec / 3600
	m := (totalSec % 3600) / 60
	if m == 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh %dm", h, m)
}

// FormatCostUSD formats a USD cost matching FR-9: "$0.00" when zero, 3 decimal
// places (e.g. "$0.042") when 0 < |amount| < 1.0, and 2 decimal places (e.g.
// "$1.25") when |amount| >= 1.0.
func FormatCostUSD(amount float64) string {
	if amount == 0 {
		return "$0.00"
	}
	abs := math.Abs(amount)
	sign := ""
	if amount < 0 {
		sign = "-"
	}
	if abs < 1.0 {
		milli := math.Round(abs * 1000)
		if milli == 0 {
			return "$0.00"
		}
		if milli >= 1000 {
			return fmt.Sprintf("%s$%.2f", sign, milli/1000)
		}
		return fmt.Sprintf("%s$%.3f", sign, milli/1000)
	}
	cents := math.Round(abs * 100)
	return fmt.Sprintf("%s$%.2f", sign, cents/100)
}

// EscapeArtifactPath URL-escapes each "/" segment of relPath individually while
// preserving "/" separators for /api/p/{project}/artifacts/*path routes.
func EscapeArtifactPath(relPath string) string {
	clean := strings.TrimPrefix(relPath, "/")
	parts := strings.Split(clean, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}
