// seam_export_test.go is the test-only export bridge for the
// package-private serveCGIHandler seam. The two helpers below let the
// black-box integration tests in package gateway_test (Plan 03-03 Task 3)
// reach in, install a spy, capture the constructed *cgi.Handler, and
// restore the original closure via t.Cleanup.
//
// Files ending in _test.go participate only in the test build (Go
// _test.go convention), so neither symbol is reachable from production
// code or from any non-test consumer of the package. This is the
// canonical way to expose internal seams to black-box tests without
// leaking them into the public API.
package gateway

import (
	"net/http"
	"net/http/cgi"
)

// ServeCGIHandlerForTesting returns the current value of the package
// seam. Tests capture the original via this getter, install a spy, and
// restore the original in t.Cleanup so subtest interleaving under
// -race does not produce cross-test contamination.
func ServeCGIHandlerForTesting() func(*cgi.Handler, http.ResponseWriter, *http.Request) {
	return serveCGIHandler
}

// SetServeCGIHandlerForTesting installs fn as the package seam. Pair
// every call with t.Cleanup(func() { SetServeCGIHandlerForTesting(orig) })
// — the seam is package-level state shared across subtests.
func SetServeCGIHandlerForTesting(fn func(*cgi.Handler, http.ResponseWriter, *http.Request)) {
	serveCGIHandler = fn
}
