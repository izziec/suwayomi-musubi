#!/usr/bin/env bash
# Builds the release zip: binaries for Linux and macOS (amd64 and arm64), the
# README, license and example config, and a copy of the source. Nothing from
# this machine's config or state goes in.
#
#   VERSION=v0.2.0 ./scripts/package.sh   # writes dist/suwayomi-musubi-v0.2.0.zip
#   ./scripts/package.sh                  # without VERSION, uses the date and commit
#
# The script fails without writing a zip unless every check below passes: no
# local config, database or cache files; only placeholders in the example
# config; no value from this machine's config.yaml anywhere in the archive; the
# source copy builds on its own; and the binaries run.
set -euo pipefail

connector_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$connector_dir"

version="${VERSION:-}"
if [[ -z "$version" ]]; then
  if commit=$(jj log -r @ --no-pager -T 'commit_id.short(8)' 2>/dev/null) && [[ -n "${commit:-}" ]]; then
    version="$(date +%Y%m%d)-g${commit}"
  elif commit=$(git rev-parse --short HEAD 2>/dev/null) && [[ -n "${commit:-}" ]]; then
    version="$(date +%Y%m%d)-g${commit}"
  else
    version="dev"
  fi
fi

name="suwayomi-musubi-${version}"
dist_dir="$connector_dir/dist"
staging="$(mktemp -d)"
check_dir="$(mktemp -d)"
cleanup() { rm -rf "$staging" "$check_dir"; }
trap cleanup EXIT

# ------------------------------------------------------------------ build

ldflags="-s -w -X main.version=${version}"
bundle="$staging/$name"
mkdir -p "$bundle/bin" "$bundle/src"

for target in linux/amd64 linux/arm64 darwin/arm64 darwin/amd64; do
  goos="${target%/*}"
  goarch="${target#*/}"
  GOOS="$goos" GOARCH="$goarch" CGO_ENABLED=0 go build -trimpath -ldflags "$ldflags" \
    -o "$bundle/bin/suwayomi-musubi-${goos}-${goarch}" .
done

printf '%s\nbuilt %s\n' "$version" "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" >"$bundle/VERSION"
cp README.md config.example.yaml "$bundle/"
[[ -f LICENSE ]] && cp LICENSE "$bundle/"

# The source copy is built from an allowlist, so nothing else in this folder
# can slip in by accident. It includes everything the Docker and Compose
# examples need to build.
src_files=(
  go.mod go.sum
  main.go init_config.go init_config_test.go
  buf.gen.yaml genqlient.yaml
  Dockerfile .dockerignore compose.example.yaml
  README.md LICENSE config.example.yaml
)
for f in "${src_files[@]}"; do
  [[ -f "$f" ]] && cp "$f" "$bundle/src/"
done
# Include the ignore file and the agent skill, so src/ can be published as is.
[[ -f .gitignore ]] && cp .gitignore "$bundle/src/"
for d in internal gen .agents scripts; do
  [[ -d "$d" ]] && rsync -a --exclude '.DS_Store' --exclude 'coverage.out' "$d/" "$bundle/src/$d/"
done

# src/ must stand on its own, so check that it has every file under version
# control.
tracked="$(jj file list . 2>/dev/null || true)"
[[ -n "$tracked" ]] || tracked="$(git ls-files 2>/dev/null || true)"
if [[ -n "$tracked" ]]; then
  missing=0
  while IFS= read -r f; do
    if [[ -z "$f" || "$f" == dist/* ]]; then
      continue
    fi
    if [[ ! -f "$bundle/src/$f" ]]; then
      echo "error: tracked file is missing from src/: $f" >&2
      missing=1
    fi
  done <<<"$tracked"
  if (( missing )); then
    exit 1
  fi
  echo "src/ holds every tracked file ($(wc -l <<<"$tracked" | tr -d ' ') entries)"
fi

# ---------------------------------------------------------------- verify

state_names=(
  -name '*.db' -o -name '*.db-wal' -o -name '*.db-shm'
  -o -name '.env' -o -name '.env.*' -o -name 'credentials*.json'
  -o -name '*.pem' -o -name '*.key' -o -name 'id_rsa*' -o -name '.DS_Store'
)

# verify <directory> runs every safety check against an unpacked bundle.
verify() {
  local root="$1"
  local base path f

  for base in "$root" "$root/src"; do
    for path in config.yaml data downloads dist .jj .git; do
      if [[ -e "$base/$path" ]]; then
        echo "error: local state would ship: $base/$path" >&2
        return 1
      fi
    done
  done

  while IFS= read -r f; do
    echo "error: credential or state file would ship: $f" >&2
    return 1
  done < <(find "$root" -type f \( "${state_names[@]}" \) -print -quit)

  # The example config may only hold placeholders.
  local key value line
  while IFS= read -r line; do
    key="${line%%:*}"
    value="${line#*:}"
    key="${key//[[:space:]]/}"
    value="${value//[[:space:]]/}"
    value="${value%\"}"; value="${value#\"}"
    value="${value%\'}"; value="${value#\'}"
    case "$value" in
      '' | CHANGE_ME | '[]') ;;
      # Documented placeholders and loopback defaults.
      *example.com* | *example.net* | *example.org* | *127.0.0.1* | *localhost*) ;;
      *)
        echo "error: config.example.yaml has a real-looking $key: $line" >&2
        return 1
        ;;
    esac
  done < <(grep -E '^[[:space:]]*(password_hash|password|client_secret|api_key|user_id|issuer):' "$root/config.example.yaml" || true)

  # No secret or address from this machine's config.yaml may appear anywhere
  # in the bundle. Values are compared, never printed. Only keys that hold
  # secrets or addresses are checked: values like a username or client_id are
  # often ordinary words that also appear in the code. Loopback and example.*
  # values are documentation defaults, so they're skipped too.
  if [[ -f "$connector_dir/config.yaml" ]]; then
    local secret leaked=0
    while IFS= read -r secret; do
      [[ ${#secret} -lt 8 ]] && continue
      case "$secret" in *127.0.0.1* | *localhost* | *example.com* | *example.net* | *example.org*) continue ;; esac
      if grep -rqaF -- "$secret" "$root"; then
        echo "error: a secret from the local config.yaml appears in the bundle (value redacted)" >&2
        leaked=1
      fi
    done < <(python3 - "$connector_dir/config.yaml" <<'PY'
import sys

# Flat key scan, so no YAML dependency is needed.
wanted = {
    "password", "password_hash", "client_secret", "api_key",
    "user_id", "issuer", "public_url", "url",
}
seen, out = set(), []
for raw in open(sys.argv[1]):
    s = raw.strip()
    if not s or s.startswith("#") or s.startswith("- ") or ":" not in s:
        continue
    key, _, value = s.partition(":")
    value = value.split("#")[0].strip().strip("'\"")
    if key.strip() in wanted and value and value != "CHANGE_ME" and value not in seen:
        seen.add(value)
        out.append(value)
print("\n".join(out))
PY
)
    if [[ $leaked -ne 0 ]]; then
      return 1
    fi
  fi

  return 0
}

verify "$bundle"

# ------------------------------------------------------------------- zip

mkdir -p "$dist_dir"
archive="$dist_dir/$name.zip"
rm -f "$archive"
(cd "$staging" && zip -q -r -X -9 "$archive" "$name")

# Check the archive as written, then make sure the source builds and the
# binaries run.
unzip -q "$archive" -d "$check_dir"
verify "$check_dir/$name"

(cd "$check_dir/$name/src" && CGO_ENABLED=0 go build -o "$check_dir/probe" .)
"$check_dir/probe" version
native="$check_dir/$name/bin/suwayomi-musubi-$(go env GOOS)-$(go env GOARCH)"
[[ -x "$native" ]] && "$native" version

echo
echo "ready: $archive"
ls -lh "$archive" | awk '{print "  " $5 "  " $NF}'
shasum -a 256 "$archive" | awk '{print "  sha256  " $1}'
