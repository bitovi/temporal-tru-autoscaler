# Temporal TRU Autoscaler

A Kubernetes operator that automatically scales [Temporal Resource Units (TRU)](https://docs.temporal.io/cloud/capacity-modes) for your Temporal Cloud namespace based on live Actions Per Second (APS) utilization.

Works with any language — Node.js, Python, Java, Go, or anything else using the Temporal SDK. The operator talks directly to Temporal Cloud; your application code is never touched.

## How it works

The operator watches your Temporal Cloud namespace's APS utilization and adjusts TRU capacity up or down to keep utilization within your configured thresholds. It respects Temporal Cloud's billing model by defaulting to a 1-hour cooldown before scaling down (Temporal Cloud bills for the full hour after any TRU change).

## Prerequisites

- Kubernetes cluster (any — local or cloud)
- [Helm 3](https://helm.sh/docs/intro/install/)
- A Temporal Cloud namespace in [**provisioned capacity mode**](https://docs.temporal.io/cloud/capacity-modes) (not on-demand)
- A Temporal Cloud service account API key with Metrics Read-Only (account) and Namespace Admin (namespace) roles — see [Step 3](#3-create-the-credentials-secret)

## Installation

### 1. Add the Helm repository

```bash
helm repo add bitovi https://bitovi.github.io/temporal-tru-autoscaler
helm repo update
```

### 2. Install the operator

```bash
helm install temporal-tru-autoscaler bitovi/temporal-tru-autoscaler \
  --namespace temporal-autoscaler \
  --create-namespace
```

### 3. Create the credentials Secret

The autoscaler needs a **service account** API key (not a personal API key) with two specific roles — one to read metrics, one to update TRU. Using a key that's missing either role is the most common setup mistake.

#### 3a. Create the service account and key

1. Go to **Temporal Cloud UI → Settings → Service Accounts**
2. Click **Create Service Account** and give it a name (e.g. `tru-autoscaler`)
3. Assign **both** of the following roles:
   - **Account-level:** `Metrics Read-Only` — required to query the APS metrics endpoint
   - **Namespace-level:** `Namespace Admin` on the namespace you're managing — required to update provisioned TRU
4. Click **Create**, then **Generate API Key** and copy it (shown only once)

> ⚠️ If you only assign `Metrics Read-Only`, the autoscaler will read APS correctly but get a 403 Unauthorized when it tries to scale. Both roles must be on the same service account.

#### 3b. Store the key as a Kubernetes Secret

```bash
kubectl create secret generic temporal-cloud-api-key \
  --namespace temporal-autoscaler \
  --from-literal=apiKey=<your-temporal-cloud-api-key> \
  --from-literal=accountId=<your-account-id>
```

### 4. Create a TemporalTRUAutoscaler resource

Create one resource per Temporal Cloud namespace you want to manage:

```yaml
apiVersion: temporal.bitovi.com/v1alpha1
kind: TemporalTRUAutoscaler
metadata:
  name: my-app-autoscaler
  namespace: temporal-autoscaler
spec:
  temporalNamespace: my-app.abc123      # your Temporal Cloud namespace
  credentialsSecretRef:
    name: temporal-cloud-api-key
  minTRU: 2                             # never scale below this
  maxTRU: 12                            # never scale above this
  scaleUpThreshold: 70                  # scale up when APS > 70% of ceiling
  scaleDownThreshold: 30                # scale down when APS < 30% of ceiling
  scaleUpCooldown: 5m
  scaleDownCooldown: 1h
```

```bash
kubectl apply -f my-app-autoscaler.yaml
```

## Metrics sources

By default the operator reads APS by scraping the Temporal Cloud OpenMetrics endpoint directly. That endpoint is **rate limited to 180 requests per account per hour** (~3/minute) — a single autoscaler at the default 30s reconcile interval already uses 120 of those, so direct scraping only works for **one autoscaler per account**, and even then it competes with any Prometheus scraper you already run against the same endpoint.

For anything beyond that, point the autoscaler at the metrics database you export Temporal Cloud metrics into. Anything exposing the standard PromQL query API (`/api/v1/query`) works: Prometheus, Thanos, Mimir, VictoriaMetrics, Grafana Cloud, etc. This also gives you smoother scaling inputs — you can query over a time window instead of the single most recent data point the OpenMetrics endpoint exposes.

If you don't already export Temporal Cloud metrics, add a scrape job following [Temporal's Prometheus integration guide](https://docs.temporal.io/cloud/metrics/openmetrics/metrics-integrations#prometheus-grafana), then configure:

```yaml
spec:
  temporalNamespace: my-app.abc123
  # ...
  metricsSource:
    promql:
      url: http://prometheus.monitoring.svc:9090
      # Optional Secret for endpoints requiring auth. Keys: "bearerToken",
      # or "username"+"password"; add "caCert" (PEM) for a custom TLS CA.
      authSecretRef:
        name: promql-credentials
```

The default query is:

```promql
sum(temporal_cloud_v1_total_action_count{temporal_namespace="{{namespace}}", is_background="false"})
```

`{{namespace}}` is replaced with `spec.temporalNamespace`. Override it with `query:` if your pipeline renames metrics or labels, or to smooth scaling decisions, e.g. scale on the peak over the last 5 minutes:

```yaml
      query: max_over_time(sum(temporal_cloud_v1_total_action_count{temporal_namespace="{{namespace}}", is_background="false"})[5m:1m])
```

> WARNING: Temporal Cloud v1 metrics are **pre-computed per-second rates** stored as gauges — do **not** wrap them in `rate()`. The query must return an instant vector; its summed value is interpreted as current APS.

> **Note on data gaps:** an empty query result is treated as **0 APS** — the same convention as the direct scrape, and necessary so idle namespaces can scale down. The flip side: if your pipeline stops ingesting the series (scrape gap, relabeling, retention), the autoscaler reads zero traffic and may take one scale-down step once the cooldown allows. A windowed query like the `max_over_time` example above rides out short gaps; alert on absence of the series for anything longer.

## Configuration reference

### Spec fields

| Field | Type | Default | Description |
|---|---|---|---|
| `temporalNamespace` | string | required | Temporal Cloud namespace to manage. Format: `name.accountId` |
| `credentialsSecretRef.name` | string | required | Name of the Secret containing `apiKey` (and optionally `accountId`) |
| `metricsSource.promql.url` | string | — | Base URL of a PromQL query API to read APS from (see [Metrics sources](#metrics-sources)) |
| `metricsSource.promql.query` | string | see above | Query override; `{{namespace}}` is replaced with `temporalNamespace` |
| `metricsSource.promql.authSecretRef.name` | string | — | Secret with `bearerToken` or `username`/`password` (+ optional `caCert`) |
| `minTRU` | int | required | Minimum TRU — the operator will never scale below this |
| `maxTRU` | int | required | Maximum TRU — the operator will never scale above this |
| `scaleUpThreshold` | int | `70` | APS utilization % that triggers a scale-up |
| `scaleDownThreshold` | int | `70` | APS utilization % below which scale-down is considered |
| `scaleUpCooldown` | duration | `5m` | Minimum time between scale-up actions |
| `scaleDownCooldown` | duration | `1h` | Minimum time between scale-down actions |

Valid TRU values are: **2, 3, 4, 6, 8, 10, 12** (Temporal Cloud constraint). The operator always rounds to the nearest valid increment.

### Helm values

| Value | Default | Description |
|---|---|---|
| `replicaCount` | `1` | Controller replicas (set `leaderElection: true` if > 1) |
| `controller.reconcileInterval` | `30s` | How often each resource is polled |
| `controller.leaderElection` | `false` | Required when `replicaCount` > 1 |
| `metrics.enabled` | `true` | Expose controller Prometheus metrics |
| `metrics.serviceMonitor.enabled` | `false` | Create a Prometheus ServiceMonitor |

## Observing the operator

```bash
# Watch status
kubectl get ttautoscaler -n temporal-autoscaler -w

# See scale events
kubectl get events -n temporal-autoscaler \
  --field-selector involvedObject.kind=TemporalTRUAutoscaler

# Inspect full status and conditions
kubectl describe ttautoscaler my-app-autoscaler -n temporal-autoscaler

# Tail controller logs
kubectl logs -n temporal-autoscaler \
  -l app.kubernetes.io/name=temporal-tru-autoscaler \
  --follow
```

## Status fields

| Field | Description |
|---|---|
| `currentTRU` | TRU level currently set on the Temporal Cloud namespace |
| `lastScaleTime` | Timestamp of the most recent scale action |
| `lastScaleDirection` | `Up` or `Down` |
| `conditions` | `Ready`, `Scaling`, `AtMinimum`, `AtMaximum` |

## Uninstall

```bash
helm uninstall temporal-tru-autoscaler -n temporal-autoscaler
kubectl delete namespace temporal-autoscaler
```

## Contributing

See [IMPLEMENTATION.md](./IMPLEMENTATION.md) for architecture details, project structure, and local development instructions.

## License

Apache 2.0
