package kubeconform_test

import (
	"os"
	"testing"

	"github.com/devantler-tech/ksail/v7/internal/testutil/schemacache"
)

func TestMain(m *testing.M) { os.Exit(schemacache.RunFunc(m.Run)) }
