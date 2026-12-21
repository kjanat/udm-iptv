# Telemetry

Reporting helps diagnose failures and improve provider presets.

I do not share this data with ISPs, Ubiquiti, or anyone else. It stays in my Sentry project. I use it to improve provider profiles, to see which firmware builds break IPTV so I can react faster, to find where the CLI or wizard loses people, and to learn which profiles work on which kind of connection so more profiles can be added.

- Remote reporting is off until you say yes. Nothing is sent to Sentry, no check-in runs and no public IP or reverse-DNS lookup happens before that.
- You say yes by answering "Help improve udm-iptv?" with Yes in the setup wizard, or by running `udm-iptv configure set --telemetry=true`.
- The answer is saved as `telemetry.consent` in the configuration file: `granted` or `declined`. Reporting runs only when `consent` is `granted` and `enabled` is `true`.
- Debian installations, `configure set --profile`, imported 4.x configurations and firmware restores leave reporting off.
- A 4.x user can answer ahead of the upgrade with one line in `/etc/udm-iptv.conf`. `IPTV_TELEMETRY="false"` saves `declined`. `IPTV_TELEMETRY="true"` saves `granted` and selects the same categories as a yes in the wizard. Any other value leaves the question unanswered.
- An earlier v5 preview saved its configuration without a `consent` value. That file loads with reporting off, whatever its `enabled` value says. Answer the question again to turn reporting on.
- A default configuration has every category off. A yes turns all six categories on when none is selected, and keeps your selection otherwise.
- Existing opt-outs remain.
- Status, `udm-iptv diagnose` and the local service log work with reporting off.
- Reports reach the maintainer's Sentry project through HTTPS.
- Sentry uses an EU ingest endpoint.
- No Sentry account is required.
- Reporting includes identifying data; it is not anonymous.

## Your choices

Use `udm-iptv configure`, or disable all reporting directly:

```sh
udm-iptv configure set --telemetry=false
```

Keep operational reporting, excluding configuration history and network identity:

```sh
udm-iptv configure set --telemetry=true --telemetry-presets=false --telemetry-network-identity=false
```

Individual categories can also be disabled:

| Flag                           | Shared data                                                                   |
| ------------------------------ | ----------------------------------------------------------------------------- |
| `--telemetry-errors`           | Failures, with the operations that led up to them and the failure diagnostics |
| `--telemetry-logs`             | State changes, coalesced warnings and recent subprocess output on failures    |
| `--telemetry-metrics`          | Durations, uptime, restarts and aggregated multicast counters                 |
| `--telemetry-tracing`          | Operation timings, including installation steps and outgoing requests         |
| `--telemetry-presets`          | Selected settings, configuration history and hourly check-in                  |
| `--telemetry-network-identity` | Public IP and reverse-DNS hostname (PTR)                                      |

Network identity requires preset reporting to be enabled.
Individual category flags do not enable the master switch and do not change `telemetry.consent`.
A persistent installation ID correlates enabled operational reporting even when preset reporting is disabled.

## Configuration reports

- The complete configuration file: provider profile, WAN interface, VLAN, MAC, DHCP options and route policy, static address and routes, NAT destinations, LAN interfaces, proxy settings and telemetry preferences.
- Software version, git revision, Go toolchain, router model, subsystem id, firmware, firmware discovery string, CPU, OS, Go runtime and the module list of the binary.
- Which settings changed, configuration revisions and saved/applied change timestamps.
- Availability and queryable build information for both proxy programs, including the unselected alternative. Configuration reports and hourly observations carry the structured inventory. Event tags and log/metric attributes include `proxy.improxy.available`, `proxy.igmpproxy.available`, their `.source`, known `.version`, `.package_version`, `.build_id`, `.revision` and feature statuses. Group these by the existing model and firmware tags; a source of `unknown` is a discovery failure, not confirmed absence. Package versions, binary versions and VCS revisions stay separate. Features without build-specific evidence remain unknown.
- A random installation ID connects configuration history with failures.
- Repeated configuration reports reuse the most recently observed network identity and its observation timestamp during the lookup interval. A lookup failure carries its cause, and aliases replace each address in that text.
- Hourly service observations carry uptime, restart count, active state and configuration revision. They do not repeat the configuration. Unhealthy observations and increases in the restart count include a diagnostics snapshot: service and proxy state, interface addresses and routes, per-route multicast counters, bridge memberships, NAT counters and the last DHCP lease. The local service log records counters of removed NAT rules.
- Hourly service observations also carry `delivery_failures_since_process_start`: how often the service failed to deliver telemetry since it started, counted per signal and fixed category, such as `transport`/`request-failed` or `logs`/`minute-budget-exhausted`. Each count names only its signal and category.
- Provider guesses remain separate from your selected provider profile.
- Reports inform preset improvements; presets never change automatically.

## Privacy

Network identity lookup reads your WAN address from the kernel and matches it against the provider networks built into the program, extracted from IPinfo Lite. When that does not name a provider, the maintainer's edge service at `udm-iptv.kjanat.dev` is asked for the address and its autonomous system, as Cloudflare sees them; the request carries a `udm-iptv/<version>` user agent and nothing else about you. Your DNS resolver is asked for the PTR only when neither names a provider. The `asn_source` field says whether the ASN came from the built-in table or the edge.
Sentry also sees your connection's public IP during reporting.
Disabling network identity removes the IP, ASN and PTR fields and the lookups.

Packet payloads and the files of `udm-iptv diagnose --capture` stay on the router. SDK collection of HTTP headers, cookies and request bodies is off. Error reports, diagnostic attachments, program logs, metric attributes and network identity lookup errors carry their text with addresses replaced, see [Address redaction](#address-redaction).

The maintainer controls Sentry access and retention.
The CLI cannot delete reports already received by Sentry.
Disabling reporting stops new events; queued requests may finish.
Reporting failures do not prevent IPTV operations.

## Address redaction

Error reports, traces, program logs and metrics replace every IPv4, IPv6 and MAC address with an alias before they leave the router. The replacement covers exception and panic text, breadcrumbs, span descriptions and span data, log lines and their text attributes, metric text attributes, the diagnostics attachment, the subprocess output attachments, the diagnostics snapshot of an hourly observation and the text of a network identity lookup error.

| Address                                                                                                                                                   | Alias                    |
| --------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------ |
| `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`                                                                                                           | `<private-ip-N>`         |
| `100.64.0.0/10`                                                                                                                                           | `<carrier-nat-ip-N>`     |
| `169.254.0.0/16`                                                                                                                                          | `<link-local-ip-N>`      |
| `224.0.0.0/4`                                                                                                                                             | `<multicast-group-N>`    |
| `192.0.0.0/24` except `192.0.0.9` and `192.0.0.10`, `192.0.2.0/24`, `192.88.99.0/24`, `198.18.0.0/15`, `198.51.100.0/24`, `203.0.113.0/24`, `240.0.0.0/4` | `<special-purpose-ip-N>` |
| Any other IPv4 address                                                                                                                                    | `<public-ip-N>`          |
| Any IPv6 address                                                                                                                                          | `<ipv6-address-N>`       |
| MAC address written with colons, dashes or dots                                                                                                           | `<mac-N>`                |

One address has one alias inside one report, and the numbering starts at 1 in every report. A prefix length, a zone and a port follow the alias as written: `<private-ip-1>/24`, `<ipv6-address-1>%iptv`, `<private-ip-2>:53`. A dotted number with four parts, such as a version `1.2.3.4`, counts as an IPv4 address.

Sent as is:

- `0.0.0.0/8`, `127.0.0.0/8`, `255.0.0.0/8` with its netmasks and the broadcast address, `::` and `::1`.
- The configuration report of `--telemetry-presets`: the complete configuration file with its MAC, static address, routes and NAT destinations.
- The network identity of `--telemetry-network-identity`: public IP, ASN and PTR.
- The `destination` attribute of `nat.destination.packets` when the built-in provider profile you selected lists that exact prefix, such as `213.75.0.0/16` for `kpn`. Any other destination prefix carries an alias, such as `<public-ip-1>/21`. A custom profile sends every destination as an alias.
- Tags that udm-iptv sets itself: release, model, firmware, proxy inventory and installation ID.
- Hostnames, interface names and file paths.

`udm-iptv diagnose`, capture files, the local service log and the failure diagnostics on the terminal show the original addresses.

## Reporting priorities

- Failures, panics, lease acquisition/deconfiguration and service readiness retain reporting. Successful DHCP renewals, recoverable DHCP hook callbacks and health checks retain breadcrumbs but do not emit routine logs, metrics or standalone traces. Failed operations still report.
- Identical warnings are sent immediately once, then coalesced for 15 minutes across processes. The next occurrence after that window includes an `occurrences` count covering suppressed repeats and the new occurrence. Distinct warnings have independent windows. The bounded local warning file stores message hashes, timestamps and counts, not message text.
- DHCP, proxy and NAT output remains complete in local output. Remote reporting buffers only the latest 64 KiB per source (at most eight sources) and attaches those bytes to failures when both logs and errors are enabled. Healthy output, including blank lines, consumes no log events. Attachments preserve binary bytes and unterminated lines; older bytes are discarded from the buffer.
- Every five minutes, metrics report uptime, restarts and five multicast totals: routes, unresolved routes, packets, bytes and wrong-interface packets. Per-route metric series are not sent. This is at most 2,016 periodic metric samples per day, independent of route count; operation metrics are additional. Detailed per-route evidence remains in local diagnostics and failure snapshots.
- Healthy hourly observations are compact; detailed snapshots are collected when unhealthy or after a restart increase.

## Delivery diagnostics

Error messages, panic values and diagnostic attachments carry their full text after address redaction. Diagnostic reports larger than 256 KiB use gzip compression. Subprocess attachments have the separate tail limits described above.

Reporting remains bounded per category. Existing minute/day budgets are backstops, separate from content selection. Exhausted budgets, inaccessible settings or rate files, queue flush timeouts, transport errors and server rejections do not print automatic delivery warnings to stderr. SDK client reports describe queue and backoff losses, but may remain unsent when a short invocation exits. A successful queue flush is not an acknowledgement from Sentry. Configuration and observation reporting return queue/encoding/flush failures to their callers; automatic configuration reporting is best effort and local configuration history remains intact.

The service counts these delivery failures per signal and category, at most 64 counters, and sends the counts with the next hourly observation.

Breadcrumb history retains the newest 50 entries. Sentry Go v0.49.0 reads its span recorder limit from the global SDK hub: the reporter's 32-span client option does not enforce that recorder limit, whose unconfigured global default is 1,000. Exception conversion stops at unwrap depth 16, allowing up to 17 entries on a simple chain; joined errors may have more entries. These limits and deliberate content selection mean remote telemetry is not a complete archive.

## Feedback and identity

Share your experience when preset reporting is enabled:

```sh
udm-iptv telemetry feedback working --provider kpn
udm-iptv telemetry feedback problems
udm-iptv telemetry feedback not-using
```

Reset your reporting identity and local configuration history:

```sh
udm-iptv telemetry reset-id
```

Resetting does not delete previously sent reports.
