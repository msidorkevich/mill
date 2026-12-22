package runner

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"github.com/msidorkevich/mill/internal/host"
)

// apiError is what a runner reported about a failure in structured form: the HTTP status and
// the error's type or code from its JSON error event. Zero fields are unknown.
type apiError struct {
	Status int    // HTTP status, e.g. 429
	Code   string // error type or code, e.g. rate_limit_error, invalid_api_key
}

// rateLimitCodes, authCodes and transientCodes are error types and codes (lower case) the
// providers use for a usage limit, rejected credentials, and a timeout or overload.
var (
	rateLimitCodes = map[string]bool{
		"rate_limit_error": true, "rate_limit_exceeded": true, "rate_limited": true,
		"usage_limit_reached": true, "usage_limit_exceeded": true, "too_many_requests": true,
	}
	authCodes = map[string]bool{
		"authentication_error": true, "invalid_api_key": true, "unauthorized": true,
		"providerautherror": true,
	}
	transientCodes = map[string]bool{
		"overloaded_error": true, "api_error": true, "timeout_error": true,
	}
)

// structuredStatus classifies a structured error: StatusRateLimited, StatusAuth or
// StatusTransient (only when transient is set: the runner retries those), or "" when the
// fields do not decide.
func (e apiError) structuredStatus(transient bool) Status {
	code := strings.ToLower(strings.TrimSpace(e.Code))
	switch {
	case e.Status == 429 || rateLimitCodes[code]:
		return StatusRateLimited
	case e.Status == 401 || authCodes[code]:
		return StatusAuth
	case transient && (transientStatuses[e.Status] || transientCodes[code]):
		return StatusTransient
	}
	return ""
}

// phrases compiles a case-insensitive pattern matching any of the alternatives as whole
// words: neither side may touch a letter or digit, so "429" does not match "4290ms" or
// "1429" and "auth" does not match "author". An underscore counts as a boundary, so
// "rate_limit" matches inside "rate_limit_error".
func phrases(alts ...string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:` + strings.Join(alts, "|") + `)(?:$|[^\pL\pN])`)
}

var (
	// rateLimitText matches a usage limit; 429 counts only next to HTTP, status, code or
	// error, or followed by "Too Many Requests".
	rateLimitText = phrases(`rate limit(?:ed|s)?`, `rate_limit(?:ed)?`, `usage limits?`, `too many requests`,
		`(?:http|status|code|error)[\s:=/]*429`, `429\s+too many requests`)
	// authText matches rejected credentials; 401 counts only next to HTTP, status, code or
	// error (a bare "line 401" is not a login error).
	authText = phrases(`unauthorized`, `invalid api key`, `authentication failed`,
		`failed to authenticate`, `authentication_error`, `(?:http|status|code|error)[\s:=/]*401`)
	// transientText matches an API timeout or overload. The bare word "timeout" is not one:
	// failed results mention timeouts of tests and commands too.
	unreachableText = phrases(`ENOTFOUND`, `ECONNREFUSED`, `ECONNRESET`, `EAI_AGAIN`,
		`can['’]t reach the API server`, `unable to connect to API`, `went to sleep mid-response`,
		`connection (?:refused|closed|reset)`, `socket hang up`, `fetch failed`, `getaddrinfo`,
		`network is unreachable`)
	transientText = phrases(`request timed out`, `overloaded`, `internal server error`)
)

// isRateLimitText reports whether s names a rate or usage limit.
func isRateLimitText(s string) bool { return rateLimitText.MatchString(s) }

// isAuthText reports whether s names an expired login or rejected credentials. A failed user
// or keychain lookup on the machine is not: logging in again does not fix the host.
func isAuthText(s string) bool { return authText.MatchString(s) && !host.IsHostFailureText(s) }

// isUnreachableText reports whether s names an API that could not be reached.
func isUnreachableText(s string) bool { return unreachableText.MatchString(s) }

// isTransientText reports whether s names an API timeout or overload.
func isTransientText(s string) bool { return transientText.MatchString(s) }

// apiErrorJSON is the shape of a provider error object: {"type":..,"code":..,"status":..}
// at the top or under "error".
type apiErrorJSON struct {
	Type       string          `json:"type"`
	Code       json.RawMessage `json:"code"`
	Status     json.RawMessage `json:"status"`
	StatusCode json.RawMessage `json:"statusCode"`
	Error      *apiErrorJSON   `json:"error"`
}

// fields returns the structured fields of an error object, preferring the nested error's.
func (o *apiErrorJSON) fields() apiError {
	var e apiError
	if o == nil {
		return e
	}
	if o.Error != nil {
		e = o.Error.fields()
	}
	if e.Status == 0 {
		e.Status = jsonInt(o.Status)
		if e.Status == 0 {
			e.Status = jsonInt(o.StatusCode)
		}
	}
	if e.Code == "" {
		if c := jsonString(o.Code); c != "" {
			if n, err := strconv.Atoi(c); err == nil {
				if e.Status == 0 {
					e.Status = n // a numeric code is the HTTP status
				}
			} else {
				e.Code = c
			}
		}
		if e.Code == "" && o.Type != "" && o.Type != "error" {
			e.Code = o.Type
		}
	}
	return e
}

// embeddedAPIError reads the structured fields of the first JSON object in text, as in
// `API Error: 529 {"type":"error","error":{"type":"overloaded_error"}}`. It returns the zero
// apiError when text holds none.
func embeddedAPIError(text string) apiError {
	i := strings.IndexByte(text, '{')
	if i < 0 {
		return apiError{}
	}
	var o apiErrorJSON
	if json.NewDecoder(strings.NewReader(text[i:])).Decode(&o) != nil {
		return apiError{}
	}
	return o.fields()
}

// orElse returns e with its zero fields taken from other.
func (e apiError) orElse(other apiError) apiError {
	if e.Status == 0 {
		e.Status = other.Status
	}
	if e.Code == "" {
		e.Code = other.Code
	}
	return e
}

// jsonInt reads a JSON number or numeric string; it returns 0 otherwise.
func jsonInt(raw json.RawMessage) int {
	n, err := strconv.Atoi(jsonString(raw))
	if err != nil {
		return 0
	}
	return n
}

// jsonString reads a JSON string or number as text; it returns "" otherwise.
func jsonString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}
