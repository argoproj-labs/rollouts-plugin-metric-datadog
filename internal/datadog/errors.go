package datadog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"

	"github.com/DataDog/datadog-api-client-go/v2/api/datadog"
)

// maxReasonLen caps the Datadog error text that WithReason adds, because the
// measurement message is stored in the AnalysisRun status.
const maxReasonLen = 200

// TransientError marks an error caused by Datadog itself being unavailable
// (5xx, 429 after SDK retries, timeout, dropped connection), as opposed to a
// setup error (bad query, key, permission, address). Error() returns the
// wrapped text unchanged.
type TransientError struct{ Err error }

func (e *TransientError) Error() string { return e.Err.Error() }
func (e *TransientError) Unwrap() error { return e.Err }

// MarkTransient wraps err in a TransientError when resp or err shows that
// Datadog is unavailable. Anything else, such as an unknown host, a refused
// connection, or a bad certificate, is returned unchanged so it fails closed.
// Only the error type is checked, not the step that failed, so a timeout or EOF
// during DNS, dial, or the TLS handshake (for example, blocked egress) is still
// marked transient.
func MarkTransient(err error, resp *http.Response) error {
	if err == nil {
		return nil
	}
	if isTransient(err, resp) {
		return &TransientError{Err: err}
	}
	return err
}

func isTransient(err error, resp *http.Response) bool {
	if resp != nil && (resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests) {
		return true
	}
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &ne) && ne.Timeout()) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF)
}

// WithReason appends Datadog's error text to err when Datadog answered with an
// error, for example "400 Bad Request: Query parsing error". The SDK error
// text has only the status line and keeps the response body in ErrorBody.
// Any other error is returned unchanged.
func WithReason(err error) error {
	var apiErr datadog.GenericOpenAPIError
	if !errors.As(err, &apiErr) {
		return err
	}
	reason := string(apiErr.ErrorBody)
	var body struct {
		Errors []string `json:"errors"`
	}
	if json.Unmarshal(apiErr.ErrorBody, &body) == nil && len(body.Errors) > 0 {
		reason = strings.Join(body.Errors, "; ")
	}
	reason = strings.Join(strings.Fields(reason), " ")
	if reason == "" {
		return err
	}
	if len(reason) > maxReasonLen {
		reason = strings.ToValidUTF8(reason[:maxReasonLen], "") + "..."
	}
	return fmt.Errorf("%w: %s", err, reason)
}
