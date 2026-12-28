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
func fluxAdmissionValues(
	kustomization *kustomizev1.Kustomization,
	documents []map[string]any,
) map[string]string {
	values := map[string]string{}
	if kustomization.Spec.PostBuild == nil {
		return values
	}

	for _, source := range kustomization.Spec.PostBuild.SubstituteFrom {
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

	for key, value := range kustomization.Spec.PostBuild.Substitute {
		values[key] = strings.ReplaceAll(value, "\n", "")
	}

	return values
}

// Flux reads ConfigMap data in its own namespace. A ConfigMap an operator may
// skip, or two definitions that disagree, cannot establish an offline value.
func fluxConfigMapValues(name, namespace string, documents []map[string]any) map[string]string {
	values := map[string]string{}
	ambiguous := map[string]bool{}

	for _, document := range documents {
		object := unstructured.Unstructured{Object: document}
		if !matchesSubstitutionSource(&object, "ConfigMap", namespace, name) {
			continue
		}

		applies, _ := howFluxApplies(object.GetAnnotations())
		if !applies {
			continue
		}

		data, _, err := unstructured.NestedStringMap(document, "data")
		if err != nil {
			continue
		}

		for key, contents := range data {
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

// A pair of escaped dollars takes precedence over a bare reference.
var bareFluxAdmissionReference = regexp.MustCompile(`\$\$|\$\{[a-zA-Z_][a-zA-Z0-9_]*\}`)

// substituteFluxAdmission runs Flux's template evaluator over each raw YAML
// document. Bare unknowns keep the offline schema placeholder, while
// expressions with defaults still pass through Flux's evaluator.
func substituteFluxAdmission(
	raw []byte,
	values map[string]string,
	schemaOptions *fluxsubst.SchemaOptions,
) ([]byte, error) {
	inputs := append(slices.Collect(maps.Values(values)), string(raw))
	placeholder := "KSailOfflineFluxPlaceholder"
	for slices.ContainsFunc(inputs, func(input string) bool { return strings.Contains(input, placeholder) }) {
		placeholder += "_"
	}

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

		var object map[string]any

		err = yaml.Unmarshal(document, &object)
		if err != nil {
			return nil, errFluxAdmissionInput
		}

		if len(object) == 0 {
			continue
		}

		if fluxsubst.SubstitutionDisabled(object) || !bytes.Contains(document, []byte("${")) {
			documents = append(documents, bytes.TrimSpace(document))

			continue
		}

		input := bareFluxAdmissionReference.ReplaceAllStringFunc(string(document), func(reference string) string {
			if reference == "$" {
				return reference
			}

			name := strings.TrimSuffix(strings.TrimPrefix(reference, "${"), "}")
			if _, known := values[name]; known {
				return reference
			}

			return "${" + placeholder + "}"
		})
		expanded, err := envsubst.Eval(input, func(name string) (string, bool) {
			return values[name], true
		})
		if err != nil {
			return nil, errFluxAdmissionTemplate
		}

		parsed, err := yaml.YAMLToJSON(
			fluxsubst.ExpandFluxPlaceholder([]byte(expanded), placeholder, schemaOptions),
		)
		if err != nil {
			return nil, errFluxAdmissionOutput
		}

		documents = append(documents, parsed)
	}

	return bytes.Join(documents, []byte("\n---\n")), nil
}

type fluxAdmissionVariant struct {
	cluster     string
	data        []byte
	attribution map[string]string
	err         error
}

// fluxAdmissionVariants prepares the known cluster versions separately from the
// schema pass. There is no new rendering work for folders without known values.
func (v *kustomizationValidator) fluxAdmissionVariants(
	ctx context.Context,
) map[string][]fluxAdmissionVariant {
	type application struct {
		cluster string
		values  map[string]string
	}

	applications := map[string][]application{}

	v.visitFluxApplications(
		func(cluster fluxCluster, target string, kustomization *kustomizev1.Kustomization) {
			if isActive(kustomization) {
				applications[target] = append(applications[target], application{
					cluster: relativeTo(v.dirPath, cluster.root),
					values:  fluxAdmissionValues(kustomization, cluster.documents),
				})
			}
		},
	)

	variants := map[string][]fluxAdmissionVariant{}

	for dir, list := range applications {
		if !slices.ContainsFunc(list, func(app application) bool { return len(app.values) > 0 }) {
			continue
		}

		binding := v.plan.bindings[dir]
		if !bytes.Contains(binding.raw, []byte("${")) {
			continue
		}

		for _, app := range list {
			data, attribution, err := v.fluxAdmissionData(ctx, dir, binding, app.values)
			variants[dir] = append(variants[dir], fluxAdmissionVariant{
				cluster: app.cluster, data: data, attribution: attribution, err: err,
			})
		}
	}

	return variants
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
	if v.renderer != nil && v.renderer.validationOptions != nil {
		opts := v.renderer.validationOptions
		schemaOptions = &fluxsubst.SchemaOptions{
			SchemaLocations: opts.SchemaLocations, SchemaLocationsOnly: opts.SchemaLocationsOnly,
			Strict: opts.Strict, CacheDirectory: opts.CacheDirectory,
		}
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
