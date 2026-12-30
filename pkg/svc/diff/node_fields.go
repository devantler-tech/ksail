package diff

import (
	"slices"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
)

// nodeFieldRules returns the rules for fields that only a provisioner can read from the
// running nodes: how many there are, and which versions they run.
func (e *Engine) nodeFieldRules() []fieldRule {
	if e.distribution != v1alpha1.DistributionTalos {
		return nil
	}

	return slices.DeleteFunc(slices.Clone(talosFieldRules), func(rule fieldRule) bool {
		return rule.field == talosISORule.field
	})
}

// isNodeField reports whether the change is about a field that nodeFieldRules covers.
func (e *Engine) isNodeField(change clusterupdate.Change) bool {
	return slices.ContainsFunc(e.nodeFieldRules(), func(rule fieldRule) bool {
		return rule.field == change.Field
	})
}

// MarkNodeFieldsUnknown says that the nodes have not been read yet. A diff that starts from the
// default spec compares with 0 nodes and no version, which describes no running cluster.
func (e *Engine) MarkNodeFieldsUnknown(result *clusterupdate.UpdateResult) {
	for _, change := range result.InPlaceChanges {
		if e.isNodeField(change) {
			appendUnknownNodeField(result, change.Field, change.NewValue)
		}
	}

	result.InPlaceChanges = slices.DeleteFunc(result.InPlaceChanges, e.isNodeField)
}

// CompareNodeFields replaces what MarkNodeFieldsUnknown left open with a comparison against the
// spec that was read from the running nodes. A version that could not be read stays unknown.
func (e *Engine) CompareNodeFields(
	live, desired *v1alpha1.ClusterSpec,
	result *clusterupdate.UpdateResult,
) {
	result.UnknownBaseline = slices.DeleteFunc(result.UnknownBaseline, e.isNodeField)

	for _, rule := range e.nodeFieldRules() {
		if desiredValue := rule.getVal(desired); rule.getVal(live) == "" && desiredValue != "" {
			appendUnknownNodeField(result, rule.field, desiredValue)

			continue
		}

		e.applyFieldRules(live, desired, result, []fieldRule{rule})
	}
}

// appendUnknownNodeField records that the running value of a field is not known.
func appendUnknownNodeField(result *clusterupdate.UpdateResult, field, desired string) {
	result.UnknownBaseline = append(result.UnknownBaseline, clusterupdate.Change{
		Field:    field,
		OldValue: clusterupdate.UnknownBaselineValue,
		NewValue: desired,
		Category: clusterupdate.ChangeCategoryUnknown,
		Reason:   "the running nodes could not be read; baseline is unknown",
	})
}
