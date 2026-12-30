// Copyright (c) KSail contributors. All rights reserved.
// Licensed under the PolyForm Shield License 1.0.0. See LICENSE in the project root.

package docs_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/docs"
)

func TestSanitizeHelpTextUsesCurrentHome(t *testing.T) {
	t.Setenv("HOME", "/tmp/ksail-docs-test")
	t.Setenv("USERPROFILE", "/tmp/ksail-docs-test")

	got := docs.SanitizeHelpText(`(default "/tmp/ksail-docs-test/.kube/config")`)
	if got != `(default "~/.kube/config")` {
		t.Errorf("unexpected default path %s", got)
	}
}
