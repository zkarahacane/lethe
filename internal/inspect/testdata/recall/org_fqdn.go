// SYNTHETIC FIXTURE — invented org FQDN only (NO client repo content).
// Reproduces the SPIKE-3 full-FQDN + RFC-2606 de-prioritization recall shape:
// a high-occurrence org FQDN under a real TLD that today surfaces only as its
// truncated leftmost label, plus a low-occurrence *.example.com decoy that must
// NOT outrank the real org token.
// Labeled org token: "orgmetrics" (full FQDN: logs-prod3.orgmetrics.net).
package config

const (
	// The real org telemetry endpoint, referenced many times across the app.
	LogsEndpoint    = "logs-prod3.orgmetrics.net"
	MetricsEndpoint = "metrics.orgmetrics.net"
	TracesEndpoint  = "traces.orgmetrics.net"
	AlertsEndpoint  = "alerts.orgmetrics.net"
	IngestEndpoint  = "ingest.orgmetrics.net"
	QueryEndpoint   = "query.orgmetrics.net"

	// An RFC-2606 documentation decoy that occurs fewer times. It must rank
	// BELOW the org domain despite being a valid FQDN candidate.
	DocsHost = "gpu01.example.com"
)
