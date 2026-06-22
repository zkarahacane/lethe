package metrics

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// pgPoolCollector is a prometheus.Collector that reports pgxpool.Stat() snapshot
// gauges on every scrape. It holds the pool by interface so a nil pool (bolt
// mode) is never wired — main.go only registers this collector when the store
// is Postgres-backed. No label values derive from any connection string: the
// gauges are pool-wide counts only (no PGHOST/PGPASSWORD/etc. ever appear).
type pgPoolCollector struct {
	stat func() *pgxpool.Stat

	total    *prometheus.Desc
	acquired *prometheus.Desc
	idle     *prometheus.Desc
	maxConns *prometheus.Desc
}

// NewPGPoolCollector builds a collector over the given stat snapshot function
// (typically pool.Stat). Register the result on the Prometheus registry to
// surface lethe_pg_pool_* gauges. Returns a prometheus.Collector.
func NewPGPoolCollector(stat func() *pgxpool.Stat) prometheus.Collector {
	return &pgPoolCollector{
		stat:     stat,
		total:    prometheus.NewDesc("lethe_pg_pool_total_conns", "Total connections currently in the pgx pool (idle + in-use).", nil, nil),
		acquired: prometheus.NewDesc("lethe_pg_pool_acquired_conns", "Connections currently acquired (in-use) from the pgx pool.", nil, nil),
		idle:     prometheus.NewDesc("lethe_pg_pool_idle_conns", "Idle connections currently in the pgx pool.", nil, nil),
		maxConns: prometheus.NewDesc("lethe_pg_pool_max_conns", "Configured maximum connections for the pgx pool.", nil, nil),
	}
}

func (c *pgPoolCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.total
	ch <- c.acquired
	ch <- c.idle
	ch <- c.maxConns
}

func (c *pgPoolCollector) Collect(ch chan<- prometheus.Metric) {
	st := c.stat()
	if st == nil {
		return
	}
	ch <- prometheus.MustNewConstMetric(c.total, prometheus.GaugeValue, float64(st.TotalConns()))
	ch <- prometheus.MustNewConstMetric(c.acquired, prometheus.GaugeValue, float64(st.AcquiredConns()))
	ch <- prometheus.MustNewConstMetric(c.idle, prometheus.GaugeValue, float64(st.IdleConns()))
	ch <- prometheus.MustNewConstMetric(c.maxConns, prometheus.GaugeValue, float64(st.MaxConns()))
}
