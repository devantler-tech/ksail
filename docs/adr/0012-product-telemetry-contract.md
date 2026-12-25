# 0012: Count what KSail is used for, without recording who uses it

- Status: Accepted; the command line client mentions telemetry once and sends the counts of users who turn it on
- Date: 2026-12-22
- Related: #6523 (epic), #7966 (this decision)

## Context

KSail has no evidence of how it is used. Issues and CI show what is reported and what the tests
exercise, not which commands, distributions or interfaces people rely on, or where they fail. Nobody
can tell an unused feature from a quietly popular one, so nothing is safely simplified or removed.

The epic (#6523) asks for aggregate usage evidence from every interface, inside a hard privacy boundary.
This ADR fixes the contract the code will be built and reviewed against: what one event holds, what is
never collected, how to turn it off, where events go, and how it is rolled out.

## Decision

### One event for each finished operation

KSail reports an operation once, when it finishes. The event is an OpenTelemetry counter named
`ksail.operations` that goes up by one, with exactly these attributes and no resource attributes. Every value except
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

`distribution`, `provider` and `gitops` are `none` when the operation loaded no cluster configuration.
Showing help, shell completion and `ksail telemetry` itself are not operations.

The AI assistant, the chats and the VS Code extension run KSail as a program. They set `KSAIL_STARTED_BY`
to their interface, so that their commands do not count as `cli`.

A value outside its list becomes `other` before the event is built. An error is classified from its
type, never from its text. One Go type builds events and is the only thing that can be sent, so an
interface cannot add an attribute of its own. The OpenTelemetry exporter sends it, with every option set in
code, so the user's own `OTEL_*` settings can neither redirect the event nor add to it.

Adding a value to a list keeps the schema version. Adding, removing or redefining an attribute raises
it, changes this ADR and needs the same privacy review.

### What is never collected

- Names or contents of clusters, namespaces, workloads, repositories, files, paths, registries or
  configuration.
- Kubeconfigs, manifests, logs, command arguments, error text, URLs, credentials, tokens, user names
  or email addresses.
- Any identifier of a person, machine, installation or session, including random ones.

The consequence is accepted: the data counts operations, not people. It cannot answer how many users
KSail has or whether they come back. It also covers only people who turned it on, who are likely the more engaged
users, so compare features with each other rather than reading a count as a total.

An IP address reaches the server because every connection has one. It is used for transport
only, and is not written to logs or stored with an event.

### Turning it on and off

- `ksail telemetry off` and `ksail telemetry on` store one setting for the user. Every interface reads
  that same setting. `ksail telemetry status` shows whether telemetry is on, why, and an
  example of exactly what would be sent.
- `DO_NOT_TRACK` set to anything except an empty value, `0` or `false` turns telemetry off and wins
  over the stored setting.
- A setting that cannot be read counts as off.
- When off, KSail makes no telemetry request at all, including none to say that it was turned off.
- Telemetry is off until the user runs `ksail telemetry on`. Nothing else counts as consent.
- KSail mentions this once, after the first successful command in a terminal. The notice names Devantler Tech,
  says what is counted and why, gives the command and links to the documentation page.
- The notice is not shown in CI, without a terminal, after a failed command, or when KSail's own assistant tools
  or the VS Code extension started the command.
- KSail tries to show the notice once. If that is interrupted, the notice does not come back. An empty file,
  `~/.ksail/telemetry-noticed`, remembers it. It holds nothing about the user and is never read for a count.
- KSail does not ask a question. A trial version did. It took an answer typed for something else as consent,
  stopped background commands, and made a successful command fail on Ctrl+C. The notice gets fewer users to
  turn telemetry on, and that is accepted.

### Delivery cannot affect the user

Sending starts after the operation's own output and exit status are decided. A command waits at most
250 ms for it. Each finished command sends one event, also when an assistant or the VS Code extension
started it. Nothing is retried or written to disk; an event that cannot be sent is dropped without a
message.

### Standard parts receive the counts

An OpenTelemetry Collector on the platform receives the counter over OTLP and HTTPS. It drops every other
metric, value and attribute, adds the counts up, and discards the events. Coroot scrapes the totals like any
other application metric and shows them on a dashboard. No custom server is built.

The collector stamps each count with its own arrival time. A user's clock can be wrong, and without this the
collector drops counts that seem to arrive out of order.

Totals are kept as long as Coroot keeps metrics, which is 14 days today, and never longer than 13 months.
The platform's daily backups hold them for up to 14 more days. A longer comparison needs a longer retention
there or a stored summary; decide that once there are counts to compare.

The collector keeps one running total for each combination of values in memory. It is deleted when the
collector restarts, or when 30 days pass without a new count.

Devantler Tech operates the collector and Coroot and is responsible for the data. No analytics provider
receives it. The platform's website statistics are not reused, because they derive a visitor from the IP
address and browser.

Raw counts are private. Public issues and reports use totals of at least 20 operations, so that a rare
combination does not point at one installation.

A missing or unhealthy server means **unknown** usage, never zero. The dashboard shows when the last
event arrived, and a decision to remove a feature needs a healthy period behind it plus a check of
open issues and discussions.

### Rollout and rollback

1. The client ships behind the experimental gate, without the notice. Tests cover both states.
   The gate was removed together with step 4.
2. The maintainer's own machines run it as a canary. One canary event must reach the counts, and an
   opted-out run must produce no request. Done on 23 December 2026: four commands with telemetry on gave four
   counts, and four with it off gave none.
3. The documentation page lists every attribute, the retention, the operator and the off switch.
4. The notice ships together with the server address, so the first release that can send counts also tells
   users about it.

Removing the address or the notice stops either one in the next release. The server can stop
accepting events at once, which released clients treat like any other failed delivery.

## Threat model

| Risk                                          | Control                                                                                                                   |
|-----------------------------------------------|---------------------------------------------------------------------------------------------------------------------------|
| Private data leaks through an attribute       | Fixed lists on the client and again on the server; tests feed secrets, paths and URLs into every input and expect `other` |
| A rare combination identifies an installation | No identifiers, only counts, a minimum of 20 in anything public                                                           |
| Someone floods the server with false events   | Small request limit, a cap on kept combinations; counts are evidence to check, not proof                                  |
| The collector is compromised                  | It holds counts only, and clients never act on its response                                                               |
| Telemetry slows or breaks a command           | The 250 ms limit, tested against a server that hangs, refuses and returns errors                                          |

## Why telemetry is not on by default

The maintainer prefers telemetry on by default with an opt-out, if that is legal in Denmark. The sources
below, checked on 22 December 2026, say that consent is needed first, so the user has to turn it on. This is an
engineering reading of published rules, not legal advice.

- **The Danish rule.** [The cookie order](https://www.retsinformation.dk/eli/lta/2011/1148) (BEK 1148 of
  2011) covers more than cookies. Section 3 forbids storing information on a user's equipment, or reading
  information already stored there, without informed consent. Section 5 makes a breach punishable by a fine.
- **Software that reports back is covered.** The European Data Protection Board's
  [Guidelines 2/2023](https://www.edpb.europa.eu/our-work-tools/our-documents/guidelines/guidelines-22023-technical-scope-art-53-eprivacy-directive_en)
  say so for a vendor's installed software that calls the vendor's API (paragraph 33), for information
  that programs on the device produce (39), and for information that is not personal data (12).
- **Statistics are not exempt.** Section 4 exempts only what is needed to transmit a communication or to
  deliver the service the user asked for. The
  [joint guidance](https://digst.dk/tilsyn/sporingsteknologiomraadet/cookievejledningen/) from the Danish
  Agency for Digital Government and the Danish Data Protection Agency, from May 2025, covers websites and
  apps, and requires consent for usage statistics.
- **Opting out is not consent.** The same guidance requires an active choice and rejects preselected ones.

No source found names command-line tools, and none describes a Danish case about one. The best argument
the other way is that KSail reports only what it did itself and reads nothing stored. Paragraph 39
speaks against it.

Many command-line tools are on by default. That shows what is common, not what is allowed.

## When to revisit

- The EU adopts an exemption for a provider's own anonymous usage statistics, and Denmark implements it.
  The Council's negotiating position of October 2026 contains one for online services. Check then whether
  installed software qualifies; if it does, on by default with an opt-out is the maintainer's choice.
- More than one report that telemetry delayed, broke or surprised a user: stop asking and sending first,
  then investigate.
- Any finding that an event held something outside the fixed lists: stop the server, publish what
  happened, and fix the contract before restarting.
- After the first 90 days of asking, if the counts have not informed a single decision,
  remove telemetry.

## Alternatives considered

- **On by default with an opt-out** gives more complete counts. It was rejected for the reasons above.
- **A random installation identifier** would count users and show retention. It also follows one
  installation over time, so it needs its own privacy decision (#6523 excludes it).
- **A hosted analytics service** is faster to start, but sends users' data to another company.
- **Release download counts** exist today. They mix people with automation and say nothing about
  features.
- **Crash reports only** miss successful use, slow operations and features people give up on.
- **A log record for each event**, counted by the collector, was the first design. Counting is what is
  needed, and the count connector for logs is still alpha.
- **A custom server** would enforce the contract in its own code. The collector's filter and transform
  processors do the same with configuration.
- **Keeping raw events** allows new questions later, at the price of data to protect, delete and
  explain.
