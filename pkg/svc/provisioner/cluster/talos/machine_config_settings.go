package talosprovisioner

import (
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"

	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/container"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"gopkg.in/yaml.v3"
)

type machineConfigDocumentID struct {
	apiVersion string
	kind       string
	name       string
}

// machineConfigChangedSettings reports paths only, using the same redaction
// and canonical encoding as the textual diff. Lists are treated as settings.
func machineConfigChangedSettings(
	running, desired talosconfig.Provider,
) ([]string, error) {
	before, err := redactedMachineDocuments(running)
	if err != nil {
		return nil, err
	}

	after, err := redactedMachineDocuments(desired)
	if err != nil {
		return nil, err
	}

	var paths []string
	for document, settings := range before {
		paths = appendChangedMachineSettings(paths, document.path(), settings, after[document])
	}

	for document, settings := range after {
		if _, exists := before[document]; !exists {
			paths = appendChangedMachineSettings(paths, document.path(), nil, settings)
		}
	}

	if changedRegistrySecrets(running, desired) != "" {
		paths = append(paths, "machine.registries.config")
	}

	slices.Sort(paths)

	return slices.Compact(paths), nil
}

func (id machineConfigDocumentID) path() string {
	if id.apiVersion == "" || id.kind == "" || id.kind == "v1alpha1" {
		return ""
	}

	path := appendMachineSettingPath("", id.kind)
	if id.name != "" {
		path += "[" + strconv.Quote(id.name) + "]"
	}

	return path
}

func redactedMachineDocuments(
	provider talosconfig.Provider,
) (map[machineConfigDocumentID]map[string]any, error) {
	documents := provider.RedactSecrets(redactedSecretPlaceholder).Documents()
	result := make(map[machineConfigDocumentID]map[string]any, len(documents))

	for _, document := range documents {
		documentID := machineConfigDocumentID{
			apiVersion: document.APIVersion(),
			kind:       document.Kind(),
		}
		if named, ok := document.(configdoc.NamedDocument); ok {
			documentID.name = named.Name()
		}

		config, err := container.New(document)
		if err != nil {
			return nil, fmt.Errorf("read redacted machine config document: %w", err)
		}

		encoded, err := config.EncodeBytes(encoder.WithComments(encoder.CommentsDisabled))
		if err != nil {
			return nil, fmt.Errorf("encode redacted machine config document: %w", err)
		}

		var settings map[string]any

		err = yaml.Unmarshal(encoded, &settings)
		if err != nil {
			return nil, fmt.Errorf("read redacted machine config settings: %w", err)
		}

		result[documentID] = settings
	}

	return result, nil
}

func appendChangedMachineSettings(
	paths []string, parent string, before, after map[string]any,
) []string {
	keys := slices.AppendSeq(slices.Collect(maps.Keys(before)), maps.Keys(after))
	slices.Sort(keys)

	for _, key := range slices.Compact(keys) {
		oldValue, existed := before[key]

		newValue, exists := after[key]
		if existed == exists && reflect.DeepEqual(oldValue, newValue) {
			continue
		}

		path := appendMachineSettingPath(parent, key)
		oldSettings, oldMap := oldValue.(map[string]any)

		newSettings, newMap := newValue.(map[string]any)
		if (oldMap || !existed) && (newMap || !exists) && len(oldSettings)+len(newSettings) > 0 {
			paths = appendChangedMachineSettings(paths, path, oldSettings, newSettings)

			continue
		}

		paths = append(paths, path)
	}

	return paths
}

var plainMachineSetting = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func appendMachineSettingPath(parent, key string) string {
	if !plainMachineSetting.MatchString(key) {
		return parent + "[" + strconv.Quote(key) + "]"
	}

	if parent == "" {
		return key
	}

	return parent + "." + key
}
