package utils

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/reportportal/goRP/v5/pkg/openapi"
)

const (
	FirstPage                  = 1                       // Default starting page for pagination
	SingleResult               = 1                       // Default number of results per page
	DefaultPageSize            = 50                      // Default number of elements per page
	DefaultSortingForLaunches  = "startTime,number,DESC" // default sorting order for launches
	DefaultSortingForItems     = "startTime,DESC"        // default sorting order for items
	DefaultSortingForSuites    = "startTime,ASC"         // default sorting order for suites
	DefaultSortingForLogs      = "logTime,ASC"           // default sorting order for logs
	DefaultProviderType        = "launch"                // default provider type
	FilterProviderType         = "filter"                // provider type when using saved filter or composite attribute filter
	DefaultFilterEqHasChildren = "false"                 // items which don't have children
	DefaultFilterEqHasStats    = "true"
	DefaultFilterInType        = "STEP"
	DefaultFilterInTypeSuites  = "SUITE,TEST"
	AllFilterInTypes           = "BEFORE_SUITE,BEFORE_GROUPS,BEFORE_CLASS,BEFORE_TEST,TEST,BEFORE_METHOD,STEP,AFTER_METHOD,AFTER_TEST,AFTER_CLASS,AFTER_GROUPS,AFTER_SUITE"
	DefaultItemLogLevel        = "TRACE" // Default log level for test item logs
	// defaultLaunchesLimitForFilterProvider is the launchesLimit query value when providerType is filter
	// and launches-limit is omitted or zero (matches JSON schema default).
	DefaultLaunchesLimitForFilterProvider uint32 = 600
)

// PaginatedRequest is a generic interface for API requests that support pagination
type PaginatedRequest[T any] interface {
	PagePage(int32) T
	PageSize(int32) T
	PageSort(string) T
}

// SetPaginationProperties returns the standard pagination properties for JSON Schema.
func SetPaginationProperties(sortingParams string) map[string]*jsonschema.Schema {
	// Helper to create JSON default values
	intDefault := func(v int) json.RawMessage {
		b, _ := json.Marshal(v)
		return b
	}
	stringDefault := func(v string) json.RawMessage {
		b, _ := json.Marshal(v)
		return b
	}

	return map[string]*jsonschema.Schema{
		"page": {
			Type:        "integer",
			Description: "Page number",
			Default:     intDefault(FirstPage),
		},
		"page-size": {
			Type:        "integer",
			Description: "Page size",
			Default:     intDefault(DefaultPageSize),
		},
		"page-sort": {
			Type:        "string",
			Description: "Sorting fields and direction",
			Default:     stringDefault(sortingParams),
		},
	}
}

// maxPlainErrorBodyLen caps a non-JSON error body that is still shown to the client.
const maxPlainErrorBodyLen = 300

// apiError is a tool-facing ReportPortal API error: a short text for the MCP client
// that still wraps the original client error for errors.Is/errors.As.
type apiError struct {
	text string
	err  error
}

func (e *apiError) Error() string { return e.text }
func (e *apiError) Unwrap() error { return e.err }

// APIError turns a failed OpenAPI client Execute() result into a short, meaningful error
// for the MCP client: the HTTP status and the reason ReportPortal reports in the error
// body, e.g. "404 Not Found: Launch '999' not found. Did you use correct Launch ID?".
// Errors without an unsuccessful HTTP response (transport failures, body read errors)
// are returned unchanged.
func APIError(err error, response *http.Response) error {
	if err == nil || response == nil || response.StatusCode < 300 {
		return err
	}
	var body []byte
	if response.Body != nil {
		body, _ = io.ReadAll(response.Body)
		_ = response.Body.Close()
	}
	return &apiError{text: HTTPErrorText(response.StatusCode, body), err: err}
}

// HTTPError builds the error for a failed raw HTTP request to ReportPortal, e.g.
// "milestone request failed: 404 Not Found: Milestone '1' not found".
func HTTPError(operation string, statusCode int, body []byte) error {
	return fmt.Errorf("%s failed: %s", operation, HTTPErrorText(statusCode, body))
}

// HTTPErrorText formats an unsuccessful HTTP status and the reason from its body,
// e.g. "403 Forbidden: You do not have enough permissions.".
func HTTPErrorText(statusCode int, body []byte) string {
	text := strconv.Itoa(statusCode)
	if statusText := http.StatusText(statusCode); statusText != "" {
		text += " " + statusText
	}
	if reason := ResponseErrorReason(body); reason != "" {
		text += ": " + reason
	}
	return text
}

// ResponseErrorReason extracts the human-readable reason from a ReportPortal error body.
// It supports the ReportPortal error format ({"errorCode", "message"}), the Spring error
// format ({"error", "message"}) and the OAuth error format ({"error",
// "error_description"}). A short non-JSON, non-HTML body is returned as is; anything
// else yields an empty string, so callers fall back to the HTTP status alone.
func ResponseErrorReason(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return ""
	}
	var rs struct {
		Message          string `json:"message"`
		ErrorDescription string `json:"error_description"`
		Error            any    `json:"error"`
	}
	if json.Unmarshal([]byte(trimmed), &rs) == nil {
		switch {
		case strings.TrimSpace(rs.Message) != "":
			return strings.TrimSpace(rs.Message)
		case strings.TrimSpace(rs.ErrorDescription) != "":
			return strings.TrimSpace(rs.ErrorDescription)
		}
		if errText, ok := rs.Error.(string); ok {
			return strings.TrimSpace(errText)
		}
		return ""
	}
	if json.Valid([]byte(trimmed)) || strings.HasPrefix(trimmed, "<") ||
		len(trimmed) > maxPlainErrorBodyLen {
		return ""
	}
	return trimmed
}

// Helper function to parse timestamp to Unix epoch
func parseTimestampToEpoch(timestampStr string) (int64, error) {
	if timestampStr == "" {
		return 0, fmt.Errorf("empty timestamp")
	}
	// Try parsing as Unix epoch first (if it's all digits)
	if epoch, err := strconv.ParseInt(timestampStr, 10, 64); err == nil {
		// If it's a valid Unix timestamp (positive value)
		if epoch > 0 {
			// If it looks like seconds, convert to milliseconds
			if epoch < 10000000000 { // less than year 2286 in seconds
				return epoch * 1000, nil
			}
			// Assume milliseconds for larger values
			if epoch < 32503680000000 { // roughly year 3000 in milliseconds
				return epoch, nil
			}
		}
	}
	// Try parsing as RFC3339 format (offset with colon, e.g. +00:00 or Z)
	if t, err := time.Parse(time.RFC3339, timestampStr); err == nil {
		return t.UnixMilli(), nil
	}
	// Try parsing as RFC3339Nano (RFC3339 with sub-second precision)
	if t, err := time.Parse(time.RFC3339Nano, timestampStr); err == nil {
		return t.UnixMilli(), nil
	}
	// Try parsing as other common formats
	formats := []string{
		// ISO8601 with numeric timezone offset but no colon (e.g. +0000, -0500)
		// Go's RFC3339 requires a colon; these handle the colon-less variant.
		"2006-01-02T15:04:05.999-0700",
		"2006-01-02T15:04:05-0700",
		// Timezone-less formats (assumed UTC)
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, format := range formats {
		if t, err := time.Parse(format, timestampStr); err == nil {
			return t.UnixMilli(), nil
		}
	}
	return 0, fmt.Errorf("unable to parse timestamp: %s", timestampStr)
}

// ParseTimestampMillis parses a timestamp string (RFC3339 format or Unix epoch seconds/milliseconds)
// and returns the time as Unix milliseconds. Accepts the same formats as other timestamp filters.
func ParseTimestampMillis(timestampStr string) (int64, error) {
	return parseTimestampToEpoch(timestampStr)
}

// processStartTimeFilter processes start time interval filter and returns the formatted filter string
func ProcessStartTimeFilter(filterStartTimeFrom, filterStartTimeTo string) (string, error) {
	// Process start time interval filter
	var filterStartTime string
	if filterStartTimeFrom != "" && filterStartTimeTo != "" {
		fromEpoch, err := parseTimestampToEpoch(filterStartTimeFrom)
		if err != nil {
			return "", fmt.Errorf("invalid from timestamp: %v", err)
		}
		toEpoch, err := parseTimestampToEpoch(filterStartTimeTo)
		if err != nil {
			return "", fmt.Errorf("invalid to timestamp: %v", err)
		}
		if fromEpoch >= toEpoch {
			return "", fmt.Errorf("from timestamp must be earlier than to timestamp")
		}
		// Format as comma-separated values for ReportPortal API
		filterStartTime = fmt.Sprintf("%d,%d", fromEpoch, toEpoch)
	} else if filterStartTimeFrom != "" || filterStartTimeTo != "" {
		return "", fmt.Errorf("both from and to timestamps are required for time interval filter")
	}

	return filterStartTime, nil
}

// ProcessAttributeKeys processes attribute keys by adding ":" suffix where needed
// and combines them with existing attributes.
func ProcessAttributeKeys(filterAttributes, filterAttributeKeys string) string {
	if filterAttributeKeys == "" {
		return filterAttributes
	}

	var processed []string
	for _, key := range strings.Split(filterAttributeKeys, ",") {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}

		if colonIndex := strings.Index(key, ":"); colonIndex > 0 && colonIndex < len(key)-1 {
			processed = append(processed, key[colonIndex+1:]) // Extract postfix
		} else if !strings.HasSuffix(key, ":") {
			processed = append(processed, key+":") // Add suffix
		} else {
			processed = append(processed, key) // Keep as is
		}
	}

	result := strings.Join(processed, ",")
	if filterAttributes != "" && result != "" {
		return filterAttributes + "," + result
	} else if filterAttributes != "" {
		return filterAttributes
	}
	return result
}

func IsTextContent(mediaType string) bool {
	lowerType := strings.ToLower(mediaType)

	// Text types (most common)
	if strings.HasPrefix(lowerType, "text/") {
		return true
	}

	// Popular application types that are text-based
	switch lowerType {
	case "application/json",
		"application/xml",
		"application/javascript",
		"application/xhtml+xml",
		"application/yaml",
		"application/csv":
		return true
	}

	return false
}

// ImageMediaType returns the bare media type (without parameters) of a raster image
// that MCP clients commonly display: PNG, JPEG, GIF or WebP.
// Other types, including SVG, are reported as not supported.
func ImageMediaType(contentType string) (string, bool) {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return "", false
	}
	switch mediaType {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return mediaType, true
	}
	return "", false
}

// isAlreadyClosedError checks if the error indicates that the response body is already closed.
// This helps avoid unnecessary error logging when closing an already-closed body.
func isAlreadyClosedError(err error) bool {
	if err == nil {
		return false
	}

	errStr := err.Error()
	// Common error messages for already-closed bodies across different HTTP implementations
	return strings.Contains(errStr, "use of closed network connection") ||
		strings.Contains(errStr, "http: read on closed response body") ||
		strings.Contains(errStr, "already closed") ||
		strings.Contains(errStr, "connection closed")
}

// readResponseBodyRaw safely reads an HTTP response body and ensures proper cleanup.
// It returns the raw body bytes along with any error, suitable for custom content type handling.
func ReadResponseBodyRaw(response *http.Response) ([]byte, error) {
	// Ensure response body is always closed
	if response == nil || response.Body == nil {
		return nil, fmt.Errorf("empty HTTP response body")
	}
	defer func() {
		if closeErr := response.Body.Close(); closeErr != nil {
			// Only log if it's not a "already closed" type error
			// Some HTTP implementations return specific errors for already-closed bodies
			if !isAlreadyClosedError(closeErr) {
				slog.Error("failed to close response body", "error", closeErr)
			}
		}
	}()

	// Read the response body
	rawBody, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %v", err)
	}

	return rawBody, nil
}

// ReadResponseBody safely reads an HTTP response body and returns the result as an MCP tool result.
//
// IMPORTANT CONTRACT: This function encodes all read/processing failures in the returned
// mcp.CallToolResult structure and does NOT return them via the error return value.
//
// Return values:
//   - *mcp.CallToolResult: Always non-nil. On success, contains the response body as text content.
//     On failure, IsError is set to true and Content contains the error message.
//   - any: Always nil (reserved for future use).
//   - error: Always nil. Failures are reported via CallToolResult.IsError and CallToolResult.Content.
//
// Callers should check result.IsError to determine success/failure, NOT the error return value.
func ReadResponseBody(response *http.Response) (*mcp.CallToolResult, any, error) {
	rawBody, err := ReadResponseBodyRaw(response)
	if err != nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("failed to read response body: %v", err)},
			},
			IsError: true,
		}, nil, nil
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(rawBody)}},
	}, nil, nil
}

// TolerateModelMismatch drops the error the generated OpenAPI client returns when a
// successful (2xx) response does not match its typed model, and returns any other error
// unchanged.
//
// The generated models decode strictly: unknown fields and missing required fields are
// rejected, and polymorphic oneOf values may fail to resolve. ReportPortal adds, removes
// and renames response fields between minor and patch versions, so strict decoding breaks
// tools against instances whose API differs from the spec goRP was generated from.
// The response body stays readable after a decode failure, so callers must use the raw
// body (ReadResponseBody, DecodeAPIResponse) instead of the typed result.
func TolerateModelMismatch(response *http.Response, err error) error {
	var apiErr *openapi.GenericOpenAPIError
	if err != nil && response != nil && response.StatusCode >= 200 && response.StatusCode < 300 &&
		errors.As(err, &apiErr) {
		var path string
		if response.Request != nil && response.Request.URL != nil {
			path = response.Request.URL.Path
		}
		slog.Debug("ignoring ReportPortal response model mismatch", "path", path, "error", err)
		return nil
	}
	return err
}

// ReadAPIResponse turns an OpenAPI client Execute() result into an MCP tool result
// containing the raw response body. See TolerateModelMismatch.
func ReadAPIResponse(response *http.Response, err error) (*mcp.CallToolResult, any, error) {
	if err = TolerateModelMismatch(response, err); err != nil {
		return nil, nil, APIError(err, response)
	}
	return ReadResponseBody(response)
}

// DecodeAPIResponse leniently decodes the raw body of an OpenAPI client Execute() result
// into v. See TolerateModelMismatch.
//
// v must be a plain local type (a struct with only the needed fields, a map or
// json.RawMessage), never a generated openapi model: those models decode strictly in
// their UnmarshalJSON.
func DecodeAPIResponse(response *http.Response, err error, v any) error {
	if err = TolerateModelMismatch(response, err); err != nil {
		return APIError(err, response)
	}
	rawBody, err := ReadResponseBodyRaw(response)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(rawBody, v); err != nil {
		return fmt.Errorf("failed to decode response body: %w", err)
	}
	return nil
}

// ReadAPIMessage turns an OpenAPI client Execute() result for an operation that answers
// with {"message": "..."} into an MCP tool result containing the message.
func ReadAPIMessage(response *http.Response, err error) (*mcp.CallToolResult, any, error) {
	var rs struct {
		Message string `json:"message"`
	}
	if err := DecodeAPIResponse(response, err, &rs); err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: rs.Message}},
	}, nil, nil
}

// FirstPageElement returns the first element of the "content" array of a paged
// ReportPortal response as raw JSON, or false when the page is empty.
func FirstPageElement(response *http.Response, err error) (json.RawMessage, bool, error) {
	var page struct {
		Content []json.RawMessage `json:"content"`
	}
	if err := DecodeAPIResponse(response, err, &page); err != nil {
		return nil, false, err
	}
	if len(page.Content) == 0 {
		return nil, false, nil
	}
	return page.Content[0], true, nil
}

// ParseReportPortalURI parses a ReportPortal URI of the form "reportportal://{part0}/{expectedSegment}/{part2}"
// and extracts the first and third path segments, validating the structure.
//
// Parameters:
//   - uri: The full URI to parse (e.g., "reportportal://myproject/testitem/123")
//   - expectedSegment: The expected middle segment (e.g., "testitem", "launch")
//
// Returns:
//   - part0: The first path segment (typically the projectKey)
//   - part2: The third path segment (typically an ID)
//   - err: Error if the URI format is invalid
func ParseReportPortalURI(uri, expectedSegment string) (part0, part2 string, err error) {
	// Expected format: reportportal://{part0}/{expectedSegment}/{part2}
	if len(uri) < 15 || uri[:15] != "reportportal://" {
		return "", "", fmt.Errorf("invalid URI format: %s", uri)
	}

	// Remove the scheme
	path := uri[15:]

	// Split the path into parts
	parts := []string{}
	start := 0
	for i := 0; i < len(path); i++ {
		if path[i] == '/' {
			if i > start {
				parts = append(parts, path[start:i])
			}
			start = i + 1
		}
	}
	if start < len(path) {
		parts = append(parts, path[start:])
	}

	// Validate format: {part0}/{expectedSegment}/{part2}
	if len(parts) != 3 || parts[1] != expectedSegment {
		return "", "", fmt.Errorf(
			"invalid URI format, expected reportportal://{part0}/%s/{part2}: %s",
			expectedSegment,
			uri,
		)
	}

	part0 = parts[0]
	part2 = parts[2]

	if part0 == "" {
		return "", "", fmt.Errorf("missing first segment in URI: %s", uri)
	}
	if part2 == "" {
		return "", "", fmt.Errorf("missing third segment in URI: %s", uri)
	}

	return part0, part2, nil
}

// NewBaseTransport returns a fresh, independent *http.Transport ready for
// further configuration. When http.DefaultTransport is a *http.Transport it is
// cloned so process-wide defaults (proxy env vars, dial settings, etc.) are
// inherited without risking mutation of the global transport. When the
// assertion fails an equivalent transport is constructed explicitly.
func NewBaseTransport() *http.Transport {
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		return t.Clone()
	}
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}
