// Middleware chain for the gateway HTTP layer.
//
// Three handlers, wired by gateway.New in the order
// forceProtocolV1(requestID(accessLog(routeRequest))):
//
//  1. forceProtocolV1 — D-02 SOLE enforcement point for GW-05. Deletes
//     the inbound Git-Protocol header so git-http-backend (further
//     downstream, via cgi.Handler) never sees HTTP_GIT_PROTOCOL and
//     defaults to protocol v1. Do NOT duplicate this enforcement in
//     cgi.go env construction — the middleware is the only place this
//     invariant lives.
//  2. requestID — Honors inbound X-Request-Id (set by the reverse proxy
//     per D-09) or generates a 16-byte hex value from crypto/rand.
//     Echoes back via the response header and exposes via context so
//     cgi.go can quote it in 502 log lines.
//  3. accessLog — One stderr log line per completed request with the
//     operator-greppable fields method= path= status= bytes= duration=
//     req_id=. Records the eventual response status and body size via
//     a statusRecorder wrapper around http.ResponseWriter.
//
// shortHash here is a verbatim copy of internal/cache/cache.go:119-125;
// cgi.go uses it to keep upstream URLs out of log lines (Phase 3
// log-discipline invariant).
package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/zkarahacane/lethe/internal/metrics"
)

// ctxKey is the unexported context-key type for the request ID. Using a
// distinct type prevents collisions with any other package's context keys.
type ctxKey int

const reqIDKey ctxKey = iota

// forceProtocolV1 deletes the inbound Git-Protocol header so downstream
// handlers never observe a protocol-v2 negotiation request. D-02 sole
// enforcement point for GW-05; do not duplicate in cgi.go env
// construction. http.Header.Del operates on the canonical header name,
// so all casing variants of "Git-Protocol" are removed in one call.
func forceProtocolV1(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del("Git-Protocol")
		next.ServeHTTP(w, r)
	})
}

// requestID honors the inbound X-Request-Id (set by the reverse proxy
// per D-09 — Lethe never trusts this value for authorization, only for
// log correlation) or generates a fresh 16-byte hex value via
// crypto/rand. The ID is echoed on the response and stored in the
// request context for downstream handlers.
func requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if id == "" {
			var b [16]byte
			if _, err := rand.Read(b[:]); err != nil {
				// crypto/rand.Read is documented to never fail on a
				// functioning system; the panic here is a hard
				// failure signal in the unreachable case.
				panic("gateway: crypto/rand failed: " + err.Error())
			}
			id = hex.EncodeToString(b[:])
		}
		w.Header().Set("X-Request-Id", id)
		ctx := context.WithValue(r.Context(), reqIDKey, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// reqIDFromContext returns the request ID stored by the requestID
// middleware, or "" if none is present. Exported within the package for
// use by the access log and cgi.go's 502 log line.
func reqIDFromContext(ctx context.Context) string {
	v, _ := ctx.Value(reqIDKey).(string)
	return v
}

// statusRecorder wraps an http.ResponseWriter to capture the status code
// and bytes written so the access log can record them. Initial status
// is 200 — handlers that never call WriteHeader still emit a recorded
// 200 line.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	n, err := s.ResponseWriter.Write(b)
	s.bytes += n
	return n, err
}

// accessLog emits one structured log line per completed request to the
// supplied logger. Format:
//
//	method=GET path=/x/info/refs status=200 bytes=1234 duration=5ms req_id=...
//
// r.URL.Path is the gateway's own inbound URL path — never an upstream
// URL. Upstream references are the responsibility of cgi.go (which
// wraps them via shortHash before logging). This middleware does NOT
// log the upstream URL.
// rec is the metrics recorder; the gateway always passes a non-nil recorder
// (metrics.Nop() when metrics are disabled), so the ObserveHTTP call is an
// unconditional cheap no-op in that case. The recorded path_kind is the
// low-cardinality closed enum from metrics.ClassifyPath — NEVER r.URL.Path — so
// the metric labels can never leak a tenant slug or repo path even though the
// log line (operator-greppable, on the gateway's own stderr) still prints the
// inbound path verbatim.
func accessLog(logger *log.Logger, rec metrics.Recorder, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sr := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sr, r)
		elapsed := time.Since(start)
		logger.Printf("method=%s path=%s status=%d bytes=%d duration=%s req_id=%s",
			r.Method,
			r.URL.Path,
			sr.status,
			sr.bytes,
			elapsed.Round(time.Millisecond),
			reqIDFromContext(r.Context()),
		)
		rec.ObserveHTTP(metrics.ClassifyPath(r), r.Method, sr.status, elapsed.Seconds())
	})
}

// shortHash returns 8 hex chars of sha256(upstream) for log/error
// messages. Verbatim copy of internal/cache/cache.go:119-125 — kept
// in-sync intentionally so the same log discipline applies at every
// boundary that handles an upstream URL. Raw upstream URLs MUST NOT
// appear in shipped logs.
func shortHash(upstream string) string {
	sum := sha256.Sum256([]byte(upstream))
	return hex.EncodeToString(sum[:4])
}

// requireIdentityHeader is the D-13/D-14 chain-level gate for push routes: a
// request missing the configured client-identity header (the reverse proxy's
// X-Forwarded-User or its operator override) is rejected with 401 before the
// handler runs. An empty header value counts as missing (r.Header.Get returns ""
// for both absent and empty).
//
// The two-identity invariant (Phase 3 D-08) keeps client→Lethe authn OUTSIDE
// Lethe: the operator's reverse proxy authenticates the client and injects this
// header (stripping any client-supplied value first). Lethe only enforces that
// the header is present — it never authenticates the client itself.
//
// Production push routes ALWAYS pass through this middleware (RESEARCH §
// Integration Test Harness, Approach 1 — never bypassed in test). servePush
// carries a defense-in-depth duplicate of this check (Plan 04-05 Task 2).
func requireIdentityHeader(headerName string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(headerName) == "" {
			http.Error(w,
				fmt.Sprintf("remote: lethe: missing client identity header (LETHE_REMOTE_USER_HEADER=%s)\n", headerName),
				http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
