// Package pipeline implements the Phase 2 refresh pipeline that converts
// the upstream Git repository into an anonymized bare repository via the
// `git fast-export | transform blobs | git fast-import` chain.
//
// stream.go: the length-prefixed parser that transforms blob and message
// bodies in flight. Per RESEARCH.md Pattern 1 + Pitfall 2:
//
//	The fast-export stream framing is `data N\n<N bytes>\n` where N is the
//	byte length of the payload. The payload is binary-safe and MUST be
//	read via io.ReadFull(br, make([]byte, N)) — never via a line-based
//	scanner, which would corrupt NUL bytes and treat
//	embedded "data" tokens as nested headers.
//
//	After applying the transform function, the parser emits `data M\n`
//	where M = len(result), NOT the original N (Pitfall 2). Forgetting
//	this length update is the #1 silent-corruption bug — it goes
//	undetected by `git fsck` on individual objects but breaks the
//	fast-import stream parse at the next record boundary.
//
// Non-data lines (blob/commit/tag/mark/reset/from/merge/author/committer/
// tagger/M/D/R/C/N/done) are written through verbatim — they are not
// payloads, just framing metadata that the engine never touches. The single
// exception is the F2 push graft (Plan 06.1-05, TransformFraming): when a
// resolved real-parent SHA is supplied, one `from <RealParent>` framing line is
// injected on the from-less boundary commit record to re-parent a deanonymized
// push onto real upstream history (D-02). Plain Transform performs no graft.
package pipeline

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// TransformFn matches the signature of engine.Engine.Anonymize and
// engine.Engine.Deanonymize so callers (Plan 02-05 pipeline runner) can
// pass an engine method as the fn argument directly, without an adapter.
//
// The binary-passthrough contract is the engine's responsibility, not the
// parser's: `engine.Anonymize` returns its input unchanged when the
// binary gate (NUL-byte detection) triggers. The stream parser therefore
// does NOT need to detect binary itself — it just forwards bytes through
// fn and re-emits the framing with len(result).
type TransformFn func(data []byte) ([]byte, error)

// Transform consumes a git fast-export stream from r, applies fn to every
// `data N` payload, and writes the result to w in the same fast-import-
// compatible framing.
//
// Both r and w are wrapped in 4 MiB buffered I/O — large enough for the
// longest header line emitted by fast-export and small enough to bound
// memory under the 50 MiB engine.MaxInputSize per-blob limit.
//
// On any error the buffered writer is still flushed via defer so partial
// output reaches the consumer (typically the fast-import subprocess);
// fast-import will then fail with a clear "premature end of input" error
// rather than hanging on a half-written buffer.
func Transform(r io.Reader, w io.Writer, fn TransformFn) error {
	return TransformFraming(r, w, fn, nil)
}

// GraftSpec carries the resolved real upstream parent SHA for the F2 push graft
// (Plan 06.1-05). The push handler (internal/gateway) resolves the boundary
// push tuple's anon oldrev to its real upstream commit SHA via the
// AncestryResolver marks-join and threads it here through RunReverse so the
// framing-graft injects `from <RealParent>` on the boundary commit record.
//
// Why only the FIRST parent (no merge-parent field): empirically (git 2.50.1,
// recorded in 06.1-05-SUMMARY.md) `git fast-export <new> --not <old>` does NOT
// emit a graftable `merge <sha>` line for an out-of-range second parent — it
// re-snapshots the out-of-range parent as a synthetic in-range root and DROPS
// the second-parent ref entirely. There is therefore no `merge` line in the
// stream to rewrite. Multi-parent (merge) boundaries are detected and REJECTED
// upstream of the stream, in the push handler, BEFORE RunReverse runs (the
// never-flatten floor, D-02) — the stream only ever grafts the single first
// parent of a linear boundary commit. RealParent is the empty string only when
// the caller passes a nil *GraftSpec (the CREATE / new-root path).
type GraftSpec struct {
	// RealParent is the real upstream first-parent SHA to inject as
	// `from <RealParent>` on the boundary commit record.
	RealParent string
}

// TransformFraming is Transform plus an F2 framing-graft (Plan 06.1-05 Task 1,
// boundary detection corrected in Plan 06.1-07 for CR-01/CR-02).
//
// When graft is non-nil and carries a RealParent, EVERY `commit <ref>` record
// whose commit-message `data` block is reached and is a genuine from-less
// boundary commit (its parent fell below the fast-export `--not <old>` boundary)
// receives a single `from <RealParent>` line, injected immediately AFTER that
// record's commit-message `data` block and BEFORE its file-op section — the only
// position git's fast-import grammar accepts a `from` (a `from` after a file-op
// is rejected as "Unsupported command: from"). This re-parents the deanonymized
// boundary commit onto real upstream history
// (`git merge-base --is-ancestor <RealParent> <newTip>` == 0).
//
// Boundary detection (Plan 06.1-07, CR-02): real `git fast-export` OMITS the
// record separator after a commit-message `data` block — the next command
// (`from`, `merge`, or a file-op) follows immediately, so the previous
// `parentSeen` flag (set from a line-prefix switch) NEVER saw the `from` line and
// the graft fired regardless of whether the commit had a parent. The boundary is
// now determined from the ACTUAL next command token after the message payload:
// the graft fires IFF that token is a file-op (`M`/`D`/`C`/`R`/`N`/`deleteall`)
// or end-of-commit — NEVER when it is `from ` or `merge ` (an inner-range
// `from :mark`, Pitfall 1, is left verbatim and never double-grafted).
//
// Why graft EVERY boundary (not once): a single RealParent is grafted onto every
// from-less boundary commit in the stream so no boundary is ever emitted as a
// flattened root (the CR-01 stream-layer floor). The push handler (Plan 06.1-07
// Task 3) guarantees AT MOST ONE distinct real parent is ever in play per push
// (it rejects any push that would need more than one boundary graft, the
// never-flatten floor D-02), so grafting every boundary with the same RealParent
// is unambiguous and correct.
//
// When graft is nil (Transform's behavior, and the CREATE / new-root push path
// where oldrev=zero), NO graft is performed: a from-less commit is a legitimate
// root and is emitted verbatim.
//
// The `data N` payload length-rewrite (Pitfall 2) is identical to Transform:
// every transformed payload re-emits `data %d` with len(result). The graft is a
// pure framing-line insertion that never touches a `data N` record.
// maxDataLen is the upper bound (in bytes) on a single `data N` payload the
// parser will allocate via make([]byte, n). It guards against two CR-04 inputs
// derived from client-quarantined objects on the push direction:
//
//   - a NEGATIVE length (`data -5`): strconv.ParseInt accepts it cleanly, but
//     make([]byte, n) with n<0 panics ("makeslice: len out of range"), crashing
//     the transformer goroutine and the whole gateway process (a DoS);
//   - an ABSURDLY-LARGE length (`data 999999999999`): make([]byte, n) attempts a
//     ~1 TB allocation, OOM-killing the process.
//
// The cap is set well above the engine's size posture so it NEVER rejects a
// legitimate payload: after Plan 06.1-01 the engine PASSES THROUGH oversized
// content (no reject), so a real blob can exceed engine.DefaultMaxInputSize
// (50 MiB) — e.g. the 64.1 MiB committed `sample-device-plugin` binary in the
// kubernetes/kubernetes validation target. 256 MiB leaves comfortable headroom
// above that committed-binary reality while still rejecting the multi-gigabyte
// allocations a crafted header would request. This is a memory-DoS ceiling on
// the parser's single-payload allocation, NOT a content-viability gate.
const maxDataLen = 256 * 1024 * 1024

func TransformFraming(r io.Reader, w io.Writer, fn TransformFn, graft *GraftSpec) error {
	const bufSize = 4 * 1024 * 1024
	br := bufio.NewReaderSize(r, bufSize)
	bw := bufio.NewWriterSize(w, bufSize)
	defer bw.Flush()

	// graftEnabled is true while a non-empty RealParent was supplied. Unlike the
	// pre-06.1-07 `graftPending`, it does NOT flip to false after the first graft:
	// every from-less boundary commit in the stream is grafted onto the same
	// RealParent (the push handler guarantees a single real parent per push), so
	// no boundary is ever left as a flattened root (CR-01).
	graftEnabled := graft != nil && graft.RealParent != ""

	// inCommit tracks whether the data block most recently entered belongs to a
	// `commit <ref>` record (set true by the `commit ` header, cleared by any
	// non-commit record header). When the commit-message data block is processed
	// and a graft is enabled, the NEXT command token decides the boundary —
	// `parentSeen` is gone (the framing defeats it, CR-02).
	//
	// fast-import's commit grammar is fixed: `commit`, `mark?`, original-oid?,
	// `author?`, `committer`, `data <message>`, then `from?`, `merge*`, then the
	// file-ops (`M`/`D`/...). The ONLY safe injection point for a `from` line is
	// AFTER the commit-message `data` block and BEFORE any `from`/`merge`/file-op
	// — git rejects a `from` that appears after a file-op ("Unsupported command:
	// from"). So the graft fires in the `data` branch, right after the
	// commit-message payload is written, iff the next command is not a parent ref.
	inCommit := false

	for {
		line, err := br.ReadString('\n')
		if err != nil && err != io.EOF {
			return fmt.Errorf("pipeline: read line: %w", err)
		}
		if line == "" && err == io.EOF {
			return nil
		}

		if !strings.HasPrefix(line, "data ") {
			// Track commit-record structure so the boundary graft can fire at the
			// right point. Only meaningful when a graft is enabled.
			if graftEnabled {
				switch {
				case strings.HasPrefix(line, "commit "):
					// Entering a new commit record.
					inCommit = true
				case line == "blob\n" || line == "blob" || strings.HasPrefix(line, "tag ") || strings.HasPrefix(line, "reset "):
					// A new non-commit record begins — we are no longer building a
					// commit header. WR-03: match the `blob` record header on its own
					// line (`"blob\n"`, or `"blob"` at EOF) rather than a bare prefix,
					// to be delimiter-consistent with its commit/tag/reset siblings.
					inCommit = false
				}
			}

			if _, werr := bw.WriteString(line); werr != nil {
				return fmt.Errorf("pipeline: write line: %w", werr)
			}
			if err == io.EOF {
				return nil
			}
			continue
		}

		// `data N\n` header. Parse N, read exactly N bytes (binary-safe).
		// fast-export does NOT emit the `data <<EOF` heredoc form; if we
		// see a non-numeric length we treat it as an opaque line and pass
		// through, defensive only — RESEARCH.md Pitfall 2 lines 562-580.
		//
		// CR-04: extend the opaque-passthrough guard to also catch a NEGATIVE or
		// ABSURDLY-LARGE length BEFORE make([]byte, n). strconv.ParseInt accepts
		// `-5` as a valid int64, so a non-numeric check alone is insufficient:
		// make([]byte, -5) panics ("makeslice: len out of range") and
		// make([]byte, 999999999999) OOMs. Both lengths are now treated exactly
		// like the non-numeric case — written through verbatim, no allocation —
		// so a crafted client-quarantined object cannot crash the transformer.
		nStr := strings.TrimSpace(line[len("data "):])
		n, perr := strconv.ParseInt(nStr, 10, 64)
		if perr != nil || n < 0 || n > maxDataLen {
			if _, werr := bw.WriteString(line); werr != nil {
				return fmt.Errorf("pipeline: write opaque data line: %w", werr)
			}
			if err == io.EOF {
				return nil
			}
			continue
		}

		buf := make([]byte, n)
		if _, rerr := io.ReadFull(br, buf); rerr != nil {
			return fmt.Errorf("pipeline: read data(%d): %w", n, rerr)
		}

		// The record terminator is normally a single newline after the
		// payload. fast-export may omit it at end-of-stream; tolerate EOF.
		sep, sepErr := br.ReadByte()
		if sepErr != nil && sepErr != io.EOF {
			return fmt.Errorf("pipeline: read separator: %w", sepErr)
		}

		result, ferr := fn(buf)
		if ferr != nil {
			return fmt.Errorf("pipeline: transform: %w", ferr)
		}

		// Pitfall 2 mitigation: emit the NEW length, never the original n.
		// Emitting `data %d` with the wrong length silently corrupts the
		// stream — fast-import will misparse the next record boundary and
		// the resulting repo will fail `git fsck` (or worse: succeed fsck
		// but contain corrupt blob data at the byte-shifted offset).
		if _, werr := fmt.Fprintf(bw, "data %d\n", len(result)); werr != nil {
			return fmt.Errorf("pipeline: write data header: %w", werr)
		}
		if _, werr := bw.Write(result); werr != nil {
			return fmt.Errorf("pipeline: write data payload: %w", werr)
		}

		// Write the record separator. fast-export normally terminates a `data`
		// block with a single trailing newline; for a commit-message block it
		// MAY omit the separator and let the next command line follow directly
		// (so `sep` is the first byte of that line, e.g. 'M' or 'f' for `from`).
		// We must emit the real '\n' separator but NOT swallow a non-newline byte
		// that is actually the start of the next command.
		//
		// nextCmd holds the FULL next-command line when the separator was omitted
		// (sep + the rest of that line, read here so the boundary decision can
		// inspect the actual command token — CR-02). It is re-emitted AFTER any
		// graft so command order is preserved. It is "" when sep was a real '\n'
		// separator (the next command is a fresh ReadString iteration) or at EOF.
		var nextCmd string
		if sepErr != io.EOF {
			if sep == '\n' {
				if werr := bw.WriteByte('\n'); werr != nil {
					return fmt.Errorf("pipeline: write separator: %w", werr)
				}
			} else {
				// `sep` is not a separator — it is the first byte of the next
				// command line (the data block carried its own trailing newline
				// inside the payload). Read the rest of that line so we can inspect
				// the command token before deciding to graft, and re-emit it AFTER.
				rest, rerr := br.ReadString('\n')
				if rerr != nil && rerr != io.EOF {
					return fmt.Errorf("pipeline: read next command: %w", rerr)
				}
				nextCmd = string(sep) + rest
			}
		}

		// F2 graft injection point (Plan 06.1-07, CR-02): the commit-message
		// `data` block is the last header element before a commit's parent/file-op
		// section. Graft IFF this data block belonged to a commit record AND the
		// ACTUAL next command is NOT a parent ref (`from `/`merge `). A from-less
		// boundary commit's next command is a file-op (`M`/`D`/`C`/`R`/`N`/
		// `deleteall`) or end-of-commit; an inner commit's next command is its real
		// `from :mark` (Pitfall 1) and must NOT be grafted (no double-from).
		//
		// nextHasParent covers the separator-omitted framing (the realistic case:
		// nextCmd carries the `from`/`merge`). When sep WAS a real '\n', the next
		// command is read on the following loop iteration; a commit whose message
		// block is `\n`-terminated and is genuinely from-less still grafts here
		// (its next line is a file-op read separately), and one carrying an inner
		// `from :mark` after a real separator would be caught — but real
		// fast-export does not emit that separator, so nextCmd is the load-bearing
		// path. We do NOT graft when nextCmd is a parent ref.
		if graftEnabled && inCommit {
			nextHasParent := strings.HasPrefix(nextCmd, "from ") || strings.HasPrefix(nextCmd, "merge ")
			if !nextHasParent {
				if _, werr := fmt.Fprintf(bw, "from %s\n", graft.RealParent); werr != nil {
					return fmt.Errorf("pipeline: write graft from line: %w", werr)
				}
			}
		}
		// A commit's message data block ends the commit-header phase. inCommit is
		// reset so a subsequent non-message data block (e.g. a `blob`) is never
		// mistaken for a commit boundary.
		inCommit = false

		if nextCmd != "" {
			if _, werr := bw.WriteString(nextCmd); werr != nil {
				return fmt.Errorf("pipeline: write next command: %w", werr)
			}
		}
	}
}
