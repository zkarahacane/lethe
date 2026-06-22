// Package inspect — lexicon_embed.go
//
// Embedded EN wordlist FLOOR (quick-260612-hyz FIX 2a). The structured-naming
// dictionary guard (REQ-24-4) used to depend on /usr/share/dict/words being
// present: in containers/CI the file is absent and isDictWord silently degraded
// to the vowel-ratio word-shape heuristic, letting dictionary words (tags,
// graph) surface as org-code candidates. Embedding a filtered public-domain
// wordlist makes dictionary rejection identical with or without a system
// wordlist.
//
// Data provenance (see NOTICE): the BSD/macOS web2 wordlist (public domain),
// filtered to `^[a-z]{3,10}$` (132,858 words, ~1.15MB — well under the 5MB
// embed prohibition). The system wordlist, when readable, is still merged
// ADDITIVELY on top of this floor (lexicon.go::buildENDict).
package inspect

import _ "embed"

// embeddedENWords is the raw newline-separated embedded EN wordlist floor.
// Parsed once into the EN dict by buildENDict (lexicon.go).
//
//go:embed data/en-words.txt
var embeddedENWords string
