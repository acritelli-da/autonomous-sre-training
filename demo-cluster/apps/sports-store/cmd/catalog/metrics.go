package main

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// All catalog metrics use the sports_store_catalog_ prefix.
var (
	httpRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "sports_store_catalog_http_requests_total",
		Help: "HTTP requests handled by the catalog service, by method, route pattern and status code.",
	}, []string{"method", "route", "status"})

	httpDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "sports_store_catalog_http_request_duration_seconds",
		Help:    "Catalog service HTTP request latency, by method and route pattern.",
		Buckets: []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
	}, []string{"method", "route"})

	cacheLookups = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "sports_store_catalog_cache_lookups_total",
		Help: "Catalog reads by how they were served: hit, miss, error (Valkey unreachable) or disabled.",
	}, []string{"result"})

	dbReads = promauto.NewCounter(prometheus.CounterOpts{
		Name: "sports_store_catalog_db_reads_total",
		Help: "Catalog reads that went to Postgres.",
	})

	dbReadDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "sports_store_catalog_db_read_duration_seconds",
		Help:    "Time to read the catalog from Postgres, including any configured delay.",
		Buckets: []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
	})

	readDelay = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "sports_store_catalog_read_delay_seconds",
		Help: "Artificial delay (demo_settings.catalog_read_delay_ms) seen on the last Postgres read.",
	})
)

func init() {
	for _, r := range []string{"hit", "miss", "error", "disabled"} {
		cacheLookups.WithLabelValues(r)
	}
}

func registerMetrics(pool *pgxpool.Pool) {
	promauto.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "sports_store_catalog_db_pool_acquired_conns",
		Help: "Postgres connections currently in use by the catalog service.",
	}, func() float64 { return float64(pool.Stat().AcquiredConns()) })
	promauto.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "sports_store_catalog_db_pool_max_conns",
		Help: "Maximum Postgres connections the catalog service may open (DB_MAX_CONNS).",
	}, func() float64 { return float64(pool.Stat().MaxConns()) })
}

func instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		defer func() {
			route := "unmatched"
			if rc := chi.RouteContext(r.Context()); rc != nil && rc.RoutePattern() != "" {
				route = rc.RoutePattern()
			}
			status := ww.Status()
			if status == 0 {
				status = http.StatusOK
			}
			httpRequests.WithLabelValues(r.Method, route, strconv.Itoa(status)).Inc()
			httpDuration.WithLabelValues(r.Method, route).Observe(time.Since(start).Seconds())
		}()
		next.ServeHTTP(ww, r)
	})
}
