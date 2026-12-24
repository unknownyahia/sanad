package api

import (
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"sanad.internal/internal/journal"
)

// code is one of the stable codes of the contract. Clients decide by it, and people read
// the title and the detail.
type code struct {
	name   string
	status int
	title  string
	retry  time.Duration // when to try again, if that is known
}

var (
	invalidRequest        = code{"invalid_request", 400, "The request is not valid", 0}
	unauthenticated       = code{"unauthenticated", 401, "Sign in first", 0}
	forbidden             = code{"forbidden", 403, "Your role does not allow this", 0}
	notFound              = code{"not_found", 404, "There is no such thing, or you may not see it", 0}
	idempotencyConflict   = code{"idempotency_conflict", 409, "This key belongs to another request", 0}
	idempotencyExpired    = code{"idempotency_expired", 409, "This key is too old", 0}
	operationInProgress   = code{"app_operation_in_progress", 409, "Another operation of this app is open", 0}
	baseConflict          = code{"base_revision_conflict", 409, "The app has another release by now", 0}
	lifecycleConflict     = code{"lifecycle_conflict", 409, "The app is not in the right state for this", 0}
	reconciliationNeeded  = code{"recovery_reconciliation_required", 409, "The platform was restored since this key was made", 0}
	mergeStarted          = code{"merge_started", 409, "The merge is running", 2 * time.Second}
	operationClosed       = code{"operation_closed", 409, "The operation is final", 0}
	writeModeConflict     = code{"write_mode_conflict", 409, "The platform cannot be opened yet", 0}
	requestTooLarge       = code{"request_too_large", 413, "The request is too large", 0}
	unsupportedMediaType  = code{"unsupported_media_type", 415, "The content type is not supported", 0}
	invalidSpec           = code{"invalid_spec", 422, "The spec is not valid", 0}
	policyDenied          = code{"policy_denied", 422, "The platform's rules do not allow this", 0}
	rollbackIneligible    = code{"rollback_ineligible", 422, "This release cannot be restored", 0}
	throttled             = code{"throttled", 429, "Too many requests", time.Second}
	tooManyOpen           = code{"throttled", 429, "Too many open requests", 30 * time.Second}
	internalError         = code{"internal_error", 500, "Something went wrong in the platform", 0}
	dependencyUnavailable = code{"dependency_unavailable", 503, "A part of the platform cannot be reached", 5 * time.Second}
	restrictedMode        = code{"restricted_mode", 503, "New work is paused", 0}
)

// The results of the journal's function accept_operation that are errors, and what to tell the client.
var refusals = map[string]*failure{
	"invalid_request":                  problem(invalidRequest, "Idempotency-Key has to be a UUIDv7 that was made just now, by a clock that is right."),
	"idempotency_conflict":             problem(idempotencyConflict, "Create a new key for a new request."),
	"idempotency_expired":              problem(idempotencyExpired, "Look at the app's history to see whether the request went through. Then send it with a new key."),
	"app_operation_in_progress":        problem(operationInProgress, "Follow that operation, or close it first."),
	"base_revision_conflict":           problem(baseConflict, "Read the app again, and send the request against its current release."),
	"lifecycle_conflict":               problem(lifecycleConflict, "Read the app again. A name can be used anew once its app is archived, and an app can be archived once its workload is removed."),
	"recovery_reconciliation_required": problem(reconciliationNeeded, "Look at the app's history. The first attempt may have been lost or applied. Then read /v1/platform again and create a new key."),
	"restricted_mode":                  problem(restrictedMode, "Reading still works. Try again later."),
	"rollback_ineligible":              problem(rollbackIneligible, "Choose a release that the history marks as eligible for a rollback."),
	"not_found":                        problem(notFound, ""),
}

type violation struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// failure is an error that the client gets to see.
type failure struct {
	code
	detail     string
	operation  string // the one that is in the way, or that the request has started before
	violations []violation
}

func (f *failure) Error() string { return f.name + ": " + f.detail }

func problem(c code, detail string, found ...violation) *failure {
	return &failure{code: c, detail: detail, violations: found}
}

// about names an operation that the caller may read.
func (f *failure) about(operation string) *failure {
	copied := *f
	copied.operation = operation
	return &copied
}

// fail answers with problem details (RFC 9457). An error that is none of the contract's
// goes into the log, and the client gets its correlation ID.
func (c *call) fail(err error) {
	var known *failure
	if !errors.As(err, &known) {
		switch {
		case errors.Is(err, journal.ErrNotFound):
			known = problem(notFound, "")
		case journal.IsAway(err) || errors.Is(err, context.DeadlineExceeded):
			known = problem(dependencyUnavailable, "Send the same request again later, with the same key and epoch.")
		default:
			known = problem(internalError, "Report the correlation ID. You can send the same request again, with the same key and epoch.")
		}
		if known.name != notFound.name {
			slog.Error("a request failed", "correlation_id", c.correlation, "route", c.Pattern, "code", known.name, "error", err.Error())
		}
	}
	c.outcome = known.name
	header := c.w.Header()
	header.Set("Content-Type", "application/problem+json")
	if known.retry > 0 {
		header.Set("Retry-After", strconv.Itoa(int(known.retry/time.Second)))
	}
	c.w.WriteHeader(known.status)
	_ = json.MarshalWrite(c.w, struct {
		Type        string      `json:"type"`
		Title       string      `json:"title"`
		Status      int         `json:"status"`
		Detail      string      `json:"detail,omitempty"`
		Code        string      `json:"code"`
		Correlation string      `json:"correlationId"`
		Operation   string      `json:"operationId,omitempty"`
		Violations  []violation `json:"violations,omitempty"`
	}{"/problems/" + known.name, known.title, known.status, known.detail, known.name, c.correlation, known.operation, known.violations})
}

// answer sends a result.
func (c *call) answer(status int, body any) error {
	text, err := json.Marshal(body)
	if err != nil {
		return err
	}
	c.w.Header().Set("Content-Type", "application/json")
	c.w.WriteHeader(status)
	_, _ = c.w.Write(text) // the client may have gone, and the work is done
	return nil
}

var _ http.Handler = (*server)(nil)
