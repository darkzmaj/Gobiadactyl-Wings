# Gobia Wings

Gobia Wings is a fork of [Pterodactyl Wings](https://github.com/pterodactyl/wings), the daemon that runs game servers for a
Pterodactyl-compatible panel. It is built for Minecraft networks that restart servers often: starts are faster, consoles are
cleaner, and the panel sees the node's real storage. It is the daemon behind [Gobiadactyl Panel](https://github.com/darkzmaj/Gobiadactyl-Panel),
and it speaks the same API as stock Wings, so a Pterodactyl panel can drive it too.

Current release: **1.13.6-gobia.2**, based on upstream Wings v1.13.6.

## What is different

| | Stock Wings | Gobia Wings |
| --- | --- | --- |
| Start to joinable server | 6.5 to 6.8 s | **5.3 to 5.6 s (16 to 21% faster)**, see [benchmarks](docs/benchmarks.md) |
| Image check on every start | pulls from the registry every time | pulls at most once an hour (`image_pull_policy: periodic`) |
| Container on start | deleted and created again | reused when nothing changed (`reuse_containers`) |
| Console start-up | entrypoint echo, `java -version`, pull progress, routine status lines | only what matters; everything stays in `docker logs` |
| Wings' own console lines | `[Pterodactyl Daemon]:` in yellow | `[Gobia INFO]` in blue, configurable |
| Node storage in `/api/system?v=2` | not reported | disk size and usage of the server data disk |
| Disk check | a stale usage value can block a start until Wings restarts | recounts before refusing a start |
| Directory listing while files change | can fail with HTTP 500 | lists what is there |
| Releases | | signed `SHA256SUMS`, reproducible builds |

The Wings-to-panel API is unchanged. Gobia Wings runs in production with Gobiadactyl Panel; a stock Pterodactyl panel uses the same API but has not been tested against it yet. An experimental CRIU snapshot
restore exists but is **off by default** and needs two explicit settings; see [docs/CRIU.md](docs/CRIU.md).

## Install or upgrade

Gobia Wings replaces the `wings` binary. Configuration, servers and data stay where they are.

```sh
VERSION=1.13.6-gobia.2
ARCH=$([ "$(uname -m)" = "x86_64" ] && echo amd64 || echo arm64)
BASE=https://github.com/darkzmaj/Gobiadactyl-Wings/releases/download/v$VERSION
cd /tmp
curl -fLO $BASE/wings_linux_$ARCH -fLO $BASE/SHA256SUMS -fLO $BASE/SHA256SUMS.sig
sha256sum --check --ignore-missing SHA256SUMS
install -m 755 wings_linux_$ARCH /usr/local/bin/wings
systemctl restart wings
```

To check the signature as well, save the Gobia release key and verify `SHA256SUMS` with OpenSSL 3:

```sh
cat > gobia-release.pem <<'EOF'
-----BEGIN PUBLIC KEY-----
MCowBQYDK2VwAyEAU/2XlTOgdzsn2lebHDxjkh7HFSNqmYLkm+Hj+3MdVJI=
-----END PUBLIC KEY-----
EOF
base64 -d SHA256SUMS.sig > SHA256SUMS.sig.bin
openssl pkeyutl -verify -pubin -inkey gobia-release.pem -rawin -in SHA256SUMS -sigfile SHA256SUMS.sig.bin
```

It prints `Signature Verified Successfully`. The same key (`U/2XlTOgdzsn2lebHDxjkh7HFSNqmYLkm+Hj+3MdVJI=`) signs Gobiadactyl Panel releases.

New nodes: install Docker and Wings as in the [Pterodactyl Wings guide](https://pterodactyl.io/wings/1.0/installing.html), then
replace the binary as above.

## Configuration

Everything works with an existing `config.yml`. The Gobia keys and their defaults are in [config.example.yml](config.example.yml).
To get upstream behaviour back, set:

```yaml
docker:
  image_pull_policy: always
  reuse_containers: false
console_quiet: false
```

To go back to stock Wings, put the upstream binary back and restart. Containers are created again on their next start.

## Build from source

```sh
CGO_ENABLED=0 GOFLAGS=-buildvcs=false go build -trimpath \
  -ldflags "-s -w -X github.com/pterodactyl/wings/system.Version=1.13.6-gobia.2" -o wings .
```

With Go 1.27.4 this gives the same bytes as the published binaries.

## Licence

MIT, like upstream. See [LICENSE](LICENSE). Pterodactyl Wings is by Dane Everitt and contributors; Gobia changes are by DarkZmaj.
