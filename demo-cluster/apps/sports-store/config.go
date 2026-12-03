package main

// Live catalog settings. CATALOG_URL and CATALOG_TIMEOUT come from the
// environment, and, when CONFIG_DIR is set, from files of the same names in
// that directory (a mounted ConfigMap), which win over the environment. The
// files are re-read every 10 seconds, and a change is applied to the running
// app without a restart: the next home page uses the new settings.
//
// On Kubernetes the kubelet refreshes a mounted ConfigMap within about a
// minute of an edit, so a ConfigMap change reaches running pods in about a
// minute, with no rollout. scenarios/bad-config.sh uses that to push a bad
// CATALOG_TIMEOUT.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

const configReloadInterval = 10 * time.Second

type catalogConfig struct {
	URL     string        // empty: read products from Postgres
	Timeout time.Duration // catalog client timeout
	raw     map[string]string
}

var catalogKeys = []string{"CATALOG_URL", "CATALOG_TIMEOUT"}

// loadCatalogConfig reads the settings from the environment, then from
// CONFIG_DIR files if set.
func loadCatalogConfig(dir string) (catalogConfig, error) {
	raw := map[string]string{"CATALOG_URL": os.Getenv("CATALOG_URL"), "CATALOG_TIMEOUT": envOr("CATALOG_TIMEOUT", "10s")}
	if dir != "" {
		for _, k := range catalogKeys {
			b, err := os.ReadFile(filepath.Join(dir, k))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return catalogConfig{}, err
			}
			raw[k] = strings.TrimSpace(string(b))
		}
	}
	cfg := catalogConfig{URL: raw["CATALOG_URL"], raw: raw}
	if cfg.URL != "" {
		t, err := time.ParseDuration(raw["CATALOG_TIMEOUT"])
		if err != nil || t <= 0 {
			return catalogConfig{}, fmt.Errorf("CATALOG_TIMEOUT %q: must be a positive duration like 10s", raw["CATALOG_TIMEOUT"])
		}
		cfg.Timeout = t
	}
	return cfg, nil
}

// liveProducts serves the home page's product list from whatever the current
// settings say: the catalog service or Postgres.
type liveProducts struct {
	store   *Store
	current atomic.Pointer[productSource]
}

type productSource struct {
	productLister
	client *catalogClient // nil when reading Postgres
}

func newLiveProducts(store *Store, cfg catalogConfig) *liveProducts {
	l := &liveProducts{store: store}
	l.apply(cfg)
	return l
}

func (l *liveProducts) ListProducts(ctx context.Context) ([]Product, error) {
	return l.current.Load().ListProducts(ctx)
}

func (l *liveProducts) apply(cfg catalogConfig) {
	src := &productSource{productLister: l.store}
	if cfg.URL != "" {
		src.client = newCatalogClient(cfg.URL, cfg.Timeout)
		src.productLister = src.client
		slog.Info("home page products from the catalog service", "url", cfg.URL, "timeout", cfg.Timeout)
	} else {
		slog.Info("home page products from Postgres (CATALOG_URL is empty)")
	}
	if old := l.current.Swap(src); old != nil && old.client != nil {
		old.client.http.CloseIdleConnections()
	}
}

// watch re-reads the settings every 10 seconds and applies changes. An
// invalid change is logged and ignored: the app keeps its last good settings.
func (l *liveProducts) watch(ctx context.Context, dir string, cfg catalogConfig) {
	t := time.NewTicker(configReloadInterval)
	defer t.Stop()
	lastErr := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		next, err := loadCatalogConfig(dir)
		if err != nil {
			if err.Error() != lastErr {
				slog.Error("config change rejected, keeping the current settings", "err", err)
				lastErr = err.Error()
			}
			continue
		}
		lastErr = ""
		var changes []any
		for _, k := range catalogKeys {
			if next.raw[k] != cfg.raw[k] {
				changes = append(changes, k, fmt.Sprintf("%q -> %q", cfg.raw[k], next.raw[k]))
			}
		}
		if len(changes) == 0 {
			continue
		}
		slog.Warn("config reloaded", changes...)
		l.apply(next)
		cfg = next
	}
}
