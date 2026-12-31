# Documentation

This documentation describes the ShardPost code base; the sections below
carry the version and date they were written for. The architecture describes mechanisms that exist; concrete
operational results carry a date and a piece of evidence. Goals are marked
as goals. The product name is ShardPost, since 0.13.0 also in every
operational identifier.

## Reading paths

**New to the project:** [Overview](../README.md) → [Architecture](../ARCHITECTURE.md)
→ [Runtime and UML](architecture/runtime.md) → [Developer guide](development/README.md).

**Storage change:** [Storage guide](architecture/storage-guide.md) → [Consistency and data model](architecture/storage.md)
→ [Architecture decisions](decisions/architecture.md) →
[Tests and limits](development/quality.md).

**Operations:** [Configuration](configuration.md) → [Operations and releases](operations/README.md)
→ [Logs, metrics, and traces](observability.md). The day-to-day commands
are documented as [manual pages](man/README.md).

| Document | Contents |
|---|---|
| [Architecture](../ARCHITECTURE.md) | System boundaries, components, deployment, impact of outages |
| [Protocols, features and RFCs](protocols.md) | Per-protocol reference: capabilities, commands, methods, limits, deviations, RFC index |
| [Runtime and UML](architecture/runtime.md) | Go interfaces, login, delivery, IMAP states |
| [Storage guide](architecture/storage-guide.md) | How ShardPost uses Ceph, built up from the basics: Ceph, the pools, one account's objects, walkthroughs, programs, operator playbook, monitoring, sizing |
| [RADOS storage](architecture/storage.md) | Object layout, CAS, shards, intents, references, repair |
| [Developer guide](development/README.md) | Code map, build, tests, change paths, vendor fork |
| [Quality](development/quality.md) | Test levels, conformance limits, current and historical evidence |
| [Stage 8: operational administration](development/admin-stage.md) | Planned: shardpostctl, OpenAPI, mailboxes, ACL, quota, FTS, repairs, and migration |
| [Operations](operations/README.md) | Dependencies, safe diagnosis, release and rollback, running without Kubernetes |
| [Bench](operations/bench.md) | Bench pools, `shardpost bench populate/measure`, what an account costs in Ceph |
| [Configuration](configuration.md) | Viper, environment variables, secret files, log levels |
| [Sieve and learning](imapsieve.md) | Script execution, external programs, learning queue |
| [Quota](quota.md) | Grace, mailbox rules, warning programs, over flag |
| [Admin API and LDA](admin-api.md) | OpenAPI contract, shardpostctl, roles, local delivery |
| [MCP endpoint](mcp.md) | Read-only MCP endpoint over the admin API: tools, tokens, configuration, metrics |
| [JMAP](jmap.md) | Account state, session resource, API endpoint, blobs, what is built and what is not |
| [JMAP by example](jmap-examples.md) | A recorded send and receive through the Director, as JSON |
| [Manual pages](man/README.md) | `shardpostctl` command by command, with examples |
| [Observability](observability.md) | What the metrics mean, sampling, privacy, operational logs |
| [Architecture decisions](decisions/architecture.md) | Reasons for and consequences of the central design decisions |
| [Project name](decisions/project-name.md) | Candidates and a compatible rename |
| [Diagrams](diagrams/README.md) | Mermaid sources, SVGs, and reproducible rendering |

## Releases

What the releases brought, newest first:

- **0.59.2** (2026-12-31): IMAP sends the special-use attributes (`\Sent`, `\Trash` and so on) in every `LIST` and `LSUB` response, not only when a client asks with `RETURN (SPECIAL-USE)`. Mail clients that send a plain `LIST` now recognize these folders. See [Capabilities](protocols.md#capabilities).
- **0.59.1** (2026-12-31): an account shows each JMAP role on one mailbox only, the first by name, also when IMAP marks several with the same special-use attribute. A client that keeps its mailbox list has to read it again to lose an old duplicate. See [Mailboxes](jmap.md#mailboxes).
- **0.59.0** (2026-12-29): with `jmap.account_id: unique_user_id`, a principal has the id of its account. Clients show the `name` or `email` of `Principal/get` instead of the id and find a new person with `Principal/query` and the exact address; ACLs keep the account names, so nothing has to be converted. See [JMAP](jmap.md). Also new: the calendar part of delivered messages goes to a calendar server ([`calendar`](configuration.md#calendar-server-calendar)), and a new message can take over blobs of another JMAP server ([`jmap.file_service`](configuration.md#files-of-another-jmap-server-jmapfile_service)). Both are off by default.
- **0.58.1** (2026-12-29): `shardpost push` no longer converts the records of a worker that used account names as ids. After a switch from `account` to `unique_user_id`, it reports the shared accounts as revoked under their old ids, once and without a guarantee that every client gets it; clients learn the new ids from the session.
- **0.58.0** (2026-12-29): `jmap.account_id_attribute` is gone; `jmap.account_id: unique_user_id` takes the account id only from the attribute that the authentication backend names. Before the update, remove the setting from the configuration file, which does not load with it, and the variable `JMAP_ACCOUNT_ID_ATTRIBUTE`, which is ignored now. An installation that set only the attribute has to set `jmap.account_id: unique_user_id` as well and to let Nauthilus name the same attribute; otherwise its account ids change. See [Account ids](jmap.md#account-ids).
- **0.57.0** (2026-12-29): `jmap.account_id: unique_user_id` takes the JMAP account id from the attribute that Nauthilus names in `unique_user_id_field`; see [Account ids](jmap.md#account-ids). LMTP accepts message lines of up to 1 MiB.
- **0.56.1** (2026-12-29): security updates: Go 1.27.5, golang.org/x/net 0.64.0, OpenTelemetry 1.47.0, go-smtp 0.25.1.
- **0.56.0** (2026-12-29): `jmap.account_id_attribute` takes the JMAP account id from a directory attribute, off by default; see [Account ids](jmap.md#account-ids).
- **0.54.0** (2026-11-18): read-only MCP endpoint over the admin API.
- **0.53.0** (2026-11-14): JMAP request, method and partial-failure metrics, the RADOS notify latency measured, event counters at zero from the start of a process, and three counters corrected.
- **0.52.2** (2026-11-10): one rule set for new mailbox names in IMAP, JMAP, the admin API, delivery and `server.autocreate`; existing names stay reachable.
- **0.52.1** (2026-10-20): `Email/set` refuses a body part `type` with parameters instead of writing an empty `Content-Type`.
- **0.52.0** (2026-10-03): JMAP push partitions, job runner pods, online quota recount, mailbox lock (stages B16, B17, B18).
- **0.51.0** (2026-10-03): online reshard and rebuild of the full-text index without account lock, night window (stage B14i).
- **0.50.0** (2026-10-03): identifier dictionary filter and attached-header text preparation, off by default (stage B14h).
- **0.49.0** (2026-10-03): separate full-text caps, worker no-op fix, parallel conversions, fts stats; offline measurement for B14h (stage B14g).
- **0.47.0** (2026-10-02): system pool routing, fence and mark, registration roles, hotspot fixes (stage B11a).
- **0.46.0** (2026-10-02): full-text layout 3 is the default (with the cluster mark), fts_dict_convert legacy (stage B14c).
- **0.45.1** (2026-10-02): layout 3 switched on for all accounts; JMAP 503 with Retry-After for locked accounts.
- **0.45.0** (2026-10-02): full-text layout 3, off by default (stage B14b); 24 instead of 226 operations per delivery in the bench.
- **0.44.0** (2026-10-02): one read per posting shard, CAS backoff, bench probes (stage B14a).
- **0.43.0** (2026-10-02): delayed JMAP send (scaling stage R5), bench tool for stage R4.
- **0.42.0** (2026-10-02): intents, scrub and purge without per-account listings, sweep (scaling stage R3).
- **0.41.0** (2026-10-01): auth cache with cluster-wide flush, configurable Nauthilus client, JMAP wait queue and limits.
- **0.40.0** (2026-10-01): batch over all accounts, partitioned scrub with skip-if-idle, IMAP watch hub (scaling stage R2b).
- **0.39.0** (2026-10-01): no pool listing in running paths, per-account limits (scaling stage R2a).
- **0.38.0** (2026-10-01): job queue and expiry without listing, key rotation of the admin store (scaling stage R1b).
- **0.37.0** (2026-10-01): account directory (scaling stage R1a), ESORT.
- **0.36.0/0.36.1** (2026-10-01): the gaps of the protocol reference closed, imaptest without failures.
- **0.35.2** (2026-10-01): protocol fixes from the documentation audit.
- **JMAP Core 0.27.0** (2026-09-21): account-wide state, JMAP Core, release evidence.
- **0.13.0** (2026-09-18): lint cleanup, namespace/pool/identity move, current rollout.
- **0.12.0** (2026-09-16): rename and compatibility.
- **Logging 0.11.3** (2026-09-16): logging extension and the protocol evidence of the time.

## Evidence and history

- [Conformance results](../hack/conformance.md): versioned results, no blanket green.
- [Review round 1](review-round1.md), [2](review-round2.md), [3](review-round3.md),
  [4](review-round4.md), [5](review-round5.md), [6](review-round6.md): historical findings and changes.
- [Earlier architecture](history/architecture-before-2026-09-16.md),
  [earlier README](history/readme-before-2026-09-16.md), [build-out history](../ROADMAP.md).

Historical documents are kept as rationale and evidence. New
implementations follow the current code map and the interfaces that are
actually implemented. When a flow changes, its description, the Mermaid
source, and the rendered SVG are updated together.
