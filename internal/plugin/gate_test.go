package plugin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DataDog/datadog-api-client-go/v2/api/datadog"
	ddinternal "github.com/argoproj-labs/rollouts-plugin-metric-datadog/internal/datadog"
	"github.com/argoproj-labs/rollouts-plugin-metric-datadog/internal/datasource"
	"github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const gateMetricJSON = `{"gate":{"service":"checkout","env":"production","maxWait":"1h",
  "configuration":{"rules":[{"type":"monitor","name":"monitors","options":{"query":"service:checkout","duration":300,"fail_on_no_groups_found":true}}]}}}`

func gateResult(status string) string {
	return `{"data":{"attributes":{"dry_run":false,"evaluation_id":"ev-1",
	  "evaluation_url":"https://app.datadoghq.com/ci/deployment-gates/evaluations?id=ev-1",
	  "gate_id":"00000000-0000-0000-0000-000000000000","gate_status":"` + status + `",
	  "rules":[{"dry_run":false,"name":"monitors","status":"` + status + `","reason":"r"}]}}}`
}

// gateServer stubs the two Deployment Gates endpoints. triggers counts the
// POSTs; result is what the next GET returns.
type gateServer struct {
	*httptest.Server
	mu           sync.Mutex
	triggers     int
	results      int
	resultStatus int
	resultBody   string
	trigStatus   int
	trigBody     string
}

func newGateServer(t *testing.T) *gateServer {
	t.Helper()
	s := &gateServer{trigStatus: http.StatusAccepted, trigBody: `{"data":{"attributes":{"evaluation_id":"ev-1"}}}`, resultStatus: 200, resultBody: gateResult("in_progress")}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/deployments/gates/evaluation":
			s.triggers++
			w.WriteHeader(s.trigStatus)
			_, _ = w.Write([]byte(s.trigBody))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v2/deployments/gates/evaluation/"):
			s.results++
			w.WriteHeader(s.resultStatus)
			_, _ = w.Write([]byte(s.resultBody))
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *gateServer) setResult(status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resultStatus, s.resultBody = status, body
}

// newGatePlugin builds a plugin against srv with the real source selection,
// SDK retries off, and a clock fixed at now.
func newGatePlugin(t *testing.T, srv *gateServer, now time.Time) *RpcPlugin {
	t.Helper()
	// Guard against ambient DD_* env vars, as newTestPlugin does.
	t.Setenv("DD_API_KEY", "")
	t.Setenv("DD_APP_KEY", "")
	return &RpcPlugin{
		LogCtx:              *log.WithField("test", t.Name()),
		resolver:            &ddinternal.Resolver{Secrets: stubSecrets{}, ControllerNamespace: "argo-rollouts"},
		controllerNamespace: "argo-rollouts",
		cache:               ddinternal.NewCache(ddinternal.CacheOptions{Enabled: true, TTL: time.Hour}),
		selectSource:        datasource.Select,
		newClient: func(creds ddinternal.Credentials, opts ddinternal.ClientOptions) (*datadog.APIClient, error) {
			creds.Address = srv.URL
			opts.AllowInsecure = true
			c, err := ddinternal.NewClient(creds, opts)
			if err == nil {
				c.Cfg.RetryConfiguration.EnableRetry = false
			}
			return c, err
		},
		now: func() time.Time { return now },
	}
}

func gateMetric(t *testing.T) v1alpha1.Metric {
	m := metricWith(t, gateMetricJSON)
	m.SuccessCondition = `result.gate_status == "pass"`
	return m
}

func runningGate(started time.Time) v1alpha1.Measurement {
	s := metav1.NewTime(started)
	return v1alpha1.Measurement{
		Phase:     v1alpha1.AnalysisPhaseRunning,
		StartedAt: &s,
		Metadata:  map[string]string{"source": "gate", datasource.MetaEvaluationID: "ev-1"},
	}
}

func TestGateRun_TriggersAndReturnsRunning(t *testing.T) {
	srv := newGateServer(t)
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	g := newGatePlugin(t, srv, now)

	out := g.Run(&v1alpha1.AnalysisRun{}, gateMetric(t))
	require.Equal(t, v1alpha1.AnalysisPhaseRunning, out.Phase, out.Message)
	assert.Equal(t, "ev-1", out.Metadata[datasource.MetaEvaluationID])
	require.NotNil(t, out.ResumeAt)
	assert.Equal(t, now.Add(15*time.Second), out.ResumeAt.Time)
	assert.Nil(t, out.FinishedAt)
	assert.Equal(t, 1, srv.triggers)
	assert.Equal(t, 0, srv.results)
}

func TestGateRun_NeverServedFromCache(t *testing.T) {
	srv := newGateServer(t)
	g := newGatePlugin(t, srv, time.Now())
	g.Run(&v1alpha1.AnalysisRun{}, gateMetric(t))
	g.Run(&v1alpha1.AnalysisRun{}, gateMetric(t))
	assert.Equal(t, 2, srv.triggers)
}

func TestGateRun_NoConditionsIsAnError(t *testing.T) {
	srv := newGateServer(t)
	g := newGatePlugin(t, srv, time.Now())
	out := g.Run(&v1alpha1.AnalysisRun{}, metricWith(t, gateMetricJSON))
	assert.Equal(t, v1alpha1.AnalysisPhaseError, out.Phase)
	assert.Contains(t, out.Message, "successCondition or failureCondition")
	assert.Equal(t, 0, srv.triggers, "no evaluation is triggered")
}

func TestGateRun_NoPreconfiguredGateIsAnError(t *testing.T) {
	srv := newGateServer(t)
	srv.trigStatus = http.StatusNotFound
	srv.trigBody = `{"errors":[{"detail":"no gate found for service checkout, env production, and identifier default"}]}`
	g := newGatePlugin(t, srv, time.Now())
	m := metricWith(t, `{"gate":{"service":"checkout","env":"production"}}`)
	m.SuccessCondition = `result.gate_status == "pass"`
	out := g.Run(&v1alpha1.AnalysisRun{}, m)
	assert.Equal(t, v1alpha1.AnalysisPhaseError, out.Phase)
	assert.Contains(t, out.Message, "no gate found for service checkout")
	assert.NotNil(t, out.FinishedAt)
}

func gateMetricOnError(t *testing.T, onError string) v1alpha1.Metric {
	m := metricWith(t, `{"onError":"`+onError+`",`+strings.TrimPrefix(gateMetricJSON, "{"))
	m.SuccessCondition = `result.gate_status == "pass"`
	return m
}

// A Datadog-side error when the evaluation starts follows onError, as for the
// other sources. A setup error stays Error.
func TestGateRun_StartErrorFollowsOnError(t *testing.T) {
	cases := []struct {
		onError string
		status  int
		want    v1alpha1.AnalysisPhase
		class   string
	}{
		{"error", 500, v1alpha1.AnalysisPhaseError, "datadog"},
		{"inconclusive", 500, v1alpha1.AnalysisPhaseInconclusive, "datadog"},
		{"pass", 429, v1alpha1.AnalysisPhaseSuccessful, "datadog"},
		{"pass", 403, v1alpha1.AnalysisPhaseError, ""},
	}
	for _, tc := range cases {
		t.Run(tc.onError+"/"+http.StatusText(tc.status), func(t *testing.T) {
			srv := newGateServer(t)
			srv.trigStatus, srv.trigBody = tc.status, `{"errors":["boom"]}`
			g := newGatePlugin(t, srv, time.Now())
			out := g.Run(&v1alpha1.AnalysisRun{}, gateMetricOnError(t, tc.onError))
			assert.Equal(t, tc.want, out.Phase, out.Message)
			assert.Contains(t, out.Message, "boom")
			assert.Equal(t, tc.class, out.Metadata["error_class"])
			assert.NotNil(t, out.FinishedAt)
		})
	}
}

// maxWait follows onError and keeps the evaluation metadata, so the AnalysisRun
// still links to the evaluation in Datadog.
func TestGateResume_MaxWaitFollowsOnError(t *testing.T) {
	cases := []struct {
		onError string
		want    v1alpha1.AnalysisPhase
	}{
		{"error", v1alpha1.AnalysisPhaseError},
		{"inconclusive", v1alpha1.AnalysisPhaseInconclusive},
		{"pass", v1alpha1.AnalysisPhaseSuccessful},
	}
	for _, tc := range cases {
		t.Run(tc.onError, func(t *testing.T) {
			srv := newGateServer(t)
			now := time.Now()
			g := newGatePlugin(t, srv, now)
			out := g.Resume(&v1alpha1.AnalysisRun{}, gateMetricOnError(t, tc.onError), runningGate(now.Add(-61*time.Minute)))
			assert.Equal(t, tc.want, out.Phase, out.Message)
			assert.Contains(t, out.Message, "no result within maxWait")
			assert.Equal(t, "datadog", out.Metadata["error_class"])
			assert.Equal(t, "ev-1", out.Metadata[datasource.MetaEvaluationID])
			assert.Equal(t, "https://app.datadoghq.com/ci/deployment-gates/evaluations?id=ev-1", out.Metadata[datasource.MetaEvaluationURL])
			assert.NotNil(t, out.FinishedAt)
			assert.Nil(t, out.ResumeAt)
		})
	}
}

func TestGateResume_PassAndFailCallTheConditions(t *testing.T) {
	for status, want := range map[string]v1alpha1.AnalysisPhase{
		"pass": v1alpha1.AnalysisPhaseSuccessful,
		"fail": v1alpha1.AnalysisPhaseFailed,
	} {
		t.Run(status, func(t *testing.T) {
			srv := newGateServer(t)
			srv.setResult(200, gateResult(status))
			now := time.Now()
			g := newGatePlugin(t, srv, now)

			out := g.Resume(&v1alpha1.AnalysisRun{}, gateMetric(t), runningGate(now.Add(-time.Minute)))
			require.Equal(t, want, out.Phase, out.Message)
			assert.Equal(t, "https://app.datadoghq.com/ci/deployment-gates/evaluations?id=ev-1", out.Metadata[datasource.MetaEvaluationURL])
			assert.Equal(t, "ev-1", out.Metadata[datasource.MetaEvaluationID])
			assert.Equal(t, status, out.Metadata["rule.monitors.status"])
			assert.Contains(t, out.Value, `"gate_status":"`+status+`"`)
			assert.NotNil(t, out.FinishedAt)
			assert.Nil(t, out.ResumeAt)
		})
	}
}

func TestGateResume_WaitsWhileTheResultIsNotReady(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"in progress", 200, gateResult("in_progress")},
		{"not found yet", 404, `{"errors":["not found"]}`},
		{"server error", 500, `{"errors":["Internal Server Error"]}`},
		{"rate limited", 429, `{"errors":["Too many requests"]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newGateServer(t)
			srv.setResult(tc.status, tc.body)
			now := time.Now()
			g := newGatePlugin(t, srv, now)

			out := g.Resume(&v1alpha1.AnalysisRun{}, gateMetric(t), runningGate(now.Add(-time.Minute)))
			require.Equal(t, v1alpha1.AnalysisPhaseRunning, out.Phase, out.Message)
			require.NotNil(t, out.ResumeAt)
			assert.Equal(t, now.Add(15*time.Second), out.ResumeAt.Time)
			assert.Nil(t, out.FinishedAt)
			assert.Equal(t, "ev-1", out.Metadata[datasource.MetaEvaluationID])
		})
	}
}

// Datadog documents the result 404 as lasting a few seconds after the trigger,
// so a 404 that lasts minutes means the evaluation will never appear.
func TestGateResume_NotFoundForTooLongIsAnError(t *testing.T) {
	srv := newGateServer(t)
	srv.setResult(404, `{"errors":["not found"]}`)
	now := time.Now()
	g := newGatePlugin(t, srv, now)
	out := g.Resume(&v1alpha1.AnalysisRun{}, gateMetric(t), runningGate(now.Add(-3*time.Minute)))
	assert.Equal(t, v1alpha1.AnalysisPhaseError, out.Phase)
	assert.Contains(t, out.Message, "gate evaluation ev-1 was not found")
	assert.NotNil(t, out.FinishedAt)
	assert.Nil(t, out.ResumeAt)
}

// Once the result was found, a later transient error must not hit the
// not-found limit, even though the metadata still says pending.
func TestGateResume_TransientErrorAfterPendingKeepsWaiting(t *testing.T) {
	srv := newGateServer(t)
	srv.setResult(500, `{"errors":["Internal Server Error"]}`)
	now := time.Now()
	g := newGatePlugin(t, srv, now)
	m := runningGate(now.Add(-3 * time.Minute))
	m.Metadata[datasource.MetaGateStatus] = "pending"
	out := g.Resume(&v1alpha1.AnalysisRun{}, gateMetric(t), m)
	assert.Equal(t, v1alpha1.AnalysisPhaseRunning, out.Phase, out.Message)
}

func TestGateResume_InProgressShowsRuleProgress(t *testing.T) {
	srv := newGateServer(t)
	now := time.Now()
	g := newGatePlugin(t, srv, now)
	out := g.Resume(&v1alpha1.AnalysisRun{}, gateMetric(t), runningGate(now))
	assert.Equal(t, "in_progress", out.Metadata["rule.monitors.status"])
	assert.Equal(t, "r", out.Metadata["rule.monitors.reason"])
	assert.Equal(t, "https://app.datadoghq.com/ci/deployment-gates/evaluations?id=ev-1", out.Metadata[datasource.MetaEvaluationURL])
}

func TestGateResume_SetupErrorIsAnError(t *testing.T) {
	srv := newGateServer(t)
	srv.setResult(403, `{"errors":["Forbidden"]}`)
	now := time.Now()
	g := newGatePlugin(t, srv, now)
	out := g.Resume(&v1alpha1.AnalysisRun{}, gateMetric(t), runningGate(now))
	assert.Equal(t, v1alpha1.AnalysisPhaseError, out.Phase)
	assert.Contains(t, out.Message, "HTTP 403")
	assert.NotNil(t, out.FinishedAt)
}

// Only an error that shows Datadog is unavailable keeps the wait going; any
// other error fails closed at once instead of waiting for maxWait.
func TestGateResume_NonTransientErrorIsAnError(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"conflict", 409, `{"errors":["Conflict"]}`, "HTTP 409"},
		{"unknown gate_status", 200, `{"data":{"attributes":{"gate_status":"skipped"}}}`, `unknown gate_status "skipped"`},
		{"not json", 200, `<html>`, "invalid response"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newGateServer(t)
			srv.setResult(tc.status, tc.body)
			now := time.Now()
			g := newGatePlugin(t, srv, now)
			out := g.Resume(&v1alpha1.AnalysisRun{}, gateMetric(t), runningGate(now))
			assert.Equal(t, v1alpha1.AnalysisPhaseError, out.Phase)
			assert.Contains(t, out.Message, tc.want)
			assert.NotNil(t, out.FinishedAt)
			assert.Nil(t, out.ResumeAt)
		})
	}
}

func TestGateResume_MaxWaitEndsTheWait(t *testing.T) {
	srv := newGateServer(t)
	now := time.Now()
	g := newGatePlugin(t, srv, now)
	out := g.Resume(&v1alpha1.AnalysisRun{}, gateMetric(t), runningGate(now.Add(-61*time.Minute)))
	assert.Equal(t, v1alpha1.AnalysisPhaseError, out.Phase)
	assert.Contains(t, out.Message, "no result within maxWait 1h0m0s")
	assert.Contains(t, out.Message, "https://app.datadoghq.com/ci/deployment-gates/evaluations?id=ev-1")
	assert.NotNil(t, out.FinishedAt)
	assert.Nil(t, out.ResumeAt)
}

func TestGateResume_AResultAtMaxWaitIsStillUsed(t *testing.T) {
	srv := newGateServer(t)
	srv.setResult(200, gateResult("pass"))
	now := time.Now()
	g := newGatePlugin(t, srv, now)
	out := g.Resume(&v1alpha1.AnalysisRun{}, gateMetric(t), runningGate(now.Add(-2*time.Hour)))
	assert.Equal(t, v1alpha1.AnalysisPhaseSuccessful, out.Phase, out.Message)
}

func TestGateResume_WithoutEvaluationIDIsAnError(t *testing.T) {
	srv := newGateServer(t)
	now := time.Now()
	g := newGatePlugin(t, srv, now)
	m := runningGate(now)
	m.Metadata = nil
	out := g.Resume(&v1alpha1.AnalysisRun{}, gateMetric(t), m)
	assert.Equal(t, v1alpha1.AnalysisPhaseError, out.Phase)
	assert.Contains(t, out.Message, "evaluation_id")
	assert.Equal(t, 0, srv.results)
}

func TestGateTerminate_EndsSuccessful(t *testing.T) {
	srv := newGateServer(t)
	now := time.Now()
	g := newGatePlugin(t, srv, now)
	in := runningGate(now)
	in.ResumeAt = g.resumeAt()
	out := g.Terminate(&v1alpha1.AnalysisRun{}, gateMetric(t), in)
	assert.Equal(t, v1alpha1.AnalysisPhaseSuccessful, out.Phase)
	assert.NotNil(t, out.FinishedAt)
	assert.Nil(t, out.ResumeAt)
	assert.Equal(t, 0, srv.results+srv.triggers, "Datadog has no cancel API, so nothing is called")
}

func TestResumeTerminate_OtherSourcesUnchanged(t *testing.T) {
	g := &RpcPlugin{}
	metric := metricWith(t, `{"monitor":{"query":"service:x"}}`)
	m := v1alpha1.Measurement{Phase: v1alpha1.AnalysisPhaseRunning, Value: "x"}
	assert.Equal(t, m, g.Resume(nil, metric, m))
	assert.Equal(t, m, g.Terminate(nil, metric, m))
}
