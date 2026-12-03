# Installing the Datadog metric plugin

When the controller starts, Argo Rollouts downloads the plugin binary from a GitHub release. Add the `sha256` checksum. The controller then verifies the binary before it runs it.

## Configure the plugin in the ConfigMap

Update (or create) the `argo-rollouts-config` ConfigMap in the same namespace as the controller:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argo-rollouts-config
data:
  metricProviderPlugins: |-
    - name: "argoproj-labs/rollouts-plugin-metric-datadog"
      location: "https://github.com/argoproj-labs/rollouts-plugin-metric-datadog/releases/download/v0.1.0/rollouts-plugin-metric-datadog-linux-amd64"
      sha256: "<sha256 of the binary>"
```

If your controller nodes are arm64, use the `linux-arm64` binary. To get the checksum, copy the line for your binary from the `checksums.txt` file of the release. Run this command to print it:

```bash
curl -sL https://github.com/argoproj-labs/rollouts-plugin-metric-datadog/releases/download/v0.1.0/checksums.txt | grep linux-amd64
```

Releases before v0.2.0 have no `checksums.txt`. For those releases, download the binary and run `sha256sum` on it.

After you apply the ConfigMap, restart the controller.

At start, the controller downloads the binary and logs these lines:

```
Downloading plugin argoproj-labs/rollouts-plugin-metric-datadog from: https://github.com/argoproj-labs/rollouts-plugin-metric-datadog/releases/download/v0.1.0/rollouts-plugin-metric-datadog-linux-amd64
Download complete, it took 1.150479554s
```

The controller starts the plugin at the first AnalysisRun that uses it, not at controller start. After that run starts, make sure that the controller log shows the handshake:

```
plugin: plugin started: path=/home/argo-rollouts/plugin-bin/argoproj-labs/rollouts-plugin-metric-datadog pid=15
plugin: using plugin: version=1
```

When you upgrade, update the version tag and the `sha256`. The [releases page](https://github.com/argoproj-labs/rollouts-plugin-metric-datadog/releases) lists all available versions.

The controller downloads the plugin again each time its pod starts. If GitHub is unreachable at that moment, the controller does not start. See [Some words of caution](https://argo-rollouts.readthedocs.io/en/stable/analysis/plugins/#some-words-of-caution) in the Argo Rollouts documentation.

## RBAC

The plugin runs as a child process of the controller and reads Secrets through the controller ServiceAccount. The standard cluster-wide install gives the `argo-rollouts` ClusterRole `get`, `list`, and `watch` on Secrets in all namespaces. With that install, you need no additional RBAC, for the default `datadog` Secret (step 3 in [configuration.md](../reference/configuration.md#credential-resolution-order)) and for `secretRef.namespaced: true`.

CAUTION: Treat "can author AnalysisTemplates in namespace N" as "can read all Secrets in N". The `secretRef.name` value is unrestricted. If a metric sets `namespaced: true`, anyone who can author AnalysisTemplates or AnalysisRuns in a namespace can make the controller read any Secret there. The plugin then sends its `api-key` and `app-key` to Datadog. To limit this, restrict Secret names by naming convention, label selector, or an admission policy (for example OPA or Kyverno) that rejects unknown `secretRef.name` values.

### Narrowed Secret access

If you narrowed the controller ServiceAccount to Secrets in its own namespace, the default `datadog` Secret still works. If a metric uses `secretRef.namespaced: true`, the plugin reads the named Secret from the AnalysisRun's namespace. You must then grant the controller `get` on Secrets in each of those namespaces.

Example RBAC for one namespace:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: argo-rollouts-secret-reader
  namespace: my-app-namespace
rules:
  - apiGroups: [""]
    resources: ["secrets"]
    verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: argo-rollouts-secret-reader
  namespace: my-app-namespace
subjects:
  - kind: ServiceAccount
    name: argo-rollouts
    namespace: argo-rollouts
roleRef:
  kind: Role
  apiGroup: rbac.authorization.k8s.io
  name: argo-rollouts-secret-reader
```
