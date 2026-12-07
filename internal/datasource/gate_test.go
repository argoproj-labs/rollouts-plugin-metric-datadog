package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/DataDog/datadog-api-client-go/v2/api/datadog"
	"github.com/argoproj-labs/rollouts-plugin-metric-datadog/internal/config"
	ddinternal "github.com/argoproj-labs/rollouts-plugin-metric-datadog/internal/datadog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Recorded from a live call against datadoghq.com (see issue #24), with the
// rules trimmed.
const gateResultFailJSON = `{"data":{"attributes":{"dry_run":false,
  "evaluation_id":"1cc1ca22-67e5-4d0d-8ac9-9e3a940116a5",
  "evaluation_url":"https://app.datadoghq.com/ci/deployment-gates/evaluations?id=1cc1ca22",
  "gate_id":"00000000-0000-0000-0000-000000000000","gate_status":"fail",
  "rules":[{"dry_run":false,"name":"no-match","status":"fail","reason":"No monitor groups found."}]},
  "id":"1cc1ca22-67e5-4d0d-8ac9-9e3a940116a5","type":"deployment_gates_evaluation_result_response"}}`

const gateResultInProgressJSON = `{"data":{"attributes":{"dry_run":false,"evaluation_id":"ev-1",
  "evaluation_url":"https://app.datadoghq.com/ci/deployment-gates/evaluations?id=ev-1","gate_status":"in_progress",
  "rules":[{"dry_run":false,"name":"monitors","status":"pass","reason":""},
           {"dry_run":false,"name":"fdd","status":"in_progress","reason":"waiting for data"}]}}}`

const gateTriggerJSON = `{"data":{"attributes":{"evaluation_id":"ev-1"},"id":"ev-1","type":"deployment_gates_evaluation_response"}}`

// gateClient builds a client against ts with SDK retries off, so that 429 and
// 5xx responses come back at once.
func gateClient(t *testing.T, ts *httptest.Server) (*datadog.APIClient, context.Context) {
	t.Helper()
	creds := ddinternal.Credentials{APIKey: "AK", AppKey: "PK", Address: ts.URL}
	client, err := ddinternal.NewClient(creds, ddinternal.ClientOptions{AllowInsecure: true})
	require.NoError(t, err)
	client.Cfg.RetryConfiguration.EnableRetry = false
	return client, ddinternal.AuthContext(context.Background(), creds, "")
}

func gateConfig(raw string) *config.Config {
	g := &config.GateConfig{Service: "checkout", Env: "production"}
	if raw != "" {
		g.Configuration = json.RawMessage(raw)
	}
	return &config.Config{Gate: g}
}

func TestGate_TriggerSendsInlineConfigurationUnchanged(t *testing.T) {
	var got map[string]interface{}
	var path, method, apiKey, appKey string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, method = r.URL.Path, r.Method
		apiKey, appKey = r.Header.Get("DD-API-KEY"), r.Header.Get("DD-APPLICATION-KEY")
		b, _ := io.ReadAll(r.Body)
		require.NoError(t, json.Unmarshal(b, &got))
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(gateTriggerJSON))
	}))
	defer ts.Close()

	cfg := gateConfig(`{"dry_run":false,"rules":[{"type":"monitor","name":"m","options":{"monitor_ids":[1,2],"fail_on_no_groups_found":true,"duration":300,"future_option":"x"}}]}`)
	cfg.Gate.Identifier = "canary"
	cfg.Gate.Version = "1.2.3"
	cfg.Gate.PrimaryTag = "region:us-east-1"
	client, ctx := gateClient(t, ts)
	meta, err := gateSource{}.Start(ctx, client, cfg)
	require.NoError(t, err)
	assert.Equal(t, "ev-1", meta[MetaEvaluationID])

	assert.Equal(t, http.MethodPost, method)
	assert.Equal(t, "/api/v2/deployments/gates/evaluation", path)
	assert.Equal(t, "AK", apiKey)
	assert.Equal(t, "PK", appKey)
	data := got["data"].(map[string]interface{})
	assert.Equal(t, "deployment_gates_evaluation_request", data["type"])
	attrs := data["attributes"].(map[string]interface{})
	assert.Equal(t, "checkout", attrs["service"])
	assert.Equal(t, "production", attrs["env"])
	assert.Equal(t, "canary", attrs["identifier"])
	assert.Equal(t, "1.2.3", attrs["version"])
	assert.Equal(t, "region:us-east-1", attrs["primary_tag"])
	options := attrs["configuration"].(map[string]interface{})["rules"].([]interface{})[0].(map[string]interface{})["options"].(map[string]interface{})
	assert.Equal(t, []interface{}{1.0, 2.0}, options["monitor_ids"])
	assert.Equal(t, true, options["fail_on_no_groups_found"])
	assert.Equal(t, "x", options["future_option"])
}

func TestGate_TriggerWithoutConfigurationUsesPreconfiguredGate(t *testing.T) {
	var attrs map[string]interface{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Data struct {
				Attributes map[string]interface{} `json:"attributes"`
			} `json:"data"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		attrs = body.Data.Attributes
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(gateTriggerJSON))
	}))
	defer ts.Close()

	client, ctx := gateClient(t, ts)
	_, err := gateSource{}.Start(ctx, client, gateConfig(""))
	require.NoError(t, err)
	assert.NotContains(t, attrs, "configuration")
	assert.NotContains(t, attrs, "identifier")
	assert.NotContains(t, attrs, "version")
	assert.NotContains(t, attrs, "primary_tag")
}

func TestGate_TriggerErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		// transient: Datadog is unavailable, so the plugin may try again.
		transient bool
		want      string
	}{
		{"bad rule", 400, `{"errors":[{"title":"Bad Request","detail":"options.query and options.monitor_ids are mutually exclusive"}]}`, false, "mutually exclusive"},
		{"unauthorized", 401, `{"errors":["Unauthorized"]}`, false, "HTTP 401: Unauthorized"},
		{"forbidden", 403, `{"errors":["Forbidden"]}`, false, "HTTP 403"},
		{"no gate", 404, `{"errors":[{"detail":"no gate found for service checkout, env production, and identifier default"}]}`, false, "no gate found for service checkout"},
		{"rate limited", 429, `{"errors":["Too many requests"]}`, true, "HTTP 429"},
		{"server error", 500, `{"errors":["Internal Server Error"]}`, true, "HTTP 500"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer ts.Close()
			client, ctx := gateClient(t, ts)
			_, err := gateSource{}.Start(ctx, client, gateConfig(""))
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
			var te *ddinternal.TransientError
			assert.Equal(t, tc.transient, errors.As(err, &te))
		})
	}
}

func TestGate_TriggerWithoutEvaluationIDIsAnError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"data":{"attributes":{}}}`))
	}))
	defer ts.Close()
	client, ctx := gateClient(t, ts)
	_, err := gateSource{}.Start(ctx, client, gateConfig(""))
	assert.ErrorContains(t, err, "no evaluation_id")
}

func TestGate_Poll(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		done     bool
		wantMeta map[string]string
	}{
		{"result not ready yet", 404, `{"errors":["not found"]}`, false, map[string]string{MetaGateStatus: "pending"}},
		{"in progress", 200, gateResultInProgressJSON, false, map[string]string{
			MetaGateStatus:         "in_progress",
			MetaEvaluationURL:      "https://app.datadoghq.com/ci/deployment-gates/evaluations?id=ev-1",
			"rule.monitors.status": "pass",
			"rule.fdd.status":      "in_progress",
			"rule.fdd.reason":      "waiting for data",
		}},
		{"fail", 200, gateResultFailJSON, true, map[string]string{
			MetaGateStatus:         "fail",
			MetaEvaluationID:       "1cc1ca22-67e5-4d0d-8ac9-9e3a940116a5",
			MetaEvaluationURL:      "https://app.datadoghq.com/ci/deployment-gates/evaluations?id=1cc1ca22",
			"rule.no-match.status": "fail",
			"rule.no-match.reason": "No monitor groups found.",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var path string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path = r.URL.Path
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer ts.Close()
			client, ctx := gateClient(t, ts)
			p, err := gateSource{}.Poll(ctx, client, gateConfig(""), map[string]string{MetaEvaluationID: "ev-1"})
			require.NoError(t, err)
			assert.Equal(t, "/api/v2/deployments/gates/evaluation/ev-1", path)
			assert.Equal(t, tc.done, p.Done)
			for k, v := range tc.wantMeta {
				assert.Equal(t, v, p.Result.Metadata[k], k)
			}
			if tc.done {
				attrs := p.Result.Value.(map[string]interface{})
				assert.Equal(t, "fail", attrs["gate_status"])
				assert.Len(t, attrs["rules"], 1)
			} else {
				assert.Nil(t, p.Result.Value)
			}
		})
	}
}

func TestGate_PollErrors(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		transient bool
		want      string
	}{
		{"forbidden", 403, `{"errors":["Forbidden"]}`, false, "HTTP 403"},
		{"conflict", 409, `{"errors":["Conflict"]}`, false, "HTTP 409"},
		{"server error", 502, `bad gateway`, true, "HTTP 502: bad gateway"},
		{"unknown status", 200, `{"data":{"attributes":{"gate_status":"skipped"}}}`, false, `unknown gate_status "skipped"`},
		{"not json", 200, `<html>`, false, "invalid response"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer ts.Close()
			client, ctx := gateClient(t, ts)
			_, err := gateSource{}.Poll(ctx, client, gateConfig(""), map[string]string{MetaEvaluationID: "ev-1"})
			assert.ErrorContains(t, err, tc.want)
			var te *ddinternal.TransientError
			assert.Equal(t, tc.transient, errors.As(err, &te))
		})
	}
}

func TestGate_PollNeedsEvaluationID(t *testing.T) {
	_, err := gateSource{}.Poll(context.Background(), nil, gateConfig(""), map[string]string{})
	assert.ErrorContains(t, err, "no evaluation_id")
}

func TestGate_SelectReturnsAnAsyncSource(t *testing.T) {
	ds, err := Select(gateConfig(""))
	require.NoError(t, err)
	_, ok := ds.(AsyncSource)
	assert.True(t, ok)
	_, err = ds.Query(context.Background(), nil, gateConfig(""))
	assert.ErrorContains(t, err, "asynchronous")
}
