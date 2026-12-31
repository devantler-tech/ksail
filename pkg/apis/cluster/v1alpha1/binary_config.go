package v1alpha1

import (
	"errors"
	"reflect"
	"strconv"
)

// IsBinaryToggle reports whether a config type represents a boolean.
// Binary toggles keep their typed CLI and provisioning values internally. Only
// Enabled/Disabled switches use booleans in config and state. Named choices
// such as TCP/UDP and toggles with a Default option remain enums.
func IsBinaryToggle(t reflect.Type) bool {
	switch t {
	case reflect.TypeFor[CertManager](),
		reflect.TypeFor[ImageVerification](),
		reflect.TypeFor[IngressFirewall](),
		reflect.TypeFor[NodeAutoscaling](),
		reflect.TypeFor[PodAutoscalerHorizontal](),
		reflect.TypeFor[PodAutoscalerVertical](),
		reflect.TypeFor[NodeAutoscalerEnabled]():
		return true
	default:
		return false
	}
}

var errInvalidBinaryToggle = errors.New("invalid binary toggle")

// An omitted field has no value. Reject invalid internal strings on write so
// a bad value cannot silently turn off verification or the firewall.
func marshalBinaryToggle(value string) ([]byte, error) {
	switch value {
	case "":
		return []byte("null"), nil
	case ToggleEnabled, ToggleDisabled:
		return strconv.AppendBool(nil, value == ToggleEnabled), nil
	default:
		return nil, errInvalidBinaryToggle
	}
}

// MarshalJSON writes CertManager as a boolean.
func (v CertManager) MarshalJSON() ([]byte, error) {
	return marshalBinaryToggle(string(v))
}

// UnmarshalJSON also accepts existing Enabled/Disabled configurations.
func (v *CertManager) UnmarshalJSON(data []byte) error {
	return unmarshalToggleEnumJSON(v, data, ValidCertManagers(), ErrInvalidCertManager)
}

// MarshalJSON writes ImageVerification as a boolean.
func (v ImageVerification) MarshalJSON() ([]byte, error) {
	return marshalBinaryToggle(string(v))
}

// UnmarshalJSON also accepts existing Enabled/Disabled configurations.
func (v *ImageVerification) UnmarshalJSON(data []byte) error {
	return unmarshalToggleEnumJSON(v, data, ValidImageVerifications(), ErrInvalidImageVerification)
}

// MarshalJSON writes IngressFirewall as a boolean.
func (v IngressFirewall) MarshalJSON() ([]byte, error) {
	return marshalBinaryToggle(string(v))
}

// UnmarshalJSON also accepts existing Enabled/Disabled configurations.
func (v *IngressFirewall) UnmarshalJSON(data []byte) error {
	return unmarshalToggleEnumJSON(v, data, ValidIngressFirewalls(), ErrInvalidIngressFirewall)
}

// MarshalJSON writes NodeAutoscaling as a boolean.
func (v NodeAutoscaling) MarshalJSON() ([]byte, error) {
	return marshalBinaryToggle(string(v))
}

// UnmarshalJSON also accepts existing Enabled/Disabled configurations.
func (v *NodeAutoscaling) UnmarshalJSON(data []byte) error {
	return unmarshalToggleEnumJSON(v, data, ValidNodeAutoscalings(), ErrInvalidNodeAutoscaling)
}

// MarshalJSON writes PodAutoscalerHorizontal as a boolean.
func (v PodAutoscalerHorizontal) MarshalJSON() ([]byte, error) {
	return marshalBinaryToggle(string(v))
}

// UnmarshalJSON also accepts existing Enabled/Disabled configurations.
func (v *PodAutoscalerHorizontal) UnmarshalJSON(data []byte) error {
	return unmarshalToggleEnumJSON(
		v, data, ValidPodAutoscalerHorizontals(), ErrInvalidPodAutoscalerHorizontal,
	)
}

// MarshalJSON writes PodAutoscalerVertical as a boolean.
func (v PodAutoscalerVertical) MarshalJSON() ([]byte, error) {
	return marshalBinaryToggle(string(v))
}

// UnmarshalJSON also accepts existing Enabled/Disabled configurations.
func (v *PodAutoscalerVertical) UnmarshalJSON(data []byte) error {
	return unmarshalToggleEnumJSON(
		v, data, ValidPodAutoscalerVerticals(), ErrInvalidPodAutoscalerVertical,
	)
}

// MarshalJSON writes NodeAutoscalerEnabled as a boolean.
func (v NodeAutoscalerEnabled) MarshalJSON() ([]byte, error) {
	return marshalBinaryToggle(string(v))
}
