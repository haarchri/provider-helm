# Drift Detection Examples

These examples demonstrate how to use the drift detection feature in provider-helm to track and correct changes to resources managed by Helm releases.

## Overview

The drift detection feature provides per-resource reconciliation for Helm releases. It:
- Tracks all Kubernetes resources created by a Helm chart in an inventory
- Detects when resources have been modified outside of the Helm release
- Optionally corrects drift by reapplying the desired state using Server-Side Apply

## Drift Detection Modes

### 1. Disabled (default)
No drift detection is performed. This is the default behavior.

```yaml
spec:
  forProvider:
    driftDetection:
      mode: disabled  # or omit driftDetection entirely
```

### 2. Warn
Detects drift and reports it in the resource inventory, but does not correct it. Useful for monitoring without automatic remediation.

```yaml
spec:
  forProvider:
    driftDetection:
      mode: warn
```

See [release-warn.yaml](release-warn.yaml) for a complete example.

### 3. Enabled
Detects drift and automatically corrects it by reapplying resources using Server-Side Apply.

```yaml
spec:
  forProvider:
    driftDetection:
      mode: enabled
```

See [release-enabled.yaml](release-enabled.yaml) for a complete example.

## Ignore Rules

You can configure rules to ignore specific fields during drift detection. This is useful for:
- Fields managed by controllers (e.g., HPA managing replicas)
- Annotations added by other systems
- Resource requests/limits adjusted by VPA

### Ignore by Path

Use JSON Pointer notation to specify paths to ignore:

```yaml
spec:
  forProvider:
    driftDetection:
      mode: enabled
      ignore:
        - paths: ["/spec/replicas"]
          target:
            kind: Deployment
```

### Ignore by Resource Selector

Target specific resources using selectors:

```yaml
spec:
  forProvider:
    driftDetection:
      mode: enabled
      ignore:
        - paths: ["/spec/template/spec/containers/0/resources"]
          target:
            kind: Deployment
            name: my-deployment
            namespace: my-namespace
```

## Per-Resource Exclusion

Individual resources can opt out of drift detection using an annotation. This is useful for resources that you want to manage separately.

Add the annotation to resources using Kustomize patches:

```yaml
helm.crossplane.io/driftDetection: disabled
```

See [release-per-resource-exclusion.yaml](release-per-resource-exclusion.yaml) for a complete example.

## Checking Inventory and Drift Status

The inventory of all resources managed by a release is tracked in `.status.atProvider.inventory`:

```bash
kubectl get release nginx-driftdetection-enabled -o jsonpath='{.status.atProvider.inventory}' | jq
```

Each resource in the inventory includes:
- `apiVersion`: API version of the resource
- `kind`: Resource kind
- `name`: Resource name
- `namespace`: Resource namespace (empty for cluster-scoped)
- `uid`: Unique identifier
- `status`: Drift status (`InSync`, `Drifted`, `Missing`, `Pending`, `Skipped`)

Example output:
```json
[
  {
    "apiVersion": "apps/v1",
    "kind": "Deployment",
    "name": "nginx-driftdetection-enabled",
    "namespace": "nginx-drift-demo",
    "uid": "abc123",
    "status": "InSync"
  },
  {
    "apiVersion": "v1",
    "kind": "Service",
    "name": "nginx-driftdetection-enabled",
    "namespace": "nginx-drift-demo",
    "uid": "def456",
    "status": "Drifted"
  }
]
```

## Testing Drift Detection

1. Deploy a release with drift detection enabled:
   ```bash
   kubectl apply -f release-enabled.yaml
   ```

2. Wait for the release to be ready:
   ```bash
   kubectl wait --for=condition=Ready release/nginx-driftdetection-enabled --timeout=5m
   ```

3. Manually modify a resource:
   ```bash
   kubectl -n nginx-drift-demo patch deployment nginx-driftdetection-enabled \
     --type=json -p='[{"op": "replace", "path": "/spec/replicas", "value": 5}]'
   ```

4. Wait for the next reconciliation cycle (or trigger it by updating the release)

5. Check that drift was detected and corrected:
   ```bash
   kubectl get release nginx-driftdetection-enabled -o jsonpath='{.status.atProvider.inventory}' | jq
   kubectl -n nginx-drift-demo get deployment nginx-driftdetection-enabled -o jsonpath='{.spec.replicas}'
   ```

## Common Use Cases

### HPA-managed Deployments
Ignore replica changes when using Horizontal Pod Autoscaler:

```yaml
driftDetection:
  mode: enabled
  ignore:
    - paths: ["/spec/replicas"]
      target:
        kind: Deployment
```

### VPA-managed Resources
Ignore resource requests/limits when using Vertical Pod Autoscaler:

```yaml
driftDetection:
  mode: enabled
  ignore:
    - paths:
        - "/spec/template/spec/containers/0/resources/requests"
        - "/spec/template/spec/containers/0/resources/limits"
      target:
        kind: Deployment
```

### GitOps Workflows
Use `warn` mode to detect manual changes without automatically correcting them:

```yaml
driftDetection:
  mode: warn
```

This allows you to monitor drift and handle corrections through your GitOps workflow.

## How It Works

1. **Inventory Building**: When a Helm release is installed or upgraded, provider-helm parses the manifest to build an inventory of all resources.

2. **Drift Detection**: During the observe phase, provider-helm:
   - Fetches the current state of each resource from the cluster
   - Compares it with the desired state from the Helm release
   - Applies ignore rules to filter out expected differences
   - Updates the inventory with drift status

3. **Drift Correction**: If drift is detected and mode is `enabled`:
   - Provider-helm uses Server-Side Apply to reapply the desired state
   - Only drifted resources are updated (not the entire release)
   - Resources with the exclusion annotation are skipped

