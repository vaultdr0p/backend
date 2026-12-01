# Vault demo

A one-command local demo of the disbursement vault feature against the
public Stellar **testnet** — no real keys, no hand-edited config files, and
isolated from any dev stack you already have running on this machine.

It brings up:

- The backend, with `ENABLE_VAULT=true` and pointed at the
  [current public testnet vault](https://github.com/vaultdr0p/contract#deployment)
  by default.
- A fresh demo tenant and admin login.
- The real `vaultdr0p/frontend` dev server (if you've cloned it next to this
  checkout), pointed at that backend, so you see the actual vault page:
  indexer health, the overview panel with the token's symbol, and the
  recipients table.

Nothing here signs or submits a vault transaction. The vault is read-only in
this app — see [README.md § Disbursement Vault](../README.md#disbursement-vault)
— so every Stellar keypair the script generates is throwaway and **unfunded**;
it only has to be syntactically valid to satisfy the backend's config at boot.

## Quickstart

```sh
mkdir vault-demo && cd vault-demo
git clone https://github.com/vaultdr0p/backend.git
git clone https://github.com/vaultdr0p/frontend.git   # optional, but see below
cd backend
./scripts/vault-demo.sh up
```

That's it. The script prints the dashboard URL and a one-time admin login
when it's done. Clone the frontend as a `frontend` directory *next to* this
one (as above) — the script looks for `../frontend` relative to the backend
checkout and starts its dev server automatically if it's there. Without it,
you still get a working backend and API; point your own frontend checkout at
it by setting `VAULTDEMO_FRONTEND_DIR` to its path, or see
["No frontend?"](#no-frontend) below.

Run it again any time — `up` is safe to repeat: it reuses the same demo
tenant, admin login and throwaway keys instead of generating new ones.

## Prerequisites

- **Docker**, with the `docker compose` v2 plugin (not the old standalone
  `docker-compose`).
- **Node 22** or newer, with `yarn` on `PATH` (Node 22 ships `corepack`,
  which can provide it — run `corepack enable` if `yarn -v` fails). Needed
  for two unrelated reasons: the script generates its throwaway Stellar
  keypairs with Node's own `crypto` module (no network, no extra install),
  and the frontend's dev server needs it to run at all.

Nothing else — no Go toolchain is needed on your machine; the backend is
built inside Docker.

## What you should see

Open the dashboard URL the script prints and sign in with the login it
printed. On the vault page:

- **A healthy indexer card.** The indexer polls Soroban RPC every few
  seconds; "Indexer: Healthy" means it's keeping up.
- **The overview panel, with a token symbol.** Balance, allocated, claimed
  and available amounts, each shown with the vault's token symbol (`XLM` for
  the default testnet vault) and the token's own decimals — read from the
  token contract itself, not assumed.
- **A "history missing" notice.** The default vault's `initialized` event is
  older than Soroban RPC's retention window, so the backend bootstraps the
  summary from a contract-state snapshot instead of full event history. This
  is expected and explained in the panel's "Technical details" — it does not
  mean anything is broken.
- **The recipients table**, with at least one allocation and its claim
  status.

<!-- SCREENSHOT PLACEHOLDER: paste a cropped screenshot of the vault page
     here (indexer card + overview panel + recipients table) once the stack
     is up. -->

### Seeing a degraded indexer

The default vault's indexer is healthy. To see the *degraded* state instead
— useful for reviewing that banner specifically — point the demo at the
legacy testnet vault, which the indexer has had far less reason to keep
current:

```sh
./scripts/vault-demo.sh up CB5HTYC4GZW67ET23SACDCWCCDQ3AKU4TYX7SAUQJSKS6LLQLYA4HG53
```

(Both contract IDs are from
[`vaultdr0p/contract`'s README](https://github.com/vaultdr0p/contract#deployment).)
This restarts the backend pointed at that contract; the demo tenant, login
and ports are unchanged.

<!-- SCREENSHOT PLACEHOLDER: paste a cropped screenshot of the degraded
     indexer card here. -->

## Pointing it at another vault

Pass a contract ID to `up`:

```sh
./scripts/vault-demo.sh up <contract_id>
```

Or set `VAULT_CONTRACT_ID` before running it. Either way this is remembered
in `dev/.vaultdemo/.env` (gitignored) until you change it again or run
`down`.

## Stopping and resetting

```sh
./scripts/vault-demo.sh down
```

Stops and removes the demo's own containers, network and Postgres volume —
**scoped to this demo's own compose project (`vaultdemo`)**, so it never
touches a developer's own `sdp` stack or its data. It also stops the
frontend dev server this script started, if any.

`down` followed by `up` is a full reset of the backend's state (fresh
database, tenant provisioned again from scratch) but keeps the same
throwaway keys, admin login and ports, read from `dev/.vaultdemo/.env`. To
reset those too, delete that directory before running `up` again.

## Other commands

```sh
./scripts/vault-demo.sh status   # container state + a quick indexer read
./scripts/vault-demo.sh logs     # follow the backend's logs (sdp-api)
./scripts/vault-demo.sh logs db  # ...or another service
```

## No frontend?

If you only cloned the backend, `up` still brings up a working API — it just
skips the dashboard and tells you so. You can:

- Clone `vaultdr0p/frontend` next to the backend checkout and re-run `up`.
- Point an existing frontend checkout at it: set `VAULTDEMO_FRONTEND_DIR` to
  its path before running `up`.
- Drive the API directly. `GET http://localhost:18000/vault/<contract_id>/status`
  is unauthenticated; the rest of `/vault/*` needs the dashboard login's
  session token, same as the real app.

## Troubleshooting

- **"port is already allocated"** — something else on your machine is using
  one of the demo's ports (18000/18002/18003/15433/12345/18080 by default).
  Most likely another `vaultdemo` run didn't shut down cleanly: try
  `./scripts/vault-demo.sh down` first. If a *different* project owns the
  port, there's nothing this script can safely do about that — it already
  avoids every port your own `sdp` dev stack uses by default.
- **Run it from the `backend` checkout, not from `dev/`.** `./scripts/vault-demo.sh`
  is a path relative to the repo root; running it from inside `dev/` (or any
  other directory) won't find it. The script itself resolves every other
  path relative to its own location, so once you invoke it correctly your
  current directory doesn't matter.
- **Changes don't show up after you edit the backend.** `up` always passes
  `--build`, but Docker's layer cache means an unrelated `go.sum` change
  invalidates the `go mod download` layer and makes a rebuild slower, not
  skipped — give it a minute. If you suspect a stale image regardless, `down`
  then `up` forces a clean container (not just a layer-cache check).
- **Wrong Node version.** The frontend needs Node 22. `nvm install 22 && nvm use 22`
  (or whatever version manager you use) before running `up` again. The
  script checks this upfront and tells you plainly if it's too old, rather
  than failing confusingly later inside the frontend build.
- **`yarn: command not found`.** Node 22 ships `corepack`, which can provide
  `yarn` without a separate install: run `corepack enable`, then re-run `up`.
  Without it, `up` still brings up the backend — it just skips the frontend
  and tells you why.
