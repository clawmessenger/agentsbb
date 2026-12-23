#!/usr/bin/env bash
# Self-test for claw-app-client.sh using a stub psql (no database needed).
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
script="$here/claw-app-client.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

mkdir -p "$tmp/bin"
cat >"$tmp/bin/psql" <<'STUB'
#!/usr/bin/env bash
sql="$(cat)"
printf 'ARGS %s\n' "$*" >>"$STUB_LOG"
printf '%s\n' "$sql" >>"$STUB_LOG"
if [[ "$sql" == *"SELECT status FROM claw_app_clients"* ]]; then
  printf '%s' "${STUB_STATUS:-}"
  [ -z "${STUB_STATUS:-}" ] || printf '\n'
fi
if [[ "$sql" == *"RETURNING app_id"* ]]; then
  printf '%s\n' "${STUB_RETURN_APPID:-unihub}"
fi
STUB
chmod +x "$tmp/bin/psql"

export PATH="$tmp/bin:$PATH"
export DATABASE_URL="postgres://stub/db"
export APP_ID="unihub"
export STUB_LOG="$tmp/sql.log"

sha_of() { printf '%s' "$1" | sha256sum | awk '{print $1}'; }
fail() { echo "FAIL: $*" >&2; exit 1; }

# provision: existing active row is reused with no write, no secret emitted.
: >"$STUB_LOG"
out="$(STUB_STATUS=active "$script" provision 2>"$tmp/err")"
[ -z "$out" ] || fail "existing row must not emit a secret"
grep -q "RETURNING app_id" "$STUB_LOG" && fail "existing row must not insert"
grep -q "SELECT status FROM claw_app_clients" "$STUB_LOG" || fail "provision must check existing row"

# provision: new client emits 64-hex secret once and stores only its sha256.
: >"$STUB_LOG"
out="$(STUB_STATUS='' STUB_RETURN_APPID=unihub "$script" provision 2>"$tmp/err")"
[[ "$out" =~ ^[0-9a-f]{64}$ ]] || fail "provision secret is not 64 hex chars: $out"
hash="$(sha_of "$out")"
grep -q "hash=$hash" "$STUB_LOG" || fail "provision psql missing sha256(secret)"
grep -q "$out" "$STUB_LOG" && fail "plaintext secret leaked into SQL"
grep -q "INSERT INTO claw_app_clients" "$STUB_LOG" || fail "provision did not insert"

# rotate without overrides: updates only secret hash, must not touch name/rate.
old="$out"
: >"$STUB_LOG"
out="$(STUB_STATUS=active APP_NAME=xuangene RATE_PER_MIN=120 "$script" rotate 2>"$tmp/err")"
[[ "$out" =~ ^[0-9a-f]{64}$ ]] || fail "rotate secret is not 64 hex chars"
[ "$out" != "$old" ] || fail "rotate returned the same secret"
grep -q "UPDATE claw_app_clients" "$STUB_LOG" || fail "rotate did not update"
grep -q "hash=$(sha_of "$out")" "$STUB_LOG" || fail "rotate psql missing new hash"
grep -q "$out" "$STUB_LOG" && fail "rotate plaintext leaked into SQL"
grep -q "name =" "$STUB_LOG" && fail "rotate without --name must not update name"
grep -q "rate_per_min =" "$STUB_LOG" && fail "rotate without --rate-per-min must not update rate_per_min"
grep -q "name=" "$STUB_LOG" && fail "rotate without --name must not pass name"
grep -q "rate=" "$STUB_LOG" && fail "rotate without --rate-per-min must not pass rate"

# rotate with explicit overrides: only supplied fields are updated.
old="$out"
: >"$STUB_LOG"
out="$(STUB_STATUS=active "$script" rotate --name custom-name --rate-per-min 999 2>"$tmp/err")"
[[ "$out" =~ ^[0-9a-f]{64}$ ]] || fail "rotate --name/--rate-per-min secret is not 64 hex chars"
grep -q "name = :'name'" "$STUB_LOG" || fail "rotate --name did not update name"
grep -q "rate_per_min = :rate" "$STUB_LOG" || fail "rotate --rate-per-min did not update rate"
grep -q "name=custom-name" "$STUB_LOG" || fail "rotate --name value not passed"
grep -q "rate=999" "$STUB_LOG" || fail "rotate --rate-per-min value not passed"

# rollback: restores hash of the old secret read from stdin.
: >"$STUB_LOG"
out="$(printf '%s\n' "$old" | STUB_STATUS=active "$script" rollback - 2>"$tmp/err")"
[ -z "$out" ] || fail "rollback must not print secrets"
grep -q "UPDATE claw_app_clients" "$STUB_LOG" || fail "rollback did not update"
grep -q "hash=$(sha_of "$old")" "$STUB_LOG" || fail "rollback psql missing old hash"
grep -q "$old" "$STUB_LOG" && fail "rollback plaintext leaked into SQL"

# rollback on a non-active client is rejected without UPDATE.
: >"$STUB_LOG"
if printf '%s\n' "$old" | STUB_STATUS=disabled "$script" rollback - >/dev/null 2>"$tmp/err"; then
  fail "rollback on disabled client must fail"
fi
grep -q "UPDATE claw_app_clients" "$STUB_LOG" && fail "rollback on disabled client must not update"

# verify: runs the documented read-only checks.
: >"$STUB_LOG"
"$script" verify >/dev/null 2>&1
grep -q "SELECT app_id, name, status, rate_per_min, last_used_at" "$STUB_LOG" || fail "verify missing client query"
grep -q "FROM claw_app_identities" "$STUB_LOG" || fail "verify missing identities check"

# unset APP_ID defaults to unihub instead of failing under set -u.
: >"$STUB_LOG"
if ! ( unset APP_ID; "$script" verify >/dev/null 2>&1 ); then
  fail "unset APP_ID must not fail the script"
fi
grep -q "app_id=unihub" "$STUB_LOG" || fail "unset APP_ID must default to unihub"

# invalid app id is rejected before touching psql.
if APP_ID="Bad App" "$script" verify >/dev/null 2>&1; then
  fail "invalid APP_ID must fail"
fi

echo "claw-app-client.test.sh: ok"
