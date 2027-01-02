package workload

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/svc/fluxsubst"
	"github.com/devantler-tech/ksail/v7/pkg/svc/gitops/kyvernopolicy"
	"github.com/devantler-tech/ksail/v7/pkg/svc/gitops/render"
	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	"github.com/fluxcd/pkg/envsubst"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	yamlio "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

var (
	errFluxAdmissionInput    = errors.New("cannot read Flux document before substitution")
	errFluxAdmissionTemplate = errors.New("cannot evaluate Flux post-build substitution")
	errFluxAdmissionOutput   = errors.New("flux post-build substitution produced invalid YAML")
)

// fluxAdmissionValues holds only values that are known before contacting a cluster.
// A later source can override an earlier one. When the source is unreadable, its
// keys cannot be used to claim a specific value, even if an earlier source had it.
// Without a Kustomization that is written in the cluster's files, no value is known.
func fluxAdmissionValues(
	kustomization *kustomizev1.Kustomization,
	documents []map[string]any,
	engine *kyvernopolicy.Engine,
	forwarded map[string]string,
) map[string]string {
	values := map[string]string{}
	if kustomization == nil || kustomization.Spec.PostBuild == nil {
		return values
	}

	for _, source := range kustomization.Spec.PostBuild.SubstituteFrom {
		if source.Kind == "ConfigMap" &&
			sourceMayMutate(source.Name, kustomization.Namespace, documents, engine) {
			clear(values)

			continue
		}

		names, complete := sourceVariables(source, kustomization.Namespace, documents)
		if !complete {
			clear(values)
		}

		for _, name := range names {
			delete(values, name)
		}

		if source.Kind == "ConfigMap" {
			maps.Copy(values, fluxConfigMapValues(source.Name, kustomization.Namespace, documents))
		}
	}

	applyInlineFluxValues(values, kustomization.Spec.PostBuild.Substitute)
	maps.Copy(values, forwarded)

	return values
}

// forwardedFluxValues accepts a value only when every referenced input is known
// and the expanded YAML still declares the resulting value as a string.
func forwardedFluxValues(
	written, rendered *kustomizev1.Kustomization,
	parent map[string]string,
) map[string]string {
	if !matchingFluxSubstitutionSource(written, rendered) {
		return nil
	}

	values := map[string]string{}

	for key, template := range written.Spec.PostBuild.Substitute {
		renderedValue, present := rendered.Spec.PostBuild.Substitute[key]
		if !present {
			continue
		}

		if value, known := knownForwardedFluxValue(template, renderedValue, parent); known {
			values[key] = value
		}
	}

	return values
}

func matchingFluxSubstitutionSource(written, rendered *kustomizev1.Kustomization) bool {
	return written != nil && rendered != nil && written.Spec.PostBuild != nil &&
		rendered.Spec.PostBuild != nil && written.Spec.Path == rendered.Spec.Path &&
		written.Spec.SourceRef == rendered.Spec.SourceRef && written.Spec.Suspend == rendered.Spec.Suspend
}

func knownForwardedFluxValue(template, rendered string, parent map[string]string) (string, bool) {
	if !strings.Contains(template, "${") || strings.Contains(template, "$$") {
		return "", false
	}

	allKnown := true

	value, err := envsubst.Eval(template, func(name string) (string, bool) {
		value, known := parent[name]
		allKnown = allKnown && known

		return value, true
	})
	if err != nil || !allKnown || value != rendered || isUnresolvedFluxValue(value) {
		return "", false
	}

	return strings.ReplaceAll(value, "\n", ""), true
}

func forwardedFluxConfigMap(
	document map[string]any,
	rendered []map[string]any,
	parent map[string]string,
) map[string]any {
	written := unstructured.Unstructured{Object: document}
	name, namespace := written.GetName(), written.GetNamespace()

	data := fluxConfigMapSourceData(name, namespace, document)
	if len(data) == 0 || fluxsubst.SubstitutionDisabled(document) {
		return nil
	}

	expanded := uniqueRenderedFluxConfigMap(name, namespace, rendered)
	if expanded == nil || !maps.Equal(written.GetAnnotations(), expanded.GetAnnotations()) {
		return nil
	}

	renderedData := fluxConfigMapSourceData(name, namespace, expanded.Object)
	if !applyForwardedFluxConfigMapData(data, renderedData, parent) {
		return nil
	}

	updated := maps.Clone(document)

	err := unstructured.SetNestedStringMap(updated, data, "data")
	if err != nil {
		return nil
	}

	return updated
}

func uniqueRenderedFluxConfigMap(
	name, namespace string,
	documents []map[string]any,
) *unstructured.Unstructured {
	var found *unstructured.Unstructured

	for _, document := range documents {
		object := &unstructured.Unstructured{Object: document}
		if !matchesSubstitutionSource(object, "ConfigMap", namespace, name) {
			continue
		}

		if found != nil {
			return nil
		}

		found = object
	}

	return found
}

// Substitution must preserve the ConfigMap's data keys. Only replace values
// whose templates can be evaluated from known inputs along the parent chain.
func applyForwardedFluxConfigMapData(written, rendered, parent map[string]string) bool {
	if len(written) != len(rendered) {
		return false
	}

	changed := false

	for key, template := range written {
		renderedValue, present := rendered[key]
		if !present {
			return false
		}

		if value, found := knownForwardedFluxValue(template, renderedValue, parent); found {
			written[key] = value
			changed = true
		}
	}

	return changed
}

// An inline value overrides the sources, also when it is unknown itself.
func applyInlineFluxValues(values, inline map[string]string) {
	for key, value := range inline {
		if isUnresolvedFluxValue(value) {
			delete(values, key)

			continue
		}

		values[key] = strings.ReplaceAll(value, "\n", "")
	}
}

// Flux reads ConfigMap data in its own namespace. A ConfigMap an operator may
// skip, or two definitions that disagree, cannot establish an offline value.
func fluxConfigMapValues(name, namespace string, documents []map[string]any) map[string]string {
	values := map[string]string{}
	ambiguous := map[string]bool{}

	for _, document := range documents {
		for key, contents := range fluxConfigMapSourceData(name, namespace, document) {
			unresolved := strings.Contains(contents, "${") &&
				!fluxsubst.SubstitutionDisabled(document)
			if unresolved || isSOPSCiphertext(contents) {
				ambiguous[key] = true

				continue
			}

			contents = strings.ReplaceAll(contents, "\n", "")
			if previous, exists := values[key]; exists && previous != contents {
				ambiguous[key] = true
			}

			values[key] = contents
		}
	}

	for key := range ambiguous {
		delete(values, key)
	}

	return values
}

// An inline value is unknown while it still refers to a parent or is encrypted.
func isUnresolvedFluxValue(value string) bool {
	return strings.Contains(value, "${") ||
		strings.Contains(value, "$$") ||
		isSOPSCiphertext(value)
}

// Flux decrypts a SOPS-encrypted value before it substitutes it, so the committed
// text is not the value the cluster uses. SOPS can leave other keys of the same
// document readable, and those stay known.
func isSOPSCiphertext(value string) bool {
	return strings.HasPrefix(value, "ENC[AES256_GCM,")
}

// A potentially mutated source does not establish values or a complete key set.
func sourceMayMutate(
	name, namespace string,
	documents []map[string]any,
	engine *kyvernopolicy.Engine,
) bool {
	return engine != nil && slices.ContainsFunc(documents, func(document map[string]any) bool {
		return isFluxConfigMapSource(name, namespace, document) &&
			engine.MayMutateAdmission(document)
	})
}

func fluxConfigMapSourceData(name, namespace string, document map[string]any) map[string]string {
	if !isFluxConfigMapSource(name, namespace, document) {
		return nil
	}

	data, _, err := unstructured.NestedStringMap(document, "data")
	if err != nil {
		return nil
	}

	return data
}

func isFluxConfigMapSource(name, namespace string, document map[string]any) bool {
	object := unstructured.Unstructured{Object: document}
	applies, _ := howFluxApplies(object.GetAnnotations())

	return applies && matchesSubstitutionSource(&object, "ConfigMap", namespace, name)
}

// A pair of escaped dollars takes precedence over a bare reference.
var bareFluxAdmissionReference = regexp.MustCompile(`\$\$|\$\{[a-zA-Z_][a-zA-Z0-9_]*\}`)

// substituteFluxAdmission runs Flux's template evaluator over each raw YAML
// document. An unavailable bare value becomes the schema placeholder.
func substituteFluxAdmission(
	raw []byte,
	values map[string]string,
	schemaOptions *fluxsubst.SchemaOptions,
) ([]byte, error) {
	placeholder := offlineFluxPlaceholder(raw, values)
	reader := yamlio.NewYAMLReader(bufio.NewReader(bytes.NewReader(raw)))

	var documents [][]byte

	for {
		document, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return nil, fmt.Errorf("read Flux document: %w", err)
		}

		expanded, err := substituteFluxAdmissionDocument(
			document,
			values,
			placeholder,
			schemaOptions,
		)
		if err != nil {
			return nil, err
		}

		if len(expanded) != 0 {
			documents = append(documents, expanded)
		}
	}

	return bytes.Join(documents, []byte("\n---\n")), nil
}

func offlineFluxPlaceholder(raw []byte, values map[string]string) string {
	inputs := append(slices.Collect(maps.Values(values)), string(raw))

	placeholder := "KSailOfflineFluxPlaceholder"
	for slices.ContainsFunc(inputs, func(input string) bool { return strings.Contains(input, placeholder) }) {
		placeholder += "_"
	}

	return placeholder
}

func substituteFluxAdmissionDocument(
	document []byte,
	values map[string]string,
	placeholder string,
	schemaOptions *fluxsubst.SchemaOptions,
) ([]byte, error) {
	var object map[string]any

	err := yaml.Unmarshal(document, &object)
	if err != nil {
		return nil, errFluxAdmissionInput
	}

	if len(object) == 0 {
		return nil, nil
	}

	if fluxsubst.SubstitutionDisabled(object) || !bytes.Contains(document, []byte("${")) {
		return bytes.TrimSpace(document), nil
	}

	expanded, err := envsubst.Eval(
		escapeUnknownFluxReferences(string(document), values, placeholder),
		func(name string) (string, bool) { return values[name], true },
	)
	if err != nil {
		return nil, errFluxAdmissionTemplate
	}

	output := fluxsubst.ExpandFluxPlaceholder([]byte(expanded), placeholder, schemaOptions)

	parsed, err := yaml.YAMLToJSON(output)
	if err != nil {
		return nil, errFluxAdmissionOutput
	}

	return parsed, nil
}

func escapeUnknownFluxReferences(
	document string,
	values map[string]string,
	placeholder string,
) string {
	return bareFluxAdmissionReference.ReplaceAllStringFunc(document, func(reference string) string {
		if reference == "$"+"$" {
			return reference
		}

		name := strings.TrimSuffix(strings.TrimPrefix(reference, "${"), "}")
		if _, known := values[name]; known {
			return reference
		}

		return "$" + "${" + placeholder + "}"
	})
}

type fluxAdmissionVariant struct {
	cluster     string
	data        []byte
	attribution map[string]string
	err         error
}

// fluxAdmissionVariants selects cluster contexts before choosing how to render
// a target. A workload with unchanged bytes still uses its cluster's policies.
func (v *kustomizationValidator) fluxAdmissionVariants(
	ctx context.Context,
) (map[string][]fluxAdmissionVariant, error) {
	applications, err := v.fluxAdmissionApplications(ctx)
	if err != nil {
		return nil, err
	}

	templates := map[string]bool{}
	affectedClusters := map[string]bool{}

	for dir, binding := range v.plan.bindings {
		list := applications[dir]

		if !bytes.Contains(binding.raw, []byte("${")) {
			continue
		}

		templates[dir] = true

		for _, app := range list {
			if len(app.values) > 0 {
				affectedClusters[app.cluster] = true
			}
		}
	}

	variants := map[string][]fluxAdmissionVariant{}

	for dir, binding := range v.plan.bindings {
		list := applications[dir]
		if !slices.ContainsFunc(list, func(app fluxAdmissionApplication) bool {
			return affectedClusters[app.cluster]
		}) {
			continue
		}

		for _, app := range list {
			values := app.values
			if !templates[dir] {
				values = nil
			}

			data, attribution, err := v.fluxAdmissionData(ctx, dir, binding, values)
			variants[dir] = append(variants[dir], fluxAdmissionVariant{
				cluster: app.cluster, data: data, attribution: attribution, err: err,
			})
		}
	}

	return variants, nil
}

func (v *kustomizationValidator) fluxAdmissionData(
	ctx context.Context,
	dir string,
	binding *fluxBinding,
	values map[string]string,
) ([]byte, map[string]string, error) {
	if len(values) == 0 {
		if binding.composed() {
			return binding.render(dir, v.composer(ctx))
		}

		manifests := v.built[dir]

		return manifests.data, manifests.attribution, nil
	}

	var schemaOptions *fluxsubst.SchemaOptions

	opts := v.opts
	if v.renderer != nil && v.renderer.validationOptions != nil {
		opts = v.renderer.validationOptions
	}

	if opts != nil {
		resolved := fluxValidationSchemaOptions(opts)
		schemaOptions = &resolved
	}

	data, err := substituteFluxAdmission(binding.raw, values, schemaOptions)
	if err != nil {
		return nil, nil, binding.wrap(err)
	}

	if v.renderer == nil {
		data, err = withCommonMetadata(data, binding.object)

		return data, nil, binding.wrap(err)
	}

	result, err := v.renderer.renderExpanded(ctx, data)
	if err != nil {
		return nil, nil, err
	}

	v.sink.add(result.Degradations)
	data, err = finishFluxAdmissionRender(result, binding)

	return data, attributionFromDocuments(result.Documents), err
}

// finishFluxAdmissionRender applies common metadata to the objects Flux applies.
// A second substitution would change literal expressions escaped in raw YAML.
func finishFluxAdmissionRender(result render.Result, binding *fluxBinding) ([]byte, error) {
	result.Documents = slices.Clone(result.Documents)
	for index, document := range result.Documents {
		if document.Provenance.Origin != render.OriginStream {
			continue
		}

		data, err := withCommonMetadata(document.Bytes, binding.object)
		if err != nil {
			return nil, binding.wrap(err)
		}

		result.Documents[index].Bytes = data
	}

	return result.Bytes(), nil
}

func (v *kustomizationValidator) kyvernoContext(
	ctx context.Context,
	outputs []admittedOutput,
) kyvernoShared {
	policies := sharedClusterPolicies(outputs)

	return kyvernoShared{
		namespaces: sharedNamespaces(ctx, outputs, policies, v.apiCallResponses),
		policies:   policies,
	}
}

// A substituted policy or Namespace supplies context from the same cluster as
// the target. Outputs without variants keep their existing shared context.
func (v *kustomizationValidator) kyvernoClusterContexts(
	ctx context.Context,
	outputs []admittedOutput,
	variants map[string][]fluxAdmissionVariant,
) map[string]kyvernoShared {
	byCluster := map[string]map[string][]fluxAdmissionVariant{}

	for dir, list := range variants {
		for _, version := range list {
			if byCluster[version.cluster] == nil {
				byCluster[version.cluster] = map[string][]fluxAdmissionVariant{}
			}

			byCluster[version.cluster][dir] = append(byCluster[version.cluster][dir], version)
		}
	}

	result := make(map[string]kyvernoShared, len(byCluster))
	for cluster, directories := range byCluster {
		clusterOutputs := make([]admittedOutput, 0, len(outputs))
		for _, output := range outputs {
			if versions := directories[output.directory]; len(versions) > 0 {
				for _, version := range versions {
					if version.err == nil {
						updated := output
						updated.data = version.data
						clusterOutputs = append(clusterOutputs, updated)
					}
				}
			} else {
				clusterOutputs = append(clusterOutputs, output)
			}
		}

		result[cluster] = v.kyvernoContext(ctx, clusterOutputs)
	}

	return result
}

type clusterDiagnostics map[string]map[string]struct{}

func (d clusterDiagnostics) add(cluster string, messages ...string) {
	for _, message := range messages {
		if d[message] == nil {
			d[message] = map[string]struct{}{}
		}

		d[message][cluster] = struct{}{}
	}
}

func (d clusterDiagnostics) messages() []string {
	result := make([]string, 0, len(d))
	for _, message := range slices.Sorted(maps.Keys(d)) {
		clusters := strings.Join(slices.Sorted(maps.Keys(d[message])), ", ")
		result = append(result, fmt.Sprintf("%s (Flux cluster %s)", message, clusters))
	}

	return result
}

func (v *kustomizationValidator) evaluateFluxAdmissionVariants(
	ctx context.Context,
	dir string,
	variants []fluxAdmissionVariant,
	shared map[string]kyvernoShared,
) error {
	var skipKinds []string
	if v.opts != nil {
		skipKinds = v.opts.SkipKinds
	}

	binding := v.plan.bindings[dir]
	failures, warnings, notices := clusterDiagnostics{}, clusterDiagnostics{}, clusterDiagnostics{}

	var evaluationErrors []error

	for _, version := range variants {
		sink := &celViolationSink{}

		err := version.err
		if err == nil {
			err = evaluateKyvernoDocuments(
				ctx,
				true,
				version.data,
				binding.source(dir),
				skipKinds,
				sink,
				version.attribution,
				shared[version.cluster],
				v.apiCallResponses,
				&binding.identity,
			)
		}

		if violations, ok := errors.AsType[kyvernoAdmissionErrors](err); ok {
			failures.add(version.cluster, violations...)
		} else if err != nil {
			evaluationErrors = append(
				evaluationErrors,
				fmt.Errorf("flux cluster %s: %w", version.cluster, err),
			)
		}

		warnings.add(version.cluster, sink.list...)
		warnings.add(version.cluster, sink.namespaceDescriptions()...)
		notices.add(version.cluster, sink.exemptionDescriptions()...)
	}

	v.kyvernoSink.mu.Lock()
	v.kyvernoSink.list = append(v.kyvernoSink.list, warnings.messages()...)
	v.kyvernoSink.info = append(v.kyvernoSink.info, notices.messages()...)
	v.kyvernoSink.mu.Unlock()

	if len(failures) > 0 {
		evaluationErrors = append(evaluationErrors, kyvernoAdmissionErrors(failures.messages()))
	}

	return errors.Join(evaluationErrors...)
}
