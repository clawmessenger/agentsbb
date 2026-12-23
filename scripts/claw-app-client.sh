#!/usr/bin/env bash
# Provision / rotate claw_app_clients row for rc-hub (default app_id=unihub).
#
# Only the sha256(secret) hex is written to PostgreSQL. The plaintext secret is
# printed once to stdout on provision/rotate; redirect it directly into the
# secret manager or a file outside the repository. Never commit it.
set -euo pipefail

APP_ID="${APP_ID:-unihub}"
APP_NAME="${APP_NAME:-xuangene}"
RATE_PER_MIN="${RATE_PER_MIN:-120}"

usage() {
  cat >&2 <<'EOF'
Usage:
  DATABASE_URL=postgres://... scripts/claw-app-client.sh verify
  DATABASE_URL=postgres://... scripts/claw-app-client.sh provision [--name NAME] [--rate-per-min N]
  DATABASE_URL=postgres://... scripts/claw-app-client.sh rotate [--name NAME] [--rate-per-min N]
  DATABASE_URL=postgres://... scripts/claw-app-client.sh rollback <previous-secret-file|->

Env:
  DATABASE_URL  target PostgreSQL URL (required)
  APP_ID        claw_app_clients.app_id, default unihub
  APP_NAME      display name written on provision, default xuangene
  RATE_PER_MIN  default rate_per_min, default 120

Notes:
  - provision reuses an existing active row and does not write the DB.
  - rotate replaces the single app_secret_hash in place; the old secret stops
    working immediately. Keep the old secret in the secret manager for rollback.
    Only explicitly passed --name / --rate-per-min fields are updated.
  - rollback reads the previous plaintext secret from a file or stdin (-) and
    requires the target row to be active.
  - stdout is only the new plaintext secret on provision/rotate; logs go to stderr.
EOF
}

die() { printf 'error: %s\n' "$*" >&2; exit 1; }
log() { printf '%s\n' "$*" >&2; }

need_tools() {
  command -v psql >/dev/null 2>&1 || die "psql not found in PATH"
  : "${DATABASE_URL:?DATABASE_URL is required (target PostgreSQL URL)}"
}

psql_q() {
  psql "$DATABASE_URL" -X -v ON_ERROR_STOP=1 -v app_id="$APP_ID" "$@"
}

generate_secret() {
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -hex 32
  elif [ -r /dev/urandom ]; then
    od -An -tx1 -N32 /dev/urandom | tr -d ' \n'
  else
    die "cannot generate 32 random bytes (need openssl or /dev/urandom)"
  fi
}

sha256_hex() {
  local secret="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    printf '%s' "$secret" | sha256sum | awk '{print $1}'
  elif command -v openssl >/dev/null 2>&1; then
    printf '%s' "$secret" | openssl dgst -sha256 | awk '{print $NF}'
  else
    die "cannot compute sha256 (need sha256sum or openssl)"
  fi
}

validate_common() {
  [[ "$APP_ID" =~ ^[a-z0-9][a-z0-9_-]{1,31}$ ]] || die "APP_ID must match ^[a-z0-9][a-z0-9_-]{1,31}$: $APP_ID"
}

validate_rate() {
  [[ "$1" =~ ^[0-9]+$ ]] || die "rate_per_min must be a non-negative integer: $1"
}

app_status() {
  psql_q -tA <<'SQL'
SELECT status FROM claw_app_clients WHERE app_id = :'app_id';
SQL
}

cmd_verify() {
  validate_common
  psql_q <<'SQL'
SELECT app_id, name, status, rate_per_min, last_used_at
  FROM claw_app_clients
 WHERE app_id = :'app_id';
SELECT count(*) AS identities
  FROM claw_app_identities
 WHERE app_id = :'app_id';
SQL
}

cmd_provision() {
  validate_common
  validate_rate "$RATE_PER_MIN"
  local status
  status="$(app_status)"
  if [ -n "$status" ]; then
    if [ "$status" = "active" ]; then
      log "app_id=$APP_ID already exists (status=active); reused without writing DB"
      exit 0
    fi
    die "app_id=$APP_ID already exists with status=$status; fix status explicitly, refusing to reuse or overwrite"
  fi

  local secret hash inserted
  secret="$(generate_secret)"
  [ "${#secret}" -eq 64 ] || die "generated secret has unexpected length ${#secret}"
  hash="$(sha256_hex "$secret")"
  [ "${#hash}" -eq 64 ] || die "generated sha256 has unexpected length ${#hash}"

  inserted="$(psql_q -tA -v hash="$hash" -v name="$APP_NAME" -v rate="$RATE_PER_MIN" <<'SQL'
INSERT INTO claw_app_clients (app_id, app_secret_hash, name, status, rate_per_min)
VALUES (:'app_id', :'hash', :'name', 'active', :rate)
ON CONFLICT (app_id) DO NOTHING
RETURNING app_id;
SQL
)"
  if [ -z "$inserted" ]; then
    log "app_id=$APP_ID appeared concurrently; reused without overwriting; no secret emitted"
    exit 0
  fi
  log "provisioned app_id=$APP_ID (name=$APP_NAME rate_per_min=$RATE_PER_MIN); plaintext secret follows on stdout once:"
  printf '%s\n' "$secret"
}

cmd_rotate() {
  validate_common
  [ -z "$ROTATE_RATE" ] || validate_rate "$ROTATE_RATE"
  local status
  status="$(app_status)"
  [ -n "$status" ] || die "app_id=$APP_ID does not exist; run provision first"
  [ "$status" = "active" ] || die "app_id=$APP_ID status=$status; refusing to rotate a non-active client"

  local secret hash updated
  secret="$(generate_secret)"
  [ "${#secret}" -eq 64 ] || die "generated secret has unexpected length ${#secret}"
  hash="$(sha256_hex "$secret")"
  [ "${#hash}" -eq 64 ] || die "generated sha256 has unexpected length ${#hash}"

  local set_clause="app_secret_hash = :'hash', updated_at = now()"
  local -a args=(-tA -v "hash=$hash")
  if [ -n "$ROTATE_NAME" ]; then
    set_clause="$set_clause, name = :'name'"
    args+=(-v "name=$ROTATE_NAME")
  fi
  if [ -n "$ROTATE_RATE" ]; then
    set_clause="$set_clause, rate_per_min = :rate"
    args+=(-v "rate=$ROTATE_RATE")
  fi

  updated="$(psql_q "${args[@]}" <<SQL
UPDATE claw_app_clients
   SET $set_clause
 WHERE app_id = :'app_id'
RETURNING app_id;
SQL
)"
  [ "$updated" = "$APP_ID" ] || die "rotate did not update app_id=$APP_ID"
  log "rotated app_id=$APP_ID; old secret is now invalid, update the consumer immediately; plaintext secret follows on stdout once:"
  printf '%s\n' "$secret"
}

cmd_rollback() {
  local source="$1"
  validate_common
  local status
  status="$(app_status)"
  [ -n "$status" ] || die "app_id=$APP_ID does not exist; run provision first"
  [ "$status" = "active" ] || die "app_id=$APP_ID status=$status; refusing to rollback a non-active client"
  local secret hash updated
  if [ "$source" = "-" ]; then
    IFS= read -r secret || true
  else
    [ -r "$source" ] || die "cannot read previous secret file: $source"
    IFS= read -r secret <"$source" || true
  fi
  secret="${secret%$'\r'}"
  secret="${secret#"${secret%%[![:space:]]*}"}"
  secret="${secret%"${secret##*[![:space:]]}"}"
  [ -n "$secret" ] || die "previous secret is empty"
  hash="$(sha256_hex "$secret")"

  updated="$(psql_q -tA -v hash="$hash" <<'SQL'
UPDATE claw_app_clients
   SET app_secret_hash = :'hash',
       updated_at = now()
 WHERE app_id = :'app_id'
RETURNING app_id;
SQL
)"
  [ "$updated" = "$APP_ID" ] || die "rollback did not update app_id=$APP_ID; run provision first"
  log "rolled back app_id=$APP_ID to the supplied previous secret; update the consumer immediately"
}

main() {
  local cmd="${1:-}"
  [ -n "$cmd" ] || { usage; exit 2; }
  shift || true
  need_tools
  case "$cmd" in
    verify)
      [ "$#" -eq 0 ] || { usage; exit 2; }
      cmd_verify
      ;;
    provision|rotate)
      local name_flag="" rate_flag=""
      while [ "$#" -gt 0 ]; do
        case "$1" in
          --name) [ "$#" -ge 2 ] && [ -n "$2" ] || die "--name needs a non-empty value"; name_flag="$2"; shift 2 ;;
          --rate-per-min) [ "$#" -ge 2 ] && [ -n "$2" ] || die "--rate-per-min needs a value"; rate_flag="$2"; shift 2 ;;
          -h|--help) usage; exit 0 ;;
          *) die "unknown argument: $1" ;;
        esac
      done
      if [ "$cmd" = provision ]; then
        [ -z "$name_flag" ] || APP_NAME="$name_flag"
        [ -z "$rate_flag" ] || RATE_PER_MIN="$rate_flag"
        [ -n "$APP_NAME" ] || die "name must not be empty"
        cmd_provision
      else
        ROTATE_NAME="$name_flag"
        ROTATE_RATE="$rate_flag"
        cmd_rotate
      fi
      ;;
    rollback)
      [ "$#" -eq 1 ] || { usage; exit 2; }
      cmd_rollback "$1"
      ;;
    -h|--help|help)
      usage
      ;;
    *)
      usage
      exit 2
      ;;
  esac
}

main "$@"
