package workload

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Masterminds/semver/v3"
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

const (
	// fluxSSAAnnotation tells Flux how to apply an object that others change too.
	fluxSSAAnnotation = "kustomize.toolkit.fluxcd.io/ssa"
	// fluxReconcileAnnotation set to disabled makes Flux leave an object alone.
	fluxReconcileAnnotation = "kustomize.toolkit.fluxcd.io/reconcile"
	// lenientSubstitutionGate turns off strict substitution in kustomize-controller.
	lenientSubstitutionGate = "StrictPostBuildSubstitutions=false"
	fluxMajor               = 2
	// firstStrictFluxMinor is the first minor of Flux 2 with kustomize-controller 1.9, which
	// refuses an undefined variable. Older ones replace it with nothing.
	firstStrictFluxMinor = 9
	// lastProbedFluxNumber is a minor and patch number that Flux 2 is far from.
	lastProbedFluxNumber = 99
)

// fluxCluster is everything one cluster folder delivers.
type fluxCluster struct {
	root      string
	documents []map[string]any
	// lenient is set when this cluster's Flux applies undefined variables.
	lenient bool
}

// fluxDelivery is what one folder delivers: its documents, and the Flux
// Kustomizations among them that apply a bound folder, keyed by that folder.
type fluxDelivery struct {
	documents []map[string]any
	applies   map[string][]*kustomizev1.Kustomization
}

// variableFindings are the variables Flux would refuse and those that could not be
// checked, keyed by message, since several clusters can apply the same folder.
type variableFindings struct {
	failures map[string]error
	warnings map[string]struct{}
}

func (f *variableFindings) fail(failures ...error) {
	for _, failure := range failures {
		f.failures[failure.Error()] = failure
	}
}

func (f *variableFindings) warn(warning string) {
	f.warnings[warning] = struct{}{}
}

// refuse adds undefined variables: as failures, or as warnings when the cluster's
// Flux is lenient and applies them anyway.
func (f *variableFindings) refuse(lenient bool, undefined []error) {
	if !lenient {
		f.fail(undefined...)

		return
	}

	for _, failure := range undefined {
		f.warn(failure.Error() + "; this cluster's Flux version replaces it with nothing")
	}
}

// invalid adds syntax Flux cannot parse: as a failure once Flux substitutes at all,
// which without a defined variable depends on the missing sources.
func (f *variableFindings) invalid(failure error, substitutes bool, missing []string) {
	if substitutes {
		f.fail(failure)

		return
	}

	f.warn(fmt.Sprintf(
		"%v; this fails as soon as %s defines a variable", failure, strings.Join(missing, ", "),
	))
}

// lenientFlux reports whether the Flux that documents or, without a FluxInstance
// among them, ksail.yaml asks for applies undefined variables: it is an older one,
// or its strict substitution is switched off.
func lenientFlux(documents []map[string]any, pinned string) bool {
	version := pinned

	for _, document := range documents {
		object := unstructured.Unstructured{Object: document}
		if object.GetKind() != "FluxInstance" ||
			!strings.HasPrefix(object.GetAPIVersion(), "fluxcd.controlplane.io/") {
			continue
		}

		if disablesStrictSubstitution(document) {
			return true
		}

		declared, _, _ := unstructured.NestedString(document, "spec", "distribution", "version")
		if declared != "" {
			version = declared
		}
	}

	return allowsOnlyLenientFlux(version)
}

// allowsOnlyLenientFlux reports whether version, a pin or a range, allows Flux 2.0 to 2.8 and nothing
// newer. Flux Operator installs the newest version that a range allows. The library cannot compare
// two ranges, so this tries the versions.
func allowsOnlyLenientFlux(version string) bool {
	allowed, err := semver.NewConstraint(version)
	if err != nil {
		return false
	}

	allowsAny := func(major, firstMinor, lastMinor uint64) bool {
		for minor := firstMinor; minor <= lastMinor; minor++ {
			for patch := range uint64(lastProbedFluxNumber + 1) {
				if allowed.Check(semver.New(major, minor, patch, "", "")) {
					return true
				}
			}
		}

		return false
	}

	return allowsAny(fluxMajor, 0, firstStrictFluxMinor-1) &&
		!allowsAny(fluxMajor, firstStrictFluxMinor, lastProbedFluxNumber) &&
		!allowsAny(fluxMajor+1, 0, 0)
}

// disablesStrictSubstitution reports whether a patch in instance, a FluxInstance,
// switches strict substitution off in kustomize-controller.
func disablesStrictSubstitution(instance map[string]any) bool {
	value, _, _ := unstructured.NestedFieldNoCopy(instance, "spec", "kustomize", "patches")
	patches, _ := value.([]any)

	return slices.ContainsFunc(patches, func(patch any) bool {
		entry, _ := patch.(map[string]any)
		text, _ := entry["patch"].(string)

		var content any

		err := yaml.Unmarshal([]byte(text), &content)
		if err != nil {
			return false
		}

		// Kustomize matches a target's name as a regular expression; a patch without
		// a target names its object itself.
		name, _, _ := unstructured.NestedString(entry, "target", "name")
		if name == "" {
			object, _ := content.(map[string]any)
			name, _, _ = unstructured.NestedString(object, "metadata", "name")
		}

		if name != "" {
			matches, err := regexp.MatchString("^(?:"+name+")$", "kustomize-controller")
			if err != nil || !matches {
				return false
			}
		}

		// Encoding the parsed patch leaves its comments out.
		data, err := yaml.Marshal(content)

		return err == nil && bytes.Contains(data, []byte(lenientSubstitutionGate))
	})
}

// checkFluxVariables fails for every variable Flux would refuse to substitute.
// Schema checks replace a variable with a placeholder, so they cannot see that
// nothing defines it. A Kustomization's sources are looked up only in what its own
// cluster folder delivers, since another cluster may define other names. When one
// of them is not there, it may define anything: the variables are named in a
// warning, and nothing fails. Folders bindingErr keeps from being bound are not
// checked, which is a warning unless the Kyverno pass already reports it.
func (v *kustomizationValidator) checkFluxVariables(cmd *cobra.Command, bindingErr error) error {
	findings := variableFindings{failures: map[string]error{}, warnings: map[string]struct{}{}}

	if bindingErr != nil && !v.kyverno {
		findings.warn(fmt.Sprintf("could not check every Flux variable: %v", bindingErr))
	}

	v.visitFluxApplications(
		func(cluster fluxCluster, target string, kustomization *kustomizev1.Kustomization) {
			v.checkKustomizationVariables(cluster, target, kustomization, &findings)
		},
	)

	writeFluxWarnings(cmd, findings.warnings)

	errs := make([]error, 0, len(findings.failures))
	for _, message := range slices.Sorted(maps.Keys(findings.failures)) {
		errs = append(errs, findings.failures[message])
	}

	return errors.Join(errs...)
}

// visitFluxApplications visits the applying Kustomizations with the documents
// delivered by their own cluster, which supply its substitution sources.
func (v *kustomizationValidator) visitFluxApplications(
	visit func(fluxCluster, string, *kustomizev1.Kustomization),
) {
	deliveries := v.fluxDeliveries()

	roots := fluxRoots(deliveries)
	for _, root := range slices.Sorted(maps.Keys(roots)) {
		reached := roots[root]

		cluster := fluxCluster{root: root}
		for _, dir := range reached {
			cluster.documents = append(cluster.documents, deliveries[dir].documents...)
		}

		cluster.lenient = lenientFlux(cluster.documents, v.fluxVersion)

		for _, dir := range reached {
			for target, kustomizations := range deliveries[dir].applies {
				for _, kustomization := range kustomizations {
					visit(cluster, target, kustomization)
				}
			}
		}
	}
}

// writeFluxWarnings prints warnings in a fixed order.
func writeFluxWarnings(cmd *cobra.Command, warnings map[string]struct{}) {
	for _, warning := range slices.Sorted(maps.Keys(warnings)) {
		notify.WriteMessage(notify.Message{
			Type:    notify.WarningType,
			Content: "%s",
			Args:    []any{warning},
			Writer:  cmd.ErrOrStderr(),
		})
	}
}

// fluxDeliveries reads the output of every folder that reaches the cluster, in the
// form the cluster receives it. A base that only other folders include is not one:
// what an overlay adds to it is missing there. Nor is one whose binding failed: every
// cluster applies it in a form of its own.
func (v *kustomizationValidator) fluxDeliveries() map[string]fluxDelivery {
	deliveries := map[string]fluxDelivery{}

	for _, dir := range v.checkTargets() {
		if !v.plan.target(dir) {
			continue
		}

		data := v.built[dir].data

		binding, bound := v.plan.bindings[dir]
		if bound && binding.composed() {
			data = binding.data
		}

		documents := decodeDocuments(data)
		deliveries[dir] = fluxDelivery{documents: documents, applies: v.fluxApplies(documents)}
	}

	return deliveries
}

// fluxApplies returns the Flux Kustomizations among documents that apply a bound
// folder, keyed by that folder.
func (v *kustomizationValidator) fluxApplies(
	documents []map[string]any,
) map[string][]*kustomizev1.Kustomization {
	applies := map[string][]*kustomizev1.Kustomization{}

	for _, doc := range documents {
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
			applies[target] = append(applies[target], kustomization)
		}
	}

	return applies
}

// fluxRoots returns the folders where delivery starts, each with every folder it
// delivers through Flux Kustomizations, itself included. A root is reached by no
// folder that it does not reach itself, so a cluster folder that also applies
// itself is still one. A suspended Kustomization delivers nothing, but what only it
// applies does not become a root either.
func fluxRoots(deliveries map[string]fluxDelivery) map[string][]string {
	reached := make(map[string][]string, len(deliveries))

	for dir, delivery := range deliveries {
		if len(delivery.applies) > 0 {
			reached[dir] = reachedFolders(deliveries, dir, true)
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
			roots[dir] = reachedFolders(deliveries, dir, false)
		}
	}

	return roots
}

// reachedFolders returns dir and every folder Flux applies because of it, following
// suspended Kustomizations only when suspended is set.
func reachedFolders(deliveries map[string]fluxDelivery, dir string, suspended bool) []string {
	folders := []string{dir}

	for index := 0; index < len(folders); index++ {
		applies := deliveries[folders[index]].applies
		for _, target := range slices.Sorted(maps.Keys(applies)) {
			kustomizations := applies[target]

			applied := suspended || slices.ContainsFunc(kustomizations, isActive)
			if applied && !slices.Contains(folders, target) {
				folders = append(folders, target)
			}
		}
	}

	return folders
}

func isActive(kustomization *kustomizev1.Kustomization) bool {
	return !kustomization.Spec.Suspend
}

// checkKustomizationVariables checks the objects kustomization applies from target
// against the variables it defines, and adds what it finds to findings.
func (v *kustomizationValidator) checkKustomizationVariables(
	cluster fluxCluster,
	target string,
	kustomization *kustomizev1.Kustomization,
	findings *variableFindings,
) {
	if kustomization.Spec.PostBuild == nil || !isActive(kustomization) {
		return
	}

	defined, missing := fluxVariables(kustomization, cluster.documents)

	// Flux leaves every object alone when no variable is defined.
	substitutes := len(defined) > 0 ||
		kustomization.GetSubstituteStrategy() == kustomizev1.SubstituteStrategyAlways
	if !substitutes && len(missing) == 0 {
		return
	}

	owner := fmt.Sprintf(
		"Flux Kustomization %s/%s (from %s)",
		kustomization.Namespace, kustomization.Name, relativeTo(v.dirPath, cluster.root),
	)
	unchecked := map[string]struct{}{}

	for _, object := range decodeDocuments(v.plan.bindings[target].raw) {
		undefined, err := undefinedVariables(object, defined)
		if err != nil {
			findings.invalid(describeInvalid(object, owner, err), substitutes, missing)
		}

		if len(missing) == 0 {
			findings.refuse(cluster.lenient, describeUndefined(object, owner, undefined))
		} else {
			maps.Copy(unchecked, nameSet(undefined))
		}
	}

	if len(unchecked) > 0 {
		findings.warn(describeUnchecked(owner, unchecked, missing))
	}
}

func nameSet(names []string) map[string]struct{} {
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		set[name] = struct{}{}
	}

	return set
}

// describeUnchecked names the variables that only a missing source can define.
func describeUnchecked(owner string, unchecked map[string]struct{}, missing []string) string {
	return fmt.Sprintf(
		"could not check whether %s defines %s: the validated manifests do not hold all of %s",
		owner,
		strings.Join(slices.Sorted(maps.Keys(unchecked)), ", "),
		strings.Join(missing, ", "),
	)
}

// describeInvalid reports that Flux cannot parse the substitutions of object, which
// owner applies.
func describeInvalid(object map[string]any, owner string, err error) error {
	return fmt.Errorf(
		"%w: %s, applied by %s: %w",
		ErrInvalidFluxSubstitution, describeObject(object), owner, err,
	)
}

// describeUndefined returns one failure for each undefined variable in object, which
// owner applies.
func describeUndefined(object map[string]any, owner string, undefined []string) []error {
	failures := make([]error, 0, len(undefined))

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
// the sources that documents do not hold completely. An optional source counts as
// missing too: the cluster may have it.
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
// whether they are all of them. A copy Flux merges into the cluster's adds its keys
// but may not be all; one Flux may never apply says nothing. SOPS leaves a Secret's
// keys readable.
func sourceVariables(
	source kustomizev1.SubstituteReference,
	namespace string,
	documents []map[string]any,
) ([]string, bool) {
	var names []string

	found, partial := false, false

	for _, document := range documents {
		object := unstructured.Unstructured{Object: document}
		if !matchesSubstitutionSource(&object, source.Kind, namespace, source.Name) {
			continue
		}

		applied, merged := howFluxApplies(object.GetAnnotations())
		partial = partial || merged || !applied

		if !applied {
			continue
		}

		found = true

		names = append(names, dataKeys(document, source.Kind)...)
	}

	return names, found && !partial
}

func matchesSubstitutionSource(
	object *unstructured.Unstructured,
	kind, namespace, name string,
) bool {
	return object.GetAPIVersion() == "v1" && object.GetKind() == kind &&
		object.GetName() == name && object.GetNamespace() == namespace
}

// howFluxApplies reports whether Flux certainly applies an object with annotations,
// and whether it merges the object into the cluster's copy.
func howFluxApplies(annotations map[string]string) (bool, bool) {
	if annotations[fluxReconcileAnnotation] == "disabled" {
		return false, false
	}

	switch strings.ToLower(annotations[fluxSSAAnnotation]) {
	case "ignore", "ifnotpresent":
		return false, false
	case "merge":
		return true, true
	default:
		return true, false
	}
}

// dataKeys returns the keys a ConfigMap or Secret holds.
func dataKeys(document map[string]any, kind string) []string {
	data, _ := document["data"].(map[string]any)
	keys := slices.Collect(maps.Keys(data))

	if kind == workloadDiffSecretKind {
		stringData, _ := document["stringData"].(map[string]any)
		keys = slices.AppendSeq(keys, maps.Keys(stringData))
	}

	return keys
}

// undefinedVariables returns the variables Flux would refuse in object, sorted. It
// runs Flux's own substitution on the object's YAML, as kustomize-controller does
// in strict mode (the default since 1.9), and accepts each refused variable to find
// the next.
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
