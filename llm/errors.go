package llm

import (
	"errors"
	"fmt"
)

// ErrorKind groups provider failures by what the caller should do about them.
type ErrorKind string

const (
	ErrRateLimited  ErrorKind = "rate_limited" // 429: wait and retry
	ErrOverloaded   ErrorKind = "overloaded"   // 529, 5xx: retry, maybe another model
	ErrAuth         ErrorKind = "auth"         // 401, 403: fix credentials
	ErrBadRequest   ErrorKind = "bad_request"  // 400, 404, 413: fix the request
	ErrTransport    ErrorKind = "transport"    // no HTTP response at all
	ErrUnclassified ErrorKind = "unclassified"
)

// Error is a model call that failed after the adapter's own retries.
type Error struct {
	Kind      ErrorKind
	Status    int
	RequestID string
	// Message is safe to log and trace: adapters keep URLs and credentials
	// out of it.
	Message string
	// Err is the underlying error. Error() leaves it out because provider
	// errors can carry the full request URL.
	Err error
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("llm %s (HTTP %d, request %s): %s", e.Kind, e.Status, e.RequestID, e.Message)
	}
	return fmt.Sprintf("llm %s: %s", e.Kind, e.Message)
}

func (e *Error) Unwrap() error { return e.Err }

// Retryable reports whether trying the same request later could succeed.
func (e *Error) Retryable() bool {
	switch e.Kind {
	case ErrRateLimited, ErrOverloaded, ErrTransport:
		return true
	}
	return false
}

// KindForStatus maps an HTTP status to an ErrorKind.
func KindForStatus(status int) ErrorKind {
	switch {
	case status == 429:
		return ErrRateLimited
	case status == 401 || status == 403:
		return ErrAuth
	case status >= 500:
		return ErrOverloaded
	case status >= 400:
		return ErrBadRequest
	}
	return ErrUnclassified
}

// IsRetryable reports whether err is an *Error that is worth retrying.
func IsRetryable(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Retryable()
}
