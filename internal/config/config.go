package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"
)

// ConfigKey is the plugin name used as the map key in metric.Provider.Plugin
// and as provider.plugin.<name> in AnalysisTemplates.
const ConfigKey = "argoproj-labs/rollouts-plugin-metric-datadog"

type Config struct {
	Site           string       `json:"site,omitempty"`
	Address        string       `json:"address,omitempty"` // rejected by Validate; see there
	SecretRef      *SecretRef   `json:"secretRef,omitempty"`
	TimeoutSeconds int          `json:"timeoutSeconds,omitempty"`
	Tags           []string     `json:"tags,omitempty"`
	Cache          *CacheConfig `json:"cache,omitempty"`
	Retry          *RetryConfig `json:"retry,omitempty"`
	OnError        string       `json:"onError,omitempty"` // error|inconclusive|pass, default error

	Metrics *MetricsConfig `json:"metrics,omitempty"`
	Monitor *MonitorConfig `json:"monitor,omitempty"`
	SLO     *SLOConfig     `json:"slo,omitempty"`
	Gate    *GateConfig    `json:"gate,omitempty"`
}

type SecretRef struct {
	Name       string `json:"name,omitempty"`
	Namespaced bool   `json:"namespaced,omitempty"`
}

type MetricsConfig struct {
	APIVersion string            `json:"apiVersion,omitempty"` // v1|v2, default v2
	Query      string            `json:"query,omitempty"`
	Queries    map[string]string `json:"queries,omitempty"`
	Formula    string            `json:"formula,omitempty"`
	Aggregator string            `json:"aggregator,omitempty"` // v2 only
	Interval   string            `json:"interval,omitempty"`   // default 5m
}

type MonitorConfig struct {
	Query string `json:"query,omitempty"`
	ID    *int64 `json:"id,omitempty"`
}

type SLOConfig struct {
	Query    string  `json:"query,omitempty"`
	ID       *string `json:"id,omitempty"`
	Interval string  `json:"interval,omitempty"` // by-id history window, default 7d
}

// DefaultGateMaxWait is how long the gate source waits for an evaluation result
// when maxWait is not set. It matches datadog-ci's default --timeout (10800s).
const DefaultGateMaxWait = 3 * time.Hour

// GateConfig runs a Datadog Deployment Gate evaluation. The plugin's own fields
// are camelCase; Configuration is sent to Datadog unchanged, so its fields use
// Datadog's snake_case.
type GateConfig struct {
	Service    string `json:"service,omitempty"`
	Env        string `json:"env,omitempty"`
	Identifier string `json:"identifier,omitempty"` // Datadog default: "default"
	Version    string `json:"version,omitempty"`    // required by FDD rules
	PrimaryTag string `json:"primaryTag,omitempty"`
	MaxWait    string `json:"maxWait,omitempty"` // default 3h; Go duration or Nd
	// Configuration holds inline rules ({"dry_run":..., "rules":[...]}). When it
	// is absent, Datadog evaluates the gate preconfigured for service, env and
	// identifier.
	Configuration json.RawMessage `json:"configuration,omitempty"`
}

// HasConfiguration reports whether the gate carries inline rules. A JSON null
// counts as absent.
func (g *GateConfig) HasConfiguration() bool {
	trimmed := strings.TrimSpace(string(g.Configuration))
	return trimmed != "" && trimmed != "null"
}

// MaxWaitDuration returns maxWait, or DefaultGateMaxWait when it is not set.
func (g *GateConfig) MaxWaitDuration() (time.Duration, error) {
	if g.MaxWait == "" {
		return DefaultGateMaxWait, nil
	}
	return ParseDuration(g.MaxWait)
}

type CacheConfig struct {
	Enabled *bool `json:"enabled,omitempty"` // default true
}

type RetryConfig struct {
	MaxRetries int `json:"maxRetries,omitempty"` // default 3
}

func ParseConfig(metric v1alpha1.Metric) (*Config, error) {
	raw, ok := metric.Provider.Plugin[ConfigKey]
	if !ok || len(raw) == 0 {
		return nil, fmt.Errorf("no plugin config found under %q", ConfigKey)
	}
	c := &Config{}
	if err := json.Unmarshal(raw, c); err != nil {
		return nil, fmt.Errorf("invalid plugin config JSON: %w", err)
	}
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Config) applyDefaults() {
	if c.OnError == "" {
		c.OnError = "error"
	}
	if c.Metrics != nil && c.Metrics.APIVersion == "" {
		c.Metrics.APIVersion = "v2"
	}
}

func (c *Config) Source() string {
	switch {
	case c.Metrics != nil:
		return "metrics"
	case c.Monitor != nil:
		return "monitor"
	case c.SLO != nil:
		return "slo"
	case c.Gate != nil:
		return "gate"
	default:
		return ""
	}
}

func (c *Config) Timeout() time.Duration {
	if c.TimeoutSeconds > 0 {
		return time.Duration(c.TimeoutSeconds) * time.Second
	}
	return 30 * time.Second
}

func (c *Config) Validate() error {
	n := 0
	for _, present := range []bool{c.Metrics != nil, c.Monitor != nil, c.SLO != nil, c.Gate != nil} {
		if present {
			n++
		}
	}
	if n != 1 {
		return fmt.Errorf("exactly one of metrics/monitor/slo/gate must be set (found %d)", n)
	}

	// A template must not choose the host that receives the keys, or any
	// template author could send the shared keys to their own server.
	if c.Address != "" {
		return fmt.Errorf("address is not supported in the template: set the address key of the Secret, or DD_ADDRESS on the controller")
	}

	if c.SecretRef != nil && c.SecretRef.Namespaced && c.SecretRef.Name == "" {
		return fmt.Errorf("secretRef.namespaced=true requires a non-empty name")
	}

	switch c.OnError {
	case "error", "inconclusive", "pass":
	default:
		return fmt.Errorf("onError must be error, inconclusive, or pass, got %q", c.OnError)
	}

	byID := (c.Monitor != nil && c.Monitor.ID != nil) || (c.SLO != nil && c.SLO.ID != nil)
	if byID && len(c.Tags) > 0 {
		return fmt.Errorf("tags cannot be combined with a by-id mode (monitor.id/slo.id); use search mode for tag filtering")
	}

	if c.Metrics != nil {
		return c.validateMetrics()
	}
	if c.Gate != nil {
		return c.validateGate()
	}
	return nil
}

func (c *Config) validateGate() error {
	g := c.Gate
	if len(c.Tags) > 0 {
		return fmt.Errorf("tags cannot be combined with gate; a gate is selected by service, env and identifier")
	}
	if g.Service == "" {
		return fmt.Errorf("gate.service is required")
	}
	if g.Env == "" {
		return fmt.Errorf("gate.env is required")
	}
	if g.MaxWait != "" {
		d, err := ParseDuration(g.MaxWait)
		if err != nil {
			return fmt.Errorf("invalid gate.maxWait %q: %w", g.MaxWait, err)
		}
		if d <= 0 {
			return fmt.Errorf("gate.maxWait must be positive, got %q", g.MaxWait)
		}
	}
	if g.HasConfiguration() {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(g.Configuration, &obj); err != nil {
			return fmt.Errorf("gate.configuration must be a JSON object: %w", err)
		}
	}
	return nil
}

// ParseDuration extends time.ParseDuration with day support (e.g. "7d").
func ParseDuration(s string) (time.Duration, error) {
	if len(s) > 1 && s[len(s)-1] == 'd' {
		// Convert "Nd" → parse "Nh" → multiply by 24 to get N days.
		hours, err := time.ParseDuration(s[:len(s)-1] + "h")
		if err != nil {
			return 0, err
		}
		return hours * 24, nil
	}
	return time.ParseDuration(s)
}

func (c *Config) validateMetrics() error {
	m := c.Metrics
	if m.APIVersion != "v1" && m.APIVersion != "v2" {
		return fmt.Errorf("metrics.apiVersion must be v1 or v2, got %q", m.APIVersion)
	}
	hasQuery := m.Query != ""
	hasQueries := len(m.Queries) > 0
	if hasQuery == hasQueries {
		return fmt.Errorf("metrics requires exactly one of query or queries")
	}
	if hasQueries && m.APIVersion != "v2" {
		return fmt.Errorf("metrics.queries is valid only for apiVersion v2")
	}
	if m.Formula != "" && !hasQueries {
		return fmt.Errorf("metrics.formula requires queries")
	}
	if len(m.Queries) > 1 && m.Formula == "" {
		return fmt.Errorf("metrics with more than one query requires a formula")
	}
	if m.Aggregator != "" && m.APIVersion != "v2" {
		return fmt.Errorf("metrics.aggregator is valid only for apiVersion v2")
	}
	return nil
}

// Warnings returns non-fatal configuration warnings surfaced by Run() to logs.
// It warns when a monitor or slo source is in search mode (ID is nil) and the
// config has neither a service-identifying tag nor a per-source query, since the
// resolved query may match resources across rollouts and coalesce/collide in the
// shared cache.
func (c *Config) Warnings() []string {
	var warns []string
	svc := hasServiceTag(c.Tags)

	if c.Monitor != nil && c.Monitor.ID == nil {
		if !svc && c.Monitor.Query == "" {
			warns = append(warns, "monitor search has no service-identifying tag (service:...) and no query; its resolved query may not uniquely identify the gated target")
		}
	}
	if c.SLO != nil && c.SLO.ID == nil {
		if !svc && c.SLO.Query == "" {
			warns = append(warns, "slo search has no service-identifying tag (service:...) and no query; its resolved query may not uniquely identify the gated target")
		}
	}
	if c.Gate != nil {
		warns = append(warns, gateRuleWarnings(c.Gate)...)
	}
	return warns
}

// gateRuleWarnings warns about each inline monitor rule that does not set
// options.fail_on_no_groups_found to true: Datadog then passes the rule when
// its query matches no monitors. It also warns about each rule whose duration
// is longer than maxWait: the gate then never finishes in time, and its result
// follows onError. The plugin keeps Datadog's defaults and does not otherwise
// read the rules; Datadog validates them.
func gateRuleWarnings(g *GateConfig) []string {
	if !g.HasConfiguration() {
		return nil
	}
	var parsed struct {
		Rules []struct {
			Type    string `json:"type"`
			Name    string `json:"name"`
			Options struct {
				FailOnNoGroupsFound *bool    `json:"fail_on_no_groups_found"`
				Duration            *float64 `json:"duration"` // seconds
			} `json:"options"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(g.Configuration, &parsed); err != nil {
		return nil // Datadog reports a malformed configuration
	}
	maxWait, _ := g.MaxWaitDuration() // Validate rejects a bad maxWait
	var warns []string
	for _, r := range parsed.Rules {
		if d := r.Options.Duration; d != nil && maxWait > 0 && time.Duration(*d*float64(time.Second)) > maxWait {
			warns = append(warns, fmt.Sprintf("gate rule %q has a duration of %gs, longer than maxWait %s; the gate never finishes in time, so its result follows onError", r.Name, *d, maxWait))
		}
		if r.Type != "monitor" {
			continue
		}
		if r.Options.FailOnNoGroupsFound == nil || !*r.Options.FailOnNoGroupsFound {
			warns = append(warns, fmt.Sprintf("gate monitor rule %q does not set options.fail_on_no_groups_found: true; Datadog passes it when its query matches no monitors", r.Name))
		}
	}
	return warns
}

func hasServiceTag(tags []string) bool {
	for _, t := range tags {
		if strings.HasPrefix(t, "service:") {
			return true
		}
	}
	return false
}
