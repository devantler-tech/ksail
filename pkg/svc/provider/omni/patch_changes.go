package omni

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	omnires "github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"github.com/siderolabs/omni/client/pkg/template"
)

// errNotAConfigPatch is returned when Omni gives another kind of resource for a config patch.
var errNotAConfigPatch = errors.New("omni returned something else for a config patch")

// PatchChange is a Talos config patch that a synced template would add, change or remove.
type PatchChange struct {
	// Scope says which machines the patch is for: "cluster", "control-planes" or "workers".
	Scope string
	// Name is the patch's name, without its content, which can hold secrets.
	Name string
	// Before is false for a patch that Omni does not have yet.
	Before bool
	// After is false for a patch that the template no longer has.
	After bool
}

// patchKey names a patch without its number, which only gives its place among the others.
type patchKey struct{ scope, name string }

// PatchChanges compares the config patches of a cluster template with those in Omni, and changes
// nothing. It uses the comparison that CreateCluster syncs with.
func (p *Provider) PatchChanges(
	ctx context.Context,
	templateReader io.Reader,
) ([]PatchChange, error) {
	if p.st == nil {
		return nil, provider.ErrProviderUnavailable
	}

	if templateReader == nil {
		return nil, ErrTemplateReaderRequired
	}

	loaded, err := template.Load(templateReader, template.WithRoot(nil))
	if err != nil {
		return nil, fmt.Errorf("failed to load the cluster template: %w", err)
	}

	err = loaded.Validate()
	if err != nil {
		return nil, fmt.Errorf("the cluster template is not valid: %w", err)
	}

	synced, err := loaded.Sync(ctx, p.st)
	if err != nil {
		return nil, fmt.Errorf("failed to compare the cluster template with Omni: %w", err)
	}

	before, after := []resource.Resource{}, slices.Clone(synced.Create)

	for _, update := range synced.Update {
		before = append(before, update.Old)
		after = append(after, update.New)
	}

	return comparePatches(append(before, slices.Concat(synced.Destroy...)...), after)
}

// comparePatches leaves out a patch that only got another number.
func comparePatches(before, after []resource.Resource) ([]PatchChange, error) {
	old, err := patchContents(before)
	if err != nil {
		return nil, err
	}

	desired, err := patchContents(after)
	if err != nil {
		return nil, err
	}

	var changes []PatchChange

	for key, content := range old {
		wanted, stays := desired[key]
		if !stays || wanted != content {
			changes = append(changes, PatchChange{key.scope, key.name, true, stays})
		}
	}

	for key := range desired {
		if _, exists := old[key]; !exists {
			changes = append(changes, PatchChange{key.scope, key.name, false, true})
		}
	}

	slices.SortFunc(changes, func(a, b PatchChange) int {
		return cmp.Or(strings.Compare(a.Scope, b.Scope), strings.Compare(a.Name, b.Name))
	})

	return changes, nil
}

// patchContents reads the config patches among the resources.
func patchContents(resources []resource.Resource) (map[patchKey]string, error) {
	contents := map[patchKey]string{}

	for _, res := range resources {
		if res.Metadata().Type() != omnires.ConfigPatchType {
			continue
		}

		patch, isPatch := res.(*omnires.ConfigPatch)
		if !isPatch {
			return nil, fmt.Errorf("%w: %s", errNotAConfigPatch, res.Metadata().ID())
		}

		data, err := patch.TypedSpec().Value.GetUncompressedData()
		if err != nil {
			return nil, fmt.Errorf("failed to read config patch %s: %w", res.Metadata().ID(), err)
		}

		contents[keyOfPatch(res.Metadata())] = string(data.Data())

		data.Free()
	}

	return contents, nil
}

func keyOfPatch(metadata *resource.Metadata) patchKey {
	name, named := metadata.Annotations().Get(omnires.ConfigPatchName)
	if !named {
		name = metadata.ID()
	}

	cluster, _ := metadata.Labels().Get(omnires.LabelCluster)

	machineSet, forMachineSet := metadata.Labels().Get(omnires.LabelMachineSet)
	if !forMachineSet {
		return patchKey{"cluster", name}
	}

	return patchKey{strings.TrimPrefix(machineSet, cluster+"-"), name}
}
