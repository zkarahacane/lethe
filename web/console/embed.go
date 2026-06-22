// Package console embeds the built Lethe admin-console SPA (Vue 3 + Vite) so the
// gateway can serve the management UI from its single binary — no Node runtime,
// no extra process, no sidecar.
//
// # Build-time population
//
// ConsoleFS exposes the contents of the dist/ directory, which is produced at
// build time by the Vite build (npm run build) in web/console/. On a clean
// checkout, before any frontend build has run, dist/ contains only the
// committed .gitkeep placeholder — that is the intentional placeholder state
// that lets `go build ./...` succeed without a prior frontend build (the embed
// directive requires the directory to exist). CI/Docker produce the real dist/
// before the Go build runs, so the shipped binary embeds the full SPA bundle.
//
// The directive uses `all:dist` (not a bare `dist/*` glob) so Vite outputs whose
// names begin with `.` or `_` are embedded too — a plain glob would silently
// skip them.
package console

import "embed"

//go:embed all:dist
var ConsoleFS embed.FS
