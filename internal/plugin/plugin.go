// Package plugin implements the Argo Rollouts metric provider RPC plugin for Datadog.
package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/DataDog/datadog-api-client-go/v2/api/datadog"
	rolloutsPlugin "github.com/argoproj/argo-rollouts/metricproviders/plugin"
	"github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"
	"github.com/argoproj/argo-rollouts/utils/evaluate"
	metricutil "github.com/argoproj/argo-rollouts/utils/metric"
	"github.com/argoproj/argo-rollouts/utils/plugin/types"
	timeutil "github.com/argoproj/argo-rollouts/utils/time"
	log "github.com/sirupsen/logrus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj-labs/rollouts-plugin-metric-datadog/internal/config"
	ddinternal "github.com/argoproj-labs/rollouts-plugin-metric-datadog/internal/datadog"
	"github.com/argoproj-labs/rollouts-plugin-metric-datadog/internal/datasource"
)

// RpcPlugin implements rpc.MetricProviderPlugin for Datadog.
type RpcPlugin struct {
	LogCtx              log.Entry
	resolver            *ddinternal.Resolver
	controllerNamespace string
	limiter             *ddinternal.Limiter
	cache               *ddinternal.Cache

	// indirections (overridable in tests)
	selectSource func(*config.Config) (datasource.DataSource, error)
	newClient    func(ddinternal.Credentials, ddinternal.ClientOptions) (*datadog.APIClient, error)
	now          func() time.Time // nil means time.Now
}

// gatePollInterval is how long the controller waits between two reads of a
// gate evaluation result. Datadog recommends polling every 10 to 20 seconds.
const gatePollInterval = 15 * time.Second

// gateNotFoundLimit is how long Resume accepts a 404 for the evaluation result.
// Datadog documents the 404 as lasting a few seconds after the trigger.
const gateNotFoundLimit = 2 * time.Minute

// InitPlugin is called once per plugin process. It wires the Kubernetes secret
// getter, credential resolver, and source dispatcher.
func (g *RpcPlugin) InitPlugin() types.RpcError {
	getter, ns, err := ddinternal.NewKubeSecretGetter()
	if err != nil {
		return types.RpcError{ErrorString: fmt.Sprintf("init kube client: %v", err)}
	}
	g.resolver = &ddinternal.Resolver{Secrets: getter, ControllerNamespace: ns}
	g.controllerNamespace = ns
	g.limiter = ddinternal.NewLimiter(ddinternal.LimiterOptions{
		Enabled:       true,
		DefaultRPS:    10,
		MaxConcurrent: 16,
	})
	g.cache = ddinternal.NewCache(ddinternal.CacheOptions{
		Enabled: true,
		TTL:     30 * time.Second,
	})
	g.selectSource = datasource.Select
	g.newClient = ddinternal.NewClient
	return types.RpcError{}
}

// Run executes a Datadog metric measurement: parse config, resolve credentials,
// build the API client, dispatch to the appropriate DataSource, evaluate the
// result, and return the populated Measurement.
func (g *RpcPlugin) Run(analysisRun *v1alpha1.AnalysisRun, metric v1alpha1.Metric) v1alpha1.Measurement {
	startTime := timeutil.MetaNow()
	m := v1alpha1.Measurement{StartedAt: &startTime}

	cfg, err := config.ParseConfig(metric)
	if err != nil {
		return finish(metricutil.MarkMeasurementError(m, err))
	}

	// Override 2: surface non-fatal warnings (e.g. under-scoped search) to logs.
	for _, w := range cfg.Warnings() {
		g.LogCtx.Warn(w)
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout())
	defer cancel()

	client, ctx, err := g.connect(ctx, analysisRun, cfg)
	if err != nil {
		return finish(metricutil.MarkMeasurementError(m, err))
	}

	ds, err := g.selectSource(cfg)
	if err != nil {
		return finish(metricutil.MarkMeasurementError(m, err))
	}

	// An asynchronous source (gate) starts its measurement here and finishes it
	// in Resume. It is never served from the cache: each AnalysisRun needs its
	// own evaluation.
	if async, ok := ds.(datasource.AsyncSource); ok {
		return g.startAsync(ctx, client, cfg, metric, async, m)
	}

	key := ds.Key(cfg) + "|site=" + cfg.Site + "|cred=" + credKey(cfg, analysisRun.Namespace, g.controllerNamespace) + "|win=" + windowBucket(cfg, time.Now())
	fresh := cfg.Cache != nil && cfg.Cache.Enabled != nil && !*cfg.Cache.Enabled

	var value interface{}
	var meta map[string]string
	var src string
	if g.cache != nil {
		value, meta, src, err = g.cache.Do(ctx, key, fresh, func() (interface{}, map[string]string, error) {
			r, e := ds.Query(ctx, client, cfg)
			return r.Value, r.Metadata, e
		})
	} else {
		var r datasource.Result
		r, err = ds.Query(ctx, client, cfg)
		value, meta, src = r.Value, r.Metadata, "fresh"
	}
	err = ddinternal.WithReason(err)
	var te *ddinternal.TransientError
	if errors.As(err, &te) {
		return finish(onDatadogError(cfg.OnError, m, err))
	}
	if err != nil {
		return finish(metricutil.MarkMeasurementError(m, err))
	}

	phase, err := evaluate.EvaluateResult(value, metric, g.LogCtx)
	if err != nil {
		return finish(metricutil.MarkMeasurementError(m, err))
	}
	m.Phase = phase
	m.Value = stringify(value)
	m.Metadata = mergeMeta(meta, map[string]string{"cache": src})
	return finish(m)
}

// connect resolves the credentials and builds the Datadog client, and returns
// the context carrying the authentication.
func (g *RpcPlugin) connect(ctx context.Context, analysisRun *v1alpha1.AnalysisRun, cfg *config.Config) (*datadog.APIClient, context.Context, error) {
	var ref *ddinternal.SecretRefInput
	if cfg.SecretRef != nil {
		ref = &ddinternal.SecretRefInput{Name: cfg.SecretRef.Name, Namespaced: cfg.SecretRef.Namespaced}
	}
	namespace := ""
	if analysisRun != nil {
		namespace = analysisRun.Namespace
	}
	creds, err := g.resolver.Resolve(ctx, namespace, ref)
	if err != nil {
		return nil, ctx, err
	}

	clientOpts := ddinternal.ClientOptions{
		Site: cfg.Site, Timeout: cfg.Timeout(),
		Transport: g.transport(),
	}
	if cfg.Retry != nil {
		clientOpts.MaxRetries = cfg.Retry.MaxRetries
	}
	client, err := g.newClient(creds, clientOpts)
	if err != nil {
		return nil, ctx, err
	}
	return client, ddinternal.AuthContext(ctx, creds, cfg.Site), nil
}

// startAsync starts an asynchronous measurement and returns it Running, to be
// read again by Resume after gatePollInterval.
func (g *RpcPlugin) startAsync(ctx context.Context, client *datadog.APIClient, cfg *config.Config, metric v1alpha1.Metric, async datasource.AsyncSource, m v1alpha1.Measurement) v1alpha1.Measurement {
	// Without conditions, EvaluateResult marks every result Successful, so a
	// gate that returns fail would pass the rollout.
	if metric.SuccessCondition == "" && metric.FailureCondition == "" {
		return finish(metricutil.MarkMeasurementError(m, fmt.Errorf("the gate source needs a successCondition or failureCondition, for example result.gate_status == \"pass\"")))
	}
	meta, err := async.Start(ctx, client, cfg)
	var te *ddinternal.TransientError
	if errors.As(err, &te) {
		return finish(onDatadogError(cfg.OnError, m, err))
	}
	if err != nil {
		return finish(metricutil.MarkMeasurementError(m, err))
	}
	m.Phase = v1alpha1.AnalysisPhaseRunning
	m.Metadata = meta
	m.ResumeAt = g.resumeAt()
	return m
}

// Resume reads the progress of an asynchronous (gate) measurement. For the
// other sources, which finish in Run, it returns the measurement unchanged.
//
// Errors fail closed: a result that cannot be read never passes or fails the
// rollout. Errors that show Datadog is unavailable (ddinternal.TransientError:
// network, timeouts, 5xx, 429 after SDK retries) keep the measurement Running
// until maxWait; any other error ends it as Error.
func (g *RpcPlugin) Resume(analysisRun *v1alpha1.AnalysisRun, metric v1alpha1.Metric, measurement v1alpha1.Measurement) v1alpha1.Measurement {
	cfg, err := config.ParseConfig(metric)
	if err != nil || cfg.Source() != "gate" {
		return measurement
	}
	m := measurement
	m.Metadata = mergeMeta(measurement.Metadata, nil)

	ds, err := g.selectSource(cfg)
	if err != nil {
		return finish(metricutil.MarkMeasurementError(m, err))
	}
	async, ok := ds.(datasource.AsyncSource)
	if !ok {
		return measurement
	}
	maxWait, err := cfg.Gate.MaxWaitDuration()
	if err != nil {
		return finish(metricutil.MarkMeasurementError(m, err))
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout())
	defer cancel()

	var progress datasource.Progress
	client, ctx, err := g.connect(ctx, analysisRun, cfg)
	if err == nil {
		progress, err = async.Poll(ctx, client, cfg, m.Metadata)
	}
	var te *ddinternal.TransientError
	switch {
	case err != nil && !errors.As(err, &te):
		return finish(metricutil.MarkMeasurementError(m, err))
	case err != nil:
		g.LogCtx.Warnf("gate evaluation %s: %v; trying again", m.Metadata[datasource.MetaEvaluationID], err)
		m.Message = err.Error()
	case progress.Done:
		m.Message = ""
		m.Metadata = mergeMeta(m.Metadata, progress.Result.Metadata)
		phase, err := evaluate.EvaluateResult(progress.Result.Value, metric, g.LogCtx)
		if err != nil {
			return finish(metricutil.MarkMeasurementError(m, err))
		}
		m.Phase = phase
		m.Value = stringify(progress.Result.Value)
		m.ResumeAt = nil
		return finish(m)
	default:
		m.Message = ""
		m.Metadata = mergeMeta(m.Metadata, progress.Result.Metadata)
	}

	if progress.Result.Metadata[datasource.MetaGateStatus] == "pending" && m.StartedAt != nil && g.timeNow().Sub(m.StartedAt.Time) > gateNotFoundLimit {
		m.ResumeAt = nil
		return finish(metricutil.MarkMeasurementError(m, fmt.Errorf("gate evaluation %s was not found in Datadog %s after it started", m.Metadata[datasource.MetaEvaluationID], gateNotFoundLimit)))
	}
	if m.StartedAt != nil && g.timeNow().Sub(m.StartedAt.Time) > maxWait {
		msg := fmt.Sprintf("gate evaluation %s gave no result within maxWait %s", m.Metadata[datasource.MetaEvaluationID], maxWait)
		if u := m.Metadata[datasource.MetaEvaluationURL]; u != "" {
			msg += "; see " + u
		}
		m.ResumeAt = nil
		// Datadog gave no answer in time, so the phase follows onError. Keep the
		// evaluation metadata so the AnalysisRun still links to it.
		out := onDatadogError(cfg.OnError, m, errors.New(msg))
		out.Metadata = mergeMeta(m.Metadata, out.Metadata)
		return finish(out)
	}
	m.Phase = v1alpha1.AnalysisPhaseRunning
	m.ResumeAt = g.resumeAt()
	return m
}

// Terminate stops waiting for an asynchronous (gate) measurement. Datadog has
// no API to cancel an evaluation, so it continues there and nothing acts on its
// result. Like the job provider, the measurement ends Successful, and the
// controller adds the "Metric Terminated" message. Measurements of the other
// sources are returned unchanged.
func (g *RpcPlugin) Terminate(_ *v1alpha1.AnalysisRun, metric v1alpha1.Metric, measurement v1alpha1.Measurement) v1alpha1.Measurement {
	cfg, err := config.ParseConfig(metric)
	if err != nil || cfg.Source() != "gate" {
		return measurement
	}
	measurement.Phase = v1alpha1.AnalysisPhaseSuccessful
	measurement.ResumeAt = nil
	return finish(measurement)
}

func (g *RpcPlugin) timeNow() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

func (g *RpcPlugin) resumeAt() *metav1.Time {
	t := metav1.NewTime(g.timeNow().Add(gatePollInterval))
	return &t
}

// GetMetadata returns the resolved source name and any configured tags.
func (g *RpcPlugin) GetMetadata(metric v1alpha1.Metric) map[string]string {
	md := map[string]string{}
	cfg, err := config.ParseConfig(metric)
	if err != nil {
		return md
	}
	md["source"] = cfg.Source()
	if len(cfg.Tags) > 0 {
		md["tags"] = fmt.Sprintf("%v", cfg.Tags)
	}
	return md
}

func (g *RpcPlugin) GarbageCollect(_ *v1alpha1.AnalysisRun, _ v1alpha1.Metric, _ int) types.RpcError {
	return types.RpcError{}
}

func (g *RpcPlugin) Type() string { return rolloutsPlugin.ProviderType }

// transport returns the shared rate-limit RoundTripper, or nil when the limiter
// is not initialised (e.g. test plugins built without InitPlugin).
func (g *RpcPlugin) transport() http.RoundTripper {
	if g.limiter == nil {
		return nil
	}
	return g.limiter.Transport()
}

// onDatadogError sets the phase for a Datadog-side (transient) error from the
// onError option. Setup errors never reach here, so they always stay Error.
func onDatadogError(onError string, m v1alpha1.Measurement, err error) v1alpha1.Measurement {
	switch onError {
	case "inconclusive":
		m.Phase = v1alpha1.AnalysisPhaseInconclusive
		m.Message = err.Error()
	case "pass":
		m.Phase = v1alpha1.AnalysisPhaseSuccessful
		m.Message = err.Error()
	default:
		m = metricutil.MarkMeasurementError(m, err)
	}
	m.Metadata = map[string]string{"error_class": "datadog"}
	return m
}

// finish stamps FinishedAt on a Measurement if not already set.
func finish(m v1alpha1.Measurement) v1alpha1.Measurement {
	if m.FinishedAt == nil {
		t := timeutil.MetaNow()
		m.FinishedAt = &t
	}
	return m
}

// mergeMeta merges base metadata with extra keys. extra keys overwrite base keys.
func mergeMeta(base, extra map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// windowBucket quantises now to the source's natural query interval, producing
// a time-varying component for the cache key so cached entries roll forward as
// the query window advances (§15.3 layer 3). The exact quantum is not
// load-bearing — TTL bounds staleness — but the window component must be present.
func windowBucket(cfg *config.Config, now time.Time) string {
	q := 60 * time.Second // default for point-in-time sources (monitor, searches)
	switch cfg.Source() {
	case "metrics":
		if d, err := time.ParseDuration(orDefault(cfg.Metrics.Interval, "5m")); err == nil && d > 0 {
			q = d
		}
	case "slo":
		if cfg.SLO != nil && cfg.SLO.ID != nil {
			// by-id uses a history window (default 7d); time.ParseDuration doesn't
			// accept "7d", so it falls back to the 60s default — correctness is
			// unaffected (TTL bounds freshness).
			if d, err := time.ParseDuration(cfg.SLO.Interval); err == nil && d > 0 {
				q = d
			}
		}
	}
	return strconv.FormatInt(now.Truncate(q).Unix(), 10)
}

// orDefault returns s if non-empty, otherwise def.
func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// credKey returns a stable string identifying the Datadog credential identity
// for use in the cache key. It encodes only the secret's namespace/name — never
// any secret material. Two metrics sharing the same account (no secretRef, or
// the same secretRef) produce the same output so that cross-rollout cache
// coalescing is preserved. Isolation is by account/endpoint, not by rollout.
func credKey(cfg *config.Config, runNamespace, controllerNamespace string) string {
	if cfg.SecretRef != nil && cfg.SecretRef.Name != "" {
		ns := controllerNamespace
		if cfg.SecretRef.Namespaced {
			ns = runNamespace
		}
		return "ref:" + ns + "/" + cfg.SecretRef.Name
	}
	return "default"
}

// stringify renders a resolved value for Measurement.Value (display only;
// EvaluateResult receives the raw typed value).
func stringify(v interface{}) string {
	switch x := v.(type) {
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case string:
		return x
	case nil:
		return ""
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprintf("%v", x)
		}
		return string(b)
	}
}
