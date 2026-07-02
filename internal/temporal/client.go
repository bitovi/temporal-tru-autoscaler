// Package temporal provides a client for the Temporal Cloud API and its
// OpenMetrics v1 metrics endpoint.
//
// Temporal Cloud API reference:
//   https://docs.temporal.io/ops
//   https://github.com/temporalio/cloud-api
//
// Metrics endpoint (v1 OpenMetrics):
//   https://metrics.temporal.io/prometheus/metrics
//
// APS metric used: temporal_cloud_v1_total_action_count
// APS limit metric: temporal_cloud_v1_action_limit
//
// TRU management API (REST via Cloud Ops API):
//   GET  https://saas-api.tmprl.cloud/cloud/namespaces/{namespace}
//   POST https://saas-api.tmprl.cloud/cloud/namespaces/{namespace}
package temporal

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"

	"github.com/bitovi/temporal-tru-autoscaler/internal/metrics"
)

const (
	// temporalCloudAPIBase is the base URL for the Temporal Cloud REST API.
	temporalCloudAPIBase = "https://saas-api.tmprl.cloud"

	// metricsEndpointBase is the Temporal Cloud OpenMetrics v1 endpoint.
	// The v0 PromQL endpoint (saas-api.tmprl.cloud/prometheus/metrics) was
	// deprecated 2026-04-02 and will be disabled 2026-10-05.
	metricsEndpointBase = "https://metrics.temporal.io/v1/metrics"

	// apsMetricName is the v1 metric for total actions per second for a namespace.
	apsMetricName = "temporal_cloud_v1_total_action_count"

	// apsLimitMetricName is the v1 metric for the configured APS limit.
	apsLimitMetricName = "temporal_cloud_v1_action_limit"

	// defaultHTTPTimeout is the timeout for all HTTP calls to Temporal Cloud.
	defaultHTTPTimeout = 30 * time.Second
)

// apsPerTRU is the number of Actions Per Second supported by one TRU.
// Source: https://docs.temporal.io/cloud/capacity-modes — "Each TRU supports up to 500 APS"
const apsPerTRU = 500

// validTRUValues are the only TRU increments the Temporal Cloud API accepts.
// Source: https://docs.temporal.io/cloud/capacity-modes
var validTRUValues = []int{2, 3, 4, 6, 8, 10, 12}

// NextValidTRU returns the smallest valid TRU value strictly greater than current.
// Returns current if it is already at the maximum.
func NextValidTRU(current int) int {
	for _, v := range validTRUValues {
		if v > current {
			return v
		}
	}
	return validTRUValues[len(validTRUValues)-1]
}

// PrevValidTRU returns the largest valid TRU value strictly less than current.
// Returns current if it is already at the minimum.
func PrevValidTRU(current int) int {
	prev := validTRUValues[0]
	for _, v := range validTRUValues {
		if v >= current {
			return prev
		}
		prev = v
	}
	return prev
}

// NamespaceInfo contains the TRU level and APS ceiling for a Temporal Cloud namespace.
type NamespaceInfo struct {
	CurrentTRU int
	// APSCeiling is CurrentTRU * apsPerTRU.
	APSCeiling float64
}

// Client communicates with the Temporal Cloud API and metrics endpoint.
type Client struct {
	httpClient        *http.Client
	metricsHTTPClient *http.Client // separate client for metrics; may use mTLS
	metricsUseMTLS    bool         // when true, skip Bearer token on metrics requests
	apiKey            string
	accountID         string
	apiBaseURL        string // overridable for tests
	metricsBaseURL    string // overridable for tests
}

// NewClient creates a new Temporal Cloud client with API key auth for all endpoints.
// accountID is the Temporal Cloud account identifier (shown in the Temporal Cloud UI).
func NewClient(apiKey, accountID string) *Client {
	base := &http.Client{Timeout: defaultHTTPTimeout}
	return &Client{
		httpClient:        base,
		metricsHTTPClient: base,
		apiKey:            apiKey,
		accountID:         accountID,
		apiBaseURL:        temporalCloudAPIBase,
		metricsBaseURL:    metricsEndpointBase,
	}
}

// NewClientWithMTLS creates a Temporal Cloud client that uses mTLS for the metrics
// endpoint. certPEM and keyPEM are PEM-encoded client certificate and private key.
// Use this for Temporal Cloud accounts that have an observability CA cert configured.
// The metrics URL is derived from accountID: https://{accountID}.tmprl.cloud/prometheus/metrics
func NewClientWithMTLS(apiKey, accountID string, certPEM, keyPEM []byte) (*Client, error) {
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("parsing observability mTLS cert/key: %w", err)
	}
	metricsTransport := &http.Transport{
		TLSClientConfig: &tls.Config{
			Certificates: []tls.Certificate{cert},
		},
	}
	// Account-specific mTLS metrics endpoint uses the PromQL API.
	// Base URL is set to the query endpoint; namespace filter is applied in the query param.
	accountMetricsURL := fmt.Sprintf("https://%s.tmprl.cloud/prometheus/api/v1/query", accountID)
	base := &http.Client{Timeout: defaultHTTPTimeout}
	return &Client{
		httpClient:        base,
		metricsHTTPClient: &http.Client{Timeout: defaultHTTPTimeout, Transport: metricsTransport},
		metricsUseMTLS:    true,
		apiKey:            apiKey,
		accountID:         accountID,
		apiBaseURL:        temporalCloudAPIBase,
		metricsBaseURL:    accountMetricsURL,
	}, nil
}

// ---------------------------------------------------------------------------
// Namespace / TRU management
// ---------------------------------------------------------------------------

// namespaceResponse is the JSON shape returned by GET /cloud/namespaces/{namespace}.
// The TRU value lives under spec.capacity_spec.provisioned.value (a float64).
// resource_version is required for optimistic concurrency control on updates.
type namespaceResponse struct {
	Namespace struct {
		Name            string `json:"name"`
		ResourceVersion string `json:"resourceVersion"`
		Spec            struct {
			CapacitySpec struct {
				Provisioned *struct {
					Value float64 `json:"value"`
				} `json:"provisioned"`
			} `json:"capacitySpec"`
		} `json:"spec"`
	} `json:"namespace"`
}

// getNamespaceRaw fetches the raw namespace response from the Temporal Cloud API.
func (c *Client) getNamespaceRaw(ctx context.Context, namespace string) (*namespaceResponse, error) {
	url := fmt.Sprintf("%s/cloud/namespaces/%s", c.apiBaseURL, namespace)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("building namespace request: %w", err)
	}
	c.setAuthHeader(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching namespace info: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("temporal API returned %d: %s", resp.StatusCode, string(body))
	}

	var nsResp namespaceResponse
	if err := json.NewDecoder(resp.Body).Decode(&nsResp); err != nil {
		return nil, fmt.Errorf("decoding namespace response: %w", err)
	}
	return &nsResp, nil
}

// GetNamespaceInfo fetches the current TRU level and derived APS ceiling from
// the Temporal Cloud API for the given namespace name.
func (c *Client) GetNamespaceInfo(ctx context.Context, namespace string) (*NamespaceInfo, error) {
	nsResp, err := c.getNamespaceRaw(ctx, namespace)
	if err != nil {
		return nil, err
	}

	provisioned := nsResp.Namespace.Spec.CapacitySpec.Provisioned
	if provisioned == nil {
		return nil, fmt.Errorf("namespace %s is not in provisioned capacity mode", namespace)
	}

	currentTRU := int(provisioned.Value)
	if currentTRU < 1 {
		currentTRU = validTRUValues[0]
	}

	return &NamespaceInfo{
		CurrentTRU: currentTRU,
		APSCeiling: float64(currentTRU) * apsPerTRU,
	}, nil
}

// SetTRU updates the TRU level for a namespace via the Temporal Cloud API.
// It fetches the current namespace spec first, updates only the capacity field,
// and POSTs the full spec back — required because the API replaces the entire spec,
// and omitting fields like retentionDays causes a 400 error.
func (c *Client) SetTRU(ctx context.Context, namespace string, newTRU int) error {
	getURL := fmt.Sprintf("%s/cloud/namespaces/%s", c.apiBaseURL, namespace)

	getReq, err := http.NewRequestWithContext(ctx, http.MethodGet, getURL, nil)
	if err != nil {
		return fmt.Errorf("building namespace GET request: %w", err)
	}
	c.setAuthHeader(getReq)

	getResp, err := c.httpClient.Do(getReq)
	if err != nil {
		return fmt.Errorf("fetching namespace before TRU update: %w", err)
	}
	getBody, _ := io.ReadAll(getResp.Body)
	getResp.Body.Close()

	if getResp.StatusCode != http.StatusOK {
		return fmt.Errorf("namespace GET returned %d: %s", getResp.StatusCode, string(getBody))
	}

	// Parse the full response as a generic map so we can preserve all spec fields.
	var raw map[string]interface{}
	if err := json.Unmarshal(getBody, &raw); err != nil {
		return fmt.Errorf("parsing namespace response: %w", err)
	}

	nsMap, _ := raw["namespace"].(map[string]interface{})
	resourceVersion, _ := nsMap["resourceVersion"].(string)
	spec, _ := nsMap["spec"].(map[string]interface{})
	if spec == nil {
		return fmt.Errorf("namespace spec missing from GET response")
	}

	// Update only the capacitySpec.provisioned.value; leave all other fields intact.
	spec["capacitySpec"] = map[string]interface{}{
		"provisioned": map[string]interface{}{
			"value": float64(newTRU),
		},
	}

	payload := map[string]interface{}{
		"spec":            spec,
		"resourceVersion": resourceVersion,
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshaling TRU update payload: %w", err)
	}

	postURL := fmt.Sprintf("%s/cloud/namespaces/%s", c.apiBaseURL, namespace)
	postReq, err := http.NewRequestWithContext(ctx, http.MethodPost, postURL, strings.NewReader(string(payloadBytes)))
	if err != nil {
		return fmt.Errorf("building TRU update request: %w", err)
	}
	c.setAuthHeader(postReq)
	postReq.Header.Set("Content-Type", "application/json")

	postResp, err := c.httpClient.Do(postReq)
	if err != nil {
		return fmt.Errorf("calling TRU update API: %w", err)
	}
	defer postResp.Body.Close()

	if postResp.StatusCode != http.StatusOK && postResp.StatusCode != http.StatusNoContent && postResp.StatusCode != http.StatusAccepted {
		respBody, _ := io.ReadAll(postResp.Body)
		return fmt.Errorf("temporal API returned %d on TRU update: %s", postResp.StatusCode, string(respBody))
	}

	return nil
}

// ---------------------------------------------------------------------------
// Prometheus metrics (APS)
// ---------------------------------------------------------------------------

// GetCurrentAPS queries the Temporal Cloud metrics endpoint and returns the
// current Actions Per Second for the given namespace.
// For API key mode it uses the OpenMetrics v1 scrape endpoint (text format).
// For mTLS mode it uses the account-specific PromQL API (JSON format).
func (c *Client) GetCurrentAPS(ctx context.Context, namespace string) (float64, error) {
	if c.metricsUseMTLS {
		return c.getCurrentAPSViaPromQL(ctx, namespace)
	}
	return c.getCurrentAPSViaOpenMetrics(ctx, namespace)
}

// getCurrentAPSViaOpenMetrics fetches APS from the global OpenMetrics v1 endpoint.
func (c *Client) getCurrentAPSViaOpenMetrics(ctx context.Context, namespace string) (float64, error) {
	// The v1 endpoint does not filter by namespace server-side; we filter by
	// the temporal_namespace label in parseAPSFromMetrics instead.
	url := c.metricsBaseURL

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, fmt.Errorf("building metrics request: %w", err)
	}
	c.setAuthHeader(req)
	req.Header.Set("Accept", "text/plain; version=0.0.4")

	resp, err := c.metricsHTTPClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("fetching metrics: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("metrics endpoint returned %d: %s", resp.StatusCode, string(body))
	}

	return parseAPSFromMetrics(resp.Body, namespace)
}

// getCurrentAPSViaPromQL fetches APS from the account-specific PromQL API (mTLS).
// It tries the v0 metric name first, then v1. Background actions (is_background
// label "true") are excluded so all APS sources agree on what counts toward the
// namespace's action limit.
func (c *Client) getCurrentAPSViaPromQL(ctx context.Context, namespace string) (float64, error) {
	for _, metricName := range []string{"temporal_cloud_v0_total_action_count", apsMetricName} {
		query := fmt.Sprintf(`%s{namespace=%q}`, metricName, namespace)
		reqURL := c.metricsBaseURL + "?" + url.Values{"query": {query}}.Encode()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return 0, fmt.Errorf("building PromQL request: %w", err)
		}

		resp, err := c.metricsHTTPClient.Do(req)
		if err != nil {
			return 0, fmt.Errorf("fetching PromQL metrics: %w", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return 0, fmt.Errorf("PromQL endpoint returned %d: %s", resp.StatusCode, string(body))
		}

		samples, err := metrics.ParseInstantVector(body)
		if err != nil {
			return 0, err
		}

		var totalAPS float64
		for _, s := range samples {
			if ns, ok := s.Labels["namespace"]; ok && ns != namespace {
				continue
			}
			if s.Labels["is_background"] == "true" {
				continue
			}
			totalAPS += s.Value
		}

		if len(samples) > 0 {
			return totalAPS, nil
		}
		// No results for this metric name; try the next one.
	}

	// No data for either metric name — namespace has zero traffic.
	return 0, nil
}

// parseAPSFromMetrics parses Prometheus text-format metrics and extracts the APS
// value for the given namespace from temporal_cloud_v1_total_action_count.
// Background actions (is_background label "true") are excluded so all APS
// sources agree on what counts toward the namespace's action limit.
func parseAPSFromMetrics(r io.Reader, namespace string) (float64, error) {
	parser := expfmt.TextParser{}
	metricFamilies, err := parser.TextToMetricFamilies(r)
	if err != nil && len(metricFamilies) == 0 {
		return 0, fmt.Errorf("parsing prometheus metrics: %w", err)
	}

	family, ok := metricFamilies[apsMetricName]
	if !ok {
		// No metric present means zero traffic for this namespace.
		return 0, nil
	}

	var totalAPS float64
	for _, m := range family.GetMetric() {
		if !metricMatchesNamespace(m, namespace) {
			continue
		}
		if labelValue(m, "is_background") == "true" {
			continue
		}
		switch family.GetType() {
		case dto.MetricType_GAUGE:
			totalAPS += m.GetGauge().GetValue()
		case dto.MetricType_COUNTER:
			totalAPS += m.GetCounter().GetValue()
		case dto.MetricType_UNTYPED:
			totalAPS += m.GetUntyped().GetValue()
		}
	}

	return totalAPS, nil
}

// metricMatchesNamespace returns true if the metric's temporal_namespace label
// matches the given namespace, or if no namespace label is present at all.
// The v1 endpoint uses "temporal_namespace" (not "namespace").
func metricMatchesNamespace(m *dto.Metric, namespace string) bool {
	for _, lp := range m.GetLabel() {
		if lp.GetName() == "temporal_namespace" {
			return lp.GetValue() == namespace
		}
	}
	// No temporal_namespace label present — include the metric.
	return true
}

// labelValue returns the value of the named label, or "" when absent.
func labelValue(m *dto.Metric, name string) string {
	for _, lp := range m.GetLabel() {
		if lp.GetName() == name {
			return lp.GetValue()
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func (c *Client) setAuthHeader(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
}
