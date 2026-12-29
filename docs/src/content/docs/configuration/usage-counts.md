---
title: Usage counts
description: What KSail counts if you allow it, who receives it and how to turn it off
---

KSail can count which commands are used and whether they work. This helps us improve what people use and fix what fails. It is off until you turn it on. KSail tries to tell you about it once, after a command that you run in a terminal, and creates the empty file `~/.ksail/telemetry-noticed` so that it does not repeat itself.

```bash
ksail telemetry on
ksail telemetry off
ksail telemetry status
```

`ksail telemetry status` shows whether it is on, why, and an example of what KSail sends.

`DO_NOT_TRACK=1` always keeps it off. CI jobs and scripts send nothing unless someone turned it on for that user. KSail also needs a release version and an HTTPS destination set at build time. A plain `go build` leaves the destination empty.

## What is sent

One count for each finished command, except help, shell completion and `ksail telemetry` itself. A chat that you stop with Ctrl+C is not counted. A count holds the time it was sent, these values and nothing else:

| Value                               | Example                                 |
|-------------------------------------|-----------------------------------------|
| Format version                      | `1`                                     |
| KSail version                       | `7.219.14`                              |
| Operating system and processor      | `linux`, `amd64`                        |
| Where the command was started       | `cli`, `mcp`, `vscode`                  |
| Command                             | `cluster.create`                        |
| Distribution, provider and GitOps   | `talos`, `docker`, `flux`               |
| Whether the command is experimental | `false`                                 |
| Result                              | `ok`, `error`, `cancelled`              |
| Kind of error                       | `none`, `network`, `docker`             |
| How long it took                    | `<1s`, `1-10s`, `10-60s`, `1-5m`, `>5m` |

Every value except the KSail version comes from a fixed list. KSail never sends names, paths, arguments, configuration, error text, or a number that identifies you or your machine. We therefore count commands, not people. The desktop app does not send counts.

## Who receives it

[Devantler Tech](https://devantler.tech) in Denmark runs the server and is responsible for the data. No analytics company receives it.

Your IP address reaches our network, as it does for every connection on the internet. Cloudflare passes the request on to our server. We remove the address before the count is stored, and we keep no access log. Our network keeps a short list of recent connections in memory to find faults.

We replace the time with the server's own, and keep the history of the counts for 14 days. Our backups keep it for up to 14 more days. The server also keeps a running total of each combination of values in memory. That total is deleted when the server restarts, or when 30 days pass without a new count. Nothing in the counts points to a person, so we cannot find or delete the counts of one user.

## If the server does not answer

A command waits at most a quarter of a second for the count to be sent. A count that cannot be sent is dropped. The command's result never changes.
