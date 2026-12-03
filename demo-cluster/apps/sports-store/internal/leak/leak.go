// Package leak implements the memory leak failure scenarios, shared by the
// web app (OOMKill: one named pod) and the catalog service (slow leak: every
// catalog pod).
//
// While the scenario's setting in demo_settings selects this pod, the process allocates
// memory at a steady rate so its container reaches its memory limit about
// the configured number of seconds after the leak starts, and the kernel
// OOMKills it. The flag lives in Postgres, so it survives the restart: the
// new container leaks again, and after a few rounds the pod is in
// CrashLoopBackOff. Clearing the flag frees the memory in running pods.
//
// A pod reads the row when it starts and every 30 seconds after that, so a
// restarted container leaks again right away, while turning the flag on or
// off reaches pods that are already running within 30 seconds.
//
// The limit is read from the container's cgroup (memory.max). Without one
// (e.g. a container with no memory limit) the leak refuses to start, so it
// can never eat the whole node. MEMORY_LIMIT_BYTES overrides the detection.
package leak

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const (
	pollInterval = 30 * time.Second // how often running pods re-read demo_settings
	queryTimeout = 5 * time.Second
	tickInterval = 250 * time.Millisecond
	chunkSize    = 1 << 20 // allocate in 1 MiB chunks
	pageSize     = 4096
)

// Config names the scenario's demo_settings columns and its metrics.
type Config struct {
	// Enabled is a SQL boolean expression over demo_settings that is true
	// when this pod should leak. $1, if used, is this pod's name (its
	// hostname), e.g. "oomkill_pod = $1".
	Enabled       string
	SecondsColumn string // integer column: seconds from leak start to OOMKill
	MetricPrefix  string // e.g. "sports_store_oomkill_" gives sports_store_oomkill_active
}

type leaker struct {
	db    *pgxpool.Pool
	query string
	args  []any
	limit int64 // bytes; 0 = unknown, leak disabled

	enabledGauge, bytesGauge prometheus.Gauge

	enabled    bool
	oomSeconds int
	warned     bool // warned that there is no memory limit
	held       [][]byte
	heldBytes  int64

	// Current leak run: memory use should climb from startUsed to the limit
	// (headroom) over oomSeconds from start.
	start     time.Time
	startUsed int64
	headroom  int64
}

// Run registers the scenario's metrics, then polls demo_settings and drives the
// leak until ctx ends. Call it in its own goroutine.
func Run(ctx context.Context, db *pgxpool.Pool, cfg Config) {
	l := &leaker{
		db:    db,
		query: fmt.Sprintf(`SELECT (%s), %s FROM demo_settings`, cfg.Enabled, cfg.SecondsColumn),
		limit: memoryLimit(),
		enabledGauge: promauto.NewGauge(prometheus.GaugeOpts{
			Name: cfg.MetricPrefix + "active",
			Help: fmt.Sprintf("1 while this pod is leaking memory on purpose (demo_settings: %s).", cfg.Enabled),
		}),
		bytesGauge: promauto.NewGauge(prometheus.GaugeOpts{
			Name: cfg.MetricPrefix + "held_bytes",
			Help: "Memory this pod is holding for the memory leak failure scenario.",
		}),
	}
	if strings.Contains(cfg.Enabled, "$1") {
		host, err := os.Hostname()
		if err != nil {
			slog.Error("memory leak scenario: can't read this pod's name, disabled", "err", err)
			return
		}
		l.args = []any{host}
	}
	promauto.NewGauge(prometheus.GaugeOpts{
		Name: cfg.MetricPrefix + "limit_bytes",
		Help: "Container memory limit the leak aims for (cgroup memory.max or MEMORY_LIMIT_BYTES); 0 = no limit found, so the leak won't run.",
	}).Set(float64(l.limit))
	l.run(ctx)
}

func (l *leaker) run(ctx context.Context) {
	poll := time.NewTicker(pollInterval)
	defer poll.Stop()
	tick := time.NewTicker(tickInterval)
	defer tick.Stop()
	var lastErr bool
	l.poll(ctx, &lastErr)
	for {
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
			l.poll(ctx, &lastErr)
		case <-tick.C:
			if l.enabled {
				l.grow()
			}
		}
	}
}

func (l *leaker) poll(ctx context.Context, lastErr *bool) {
	qctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var enabled bool
	var secs int
	err := l.db.QueryRow(qctx, l.query, l.args...).Scan(&enabled, &secs)
	if errors.Is(err, pgx.ErrNoRows) {
		enabled, err = false, nil
	}
	if err != nil {
		// Keep the current state: a database outage shouldn't stop or start
		// the scenario. Log only when the error starts.
		if !*lastErr && ctx.Err() == nil {
			slog.Warn("memory leak scenario: can't read demo_settings, keeping current state", "err", err)
		}
		*lastErr = true
		return
	}
	*lastErr = false
	if secs < 1 {
		secs = 1
	}

	switch {
	case enabled && l.limit == 0:
		if !l.warned {
			slog.Warn("memory leak scenario requested, but no container memory limit was found; not leaking (set a limit or MEMORY_LIMIT_BYTES)")
			l.warned = true
		}
	case enabled && (!l.enabled || secs != l.oomSeconds):
		l.begin(secs)
	case !enabled && l.enabled:
		l.stop()
	}
}

// begin starts (or re-times) a leak run: from now, add enough memory to go
// past the limit in secs seconds.
func (l *leaker) begin(secs int) {
	used := memoryUsed()
	l.enabled = true
	l.oomSeconds = secs
	l.start = time.Now()
	l.startUsed = used
	l.headroom = max(l.limit-used, chunkSize)
	l.enabledGauge.Set(1)
	slog.Warn("memory leak scenario: leaking memory",
		"limit_mib", l.limit>>20, "used_mib", used>>20, "oom_in_seconds", secs,
		"rate_mib_per_min", float64(l.headroom)/float64(secs)*60/(1<<20))
}

// grow allocates until the container's memory use reaches where it should be
// at this point of the run. It measures actual use each tick (the process's
// own memory grows too under load), so the OOMKill lands close to oomSeconds.
// The target keeps rising past the limit, so the container is always killed.
func (l *leaker) grow() {
	target := l.startUsed + int64(float64(l.headroom)*time.Since(l.start).Seconds()/float64(l.oomSeconds))
	for used := memoryUsed(); used < target; used += chunkSize {
		chunk := make([]byte, chunkSize)
		for i := 0; i < len(chunk); i += pageSize {
			chunk[i] = 1 // touch every page so it is really committed
		}
		l.held = append(l.held, chunk)
		l.heldBytes += chunkSize
	}
	l.bytesGauge.Set(float64(l.heldBytes))
}

func (l *leaker) stop() {
	freed := l.heldBytes
	l.held, l.heldBytes = nil, 0
	l.enabled = false
	l.oomSeconds = 0
	l.enabledGauge.Set(0)
	l.bytesGauge.Set(0)
	debug.FreeOSMemory()
	slog.Info("memory leak scenario: stopped, memory released", "freed_mib", freed>>20)
}

// memoryLimit returns the container memory limit in bytes, or 0 if there is
// none (or it is too large to be a real container limit).
func memoryLimit() int64 {
	if v := os.Getenv("MEMORY_LIMIT_BYTES"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			return n
		}
		slog.Warn("ignoring invalid MEMORY_LIMIT_BYTES", "value", v)
	}
	for _, f := range []string{"/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"} {
		if n, ok := readInt(f); ok {
			if n <= 0 || n >= 1<<40 { // cgroup v1 reports "unlimited" as a huge number
				return 0
			}
			return n
		}
	}
	return 0
}

// memoryUsed returns the container's current memory use: the cgroup's
// count if available, otherwise what the Go runtime got from the OS.
func memoryUsed() int64 {
	for _, f := range []string{"/sys/fs/cgroup/memory.current", "/sys/fs/cgroup/memory/memory.usage_in_bytes"} {
		if n, ok := readInt(f); ok {
			return n
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int64(ms.Sys)
}

// readInt reads a file holding one integer ("max" and errors give ok=false).
func readInt(path string) (int64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}
