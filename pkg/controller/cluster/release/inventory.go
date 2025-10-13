/*
Copyright 2024 The Crossplane Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package release

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/pkg/errors"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/crossplane-contrib/provider-helm/apis/cluster/release/v1beta1"
)

const (
	errFailedToRenderChart      = "failed to render chart"
	errFailedToParseManifest    = "failed to parse manifest"
	errFailedToGetResource      = "failed to get resource from cluster"
	errFailedToApplyResource    = "failed to apply resource"
	errFailedToCreatePatch      = "failed to create patch"
	helmReleaseOwnerLabel       = "meta.helm.sh/release-name"
	helmReleaseNamespaceLabel   = "meta.helm.sh/release-namespace"
	driftDetectionAnnotation    = "helm.crossplane.io/driftDetection"
	driftDetectionDisabledValue = "disabled"
)

// InventoryManager manages resource inventory for a Helm release
type InventoryManager struct {
	kube   client.Client
	mapper meta.RESTMapper
}

// NewInventoryManager creates a new InventoryManager
func NewInventoryManager(kube client.Client, mapper meta.RESTMapper) *InventoryManager {
	return &InventoryManager{
		kube:   kube,
		mapper: mapper,
	}
}

// RenderChart renders a Helm chart with the given values
func (im *InventoryManager) RenderChart(ctx context.Context, releaseName, namespace string, chart *chart.Chart, values map[string]interface{}) ([]unstructured.Unstructured, error) {
	// Render the chart templates
	valuesToRender, err := chartutil.ToRenderValues(chart, values, chartutil.ReleaseOptions{
		Name:      releaseName,
		Namespace: namespace,
		Revision:  1,
		IsInstall: true,
	}, nil)
	if err != nil {
		return nil, errors.Wrap(err, errFailedToRenderChart)
	}

	files, err := engine.Render(chart, valuesToRender)
	if err != nil {
		return nil, errors.Wrap(err, errFailedToRenderChart)
	}

	// Parse rendered manifests into unstructured objects
	var resources []unstructured.Unstructured
	for filename, content := range files {
		// Skip empty files and notes
		if len(strings.TrimSpace(content)) == 0 || strings.HasSuffix(filename, "NOTES.txt") {
			continue
		}

		// Split multi-document YAML
		docs := strings.Split(content, "\n---\n")
		for _, doc := range docs {
			doc = strings.TrimSpace(doc)
			if len(doc) == 0 {
				continue
			}

			// Parse YAML to unstructured
			var obj unstructured.Unstructured
			if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
				return nil, errors.Wrapf(err, "%s: %s", errFailedToParseManifest, filename)
			}

			// Skip empty objects
			if obj.Object == nil || len(obj.Object) == 0 {
				continue
			}

			resources = append(resources, obj)
		}
	}

	return resources, nil
}

// BuildInventory creates an inventory of resources from rendered manifests
func (im *InventoryManager) BuildInventory(resources []unstructured.Unstructured) []v1beta1.ResourceRef {
	inventory := make([]v1beta1.ResourceRef, 0, len(resources))
	for _, res := range resources {
		ref := v1beta1.ResourceRef{
			APIVersion: res.GetAPIVersion(),
			Kind:       res.GetKind(),
			Name:       res.GetName(),
			Namespace:  res.GetNamespace(),
			UID:        string(res.GetUID()),
			Status:     "Pending",
		}
		inventory = append(inventory, ref)
	}
	return inventory
}

// DetectDrift compares desired resources with cluster state
func (im *InventoryManager) DetectDrift(ctx context.Context, desiredResources []unstructured.Unstructured, ignoreRules []v1beta1.IgnoreRule) ([]DriftResult, error) {
	results := make([]DriftResult, 0, len(desiredResources))

	for _, desired := range desiredResources {
		// Check if drift detection is disabled for this resource
		if im.isDriftDetectionDisabled(desired) {
			results = append(results, DriftResult{
				Resource: desired,
				HasDrift: false,
				Status:   "Skipped",
			})
			continue
		}

		// Get current state from cluster
		current := &unstructured.Unstructured{}
		current.SetGroupVersionKind(desired.GroupVersionKind())

		key := types.NamespacedName{
			Name:      desired.GetName(),
			Namespace: desired.GetNamespace(),
		}

		err := im.kube.Get(ctx, key, current)
		if err != nil {
			if client.IgnoreNotFound(err) == nil {
				// Resource doesn't exist - this is drift
				results = append(results, DriftResult{
					Resource: desired,
					HasDrift: true,
					Status:   "Missing",
					Message:  "Resource does not exist in cluster",
				})
				continue
			}
			return nil, errors.Wrapf(err, "%s: %s/%s", errFailedToGetResource, desired.GetKind(), desired.GetName())
		}

		// Compare desired vs current state
		hasDrift, driftDetails := im.compareResources(desired, *current, ignoreRules)

		status := "InSync"
		message := ""
		if hasDrift {
			status = "Drifted"
			// Create detailed drift message
			if driftDetails != nil {
				detailsJSON, _ := json.MarshalIndent(driftDetails, "", "  ")
				message = fmt.Sprintf("Resource %s/%s has drifted:\n%s", desired.GetKind(), desired.GetName(), string(detailsJSON))
			}
		}

		results = append(results, DriftResult{
			Resource:     desired,
			Current:      current,
			HasDrift:     hasDrift,
			Status:       status,
			Message:      message,
			DriftDetails: driftDetails,
		})
	}

	return results, nil
}

// isDriftDetectionDisabled checks if drift detection is disabled via annotation
func (im *InventoryManager) isDriftDetectionDisabled(obj unstructured.Unstructured) bool {
	annotations := obj.GetAnnotations()
	if annotations == nil {
		return false
	}
	return annotations[driftDetectionAnnotation] == driftDetectionDisabledValue
}

// compareResources compares two resources and returns if they have drifted
func (im *InventoryManager) compareResources(desired, current unstructured.Unstructured, ignoreRules []v1beta1.IgnoreRule) (bool, map[string]interface{}) {
	// Get the spec from both objects
	desiredSpec, desiredHasSpec, _ := unstructured.NestedMap(desired.Object, "spec")
	currentSpec, currentHasSpec, _ := unstructured.NestedMap(current.Object, "spec")

	if desiredHasSpec != currentHasSpec {
		return true, map[string]interface{}{
			"reason": "spec existence mismatch",
		}
	}

	if !desiredHasSpec {
		// No spec to compare
		return false, nil
	}

	// Remove null/empty values from desired spec (Helm template artifacts)
	desiredCleaned := removeNullAndEmptyValues(desiredSpec)

	// Apply ignore rules
	desiredFiltered := im.applyIgnoreRules(desired, desiredCleaned, ignoreRules)
	currentFiltered := im.applyIgnoreRules(current, currentSpec, ignoreRules)

	// Remove server-managed fields from current state
	currentFiltered = im.removeServerManagedFields(desired, currentFiltered)

	// Only check fields present in desired
	currentFiltered = keepOnlyDesiredFields(desiredFiltered, currentFiltered)

	// Convert to JSON for comparison
	desiredJSON, _ := json.Marshal(desiredFiltered)
	currentJSON, _ := json.Marshal(currentFiltered)

	hasDrift := string(desiredJSON) != string(currentJSON)

	if hasDrift {
		return true, map[string]interface{}{
			"desired": desiredFiltered,
			"current": currentFiltered,
		}
	}

	return false, nil
}

// applyIgnoreRules filters out fields that should be ignored
func (im *InventoryManager) applyIgnoreRules(obj unstructured.Unstructured, spec map[string]interface{}, ignoreRules []v1beta1.IgnoreRule) map[string]interface{} {
	filtered := deepCopy(spec)

	for _, rule := range ignoreRules {
		// Check if rule applies to this resource
		if rule.Target != nil && !im.matchesSelector(obj, *rule.Target) {
			continue
		}

		// Remove ignored paths
		for _, path := range rule.Paths {
			im.removePath(filtered, path)
		}
	}

	return filtered
}

// matchesSelector checks if a resource matches a selector
func (im *InventoryManager) matchesSelector(obj unstructured.Unstructured, selector v1beta1.ResourceSelector) bool {
	gvk := obj.GroupVersionKind()

	if selector.Kind != "" && selector.Kind != gvk.Kind {
		return false
	}
	if selector.Group != "" && selector.Group != gvk.Group {
		return false
	}
	if selector.Version != "" && selector.Version != gvk.Version {
		return false
	}
	if selector.Name != "" && selector.Name != obj.GetName() {
		return false
	}
	if selector.Namespace != "" && selector.Namespace != obj.GetNamespace() {
		return false
	}

	// TODO: Implement label and annotation selectors
	return true
}

// removePath removes a field from a map using JSON pointer notation
func (im *InventoryManager) removePath(obj map[string]interface{}, path string) {
	// Simple implementation - just handle /spec/field paths
	// Full JSON pointer implementation would be more complex
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) == 0 {
		return
	}

	// Navigate to parent
	current := obj
	for i := 0; i < len(parts)-1; i++ {
		next, ok := current[parts[i]].(map[string]interface{})
		if !ok {
			return
		}
		current = next
	}

	// Delete the field
	delete(current, parts[len(parts)-1])
}

// ApplyResources applies resources using Server-Side Apply
func (im *InventoryManager) ApplyResources(ctx context.Context, resources []unstructured.Unstructured, fieldManager string) error {
	for _, resource := range resources {
		// Skip if drift detection is disabled
		if im.isDriftDetectionDisabled(resource) {
			continue
		}

		// Use Server-Side Apply
		err := im.kube.Patch(ctx, &resource, client.Apply, client.ForceOwnership, client.FieldOwner(fieldManager))
		if err != nil {
			return errors.Wrapf(err, "%s: %s/%s", errFailedToApplyResource, resource.GetKind(), resource.GetName())
		}
	}
	return nil
}

// DriftResult represents the result of drift detection for a single resource
type DriftResult struct {
	Resource     unstructured.Unstructured
	Current      *unstructured.Unstructured
	HasDrift     bool
	Status       string
	Message      string
	DriftDetails map[string]interface{}
}

// deepCopy creates a deep copy of a map
func deepCopy(src map[string]interface{}) map[string]interface{} {
	dst := make(map[string]interface{})
	for k, v := range src {
		switch val := v.(type) {
		case map[string]interface{}:
			dst[k] = deepCopy(val)
		case []interface{}:
			dst[k] = deepCopySlice(val)
		default:
			dst[k] = v
		}
	}
	return dst
}

// deepCopySlice creates a deep copy of a slice
func deepCopySlice(src []interface{}) []interface{} {
	dst := make([]interface{}, len(src))
	for i, v := range src {
		switch val := v.(type) {
		case map[string]interface{}:
			dst[i] = deepCopy(val)
		case []interface{}:
			dst[i] = deepCopySlice(val)
		default:
			dst[i] = v
		}
	}
	return dst
}

// removeNullAndEmptyValues removes null and empty values from a map recursively
func removeNullAndEmptyValues(m map[string]interface{}) map[string]interface{} {
	result := make(map[string]interface{})
	for k, v := range m {
		if v == nil {
			continue
		}
		switch val := v.(type) {
		case map[string]interface{}:
			if len(val) > 0 {
				cleaned := removeNullAndEmptyValues(val)
				if len(cleaned) > 0 {
					result[k] = cleaned
				}
			}
		case []interface{}:
			if len(val) > 0 {
				result[k] = removeNullFromSlice(val)
			}
		default:
			result[k] = v
		}
	}
	return result
}

// removeNullFromSlice removes null values from slices recursively
func removeNullFromSlice(s []interface{}) []interface{} {
	result := make([]interface{}, 0, len(s))
	for _, v := range s {
		if v == nil {
			continue
		}
		switch val := v.(type) {
		case map[string]interface{}:
			cleaned := removeNullAndEmptyValues(val)
			if len(cleaned) > 0 {
				result = append(result, cleaned)
			}
		case []interface{}:
			result = append(result, removeNullFromSlice(val))
		default:
			result = append(result, v)
		}
	}
	return result
}

// removeServerManagedFields removes fields that are typically managed by the Kubernetes API server
func (im *InventoryManager) removeServerManagedFields(desired unstructured.Unstructured, current map[string]interface{}) map[string]interface{} {
	gvk := desired.GroupVersionKind()
	result := deepCopy(current)

	// Resource-specific server-managed fields
	resourceSpecificPaths := map[string][]string{
		"Service": {
			"clusterIP",
			"clusterIPs",
			"internalTrafficPolicy",
			"ipFamilies",
			"ipFamilyPolicy",
			"sessionAffinity",
		},
		"Deployment": {
			"progressDeadlineSeconds",
			"revisionHistoryLimit",
			"template.spec.dnsPolicy",
			"template.spec.restartPolicy",
			"template.spec.schedulerName",
			"template.spec.securityContext",
			"template.spec.serviceAccount",
			"template.spec.serviceAccountName",
			"template.spec.terminationGracePeriodSeconds",
			"template.metadata.creationTimestamp",
			"strategy.rollingUpdate.maxSurge",
			"strategy.rollingUpdate.maxUnavailable",
		},
		"StatefulSet": {
			"podManagementPolicy",
			"revisionHistoryLimit",
			"template.spec.dnsPolicy",
			"template.spec.restartPolicy",
			"template.spec.schedulerName",
			"template.spec.terminationGracePeriodSeconds",
		},
		"Pod": {
			"dnsPolicy",
			"enableServiceLinks",
			"restartPolicy",
			"schedulerName",
			"securityContext",
			"serviceAccount",
			"serviceAccountName",
			"terminationGracePeriodSeconds",
		},
	}

	// Remove resource-specific fields
	if paths, ok := resourceSpecificPaths[gvk.Kind]; ok {
		for _, path := range paths {
			im.removeNestedField(result, path)
		}
	}

	// Normalize containers and ports
	if gvk.Kind == "Deployment" || gvk.Kind == "StatefulSet" || gvk.Kind == "DaemonSet" {
		im.normalizeContainers(result)
	}

	if gvk.Kind == "Service" {
		im.normalizePorts(result)
	}

	return result
}

// removeNestedField removes a nested field using dot notation
func (im *InventoryManager) removeNestedField(obj map[string]interface{}, path string) {
	parts := strings.Split(path, ".")
	if len(parts) == 0 {
		return
	}

	// Navigate to parent
	current := obj
	for i := 0; i < len(parts)-1; i++ {
		next, ok := current[parts[i]].(map[string]interface{})
		if !ok {
			return
		}
		current = next
	}

	// Delete the field
	delete(current, parts[len(parts)-1])
}

// normalizeContainers removes server-defaulted container fields
func (im *InventoryManager) normalizeContainers(spec map[string]interface{}) {
	// For Deployments/StatefulSets
	templateSpec, ok, _ := unstructured.NestedMap(spec, "template", "spec")
	if !ok {
		return
	}

	containers, ok := templateSpec["containers"].([]interface{})
	if !ok {
		return
	}

	for _, c := range containers {
		container, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		// Remove server-added fields
		delete(container, "terminationMessagePath")
		delete(container, "terminationMessagePolicy")

		// Normalize ports
		if ports, ok := container["ports"].([]interface{}); ok {
			for _, p := range ports {
				port, ok := p.(map[string]interface{})
				if !ok {
					continue
				}
				delete(port, "protocol") // Default is TCP
			}
		}
	}
}

// normalizePorts removes protocol if it's the default TCP
func (im *InventoryManager) normalizePorts(spec map[string]interface{}) {
	ports, ok := spec["ports"].([]interface{})
	if !ok {
		return
	}

	for _, p := range ports {
		port, ok := p.(map[string]interface{})
		if !ok {
			continue
		}
		if protocol, ok := port["protocol"].(string); ok && protocol == "TCP" {
			delete(port, "protocol")
		}
	}
}

// keepOnlyDesiredFields keeps only fields that exist in desired from current
func keepOnlyDesiredFields(desired, current map[string]interface{}) map[string]interface{} {
	result := make(map[string]interface{})

	for k, dv := range desired {
		cv, exists := current[k]
		if !exists {
			// Field missing in current - this is drift
			result[k] = dv
			continue
		}

		switch desiredVal := dv.(type) {
		case map[string]interface{}:
			if currentVal, ok := cv.(map[string]interface{}); ok {
				result[k] = keepOnlyDesiredFields(desiredVal, currentVal)
			} else {
				result[k] = cv
			}
		case []interface{}:
			if currentVal, ok := cv.([]interface{}); ok {
				result[k] = keepOnlyDesiredFieldsInSlice(desiredVal, currentVal)
			} else {
				result[k] = cv
			}
		default:
			result[k] = cv
		}
	}

	return result
}

// keepOnlyDesiredFieldsInSlice handles slice comparison
func keepOnlyDesiredFieldsInSlice(desired, current []interface{}) []interface{} {
	if len(desired) != len(current) {
		return current
	}

	result := make([]interface{}, len(current))
	for i := range current {
		if i >= len(desired) {
			result[i] = current[i]
			continue
		}

		switch dv := desired[i].(type) {
		case map[string]interface{}:
			if cv, ok := current[i].(map[string]interface{}); ok {
				result[i] = keepOnlyDesiredFields(dv, cv)
			} else {
				result[i] = current[i]
			}
		default:
			result[i] = current[i]
		}
	}
	return result
}

// UpdateInventoryStatus updates the inventory status with drift information
func UpdateInventoryStatus(inventory []v1beta1.ResourceRef, driftResults []DriftResult) []v1beta1.ResourceRef {
	updated := make([]v1beta1.ResourceRef, len(inventory))
	copy(updated, inventory)

	for i, ref := range updated {
		for _, result := range driftResults {
			if ref.APIVersion == result.Resource.GetAPIVersion() &&
				ref.Kind == result.Resource.GetKind() &&
				ref.Name == result.Resource.GetName() &&
				ref.Namespace == result.Resource.GetNamespace() {
				updated[i].Status = result.Status
				if result.Current != nil {
					updated[i].UID = string(result.Current.GetUID())
				}
				break
			}
		}
	}

	return updated
}

// GetResourcesFromManifest extracts resources from a Helm release manifest
func GetResourcesFromManifest(manifest string) ([]unstructured.Unstructured, error) {
	var resources []unstructured.Unstructured

	// Split multi-document YAML
	docs := strings.Split(manifest, "\n---\n")
	for _, doc := range docs {
		doc = strings.TrimSpace(doc)
		if len(doc) == 0 {
			continue
		}

		// Parse YAML to unstructured
		var obj unstructured.Unstructured
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			return nil, errors.Wrapf(err, errFailedToParseManifest)
		}

		// Skip empty objects
		if obj.Object == nil {
			continue
		}

		resources = append(resources, obj)
	}

	return resources, nil
}

// AnnotateResourcesWithOwnership adds Helm ownership annotations to resources
func AnnotateResourcesWithOwnership(resources []unstructured.Unstructured, releaseName, releaseNamespace string) []unstructured.Unstructured {
	annotated := make([]unstructured.Unstructured, len(resources))

	for i, res := range resources {
		annotations := res.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		annotations[helmReleaseOwnerLabel] = releaseName
		annotations[helmReleaseNamespaceLabel] = releaseNamespace

		res.SetAnnotations(annotations)
		annotated[i] = res
	}

	return annotated
}

// FormatDriftMessage creates a human-readable message from drift results
func FormatDriftMessage(results []DriftResult) string {
	var driftCount, missingCount, inSyncCount int

	for _, result := range results {
		switch result.Status {
		case "Drifted":
			driftCount++
		case "Missing":
			missingCount++
		case "InSync":
			inSyncCount++
		}
	}

	return fmt.Sprintf("Drift detection: %d drifted, %d missing, %d in sync out of %d resources",
		driftCount, missingCount, inSyncCount, len(results))
}
