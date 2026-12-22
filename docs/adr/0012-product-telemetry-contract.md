# 0012: Count what KSail is used for, without recording who uses it

- Status: Proposed; nothing is implemented, and turning it on by default needs the maintainer's decision
- Date: 2026-12-22
- Related: #6523 (epic), #7966 (this decision)

## Context

KSail has no evidence of how it is used. Issues and CI show what is reported and what the tests
exercise, not which commands, distributions or interfaces people rely on, or where they fail. Nobody
can tell an unused feature from a quietly popular one, so nothing is safely simplified or removed.

# 6523 asks for aggregate usage evidence from every interface, inside a hard privacy boundary. This

ADR fixes the contract the code will be built and reviewed against: what one event holds, what is
never collected, how to turn it off, where events go, and how it is rolled out.

## Decision

### One event for each finished operation

KSail reports an operation once, when it finishes. The event is an OpenTelemetry log record named
`ksail.operation.completed` with exactly these attributes. Every value except
`version` comes from a fixed list in the code, and `version` is the one stamped into the release. There
is no free-form field.

| Attribute      | Values                                                                                                 |
|----------------|--------------------------------------------------------------------------------------------------------|
| `schema`       | `1`                                                                                                    |
| `version`      | The release version, such as `7.219.14`. Development builds send nothing                               |
| `os`           | `darwin`, `linux`, `windows`                                                                           |
| `arch`         | `amd64`, `arm64`                                                                                       |
| `interface`    | `cli`, `tui`, `vscode`, `mcp`, `desktop`, `web`                                                        |
| `operation`    | The registered command, such as `cluster.create`; other interfaces map their actions to the same names |
| `distribution` | The supported distributions, or `none`                                                                 |
| `provider`     | The supported providers, or `none`                                                                     |
| `gitops`       | `flux`, `argocd`, `none`                                                                               |
| `experimental` | `true` when the operation is behind the experimental gate                                              |
| `outcome`      | `ok`, `error`, `cancelled`                                                                             |
| `error_class`  | `none`, `usage`, `config`, `docker`, `provider`, `network`, `timeout`, `cluster`, `internal`           |
| `duration`     | `<1s`, `1-10s`, `10-60s`, `1-5m`, `>5m`                                                                |

A value outside its list becomes `other` before the event is built. An error is classified from its
type, never from its text. One Go type builds events and is the only thing that can be sent, so an
interface cannot add an attribute of its own.

Adding a value to a list keeps the schema version. Adding, removing or redefining an attribute raises
it, changes this ADR and needs the same privacy review.

### What is never collected

- Names or contents of clusters, namespaces, workloads, repositories, files, paths, registries or
  configuration.
- Kubeconfigs, manifests, logs, command arguments, error text, URLs, credentials, tokens, user names
  or email addresses.
- Any identifier of a person, machine, installation or session, including random ones.

The consequence is accepted: the data counts operations, not people. It cannot answer how many users
KSail has or whether they come back.

An IP address reaches the server because every connection has one. It is used for transport and rate
limiting only, and is not written to logs or stored with an event.

### Turning it off

- `ksail telemetry off` and `ksail telemetry on` store one setting for the user. Every interface reads
  that same setting. `ksail telemetry status` shows whether telemetry is on, why, and an
  example of exactly what would be sent.
- `DO_NOT_TRACK` set to anything except an empty value, `0` or `false` turns telemetry off and wins
  over the stored setting.
- A setting that cannot be read counts as off.
- When off, KSail makes no telemetry request at all, including none to say that it was turned off.
- No event is sent until KSail has shown its notice once on an interactive screen. The notice says
  what is collected and how to turn it off. CI jobs and other unattended runs never show it, so they
  send nothing.

### Delivery cannot affect the user

Sending starts after the operation's own output and exit status are decided. A command waits at most
250 ms for it. The TUI, desktop app, web UI and MCP server hold at most 50 events in memory and send
them once a minute. Nothing is retried or written to disk; an event that cannot be sent is dropped
without a message.

### The server keeps counts, not events

The platform receives events over HTTPS, checks them against the same fixed lists and the release
version format, and rejects anything else. It adds each accepted event to a daily count per combination of attributes, and discards the
event. Counts are kept for 13 months so a month can be compared with the same month a year earlier,
then deleted automatically.

Devantler Tech operates the server and is responsible for the data. No analytics provider receives it.
The platform's website statistics are not reused, because they derive a visitor from the IP address
and browser.

Raw counts are private. Public issues and reports use totals of at least 20 operations, so that a rare
combination does not point at one installation.

A missing or unhealthy server means **unknown** usage, never zero. The dashboard shows when the last
event arrived, and a decision to remove a feature needs a healthy period behind it plus a check of
open issues and discussions.

### Rollout and rollback

1. The client ships behind the experimental gate, off by default. Tests cover both states.
2. The maintainer's own machines run it as a canary. One canary event must reach the counts, and an
   opted-out run must produce no request.
3. The documentation page lists every attribute, the retention, the operator and the off switch.
4. The default changes in a separate pull request and release note that change nothing else.

Reverting that one pull request turns the default off again in the next release. The server can stop
accepting events at once, which released clients treat like any other failed delivery.

## Threat model

| Risk                                          | Control                                                                                                                   |
|-----------------------------------------------|---------------------------------------------------------------------------------------------------------------------------|
| Private data leaks through an attribute       | Fixed lists on the client and again on the server; tests feed secrets, paths and URLs into every input and expect `other` |
| A rare combination identifies an installation | No identifiers, daily counts only, a minimum of 20 in anything public                                                     |
| Someone floods the server with false events   | Rate limit per address, small request limit; counts are evidence to check, not proof                                      |
| The server is compromised                     | It holds counts only, and clients never act on its response                                                               |
| Telemetry slows or breaks a command           | The 250 ms limit, tested against a server that hangs, refuses and returns errors                                          |

## Needs a decision by the maintainer

**Whether telemetry may be on by default.** #6523 asks for it. EU rules on reading information from a
user's device (Article 5(3) of the ePrivacy Directive) can require consent first, also when the data
does not identify anyone. The European Data Protection Board reads this rule broadly in its
[Guidelines 2/2023](https://www.edpb.europa.eu/our-work-tools/our-documents/guidelines/guidelines-22023-technical-scope-art-53-eprivacy-directive_en). Whether this telemetry falls under it is a legal reading that this ADR does not
make.

- **Ask once (recommended):** the first interactive run asks, and nothing is sent without a yes. Fewer
  people answer, so counts are lower and lean towards engaged users.
- **On by default with the notice:** more complete counts, but it needs a legal answer first.

Steps 1 to 3 of the rollout are the same for both, so work can start before the decision. Step 4
cannot.

## When to revisit

- More than one report that telemetry delayed, broke or surprised a user: turn the default off first,
  then investigate.
- Any finding that an event held something outside the fixed lists: stop the server, publish what
  happened, and fix the contract before restarting.
- After the first 90 days with the default changed, if the counts have not informed a single decision,
  remove telemetry.

## Alternatives considered

- **A random installation identifier** would count users and show retention. It also follows one
  installation over time, so it needs its own privacy decision (#6523 excludes it).
- **A hosted analytics service** is faster to start, but sends users' data to another company.
- **Release download counts** exist today. They mix people with automation and say nothing about
  features.
- **Crash reports only** miss successful use, slow operations and features people give up on.
- **Keeping raw events** allows new questions later, at the price of data to protect, delete and
  explain.
