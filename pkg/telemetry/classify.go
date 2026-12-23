package telemetry

import (
	"context"
	"errors"
	"net"

	"github.com/aws/smithy-go"
	docker "github.com/docker/docker/client"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// classify returns the outcome and error class of a finished command. It looks at the type of the
// error and never at its text. An error of an unknown type becomes "other" in the event.
func classify(executed *cobra.Command, err error, configFailed bool) (string, string) {
	// A command with its own exit code, such as 2 for "differences found", did its work.
	var exitCoder interface{ KSailExitCode() int }
	if err == nil || errors.As(err, &exitCoder) {
		return outcomeOK, valueNone
	}

	if errors.Is(err, context.Canceled) {
		return outcomeCancelled, valueNone
	}

	switch {
	case isUsageError(executed, err):
		return outcomeError, classUsage
	case configFailed:
		return outcomeError, classConfig
	default:
		return outcomeError, failureClass(err)
	}
}

func isUsageError(executed *cobra.Command, err error) bool {
	var (
		unknownFlag  *pflag.NotExistError
		missingValue *pflag.ValueRequiredError
		invalidValue *pflag.InvalidValueError
		invalidFlag  *pflag.InvalidSyntaxError
	)

	return errors.As(err, &unknownFlag) || errors.As(err, &missingValue) ||
		errors.As(err, &invalidValue) || errors.As(err, &invalidFlag) ||
		executed.ValidateRequiredFlags() != nil ||
		executed.ValidateArgs(executed.Flags().Args()) != nil
}

func failureClass(err error) string {
	var (
		kubernetes apierrors.APIStatus
		hetzner    hcloud.Error
		aws        smithy.APIError
		network    net.Error
	)

	switch {
	case docker.IsErrConnectionFailed(err):
		return classDocker
	case errors.As(err, &kubernetes):
		return classCluster
	case errors.As(err, &hetzner), errors.As(err, &aws):
		return classProvider
	case errors.Is(err, context.DeadlineExceeded):
		return classTimeout
	case errors.As(err, &network):
		if network.Timeout() {
			return classTimeout
		}

		return classNetwork
	default:
		return valueOther
	}
}
