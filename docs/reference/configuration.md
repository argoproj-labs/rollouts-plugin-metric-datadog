# Configuration reference

You configure every metric in an AnalysisTemplate that uses this plugin under the plugin key `argoproj-labs/rollouts-plugin-metric-datadog`. Each metric entry must have exactly one of the four source blocks (`metrics`, `monitor`, `slo`, `gate`).

## Full schema

```yaml
provider:
  plugin:
    argoproj-labs/rollouts-plugin-metric-datadog:
      # --- Connection ---
      site: "datadoghq.com"          # Datadog site (see Site Values below). Default: datadoghq.com
      secretRef:
        name: "my-dd-secret"         # Name of the Kubernetes Secret containing api-key/app-key
        namespaced: false            # If true, read from the AnalysisRun's namespace instead of the controller's
      timeoutSeconds: 30             # Per-measurement HTTP timeout. Default: 30s. See Timeout note below.
      onError: error                 # Phase when Datadog itself fails: error | inconclusive | pass. Default: error

      # --- Shared tag filter ---
      tags: ["service:my-service", "env:production"]

      # --- Rate limiting (optional) ---
      # NOTE: rateLimit.enabled, budgetFraction, maxConcurrent, and buckets are
      # PHASE-1-RESERVED and not yet honored. The rate limiter runs with fixed
      # built-in defaults (10 rps default bucket, 16 max concurrent). These
      # fields are accepted without error but have no effect in Phase 1.
      rateLimit:
        enabled: true                # RESERVED (Phase 1) — not yet wired; limiter always runs at built-in defaults
        budgetFraction: 0.5          # RESERVED (Phase 1) — ignored
        maxConcurrent: 16            # RESERVED (Phase 1) — ignored; built-in default is 16
        buckets:                     # RESERVED (Phase 1) — ignored
          metrics: {rps: 5.0}

      # --- Caching (optional) ---
      # NOTE: cache.ttl is PHASE-1-RESERVED. The shared cache always uses a
      # fixed 30s TTL. Setting cache.enabled: false skips reading a fresh value
      # from the TTL window, but the shared cache still coalesces concurrent
      # identical queries — it does not fully disable caching.
      cache:
        enabled: true                # Live: false skips fresh-value TTL read; cache still coalesces concurrent queries
        ttl: "30s"                   # RESERVED (Phase 1) — ignored; cache always uses 30s TTL

      # --- SDK retry (optional) ---
      retry:
        maxRetries: 3                # Live: SDK-level retries on 429/5xx. Default: 3

      # --- Source block (exactly one required) ---
      metrics: ...                   # See Metrics Source below
      monitor: ...                   # See Monitor Source below
      slo: ...                       # See SLO Source below
      gate: ...                      # See Gate Source below
```

## Credential resolution order

The plugin resolves credentials in this order. The first match wins.

1. `secretRef.name`: the plugin reads the named Kubernetes Secret. If `namespaced: false` (default), the plugin reads the Secret from the controller's namespace. If `namespaced: true`, the plugin reads it from the AnalysisRun's namespace.
2. Environment variables: `DD_API_KEY` and `DD_APP_KEY`. Both are required. `DD_ADDRESS` is optional.
3. The `datadog` Secret in the controller namespace: a Secret with the literal name `datadog` in the namespace that the controller runs in. The plugin reads it automatically, with no additional configuration.

All Secrets must have the `api-key` and `app-key` keys. An optional `address` key overrides the endpoint URL.

If the Secret has an `address` key, that address overrides `site` in every template that uses the Secret. The plugin logs no warning. `DD_ADDRESS` works the same way.

CAUTION: Treat "can author AnalysisTemplates in namespace N" as "can read all Secrets in N". The `secretRef.name` value is unrestricted, so with `namespaced: true` anyone who can author AnalysisTemplates or AnalysisRuns in a namespace can make the controller read any Secret there and send its `api-key` and `app-key` to Datadog. To limit this, restrict Secret names by naming convention, label selector, or an admission policy (for example OPA or Kyverno) that rejects unknown `secretRef.name` values. See [install.md](../how-to/install.md#rbac) for details.

## Site values

The `site` field controls the Datadog regional endpoint. These are the common values:

| Site | Endpoint |
|---|---|
| `datadoghq.com` (default) | US1 |
| `us3.datadoghq.com` | US3 |
| `us5.datadoghq.com` | US5 |
| `datadoghq.eu` | EU1 |
| `ap1.datadoghq.com` | AP1 |
| `ddog-gov.com` | US1-FED |

To route to a custom proxy or a local test server, set the `address` key of the Secret, or `DD_ADDRESS` on the controller. The template has no `address` field, so a template author cannot send the keys to another host. If a template sets `address`, the measurement is `Error`.

## Timeout and retry

`timeoutSeconds` sets the deadline for each measurement. The default is 30 seconds.

The SDK retries 429 and 5xx responses up to `retry.maxRetries` times. On a 429 response, it waits for the time in the `X-RateLimit-Reset` header. The SDK stops retrying after four fifths of `timeoutSeconds`, which is 24 seconds at the default. To size these values, see [Tune timeouts for rate limits](../how-to/tune-rate-limits.md).

## Datadog errors (onError)

If Datadog itself fails, `onError` sets the measurement phase. A Datadog failure is a 5xx response, a 429 response after the SDK retries, a timeout, or a dropped connection.

| Value | Phase | Rollout effect |
|---|---|---|
| `error` (default) | `Error` | Counts toward `consecutiveErrorLimit` (default 4). Then the rollout aborts. |
| `inconclusive` | `Inconclusive` | Pauses the rollout until a person promotes or aborts it. |
| `pass` | `Successful` | The step continues. |

For all three values, the measurement keeps the error text in `message` and sets `metadata.error_class` to `datadog`. An operator can then see that a pass was not a real pass.

Setup errors always give `Error`, whatever the value of `onError`. A setup error is a bad configuration, missing credentials, or a 400, 401, 403, or 404 response. An unknown host, a refused connection, or a certificate error is also a setup error, because it usually means a wrong `address`. If a condition cannot evaluate the result, the phase is also `Error`.

The plugin cannot detect a blocked network path. If a firewall, a NetworkPolicy, or a service mesh drops traffic to Datadog, the plugin sees a timeout or a dropped connection. It treats this as a Datadog failure, so the phase follows `onError`. Before you set `inconclusive` or `pass`, run one analysis with `onError: error` to make sure that Datadog is reachable.

Two Argo Rollouts defaults change the effect of `onError`:

- `inconclusiveLimit` defaults to 0. With `onError: inconclusive`, one Datadog failure pauses the rollout. To allow more failures, raise `inconclusiveLimit`.
- If a metric has `count: 1`, `onError: pass` lets one Datadog failure pass the whole analysis.

## Metrics source

```yaml
metrics:
  apiVersion: v2          # v1 or v2. Default: v2
  query: "..."            # Single DQL query (v1 or v2). Mutually exclusive with queries.
  queries:                # Named queries for multi-formula (v2 only).
    a: "sum:trace.http.request.hits{*}.as_count()"
    b: "sum:trace.http.request.errors{*}.as_count()"
  formula: "(a - b) / a"  # Required when queries has more than one entry.
  aggregator: "last"      # v2 aggregator. One of: avg, min, max, sum, last. Default: last
  interval: "5m"          # Query window width. Default: 5m. Supports Go durations and "Nd" for days.
```

The plugin merges the tags in `tags` into the query's `{...}` scope brace. If the query has no scope brace, the plugin adds one after the metric name, before any `.as_count()`-style function or `by {...}` grouping. For `query`, the merge applies to the raw string. For `queries`, the merge applies to each named query independently.

If the query returns no data, the result is `nil`. Otherwise, the result is a scalar `float64`. Use `result` in conditions.

Datadog computes `formula` on its side. If one named query returns no data, the formula can still return a value. In a test, query `b` alone returned no data, but `(a - b) / a` returned `1`. A misspelled metric name in `b` then gives a passing result with no error. Before you use a formula in a gate, run each named query alone in the Datadog metrics explorer. Make sure that each one returns data.

```yaml
successCondition: "result >= 0.95"
```

### Time window semantics

`interval` defines the width of the `[now - interval, now]` window that the plugin sends to the API. If you omit it, the default is 5 minutes. For v1, the window bounds are seconds-precision Unix timestamps. For v2, they are milliseconds-precision Unix timestamps. The plugin computes the window at query time and does not cache it.

## Monitor source

```yaml
monitor:
  query: "muted:false"    # Additional search terms (ANDed with tags). Optional.
  id: 12345678            # Integer monitor ID. Switches to by-id mode (tags not allowed with id).
```

In search mode (no `id`), the plugin calls `SearchMonitorGroups` with a query built from `tags` joined with `monitor.query`. The result is the `SearchMonitorGroupsResponse` marshalled to a map, without the `counts.tag` facet.

In by-id mode (`id` set), the plugin calls `GetMonitor`. The result is the Monitor object marshalled to a map. In this mode, tags must be empty.

In search mode, the result shape is a `map[string]interface{}` that matches the Datadog API JSON. The useful path for status rollup is `result.counts.status`, a list of `{name, count}` objects.

```yaml
failureCondition: "result.counts.status != nil && any(result.counts.status, {.name == 'Alert' && .count > 0})"
successCondition: "result.counts.status == nil || any(result.counts.status, {.name != 'Alert'})"
```

If the search matches no monitor groups, the result has no `counts.status` field, and these conditions give `Successful`. A typo in a tag then passes. To fail on an empty search, check `metadata.total_count`, the number of matched groups:

```yaml
failureCondition: "result.metadata.total_count == 0 || (result.counts.status != nil && any(result.counts.status, {.name == 'Alert' && .count > 0}))"
```

## SLO source

```yaml
slo:
  query: ""               # Additional search terms (ANDed with tags). Optional.
  id: "abc123def456"      # String SLO ID. Switches to by-id mode (tags not allowed with id).
  interval: "7d"          # History window for by-id mode. Default: 7d. Supports "Nd" for days.
```

In search mode (no `id`), the plugin calls `SearchSLO` with a query built from `tags` joined with `slo.query`. The result is `{slos: [...], facets: {...}}`. Each element of `slos` is the SLO attributes object.

In by-id mode (`id` set), the plugin calls `GetSLOHistory` over the configured `interval`. The result is the scalar SLI value (`float64`). In this mode, tags must be empty.

Result shape in search mode:

```yaml
failureCondition: "any(result.slos, {any(.overall_status, {.state == 'breached'})})"
successCondition: "all(result.slos, {all(.overall_status, {.state != 'breached'})})"
```

If the search matches no SLO, `result.slos` is an empty list, and these conditions give `Successful`. To fail on an empty search, use this `failureCondition`:

```yaml
failureCondition: "len(result.slos) == 0 || any(result.slos, {any(.overall_status, {.state == 'breached'})})"
```

In by-id mode, the result shape is a scalar `float64` SLI value.

```yaml
successCondition: "result >= 99.9"
```

## Gate source

!!! note "Preview"
    The Datadog API marks the Deployment Gates evaluation endpoints as preview.

```yaml
gate:
  service: checkout                 # Required.
  env: production                   # Required.
  identifier: default               # Optional. Datadog's default is "default".
  version: "{{args.version}}"       # Required by FDD rules.
  primaryTag: "region:us-east-1"    # Optional.
  maxWait: 3h                       # Optional. Default 3h. Go duration or "Nd".
  configuration:                    # Optional. Sent to Datadog unchanged.
    dry_run: false
    rules:
      - type: monitor
        name: checkout-monitors
        options:
          query: "service:checkout env:production"
          duration: 300
          fail_on_no_groups_found: true
```

The plugin's own fields are camelCase. The fields inside `configuration` use Datadog's snake_case, because the plugin passes them through without reading them, so a rule option that Datadog adds later works without a plugin change. Datadog validates the rules and returns a `400` with its message for an invalid one. Without `configuration`, Datadog evaluates the gate preconfigured for `service`, `env` and `identifier`. `tags` cannot be combined with `gate`.

The measurement is asynchronous:

1. `Run` starts the evaluation (`POST /api/v2/deployments/gates/evaluation`) and returns `Running` with `evaluation_id` in its metadata. The call is never served from the shared cache: each measurement gets its own evaluation.
2. Every 15 seconds, `Resume` reads the result (`GET /api/v2/deployments/gates/evaluation/{id}`). While `gate_status` is `in_progress`, or the result is not there yet (`404`), the measurement stays `Running`, and each rule's status and reason are copied into the metadata.
3. When `gate_status` is `pass` or `fail`, the plugin evaluates the conditions against the result.

A gate metric needs a `successCondition` or a `failureCondition`; without one, the measurement is `Error`.

Errors follow the same rules as for the other sources. A Datadog failure follows [`onError`](#datadog-errors-onerror), and every other error is `Error`. No error gives `Failed`.

- When the plugin starts the evaluation, a Datadog failure (`5xx`, `429` after SDK retries, timeout, or dropped connection) follows `onError`. Any other error, for example a `400`, `401`, `403`, or `404`, is `Error`.
- While the plugin waits, a transient error (network, timeout, `5xx`, or `429` after SDK retries) keeps the measurement `Running`, and the plugin tries again 15 seconds later. Any other error ends it as `Error`.
- If the result is still `404` 2 minutes after the measurement started, the measurement is `Error`. Datadog documents the `404` as lasting only a few seconds.
- If no result arrives within `maxWait` of the measurement's start, the phase follows `onError`. The message holds the evaluation URL, and the metadata keeps `evaluation_id` and `evaluation_url`.

Before you set `onError: pass` on a gate, make sure that every rule's `duration` is shorter than `maxWait`. If a rule runs longer, the gate never finishes in time, and every rollout passes without a check. The plugin logs a warning for such an inline rule. It cannot see the rules of a preconfigured gate.

After an `Error`, Argo Rollouts runs the metric again, and the new measurement starts a new evaluation. The longest wait is therefore `maxWait × (consecutiveErrorLimit + 1)`. With the default limit of 4, that is five times `maxWait`. To make `maxWait` the longest wait, set `consecutiveErrorLimit: 0` on the gate metric.

Terminating the analysis ends a running gate measurement `Successful`, as for the `job` provider. Datadog has no API to cancel an evaluation, so it continues there and nothing acts on its result.

The application key needs the `deployment_gates_evaluate` permission.

For a walkthrough, see [Gate a rollout on a Deployment Gate](../how-to/gate-on-deployment-gates.md).

## Result shapes

For the `result` type of each source and the metadata keys of each measurement, see [Result shapes and measurement metadata](results.md).

## Search warnings

If a monitor or SLO source is in search mode and has neither a `service:` tag nor a `query`, the plugin logs a warning. For the reason, see [About rate limiting and caching](../explanation/rate-limiting.md#why-search-metrics-need-a-service-tag).

For a gate, the plugin logs a warning for each inline `monitor` rule that does not set `options.fail_on_no_groups_found: true`, because Datadog passes such a rule when its query matches no monitors. It also logs a warning for each inline rule whose `duration` is longer than `maxWait`.

## Rate limit and cache defaults

| Field | Default | Phase 1 status |
|---|---|---|
| `rateLimit.enabled` | `true` | RESERVED. Not yet wired. |
| `rateLimit.budgetFraction` | `0.5` (applied by the limiter at runtime, not by configuration defaulting) | RESERVED. Ignored. |
| `rateLimit.maxConcurrent` | `16` (applied by the limiter at runtime, not by configuration defaulting) | RESERVED. Ignored. |
| `rateLimit.buckets` | None | RESERVED. Ignored. |
| `cache.enabled` | `true` | Live. `false` skips the fresh-value TTL read. The cache still coalesces concurrent identical queries. |
| `cache.ttl` | `30s` | RESERVED. Ignored. The cache always uses a 30s TTL. |
| `retry.maxRetries` | `3` | Live. Wired to the SDK retry count. |
| `timeoutSeconds` | `30` | Live |
| `metrics.apiVersion` | `v2` | Live |
| `metrics.interval` | `5m` | Live |
| `slo.interval` (by-id) | `7d` | Live |

In Phase 1, the plugin accepts `rateLimit.*` and `cache.ttl` without error and ignores them. The rate limiter uses a default bucket of 10 requests per second and at most 16 requests in flight. The cache TTL is 30 seconds. For how the limiter and the cache work, see [About rate limiting and caching](../explanation/rate-limiting.md).
