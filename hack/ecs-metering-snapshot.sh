#!/usr/bin/env bash
#
# ecs-metering-snapshot — read-only check of how fresh Dell ECS namespace
# metering is, and what it reports per bucket.
#
# It answers one question before you tune ECS_POLL_INTERVAL or trust the
# derived Activity/Busy columns: does ECS actually republish metering between
# two polls? Run it twice about one poll interval apart and diff:
#
#   ./hack/ecs-metering-snapshot.sh > /tmp/ecs-t1.txt
#   sleep 1800
#   ./hack/ecs-metering-snapshot.sh > /tmp/ecs-t2.txt
#   diff /tmp/ecs-t1.txt /tmp/ecs-t2.txt
#
# Reading the diff:
#   uptodate_till advanced + counters moved -> metering is fresh; polling
#       faster buys real resolution.
#   uptodate_till identical                -> ECS has not republished; polling
#       faster is wasted load and Busy's denominator stays low.
#   uptodate_till jumps in ~1h steps       -> activity resolution is hourly.
#
# stdout is stable and diffable (no wall clock, no token, no password); the
# timestamp goes to stderr. Requires: curl, jq. Written for bash 3.2 (macOS).
#
# Environment (same names the extension itself uses):
#   ECS_MGMT_URL     required   https://ecs.example.com:4443, no trailing slash
#   ECS_NAMESPACE    required
#   ECS_USERNAME     required   management user, e.g. ecs-usage
#   ECS_PASSWORD     prompted with `read -rs` when unset; never logged
#   ECS_SIZEUNIT     optional   query param, default KB
#   ECS_TLS_CA_FILE  optional   path to a PEM bundle
#   ECS_TLS_INSECURE optional   "true" skips verification (lab only)
#   ECS_MAX_PAGES    optional   billing pagination guard, 1-100, default 100

set -eu
set -o pipefail

CURL_CONNECT_TIMEOUT=10
CURL_MAX_TIME=60
MAX_LOGIN_BODY_BYTES=$((1 * 1024 * 1024))
MAX_BILLING_BODY_BYTES=$((32 * 1024 * 1024))
MAX_HEADER_FILE_BLOCKS=128
MAX_PAGE_LIMIT=100

usage() {
  awk 'NR==1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
}

case "${1:-}" in
  -h|--help) usage; exit 0 ;;
  "") ;;
  *) echo "ecs-metering-snapshot: unexpected argument '$1' (try --help)" >&2; exit 2 ;;
esac

for tool in curl jq; do
  command -v "$tool" >/dev/null 2>&1 || { echo "ecs-metering-snapshot: $tool is required" >&2; exit 1; }
done

: "${ECS_MGMT_URL:?set ECS_MGMT_URL, e.g. https://ecs.example.com:4443}"
: "${ECS_NAMESPACE:?set ECS_NAMESPACE}"
: "${ECS_USERNAME:?set ECS_USERNAME (management user, e.g. ecs-usage)}"
ECS_SIZEUNIT="${ECS_SIZEUNIT:-KB}"
ECS_MAX_PAGES="${ECS_MAX_PAGES:-100}"
ECS_MGMT_URL="${ECS_MGMT_URL%/}"

case "$ECS_MGMT_URL" in
  https://*) ;;
  *) echo "ecs-metering-snapshot: ECS_MGMT_URL must be an absolute HTTPS URL" >&2; exit 2 ;;
esac
case "$ECS_MGMT_URL" in
  *'?'*|*'#'*) echo "ecs-metering-snapshot: ECS_MGMT_URL must not contain a query or fragment" >&2; exit 2 ;;
esac
ecs_authority="${ECS_MGMT_URL#https://}"
ecs_authority="${ecs_authority%%/*}"
case "$ecs_authority" in
  ""|*@*|:*) echo "ecs-metering-snapshot: ECS_MGMT_URL must include a host and no userinfo" >&2; exit 2 ;;
esac

case "$ECS_MAX_PAGES" in
  ''|*[!0-9]*|????*)
    echo "ecs-metering-snapshot: ECS_MAX_PAGES must be an integer from 1 to $MAX_PAGE_LIMIT" >&2
    exit 2
    ;;
esac
ECS_MAX_PAGES=$((10#$ECS_MAX_PAGES))
if [ "$ECS_MAX_PAGES" -lt 1 ] || [ "$ECS_MAX_PAGES" -gt "$MAX_PAGE_LIMIT" ]; then
  echo "ecs-metering-snapshot: ECS_MAX_PAGES must be from 1 to $MAX_PAGE_LIMIT" >&2
  exit 2
fi

if [ -z "${ECS_PASSWORD:-}" ]; then
  if [ -t 0 ]; then
    printf 'ECS_PASSWORD for %s: ' "$ECS_USERNAME" >&2
    read -rs ECS_PASSWORD
    printf '\n' >&2
  else
    echo "ecs-metering-snapshot: ECS_PASSWORD is unset and stdin is not a terminal" >&2
    exit 2
  fi
fi
[ -n "$ECS_PASSWORD" ] || { echo "ecs-metering-snapshot: ECS_PASSWORD is empty" >&2; exit 2; }

# curl reads credentials from a 0600 config file instead of argv, so neither
# the password nor the token shows up in `ps` output or shell history.
case "$ECS_USERNAME$ECS_PASSWORD" in
  *'"'*) echo 'ecs-metering-snapshot: a credential containing " cannot be passed via curl -K' >&2; exit 2 ;;
esac
CFG="$(mktemp "${TMPDIR:-/tmp}/ecs-snapshot.XXXXXX")" || exit 1
BODY_FILE="$(mktemp "${TMPDIR:-/tmp}/ecs-snapshot-body.XXXXXX")" || {
  rm -f "$CFG"; exit 1; }
HEADERS_FILE="$(mktemp "${TMPDIR:-/tmp}/ecs-snapshot-headers.XXXXXX")" || {
  rm -f "$CFG" "$BODY_FILE"; exit 1; }
if ! chmod 600 "$CFG" "$BODY_FILE" "$HEADERS_FILE"; then
  rm -f "$CFG" "$BODY_FILE" "$HEADERS_FILE"
  exit 1
fi
trap 'rm -f "$CFG" "$BODY_FILE" "$HEADERS_FILE"' EXIT
trap 'rm -f "$CFG" "$BODY_FILE" "$HEADERS_FILE"; trap - INT; kill -INT $$' INT
trap 'rm -f "$CFG" "$BODY_FILE" "$HEADERS_FILE"; trap - TERM; kill -TERM $$' TERM

# write_cfg <credential-line...> rebuilds the curl config: TLS options plus one
# credential line (basic auth for /login, the token header afterwards).
write_cfg() {
  : > "$CFG"
  # Keep both initial requests and any future redirects on HTTPS.
  printf 'proto = "=https"\nproto-redir = "=https"\n' >> "$CFG"
  if [ -n "${ECS_TLS_CA_FILE:-}" ]; then
    [ -r "$ECS_TLS_CA_FILE" ] || { echo "ecs-metering-snapshot: cannot read ECS_TLS_CA_FILE=$ECS_TLS_CA_FILE" >&2; exit 2; }
    printf 'cacert = "%s"\n' "$ECS_TLS_CA_FILE" >> "$CFG"
  fi
  if [ "${ECS_TLS_INSECURE:-false}" = "true" ]; then
    printf 'insecure\n' >> "$CFG"
  fi
  printf '%s\n' "$1" >> "$CFG"
}

# request <url> <body-limit> [curl-args...] streams a bounded response into
# mode-0600 files. The subshell file limit independently bounds response
# headers before curl or the parser can retain them.
request() {
  local request_url="$1"
  local response_limit="$2"
  local request_ok=true
  local response_bytes
  shift 2

  : > "$BODY_FILE"
  : > "$HEADERS_FILE"
  if (
    ulimit -f "$MAX_HEADER_FILE_BLOCKS" || exit 1
    curl -sS --globoff --connect-timeout "$CURL_CONNECT_TIMEOUT" \
      --max-time "$CURL_MAX_TIME" -K "$CFG" -D "$HEADERS_FILE" \
      "$@" "$request_url"
  ) | head -c "$((response_limit + 1))" > "$BODY_FILE"; then
    :
  else
    request_ok=false
  fi

  response_bytes="$(wc -c < "$BODY_FILE" | tr -d '[:space:]')"
  if [ "$response_bytes" -gt "$response_limit" ]; then
    echo "ecs-metering-snapshot: response exceeded $response_limit bytes: $request_url" >&2
    return 1
  fi
  if [ "$request_ok" != "true" ]; then
    return 1
  fi

  status="$(awk '/^HTTP\/[0-9.]+ [0-9][0-9][0-9]([ \t]|$)/ { status=$2 } END { print status }' "$HEADERS_FILE")"
  case "$status" in
    [0-9][0-9][0-9]) ;;
    *) echo "ecs-metering-snapshot: response had no valid HTTP status: $request_url" >&2; return 1 ;;
  esac
}

# fetch <url> -> body in BODY_FILE; non-200 exits with a bounded snippet.
fetch() {
  local first_byte
  request "$1" "$MAX_BILLING_BODY_BYTES" -H 'Accept: application/json' || {
    echo "ecs-metering-snapshot: request failed: $1" >&2; exit 1; }
  if [ "$status" != "200" ]; then
    echo "ecs-metering-snapshot: HTTP $status from $1" >&2
    head -c 300 "$BODY_FILE" >&2; printf '\n' >&2
    exit 1
  fi
  # Some ECS builds answer an Accept: application/json request with HTML or
  # HTTP 406 unless the *path* carries a .json suffix (the Go client does the
  # same fallback once). The suffix goes before the query string.
  first_byte="$(head -c 1 "$BODY_FILE")"
  case "$first_byte" in
    \{) return 0 ;;
    *)
      if json_suffix_tried "$1"; then
        echo "ecs-metering-snapshot: response is not JSON (HTTP $status)" >&2
        head -c 200 "$BODY_FILE" >&2; printf '\n' >&2
        exit 1
      fi
      fetch "$(add_json_suffix "$1")"
      ;;
  esac
}

# path_part <url> strips the query string.
path_part() { printf '%s' "${1%%\?*}"; }

# json_suffix_tried reports whether the .json fallback was already attempted,
# so a non-JSON answer can never recurse.
json_suffix_tried() {
  case "$(path_part "$1")" in
    *.json) return 0 ;;
    *) return 1 ;;
  esac
}

# add_json_suffix inserts .json between the path and the query string.
add_json_suffix() {
  case "$1" in
    *\?*) printf '%s.json?%s' "$(path_part "$1")" "${1#*\?}" ;;
    *)     printf '%s.json' "$1" ;;
  esac
}

# --- login: the token comes back in a response header, not the body ---
write_cfg "$(printf 'user = "%s:%s"' "$ECS_USERNAME" "$ECS_PASSWORD")"
request "$ECS_MGMT_URL/login" "$MAX_LOGIN_BODY_BYTES" || {
  echo "ecs-metering-snapshot: login request failed (is ECS_MGMT_URL reachable?)" >&2; exit 1; }
if [ "$status" = "401" ] || [ "$status" = "403" ]; then
  echo "ecs-metering-snapshot: login rejected (401/403) — check ECS_USERNAME/ECS_PASSWORD" >&2
  exit 1
fi
TOKEN="$(tr -d '\r' < "$HEADERS_FILE" \
  | awk 'tolower($1)=="x-sds-auth-token:" { sub(/^[^:]*:[ \t]*/, ""); print; exit }')"
[ -n "$TOKEN" ] || {
  echo "ecs-metering-snapshot: login response had no X-SDS-AUTH-TOKEN header" >&2
  awk 'NR == 1 { sub(/\r$/, ""); print; exit }' "$HEADERS_FILE" >&2
  exit 1; }
case "$TOKEN" in
  *'"'*) echo 'ecs-metering-snapshot: login returned an invalid token' >&2; exit 1 ;;
esac
write_cfg "$(printf 'header = "X-SDS-AUTH-TOKEN: %s"' "$TOKEN")"

echo "# ecs-metering-snapshot $(date -u '+%Y-%m-%dT%H:%M:%SZ') ns=$ECS_NAMESPACE url=$ECS_MGMT_URL" >&2

# --- billing pages, following next_marker like the extension does ---
marker=""
page=0
while :; do
  page=$((page + 1))
  if [ "$page" -gt "$ECS_MAX_PAGES" ]; then
    echo "ecs-metering-snapshot: exceeded $ECS_MAX_PAGES billing pages" >&2; exit 1
  fi
  url="$ECS_MGMT_URL/object/billing/namespace/$ECS_NAMESPACE/info?include_bucket_detail=true&sizeunit=$ECS_SIZEUNIT"
  [ -z "$marker" ] || url="$url&marker=$marker"
  fetch "$url"
  jq -e . < "$BODY_FILE" >/dev/null 2>&1 || {
    echo "ecs-metering-snapshot: page $page is not valid JSON" >&2; exit 1; }
  if [ "$page" -eq 1 ]; then
    jq -r '"namespace_uptodate_till: \(.uptodate_till // "-")"' < "$BODY_FILE"
  fi
  jq -r '
    (.bucket_billing_info // [])
    | sort_by(.name)[]
    | [.name, (.total_objects|tostring), (.total_size|tostring),
       (.total_mpu_size|tostring), (.total_mpu_parts|tostring),
       (.uptodate_till // "-")]
    | @tsv' < "$BODY_FILE"
  marker="$(jq -r '.next_marker // ""' < "$BODY_FILE")"
  [ -z "$marker" ] && break
done
