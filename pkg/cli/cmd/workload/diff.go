package workload

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"reflect"
	"slices"

	"github.com/devantler-tech/ksail/v7/pkg/cli/experimental"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"github.com/spf13/cobra"
	yamlv3 "gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubediff "k8s.io/apimachinery/pkg/util/diff"
	kubeyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

const (
	workloadDiffSecretKind = "Secret"
	workloadDiffSecretList = "SecretList"
	workloadDiffInputCount = 2
	workloadDiffExitCode   = 2
)

var (
	errDiffRead              = errors.New("could not read manifest stream")
	errDiffInvalidManifest   = errors.New("invalid manifest syntax or duplicate mapping key")
	errDiffYAMLSeparator     = errors.New("separate YAML documents with ---")
	errDiffInvalidObject     = errors.New("expected a Kubernetes object")
	errDiffInvalidList       = errors.New("manifest list requires an items array")
	errDiffDuplicateIdentity = errors.New("duplicate resource identity in the same manifest input")
	errDiffInvalidIdentity   = errors.New("resource requires apiVersion, kind and metadata.name")
	errDiffInvalidNamespace  = errors.New("resource namespace must be a string")
)

type workloadDiffIdentity struct {
	group     string
	kind      string
	namespace string
	name      string
}

type workloadDiffObjects map[workloadDiffIdentity]map[string]any

type workloadDiffChangesError int

func (n workloadDiffChangesError) Error() string {
	return fmt.Sprintf("%d workload resource(s) changed", n)
}

func (workloadDiffChangesError) KSailExitCode() int { return workloadDiffExitCode }

func newWorkloadDiffCmd() *cobra.Command {
	var exitCode bool

	cmd := &cobra.Command{
		Use:   "diff BEFORE AFTER",
		Short: "Compare rendered Kubernetes manifests",
		Long: "Compare two local YAML or JSON manifest files by Kubernetes resource identity. " +
			"The command reads files and works offline.",
		Example:      "ksail --experimental workload diff before.yaml after.yaml",
		Args:         cobra.ExactArgs(workloadDiffInputCount),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			before, err := readWorkloadDiffObjects(args[0])
			if err != nil {
				return err
			}

			after, err := readWorkloadDiffObjects(args[1])
			if err != nil {
				return err
			}

			changes, err := writeWorkloadDiff(cmd.OutOrStdout(), before, after)
			if err == nil && exitCode && changes > 0 {
				return workloadDiffChangesError(changes)
			}

			return err
		},
	}
	cmd.Flags().BoolVar(&exitCode, "exit-code", false, "Return exit code 2 when resources differ")

	return experimental.Guard(cmd)
}

func readWorkloadDiffObjects(path string) (workloadDiffObjects, error) {
	canonicalPath, err := fsutil.EvalCanonicalPath(path)
	if err != nil {
		return nil, fmt.Errorf("canonicalize manifest input: %w", err)
	}

	//nolint:gosec // EvalCanonicalPath has resolved the explicit input above.
	file, err := os.Open(canonicalPath)
	if err != nil {
		return nil, fmt.Errorf("open manifest input: %w", err)
	}
	defer func() { _ = file.Close() }()

	objects := make(workloadDiffObjects)

	reader := kubeyaml.NewYAMLReader(bufio.NewReader(file))
	for document := 1; ; document++ {
		data, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return objects, nil
		}

		if err != nil {
			return nil, fmt.Errorf("%q, document %d: %w", path, document, errDiffRead)
		}

		err = decodeWorkloadDiffDocument(data, objects)
		if err != nil {
			return nil, fmt.Errorf("%q, document %d: %w", path, document, err)
		}
	}
}

func decodeWorkloadDiffDocument(data []byte, objects workloadDiffObjects) error {
	// A YAML document boundary does not split consecutive JSON objects.
	// Probe the first value, then validate each raw JSON value with the same
	// duplicate-key checks used for YAML.
	jsonData := bytes.TrimPrefix(bytes.TrimSpace(data), []byte("\uFEFF"))
	decoder := json.NewDecoder(bytes.NewReader(jsonData))

	var raw json.RawMessage

	err := decoder.Decode(&raw)
	if err != nil {
		return decodeWorkloadDiffYAMLDocument(data, objects)
	}

	// A flow-style YAML object can also start with valid JSON. Let the
	// YAML decoder validate its comment or explicit document end marker.
	remainder := bytes.TrimSpace(jsonData[decoder.InputOffset():])
	if bytes.HasPrefix(remainder, []byte("#")) || bytes.HasPrefix(remainder, []byte("...")) {
		return decodeWorkloadDiffYAMLDocument(data, objects)
	}

	for {
		err = decodeWorkloadDiffObject(raw, objects)
		if err != nil {
			return err
		}

		err = decoder.Decode(&raw)
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return errDiffInvalidManifest
		}
	}
}

func decodeWorkloadDiffYAMLDocument(data []byte, objects workloadDiffObjects) error {
	// YAMLToJSONStrict validates the first value, but an explicit document
	// end marker can leave a second value in the same YAMLReader segment.
	decoder := yamlv3.NewDecoder(bytes.NewReader(data))

	var document yamlv3.Node

	err := decoder.Decode(&document)
	if errors.Is(err, io.EOF) {
		return nil
	}

	if err != nil {
		return errDiffInvalidManifest
	}

	err = decoder.Decode(&document)
	if !errors.Is(err, io.EOF) {
		return errDiffYAMLSeparator
	}

	return decodeWorkloadDiffObject(data, objects)
}

func decodeWorkloadDiffObject(data []byte, objects workloadDiffObjects) error {
	encoded, err := yaml.YAMLToJSONStrict(data)
	if err != nil {
		// Parser errors can include the source text of a malformed Secret.
		return errDiffInvalidManifest
	}

	var object map[string]any

	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()

	err = decoder.Decode(&object)
	if err != nil {
		return errDiffInvalidObject
	}

	if object == nil {
		return nil
	}

	return indexWorkloadDiffObject(object, objects)
}

func indexWorkloadDiffObject(object map[string]any, objects workloadDiffObjects) error {
	if object["apiVersion"] == "v1" {
		switch object["kind"] {
		case "List":
			return indexWorkloadDiffList(object, objects, false)
		case workloadDiffSecretList:
			return indexWorkloadDiffList(object, objects, true)
		}
	}

	identity, err := workloadObjectIdentity(object)
	if err != nil {
		return err
	}

	if _, found := objects[identity]; found {
		return errDiffDuplicateIdentity
	}

	objects[identity] = object

	return nil
}

func indexWorkloadDiffList(
	object map[string]any,
	objects workloadDiffObjects,
	secretList bool,
) error {
	items, ok := object["items"].([]any)
	if !ok {
		return errDiffInvalidList
	}

	for index, entry := range items {
		item, ok := entry.(map[string]any)
		if !ok {
			return fmt.Errorf("list item %d: %w", index+1, errDiffInvalidObject)
		}

		// SecretList carries the type of its items, even if they omit TypeMeta.
		if secretList {
			item["apiVersion"] = "v1"
			item["kind"] = workloadDiffSecretKind
		}

		err := indexWorkloadDiffObject(item, objects)
		if err != nil {
			return fmt.Errorf("list item %d: %w", index+1, err)
		}
	}

	return nil
}

func workloadObjectIdentity(object map[string]any) (workloadDiffIdentity, error) {
	apiVersion, _ := object["apiVersion"].(string)
	kind, _ := object["kind"].(string)
	metadata, _ := object["metadata"].(map[string]any)
	name, _ := metadata["name"].(string)

	version, err := schema.ParseGroupVersion(apiVersion)
	if err != nil || version.Version == "" || kind == "" || name == "" {
		return workloadDiffIdentity{}, errDiffInvalidIdentity
	}

	namespace, ok := metadata["namespace"].(string)
	if metadata["namespace"] != nil && !ok {
		return workloadDiffIdentity{}, errDiffInvalidNamespace
	}

	return workloadDiffIdentity{
		group:     version.Group,
		kind:      kind,
		namespace: namespace,
		name:      name,
	}, nil
}

func writeWorkloadDiff(writer io.Writer, before, after workloadDiffObjects) (int, error) {
	identities := make(map[workloadDiffIdentity]struct{}, len(before)+len(after))
	for identity := range before {
		identities[identity] = struct{}{}
	}

	for identity := range after {
		identities[identity] = struct{}{}
	}

	ordered := slices.SortedFunc(maps.Keys(identities), func(a, b workloadDiffIdentity) int {
		return cmp.Or(cmp.Compare(a.kind, b.kind), cmp.Compare(a.namespace, b.namespace),
			cmp.Compare(a.name, b.name), cmp.Compare(a.group, b.group))
	})

	changes := 0

	for _, identity := range ordered {
		old, newObject := before[identity], after[identity]
		if reflect.DeepEqual(old, newObject) {
			continue
		}

		err := writeWorkloadResourceDiff(writer, identity, old, newObject)
		if err != nil {
			return changes, err
		}

		changes++
	}

	return changes, nil
}

func writeWorkloadResourceDiff(
	writer io.Writer,
	identity workloadDiffIdentity,
	before, after map[string]any,
) error {
	action := "modified"
	if before == nil {
		action = "added"
	} else if after == nil {
		action = "removed"
	}

	namespace := identity.namespace
	if namespace == "" {
		namespace = "<unset>"
	}

	group := ""
	if identity.group != "" {
		group = " [" + identity.group + "]"
	}

	delta := "Secret contents redacted.\n"
	if identity.kind != workloadDiffSecretKind {
		delta = kubediff.Diff(
			redactEmbeddedWorkloadSecrets(before),
			redactEmbeddedWorkloadSecrets(after),
		)
		if delta == "" {
			delta = "Embedded Secret changes redacted.\n"
		}
	}

	_, err := fmt.Fprintf(
		writer,
		"## %s %s/%s%s (%s)\n\n%s\n",
		identity.kind,
		namespace,
		identity.name,
		group,
		action,
		delta,
	)
	if err != nil {
		return fmt.Errorf("write manifest diff: %w", err)
	}

	return nil
}

func redactEmbeddedWorkloadSecrets(value any) any {
	switch value := value.(type) {
	case map[string]any:
		if value == nil {
			return nil
		}

		kind := value["kind"]
		if kind == workloadDiffSecretList ||
			(kind == workloadDiffSecretKind && !isWorkloadSecretReference(value)) {
			return map[string]any{"kind": kind, "redacted": true}
		}

		redacted := make(map[string]any, len(value))
		for key, child := range value {
			redacted[key] = redactEmbeddedWorkloadSecrets(child)
		}

		return redacted
	case []any:
		redacted := make([]any, len(value))
		for i, entry := range value {
			redacted[i] = redactEmbeddedWorkloadSecrets(entry)
		}

		return redacted
	default:
		return value
	}
}

// A Secret reference names an existing object and carries only reference fields.
// In particular, Gateway TLS certificate references must stay visible in a diff.
func isWorkloadSecretReference(object map[string]any) bool {
	name, ok := object["name"].(string)
	if !ok || name == "" {
		return false
	}

	for key, field := range object {
		switch key {
		case "apiVersion",
			"group",
			"kind",
			"name",
			"namespace",
			"uid",
			"resourceVersion",
			"fieldPath":
			if _, stringField := field.(string); !stringField {
				return false
			}
		default:
			return false
		}
	}

	return true
}
