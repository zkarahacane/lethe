<!--
SYNTHETIC FIXTURE — invented org token only (NO client repo content).
SPIKE-3 §4 noise CLASS 2: file-extension / asset-format tokens (dll/otf/ttf/jwk/
jsonl/…) that surface as bare review candidates. This is a PROSE (.md) file, so
the harvest path that fires is email-domain extraction (user@DOMAIN → DOMAIN as a
CategoryFQDN candidate). Every "domain" below is built ENTIRELY from file-format
tokens that live in the Wave-1 fileExtFormatRoots gazetteer, so the per-segment
all-segments-known arm of isGazetteerNoise auto-KEEPs/drops them. The single
planted SYNTHETIC org token is "orgweb" (an org email domain whose SLD is NOT a
format token, so it MUST keep surfacing).

expected-noise (gazetteer should auto-KEEP/drop these FQDN candidates):
  dll.so otf.ttf jwk.jsonl pem.crt eot.woff png.gif yaml.toml json.csv
expected-signal (must STILL surface in top-N in both runs): orgweb
-->
# Asset & format pipeline notes

These notes describe the binary/format conversion pipeline. The bot accounts that
own each conversion stage are addressed below (synthetic addresses only):

- Native library stage:  build-bot@dll.so
- Font subsetting stage:  font-bot@otf.ttf
- Token bundle stage:     token-bot@jwk.jsonl
- Certificate stage:      cert-bot@pem.crt
- Web-font stage:         web-bot@eot.woff
- Raster export stage:    raster-bot@png.gif
- Config emit stage:      config-bot@yaml.toml
- Tabular export stage:   table-bot@json.csv

For pipeline ownership questions, contact the real team mailbox (the ONLY
org-specific address here):

- Owner: platform-team@orgweb.example
- Escalation: oncall@orgweb.example
