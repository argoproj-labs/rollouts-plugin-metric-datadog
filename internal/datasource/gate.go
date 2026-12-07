package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/DataDog/datadog-api-client-go/v2/api/datadog"
	"github.com/argoproj-labs/rollouts-plugin-metric-datadog/internal/config"
	ddinternal "github.com/argoproj-labs/rollouts-plugin-metric-datadog/internal/datadog"
)

// Gate statuses returned by the evaluation result endpoint.
const (
	GateStatusInProgress = "in_progress"
	GateStatusPass       = "pass"
	GateStatusFail       = "fail"
)

// Metadata keys the gate source sets on a measurement.
const (
	MetaEvaluationID  = "evaluation_id"
	MetaEvaluationURL = "evaluation_url"
	MetaGateStatus    = "gate_status"
)

const (
	gateTriggerPath = "/api/v2/deployments/gates/evaluation"
	gateTriggerOp   = "v2.DeploymentGatesApi.TriggerDeploymentGatesEvaluation"
	gateResultOp    = "v2.DeploymentGatesApi.GetDeploymentGatesEvaluationResult"
)

// AsyncSource is a source whose measurement spans several calls: Start begins
// it, and Poll reads its progress until it is done. The plugin detects it on
// the DataSource that Select returns and never serves it from the cache.
type AsyncSource interface {
	// Start begins a measurement and returns the metadata that Poll needs.
	Start(ctx context.Context, client *datadog.APIClient, cfg *config.Config) (map[string]string, error)
	// Poll reads the progress of the measurement that metadata identifies.
	Poll(ctx context.Context, client *datadog.APIClient, cfg *config.Config, metadata map[string]string) (Progress, error)
}

// Progress is the state of an AsyncSource measurement. Until Done, Result holds
// the metadata to show while waiting; once Done, Result.Value is the value for
// the conditions.
type Progress struct {
	Done   bool
	Result Result
}

// gateSource runs a Datadog Deployment Gate evaluation. It calls the two
// endpoints with raw JSON through the SDK's low-level client rather than the
// typed DeploymentGatesApi: the typed inline rule model drops options such as
// monitor_ids and fail_on_no_groups_found, and the typed calls need the
// unstable-operation flag. Authentication, site selection, retries and the
// rate-limit transport are the same as for the other sources.
type gateSource struct{}

func (gateSource) Key(cfg *config.Config) string {
	g := cfg.Gate
	return fmt.Sprintf("gate|%s|%s|%s|%s", g.Service, g.Env, g.Identifier, g.Version)
}

// Query is not used: a gate evaluation is asynchronous, so the plugin uses
// Start and Poll.
func (gateSource) Query(context.Context, *datadog.APIClient, *config.Config) (Result, error) {
	return Result{}, errors.New("the gate source is asynchronous; use Start and Poll")
}

func (gateSource) Start(ctx context.Context, client *datadog.APIClient, cfg *config.Config) (map[string]string, error) {
	body, err := gateRequestBody(cfg.Gate)
	if err != nil {
		return nil, err
	}
	resp, respBody, err := callGateAPI(ctx, client, http.MethodPost, gateTriggerOp, gateTriggerPath, body)
	if err != nil {
		return nil, ddinternal.MarkTransient(fmt.Errorf("datadog trigger gate evaluation: %w", err), resp)
	}
	if resp.StatusCode >= 300 {
		return nil, ddinternal.MarkTransient(statusError("trigger gate evaluation", resp.StatusCode, respBody), resp)
	}
	var parsed struct {
		Data struct {
			Attributes struct {
				EvaluationID string `json:"evaluation_id"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("datadog trigger gate evaluation: invalid response: %w", err)
	}
	id := parsed.Data.Attributes.EvaluationID
	if id == "" {
		return nil, errors.New("datadog trigger gate evaluation: response has no evaluation_id")
	}
	return map[string]string{"source": "gate", MetaEvaluationID: id}, nil
}

func (gateSource) Poll(ctx context.Context, client *datadog.APIClient, _ *config.Config, metadata map[string]string) (Progress, error) {
	id := metadata[MetaEvaluationID]
	if id == "" {
		return Progress{}, errors.New("measurement metadata has no evaluation_id")
	}
	resp, respBody, err := callGateAPI(ctx, client, http.MethodGet, gateResultOp, gateTriggerPath+"/"+url.PathEscape(id), nil)
	if err != nil {
		return Progress{}, ddinternal.MarkTransient(fmt.Errorf("datadog get gate evaluation result: %w", err), resp)
	}
	if resp.StatusCode == http.StatusNotFound {
		// The result can be missing for a few seconds after the trigger.
		return Progress{Result: Result{Metadata: map[string]string{MetaGateStatus: "pending"}}}, nil
	}
	if resp.StatusCode >= 300 {
		return Progress{}, ddinternal.MarkTransient(statusError("get gate evaluation result", resp.StatusCode, respBody), resp)
	}
	var parsed struct {
		Data struct {
			Attributes map[string]interface{} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return Progress{}, fmt.Errorf("datadog get gate evaluation result: invalid response: %w", err)
	}
	attrs := parsed.Data.Attributes
	if attrs == nil {
		return Progress{}, errors.New("datadog get gate evaluation result: response has no attributes")
	}
	meta := gateMetadata(attrs)
	switch gateStatus := meta[MetaGateStatus]; gateStatus {
	case GateStatusPass, GateStatusFail:
		return Progress{Done: true, Result: Result{Value: attrs, Metadata: meta}}, nil
	case GateStatusInProgress:
		return Progress{Result: Result{Metadata: meta}}, nil
	default:
		return Progress{}, fmt.Errorf("datadog get gate evaluation result: unknown gate_status %q", gateStatus)
	}
}

// gateRequestBody builds the trigger request. Configuration is passed through
// unchanged; without it Datadog evaluates the preconfigured gate.
func gateRequestBody(g *config.GateConfig) ([]byte, error) {
	attrs := map[string]interface{}{
		"service": g.Service,
		"env":     g.Env,
	}
	if g.Identifier != "" {
		attrs["identifier"] = g.Identifier
	}
	if g.Version != "" {
		attrs["version"] = g.Version
	}
	if g.PrimaryTag != "" {
		attrs["primary_tag"] = g.PrimaryTag
	}
	if g.HasConfiguration() {
		attrs["configuration"] = g.Configuration
	}
	return json.Marshal(map[string]interface{}{
		"data": map[string]interface{}{
			"type":       "deployment_gates_evaluation_request",
			"attributes": attrs,
		},
	})
}

// gateMetadata picks what the AnalysisRun shows from a result: the gate status,
// the evaluation id and URL, and each rule's status and reason.
func gateMetadata(attrs map[string]interface{}) map[string]string {
	meta := map[string]string{"source": "gate"}
	for _, key := range []string{MetaGateStatus, MetaEvaluationID, MetaEvaluationURL} {
		if v, ok := attrs[key].(string); ok {
			meta[key] = v
		}
	}
	rules, _ := attrs["rules"].([]interface{})
	for i, r := range rules {
		rule, ok := r.(map[string]interface{})
		if !ok {
			continue
		}
		name, _ := rule["name"].(string)
		if name == "" {
			name = fmt.Sprintf("%d", i)
		}
		if status, ok := rule["status"].(string); ok {
			meta["rule."+name+".status"] = status
		}
		if reason, ok := rule["reason"].(string); ok && reason != "" {
			meta["rule."+name+".reason"] = reason
		}
	}
	return meta
}

// callGateAPI sends one request through the SDK's client and returns the
// response and its body. Only transport failures are errors; the caller reads
// the status. The response can be non-nil with an error, for MarkTransient.
func callGateAPI(ctx context.Context, client *datadog.APIClient, method, operation, path string, body []byte) (*http.Response, []byte, error) {
	basePath, err := client.Cfg.ServerURLWithContext(ctx, operation)
	if err != nil {
		return nil, nil, err
	}
	headers := map[string]string{"Accept": "application/json"}
	var postBody interface{}
	if body != nil {
		headers["Content-Type"] = "application/json"
		postBody = body
	}
	if client.Cfg.DelegatedTokenConfig != nil {
		if err := datadog.UseDelegatedTokenAuth(ctx, &headers, client.Cfg.DelegatedTokenConfig); err != nil {
			return nil, nil, err
		}
	} else {
		datadog.SetAuthKeys(ctx, &headers,
			[2]string{"apiKeyAuth", "DD-API-KEY"},
			[2]string{"appKeyAuth", "DD-APPLICATION-KEY"},
		)
	}
	req, err := client.PrepareRequest(ctx, basePath+path, method, postBody, headers, url.Values{}, url.Values{}, nil)
	if err != nil {
		return nil, nil, err
	}
	resp, err := client.CallAPI(req)
	if err != nil {
		return resp, nil, err
	}
	respBody, err := datadog.ReadBody(resp)
	if err != nil {
		return resp, nil, err
	}
	return resp, respBody, nil
}

// statusError is a Datadog error response, with the messages from its body.
func statusError(op string, status int, body []byte) error {
	if msg := errorMessage(body); msg != "" {
		return fmt.Errorf("datadog %s: HTTP %d: %s", op, status, msg)
	}
	return fmt.Errorf("datadog %s: HTTP %d", op, status)
}

// errorMessage returns the messages of a Datadog error body, which holds
// either {"errors":["..."]} or {"errors":[{"title":"...","detail":"..."}]}.
func errorMessage(body []byte) string {
	var parsed struct {
		Errors []json.RawMessage `json:"errors"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || len(parsed.Errors) == 0 {
		return strings.TrimSpace(string(body))
	}
	var msgs []string
	for _, raw := range parsed.Errors {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			msgs = append(msgs, s)
			continue
		}
		var obj struct {
			Title  string `json:"title"`
			Detail string `json:"detail"`
		}
		if json.Unmarshal(raw, &obj) == nil {
			switch {
			case obj.Detail != "" && obj.Title != "":
				msgs = append(msgs, obj.Title+": "+obj.Detail)
			case obj.Detail != "":
				msgs = append(msgs, obj.Detail)
			case obj.Title != "":
				msgs = append(msgs, obj.Title)
			}
		}
	}
	return strings.Join(msgs, "; ")
}
