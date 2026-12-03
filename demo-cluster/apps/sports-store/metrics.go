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

// All app metrics use the sports_store_ prefix. The Go runtime and process
// collectors (go_*, process_*) come from the default registry.
var (
	httpRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "sports_store_http_requests_total",
		Help: "HTTP requests handled, by method, route pattern and status code.",
	}, []string{"method", "route", "status"})

	httpDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "sports_store_http_request_duration_seconds",
		Help:    "HTTP request latency, by method and route pattern.",
		Buckets: []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
	}, []string{"method", "route"})

	httpInFlight = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "sports_store_http_requests_in_flight",
		Help: "HTTP requests currently being served.",
	})

	cartAdds = promauto.NewCounter(prometheus.CounterOpts{
		Name: "sports_store_cart_adds_total",
		Help: "Successful add-to-cart actions.",
	})

	ordersPlaced = promauto.NewCounter(prometheus.CounterOpts{
		Name: "sports_store_orders_total",
		Help: "Orders placed successfully.",
	})

	orderRevenue = promauto.NewCounter(prometheus.CounterOpts{
		Name: "sports_store_order_revenue_dollars_total",
		Help: "Total value of orders placed, in dollars.",
	})

	checkoutFailures = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "sports_store_checkout_failures_total",
		Help: "Checkouts that did not create an order, by reason (invalid_input, empty_cart, out_of_stock, error).",
	}, []string{"reason"})
)

func init() {
	// Pre-create label values so the series exist (at 0) before the first failure.
	for _, r := range []string{"invalid_input", "empty_cart", "out_of_stock", "error"} {
		checkoutFailures.WithLabelValues(r)
	}
}

// instrument records request count, latency and in-flight requests. The route
// label is chi's route pattern (e.g. "/cart/add"), never the raw URL, so label
// cardinality stays bounded; requests that match no route are "unmatched".
func instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		httpInFlight.Inc()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		defer func() {
			httpInFlight.Dec()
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

// poolCollector exports pgxpool statistics: the app's database connection
// saturation signal.
type poolCollector struct {
	pool *pgxpool.Pool

	acquired, idle, constructing, total, max *prometheus.Desc
	acquireCount, emptyAcquire, canceled     *prometheus.Desc
	acquireSeconds                           *prometheus.Desc
}

func newPoolCollector(pool *pgxpool.Pool) *poolCollector {
	d := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc("sports_store_db_pool_"+name, help, nil, nil)
	}
	return &poolCollector{
		pool:           pool,
		acquired:       d("acquired_connections", "Connections currently checked out by requests."),
		idle:           d("idle_connections", "Idle connections in the pool."),
		constructing:   d("constructing_connections", "Connections being opened."),
		total:          d("total_connections", "Connections in the pool (acquired + idle + constructing)."),
		max:            d("max_connections", "Maximum size of the pool."),
		acquireCount:   d("acquires_total", "Successful connection acquires."),
		emptyAcquire:   d("empty_acquires_total", "Acquires that had to wait because no idle connection was available."),
		canceled:       d("canceled_acquires_total", "Acquires canceled by their context (e.g. request timeout)."),
		acquireSeconds: d("acquire_duration_seconds_total", "Total time spent acquiring connections, including waiting for one to free up."),
	}
}

func (c *poolCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{c.acquired, c.idle, c.constructing, c.total, c.max,
		c.acquireCount, c.emptyAcquire, c.canceled, c.acquireSeconds} {
		ch <- d
	}
}

func (c *poolCollector) Collect(ch chan<- prometheus.Metric) {
	s := c.pool.Stat()
	g := func(d *prometheus.Desc, v float64) { ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v) }
	k := func(d *prometheus.Desc, v float64) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, v)
	}
	g(c.acquired, float64(s.AcquiredConns()))
	g(c.idle, float64(s.IdleConns()))
	g(c.constructing, float64(s.ConstructingConns()))
	g(c.total, float64(s.TotalConns()))
	g(c.max, float64(s.MaxConns()))
	k(c.acquireCount, float64(s.AcquireCount()))
	k(c.emptyAcquire, float64(s.EmptyAcquireCount()))
	k(c.canceled, float64(s.CanceledAcquireCount()))
	k(c.acquireSeconds, s.AcquireDuration().Seconds())
}
