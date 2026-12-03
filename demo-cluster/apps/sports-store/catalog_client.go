package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// productLister is where the home page gets the catalog: the catalog service
// when CATALOG_URL is set, otherwise Postgres directly (*Store).
type productLister interface {
	ListProducts(ctx context.Context) ([]Product, error)
}

// catalogClient reads products from the catalog service (cmd/catalog), which
// caches them in Valkey.
type catalogClient struct {
	url  string
	http *http.Client
}

func newCatalogClient(baseURL string, timeout time.Duration) *catalogClient {
	return &catalogClient{
		url:  strings.TrimRight(baseURL, "/") + "/products",
		http: &http.Client{Timeout: timeout},
	}
}

func (c *catalogClient) ListProducts(ctx context.Context) ([]Product, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("catalog service: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("catalog service: %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	var products []Product
	if err := json.NewDecoder(resp.Body).Decode(&products); err != nil {
		return nil, fmt.Errorf("catalog service: decode: %w", err)
	}
	return products, nil
}
