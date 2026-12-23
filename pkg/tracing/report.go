package tracing

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	errProblem  = errors.New("problem with OpenTelemetry")
	errRedirect = errors.New("the server tried to redirect the traces, which KSail refuses")

	refusal = regexp.MustCompile(`^(?:.*: )?failed to send to \S+: (\d{3})\b`)
)

// warn prints one of KSail's own messages, which never hold the value of a setting.
func warn(err error) {
	_, _ = fmt.Fprintln(os.Stderr, "tracing: "+err.Error())
}

// problems prints the errors of OpenTelemetry during one command.
type problems struct {
	printed sync.Map
}

// Handle prints each kind of error once, because a long command sends its traces every few seconds. The
// error itself can quote the answer of the server or a setting, and with it a key, so it stays out.
func (p *problems) Handle(err error) {
	problem := kind(err)

	_, known := p.printed.LoadOrStore(problem, true)
	if !known {
		warn(fmt.Errorf("%w: %s", errProblem, problem))
	}
}

func kind(err error) string {
	var connection *net.OpError

	answer := refusal.FindStringSubmatch(err.Error())

	switch code := status.Code(err); {
	case errors.Is(err, errRedirect):
		return errRedirect.Error()
	case errors.Is(err, context.DeadlineExceeded), code == codes.DeadlineExceeded:
		return "the server did not accept the traces in time"
	case errors.As(err, &connection), code == codes.Unavailable:
		return "no connection to the server"
	case answer != nil:
		return "the server answered " + answer[1]
	case code != codes.Unknown:
		return "the server answered " + code.String()
	default:
		return "check the OTEL_ settings and the server"
	}
}

// directProxy keeps the user's proxy settings and stops redirects to another server. They would take the traces, and a
// key in a header that Go does not know, to a server that the user did not name. A redirect within
// the same server is harmless, and Go can follow it on an open HTTP/2 connection.
func directProxy(request *http.Request) (*url.URL, error) {
	if request.Response != nil {
		return nil, errRedirect
	}

	proxy, err := http.ProxyFromEnvironment(request)
	if err != nil {
		return nil, fmt.Errorf("read the proxy settings: %w", err)
	}

	return proxy, nil
}
