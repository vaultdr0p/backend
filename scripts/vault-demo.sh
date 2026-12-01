#!/usr/bin/env bash
#
# One-command local demo of the disbursement vault feature against the
# public Stellar testnet. Brings up a throwaway backend stack (its own
# compose project, ports and Postgres volume — never touches a developer's
# own "sdp" stack) and, if a `vaultdr0p/frontend` checkout is found next to
# this one, the real frontend dev server pointed at it.
#
# The vault is read-only in this app: the backend only indexes contract
# events and reads contract state, it never signs or submits a vault
# transaction on the demo's behalf. So every Stellar keypair this script
# generates (SEP-10 signing, the HOST distribution account) is throwaway —
# it only has to be syntactically valid to satisfy the backend's required
# config at boot, and holds no funds with any real value either way. The one
# exception: the HOST distribution account IS funded, with testnet lumens
# via Friendbot (free, worthless play money), because tenant provisioning
# pays a new tenant's own distribution account from it — an unfunded host
# account makes provisioning itself fail, not just stay idle. Nothing here
# is a real credential; testnet only.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
DEV_DIR="$REPO_ROOT/dev"
STATE_DIR="$DEV_DIR/.vaultdemo"
ENV_FILE="$STATE_DIR/.env"
FRONTEND_LOG_FILE="$STATE_DIR/frontend.log"

PROJECT="vaultdemo"
TENANT_NAME="vaultdemo"
COMPOSE_FILES=(-f "$DEV_DIR/docker-compose-dev.yml" -f "$DEV_DIR/docker-compose-vault-demo.yml")
STACK_SERVICES=(db sdp-api)

DEFAULT_VAULT_CONTRACT_ID="CDJGWM7I3L4MJJ673AW2O5GX35Y7Z2DKPMGE4HWZFIMXMTI7KECWF2TN"
DEFAULT_API_PORT=18000
DEFAULT_METRICS_PORT=18002
DEFAULT_ADMIN_PORT=18003
DEFAULT_DB_PORT=15433
DEFAULT_FRONTEND_PORT=18080

FRONTEND_DIR="${VAULTDEMO_FRONTEND_DIR:-$REPO_ROOT/../frontend}"

log() { printf '%s\n' "$*" >&2; }
die() {
  log "vault-demo: $*"
  exit 1
}

usage() {
  cat <<'EOF'
Usage: scripts/vault-demo.sh <command> [args]

Commands:
  up [contract_id]   Start the demo stack (and the frontend dev server, if a
                      vaultdr0p/frontend checkout is found next to this one).
                      Safe to run again: reuses the same throwaway secrets,
                      tenant and admin login. Optional contract_id overrides
                      which vault contract to point the dashboard at.
  down                Stop the demo stack and remove ITS OWN containers and
                      volume only (never a developer's own "sdp" stack).
  status              Show container state and a quick read of the vault's
                      indexer status through the real API.
  logs [service]      Follow logs for one service (default: sdp-api).

Environment overrides (all optional):
  VAULTDEMO_FRONTEND_DIR   Path to a vaultdr0p/frontend checkout.
                           Default: ../frontend next to this checkout.
  VAULT_CONTRACT_ID        Vault contract to demo. Default: the current
                           public testnet vault.
EOF
}

# ---------------------------------------------------------------------------
# Prerequisites
# ---------------------------------------------------------------------------

check_prereqs() {
  command -v docker >/dev/null 2>&1 ||
    die "docker is not installed or not on PATH. Install Docker: https://docs.docker.com/get-docker/"

  docker compose version >/dev/null 2>&1 ||
    die "'docker compose' (the v2 plugin) is not available. Install/update Docker Desktop or the compose-plugin package."

  command -v node >/dev/null 2>&1 ||
    die "node is not installed or not on PATH. This script generates throwaway keys with it, and the frontend dev server needs it. Install Node 22: https://nodejs.org/"

  local node_major
  node_major="$(node -e 'process.stdout.write(String(process.versions.node.split(".")[0]))')"
  if [ "$node_major" -lt 22 ]; then
    die "node $(node -v) found, but the frontend needs Node 22 or newer. Install it (e.g. via nvm: 'nvm install 22')."
  fi
}

# ---------------------------------------------------------------------------
# Throwaway secrets / config
# ---------------------------------------------------------------------------

random_hex() {
  node -e 'process.stdout.write(require("node:crypto").randomBytes(24).toString("hex"))'
}

gen_keypair_json() {
  node "$SCRIPT_DIR/lib/stellar-keypair.mjs"
}

json_field() {
  # Reads JSON from stdin, prints the named top-level field.
  local field="$1"
  node -e "
    const data = JSON.parse(require('node:fs').readFileSync(0, 'utf8'));
    process.stdout.write(String(data['$field'] ?? ''));
  "
}

# Writes dev/.vaultdemo/.env once. Re-running 'up' reuses it: same ports,
# same throwaway keys, same tenant and admin login, so the stack and its
# tenant stay the ones already provisioned instead of drifting on every run.
ensure_env_file() {
  mkdir -p "$STATE_DIR"

  if [ -f "$ENV_FILE" ]; then
    log "vault-demo: reusing existing config at dev/.vaultdemo/.env"
    return
  fi

  log "vault-demo: generating throwaway config (testnet, unfunded keys)..."

  local sep10 distribution
  sep10="$(gen_keypair_json)"
  distribution="$(gen_keypair_json)"

  local sep10_public sep10_secret dist_public dist_secret
  sep10_public="$(printf '%s' "$sep10" | json_field publicKey)"
  sep10_secret="$(printf '%s' "$sep10" | json_field secretKey)"
  dist_public="$(printf '%s' "$distribution" | json_field publicKey)"
  dist_secret="$(printf '%s' "$distribution" | json_field secretKey)"

  local admin_api_key tenant_owner_password
  admin_api_key="$(random_hex)"
  tenant_owner_password="$(random_hex)"

  # Private to this machine: 0600, and the directory is gitignored outright.
  umask 077
  cat >"$ENV_FILE" <<EOF
# Generated by scripts/vault-demo.sh. Throwaway testnet-only values.
# Delete this file (or run './scripts/vault-demo.sh down') to start over
# with a brand new tenant, admin login and keys.
COMPOSE_PROJECT_NAME=$PROJECT
DATABASE_NAME=vaultdemo_mtn
PORT=$DEFAULT_API_PORT
METRICS_PORT=$DEFAULT_METRICS_PORT
ADMIN_PORT=$DEFAULT_ADMIN_PORT
VAULTDEMO_DB_PORT=$DEFAULT_DB_PORT
BASE_URL=http://localhost:$DEFAULT_API_PORT
SDP_UI_BASE_URL=http://localhost:$DEFAULT_FRONTEND_PORT
VAULT_CONTRACT_ID=${VAULT_CONTRACT_ID:-$DEFAULT_VAULT_CONTRACT_ID}
SEP10_SIGNING_PUBLIC_KEY=$sep10_public
SEP10_SIGNING_PRIVATE_KEY=$sep10_secret
DISTRIBUTION_PUBLIC_KEY=$dist_public
DISTRIBUTION_SEED=$dist_secret
DISTRIBUTION_ACCOUNT_ENCRYPTION_PASSPHRASE=$dist_secret
CHANNEL_ACCOUNT_ENCRYPTION_PASSPHRASE=$dist_secret
ADMIN_ACCOUNT=vaultdemo-admin
ADMIN_API_KEY=$admin_api_key
TENANT_OWNER_EMAIL=admin@vaultdemo.local
TENANT_OWNER_PASSWORD=$tenant_owner_password
EOF

  log "vault-demo: wrote dev/.vaultdemo/.env"
}

# Idempotent: Friendbot tops up an already-funded account rather than
# erroring, so this is safe to call on every 'up'. Needed before any tenant
# can be provisioned (see the big comment at the top of this file) — the
# host distribution account funds each new tenant's own one.
fund_distribution_account() {
  local pubkey
  pubkey="$(env_value DISTRIBUTION_PUBLIC_KEY)"
  log "vault-demo: funding the throwaway host distribution account via Friendbot..."
  if ! curl -sf "https://friendbot.stellar.org/?addr=$pubkey" >/dev/null 2>&1; then
    log "vault-demo: warning: Friendbot funding failed (network issue, or Friendbot is rate-limiting). Continuing — if this account was already funded by an earlier run, that's fine; if not, tenant provisioning below will fail clearly."
  fi
}

# Reads one KEY from the env file without exporting the whole thing (the
# file also holds the admin API key, which compose does not need to see
# outside of what docker-compose-vault-demo.yml already references).
env_value() {
  local key="$1"
  grep -m1 "^${key}=" "$ENV_FILE" | cut -d= -f2-
}

# ---------------------------------------------------------------------------
# Compose / stack lifecycle
# ---------------------------------------------------------------------------

compose() {
  docker compose -p "$PROJECT" --env-file "$ENV_FILE" "${COMPOSE_FILES[@]}" "$@"
}

wait_for_health() {
  local api_port="$1" attempt
  log "vault-demo: waiting for the API to come up on :$api_port..."
  for attempt in $(seq 1 60); do
    if curl -sf "http://localhost:$api_port/health" >/dev/null 2>&1; then
      log "vault-demo: API is up."
      return 0
    fi
    sleep 2
  done
  die "the API never became healthy on :$api_port. Run './scripts/vault-demo.sh logs sdp-api' to see why."
}

admin_curl() {
  # The admin API (tenant management) listens on ADMIN_PORT, a separate port
  # from the dashboard/API traffic on PORT.
  local method="$1" path="$2" admin_port admin_account admin_api_key
  shift 2
  admin_port="$(env_value ADMIN_PORT)"
  admin_account="$(env_value ADMIN_ACCOUNT)"
  admin_api_key="$(env_value ADMIN_API_KEY)"
  curl -sf -u "$admin_account:$admin_api_key" -X "$method" "http://localhost:$admin_port$path" "$@"
}

# Idempotent: skips creation if the tenant already exists, and polls until
# the backend's provisioning job (which funds the tenant's own distribution
# account from the host one, and adds its trustlines) finishes, same as it
# would through the setup wizard.
#
# Tenant provisioning queues several jobs onto a worker pool, more than one
# of which wraps the tenant's DB connection pool with its own Prometheus
# metrics — and more than one of those racing to register the same metric
# name at once reliably panics every worker but the first (observed with
# every tenant created this way; all first noticed during this feature's own
# development, nothing vault-specific about it). The tenant still finishes
# provisioning regardless, but the API process's metrics registry is left
# corrupted for the rest of its life: EVERY later request that wraps a pool
# the same way — in practice, every "/login" — fails with the same
# "duplicate metrics collector registration attempted" error. A restart
# gives the process a fresh registry with no new pool-wrapping race to lose,
# so it's done once, only right after a tenant is freshly provisioned here.
ensure_tenant() {
  local frontend_port="$1" freshly_created=0
  if admin_curl GET "/tenants/$TENANT_NAME" >/dev/null 2>&1; then
    log "vault-demo: tenant '$TENANT_NAME' already exists."
  else
    log "vault-demo: creating tenant '$TENANT_NAME'..."
    freshly_created=1
    local payload
    payload=$(node -e "
      process.stdout.write(JSON.stringify({
        name: '$TENANT_NAME',
        organization_name: 'Vault Demo',
        base_url: 'http://localhost:$(env_value PORT)',
        sdp_ui_base_url: 'http://localhost:$frontend_port',
        owner_email: '$(env_value TENANT_OWNER_EMAIL)',
        owner_first_name: 'Vault',
        owner_last_name: 'Demo',
        distribution_account_type: 'DISTRIBUTION_ACCOUNT.STELLAR.DB_VAULT',
      }));
    ")
    admin_curl POST "/tenants" -H "Content-Type: application/json" -d "$payload" >/dev/null
  fi

  log "vault-demo: waiting for tenant provisioning..."
  local attempt status
  for attempt in $(seq 1 60); do
    status="$(admin_curl GET "/tenants/$TENANT_NAME" | json_field status)"
    case "$status" in
    TENANT_PROVISIONED | TENANT_ACTIVATED)
      log "vault-demo: tenant is $status."
      if [ "$freshly_created" -eq 1 ]; then
        log "vault-demo: restarting the API once to clear a metrics-registration race from provisioning (see the comment on ensure_tenant in this script)..."
        compose restart sdp-api >/dev/null
        wait_for_health "$(env_value PORT)"
      fi
      return 0
      ;;
    esac
    sleep 2
  done
  die "tenant '$TENANT_NAME' never finished provisioning (last status: ${status:-unknown}). Run './scripts/vault-demo.sh logs sdp-api' to see why."
}

tenant_id() {
  admin_curl GET "/tenants/$TENANT_NAME" | json_field id
}

# The backend's own 'add-user --password' prompts interactively (via
# promptui) for the password, which does not survive being driven over a
# piped, non-interactive 'docker compose exec' — it reads a mangled,
# truncated value rather than erroring loudly, so this does not use it.
# Instead: create the user row without a password (idempotent — a duplicate
# email is treated as already-done, not an error), hash the real password
# the same way the app does (bcrypt, via a one-off 'go run' using the
# module cache already in the image — no network, no extra install), and
# write it directly with SQL. Safe to re-run: re-hashing and re-writing the
# same password is a no-op in effect.
ensure_admin_user() {
  local tid password email schema create_output
  tid="$(tenant_id)"
  password="$(env_value TENANT_OWNER_PASSWORD)"
  email="$(env_value TENANT_OWNER_EMAIL)"
  schema="sdp_$TENANT_NAME"

  log "vault-demo: ensuring the admin login's user row exists..."
  if create_output=$(compose exec -T sdp-api sh -c \
    "./stellar-disbursement-platform auth add-user '$email' Vault Demo --owner --roles owner --tenant-id '$tid' --database-url 'postgres://postgres@db:5432/$(env_value DATABASE_NAME)?sslmode=disable'" 2>&1); then
    : # created
  elif ! printf '%s' "$create_output" | grep -qi "already exists"; then
    log "$create_output"
    die "could not create the admin user row."
  fi

  log "vault-demo: setting the admin login's password..."
  compose exec -T sdp-api sh -c "cat > /tmp/vaultdemo-hashpw.go" <<'GOEOF'
package main

import (
	"fmt"
	"os"

	"golang.org/x/crypto/bcrypt"
)

func main() {
	h, err := bcrypt.GenerateFromPassword([]byte(os.Args[1]), bcrypt.DefaultCost)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Print(string(h))
}
GOEOF

  local hash
  hash="$(compose exec -T sdp-api sh -c \
    "cd /app/github.com/stellar/stellar-disbursement-platform && go run /tmp/vaultdemo-hashpw.go '$password'")"
  [ -n "$hash" ] || die "could not hash the admin password."

  compose exec -T db psql -v ON_ERROR_STOP=1 -U postgres -d "$(env_value DATABASE_NAME)" -c \
    "UPDATE ${schema}.auth_users SET encrypted_password = '$hash' WHERE email = '$email';" >/dev/null
}

print_login() {
  local api_port frontend_port email password
  api_port="$(env_value PORT)"
  frontend_port="$1"
  email="$(env_value TENANT_OWNER_EMAIL)"
  password="$(env_value TENANT_OWNER_PASSWORD)"

  cat <<EOF

🔐 Demo login (testnet, throwaway — not a real credential):
   Organization name: $TENANT_NAME
   Email:              $email
   Password:           $password

   Dashboard:  http://localhost:$frontend_port  (if the frontend dev server started — see above)
   API:        http://localhost:$api_port

This is printed once; it's also in dev/.vaultdemo/.env (gitignored) if you need it again.
EOF
}

# ---------------------------------------------------------------------------
# Frontend dev server
# ---------------------------------------------------------------------------

# Matched by the exact invocation below, not by the pid this script happened
# to capture at launch: `yarn start` forks a `sh -c "yarn git-info && vite
# ..."` child, which forks vite as *its* child, so `$!` right after `yarn
# start &` is the yarn CLI process, not vite — and yarn exits once vite is
# up, orphaning it under whatever reaps it. Killing that stale pid later is
# a silent no-op, so neither this nor stop_frontend rely on it.
frontend_is_running() {
  pgrep -f "vite --port $DEFAULT_FRONTEND_PORT" >/dev/null 2>&1
}

start_frontend() {
  local frontend_port="$1" api_port="$2" contract_id="$3"

  if [ ! -d "$FRONTEND_DIR" ]; then
    log "vault-demo: no frontend checkout found at $FRONTEND_DIR — skipping the dashboard."
    log "vault-demo: clone vaultdr0p/frontend next to this checkout (as '../frontend') to have this script run it too, or set VAULTDEMO_FRONTEND_DIR."
    return
  fi

  if frontend_is_running; then
    log "vault-demo: frontend dev server already running."
    return
  fi

  if ! command -v yarn >/dev/null 2>&1; then
    log "vault-demo: 'yarn' is required to run the frontend (it's this project's package manager) but isn't on PATH."
    log "vault-demo: try 'corepack enable' (ships with Node 22), then re-run 'up'. Skipping the dashboard for now."
    return
  fi

  if [ ! -d "$FRONTEND_DIR/node_modules" ]; then
    log "vault-demo: installing frontend dependencies (first run only; this can take a minute)..."
    (cd "$FRONTEND_DIR" && yarn install --silent)
  fi

  mkdir -p "$FRONTEND_DIR/public/settings"
  cat >"$FRONTEND_DIR/public/settings/env-config.js" <<EOF
// Generated by backend's scripts/vault-demo.sh. Gitignored.
window._env_ = {
  API_URL: "http://localhost:$api_port",
  STELLAR_EXPERT_URL: "https://stellar.expert/explorer/testnet",
  HORIZON_URL: "https://horizon-testnet.stellar.org",
  RECAPTCHA_SITE_KEY: "",
  SINGLE_TENANT_MODE: false,
  RPC_ENABLED: false,
  VAULT_CONTRACT_ID: "$contract_id",
  VAULT_NETWORK_PASSPHRASE: "Test SDF Network ; September 2015",
};
EOF

  log "vault-demo: starting the frontend dev server on :$frontend_port..."
  (
    cd "$FRONTEND_DIR"
    nohup yarn start --port "$frontend_port" >"$FRONTEND_LOG_FILE" 2>&1 &
  )

  local attempt
  for attempt in $(seq 1 30); do
    if curl -sf "http://localhost:$frontend_port/" >/dev/null 2>&1; then
      log "vault-demo: frontend is up on :$frontend_port (attempt $attempt)."
      return 0
    fi
    sleep 1
  done
  log "vault-demo: frontend didn't respond on :$frontend_port yet; check dev/.vaultdemo/frontend.log."
}

stop_frontend() {
  if frontend_is_running; then
    log "vault-demo: stopping the frontend dev server..."
    pkill -f "vite --port $DEFAULT_FRONTEND_PORT" 2>/dev/null || true
  fi
}

# ---------------------------------------------------------------------------
# Commands
# ---------------------------------------------------------------------------

cmd_up() {
  local contract_id_arg="${1:-}"
  check_prereqs
  [ -n "$contract_id_arg" ] && export VAULT_CONTRACT_ID="$contract_id_arg"

  ensure_env_file
  fund_distribution_account

  local api_port frontend_port contract_id
  api_port="$(env_value PORT)"
  frontend_port="$DEFAULT_FRONTEND_PORT"
  contract_id="$(env_value VAULT_CONTRACT_ID)"

  log "vault-demo: starting the backend stack (project '$PROJECT')..."
  compose up -d --build "${STACK_SERVICES[@]}"

  wait_for_health "$api_port"
  ensure_tenant "$frontend_port"
  ensure_admin_user
  start_frontend "$frontend_port" "$api_port" "$contract_id"
  print_login "$frontend_port"

  log "vault-demo: up. Vault contract: $contract_id"
}

cmd_down() {
  if [ -f "$ENV_FILE" ]; then
    stop_frontend
    log "vault-demo: stopping and removing the '$PROJECT' stack and its volume..."
    compose down -v
  else
    log "vault-demo: nothing to do (no dev/.vaultdemo/.env — the stack was never started, or was already removed)."
  fi
}

cmd_status() {
  [ -f "$ENV_FILE" ] || die "not started yet. Run './scripts/vault-demo.sh up' first."

  compose ps
  echo

  local api_port contract_id
  api_port="$(env_value PORT)"
  contract_id="$(env_value VAULT_CONTRACT_ID)"

  if curl -sf "http://localhost:$api_port/health" >/dev/null 2>&1; then
    echo "API: healthy on :$api_port"
    echo "Vault indexer status for $contract_id:"
    curl -sf "http://localhost:$api_port/vault/$contract_id/status" | node -e "
      const d = JSON.parse(require('node:fs').readFileSync(0, 'utf8'));
      console.log('  status:', d.status, '(' + d.reason + ')');
      console.log('  detail:', d.detail);
    " 2>/dev/null || echo "  (vault status endpoint not reachable without a tenant header; see the dashboard instead)"
  else
    echo "API: not responding on :$api_port"
  fi

  if frontend_is_running; then
    echo "Frontend: running, http://localhost:$DEFAULT_FRONTEND_PORT"
  else
    echo "Frontend: not running"
  fi
}

cmd_logs() {
  local service="${1:-sdp-api}"
  [ -f "$ENV_FILE" ] || die "not started yet. Run './scripts/vault-demo.sh up' first."
  compose logs -f "$service"
}

main() {
  local command="${1:-}"
  [ $# -gt 0 ] && shift

  case "$command" in
  up) cmd_up "$@" ;;
  down) cmd_down "$@" ;;
  status) cmd_status "$@" ;;
  logs) cmd_logs "$@" ;;
  -h | --help | help | "") usage ;;
  *)
    usage
    die "unknown command: $command"
    ;;
  esac
}

main "$@"
