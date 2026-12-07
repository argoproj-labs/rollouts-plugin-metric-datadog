# Gate a rollout on a Datadog Deployment Gate

!!! note "Preview"
    The Datadog API marks the Deployment Gates evaluation endpoints as preview. This source works against them today; the label goes away when Datadog marks them stable.

This guide runs a [Datadog Deployment Gate](https://docs.datadoghq.com/deployment_gates/) as an analysis step. A gate is a set of Datadog rules, such as monitors and Watchdog Faulty Deployment Detection (FDD), that returns `pass` or `fail` for a `service`, `env` and `version`. The plugin starts the evaluation and polls its result every 15 seconds, without a pod.

Before you start, install the plugin. See [Install the plugin](install.md). The Datadog application key that the plugin uses needs the `deployment_gates_evaluate` permission.

## Create the AnalysisTemplate

1. Save this AnalysisTemplate as `datadog-gate.yaml`:

    ```yaml
    apiVersion: argoproj.io/v1alpha1
    kind: AnalysisTemplate
    metadata:
      name: datadog-gate
    spec:
      args:
        - name: version
      metrics:
        - name: deployment-gate
          consecutiveErrorLimit: 0
          successCondition: result.gate_status == "pass"
          provider:
            plugin:
              argoproj-labs/rollouts-plugin-metric-datadog:
                gate:
                  service: checkout
                  env: production
                  version: "{{args.version}}"
                  configuration:
                    rules:
                      - type: monitor
                        name: checkout-monitors
                        options:
                          query: "service:checkout env:production"
                          duration: 300
                          fail_on_no_groups_found: true
    ```

2. Apply it in the namespace of your Rollout:

    ```bash
    kubectl apply -n my-namespace -f datadog-gate.yaml
    ```

Leave `interval` unset, so the metric takes one measurement. The measurement stays `Running` while Datadog evaluates the rules, here for at least the 300-second `duration` of the monitor rule. When Datadog returns `pass`, the measurement is `Successful`; when it returns `fail`, the measurement is `Failed`. The `evaluation_url` metadata key links to the evaluation in Datadog.

To use a gate that you already configured in Datadog, remove `configuration`. The plugin then asks Datadog to evaluate the gate for `service`, `env` and `identifier` (default `default`). If no such gate exists, the measurement is `Error` with Datadog's `no gate found` message.

A gate metric needs a `successCondition` or a `failureCondition`. Without one, the measurement is `Error`: Argo Rollouts would otherwise mark every result `Successful`, including `fail`.

Set `consecutiveErrorLimit: 0` on a gate metric. After an `Error` measurement, Argo Rollouts runs the metric again, and each new measurement starts a new evaluation. With the default limit of 4, a gate that gives no result waits five times `maxWait` before the analysis fails. With a limit of 0, the first `Error` ends the analysis. Datadog errors while the plugin waits do not count, because they keep the measurement `Running`.

## Make monitor rules fail when they match nothing

By default, Datadog passes a monitor rule whose query matches no monitors. Set `fail_on_no_groups_found: true` in the rule's options to make it fail instead. The plugin logs a warning for each inline monitor rule that does not set it. Datadog applies the same default to the rules of a preconfigured gate, which the plugin cannot see.

A monitor rule's `query` uses the monitor search syntax. Write a custom tag as `tag:"key:value"`; `service` and `env` need no prefix.

## Try a gate before you enforce it

- Use Argo's metric-level `dryRun` while you onboard a gate. The AnalysisRun records the real `pass` or `fail`, and the result does not affect the rollout.
- Datadog's own dry run (`configuration.dry_run`, a rule's `dry_run`, or the Dry Run mode of a preconfigured gate) makes Datadog return `pass`. The real result is then visible only on Datadog's Evaluations page.

## Migrate from the job provider and datadog-ci

If you run `datadog-ci deployment gate` in a Job today:

- Move the `--service`, `--env`, `--identifier` and `--version` values into the `gate` block, and the inline rules, if any, into `configuration`.
- Drop the Job, its image and the API key Secret in the rollout namespace; the plugin uses its own credentials (see [About credentials](../explanation/credentials.md)).
- `maxWait` replaces `--timeout` and has the same 3-hour default. If you set `consecutiveErrorLimit: 0` on the metric, `maxWait` is also the longest wait. Unlike `datadog-ci`'s default `--fail-on-error=false`, the plugin does not pass a rollout on an error by default. If `maxWait` ends or Datadog fails, the phase follows `onError`, which defaults to `Error`.

For every field, see [Configuration reference](../reference/configuration.md#gate-source).
