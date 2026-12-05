package talosprovisioner

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/api/common"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"google.golang.org/grpc"
)

const (
	// nestedServiceTimeout bounds the whole service dump, so a node that does not answer
	// delays the bootstrap error by no more than this.
	nestedServiceTimeout = 20 * time.Second
	// nestedRuntimeService is the Talos service that runs the node's container runtime.
	nestedRuntimeService = "cri"
	// nestedServicesNamespace is the namespace Talos keeps its own service logs in.
	nestedServicesNamespace = "system"
)

// nodeServices is the part of the Talos API client the service diagnostics read.
type nodeServices interface {
	ServiceList(
		ctx context.Context,
		callOptions ...grpc.CallOption,
	) (*machineapi.ServiceListResponse, error)
	Logs(
		ctx context.Context,
		namespace string,
		driver common.ContainerDriver,
		id string,
		follow bool,
		tailLines int32,
	) (machineapi.MachineService_LogsClient, error)
}

// dumpNodeServices writes the state, health and events of every service that is not
// running healthily, then the container runtime's own log. Best effort: a part that
// cannot be read is reported and the rest is still written.
func dumpNodeServices(ctx context.Context, writer io.Writer, services nodeServices) {
	ctx, cancel := context.WithTimeout(ctx, nestedServiceTimeout)
	defer cancel()

	_, _ = fmt.Fprintln(writer, "\n===== nested Talos node services =====")

	resp, err := services.ServiceList(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(writer, "diagnostics: list services failed: %v\n", err)
	}

	for _, message := range resp.GetMessages() {
		for _, service := range message.GetServices() {
			writeServiceState(writer, service)
		}
	}

	_, _ = fmt.Fprintf(writer, "\n===== nested Talos service %q log =====\n", nestedRuntimeService)

	// -1 reads the whole log: the startup lines are the ones that explain a failure.
	stream, err := services.Logs(
		ctx, nestedServicesNamespace, common.ContainerDriver_CONTAINERD,
		nestedRuntimeService, false, -1,
	)
	if err != nil {
		_, _ = fmt.Fprintf(writer, "diagnostics: read service log failed: %v\n", err)

		return
	}

	reader, err := talosclient.ReadStream(stream)
	if err != nil {
		_, _ = fmt.Fprintf(writer, "diagnostics: read service log failed: %v\n", err)

		return
	}

	defer func() { _ = reader.Close() }()

	err = copyNodeLog(writer, reader)
	if err != nil {
		_, _ = fmt.Fprintf(writer, "diagnostics: %v\n", err)
	}
}

func writeServiceState(writer io.Writer, service *machineapi.ServiceInfo) {
	health := service.GetHealth()

	_, _ = fmt.Fprintf(
		writer, "service %s state=%s healthy=%t health-unknown=%t %s\n",
		service.GetId(), service.GetState(), health.GetHealthy(), health.GetUnknown(),
		health.GetLastMessage(),
	)

	if service.GetState() == "Running" && health.GetHealthy() {
		return
	}

	for _, event := range service.GetEvents().GetEvents() {
		_, _ = fmt.Fprintf(
			writer, "  %s %s: %s\n",
			event.GetTs().AsTime().Format(time.RFC3339), event.GetState(), event.GetMsg(),
		)
	}
}
