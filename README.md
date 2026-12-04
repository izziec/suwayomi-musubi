# suwayomi-musubi

suwayomi-musubi lets the [Musubi](https://github.com/ruiqimao/musubi) app read
from a [Suwayomi](https://suwayomi.org/) server you already run. It serves the
open `musubi.v1` API on top of Suwayomi, so your library, reading progress,
categories and history stay in Suwayomi, and the app sees them as a Musubi
library.

```
Musubi app ──HTTPS──▶ suwayomi-musubi ──▶ Suwayomi ──▶ your sources
```

The app only ever talks to suwayomi-musubi. Suwayomi can stay on a private
network, and its address and credentials never leave the machine running the
connector. Sign-in uses a single username and password from a config file, so
you don't need an identity provider.

**Contents:** [How it works](#how-it-works) ·
[Before you start](#before-you-start) · [Setup](#setup) ·
[Configuration](#configuration) · [Running as a service](#running-as-a-service) ·
[Maintenance](#maintenance) · [Security](#security) ·
[Limitations](#limitations) · [Development](#development) ·
[License](#license)

## How it works

**Suwayomi is the source of truth.** When you add a series, change categories,
read a page, mark chapters read or bookmark them in the app, the connector
makes the same change in Suwayomi through its GraphQL API. Reading history is
read live from Suwayomi, and refreshing the library from the app starts a
Suwayomi library update. Suwayomi still does all the fetching from sources.

**The connector keeps very little state of its own.** Its SQLite file holds
sign-in sessions, tokens and download links, nothing about your library. Back
up Suwayomi as you normally would; the connector's database only decides who
is signed in.

**Sync.** The app keeps a local copy of the library and asks for what changed
since it last synced. Suwayomi has no change log, so the connector builds one
in memory by comparing snapshots of Suwayomi's library. While an app has a live
connection open, the connector checks Suwayomi for changes every 30 seconds.
Because the change log lives in memory, restarting the connector makes each app
do one full re-sync, and after that it is incremental again.

**Catalogs.** Each Suwayomi source becomes a catalog you can browse in the app.
`suwayomi.languages` limits which ones are offered.

**Images** (covers, pages and source icons) are proxied through the connector
from Suwayomi, so the app never needs to reach Suwayomi directly.

**Offline reading.** When the app downloads a chapter, the connector fetches
its pages from Suwayomi (8 at a time, for up to 15 minutes), zips them into a
cache next to the database, and gives the app a private link to the archive.
Links and archives expire after 24 hours.

**Sign-in** follows the OAuth 2.0 authorization code flow with PKCE, which is
what the Musubi app expects. There are two modes:

- `password` (what `init-config` sets up): the connector shows its own sign-in
  page and checks the password against an
  [argon2id](https://datatracker.ietf.org/doc/html/rfc9106) hash in the
  config.
- `oidc`: the connector sends you to an OpenID Connect provider (Authentik,
  Keycloak, and so on) instead.

Access tokens last an hour and refresh automatically. A device that hasn't
been used for 30 days has to sign in again, and every device signs in again
at least every 90 days.

## Before you start

You need:

- **Suwayomi**, reachable from the machine that will run the connector. It
  can run with `authMode: NONE` or with basic auth (the connector then needs
  its username and password). Install the extensions you want and make sure
  you can read a chapter in Suwayomi's own UI first. That rules out most
  problems before the connector is involved.
- **A machine that stays on.** Linux (amd64 or arm64, so a Raspberry Pi 4 or
  newer, a NAS, a VPS or a Docker host all work) or macOS. The connector is a
  single static binary. Plan for about 40 MB of memory, plus about 20 MB for
  each sign-in happening at the same moment, and disk space for offline
  chapter archives (a few hundred MB if you download a lot).
- **HTTPS between your phone and the connector.** A reverse proxy such as
  Caddy or nginx, Tailscale Serve, or a Cloudflare Tunnel all work. Plain HTTP
  works on a home network, but your password and tokens then cross it
  unencrypted.
- **A Musubi client.** The iOS app is in
  [TestFlight](https://testflight.apple.com/join/1FnX9CWG). Any client that
  speaks `musubi.v1` will work.
- **Go 1.27 or newer**, only if you build from source.

## Setup

### 1. Get the binary

Download the release zip from the
[Releases page](https://github.com/izziec/suwayomi-musubi/releases) and pick
the binary for your system from its `bin/` folder:

```sh
mkdir -p ~/musubi
cp bin/suwayomi-musubi-linux-amd64 ~/musubi/suwayomi-musubi   # or linux-arm64, darwin-arm64, darwin-amd64
chmod +x ~/musubi/suwayomi-musubi
cd ~/musubi
```

On macOS, Gatekeeper may block a downloaded binary. Clear the flag with
`xattr -d com.apple.quarantine suwayomi-musubi`.

To build it yourself instead:

```sh
go build -o suwayomi-musubi .
```

To use Docker, skip to [Docker Compose](#docker-compose).

### 2. Create a config file

```sh
./suwayomi-musubi init-config
```

This asks a few questions and writes `config.yaml` in the current directory:

| Question | Default | What to enter |
| --- | --- | --- |
| Public URL | `http://localhost:8080` | The address you will type into the app, such as `https://musubi.example.com`. |
| Connector database path | `./data/connector.db` | Where to keep the SQLite file. The folder is created for you. |
| Suwayomi URL | `http://127.0.0.1:4567` | How the connector reaches Suwayomi. |
| Suwayomi username | (empty) | Leave empty if Suwayomi has no login. If you enter one, you're asked for the password next. |
| Expose Suwayomi's web UI | `n` | `y` also serves Suwayomi's own web UI at `/`, behind the connector's sign-in. |
| Sign-in username | `admin` | The username for the app. It isn't case-sensitive. |
| Sign-in password | | Entered twice. Only an argon2id hash is saved. |

The file is created with permissions `0600`, and the command refuses to
overwrite an existing one. It always listens on `0.0.0.0:8080`; to change
that, edit `server.host` and `server.port` afterwards.
[`config.example.yaml`](config.example.yaml) documents every setting.

### 3. Start it

```sh
./suwayomi-musubi serve
```

Use `serve -config /path/to/config.yaml` if the config is somewhere else. The
log prints `Server running` once it's listening. It starts even if Suwayomi is
down; requests then fail with `suwayomi unavailable` until Suwayomi is back.

### 4. Check that it's working

```sh
curl -s http://127.0.0.1:8080/.well-known/oauth-authorization-server
```

You should get a JSON document whose `authorization_endpoint` starts with your
public URL. If the host in it is wrong, fix `server.public_url`, because the
app uses these addresses to sign in.

### 5. Sign in from the app

Enter your public URL as the server address. The app opens the connector's
sign-in page; enter the username and password from step 2, and the app syncs
your Suwayomi library. You can add new series from the app by browsing
Suwayomi's sources.

## Configuration

Everything lives in one YAML file. This table covers the settings, and
[`config.example.yaml`](config.example.yaml) is a commented example of the whole
file (set up for `oidc` mode; `init-config` writes a `password`-mode one).

| Setting | What it does |
| --- | --- |
| `server.public_url` | The address the app uses to reach the connector. Sign-in redirects are built from it, so it must match exactly what you type into the app. No trailing slash. |
| `server.host`, `server.port` | The address and port to listen on. |
| `database.path` | The SQLite file. Offline chapter archives go in a `downloads/` folder next to it. |
| `suwayomi.url` | Suwayomi's address, as seen from the connector. |
| `suwayomi.username`, `suwayomi.password` | Suwayomi's basic-auth login. Set both or neither. |
| `suwayomi.languages` | Source languages to offer, such as `[en]` or `[en, pt-BR]`. `en` also matches regional variants like `en-US`. An empty list offers everything. Multi-language and local sources are always offered. |
| `suwayomi.proxy_ui` | When `true`, Suwayomi's web UI is served at `/` behind the connector's sign-in, so you can use it from anywhere without exposing Suwayomi. |
| `auth.mode` | `password` or `oidc`. If you leave it out, it defaults to `oidc`, for compatibility with older configs. |
| `auth.user_id` | A stable ID for your library. Changing it makes every app delete its local copy and sync from scratch. |
| `auth.username`, `auth.password_hash` | The login for `password` mode. Generate the hash with `init-config`. |
| `auth.redirect_uris` | Where sign-in is allowed to return to. Keep `musubi://auth/callback`, which is the Musubi app's. |
| `auth.oidc.*` | For `oidc` mode: `issuer`, `client_id`, `client_secret`, and optionally `allowed_groups`. Register `<public_url>/auth/callback` as the redirect URI with your provider. |

The config is checked when the connector starts, and it refuses to start if a
setting is missing, misspelled or invalid.

## Running as a service

### Docker Compose

The repository includes a Dockerfile and [`compose.example.yaml`](compose.example.yaml).
From a checkout of this repository (or the `src/` folder of a release zip):

1. Create `config.yaml` next to `compose.example.yaml`, either with the binary
   or with the `docker run` command at the top of `compose.example.yaml`. Set
   `database.path: /data/connector.db` so the database ends up in the Docker
   volume.
2. Start it:

   ```sh
   docker compose -f compose.example.yaml up -d --build
   ```

If Suwayomi runs in another container, `suwayomi.url` must use a name or
address the connector's container can reach, not `localhost`.
`compose.example.yaml` includes a commented-out Suwayomi service if you want to
run both together.

### systemd

Save this as `/etc/systemd/system/suwayomi-musubi.service`, changing the user
and paths to match your setup:

```ini
[Unit]
Description=suwayomi-musubi
After=network-online.target
Wants=network-online.target

[Service]
User=musubi
WorkingDirectory=/home/musubi/musubi
ExecStart=/home/musubi/musubi/suwayomi-musubi serve -config /home/musubi/musubi/config.yaml
Restart=on-failure
RestartSec=5s

[Install]
WantedBy=multi-user.target
```

Then enable it and follow the logs:

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now suwayomi-musubi
journalctl -u suwayomi-musubi -f
```

### HTTPS with Caddy

```caddy
musubi.example.com {
    reverse_proxy 127.0.0.1:8080
}
```

Set `server.public_url: https://musubi.example.com` and restart the connector.

## Maintenance

- **Updating.** Replace the binary and restart it, or run
  `docker compose -f compose.example.yaml up -d --build`. Database changes are
  applied automatically on startup. Each app does one full re-sync afterwards.
- **Changing the password.** Run `./suwayomi-musubi init-config -config
  /tmp/new.yaml` to generate a new hash, copy its `auth.password_hash` line
  into your real `config.yaml`, delete `/tmp/new.yaml`, and restart. On startup
  the connector notices the new hash and signs out every device, so an old
  session can't outlive the old password.
- **Backups.** Your library lives in Suwayomi, so back that up. The connector's
  database only holds sign-in sessions; losing it just means signing in again.
  The `downloads/` folder is a cache and can be deleted at any time.
- **New chapters** show up after a library refresh, which you can start from
  the app, or after Suwayomi's own scheduled updates.
- **Moving to another machine.** Copy `config.yaml` (and the database, if you
  don't want to sign in again). Keep `auth.user_id` the same so the apps keep
  their local copies.

## Security

- `config.yaml` contains your password hash and your Suwayomi address and
  login. Don't commit it or share it. It's in `.gitignore`.
- The sign-in page rejects cross-site form posts and can't be embedded in
  other sites. A wrong username takes as long to reject as a wrong password,
  so usernames can't be guessed from timing. Password hashing is limited to
  one at a time per CPU, so a flood of sign-in attempts can't exhaust memory.
  A sign-in attempt expires after 10 minutes.
- Authorization codes work once, last one minute, and are tied to the app's
  PKCE secret. Refresh tokens are replaced on every use, and reusing an old
  one signs out that device.
- In `password` mode the OIDC callback doesn't exist, and in `oidc` mode the
  connector never accepts a password.
- The connector doesn't terminate TLS. Put it behind a reverse proxy or tunnel
  that does, and use an `https://` public URL for anything reachable from
  outside your home network.

## Limitations

- **One user per connector.** Everyone who signs in shares one library, one
  set of categories and one reading position per chapter. For separate
  progress, run one connector per person, each pointed at their own Suwayomi.
- **History can't be cleared from the app.** Suwayomi owns reading history, and
  the connector doesn't delete it yet, so clearing it in the app has no effect.
  Clear it in Suwayomi instead.
- **Browsing is live.** The connector doesn't cache Suwayomi's sources, so a
  slow source is just as slow through the app.
- **Restarts cost one full sync** per app, as described under
  [Sync](#how-it-works).

## Development

```sh
go build -o suwayomi-musubi .
go test ./...
```

Some tests run against a real Suwayomi server and are skipped unless
`SUWAYOMI_URL` is set. They only read, except one that changes data and puts it
back afterwards, which also needs `SUWAYOMI_WRITES=1`.

### Code layout

```
main.go, init_config.go   commands: serve, init-config, version
internal/config           loading and validating config.yaml
internal/auth             sign-in page, password hashing, OAuth 2.0 + PKCE, OIDC, sessions
internal/store            the SQLite database (sessions, tokens, download links)
internal/suwayomi         Suwayomi GraphQL client, image and web UI proxies
internal/api              the musubi.v1 services and the sync change log
internal/downloads        chapter archives for offline reading
internal/server           HTTP routing and background jobs
gen/                      generated musubi.v1 bindings
scripts/package.sh        builds the release zip
.agents/skills/setup/     setup guide for AI coding agents
```

### Generated code

`gen/` and `internal/suwayomi/generated.go` are generated and checked in, so a
normal build doesn't need any code generators. Don't edit them by hand.

- The Suwayomi client is generated from `internal/suwayomi/operations.graphql`
  with [genqlient](https://github.com/Khan/genqlient). After changing a query,
  run `go generate ./internal/suwayomi`.
- The `musubi.v1` bindings come from the `.proto` files in the
  [Musubi repository](https://github.com/ruiqimao/musubi), which aren't copied
  here. `buf.gen.yaml` expects them in `../proto`, so to regenerate, place
  this repository inside a Musubi checkout (or copy its `proto/` folder next to
  this one) and run `go generate ./gen` with [buf](https://buf.build/)
  installed.

### AI agents

[`.agents/skills/setup/SKILL.md`](.agents/skills/setup/SKILL.md) is an
[Agent Skills](https://agentskills.io/) guide that walks a coding agent
through installing, configuring and checking the connector.

### Making a release

1. Make sure everything builds and passes on a clean checkout:

   ```sh
   go build ./... && go test ./...
   ```

2. Build the release zip:

   ```sh
   VERSION=v0.2.0 ./scripts/package.sh
   ```

   This cross-compiles Linux and macOS binaries for amd64 and arm64, adds the
   README, license, example config and a copy of the source, and writes
   `dist/suwayomi-musubi-v0.2.0.zip`. Before writing the zip, it checks that
   no local config, database or cache is included, and that no value from
   your own `config.yaml` appears anywhere in it.

3. Tag the commit, create a GitHub release for the tag, and attach the zip.
   `dist/` is gitignored; build the zip for each release instead of
   committing it.

If you fork this repository under a different name, update the module path in
`go.mod`, `buf.gen.yaml` and every Go import at the same time.

## License

MIT. See [LICENSE](LICENSE). Musubi itself is also MIT licensed.
