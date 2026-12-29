# ecs-phoenix-ext

Custom Uptime Phoenix extension: Dell ECS storage usage dashboard /
wallboard. Phoenix core stays health-only for S3; ECS metering lives here,
in its own image.

- Go 1.27.5+, `CGO_ENABLED=0`, stdlib `net/http`, server-rendered templates.
- Polls `GET /object/billing/namespace/{ns}/info?include_bucket_detail=true&sizeunit=KB`
  (source of truth for usage) plus, best-effort per poll:
  `GET /object/bucket?namespace={ns}` (per-bucket block_size / notification_size)
  and `GET /object/namespaces/namespace/{ns}` (default_bucket_block_size).
  Inventory failures never flip `/health/ready` — usage stays live, the UI
  notes "Bucket info unavailable" instead.
- Size units are **binary** (API `GB` means GiB; Dell KB 000273649).
- Bucket activity ("which bucket is busy") is **derived** from the change in
  objects / bytes / in-flight multipart parts between metering observations,
  and rolled up per hour. ECS billing exposes no request counters to a
  namespace-scoped management user, so write-side movement is all this tool
  can see — read traffic is invisible. See
  [Bucket activity](#bucket-activity-derived-write-side-only).
- Bucket quotas are ECS-native (Block Access thresholds from the bucket
  inventory poll) with 2-sample hysteresis before `/health/quota` goes 503.
  Namespace quota is also ECS-native now (the namespace-level `blockSize`
  threshold from `GET /object/namespaces/namespace/{ns}`). Quota-off buckets
  and namespaces show Unlimited; no quotas are operator-set in this tool. The
  dashboard and wallboard also show the **bucket quota sum** — the total of
  the Block Access thresholds requested by the buckets currently in the
  namespace (unlimited buckets add nothing).

## Dashboard columns (necessary only)

Bucket · Used (already includes incomplete multipart uploads) · Objects ·
Block · Notify are the ECS-native quota thresholds (UI: "Block Access at"
+ "Send Notification at", in GiB; API returns GiB and this tool normalizes
to bytes). Modes fall out of the two
numbers: Off (—/—) · Notification Only (—/X) · Block Only (X/—) ·
Block + Notify (X/Y); the dashboard labels the mode under the bucket name.
A 0/missing threshold means unset (quota off → Unlimited). The % bar and
/health/quota alert on the Block Access threshold; the Notify threshold
raises a yellow "notify threshold" warning.

Activity · Busy {window} are derived, not measured: the signed objects/h and
bytes/h change since the previous metering observation, and the hours with
movement over the hours actually measured. Both columns are sortable; a
bucket with no comparable baseline yet renders "—", never a fabricated zero.

## Bucket activity (derived, write-side only)

The management user this extension runs as is namespace-scoped
(`NAMESPACE_ADMIN`). Cluster-level surfaces — the dashboard API, `/vdc/nodes`,
node stats on `:9101` — need `SYSTEM_ADMIN`, and the NetworkPolicy only allows
ECS `:4443` anyway. Per-bucket request counters are therefore **not available
at any price this tool can pay**, so activity is derived from billing deltas:

| Signal | Meaning | Honest limit |
|---|---|---|
| `objects/h`, `bytes/h` | net ingest (+) or deletion/expiry (−) | net, not gross: overwrite-in-place and write-then-delete both look like zero |
| `mpu parts` | incomplete multipart parts in flight | a large upload shows before its objects exist |
| `Busy {window}` = N/Mh | movement in N of M measured hours | M is hours *measured*, not hours elapsed: a low M is little evidence either way |
| `always busy` badge | movement in ≥ half of ≥ 3 measured hours | still says nothing about reads |

A bucket serving heavy GET traffic with no writes renders as idle. That is a
property of ECS billing, not a bug here; the dashboard footer says so.

### The four non-moving states

"Nothing moved" has three different causes, and only one of them is idleness.
Which one the UI can prove depends on whether ECS reports `uptodate_till`:

| Cell reads | `state` in the API | Condition | Counts as a measured hour? |
|---|---|---|---|
| rates | `moved` | a counter changed since the baseline | yes, busy |
| `idle` | `idle` | `uptodate_till` advanced and nothing moved | yes, not busy |
| `no new metering` | `unrefreshed` | `uptodate_till` did **not** advance | no — ECS republished nothing, so there is nothing to measure |
| `no change observed` | `unchanged` | ECS omits `uptodate_till`, so idle and unrefreshed are indistinguishable | yes — the poll is the only available observation |
| `—` | `unknown` (activity is `null`) | no comparable baseline yet | no |

Many ECS builds omit `uptodate_till` **per bucket** even though the namespace
field is present, which puts every bucket in the `unchanged` row. That case is
handled deliberately: skipping those polls instead would leave
`BusyHours == ObservedHours` by construction, so anything that moved at all
would be flagged `always busy` and anything quiet would show no evidence.

Consequence worth knowing: the `stale sample` badge and the wallboard's stale
tier are derived from `uptodate_till`, so on a cluster that omits it per bucket
they never fire. Poll failures are still visible through the banner, `PollOK`
and `/health/ready`.

### The namespace metering marker

ECS publishes one namespace-level `uptodate_till` alongside the billing payload,
and it can lag wall clock by a long way. A production namespace reported
`2026-10-14T04:13:30Z` — roughly two days behind — while its per-bucket counters
kept changing between polls 30 minutes apart.

The dashboard and wallboard show it as **"Metering current to … (2d3h ago)"**
next to "Last poll", and `/api/buckets` exposes `namespace_uptodate_till` plus
`namespace_metering_age_seconds`. It is **display only**:

- It does not gate derived activity. If it did, a cluster like the one above
  would record nothing at all, because the marker never advances between polls.
- It does not drive the per-bucket `stale sample` badge, which comes from each
  bucket's own `uptodate_till`.
- It is not persisted, so it reads "—" until the first successful poll after a
  restart.

What the lag does mean for the numbers: a rate says when *this tool observed* a
change, not when the activity happened. If ECS republishes or backfills an older
window, the delta lands in the hour it was observed in. The dashboard footer
says this whenever the marker is present.

Mechanics:

- The diff baseline moves only when the values are proven current as of that
  poll — ECS advanced `uptodate_till`, or a counter moved. A run of polls that
  all return the same unrefreshed sample widens the window instead of charging
  hours of ingest to the last poll interval.
- Deltas fold into `ext_ecs_usage_activity_hourly` — one row per bucket per
  hour, so the table is bounded by hours, not by poll frequency. Ups and downs
  are stored separately so churn does not cancel out.
- The baseline is seeded from `ext_ecs_usage_state` on start, so a pod restart
  keeps diffing against the pre-restart observation.
- Activity is best-effort like inventory: a store failure there is logged and
  never flips `/health/ready`, quota hysteresis or the usage numbers.
- A failed poll records nothing. History is pruned to
  `ECS_ACTIVITY_RETENTION`.

## Local run (SQLite, no MariaDB needed)

```bash
export ECS_MGMT_URL=https://ecs.example.com:4443
export ECS_NAMESPACE=prod-ns
export ECS_USERNAME=ecs-usage
read -rs ECS_PASSWORD; export ECS_PASSWORD        # from your secret store
export DATABASE_DSN="file:./ecs-phoenix-ext.db"
export BASE_PATH=/                                # serve at / for go run
export LISTEN_ADDR=:8080                          # default is :80
export ALLOW_ANONYMOUS_READ=true                  # local development only

make run
# dashboard: http://localhost:8080/
# wallboard: http://localhost:8080/wallboard
```

Health probes (always open, no UI token):

```bash
curl -s localhost:8080/health/live
curl -s localhost:8080/health/ready    # 503 while ECS unreachable
curl -s localhost:8080/health/quota    # 503 when any bucket confirmed over
```

## Tests / lint

```bash
make test    # fixtures only; no live ECS needed
make vet
```

Tests are fixture-only (`make test`); they never contact a live ECS. There is
no live-ECS smoke suite in this repo.

## Environment

| Variable | Required | Default | Meaning |
|---|---|---|---|
| `ECS_MGMT_URL` | yes | — | `https://ecs.example.com:4443`, no trailing slash |
| `ECS_NAMESPACE` | yes | — | Namespace to poll (one namespace in v1) |
| `ECS_USERNAME` | yes | — | Management user (`ecs-usage`, role NAMESPACE_ADMIN) |
| `ECS_PASSWORD` | yes | — | From Secret. Never logged |
| `ECS_SIZEUNIT` | no | `KB` | Query param `sizeunit` |
| `ECS_POLL_INTERVAL` | no | `15m` | Go duration, minimum `1m` |
| `ECS_ACTIVITY_WINDOW` | no | `24h` | Rolling lookback behind the Busy column and the wallboard ranking, minimum `1h` |
| `ECS_ACTIVITY_RETENTION` | no | `336h` | How long hourly activity rows are kept (14d). Must be ≥ `ECS_ACTIVITY_WINDOW` and ≤ `2160h` |
| `ECS_TLS_CA_FILE` | no | — | Path to PEM |
| `ECS_TLS_CA` | no | — | Inline PEM |
| `ECS_TLS_INSECURE` | no | `false` | Lab only |
| `ECS_HTTP_TIMEOUT` | no | `60s` | Per management call |
| `LISTEN_ADDR` | no | `:80` | K8s container port |
| `DATABASE_DSN` | yes | — | MariaDB DSN **or** `file:/data/ecs-phoenix-ext.db` |
| `DATABASE_ENGINE` | no | inferred | `mariadb` or `sqlite` |
| `BASE_PATH` | no | `/storage` | Path prefix behind Ingress `/storage` |
| `PUBLIC_URL` | no | — | Optional absolute URL for logs |
| `UI_TOKEN` | optional with gateway identity or ticket mode | empty | Extension bearer credential. An authenticated dashboard request establishes a Secure, HttpOnly, `SameSite=Lax` session cookie scoped to `BASE_PATH`. Health probes stay open. |
| `PHOENIX_IDENTITY_SECRET` | optional with UI token or ticket mode | empty | HS256 secret (≥ 32 bytes) shared with the Phoenix extension gateway, used to verify `X-Phoenix-Identity` on dashboard, `/api/v1`, and `/mcp` routes. Empty refuses that header. See [Programmatic API and MCP](#programmatic-api-and-mcp) |
| `ALLOW_ANONYMOUS_READ` | no | `false` | Development-only opt-in for unauthenticated telemetry when neither authenticator is configured. Never enable on an ingress deployment |
| `PHOENIX_EXTENSION_ID` | no | `ecs-phoenix-ext` | The `aud` the gateway must sign for: this extension's id in Phoenix's catalog |
| `LOG_LEVEL` | no | `info` | slog level |

## MariaDB (dedicated schema and user, manual creation)

The plugin migrates its own `ext_ecs_usage_*` tables on start. MariaDB does
not treat a table-name fragment such as `ext_ecs_usage_%` as a prefix grant,
so the DBA provisions a **dedicated schema** instead of a grant on the
Phoenix application schema. Executable SQL is in `deploy/grants.sql`.
Substitute the password from your secret store before running it. Do not
reuse Phoenix's application credentials, and do not `GRANT` on `phoenix.*`.

`DATABASE_DSN` must select database `ecs_usage` (not the Phoenix application
schema). Schema-level rights cover tables added by later migrations; no
per-table grant update is required. If a dedicated schema is impossible,
`deploy/grants.sql` lists the current tables to grant explicitly — update
that list before deploying a migration that creates another table.

## Kubernetes shape

Separate Deployment (not a sidecar), Service, and an Ingress path
`/storage` **before** the catch-all `/`. See `deploy/manifests/`.
The standalone NetworkPolicy allows ECS `:4443`, MariaDB `:3306` to pods
labeled `app.kubernetes.io/component: mariadb` in the same namespace, and
TCP/UDP DNS only to `kube-system` pods labeled `k8s-app: kube-dns`. Adjust
both DNS selector values if the cluster's DNS add-on uses different labels.
For NodeLocal DNSCache, replace the DNS selector peer with an `ipBlock` for
the exact `localDnsIp` `/32` configured by the `node-local-dns` ConfigMap.
For an external database, replace the MariaDB pod selector with an ipBlock
of the database host only (see the comments in
`deploy/manifests/networkpolicy.yaml`) and set the port if it is not 3306.
Do not use an empty DNS destination or open `0.0.0.0/0`. Phoenix's own
NetworkPolicy is not widened; the chart-generated extension policy already
permits database egress and is a separate object.

Phoenix-side wiring (in the Phoenix chart overlay):

```yaml
extensions:
  - id: ecs-phoenix-ext
    title: Storage
    path: /storage
    image: ghcr.io/fiztoz/ecs-phoenix-ext:0.6.0
    port: 80
    readinessPath: /health/live
    database:
      secretName: ecs-phoenix-ext-db
```

`readinessPath` must be `/health/live`. That endpoint is serving readiness:
it stays 200 while the process can serve cached dashboard and wallboard
data. The chart default `/health/ready` is ECS dependency health and will
remove the only pod from Service endpoints during an ECS outage, which also
hides `/health/quota`. Keep pointing Phoenix HTTP monitors at the dependency
endpoint; do not use it as the Kubernetes probe.

Then add Phoenix HTTP monitors against:

- `{base}/health/ready` — ECS management plane unreachable
- `{base}/health/quota` — a bucket or namespace is confirmed over quota

### Existing Phoenix iframe and UI token

The current Phoenix chart rejects the retired `extensions[].uiToken` setting.
After checking the user's extension access, `GET /api/extensions/{id}/frame`
redirects to the configured dashboard path without credentials. Opening the
sidebar therefore requires the browser to already have an ECS dashboard
session or the request to carry credentials accepted by ECS.

With `UI_TOKEN` configured, an HTTPS dashboard request authenticated with
`Authorization: Bearer …` establishes the `ecs_ui_session` cookie. Its
opaque ID is stored in memory on the issuing replica. Authenticate again after
a restart. Have an authenticated ingress inject the bearer header from a
server-side Secret, never from a browser URL. Legacy `ui_token` bookmarks and
links from old Phoenix installations must migrate to clean URLs and independent
ingress authentication, or upgrade both sides and enable `ticket-v1`. Reusable
credentials in URLs or form bodies are no longer accepted. A credential in the
query receives `400` without a redirect or session. Rotate any reusable
credential previously put in a URL.

For the sidebar tab icon, Phoenix can use `{base}/icon.svg` — a
stroke-drawn `currentColor` bucket with fill level, so it adapts to light
and dark sidebars.

Quota overage is not an outage: it must not flip the `s3` heartbeat DOWN.

### Opt-in single-use Phoenix launches

A ticket-capable Phoenix installation can open this receiver in a same-origin
HTTPS iframe without sending a long-lived credential to the browser. Deploy
the updated ECS receiver on **all** replicas first, with the default launch
mode retained. Phoenix v0.6.10 supports the credential-free ingress mode.
Ticket issuance requires the Phoenix hub, chart and SPA that implement the
[extension launch contract](https://github.com/fiztoz/uptime-phoenix/issues/332).

For the ticket-enabled registration, configure the following on each ECS replica:

| Variable | Value |
|---|---|
| `PHOENIX_LAUNCH_MODE` | `ticket-v1` |
| `BASE_PATH` | Registered launch path, e.g. `/storage` |
| `PHOENIX_LAUNCH_EXTENSION_ID` | The exact Phoenix registration ID |
| `PHOENIX_LAUNCH_ORIGIN` | Public Phoenix origin, e.g. `https://phoenix.example.com` |
| `PHOENIX_LAUNCH_REDEEM_URL` | Fixed, trusted HTTPS URL ending in `/api/internal/extension-launch/v1/redeem` |
| `PHOENIX_LAUNCH_SECRET_FILE` | Read-only mounted Secret file with the dedicated receiver credential registered in Phoenix |
| `PHOENIX_LAUNCH_SESSION_KEY_FILE` | Read-only mounted Secret file with a different, receiver-private session key, identical across ECS replicas |

Generate each key independently from 32 random bytes, formatted as unpadded
base64url. Keep these secrets separate from the ECS management password, UI
token and gateway identity secret. Keep anonymous reads disabled. Allow
outbound HTTPS from ECS to the specific redemption service or ingress and
trust its certificate using the system CA bundle (or a mounted system bundle
via `SSL_CERT_FILE`). Terminate HTTPS at the public ingress, preserve the
original Host, route the complete `BASE_PATH` without rewriting it, and
exclude form bodies, credentials and cookies from ingress and application logs.
Keep the public Phoenix page's referrer policy at its default
`strict-origin-when-cross-origin` so the parent form sends its Origin. The
receiver sets `Referrer-Policy: no-referrer` on the exchange and response.

The standalone reference manifest enables the existing UI-token profile. An
operator choosing ticket-only dashboards can remove its required `UI_TOKEN`
env entry after configuring and mounting both ticket key files. Leave a
programmatic identity or API bearer configured when those clients are needed.

After all three Phoenix components support `ticket-v1`, opt in the ECS
registration. The browser POSTs the one-use, 60-second ticket to
`/storage/session`. Successful redemption redirects to `/storage/` and
sets a fresh five-minute, nonrenewable, host-only `ecs_dashboard_session`
cookie scoped to `/storage` with `Secure`, `HttpOnly`, `SameSite=None` and
`Partitioned`. The cookie opens the dashboard and wallboard across replicas.
API and MCP clients keep their independent credentials. Health monitors use
the existing public health endpoints. An expired or rejected launch displays
a prompt to reopen the dashboard from Phoenix.

After changing either mounted secret, restart every affected replica. For
receiver credential rotation, register the new verifier in Phoenix first and
retain the old verifier until every ECS replica has picked up the new file.
Session-key rotation invalidates existing dashboard cookies. To roll back,
coordinate changing both the registration and receivers back to ingress mode
and restore its independent authentication. Ticket-mode failures never use a
legacy URL token.

## Programmatic API and MCP

Every programmatic surface is read-only and served from the poller snapshot
and the activity history: no caller request ever reaches ECS. The
management user is NAMESPACE_ADMIN, so a passthrough would hand that role to
anyone who can call the API. A write operation, if one is ever added, gets
its own named endpoint, MCP tool and scope.

| Route | Returns |
|---|---|
| `GET {base}/api/v1/whoami` | the resolved caller: `subject`, `kind`, `scopes` |
| `GET {base}/api/v1/namespace` | namespace usage, quota, bucket quota sum (`bucket_quota_total_bytes`), poll health, roll-ups (`bucket_count`, `at_quota_buckets`, `confirmed_over_buckets`, `stale_buckets`, `hot_buckets`) |
| `GET {base}/api/v1/buckets` | buckets; query `sort` (`name`·`used`·`objects`·`used_percent`·`activity`), `prefix`, `at_quota=true`, `hot=true`, `limit` (1–1000). `total`/`truncated` tell a short page from a cut one |
| `GET {base}/api/v1/buckets/{bucket}` | one bucket (404 when unknown) |
| `GET {base}/api/v1/buckets/{bucket}/activity` | hourly derived activity; query `hours` (1–2160, default 24). Only measured hours are listed |
| `POST {base}/mcp` | MCP over Streamable HTTP |

Bucket and summary objects use the same shapes as `/api/buckets`, which is
unchanged.

**MCP.** Built on the official Go SDK
(`github.com/modelcontextprotocol/go-sdk`). It runs stateless over
Streamable HTTP with JSON responses: one POST per message, no
`Mcp-Session-Id`, so any replica answers and the gateway needs no affinity.
`GET`/`DELETE` answer 405, and the SDK negotiates the protocol revision.
Each request gets its own SDK server holding only the tools the caller's
scopes allow, so `tools/list` and `tools/call` cannot disagree. Arguments
are validated against the input schema (enums, bounds, no unknown fields)
before a handler runs. Cross-site browser POSTs get 403. Tools, all marked
`readOnlyHint` and all needing scope `read`:

| Tool | Arguments |
|---|---|
| `ecs_namespace_summary` | — |
| `ecs_list_buckets` | `sort`, `prefix`, `at_quota_only`, `hot_only`, `limit` (default 50) |
| `ecs_get_bucket` | `bucket` |
| `ecs_bucket_activity_history` | `bucket`, `hours` |

The `initialize` instructions tell the model that activity is write-side net
movement only, so it does not report a GET-heavy bucket as unused. Every
`tools/call` is logged with the caller's subject.

**Who may call.** Resolved per request, in this order:

1. `X-Phoenix-Identity` present → it must verify against
   `PHOENIX_IDENTITY_SECRET`, and its `scope` claim is the caller's scopes.
   A bad header, or one arriving while no secret is set, is a 401. It never
   falls back to the UI token.
2. `UI_TOKEN` set → `Authorization: Bearer` or the `ecs_ui_session` cookie
   (an opaque in-memory session id from a hand-off, not the token itself)
   grants `read`. Query parameters are not accepted on these routes.
3. Neither variable set → startup fails closed. Local development can
   explicitly set `ALLOW_ANONYMOUS_READ=true` to restore open read access.

If only `PHOENIX_IDENTITY_SECRET` is set, direct calls that do not come
through the gateway are refused.

The identity token is a compact HS256 JWT that Phoenix's extension gateway
signs for each request. Its claims are `iss=uptime-phoenix`,
`aud=PHOENIX_EXTENSION_ID`, `sub` (Phoenix user id), optional `name`/`kind`,
`scope` (space-separated, extension-local, e.g. `read`), `iat` and `exp`.
`exp − iat` must be at most 5 minutes, and 30 s of clock skew is tolerated.
Only `HS256` is accepted. The gateway, with per-user and per-extension grants that only admins can
give, is a proposal and not shipped Phoenix code:
[uptime-phoenix#188](https://github.com/fiztoz/uptime-phoenix/issues/188).

The dashboard's **API & MCP** button opens a usage guide (also linkable as
`{base}/#api-guide`). It shows the endpoints and client setup that match
how this instance is configured. It only shows whether credentials are set,
never their values.

Until the gateway ships, an MCP client can use the extension directly with
the UI token:

```bash
claude mcp add --transport http ecs https://phoenix.example.com/storage/mcp \
  --header "Authorization: Bearer $UI_TOKEN"
```

## Docker

Local:

```bash
make docker            # ghcr.io/fiztoz/ecs-phoenix-ext:dev
```

CI (this repo) runs `go vet` + fixture tests, then builds and publishes to
GHCR on every push to `main` and on version tags:

| Ref | Tags |
|---|---|
| `main` | `:dev`, `:sha-<short>` |
| `v0.6.0` | `:0.6.0`, `:0.6`, `:latest` |

```bash
git tag v0.6.0
git push origin v0.6.0
```

After the first successful publish, make the package public once:
**https://github.com/users/fiztoz/packages/container/ecs-phoenix-ext/settings**
→ Change visibility → Public. New packages stay private until you do that.

Pull:

```bash
docker pull ghcr.io/fiztoz/ecs-phoenix-ext:dev
```

Final image is distroless static, non-root, read-only root fs. Build image
is `golang:1.27.5-alpine` (Go ≥ 1.25 is required by CGO-free
`modernc.org/sqlite`).

## Fixtures

`internal/ecs/testdata/namespace_info.{json,xml}` are synthetic, redacted
fixtures matching the documented field set. `bucket_list.json` and
`namespace_meta.json` are the same for the inventory endpoints (subset of
EMCECS/python-ecsclient `BUCKET` / `NAMESPACE` schemas: block_size,
notification_size in GiB, default_bucket_block_size in raw bytes, plus
namespace-level blockSize/notificationSize in GiB). Real ECS answers are XML
rooted at `<object_buckets>` / `<namespace>` with `-1` meaning unset, extra
elements (softquota, retention, search metadata, links) ignored. If you
capture real payloads from the lab, redact names if needed but keep the field
set, and replace these files.

## Nice to have (not planned yet)

Ideas deliberately parked; none are scheduled:

- **Usage history / trends** — activity history now exists as hourly rollups
  (`ext_ecs_usage_activity_hourly`) feeding the Activity/Busy columns and the
  wallboard ranking. Still parked: per-poll resolution and sparklines, which
  would need a samples table with its own retention.
- **Prometheus `/metrics`** — used-bytes gauge plus poll success/error
  counters, next to the existing health endpoints.
- **Multi-namespace support** — v1 polls exactly one namespace by design.
