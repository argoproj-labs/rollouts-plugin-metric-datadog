package config

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func metricWith(t *testing.T, raw string) v1alpha1.Metric {
	t.Helper()
	return v1alpha1.Metric{
		Provider: v1alpha1.MetricProvider{
			Plugin: map[string]json.RawMessage{ConfigKey: json.RawMessage(raw)},
		},
	}
}

func TestParseConfig_Metrics(t *testing.T) {
	c, err := ParseConfig(metricWith(t, `{"metrics":{"query":"avg:cpu{*}"}}`))
	require.NoError(t, err)
	assert.Equal(t, "metrics", c.Source())
	assert.Equal(t, "v2", c.Metrics.APIVersion) // default
}

func TestValidate_ExactlyOneSource(t *testing.T) {
	_, err := ParseConfig(metricWith(t, `{}`))
	assert.ErrorContains(t, err, "exactly one")

	_, err = ParseConfig(metricWith(t, `{"monitor":{},"slo":{}}`))
	assert.ErrorContains(t, err, "exactly one")
}

func TestValidate_MetricsFieldRules(t *testing.T) {
	// query and queries are mutually exclusive
	_, err := ParseConfig(metricWith(t, `{"metrics":{"query":"a","queries":{"a":"x"}}}`))
	assert.ErrorContains(t, err, "query")

	// >1 query requires a formula
	_, err = ParseConfig(metricWith(t, `{"metrics":{"queries":{"a":"x","b":"y"}}}`))
	assert.ErrorContains(t, err, "formula")

	// formula requires queries
	_, err = ParseConfig(metricWith(t, `{"metrics":{"query":"x","formula":"a"}}`))
	assert.ErrorContains(t, err, "queries")

	// apiVersion must be v1 or v2
	_, err = ParseConfig(metricWith(t, `{"metrics":{"query":"x","apiVersion":"v3"}}`))
	assert.ErrorContains(t, err, "apiVersion")

	// aggregator is v2-only
	_, err = ParseConfig(metricWith(t, `{"metrics":{"query":"x","apiVersion":"v1","aggregator":"last"}}`))
	assert.ErrorContains(t, err, "aggregator")

	// queries is v2-only; the v1 API takes a single query
	_, err = ParseConfig(metricWith(t, `{"metrics":{"queries":{"a":"x"},"apiVersion":"v1"}}`))
	assert.ErrorContains(t, err, "metrics.queries is valid only for apiVersion v2")
}

func TestValidate_TagsWithByIDRejected(t *testing.T) {
	_, err := ParseConfig(metricWith(t, `{"tags":["service:x"],"monitor":{"id":123}}`))
	assert.ErrorContains(t, err, "tags")

	_, err = ParseConfig(metricWith(t, `{"tags":["service:x"],"slo":{"id":"abc"}}`))
	assert.ErrorContains(t, err, "tags")
}

func TestValidate_NamespacedSecretRequiresName(t *testing.T) {
	_, err := ParseConfig(metricWith(t, `{"monitor":{},"secretRef":{"namespaced":true}}`))
	assert.ErrorContains(t, err, "name")
}

func TestValidate_AddressRejected(t *testing.T) {
	_, err := ParseConfig(metricWith(t, `{"address":"https://attacker.example","monitor":{"query":"muted:false"}}`))
	assert.ErrorContains(t, err, "address is not supported in the template")
}

func TestSourceAndTimeoutDefaults(t *testing.T) {
	c, err := ParseConfig(metricWith(t, `{"monitor":{}}`))
	require.NoError(t, err)
	assert.Equal(t, "monitor", c.Source())
	assert.Equal(t, float64(30), c.Timeout().Seconds())
}

func TestWarnings(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		wantWarn int
	}{
		{
			name:     "monitor search with env tag only",
			raw:      `{"tags":["env:prod"],"monitor":{}}`,
			wantWarn: 1,
		},
		{
			name:     "monitor search with service tag",
			raw:      `{"tags":["service:my-app","env:prod"],"monitor":{}}`,
			wantWarn: 0,
		},
		{
			name:     "monitor search with query no service tag",
			raw:      `{"tags":["env:prod"],"monitor":{"query":"name:my-monitor"}}`,
			wantWarn: 0,
		},
		{
			name:     "monitor by-id",
			raw:      `{"monitor":{"id":123}}`,
			wantWarn: 0,
		},
		{
			name:     "slo search with env tag only",
			raw:      `{"tags":["env:prod"],"slo":{}}`,
			wantWarn: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := ParseConfig(metricWith(t, tc.raw))
			require.NoError(t, err)
			assert.Len(t, c.Warnings(), tc.wantWarn)
		})
	}
}

func TestParseConfig_OnError(t *testing.T) {
	cases := []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{`{"monitor":{"id":1}}`, "error", false},
		{`{"onError":"error","monitor":{"id":1}}`, "error", false},
		{`{"onError":"inconclusive","monitor":{"id":1}}`, "inconclusive", false},
		{`{"onError":"pass","monitor":{"id":1}}`, "pass", false},
		{`{"onError":"fail","monitor":{"id":1}}`, "", true},
	}
	for _, tc := range cases {
		c, err := ParseConfig(metricWith(t, tc.raw))
		if tc.wantErr {
			assert.ErrorContains(t, err, "onError", tc.raw)
			continue
		}
		require.NoError(t, err, tc.raw)
		assert.Equal(t, tc.want, c.OnError, tc.raw)
	}
}

func TestParseConfig_Gate(t *testing.T) {
	c, err := ParseConfig(metricWith(t, `{"gate":{"service":"checkout","env":"prod","maxWait":"2h",
		"configuration":{"rules":[{"type":"monitor","name":"m","options":{"query":"service:checkout","fail_on_no_groups_found":true}}]}}}`))
	require.NoError(t, err)
	assert.Equal(t, "gate", c.Source())
	assert.True(t, c.Gate.HasConfiguration())
	d, err := c.Gate.MaxWaitDuration()
	require.NoError(t, err)
	assert.Equal(t, 2*time.Hour, d)
	assert.Empty(t, c.Warnings())
}

func TestParseConfig_GateDefaults(t *testing.T) {
	c, err := ParseConfig(metricWith(t, `{"gate":{"service":"checkout","env":"prod","configuration":null}}`))
	require.NoError(t, err)
	assert.False(t, c.Gate.HasConfiguration())
	d, err := c.Gate.MaxWaitDuration()
	require.NoError(t, err)
	assert.Equal(t, 3*time.Hour, d)
}

func TestValidate_GateRules(t *testing.T) {
	cases := []struct {
		name, raw, want string
	}{
		{"service required", `{"gate":{"env":"prod"}}`, "gate.service is required"},
		{"env required", `{"gate":{"service":"s"}}`, "gate.env is required"},
		{"tags rejected", `{"tags":["service:s"],"gate":{"service":"s","env":"e"}}`, "tags cannot be combined with gate"},
		{"maxWait syntax", `{"gate":{"service":"s","env":"e","maxWait":"soon"}}`, "invalid gate.maxWait"},
		{"maxWait positive", `{"gate":{"service":"s","env":"e","maxWait":"0s"}}`, "must be positive"},
		{"configuration object", `{"gate":{"service":"s","env":"e","configuration":["x"]}}`, "must be a JSON object"},
		{"one source", `{"gate":{"service":"s","env":"e"},"monitor":{}}`, "exactly one"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig(metricWith(t, tc.raw))
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestValidate_GateMaxWaitDays(t *testing.T) {
	c, err := ParseConfig(metricWith(t, `{"gate":{"service":"s","env":"e","maxWait":"1d"}}`))
	require.NoError(t, err)
	d, err := c.Gate.MaxWaitDuration()
	require.NoError(t, err)
	assert.Equal(t, 24*time.Hour, d)
}

func TestWarnings_GateMonitorRuleWithoutFailOnNoGroups(t *testing.T) {
	c, err := ParseConfig(metricWith(t, `{"gate":{"service":"s","env":"e","configuration":{"rules":[
		{"type":"monitor","name":"unset","options":{"query":"service:s"}},
		{"type":"monitor","name":"false","options":{"query":"service:s","fail_on_no_groups_found":false}},
		{"type":"monitor","name":"true","options":{"query":"service:s","fail_on_no_groups_found":true}},
		{"type":"faulty_deployment_detection","name":"fdd","options":{"duration":600}}
	]}}}`))
	require.NoError(t, err)
	warns := c.Warnings()
	require.Len(t, warns, 2)
	assert.Contains(t, warns[0], `"unset"`)
	assert.Contains(t, warns[1], `"false"`)
	assert.Contains(t, warns[0], "fail_on_no_groups_found")
}

// A rule that runs longer than maxWait never finishes in time, so with onError
// pass the gate passes every rollout without checking anything.
func TestWarnings_GateRuleLongerThanMaxWait(t *testing.T) {
	c, err := ParseConfig(metricWith(t, `{"gate":{"service":"s","env":"e","maxWait":"10m","configuration":{"rules":[
		{"type":"monitor","name":"short","options":{"query":"service:s","duration":300,"fail_on_no_groups_found":true}},
		{"type":"faulty_deployment_detection","name":"fdd","options":{"duration":900}}
	]}}}`))
	require.NoError(t, err)
	warns := c.Warnings()
	require.Len(t, warns, 1)
	assert.Contains(t, warns[0], `"fdd"`)
	assert.Contains(t, warns[0], "maxWait")

	// The default maxWait (3h) is longer than the longest rule duration (2h).
	c, err = ParseConfig(metricWith(t, `{"gate":{"service":"s","env":"e","configuration":{"rules":[
		{"type":"faulty_deployment_detection","name":"fdd","options":{"duration":7200}}
	]}}}`))
	require.NoError(t, err)
	assert.Empty(t, c.Warnings())
}
