package configmanager

import (
	"reflect"
	"strings"
	"sync"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// scalarSettings lists the key of every setting below spec that holds one value, such as spec.cluster.cni.
// It reads them from the type, so a new setting can't be forgotten. Lists and maps have no variable.
//
//nolint:gochecknoglobals // Computed once: every command creates its own Viper.
var scalarSettings = sync.OnceValue(func() []string {
	return scalarKeys(reflect.TypeFor[v1alpha1.Spec](), "spec")
})

func scalarKeys(structType reflect.Type, prefix string) []string {
	var keys []string

	for field := range structFields(structType) {
		key := prefix + "." + strings.ToLower(decoderName(field))

		fieldType := field.Type
		if fieldType.Kind() == reflect.Pointer {
			fieldType = fieldType.Elem()
		}

		switch {
		case isScalar(fieldType):
			keys = append(keys, key)
		case fieldType.Kind() == reflect.Struct:
			keys = append(keys, scalarKeys(fieldType, key)...)
		}
	}

	return keys
}

// isScalar reports whether one value fills the type. A duration is a struct, but is written as one value.
func isScalar(fieldType reflect.Type) bool {
	return fieldType == reflect.TypeFor[metav1.Duration]() ||
		fieldType.Kind() == reflect.String ||
		(fieldType.Kind() >= reflect.Bool && fieldType.Kind() <= reflect.Float64)
}
