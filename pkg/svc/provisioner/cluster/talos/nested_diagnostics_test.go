package talosprovisioner_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/siderolabs/talos/pkg/machinery/api/common"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

const criStartLine = `[talos] 2026/11/29 18:50:47 service[cri](Failed): containerd exited`

var errNodeGone = errors.New("node gone")

// nestedNodeLog is a node log as ksail#8637 saw it: the cause at startup, then minutes of
// bootstrap retries that would push it out of any tail.
func nestedNodeLog() string {
	var log strings.Builder

	_, _ = fmt.Fprintln(&log, criStartLine)

	for second := range 2000 {
		_, _ = fmt.Fprintf(
			&log, "[talos] 2026/11/29 18:%02d:%02d bootstrap request received\n",
			second/60, second%60,
		)
	}

	_, _ = fmt.Fprintln(&log, "[talos] last line")

	return log.String()
}

func TestCopyNodeLog_KeepsStartupThroughRetries(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	err := talosprovisioner.CopyNodeLogForTest(&out, strings.NewReader(nestedNodeLog()))
	require.NoError(t, err)

	assert.Contains(t, out.String(), criStartLine)
	assert.Contains(t, out.String(), "[talos] last line")
	assert.Equal(t, 3, strings.Count(out.String(), "bootstrap request received"))
	assert.Contains(t, out.String(), "18:33:19 bootstrap request received\n[talos] last line")
	assert.Contains(t, out.String(), "1997 repeated lines left out")
}

func TestCopyNodeLog_BoundsDistinctLines(t *testing.T) {
	t.Parallel()

	var input, out bytes.Buffer

	for line := range 5000 {
		_, _ = fmt.Fprintf(&input, "line %d\n", line)
	}

	require.NoError(t, talosprovisioner.CopyNodeLogForTest(&out, &input))

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 401)
	assert.Equal(t, "line 0", lines[0])
	assert.Equal(t, "line 299", lines[299])
	assert.Equal(t, "line 4900", lines[300])
	assert.Equal(t, "line 4999", lines[399])
	assert.Equal(t, "... 4600 earlier lines left out ...", lines[400])
}

func TestCopyNodeLog_ReportsReadFailure(t *testing.T) {
	t.Parallel()

	reader, writer := io.Pipe()

	go func() {
		_, _ = fmt.Fprintln(writer, criStartLine)
		_ = writer.CloseWithError(errNodeGone)
	}()

	var out bytes.Buffer

	require.ErrorIs(t, talosprovisioner.CopyNodeLogForTest(&out, reader), errNodeGone)
	assert.Contains(t, out.String(), criStartLine)
}

func TestCopyNodeLog_ReportsWriteFailure(t *testing.T) {
	t.Parallel()

	reader, writer := io.Pipe()
	require.NoError(t, reader.CloseWithError(errNodeGone))

	err := talosprovisioner.CopyNodeLogForTest(writer, strings.NewReader(nestedNodeLog()))
	require.ErrorIs(t, err, errNodeGone)
}

func TestDumpContainerLogs_ReadsWholeNodeLogAndMirrorTail(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		labels map[string]string
		tail   string
		kept   int
	}{
		"node": {
			labels: map[string]string{talosprovisioner.LabelTalosOwned: "true"}, tail: "all", kept: 3,
		},
		"mirror": {tail: "100", kept: 2000},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var raw, out bytes.Buffer

			_, err := io.WriteString(stdcopy.NewStdWriter(&raw, stdcopy.Stderr), nestedNodeLog())
			require.NoError(t, err)

			client := docker.NewMockAPIClient(t)
			client.EXPECT().
				ContainerLogs(mock.Anything, "id", container.LogsOptions{
					ShowStdout: true, ShowStderr: true, Tail: test.tail,
				}).
				Return(io.NopCloser(&raw), nil)

			err = talosprovisioner.DumpContainerLogsForTest(
				t.Context(), client, &out, container.Summary{ID: "id", Labels: test.labels},
			)
			require.NoError(t, err)

			assert.Contains(t, out.String(), criStartLine)
			assert.Equal(t, test.kept, strings.Count(out.String(), "bootstrap request received"))
		})
	}
}

type fakeNodeServices struct {
	listErr error
	logErr  error
}

func (f *fakeNodeServices) ServiceList(
	context.Context,
	...grpc.CallOption,
) (*machineapi.ServiceListResponse, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}

	return &machineapi.ServiceListResponse{Messages: []*machineapi.ServiceList{{
		Services: []*machineapi.ServiceInfo{
			{
				Id: "apid", State: "Running", Health: &machineapi.ServiceHealth{Healthy: true},
				Events: &machineapi.ServiceEvents{
					Events: []*machineapi.ServiceEvent{{Msg: "apid started"}},
				},
			},
			{
				Id: "cri", State: "Waiting", Health: &machineapi.ServiceHealth{Unknown: true},
				Events: &machineapi.ServiceEvents{
					Events: []*machineapi.ServiceEvent{{State: "Failed", Msg: "containerd exited"}},
				},
			},
		},
	}}}, nil
}

func (f *fakeNodeServices) Logs(
	_ context.Context,
	namespace string,
	_ common.ContainerDriver,
	service string,
	_ bool,
	_ int32,
) (machineapi.MachineService_LogsClient, error) {
	if f.logErr != nil {
		return nil, f.logErr
	}

	return &fakeLogStream{data: namespace + "/" + service + " mount failed\n"}, nil
}

type fakeLogStream struct {
	grpc.ClientStream

	data string
}

func (f *fakeLogStream) CloseSend() error { return nil }

func (f *fakeLogStream) Recv() (*common.Data, error) {
	if f.data == "" {
		return nil, io.EOF
	}

	data := f.data
	f.data = ""

	return &common.Data{Bytes: []byte(data)}, nil
}

func TestDumpNodeServices(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	talosprovisioner.DumpNodeServicesForTest(t.Context(), &out, &fakeNodeServices{})

	assert.Contains(t, out.String(), "service apid state=Running healthy=true")
	assert.NotContains(t, out.String(), "apid started")
	assert.Contains(t, out.String(), "service cri state=Waiting healthy=false health-unknown=true")
	assert.Contains(t, out.String(), "Failed: containerd exited")
	assert.Contains(t, out.String(), "system/cri mount failed")
}

func TestDumpNodeServices_ReportsWhatItCouldNotRead(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	talosprovisioner.DumpNodeServicesForTest(
		t.Context(), &out, &fakeNodeServices{listErr: errNodeGone},
	)
	assert.Contains(t, out.String(), "list services failed: node gone")
	assert.Contains(t, out.String(), "system/cri mount failed")

	out.Reset()
	talosprovisioner.DumpNodeServicesForTest(
		t.Context(), &out, &fakeNodeServices{logErr: errNodeGone},
	)
	assert.Contains(t, out.String(), "service cri state=Waiting")
	assert.Contains(t, out.String(), "read service log failed: node gone")
}
