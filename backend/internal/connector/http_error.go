package connector

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

const maxHTTPErrorSummaryRunes = 300

// UpstreamHTTPError preserves an upstream HTTP status so callers can tell an
// authentication rejection from transport failures or unrelated HTTP errors.
type UpstreamHTTPError struct {
	StatusCode int
	Summary    string
}

func (e *UpstreamHTTPError) Error() string {
	if e == nil {
		return "upstream HTTP error"
	}
	if e.Summary == "" {
		return fmt.Sprintf("status %d", e.StatusCode)
	}
	return fmt.Sprintf("status %d: %s", e.StatusCode, e.Summary)
}

// IsUnauthorized reports an explicit HTTP 401 response. Other failures,
// including timeouts and 403 responses, do not prove that credentials expired.
func IsUnauthorized(err error) bool {
	var statusErr *UpstreamHTTPError
	return errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusUnauthorized
}

func HTTPStatusError(statusCode int, body []byte) error {
	return &UpstreamHTTPError{
		StatusCode: statusCode,
		Summary:    summarizeHTTPErrorBody(body),
	}
}

func summarizeHTTPErrorBody(body []byte) string {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return ""
	}

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err == nil {
		for _, key := range []string{"message", "error", "detail", "msg"} {
			if value, ok := payload[key]; ok {
				msg := strings.TrimSpace(fmt.Sprint(value))
				if msg != "" {
					return truncateHTTPErrorSummary(collapseHTTPErrorWhitespace(msg))
				}
			}
		}
	}

	if title := htmlTagText(text, "title"); title != "" {
		return truncateHTTPErrorSummary(collapseHTTPErrorWhitespace(title))
	}
	if h1 := htmlTagText(text, "h1"); h1 != "" {
		return truncateHTTPErrorSummary(collapseHTTPErrorWhitespace(h1))
	}

	return truncateHTTPErrorSummary(collapseHTTPErrorWhitespace(text))
}

func htmlTagText(text string, tag string) string {
	lower := strings.ToLower(text)
	open := "<" + tag
	start := strings.Index(lower, open)
	if start < 0 {
		return ""
	}
	gt := strings.Index(lower[start:], ">")
	if gt < 0 {
		return ""
	}
	contentStart := start + gt + 1
	closeTag := "</" + tag + ">"
	end := strings.Index(lower[contentStart:], closeTag)
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(text[contentStart : contentStart+end])
}

func collapseHTTPErrorWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateHTTPErrorSummary(s string) string {
	runes := []rune(s)
	if len(runes) <= maxHTTPErrorSummaryRunes {
		return s
	}
	return string(runes[:maxHTTPErrorSummaryRunes]) + "..."
}
