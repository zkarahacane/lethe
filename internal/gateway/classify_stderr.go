// Push stderr classifier (D-08, MAP-05 error path).
//
// ClassifyPushStderr maps the captured stderr + exit status of an upstream
// `git push` into exactly one of six categories — accepted,
// non-fast-forward, hook-rejected, auth-failed, upstream-unavailable,
// unknown — and a fixed-vocabulary line.
//
// MAP-05 error-path discipline: PushVerdict.Line is ALWAYS a Lethe-authored
// fixed-vocabulary string prefixed with "remote: lethe: upstream rejected: ".
// Upstream stderr bytes are NEVER returned verbatim to the client (T-04-10).
//
// Check order is specific-before-general: the ref-level markers
// (non-fast-forward, remote rejected) are checked before the transport-level
// fatal: patterns (auth, connectivity), because a single push failure can
// surface multiple markers and the most specific one must win. See
// RESEARCH §"D-08 Stderr Vocabulary Detection".
package gateway

import "regexp"

// PushVerdict is the result of classifying an upstream push attempt.
// Category is the canonical code; Line is the D-08 vocabulary line returned
// to the client (or "" on accepted).
type PushVerdict struct {
	Category string
	Line     string
}

var (
	// rxNonFastForward — ref-level rejection because the remote tip moved. Git
	// reports this two ways depending on WHERE the non-fast-forward is detected:
	//   - "! [rejected] ... (non-fast-forward)" — the client detected it locally
	//     (its remote-tracking ref is behind), or
	//   - "! [remote rejected] ... (non-fast-forward)" — the SERVER rejected it
	//     (e.g. receive.denyNonFastForwards on the upstream, or a forced overwrite
	//     blocked by branch protection).
	// Both carry the "(non-fast-forward)"/"(fetch first)" parenthetical, so the
	// pattern accepts either "[rejected]" or "[remote rejected]". This MUST be
	// matched before rxHookRejected (which also matches "[remote rejected]") so a
	// server-side non-fast-forward is classified specifically as non-fast-forward
	// rather than the generic hook-rejected category (D-08).
	rxNonFastForward = regexp.MustCompile(`(?m)^.*! \[(remote )?rejected\].*\((non-fast-forward|fetch first)\)`)
	// rxHookRejected — server-side hook (pre-receive/update) declined the ref.
	rxHookRejected = regexp.MustCompile(`(?m)^.*! \[remote rejected\]`)
	// rxAuthFailed — Lethe→upstream credential failure (operator concern).
	rxAuthFailed = regexp.MustCompile(`(?i)fatal:.*(authentication failed|could not read (user|pass)|returned error: (401|403))`)
	// rxUpstreamUnavailable — transport-level connectivity/TLS failure.
	rxUpstreamUnavailable = regexp.MustCompile(`(?i)fatal:.*(could not resolve host|connection (timed out|refused)|ssl.*(handshake|verify)|unable to access)`)
)

// ClassifyPushStderr classifies the upstream push outcome. A nil exitErr is
// an accepted push (empty line). Otherwise the stderr is matched against the
// category regexes in specific-before-general order; the default is unknown.
func ClassifyPushStderr(stderr []byte, exitErr error) PushVerdict {
	if exitErr == nil {
		return PushVerdict{Category: "accepted", Line: ""}
	}
	switch {
	case rxNonFastForward.Match(stderr):
		return PushVerdict{
			Category: "non-fast-forward",
			Line:     "remote: lethe: upstream rejected: non-fast-forward",
		}
	case rxHookRejected.Match(stderr):
		return PushVerdict{
			Category: "hook-rejected",
			Line:     "remote: lethe: upstream rejected: hook-rejected",
		}
	case rxAuthFailed.Match(stderr):
		return PushVerdict{
			Category: "auth-failed",
			Line:     "remote: lethe: upstream rejected: auth-failed (operator: check Lethe→upstream credentials)",
		}
	case rxUpstreamUnavailable.Match(stderr):
		return PushVerdict{
			Category: "upstream-unavailable",
			Line:     "remote: lethe: upstream rejected: upstream-unavailable",
		}
	default:
		return PushVerdict{
			Category: "unknown",
			Line:     "remote: lethe: upstream rejected: unknown",
		}
	}
}
