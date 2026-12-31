package v1alpha1

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
)

type legacyChoice struct {
	oldKey, key string
	on, off     string
}

var (
	errChoiceConflict = errors.New("cannot set both legacy and boolean keys")
	errChoiceValue    = errors.New("unsupported legacy choice")
)

// MigrateBinaryChoices translates old config keys on the three specific objects
// that used named alternatives. Scope by destination so unrelated provider and
// protocol keys, including those in arbitrary values maps, are left alone.
func MigrateBinaryChoices(target reflect.Type, fields map[string]any) (map[string]any, error) {
	var choice legacyChoice

	switch target {
	case reflect.TypeFor[PortMapping]():
		choice = legacyChoice{"protocol", "udp", "UDP", "TCP"}
	case reflect.TypeFor[OptionsHetzner]():
		choice = legacyChoice{"placementGroupStrategy", "spreadPlacementGroups", "Spread", "None"}
	case reflect.TypeFor[FluxVerifySpec]():
		choice = legacyChoice{"provider", "useNotation", "notation", "cosign"}
	default:
		return fields, nil
	}

	return choice.migrate(fields)
}

func (c legacyChoice) migrate(fields map[string]any) (map[string]any, error) {
	var oldKey string
	var hasNew bool

	for key := range fields {
		if strings.EqualFold(key, c.oldKey) {
			oldKey = key
		}

		if strings.EqualFold(key, c.key) {
			hasNew = true
		}
	}

	if oldKey == "" {
		return fields, nil
	}

	if hasNew {
		return nil, fmt.Errorf("%w: %s and %s", errChoiceConflict, c.oldKey, c.key)
	}

	output := maps.Clone(fields)
	delete(output, oldKey)

	value, ok := fields[oldKey].(string)
	value = strings.TrimSpace(value)

	switch {
	case !ok && fields[oldKey] != nil:
		return nil, fmt.Errorf("%w for %s", errChoiceValue, c.oldKey)
	case value == "":
		// An empty verifier means no verification, distinct from cosign (false).
	case strings.EqualFold(value, c.on):
		output[c.key] = true
	case strings.EqualFold(value, c.off):
		output[c.key] = false
	default:
		return nil, fmt.Errorf("%w for %s: %q", errChoiceValue, c.oldKey, value)
	}

	return output, nil
}

// decodeChoice reads pre-migration REST and persisted state as well as current
// JSON. UseNumber preserves numeric precision while translating keys.
func decodeChoice(data []byte, target reflect.Type, dst any) error {
	var fields map[string]any

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()

	if err := decoder.Decode(&fields); err != nil {
		return fmt.Errorf("decode %s: %w", target, err)
	}

	fields, err := MigrateBinaryChoices(target, fields)
	if err != nil {
		return err
	}

	data, err = json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("translate %s: %w", target, err)
	}

	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("decode %s: %w", target, err)
	}

	return nil
}

// UnmarshalJSON reads the former protocol field in saved port mappings.
func (m *PortMapping) UnmarshalJSON(data []byte) error {
	type plain PortMapping

	return decodeChoice(data, reflect.TypeFor[PortMapping](), (*plain)(m))
}

// UnmarshalJSON reads placementGroupStrategy in older configs.
func (o *OptionsHetzner) UnmarshalJSON(data []byte) error {
	type plain OptionsHetzner

	return decodeChoice(data, reflect.TypeFor[OptionsHetzner](), (*plain)(o))
}

// UnmarshalJSON preserves signature verification for saved Flux configurations.
func (v *FluxVerifySpec) UnmarshalJSON(data []byte) error {
	type plain FluxVerifySpec

	return decodeChoice(data, reflect.TypeFor[FluxVerifySpec](), (*plain)(v))
}
