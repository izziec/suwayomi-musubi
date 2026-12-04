---
name: setup
description: Install, configure, run and verify suwayomi-musubi, a server that lets the Musubi app read from a Suwayomi library, with sign-in from a username and password in config.yaml. Use when setting up, reconfiguring, updating or debugging it, including binary, Docker and systemd installs, reverse proxies and HTTPS, sign-in and token failures, Suwayomi connection problems, chapter downloads, and changing the password.
compatibility: Linux (amd64 or arm64) or macOS with network access to the user's Suwayomi. Building from source needs Go 1.27 or newer, the Docker route needs Docker Compose, and verification needs curl.
metadata:
  project: suwayomi-musubi
---

# Setting up suwayomi-musubi

Paths in this guide are relative to the repository root: the folder with
`main.go` and `README.md`, two levels above this file.

suwayomi-musubi (called "the connector" below) is one static Go binary. It
serves the `musubi.v1` API to the Musubi app, passes reads and writes through
to the user's Suwayomi, and signs the app in with OAuth 2.0 and PKCE against a
username and password hash in `config.yaml`. Its SQLite file only holds sign-in
sessions and tokens. The user's library lives in Suwayomi.

## Rules

1. **Never read, print or paste `config.yaml`**, or any `.db`, `.env` or
   `credentials*.json` file. The config holds a password hash and the Suwayomi
   address and login. To see which keys it has, list key names only:
   `grep -oE '^[[:space:]]*[a-z_]+:' config.yaml`. Never put its values in
   output, logs or commit messages, and never pass secrets as command-line
   arguments.
2. **Never commit `config.yaml`, `*.db*`, `downloads/` or `data/`.** They're
   gitignored. Don't force-add them.
3. **Never edit generated code** (`gen/`, `internal/suwayomi/generated.go`),
   and don't run `go generate ./...`. Regenerating `gen/` needs the Musubi
   repository's proto files, which aren't here.
4. **Never change `auth.user_id`** unless the user wants every app to delete
   its local copy and sync from scratch.
5. **Ask the user before** opening a port to the outside world, choosing a
   password, or picking where data is stored.
6. **If a step fails, stop.** Report the exact command and its output instead
   of changing the config to guess your way past it.

## Step 1: Gather what you need

Find these out before changing anything:

| What | Why |
| --- | --- |
| OS and architecture | Picks the prebuilt binary. Run `uname -sm`. |
| Install method | Prebuilt binary, `go build`, or Docker Compose. |
| Suwayomi's URL, and whether it uses basic auth | Fills in `suwayomi.url`, and `suwayomi.username`/`password` if needed. |
| How the phone will reach the connector | A LAN address, a domain behind a reverse proxy, Tailscale, or a tunnel. This becomes `server.public_url`. |
| Port | Defaults to `8080`. Check it's free with `lsof -i :8080` (macOS) or `ss -ltnp \| grep :8080` (Linux). |
| Where to keep data | A folder the service user can write to, with room for offline chapter archives. |

Then check that Suwayomi answers the same request the connector makes:

```sh
curl -fsS -X POST -H 'Content-Type: application/json' \
  --data '{"query":"query AboutServer { aboutServer { name version } }"}' \
  "${SUWAYOMI_URL}/api/graphql"
# {"data":{"aboutServer":{"name":"Suwayomi-Server","version":"…"}}}
```

If Suwayomi uses basic auth, add `-u "$SUWAYOMI_USER:$SUWAYOMI_PASSWORD"`, with
both values in environment variables so they stay out of shell history and
logs.

"Connection refused" means Suwayomi is down or the address is wrong. A 401
means Suwayomi uses basic auth, so the connector needs `suwayomi.username` and
`suwayomi.password`. Fix this before moving on.

## Step 2: Get the binary

**Prebuilt**, from the `bin/` folder of a release zip. Pick the file for the
host (`linux` or `darwin`, `amd64` or `arm64`):

```sh
mkdir -p ~/musubi
cp bin/suwayomi-musubi-linux-amd64 ~/musubi/suwayomi-musubi
chmod +x ~/musubi/suwayomi-musubi
~/musubi/suwayomi-musubi version
```

**From source** (Go 1.27 or newer; generated code is checked in):

```sh
go build -o suwayomi-musubi . && ./suwayomi-musubi version
```

**Docker:** see step 4.

## Step 3: Create `config.yaml`

Use `init-config`. It validates the answers, hashes the password with
argon2id, generates `auth.user_id`, creates the database folder, writes the
file with mode `0600`, and refuses to overwrite an existing file. If you can,
have the user run it in their own terminal, where the password prompt is
hidden:

```sh
./suwayomi-musubi init-config -config <path>/config.yaml
```

To run it without prompts, pipe the answers in on stdin, in this order:

1. public URL
2. database path
3. Suwayomi URL
4. Suwayomi username (an empty line if Suwayomi has no login; otherwise the
   next line is its password)
5. whether to expose Suwayomi's web UI: `y` or `n`
6. sign-in username
7. sign-in password
8. the same password again

```sh
# Ask the user for the password instead of making one up. If they want you to
# generate one, do it here so it never appears in your messages:
#   CONNECTOR_PASSWORD="$(openssl rand -base64 12)"
# then tell them the password once.
CONNECTOR_PASSWORD='<from the user>'

printf '%s\n' \
  "https://<public-host>" \
  "<dir>/connector.db" \
  "<suwayomi-url>" \
  "" \
  "n" \
  "<username>" \
  "$CONNECTOR_PASSWORD" \
  "$CONNECTOR_PASSWORD" | ./suwayomi-musubi init-config -config <path>/config.yaml

unset CONNECTOR_PASSWORD
```

It exits with an error and writes nothing if a URL is invalid, the password is
empty, the two passwords differ, or the web UI answer isn't `y`, `yes`, `n` or
`no`.

The generated config always listens on `0.0.0.0:8080`. To change that, edit
`server.host` and `server.port`, and make sure `server.public_url` still points
at the address and port the phone will use, since sign-in redirects are built
from it.

Check the result without printing any values:

```sh
stat -c '%a' config.yaml      # Linux; on macOS: stat -f '%Lp' config.yaml
grep -oE '^[[:space:]]*(mode|user_id|username|password_hash|public_url|url|path):' config.yaml
grep -E '^[[:space:]]*mode:' config.yaml
```

Expect `600`, all seven keys, and `mode: password` (the only value that's safe
to print). `config.example.yaml` documents every setting, including
`auth.mode: oidc`, which signs in through an OpenID Connect provider. This
guide doesn't cover setting that up.

## Step 4: Run it

**In the foreground first**, so errors are easy to see:

```sh
./suwayomi-musubi serve -config <path>/config.yaml
```

The first log line shows `version=` and `auth_mode=`, and `Server running`
means it's listening. It starts even if Suwayomi is unreachable; requests then
fail and the log shows `suwayomi unavailable`.

**Docker:** put `config.yaml` next to `compose.example.yaml` with
`database.path: /data/connector.db`, then:

```sh
docker compose -f compose.example.yaml up -d --build
docker compose -f compose.example.yaml logs --tail 50
```

**systemd:** `README.md` has a unit file. `ExecStart` needs an absolute
`-config` path, and the service user must be able to write to the database
folder.

## Step 5: Verify before handing over

Replace `<base>` with the real base URL, such as `http://127.0.0.1:8080`.

| Check | Command | Expected |
| --- | --- | --- |
| Server is up | `curl -s -o /dev/null -w '%{http_code}\n' <base>/.well-known/oauth-authorization-server` | `200`. The JSON body's `authorization_endpoint` is `<public_url>/auth/authorize`. |
| Sign-in page | `curl -s '<base>/auth/authorize?response_type=code&client_id=musubi&redirect_uri=musubi%3A%2F%2Fauth%2Fcallback&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&state=state12345'` | `200` and HTML containing `name="flow"`. Note its `value`; that's `<flow>` below. |
| Wrong password is refused | `curl -s -o /dev/null -w '%{http_code}\n' -X POST -H 'Content-Type: application/x-www-form-urlencoded' -H 'Sec-Fetch-Site: same-origin' --data-urlencode "flow=<flow>" --data-urlencode 'username=<username>' --data-urlencode 'password=wrong' <base>/auth/authorize` | `401`. The same `<flow>` can be used again. |
| Full sign-in | Repeat the POST with the right password and `-D -` to see headers. Take `code=` from the `Location` header, then run `curl -s -X POST -H 'Content-Type: application/x-www-form-urlencoded' --data-urlencode grant_type=authorization_code --data-urlencode client_id=musubi --data-urlencode "code=<code>" --data-urlencode redirect_uri=musubi://auth/callback --data-urlencode code_verifier=dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk <base>/auth/token` | `200` and JSON with `access_token`, `refresh_token`, `expires_in` and `user_id`. The challenge and verifier are the example pair from RFC 7636, Appendix B. |
| API accepts the token | `curl -s -o /dev/null -w '%{http_code}\n' -X POST -H "Authorization: Bearer <access_token>" -H 'Content-Type: application/json' --data '{}' <base>/musubi.v1.LibraryService/RefreshLibrary` | Anything except `401`. A `503` with `suwayomi unavailable` means sign-in works and only Suwayomi is unreachable. |
| Web UI proxy (only with `proxy_ui: true`) | `curl -s -o /dev/null -w '%{http_code} %{redirect_url}\n' -H 'Sec-Fetch-Mode: navigate' <base>/` | `302` to the sign-in page under `/auth/login`. |

Treat tokens like passwords. Never paste one into chat or a commit.

## Step 6: Connect the app

Give the user `server.public_url` as the server address (not a LAN address,
unless that's what the phone will use), plus the sign-in username and
password. The app opens the connector's sign-in page in a browser sheet. If the
user closes the sheet by mistake, they can just start signing in again from
the app.

## Maintenance

- **Changing the password:** run `./suwayomi-musubi init-config -config
  /tmp/new.yaml`, copy only its `password_hash` line into the real config,
  delete `/tmp/new.yaml`, and restart. The connector logs
  `auth.password_hash changed: every existing session was signed out`. That's
  expected: every device has to sign in again.
- **Updating:** replace the binary (or run `docker compose up -d --build`) and
  restart. Database migrations run on startup. Each app then does one full
  re-sync, because the change log the connector uses for sync is kept in
  memory.
- **Backups:** the user's library is in Suwayomi, so that's what needs backing
  up. The connector's database only holds sign-in sessions, and the
  `downloads/` folder is a disposable cache.
- **Moving hosts:** copy `config.yaml` (and the database, to avoid signing in
  again). Keep `auth.user_id` the same so the apps keep their local data.
- **HTTPS:** terminate TLS in front of the connector (Caddy, nginx, Tailscale
  or a tunnel) and set `server.public_url` to the `https://` address.
  Otherwise the password and tokens cross the network unencrypted.

## Troubleshooting

| Symptom | Cause and fix |
| --- | --- |
| `invalid auth.password_hash` at startup | The hash was edited or copied incompletely. Generate a new one with `init-config` and copy the whole value. |
| `failed to connect to OIDC provider` at startup | `auth.mode` is `oidc` (or missing, which defaults to `oidc`) and the provider is unreachable. Set `mode: password` unless the user wants OIDC. |
| `unable to open database file` | The service user can't write to the folder in `database.path`, or the Docker volume isn't mounted. |
| `suwayomi unavailable` or `connect: connection refused` | `suwayomi.url` is wrong or Suwayomi is down. In Docker, `localhost` is the container itself; use Suwayomi's container name or the host's IP. |
| Every Suwayomi request gets a 401 | Suwayomi uses basic auth. Set `suwayomi.username` and `suwayomi.password`. |
| Sign-in form POST returns `403` | The form was posted from a different origin, often because a proxy rewrote the host. Load the page and post the form through the same address. |
| Sign-in form POST returns `400 sign-in expired` | The `flow` is more than 10 minutes old or was already used. Load `/auth/authorize` again. |
| Token request returns `400 invalid_grant` | The `code_verifier` is wrong, the code was already used or is more than a minute old, or `redirect_uri` isn't in `auth.redirect_uris`. |
| Signed in, but the library is empty | Suwayomi's library has nothing in it yet. Add series in the app or in Suwayomi. |
| No catalogs to browse | No installed Suwayomi source matches `suwayomi.languages`. Try `[]`, and check that extensions are installed in Suwayomi. |
| The app never receives a code, or the metadata shows the wrong host | `server.public_url` doesn't match how the app connects. Fix it and restart. |
| Apps do a full re-sync often | The connector keeps restarting. Check `journalctl -u suwayomi-musubi` or `docker compose logs`. |
| Chapter download fails or times out | Pages come live from Suwayomi, with a 15-minute limit per chapter. Check free disk space for `downloads/`, and that the chapter opens in Suwayomi. |
| The app wipes its library after signing in | `auth.user_id` changed. Put the old value back, or let the app re-sync. |

## Further reading

`README.md` covers features and every setting, and `config.example.yaml` is a
commented config. Where things are in the code:

```
main.go, init_config.go   commands: serve, init-config, version
internal/config           loading and validating config.yaml
internal/auth             sign-in page, password hashing, OAuth 2.0 + PKCE, sessions
internal/store            the SQLite database (migrations are append-only)
internal/suwayomi         Suwayomi GraphQL client, image and web UI proxies
internal/api              the musubi.v1 services
internal/downloads        chapter archives for offline reading
internal/server           HTTP routing and background jobs
```
