// Package metrics provides APS (Actions Per Second) sources for the autoscaler.
package metrics

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// APSSource returns the current Actions Per Second for a Temporal Cloud namespace.
// Implemented by temporal.Client (direct OpenMetrics scrape) and PromQLSource.
type APSSource interface {
	GetCurrentAPS(ctx context.Context, namespace string) (float64, error)
}

// namespacePlaceholder is replaced with the Temporal namespace name in queries.
const namespacePlaceholder = "{{namespace}}"

// DefaultQuery computes APS from the Temporal Cloud v1 action count metric.
// v1 metrics are pre-computed per-second rates exposed as gauges, so no rate()
// is applied. is_background="false" restricts the sum to actions that count
// toward the namespace's action limit.
const DefaultQuery = `sum(temporal_cloud_v1_total_action_count{temporal_namespace="` +
	namespacePlaceholder + `", is_background="false"})`

// Auth holds optional credentials for the PromQL endpoint.
// BearerToken takes precedence over Username/Password.
type Auth struct {
	BearerToken string
	Username    string
	Password    string
	// CACertPEM optionally adds a custom CA for TLS verification.
	CACertPEM []byte
}

// Equal reports whether two Auth values hold the same credentials.
func (a Auth) Equal(b Auth) bool {
	return a.BearerToken == b.BearerToken &&
		a.Username == b.Username &&
		a.Password == b.Password &&
		bytes.Equal(a.CACertPEM, b.CACertPEM)
}

// Sample is one time series from a PromQL instant-query result vector.
type Sample struct {
	Labels map[string]string
	Value  float64
}

// ParseInstantVector decodes a PromQL /api/v1/query response body into its
// vector samples. Non-vector result types are rejected, as are NaN/Inf sample
// values, which would otherwise silently poison scaling decisions downstream.
func ParseInstantVector(body []byte) ([]Sample, error) {
	var pr struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			ResultType string          `json:"resultType"`
			Result     json.RawMessage `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &pr); err != nil {
		return nil, fmt.Errorf("parsing promql response: %w", err)
	}
	if pr.Status != "success" {
		return nil, fmt.Errorf("promql query failed: %s", pr.Error)
	}
	if pr.Data.ResultType != "vector" {
		return nil, fmt.Errorf("promql query returned %q, want an instant vector", pr.Data.ResultType)
	}

	var raw []struct {
		Metric map[string]string  `json:"metric"`
		Value  [2]json.RawMessage `json:"value"` // [timestamp, "value"]
	}
	if err := json.Unmarshal(pr.Data.Result, &raw); err != nil {
		return nil, fmt.Errorf("parsing promql result vector: %w", err)
	}

	samples := make([]Sample, 0, len(raw))
	for _, r := range raw {
		var str string
		if err := json.Unmarshal(r.Value[1], &str); err != nil {
			return nil, fmt.Errorf("parsing promql sample value: %w", err)
		}
		v, err := strconv.ParseFloat(str, 64)
		if err != nil {
			return nil, fmt.Errorf("parsing promql sample value: %w", err)
		}
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, fmt.Errorf("promql sample value is %s, want a finite number", str)
		}
		samples = append(samples, Sample{Labels: r.Metric, Value: v})
	}
	return samples, nil
}

// PromQLSource reads APS from any server implementing the standard PromQL
// instant-query API (Prometheus, Thanos, Mimir, VictoriaMetrics, ...).
type PromQLSource struct {
	httpClient *http.Client
	queryURL   string
	query      string
	auth       Auth
}

// NewPromQLSource creates a source that sends instant queries to
// {baseURL}/api/v1/query. An empty query selects DefaultQuery.
func NewPromQLSource(baseURL, query string, auth Auth) (*PromQLSource, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("parsing promql url: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("promql url %q must be absolute with an http or https scheme", baseURL)
	}

	if query == "" {
		query = DefaultQuery
	}

	httpClient := &http.Client{Timeout: 30 * time.Second}
	if len(auth.CACertPEM) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(auth.CACertPEM) {
			return nil, fmt.Errorf("parsing promql CA certificate: no valid PEM certificates found")
		}
		httpClient.Transport = &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool},
		}
	}

	return &PromQLSource{
		httpClient: httpClient,
		queryURL:   strings.TrimSuffix(baseURL, "/") + "/api/v1/query",
		query:      query,
		auth:       auth,
	}, nil
}

// escapeLabelValue escapes a value for interpolation inside a double-quoted
// PromQL string, which follows Go escaping rules.
func escapeLabelValue(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

// GetCurrentAPS executes the configured query with {{namespace}} substituted
// and returns the sum of the resulting vector's samples. An empty result is
// treated as zero traffic, consistent with the direct-scrape source.
func (s *PromQLSource) GetCurrentAPS(ctx context.Context, namespace string) (float64, error) {
	query := strings.ReplaceAll(s.query, namespacePlaceholder, escapeLabelValue(namespace))

	reqURL := s.queryURL + "?" + url.Values{"query": {query}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return 0, fmt.Errorf("building promql request: %w", err)
	}
	switch {
	case s.auth.BearerToken != "":
		req.Header.Set("Authorization", "Bearer "+s.auth.BearerToken)
	case s.auth.Username != "":
		req.SetBasicAuth(s.auth.Username, s.auth.Password)
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("querying promql endpoint: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, fmt.Errorf("reading promql response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("promql endpoint returned %d: %s", resp.StatusCode, string(body))
	}

	samples, err := ParseInstantVector(body)
	if err != nil {
		return 0, err
	}

	var total float64
	for _, sample := range samples {
		total += sample.Value
	}
	return total, nil
}
