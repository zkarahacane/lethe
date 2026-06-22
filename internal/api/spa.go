package api

import (
	"io/fs"
	"log"
	"net/http"
	"path"
	"strings"
)

// indexFile is the SPA entry document served at the root and as the deep-link /
// refresh fallback.
const indexFile = "index.html"

// assetsPrefix is the directory Vite emits content-hashed, immutable assets
// into. Files under it get a long-lived cache header; everything else (notably
// index.html) is served no-cache so a new deploy is picked up immediately.
const assetsPrefix = "assets/"

// Cache-Control values per D-02: hashed assets are immutable and cached for a
// year; the SPA shell must never be cached so a redeploy is seen at once.
const (
	cacheImmutable = "public, max-age=31536000, immutable"
	cacheNoStore   = "no-cache"
)

// newSPAHandler builds the un-authenticated SPA shell handler over a file system
// already rooted at the built dist/ directory (e.g. the result of
// fs.Sub(console.ConsoleFS, "dist")).
//
// Serving rules (D-01, D-02):
//   - Static files that exist are served by http.FileServerFS, which sets the
//     correct Content-Type from the extension — JS/CSS are never served as
//     text/html (that would break ES-module loading). Files under assets/ get a
//     long-lived immutable cache.
//   - For a GET/HEAD request to a path that does not exist and is NOT under the
//     hashed-assets directory (e.g. /repos/123, /sign-in, /orgs/acme.payments,
//     /users/john.doe@acme), the handler falls back to dist/index.html with HTTP
//     200. This is the SPA deep-link / refresh contract: navigating to a client
//     route or refreshing must load the app, not 404 (SC-1, WEB-02) — even when
//     the route's last segment contains dots (emails, slugs, version-like ids).
//   - An absent path UNDER the hashed-assets directory (assets/...) returns the
//     file server's real 404 — that is the one content-addressed location where a
//     missing file is genuinely an error (a stale bundle reference), so it surfaces
//     instead of being masked by a 200 HTML page.
//   - Non-GET/HEAD methods never fall back; they go straight to the file server,
//     which answers 405 for a method it does not serve.
//
// It returns an error only if index.html cannot be statted in the provided FS —
// a build/programmer error, since the embed directive guarantees the dist tree.
func newSPAHandler(distFS fs.FS, logger *log.Logger) (http.Handler, error) {
	if _, err := fs.Stat(distFS, indexFile); err != nil {
		return nil, err
	}
	fileServer := http.FileServerFS(distFS)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only GET and HEAD ever fall back to the SPA shell; other methods go
		// straight to the file server (which yields 405 for them).
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			fileServer.ServeHTTP(w, r)
			return
		}

		// Normalise the request path into an fs.FS-relative name. fs paths are
		// slash-separated, unrooted, and cleaned.
		name := path.Clean(strings.TrimPrefix(r.URL.Path, "/"))
		if name == "" || name == "." {
			// Root request: serve the SPA shell directly (no-cache).
			serveIndex(w, r, distFS, logger)
			return
		}

		if exists(distFS, name) {
			// Present file: stamp the cache header that matches its kind, then let
			// FileServerFS write the body with the correct MIME type. index.html
			// requested by name is served directly below to avoid the file server's
			// canonical-path redirect (index.html -> ./).
			if name == indexFile {
				serveIndex(w, r, distFS, logger)
				return
			}
			if strings.HasPrefix(name, assetsPrefix) {
				w.Header().Set("Cache-Control", cacheImmutable)
			}
			fileServer.ServeHTTP(w, r)
			return
		}

		// Absent path. Only paths under the hashed-assets directory are
		// content-addressed locations where a missing file is genuinely an error:
		// return the file server's real 404 so a stale bundle reference is not
		// masked. Every other absent path is a client-side route (which may carry
		// dots in its last segment — emails, slugs, version-like ids): serve the
		// SPA shell with 200 so deep links and refreshes load the app (SC-1, WEB-02).
		if strings.HasPrefix(name, assetsPrefix) {
			fileServer.ServeHTTP(w, r) // yields the file server's 404
			return
		}
		serveIndex(w, r, distFS, logger)
	}), nil
}

// exists reports whether name is a regular file in distFS. Directories are not
// treated as servable assets (the SPA addresses files only).
func exists(distFS fs.FS, name string) bool {
	info, err := fs.Stat(distFS, name)
	if err != nil {
		return false
	}
	return !info.IsDir()
}

// serveIndex writes dist/index.html with HTTP 200, an explicit text/html
// Content-Type, and a no-cache header — both for an explicit index request and
// as the deep-link/refresh fallback. It reads the file directly rather than
// routing through the file server, which would 301-redirect index.html to the
// directory root and lose the 200 the SPA contract requires.
func serveIndex(w http.ResponseWriter, r *http.Request, distFS fs.FS, logger *log.Logger) {
	data, err := fs.ReadFile(distFS, indexFile)
	if err != nil {
		// Should be unreachable: newSPAHandler statted index.html at construction.
		if logger != nil {
			logger.Printf("api: spa: read index.html: %v", err)
		}
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", cacheNoStore)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := w.Write(data); err != nil && logger != nil {
		logger.Printf("api: spa: write index.html: %v", err)
	}
}
