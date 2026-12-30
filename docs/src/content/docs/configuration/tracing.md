---
title: Tracing
description: Send traces of KSail commands to your own OpenTelemetry server
---

KSail can record what each command does and how long every call takes: requests to the Kubernetes API, registries and cloud providers. The traces go to an OpenTelemetry server that you choose, such as Coroot, Jaeger, Grafana Tempo or an OpenTelemetry Collector.

Nothing is recorded or sent until you name a server. Devantler Tech never receives your traces.

## Turn tracing on

Set the standard OpenTelemetry variable, then use KSail as usual:

```bash
export OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318
ksail workload get pods
```

KSail names each trace after the command. Instrumented builds also record its HTTP and gRPC calls. To set a separate HTTP destination for traces, use `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` with the full path, such as `http://localhost:4318/v1/traces`.

KSail uses OTLP over HTTP. For gRPC, also set `OTEL_EXPORTER_OTLP_PROTOCOL=grpc` and use the server's gRPC port, usually 4317. If your server needs a key, set `OTEL_EXPORTER_OTLP_HEADERS`. Use the server's final address, because KSail does not follow redirects over HTTP/1.1.

An AI assistant starts KSail itself, and some assistants pass on only a few variables. If its commands give no traces, set the `OTEL_*` variables in the assistant's settings for the KSail MCP server.

## Turn it down

| To                        | Set                                                                  |
|---------------------------|----------------------------------------------------------------------|
| Leave out HTTP calls      | `OTEL_GO_DISABLED_INSTRUMENTATIONS=nethttp`                          |
| Leave out gRPC calls      | `OTEL_GO_DISABLED_INSTRUMENTATIONS=grpc`                             |
| Record one command in ten | `OTEL_TRACES_SAMPLER=traceidratio` and `OTEL_TRACES_SAMPLER_ARG=0.1` |
| Turn traces off           | `OTEL_TRACES_EXPORTER=none`                                          |

These settings are about traces only.

## What a trace holds

A trace holds the command's name, addresses, resource names, status codes and times. Treat it as you treat your logs.

KSail does not record the command's arguments, your user name, or the text of error messages. It shortens every address to its host and path, so selectors and tokens in the rest are not recorded. It adds no trace headers to its requests.

If `OTEL_RESOURCE_ATTRIBUTES` is set, its values are sent with every trace.

If the server does not answer, KSail waits at most two seconds at the end of the command and then gives up with a one-line warning. The command's result does not change.

If you stop a command with Ctrl+C, its trace can be missing or incomplete.

## Which builds are instrumented

Released binaries and container images record every call. If you build KSail yourself with `go build`, calls to clusters and registries are not recorded. Use `make build-instrumented` to record the calls too.

The desktop app does not send traces.
