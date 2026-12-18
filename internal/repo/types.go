// Package repo publishes orc deliverables to a git repository over git's
// smart HTTP protocol, with their files in Git LFS. It cannot run git: it
// writes the objects and the pack itself. It knows nothing of the orc SDK,
// which compiles only to WebAssembly: the plugin's main package converts the
// SDK's types to these, which have the same JSON form, and sends HTTP
// requests through orc for it.
package repo

import (
	"fmt"
	"strings"
)

// Request asks to publish one deliverable instance, as orc sends it.
type Request struct {
	Deliverable string            `json:"deliverable"`
	Hash        string            `json:"hash"`
	Creative    string            `json:"creative_name"`
	Version     int               `json:"version"`
	Name        string            `json:"name"`
	Axes        map[string]string `json:"axes,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Target      *Target           `json:"target"`
	Refs        []string          `json:"refs"`
	Files       []File            `json:"files"`
	Text        map[string]string `json:"text,omitempty"`
	Previous    *Published        `json:"previous,omitempty"`
}

// Target is the part of a target's spec the plugin reads.
type Target struct {
	ID string `json:"id"`
}

// File describes a stored file.
type File struct {
	Ref       string `json:"ref"`
	Size      int64  `json:"size"`
	MediaType string `json:"media_type"`
}

// Published is a publication: its directory in the repository, and where
// to see it.
type Published struct {
	ExternalID string `json:"external_id"`
	URL        string `json:"url,omitempty"`
}

// Error codes orc understands, as in the orc SDK.
const (
	CodeInvalidInput = "invalid_input"
	CodeUnauthorized = "unauthorized"
	CodeForbidden    = "forbidden"
	CodeNotFound     = "not_found"
	CodeRateLimited  = "rate_limited"
	CodeUnavailable  = "unavailable"
	CodeRejected     = "rejected"
	CodeTooLarge     = "too_large"
	CodeInternal     = "internal"
)

// Error is an error with a code orc understands and whether to retry.
type Error struct {
	Code         string
	Message      string
	Retryable    bool
	RetryAfterMS int
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// HTTPRequest is a request orc makes for the plugin. Credential names the
// approved credential orc adds; BodyRef streams a stored file as the body.
type HTTPRequest struct {
	Method     string
	URL        string
	Headers    map[string]string
	Body       []byte
	BodyRef    string
	Credential string
}

// HTTPResponse is orc's reply. Header names are lowercase.
type HTTPResponse struct {
	Status  int
	Headers map[string]string
	Body    []byte
}

// Doer sends a request through orc.
type Doer func(HTTPRequest) (*HTTPResponse, error)

func snippet(body []byte) string {
	s := strings.TrimSpace(string(body))
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}
