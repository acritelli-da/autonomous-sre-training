package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/example/sports-store/internal/leak"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

//go:embed db/schema.sql
var schemaSQL string

//go:embed db/migrations/*.sql
var migrationsFS embed.FS

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	// Postgres connection settings come from the standard libpq env vars
	// (PGHOST, PGPORT, PGUSER, PGPASSWORD, PGDATABASE, PGSSLMODE), which the
	// Helm chart sets from the CloudNativePG app Secret.
	if os.Getenv("PGHOST") == "" {
		return errors.New("set the PG* environment variables (PGHOST, PGUSER, PGPASSWORD, PGDATABASE)")
	}
	addr := envOr("LISTEN_ADDR", ":8080")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := connect(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()

	if err := migrate(ctx, pool); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	slog.Info("database schema ready")

	store := &Store{db: pool}
	// The home page's product list comes from the catalog service (which
	// caches it in Valkey) when CATALOG_URL is set, otherwise from Postgres.
	// The settings can change while the app runs (see config.go).
	configDir := os.Getenv("CONFIG_DIR")
	catalogCfg, err := loadCatalogConfig(configDir)
	if err != nil {
		return err
	}
	products := newLiveProducts(store, catalogCfg)
	go products.watch(ctx, configDir, catalogCfg)
	app, err := NewApp(store, products)
	if err != nil {
		return err
	}

	prometheus.MustRegister(newPoolCollector(pool))

	// Memory leak failure scenario, driven by demo_settings (see internal/leak).
	go leak.Run(ctx, pool, leak.Config{
		Enabled:       "oomkill_pod = $1", // only the pod named in demo_settings
		SecondsColumn: "oomkill_seconds",
		MetricPrefix:  "sports_store_oomkill_",
	})

	r := chi.NewRouter()
	// instrument wraps Recoverer so a panic is still counted as a 500.
	r.Use(middleware.RequestID, middleware.RealIP, middleware.Logger, instrument, middleware.Recoverer)
	r.Handle("/metrics", promhttp.Handler())
	r.Handle("/static/*", http.FileServerFS(staticFS))
	// Liveness: process is up. Deliberately does not touch the database so a
	// Postgres failover doesn't cause the orchestrator to restart app pods.
	r.Get("/livez", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	// Readiness: process is up and can reach the database.
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := pool.Ping(r.Context()); err != nil {
			http.Error(w, "db unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok"))
	})
	r.Get("/", app.Home)
	r.Post("/cart/add", app.AddToCart)
	r.Post("/cart/update", app.UpdateCart)
	r.Get("/checkout", app.CheckoutPage)
	r.Post("/checkout", app.PlaceOrder)

	srv := &http.Server{Addr: addr, Handler: r, ReadHeaderTimeout: 10 * time.Second}
	errCh := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", addr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		slog.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

// connect retries until Postgres is reachable (useful on first boot).
func connect(ctx context.Context) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, "") // "" = configure from the PG* env vars
	if err != nil {
		return nil, err
	}
	for attempt := 1; ; attempt++ {
		pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err = pool.Ping(pingCtx)
		cancel()
		if err == nil {
			return pool, nil
		}
		if attempt >= 30 {
			pool.Close()
			return nil, fmt.Errorf("database not reachable: %w", err)
		}
		slog.Warn("waiting for database", "attempt", attempt, "err", err)
		select {
		case <-ctx.Done():
			pool.Close()
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// migrate applies the idempotent schema under an advisory lock so that
// multiple app replicas starting at once don't race each other.
func migrate(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(424242)"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, schemaSQL); err != nil {
		return err
	}

	// One-time data migrations (db/migrations/NNN_name.sql), applied in name
	// order and recorded in schema_migrations so each runs exactly once.
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		name       TEXT PRIMARY KEY,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	entries, err := fs.ReadDir(migrationsFS, "db/migrations")
	if err != nil {
		return err
	}
	for _, e := range entries { // ReadDir returns entries sorted by name
		var done bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE name = $1)`, e.Name()).Scan(&done); err != nil {
			return err
		}
		if done {
			continue
		}
		sql, err := migrationsFS.ReadFile("db/migrations/" + e.Name())
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, string(sql)); err != nil {
			return fmt.Errorf("%s: %w", e.Name(), err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (name) VALUES ($1)`, e.Name()); err != nil {
			return err
		}
		slog.Info("applied migration", "name", e.Name())
	}
	return tx.Commit(ctx)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
