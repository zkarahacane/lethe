package main

import (
	"log"
	"log/slog"
	"os"
	"strings"
)

// LETHE_LOG_FORMAT selects the slog handler. "json" (the default) emits one JSON
// object per record — the production format an LGTM/Loki + Prometheus operator
// expects. "text" emits slog's human-readable key=value format for local dev.
// Any other / empty value falls back to json (lenient, like the rest of Lethe's
// env parsing).
const (
	logFormatJSON = "json"
	logFormatText = "text"
)

// newSlogLogger builds the application *slog.Logger for the gateway from
// LETHE_LOG_FORMAT, writing to w (os.Stderr in production). It is the single
// structured-logging entry point: main.go uses the returned *slog.Logger for new
// startup logs AND derives the bridge *log.Logger (newBridgeLogger) that every
// existing logger.Printf call site flows through — so the migration routes ALL
// gateway output through slog without changing a single downstream signature.
//
// No-secrets discipline is preserved structurally: this constructor adds NO
// attributes of its own (no env dump, no DSN), and the call sites that feed it
// already pass shortHash/opaqueRef-scrubbed values. Switching the transport from
// log.Logger to slog cannot introduce a secret that was not already in the
// message string.
func newSlogLogger(w *os.File, format string) *slog.Logger {
	var handler slog.Handler
	switch strings.ToLower(strings.TrimSpace(format)) {
	case logFormatText:
		handler = slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo})
	default: // json (and empty / unknown → json)
		handler = slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo})
	}
	return slog.New(handler)
}

// newBridgeLogger derives a *log.Logger that writes through slogLogger's
// handler at INFO level. This is the compatibility seam: gateway.New,
// gateway.WriteAuditLine, cgi.Handler.Stderr (via logger.Writer()),
// auth.WithLogger, and api.NewServer all consume a *log.Logger structurally —
// rather than churn every one of those signatures (and their tests) to *slog
// .Logger, the bridge re-homes their existing Printf output onto the slog
// handler. The bridge logger carries NO prefix and NO flags: slog stamps the
// time + level itself, so a downstream `logger.Printf("method=… ")` becomes a
// structured record {"time":…,"level":"INFO","msg":"method=… "} with the
// original operator-greppable line intact in msg.
func newBridgeLogger(slogLogger *slog.Logger) *log.Logger {
	return slog.NewLogLogger(slogLogger.Handler(), slog.LevelInfo)
}
