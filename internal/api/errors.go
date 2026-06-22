package api

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// errorEnvelope is the uniform JSON error body returned by every handler:
// {"error":"human-readable message"}. Messages never contain secrets, token
// hashes, or raw tokens.
type errorEnvelope struct {
	Error string `json:"error"`
}

// writeJSON serializes v as JSON with the given status code. A nil logger is
// tolerated. Encoding failures are logged (without echoing v, which may carry a
// token) since the status/body has already begun.
func writeJSON(w http.ResponseWriter, logger *log.Logger, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if v == nil {
		return
	}
	if err := json.NewEncoder(w).Encode(v); err != nil && logger != nil {
		logger.Printf("api: encode response: %v", err)
	}
}

// writeError writes the standard error envelope with the given status code.
func writeError(w http.ResponseWriter, logger *log.Logger, status int, msg string) {
	writeJSON(w, logger, status, errorEnvelope{Error: msg})
}

// pgUniqueViolation is the PostgreSQL SQLSTATE for a unique-constraint
// violation (duplicate key). Mapped to HTTP 409 Conflict.
const pgUniqueViolation = "23505"

// pgForeignKeyViolation is the PostgreSQL SQLSTATE for a foreign-key violation
// (referenced row absent). Mapped to HTTP 400, since it means the client
// referenced a resource that does not exist.
const pgForeignKeyViolation = "23503"

// statusForError maps a data-access error to an HTTP status and a safe,
// non-leaking client message. Unique-constraint violations become 409;
// foreign-key violations and tenancy domain validation errors become 400;
// everything else is a generic 500 (the underlying error is logged by the
// caller, never returned to clients). The tenancy getters report "not found"
// via a found=false boolean, not an error, so 404 is handled by the handlers.
func statusForError(err error) (int, string) {
	switch {
	case err == nil:
		return http.StatusOK, ""
	case isConflictError(err):
		return http.StatusConflict, "resource already exists"
	case isValidationError(err):
		return http.StatusBadRequest, "invalid request"
	default:
		return http.StatusInternalServerError, "internal error"
	}
}

// isConflictError reports whether err represents a unique-constraint violation
// surfaced from the data-access layer (e.g. duplicate tenant slug, duplicate
// repo path within a tenant, or duplicate (user, repo) grant).
func isConflictError(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == pgUniqueViolation
	}
	return false
}

// isValidationError reports whether err is a client-input validation failure:
// a foreign-key violation (dangling reference) or a tenancy domain validation
// error ("invalid permission", missing required field). These map to HTTP 400.
func isValidationError(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == pgForeignKeyViolation
	}
	msg := err.Error()
	return strings.Contains(msg, "invalid permission") ||
		strings.Contains(msg, "is required") ||
		strings.Contains(msg, "not-null") ||
		strings.Contains(msg, "invalid input")
}
