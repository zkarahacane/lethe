package metrics

// nopRecorder is the no-op Recorder used when metrics are disabled
// (LETHE_METRICS_ADDR unset). Every method is an empty body so the gateway can
// hold a non-nil Recorder unconditionally and the instrumentation calls are
// effectively free.
type nopRecorder struct{}

// Nop returns the shared no-op Recorder. Default behaviour with metrics
// disabled is byte-identical to a build with no instrumentation at all.
func Nop() Recorder { return nopRecorder{} }

func (nopRecorder) ObserveHTTP(string, string, int, float64)        {}
func (nopRecorder) ObservePipeline(string, string, string, float64) {}
func (nopRecorder) IncCacheRefresh(string)                          {}
func (nopRecorder) IncMappingOp(string, string)                     {}
