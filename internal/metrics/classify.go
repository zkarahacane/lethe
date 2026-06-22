package metrics

import (
	"net/http"
	"strings"
)

// Path-kind enum values. CLOSED set — a request that matches none lands in
// PathKindOther so the path_kind label can never explode from arbitrary URLs.
const (
	PathKindCloneInfoRefs = "clone_info_refs"
	PathKindUploadPack    = "upload_pack"
	PathKindReceivePack   = "receive_pack"
	PathKindHealthz       = "healthz"
	PathKindReadyz        = "readyz"
	PathKindMetrics       = "metrics"
	PathKindOther         = "other"
)

// ClassifyPath maps an inbound request to a low-cardinality path_kind label.
// It looks ONLY at the Smart-HTTP suffix + the service query param + the ops
// endpoints — it NEVER returns the raw repo/tenant path, so the resulting label
// value is drawn from the closed enum above regardless of the URL.
//
// info/refs is split by the service query so a fetch advertisement
// (service=git-upload-pack, the default) is distinguished from a push
// advertisement (service=git-receive-pack); the bare clone advertisement maps
// to clone_info_refs.
func ClassifyPath(r *http.Request) string {
	p := r.URL.Path
	switch {
	case r.Method == http.MethodGet && p == "/healthz":
		return PathKindHealthz
	case r.Method == http.MethodGet && p == "/readyz":
		return PathKindReadyz
	case p == "/metrics":
		return PathKindMetrics
	case strings.HasSuffix(p, "/git-upload-pack"):
		return PathKindUploadPack
	case strings.HasSuffix(p, "/git-receive-pack"):
		return PathKindReceivePack
	case strings.HasSuffix(p, "/info/refs"):
		if r.URL.Query().Get("service") == "git-receive-pack" {
			return PathKindReceivePack
		}
		return PathKindCloneInfoRefs
	default:
		return PathKindOther
	}
}
