package workload

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/fluxsubst"
	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	"github.com/fluxcd/pkg/envsubst"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

var (
	// ErrUndefinedFluxVariable is returned when a manifest refers to a variable
	// that no substitution source of its Flux Kustomization defines.
	ErrUndefinedFluxVariable = errors.New("undefined Flux variable")
	// ErrInvalidFluxSubstitution is returned when a manifest holds a ${...} that
	// Flux cannot parse.
	ErrInvalidFluxSubstitution = errors.New("invalid Flux substitution")
)

// fluxDelivery is what one folder delivers: its documents, and the Flux
// Kustomizations among them that apply a bound folder, keyed by that folder.
type fluxDelivery struct {
	documents []map[string]any
	applies   map[string][]*kustomizev1.Kustomization
}

// checkFluxVariables fails for every variable Flux would refuse to substitute.
// Schema checks replace a variable with a placeholder, so they cannot see that
// nothing defines it. A Kustomization's sources are looked up only in what its own
// cluster folder delivers, since another cluster may define other names. When one
// of them is not there, it may define anything: the variables are named in a
// warning, and nothing fails.
func (v *kustomizationValidator) checkFluxVariables(cmd *cobra.Command) error {
	deliveries := v.fluxDeliveries()
	failures := map[string]error{}
	warnings := map[string]struct{}{}

	for root, reached := range fluxRoots(deliveries) {
		var documents []map[string]any
		for _, dir := range reached {
			documents = append(documents, deliveries[dir].documents...)
		}

		for _, dir := range reached {
			for target, kustomizations := range deliveries[dir].applies {
				for _, kustomization := range kustomizations {
					v.checkKustomizationVariables(
						root, target, kustomization, documents, failures, warnings,
					)
				}
			}
		}
	}

	for _, warning := range slices.Sorted(maps.Keys(warnings)) {
		notify.WriteMessage(notify.Message{
			Type:    notify.WarningType,
			Content: "%s",
			Args:    []any{warning},
			Writer:  cmd.ErrOrStderr(),
		})
	}

	errs := make([]error, 0, len(failures))
	for _, message := range slices.Sorted(maps.Keys(failures)) {
		errs = append(errs, failures[message])
	}

	return errors.Join(errs...)
}

// fluxDeliveries reads every folder's output in the form the cluster receives it.
func (v *kustomizationValidator) fluxDeliveries() map[string]fluxDelivery {
	deliveries := map[string]fluxDelivery{}

	for _, dir := range v.checkTargets() {
		data := v.built[dir].data

		binding, bound := v.plan.bindings[dir]
		if bound && binding.composed() {
			data = binding.data
		}

		delivery := fluxDelivery{
			documents: decodeDocuments(data),
			applies:   map[string][]*kustomizev1.Kustomization{},
		}

		for _, doc := range delivery.documents {
			kustomization, isFlux, err := decodeFluxKustomization(doc)
			if err != nil || !isFlux || !fromOwnSource(kustomization) {
				continue
			}

			target, _, err := resolveBindingDir(
				v.dirPath, v.sourceRoots, kustomization, kustomization.Name,
			)
			if err != nil {
				continue
			}

			if _, bound := v.plan.bindings[target]; bound {
				delivery.applies[target] = append(delivery.applies[target], kustomization)
			}
		}

		deliveries[dir] = delivery
	}

	return deliveries
}

// fluxRoots returns the folders where delivery starts, each with every folder it
// reaches through Flux Kustomizations, itself included. A root is reached by no
// folder that it does not reach itself, so a cluster folder that also applies
// itself is still one.
func fluxRoots(deliveries map[string]fluxDelivery) map[string][]string {
	reached := make(map[string][]string, len(deliveries))

	for dir, delivery := range deliveries {
		if len(delivery.applies) > 0 {
			reached[dir] = reachedFolders(deliveries, dir)
		}
	}

	roots := map[string][]string{}

	for dir, folders := range reached {
		root := true

		for other, others := range reached {
			if slices.Contains(others, dir) && !slices.Contains(folders, other) {
				root = false

				break
			}
		}

		if root {
			roots[dir] = folders
		}
	}

	return roots
}

// reachedFolders returns dir and every folder Flux applies because of it.
func reachedFolders(deliveries map[string]fluxDelivery, dir string) []string {
	folders := []string{dir}

	for index := 0; index < len(folders); index++ {
		for target := range deliveries[folders[index]].applies {
			if !slices.Contains(folders, target) {
				folders = append(folders, target)
			}
		}
	}

	return folders
}

// checkKustomizationVariables checks the objects kustomization applies from target
// against the variables it defines, and adds what it finds to failures or, when a
// source is not among documents, to warnings.
func (v *kustomizationValidator) checkKustomizationVariables(
	root string,
	target string,
	kustomization *kustomizev1.Kustomization,
	documents []map[string]any,
	failures map[string]error,
	warnings map[string]struct{},
) {
	if !substitutes(kustomization) {
		return
	}

	defined, missing := fluxVariables(kustomization, documents)
	if len(defined) == 0 && len(missing) == 0 &&
		kustomization.GetSubstituteStrategy() != kustomizev1.SubstituteStrategyAlways {
		// Flux leaves every object alone when no variable is defined.
		return
	}

	owner := fmt.Sprintf(
		"Flux Kustomization %s/%s (from %s)",
		kustomization.Namespace, kustomization.Name, relativeTo(v.dirPath, root),
	)
	unchecked := map[string]struct{}{}

	for _, object := range decodeDocuments(v.plan.bindings[target].raw) {
		undefined, err := undefinedVariables(object, defined)
		if len(missing) > 0 {
			for _, name := range undefined {
				unchecked[name] = struct{}{}
			}

			continue
		}

		for _, failure := range describeRefusals(object, owner, undefined, err) {
			failures[failure.Error()] = failure
		}
	}

	if len(unchecked) > 0 {
		warnings[describeUnchecked(owner, unchecked, missing)] = struct{}{}
	}
}

// substitutes reports whether Flux runs substitution for kustomization at all.
func substitutes(kustomization *kustomizev1.Kustomization) bool {
	return kustomization.Spec.PostBuild != nil && !kustomization.Spec.Suspend
}

// describeUnchecked names the variables that only a missing source can define.
func describeUnchecked(owner string, unchecked map[string]struct{}, missing []string) string {
	return fmt.Sprintf(
		"could not check whether %s defines %s: %s is not in the validated manifests",
		owner,
		strings.Join(slices.Sorted(maps.Keys(unchecked)), ", "),
		strings.Join(missing, ", "),
	)
}

// describeRefusals returns one failure for each undefined variable in object, which
// owner applies, and one for err when Flux cannot parse object's substitutions.
func describeRefusals(object map[string]any, owner string, undefined []string, err error) []error {
	var failures []error

	if err != nil {
		failures = append(failures, fmt.Errorf(
			"%w: %s, applied by %s: %w",
			ErrInvalidFluxSubstitution, describeObject(object), owner, err,
		))
	}

	for _, name := range undefined {
		failures = append(failures, fmt.Errorf(
			"%w: %s refers to ${%s}, which %s does not define; define it, give it a "+
				"default (${%s:-value}), or write $${%s} if it is not meant for Flux",
			ErrUndefinedFluxVariable, describeVariable(object, name), name, owner, name, name,
		))
	}

	return failures
}

// fluxVariables returns the variable names kustomization's postBuild defines, and
// the sources that are not among documents. An optional source counts as missing
// too: the cluster may have it.
func fluxVariables(
	kustomization *kustomizev1.Kustomization,
	documents []map[string]any,
) (map[string]struct{}, []string) {
	defined := map[string]struct{}{}
	for name := range kustomization.Spec.PostBuild.Substitute {
		defined[name] = struct{}{}
	}

	var missing []string

	for _, source := range kustomization.Spec.PostBuild.SubstituteFrom {
		names, found := sourceVariables(source, kustomization.Namespace, documents)
		if !found {
			missing = append(missing, fmt.Sprintf(
				"%s %s/%s", source.Kind, kustomization.Namespace, source.Name,
			))
		}

		for _, name := range names {
			defined[name] = struct{}{}
		}
	}

	return defined, missing
}

// sourceVariables returns the variable names source defines in documents, and
// whether it is there at all. SOPS leaves a Secret's keys readable.
func sourceVariables(
	source kustomizev1.SubstituteReference,
	namespace string,
	documents []map[string]any,
) ([]string, bool) {
	var names []string

	found := false

	for _, document := range documents {
		object := unstructured.Unstructured{Object: document}
		if object.GetAPIVersion() != "v1" || object.GetKind() != source.Kind ||
			object.GetName() != source.Name || object.GetNamespace() != namespace {
			continue
		}

		found = true

		data, _ := document["data"].(map[string]any)
		names = slices.AppendSeq(names, maps.Keys(data))

		if source.Kind == workloadDiffSecretKind {
			stringData, _ := document["stringData"].(map[string]any)
			names = slices.AppendSeq(names, maps.Keys(stringData))
		}
	}

	return names, found
}

// undefinedVariables returns the variables Flux would refuse in object, sorted. It
// runs Flux's own substitution on the object's YAML, as kustomize-controller does
// in its default strict mode, and accepts each refused variable to find the next.
func undefinedVariables(object map[string]any, defined map[string]struct{}) ([]string, error) {
	if fluxsubst.SubstitutionDisabled(object) {
		return nil, nil
	}

	data, err := yaml.Marshal(object)
	if err != nil {
		return nil, fmt.Errorf("encode object: %w", err)
	}

	if !bytes.Contains(data, []byte("${")) {
		return nil, nil
	}

	template, err := envsubst.Parse(string(data))
	if err != nil {
		return nil, fmt.Errorf("parse substitution: %w", err)
	}

	refused := map[string]struct{}{}

	for {
		var last string

		_, err := template.Execute(func(name string) (string, bool) {
			last = name
			_, isDefined := defined[name]
			_, isRefused := refused[name]

			return "", isDefined || isRefused
		})
		if err == nil {
			return slices.Sorted(maps.Keys(refused)), nil
		}

		// Flux refuses a variable right after looking it up, so the last name is it.
		if _, again := refused[last]; again || last == "" {
			return nil, fmt.Errorf("substitute variables: %w", err)
		}

		refused[last] = struct{}{}
	}
}

// describeVariable names object and the field that refers to the variable name.
func describeVariable(object map[string]any, name string) string {
	field := variableField(object, name, "")
	if field == "" {
		return describeObject(object)
	}

	return describeObject(object) + " " + field
}

// describeObject names object by its kind, namespace and name.
func describeObject(object map[string]any) string {
	described := unstructured.Unstructured{Object: object}

	name := described.GetName()
	if namespace := described.GetNamespace(); namespace != "" {
		name = namespace + "/" + name
	}

	return described.GetKind() + " " + name
}

// variableField returns the path of the first field below value whose text Flux
// would refuse because of the variable name, or "" when there is none.
func variableField(value any, name string, path string) string {
	switch node := value.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(node)) {
			field := variableField(node[key], name, strings.TrimPrefix(path+"."+key, "."))
			if field != "" {
				return field
			}
		}
	case []any:
		for index, item := range node {
			field := variableField(item, name, path+"["+strconv.Itoa(index)+"]")
			if field != "" {
				return field
			}
		}
	case string:
		template, err := envsubst.Parse(node)
		if err != nil {
			return ""
		}

		_, err = template.Execute(func(variable string) (string, bool) {
			return "", variable != name
		})
		if err != nil {
			return path
		}
	}

	return ""
}

// relativeTo returns path relative to root, or path itself when it is not below it.
func relativeTo(root, path string) string {
	relative, err := filepath.Rel(root, path)
	if err != nil {
		return path
	}

	return filepath.ToSlash(relative)
}
