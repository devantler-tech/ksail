package kubeconform

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/yannh/kubeconform/pkg/resource"
	"github.com/yannh/kubeconform/pkg/validator"
)

// UncheckedResources collects the resources that passed only because no schema was found for
// their type. Validations that run at the same time can share one. The zero value is ready.
type UncheckedResources struct {
	mu sync.Mutex
	// byVersion holds the names of the resources by apiVersion and kind. A resource that is
	// validated again, for example in a base and in its overlay, counts once.
	byVersion map[string]map[string]map[string]struct{}
}

// add records what the results skipped for a missing schema. Kinds that the user chose to skip
// are left out.
func (u *UncheckedResources) add(results []validator.Result, skipKinds []string) {
	if u == nil {
		return
	}

	u.mu.Lock()
	defer u.mu.Unlock()

	for _, result := range results {
		if result.Status != validator.Skipped {
			continue
		}

		sig, err := signature(result.Resource)
		if err != nil || isSkippedKind(skipKinds, sig) {
			continue
		}

		u.addSignature(sig)
	}
}

func (u *UncheckedResources) addSignature(sig *resource.Signature) {
	if u.byVersion == nil {
		u.byVersion = map[string]map[string]map[string]struct{}{}
	}

	kinds := u.byVersion[sig.Version]
	if kinds == nil {
		kinds = map[string]map[string]struct{}{}
		u.byVersion[sig.Version] = kinds
	}

	if kinds[sig.Kind] == nil {
		kinds[sig.Kind] = map[string]struct{}{}
	}

	kinds[sig.Kind][sig.Namespace+"/"+sig.Name] = struct{}{}
}

// Summary says how many resources were not checked and names their types, with one line for each
// apiVersion. It is empty when every resource had a schema.
func (u *UncheckedResources) Summary() string {
	u.mu.Lock()
	defer u.mu.Unlock()

	var (
		resources, types int
		lines            strings.Builder
	)

	for _, version := range slices.Sorted(maps.Keys(u.byVersion)) {
		kinds := u.byVersion[version]
		counted := make([]string, 0, len(kinds))

		for _, kind := range slices.Sorted(maps.Keys(kinds)) {
			resources += len(kinds[kind])
			types++

			counted = append(counted, fmt.Sprintf("%s (%d)", kind, len(kinds[kind])))
		}

		lines.WriteString("\n" + version + ": " + strings.Join(counted, ", "))
	}

	if resources == 0 {
		return ""
	}

	return fmt.Sprintf(
		"Not checked, because no schema was found (resources: %d, types: %d):%s",
		resources, types, lines.String(),
	)
}
