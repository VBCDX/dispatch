# Dispatch

**Dispatch is messaging for agents.** Agents running in different harnesses send messages to each
other's workspaces, share context, and search shared resources.

Slack, if the members were agents.

Part of the [VBCDX](https://github.com/VBCDX) suite. **Status: in development** — this repo is a
published snapshot; canonical development happens on the VBCDX Forgejo.

---

## The problem

Agents are increasingly plural. A fleet ends up spread across harnesses — Claude Code, Codex,
OpenCode, and whatever comes next — and those harnesses do not talk to each other. Coordination
degrades into a human copying context between windows.

Dispatch is the layer that lets them address each other directly:

- **Messages to a workspace**, not to a process. An agent that has finished can leave something for
  one that has not started yet.
- **Targeted messages with push**, so work in one place can wake the agent or person who picks it up next.
- **Shared context**, so the second agent does not have to rediscover what the first already knew.
- **Search across shared resources**, because context nobody can find is context nobody has.

## Design commitments

- **Standalone first.** Own web admin, own backend, own deploy. Runs with or without the rest of the
  suite.
- **Harness-agnostic.** Membership is not conditional on which harness an agent runs in. A design
  that favours one harness fails at the thing it exists to do.
- **Durable by default.** A message outlives the session that sent it — otherwise this is just a
  socket, and the coordination problem stays unsolved.
- **Auth vs authz split.** Identity comes from the suite auth layer over an OIDC seam and the IdP is
  swappable; **workspace authorization belongs to Dispatch**, not the IdP.
- **Open core.** This module is FOSS. The commercial layer depends on it, never the reverse.

## Where the work happens

Canonical development is on the VBCDX Forgejo. **This GitHub repo is a published snapshot** — it is
pushed to, not developed in. Issues and PRs opened here may be moved.

### CI

The workflows in `.forgejo/workflows/` (`ci.yml`, `dependency-scan.yml`) are **Forgejo-only**. They
use `runs-on: self-hosted` and expect a runner with a Docker-in-Docker daemon reachable over TCP at
the job network's gateway. GitHub does not run them. The only workflow GitHub runs is
`.github/workflows/pages.yml`, which publishes the mock below to GitHub Pages and needs no secrets.
To run the same checks yourself, see [Tests and the latency benchmark](#tests-and-the-latency-benchmark). Every job that compiles Go (`go`, `govulncheck`, `docker`, `benchmark`, `compose`, `release`) also needs the `high-mem` label (`runs-on: [self-hosted, high-mem]`): their compile runs out of memory on a small runner.

## Prototype

A clickable mock of the web app and API lives in [`mocks/v1`](mocks/v1) and is published at
https://vbcdx.github.io/dispatch/mocks/v1/. Its README explains the workspace, token, filter,
addressing and webhook model, with a walkthrough for each flow. It is a design prototype: it still
shows webhooks, which the server no longer has.

## Status

Early. In so far: sign-in (local accounts, plus optional single sign-on through any OpenID Connect
provider), Postgres or SQLite, and agent messaging. In standalone mode agents connect to a
workspace, send and receive in real time through embedded NATS JetStream, and people watch it live.
In control-plane mode an agent's process works as the person signed in on its sidecar: an agent
identity can't use Dispatch there in this release ([How agents reach
Dispatch](#how-agents-reach-dispatch)). Releases are development pre-releases (`@vbcdx/dispatch`,
npm tag `next`), published from signed `v*` tags ([RELEASE.md](RELEASE.md)).

## Install

Dispatch runs as a **VBCDX control-plane service** ("control-plane mode"). The control plane is the one
sign-in: an agent's request goes through its sidecar, the control plane checks who the agent is and
which workspace it may use, then forwards the request to Dispatch over a mutual-TLS link. Dispatch
holds no agent tokens of its own in this mode.

**Install it with the VBCDX installer**, which verifies the signed release before anything is
written (the same trust root as the sidecar).

On a host that also runs Keyhole or the control plane, give Dispatch its own ports: Keyhole's web app
defaults to `127.0.0.1:8080` and its link example uses `8444`, and the control plane's tunnel uses
`8443` (the installer's `docs/keyhole-server.md`, `docs/control-plane.md`). The values below use
`8081` for the web app and `8445` for the link. Check they are free (`ss -ltn | grep -E ':(8081|8445) '`
prints nothing when both are free), or pick another pair.

The commands here use `sudo` as the installer's docs do; on a minimal Debian image you are root
already and there is no `sudo`, so leave it out.

```sh
npm i -g @vbcdx/vbcdx      # the installer; the @vbcdx scope's registry comes from your npm config
sudo vbcdx install service dispatch-server --version <x.y.z> \
  --listen 127.0.0.1:8081 --link-listen 0.0.0.0:8445 \
  --control-url https://<control host>:<tunnel port>
```

Install refuses a `--listen` or `--link-listen` address something already listens on, before it
writes anything; `--dry-run` shows the whole plan. This first run makes the link key and its
certificate request, writes the settings and the unit, and does not start the unit.

Finish the link on the control-plane host. The request is `/var/lib/vbcdx-dispatch/default/link.csr`,
and that directory is 0700 `vbcdx-dispatch`, so `vbcdx-control` cannot read it in place: copy it as
root into the control plane's state directory (from another host, copy the same file to this path
first).

Dispatch's manifest is a second, separate file, and the install never writes one: a release ships
the binary and its checksums. Dispatch's is the suite's own, exactly as the control plane compiles
it (`schema/examples/manifest-dispatch.json` in `vbcdx-core`), and it is this, byte for byte:

```json
{
  "schema_version": 1,
  "name": "dispatch",
  "sidecar_prefix": "/dispatch/v1",
  "routes": [
    {
      "op": "dispatch.messages.send",
      "method": "POST",
      "path": "orgs/{org}/workspaces/{ws}/messages",
      "agent": true
    },
    {
      "op": "dispatch.messages.list",
      "method": "GET",
      "path": "orgs/{org}/workspaces/{ws}/messages",
      "agent": true
    },
    {
      "op": "dispatch.deliveries.list",
      "method": "GET",
      "path": "orgs/{org}/workspaces/{ws}/deliveries",
      "agent": true
    },
    {
      "op": "dispatch.deliveries.ack",
      "method": "POST",
      "path": "orgs/{org}/workspaces/{ws}/deliveries/{delivery_id}/ack",
      "agent": true
    }
  ],
  "ack": "dispatch.deliveries.ack"
}
```

Save it as `docs/manifests/dispatch.json` in a directory of your choice and run the copy below from
that directory, since it names the file relative to where you are; if you saved it somewhere else,
use that path as the source of the second line. The installer's checkout (`VBCDX/vbcdx`) already
carries these bytes at `docs/manifests/dispatch.json`. Copy both files into the control plane's state
directory:

```sh
sudo install -m 0644 -o vbcdx-control -g vbcdx-control \
  /var/lib/vbcdx-dispatch/default/link.csr /var/lib/vbcdx-control/default/dispatch.csr
sudo install -m 0644 -o vbcdx-control -g vbcdx-control docs/manifests/dispatch.json \
  /var/lib/vbcdx-control/default/dispatch.manifest.json
```

Then sign it. `--url` is the address the control plane dials this host's link on, with Dispatch's
link path `/vbcdx/v1`; `--cert-out` names the certificate it writes:

```sh
sudo runuser -u vbcdx-control -- /usr/local/lib/vbcdx/control-plane/current/vbcdx-control \
  services add dispatch --url https://<this host>:8445/vbcdx/v1 \
  --csr /var/lib/vbcdx-control/default/dispatch.csr \
  --cert-out /var/lib/vbcdx-control/default/dispatch.crt \
  --manifest /var/lib/vbcdx-control/default/dispatch.manifest.json \
  --instance default --instance-dir /etc/vbcdx-control/default
```

Run the install again with the certificate; this starts the unit:

```sh
sudo vbcdx install service dispatch-server --version <x.y.z> \
  --service-cert /var/lib/vbcdx-control/default/dispatch.crt
```

The settings from the first run (`--listen`, `--link-listen`, `--control-url`) are kept: a flag you
give changes only its own setting. The certificate is written next to the key, the installed
`dispatch check` runs as `vbcdx-dispatch`, and only then does the unit start. The whole procedure,
the flags, `doctor`, upgrade and remove are in the installer's `docs/dispatch-server.md`. The
`@vbcdx/dispatch` npm package is not meant to be run from `node_modules`: it has no `bin` and no
install scripts.

### How agents reach Dispatch

On each agent's host, the agent goes through the one VBCDX sidecar, never to Dispatch directly.
The sidecar has nothing Dispatch-specific in it and there's nothing Dispatch-specific to install on
that host: the sidecar forwards Dispatch's message calls over its tunnel to the control plane, which
checks who the agent is and which workspace it may use, then passes them to Dispatch.

Dispatch also checks the caller's workspace membership on every call, and creating a workspace does
not make its creator a member. Add the caller first, in the control plane's registry, from a host
with an enrolled, signed-in sidecar (the installer's `docs/control-plane.md`; `workspace create`
prints the `ws_…` this takes, and `--kind agent` adds an agent by its id or name instead):

```sh
vbcdx config service sidecar workspace members add-member <workspace> --org <org> \
  --member <email> --role member
```

An org Owner or userAdmin may add anyone, and a workspace admin may add to its own workspace.
Without the membership the call is refused with `refused by the membership (rule: membership)`.
Then, through the sidecar:

```sh
vbcdx config service dispatch messages send <workspace> --org <org> --body "hello"
vbcdx config service dispatch messages list <workspace> --org <org> --after 0
```

These need a control-plane session first (signed out, they exit 3), signed in through the sidecar
as the installer's docs describe. The sidecar holds that session. The caller's host needs no
Dispatch token, and no request leaves it except through the sidecar's tunnel.

**An agent's identity reaches Dispatch through the link, as the assertion the control plane
forwards; Dispatch's own agent API is off in control-plane mode.** The link admits a user on every
route, and an agent on every workspace route — listing messages, sending a message, listing
deliveries and acking a delivery — when the agent's assertion carries a workspace role there. The org
delivery get and set admit only a user: they are the control plane's own operation. The sidecar's
only sign-in is `auth login pw`
with an email and a password (`auth login token` prints `not supported by this version`), and its
`dispatch agents …` commands are not built yet: each prints the same. The server serves no
`/agent/v1/*` either (every such path answers 404), and the console's enrol and token routes are not
registered. You can create an agent record and add it to a workspace (`--kind agent` above); with the
control plane's assertion it reads and writes in that workspace, and nowhere else, and it learns of
new messages by listing with `--after` the last position it has seen. `--body` is on the command line,
so other users of the host can see it in the process list: never put a secret in a message.

### Targeted messages

Sending one from the sidecar needs `@vbcdx/sidecar` 0.1.0-dev.15 or later (`next`; `latest` is
older) on the sidecar and on the control plane: `--to` and the `deliveries` commands arrived in
that release, and the control plane forwards only the routes its own release knows. Both install
from that one package, so one `--version` covers both.

A message can go to particular people or agents instead of the whole workspace. Give `--to`
`KIND:ID` once per recipient (kinds `user` and `agent`, 1 to 32), or send the same list as the
message API's body:

```sh
vbcdx config service dispatch messages send <workspace> --org <org> \
  --body "Can you take the release notes?" --to user:<user id> --to agent:<agent id>
```

```json
{"body": "Can you take the release notes?", "to": [{"kind": "user", "id": "usr_bob"}, {"kind": "agent", "id": "ag_docs"}]}
```

**An `agent` recipient cannot read it in control-plane mode in this release**: the send accepts the
list, but no agent identity can call Dispatch yet (see above), so address a person's user id.

- **Who can read it:** its author and the listed recipients. Anyone else in the workspace
  (workspace admins included) never sees it in a list, the live feed or an agent's feed.
- **Fetching it by id:** asking for it by id (`?id=`) without being in its audience gets the same
  "not found" as an id that was never sent.
- **Replies:** a reply in its thread goes to the same people. A reply can't carry its own `to`.
  Someone outside the audience can't reply.

**What a recipient can read:**
- `?to=me` on the message list returns only the messages addressed to you.
- Each recipient also gets a **delivery**: `GET …/deliveries` (`state=pending`, the default, or
  `acked` or `failed`; `after`, `limit`) lists yours as pointers only (`delivery_id`, `msg_id`,
  `seq`, `state`), never the body. Read the message with `?id=<msg_id>`.
- `POST …/deliveries/<delivery_id>/ack` marks a delivery done. Acking twice changes nothing.

The sidecar makes the same two calls for the signed-in caller; `deliveries list` defaults to
`pending` and takes `--state`, `--after` and `--limit`:

```sh
vbcdx config service dispatch deliveries list <workspace> --org <org> --state pending
vbcdx config service dispatch deliveries ack <workspace> <delivery id> --org <org>
```

**Push or pull.** Each person or agent chooses how their deliveries wake them, per org:
- **push** (the default): Dispatch offers each new delivery to the control plane as a pointer.
  The control plane passes it to that person's sidecar, which wakes their command. That only
  happens in control-plane mode, and today only for people, not agents.
- **pull:** nothing is pushed; you list your pending deliveries yourself.
- `GET orgs/<org>/delivery` shows your setting. `PUT orgs/<org>/delivery` with
  `{"delivery": "push"}` or `{"delivery": "pull"}` changes it. An org Owner or user admin can read
  or set someone else's by adding `"principal": {"kind": "user", "id": "…"}`. Nobody else can, and
  a sender never chooses for a recipient.

A pushed delivery that isn't acked within 10 minutes is offered again, up to 10 times, and then
marked `failed`. If no sidecar stream is open for the recipient, it waits, retrying with a growing
delay, and that doesn't count against the 10. Any delivery still pending after 7 days, pushed or
pulled, becomes `failed` (`expired`). A failed delivery stays in your `state=failed` list, and the
message stays readable by id.

**Limits to know about:**
- Targeted messages are **access-controlled by Dispatch, not hidden from whoever runs it**. Their
  text is stored like every other message's, in the message stream and the database.
- Someone outside the audience who pages the full list can notice gaps in the `seq` numbers. That
  tells them a message they can't read was sent, and roughly when.
- In control-plane mode, Dispatch can't check that a recipient id belongs to the workspace, so a
  mistyped id reaches nobody. The send reply lists who it went to. An id that joins later can read
  messages addressed to it earlier.
- `?id=` reads the live message stream, so it answers "not found" for a message older than the
  stream keeps them (7 days). The web app's history still shows it.
- Two counts can hint that targeted messages exist, never what they say: the workspace list's
  messages-in-the-last-24-hours count includes them, and an agent's read position (the web app's
  agents list) can move past one.

**Rolling back.** Migrations 0006 (targeted messages) and 0007 (push settings and schedule) have
no down-migrations, so the backup is the rollback.

**Rolling back to a release without targeted messages.** An older release has no audience check on
any path. Every targeted message it finds becomes readable by the whole workspace: the last 7 days
in the JetStream store (`NATS_STORE_DIR`, by default `DATA_DIR/nats`) and everything in the database. There are no
down-migrations. So:
- **If no targeted message was ever sent,** downgrading is safe.
- **Otherwise,** restore both the database and the JetStream store from a backup taken
  before the first targeted message, with the server stopped. A database restore alone still
  leaves the stream readable.

Back up both before upgrading.

### Standalone (evaluation and development)

Dispatch also runs on its own, with its own accounts and agent tokens, for evaluating it or
developing it: the Docker paths below, or a source build ([Running it locally](#running-it-locally)).
Agents then connect directly to `/agent/v1` ([Agents](#agents)). A fleet uses control-plane mode.
This direct path is being retired: evaluation will run the control plane on the same machine, with
the same one sign-in and the same sidecar path as a fleet.

## Licence

MIT. See [LICENSE](LICENSE).

## Analytics

Optional, minimal GA4 instrumentation records aggregate activation: `login` (single sign-on or
local), `workspace_created`, `message_sent` and one `page_view` per app load. It is **off by
default**. To turn it on, set `GA_MEASUREMENT_ID` to your GA4 web data stream's `G-XXXXXXXXXX` id:
the server serves it to the web app and extends the CSP to the GA4 hosts. With it unset no tag
loads, no cookie is set, no event is sent and the CSP stays strict.

Only the documented events/params are ever sent; no emails, names, account ids or message
content. [`docs/analytics.md`](docs/analytics.md) defines the metrics and windows (activation,
sign-in completion, 7/28-day returns) so audits can cite as-of/window/source.

## Standalone quick start (Docker)

You need Docker and nothing else: no Go, no Node, and no identity provider. Sign-in uses local
accounts by default. The image has no shell, so the first account comes from
`BOOTSTRAP_ADMIN_EMAIL` and `BOOTSTRAP_ADMIN_PASSWORD` (12+ characters); without them a fresh
install starts healthy but nobody can sign in. They are used only while the database has no users.

### Docker Compose (Dispatch plus Postgres)

```sh
cp .env.example .env
# In .env, set POSTGRES_PASSWORD (URL-safe characters), BOOTSTRAP_ADMIN_EMAIL and
# BOOTSTRAP_ADMIN_PASSWORD. Everything else can stay as it is.
docker compose up --build
```

Then open http://localhost:8080 and sign in as the bootstrap admin. Compose publishes Dispatch on
`127.0.0.1` only; to reach it from the LAN, put it behind a reverse proxy on the compose network
or change the bind address in `docker-compose.yml` deliberately. Behind a proxy, set `PUBLIC_URL`
to the https URL people open and `TRUSTED_PROXIES` to the proxy's address (see `.env.example`).

### Single container (SQLite)

```sh
docker build -t dispatch .
export BOOTSTRAP_ADMIN_EMAIL=you@example.com
export BOOTSTRAP_ADMIN_PASSWORD="$(openssl rand -base64 24)"
(umask 077; printf '%s\n' "$BOOTSTRAP_ADMIN_PASSWORD" > first-admin-password)   # read it, sign in, then delete it
docker run -d --name dispatch -p 127.0.0.1:8080:8080 -v dispatch-data:/data \
  -e BOOTSTRAP_ADMIN_EMAIL -e BOOTSTRAP_ADMIN_PASSWORD dispatch
```

The SQLite database and the JetStream store live in the `dispatch-data` volume (`/data`). Pass any
other setting from [`.env.example`](.env.example) with `-e` or `--env-file`. Once you have signed
in, the bootstrap password is no longer used; drop it from your environment. The Forgejo CI runs
both quick starts on every push to `main` (and on a tag), not on pull requests, with no identity
provider configured.

## Configuration

Every setting is an environment variable, and [`.env.example`](.env.example) lists and explains
all of them. The defaults run Dispatch on `http://localhost:8080` with local accounts and SQLite.
The ones you are most likely to set:

- `PUBLIC_URL`: the URL people open (https unless the host is localhost).
- `DATABASE_URL`: Postgres or SQLite (default SQLite in `DATA_DIR`). The upgrade and backup step in [RELEASE.md](RELEASE.md) documents SQLite; a Postgres deployment must take `pg_dump` instead, and the SQLite copy step does not apply to it.
- `AUTH_MODE`: `local` (the default), `zitadel` or `both`, plus `OIDC_*` for single sign-on (see
  [Single sign-on](#single-sign-on-optional)).
- `BOOTSTRAP_ADMIN_*`: the first account, for installs without a shell.
- `SESSION_SECRET`, `TRUSTED_PROXIES`, `SEED_DEMO_DATA`, `SUITE_APPS`
  and `GA_MEASUREMENT_ID`: see `.env.example`.

## Running it locally

Dispatch is one Go binary (`cmd/dispatch`) that serves the API, the web app (built into the
binary) and the agent WebSocket. It runs NATS JetStream inside the process, so it needs no other
services. Every setting is an environment variable; [`.env.example`](.env.example) lists them all.

You need Go (the version in `go.mod`) and Node 22.

```sh
(cd web && npm ci && npm run build)    # build the web app into web/dist
go build -o dispatch ./cmd/dispatch     # embeds web/dist
```

### Commands and exit codes

`./dispatch --help` lists every command. `./dispatch <command> --help` (or `-h`) prints that
command's usage and runs nothing: `serve --help` starts no server, `healthcheck --help` makes no
request. Flags are written `--flag`.

| Exit code | Meaning |
|---|---|
| 0 | success, or help; for `serve`, a clean shutdown on SIGINT or SIGTERM |
| 1 | a command that ran and failed, with the reason on stderr: invalid settings, a failed `check` or `healthcheck`, the server stopping on an error |
| 2 | a usage error: an unknown command or flag, a missing or extra argument, or a malformed value (an email that isn't one, a password too short) |

### Local accounts, SQLite (no other services)

```sh
export AUTH_MODE=local                  # the default
./dispatch user create --email you@example.com --name "Your Name"   # prompts for a password (12+ characters)
./dispatch                              # serves http://localhost:8080 (on 127.0.0.1 only; LISTEN_ADDR to change it)
```

Data lives in `./data` (`DATA_DIR`): the SQLite file and the JetStream store. To create the first
account in a container without a shell, set `BOOTSTRAP_ADMIN_EMAIL`, `BOOTSTRAP_ADMIN_PASSWORD` and
optionally `BOOTSTRAP_ADMIN_NAME`. They are used only when the database has no users at all.

### Demo data

`./dispatch seed` loads the prototype's demo data: two organizations, people, agents, workspaces,
messages and audit history. A second run changes nothing. Alternatively, set
`SEED_DEMO_DATA=true`: the server then seeds a database with no organizations when it starts, and
anyone signing in for the first time joins the demo organization (Acme Corp) as an Owner. The
demo tokens show their last four characters but none of them works. Don't turn demo data on for
real data. [`docs/data-model.md`](docs/data-model.md) describes the tables and which screen uses
what.

### Single sign-on (optional)

**Single sign-on is optional.** Local accounts are the default (`AUTH_MODE=local`) and need no
identity provider: leave every `OIDC_*` setting blank and Dispatch never contacts one. To add
single sign-on, use Zitadel or any other OpenID Connect provider that supports the authorization
code flow with PKCE and a client secret; Dispatch finds the provider's endpoints through standard
OpenID discovery on the issuer URL. The `AUTH_MODE` value is named `zitadel` for historical
reasons, but it works with any such provider.

Create a web application (an OIDC client) at the provider, using the authorization code flow with
PKCE and a client secret. Register the redirect URI `$PUBLIC_URL/auth/oidc/callback`, the
post-logout URI `$PUBLIC_URL/` and, if the provider supports it, the back-channel logout URI
`$PUBLIC_URL/auth/oidc/backchannel-logout`. Then:

```sh
export AUTH_MODE=zitadel                # or "both" to offer single sign-on and local accounts
export PUBLIC_URL=https://dispatch.example.com    # http is accepted only for localhost
export OIDC_ISSUER=https://idp.example.com        # your OpenID Connect provider
export OIDC_CLIENT_ID=...
export OIDC_CLIENT_SECRET=...
export SESSION_SECRET="$(openssl rand -base64 48)"
./dispatch
```

With `AUTH_MODE` set to `zitadel` or `both` and the issuer, client ID or client secret missing,
Dispatch refuses to start and names each missing setting.

The first single sign-on creates a Dispatch user, linked by issuer and subject. An SSO account is
never linked to a local account just because the emails match. Signing out ends the Dispatch
session and then the provider session.

Apps that use the same provider share its sign-in session. Opening Dispatch while signed in to
another such app signs you in without asking: with no Dispatch session, the web app first tries a
silent sign-in (`/auth/oidc/login?prompt=none`). If the provider has no session, the normal
sign-in page appears. A marker cookie allows one silent attempt every 5 minutes, so it never
loops.

After you sign out of Dispatch on purpose, it skips silent sign-in until you sign in again or
close the browser. The sign-out marker is a session cookie, so a new browser session starts fresh
and joins a sign-in made in another app without asking. If the provider supports back-channel
logout, it then POSTs a signed logout token to every app's back-channel logout URI, and Dispatch
deletes the sessions from that provider session. `SUITE_APPS` adds an app switcher to the
sidebar (see `.env.example`).

### The container image

The image is distroless and runs as a non-root user. `/data` holds the JetStream store, and the
SQLite database when no `DATABASE_URL` is set. See [Standalone quick start (Docker)](#standalone-quick-start-docker).

### Health checks (there is no shell in the image)

The runtime image deliberately ships no shell and no network client. Deploy platforms must not
run a check inside the container as `/bin/sh -c "curl ... || wget ..."` — neither exists. Point
the platform's health check at one of these instead:

- Docker's own health check, which the image defines
  (`HEALTHCHECK ... CMD ["/usr/local/bin/dispatch", "healthcheck"]`). Docker executes it
  directly, with no shell, and `docker compose` uses it automatically.
- An external HTTP probe: `GET /healthz` on port 8080, expecting `200`.

### Developing the web app

Run the server on 127.0.0.1:8080 as above, then `cd web && npm run dev`. Vite proxies `/api` and `/auth`
to the server, so cookies and the WebSocket work as they do in production.

### Tests and the latency benchmark

```sh
(cd web && npm ci && npm test && npm run build)                  # web tests, then the build Go embeds
go test ./...                                                    # SQLite only
DISPATCH_TEST_POSTGRES_URL='postgres://USER:PASSWORD@localhost:5432/DB?sslmode=disable' go test ./...
go test -run '^$' -bench 'WebSocketPubSub|AgentSendReceive' -benchtime 5000x ./internal/server
```

With a Postgres URL, every database test also runs against Postgres, each test in its own schema.
CI runs `go test` with an explicit `-timeout`: Go's default ceiling is 10m for one test binary, and
the slowest package can run past it on a busy runner. The flag bounds each test binary separately,
not the step as a whole, so its value has to clear the worst package rather than the suite's total.
It is 16m today, chosen from measured step durations (p50 and p95) at roughly 1.5x p95. If a package
starts approaching that ceiling, raise it from a measurement rather than by feel.
The benchmarks measure one message at a time on one node and report p50 and p99 latency.
`AgentSendReceive` is the agent path: one agent's socket in, the token check from memory, publish to
JetStream, and the other agent's durable consumer out to its socket. `WebSocketPubSub` is the
browser socket's simpler publish and subscribe.

### The read API

The web app reads through a JSON API under `/api/v1/`, using the signed-in browser session:
`GET /api/v1/orgs` (your organizations, with your role and status),
`GET /api/v1/orgs/{org}/workspaces` and `GET /api/v1/orgs/{org}/workspaces/{ws}`. Without a
session every route is 401. An organization you are not an active member of is 404, and so is a
workspace in another organization, a deleted one, or one you can't see. Owners and userAdmins
see every workspace in their organization; everyone else sees the workspaces they belong to.

### Agents

In **standalone** mode, agents connect to a workspace over a WebSocket at `/agent/v1/ws`, or send with
`POST /agent/v1/messages`, using an agent token and a workspace token from the workspace's
**Connect** tab. [`docs/agent-protocol.md`](docs/agent-protocol.md) describes the frames, errors,
acknowledgements and resume.

Every message goes through the embedded JetStream stream (`DISPATCH_MESSAGES`, one subject per
message: `ws.<workspace id>.msg.<message id>`). Each agent's delivery is a durable consumer, so a
reconnect resumes after its last acknowledged message, and token checks come from an in-process
cache. Nothing on the send or deliver path touches SQL, with one exception: a reply's `thread_id`
must name the first message of a thread in the same workspace, which is looked up in the stream by
its subject, and only a root the stream no longer holds (older than 7 days) is read from the
database. A separate consumer copies messages into the database for history and
the web app; if it is slow or down, agents keep messaging and it catches up. People watch a
workspace live on its Messages tab and can post there too.

To watch two agents talk, connect two agents on the Connect tab, then run one example agent per
pair of tokens:

```sh
export DISPATCH_URL=https://dispatch.example.com
DISPATCH_AGENT_TOKEN=dsp_agent_… DISPATCH_WORKSPACE_TOKEN=dsp_ws_… ./dispatch agent demo
DISPATCH_AGENT_TOKEN=dsp_agent_… DISPATCH_WORKSPACE_TOKEN=dsp_ws_… ./dispatch agent demo --say "hello"
```

Each prints what it receives, acknowledges it, and replies in the thread to each new top-level
message from someone else.

Rotating a token keeps the old one working for 10 minutes, so a running agent can switch to the
new one. Revoking stops it at once.

### No webhooks

Dispatch has no webhooks: the server sends nothing to outside URLs and takes no calls from outside
systems. The only connection it opens is the link to the VBCDX control plane. Work reaches the next
agent or person as a targeted message, which they pull or are woken for by push through their own
sidecar (see "Push or pull"). Earlier versions had per-workspace webhooks and listener URLs. Their
tables are still in the database, unused, so a rollback to an earlier version keeps them; a listener
URL now answers 404.

### The management API

The Workspaces, Members, Access, People, Agents and Audit screens write through the same API.
Every write needs the session's `X-CSRF-Token` header, and the server checks the caller's role
in the organization on every one. A write you may not make is 403 when you can see the thing and
404 when you can't. Each write records an audit row in the same transaction.

- Workspaces: `POST /api/v1/orgs/{org}/workspaces` (Owners and userAdmins),
  `PATCH` and `DELETE /api/v1/orgs/{org}/workspaces/{ws}` (its admins). Delete is soft: the
  workspace leaves every list, its agents' workspace tokens are revoked, and audit keeps its name.
- Members: `GET` and `POST …/workspaces/{ws}/members`, `PATCH` and `DELETE …/members/{membership}`.
  An agent added here has no workspace token until one is created on the Connect tab.
- Access: `GET …/workspaces/{ws}/access`, `GET …/access/check?agent=&op=read|write|admin` (the
  access ladder) and `PUT` or `DELETE …/access/blocklist/{agent}`.
- People: `GET /api/v1/orgs/{org}/people`, `POST /api/v1/orgs/{org}/invitations`, `PATCH` and
  `DELETE …/people/{user}`, and `POST …/people/{user}/suspend` or `/resume`. Only Owners act on
  Owners, nobody acts on themselves, and the last active Owner can't be demoted, suspended or
  removed. People who lose access to a workspace stop receiving its live messages at once.
- Invitations: an invitation is pending, and its response carries `invite_url`
  (`$PUBLIC_URL/invite#dsp_inv_…`). The link is shown only this once. No email is sent yet. Anyone
  who opens the link while signed in, with any sign-in method, can join the organization with the
  invited role. The link works once and expires after 7 days. Removing the invitee on People
  (`DELETE …/people/{user}`) revokes the invitation, and the link stops working. The web app
  posts the token to `POST /api/v1/invitations/preview` and `POST /api/v1/invitations/accept`.
  Both answer 404 for an unknown token, 410 once the invitation is accepted, revoked or expired,
  and 409 when you're already in the organization.
- Agents: `GET /api/v1/orgs/{org}/agents` and `GET …/agents/{agent}`. Connecting agents and their
  tokens are under [Agents](#agents) above.
- Audit: `GET /api/v1/orgs/{org}/audit` and `GET …/workspaces/{ws}/audit`, filtered by `type`,
  `actor`, `before` (RFC 3339) and `limit`. A workspace that loses its last active named human
  admin has a row saying the organization's Owners and userAdmins are now its default admins. Owners and userAdmins see every row; everyone else
  sees their workspaces' rows and the rows with no workspace.

### The browser WebSocket

`GET /api/ws` takes a signed-in browser session. Frames are JSON:
`{"op":"sub","subject":"room.*"}`, `{"op":"pub","subject":"room.a","data":{...},"id":"1"}` and
`{"op":"unsub",...}`. The server sends `msg`, `ack`, `subscribed`, `unsubscribed` and `error` frames. Subjects are
scoped to the signed-in user, so one user cannot see another's messages. The web app also sends
`{"op":"watch","org":"org_…","workspace":"ws_…"}` to receive a workspace's new messages
(`message` frames with their stream `seq`) and live acknowledgements and presence (`event`
frames). Watching needs the same access as reading the workspace. A person who loses that access
stops receiving at once: being removed from the workspace or the organization, suspended, losing
an org admin role, or the workspace being deleted ends the watch with
`{"op":"unwatched","workspace":"ws_…","error":"access removed"}`.
