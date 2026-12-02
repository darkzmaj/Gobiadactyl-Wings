# CRIU snapshot restore in Gobia Wings (experimental, disabled by default)

A snapshot is a CRIU image of an initialised Minecraft server (JVM, loaded plugins, registered worlds, warm caches) taken
inside a container, plus the server directory exactly as it was at that moment. Starting from it resurrects the process
instead of booting it: on the development host a real player is in the PLAY state about **1 s** after the power API call
(a cold start of the same server takes 6 to 45 s depending on plugins).

It is meant for **disposable** servers: lobbies and minigame instances. Every restore discards whatever the previous run
changed. **Do not enable it for persistent survival worlds.**

Contents: [1 Enabling](#1-enabling) · [2 How it works](#2-how-it-works) · [3 API](#3-api) · [4 Security model](#4-security-model) ·
[5 Operations](#5-operations) · [6 Known limits](#6-known-limits) · [7 Rollback](#7-rollback)

## 1. Enabling

Nothing a server owner or the Panel can change turns this on. It is a node-level policy in `config.yml`:

```yaml
docker:
  snapshot:
    enabled: true                    # master switch, default false
    accept_host_root_risk: true      # required as well (since 1.13.5-gobia.2): restores run CRIU as root with SYS_ADMIN/NET_ADMIN/SYS_TIME;
                                     # only for servers nobody but the node admin can edit (no subusers, SFTP, file manager or third-party plugins)
    servers:                         # only these servers can build or restore snapshots
      - uuid: <lobby-template-uuid>  # builds the snapshots
        ephemeral: true              # acknowledges that every restore discards the server's changes
      - uuid: <instance-uuid>
        ephemeral: true
        source: <lobby-template-uuid> # restores from the template's snapshot (own port, own world layer)
    bundle_dir: /opt/gobia-criu      # CRIU >= 4 bundle, see "Host requirements"
    root: /var/lib/pterodactyl/snapshots   # 0700, root only: images contain process memory
    scripts_dir: /var/lib/pterodactyl/snapshots/.scripts
    jvm_uid: 988                     # the unprivileged uid of the game server; default = Wings' system user
    quota_mb: 20480                  # total snapshot storage
    restore_timeout_seconds: 15      # watchdog for criu restore
    max_parallel_restores: 0         # a restore is a CPU burst; 0 = automatic: NumCPU/2, 1..4 (measured: 4 at once on 4 cores = 2.4-4.0 s each)
    warm_joins: 2                    # bot logins before the dump
    # --- Hardening options (all optional) ---
    builder_dump: exec               # exec = criu inside the builder (needs seccomp=unconfined); host = criu from Wings via nsenter, builder keeps default seccomp
    builder_network: internal        # internal (no egress, default) | server | <existing docker network>
    builder_caps: []                 # override of the builder capability allow-list (default: CHECKPOINT_RESTORE SYS_PTRACE SYS_ADMIN SYS_RESOURCE DAC_READ_SEARCH SETPCAP SETUID SETGID)
    secret_policy: warn              # warn | refuse: credentials / private keys found in the server directory before the build
    secret_allowlist: []             # "path" or "path:key" entries accepted by the administrator
    image_verification: quick        # quick = hash metadata images + check all sizes; full = also hash the pages images (about 2 s per GB) before every restore
    prewarm_interval_minutes: 30     # read the newest snapshot into the page cache at start and then every N minutes (0 = off)
```

Host requirements (verified on kernel 6.18 / WSL2 with cgroup v2, Docker 29.9): Linux >= 6.1 with `CHECKPOINT_RESTORE`, namespaces
(incl. `TIME_NS`), `*_DIAG`, `FHANDLE`; **CRIU >= 4** (the distro's 3.17 cannot dump sockets on 6.x; the benchmark repository's
`crac/setup_criu_bundle.sh` builds a relocatable bundle); Docker able to grant `CHECKPOINT_RESTORE, SYS_PTRACE, SYS_ADMIN, NET_ADMIN,
SYS_TIME, SYS_RESOURCE, DAC_READ_SEARCH` (the builder needs fewer: see `builder_caps`; `NET_ADMIN`/`SYS_TIME` are restore-only) and the restore set below; Wings running as root on the host (it mounts overlayfs).
Snapshots are bound to the CPU model/feature flags, kernel, CRIU build and container image that built them: build them on the node that will
restore them, and expect to rebuild after any change of those.

## 2. How it works

* **Build** (`POST /api/servers/{id}/snapshots`, server stopped, holds the power lock): copies the server directory to
  `<root>/<server>/<id>/vol` (the *immutable lower layer*), starts it in a builder container with the server's own limits, image and
  startup command, waits for a real Minecraft status reply, performs warm-up bot logins, runs `criu dump` inside the container's
  namespaces, records `meta.json` (host identity, sizes, manifest hash). A failed build leaves nothing behind.
* **Restore** (a normal `start` of an opted-in server with a valid snapshot): Wings validates host identity, image size, startup command and
  uid, mounts an **overlayfs** on the server directory (`lower = vol`, fresh private upper layer: instant reset, original inode numbers so
  SQLite plugins keep working), creates a fresh console FIFO, and creates the container with the restore shape (entrypoint
  `restore-entry.sh`, restore capabilities on PID 1 only, image/bundle/scripts mounted read-only, the *current* allocation published to
  the port the snapshot listens on). The server reaches the running state when the entrypoint prints `GOBIA-RESTORED`.
* **Fallback**: if `criu restore` fails or the watchdog expires the container kills anything half-restored and starts the server the
  ordinary way as the unprivileged uid (`GOBIA-FALLBACK`). If the snapshot is invalid, Wings never creates a restore container.
* **Stop**: a restored container is stopped with SIGTERM, forwarded to the JVM (normal shutdown, worlds saved, exit code 0).
  **Console input** works: Wings' stdin attach is bridged into the server's stdin FIFO (one open/close per command).
* Several servers can restore from one snapshot (`source`): same lower layer, private upper layer, console pipe and port each.

Modes of the power API: `POST .../power {"action":"start","restore":"auto|force|never"}`: `auto` (default) restores when possible
and starts normally otherwise; `force` refuses to start when a restore is not possible (the reason is in
`GET .../snapshots` → `not_restored_because`); `never` starts normally. The mode applies to one start.

## 3. API (node token, like every Wings endpoint)

| Endpoint | |
|---|---|
| `GET /api/servers/{id}/snapshots[?verify=1]` | policy, counters (`restores`, `restore_failures`, `cold_start_fallbacks`, `last_restore_ms`), snapshots; `verify=1` re-hashes the immutable volume |
| `POST /api/servers/{id}/snapshots` | build (202, asynchronous) |
| `DELETE /api/servers/{id}/snapshots/{snapshot}` | delete (refused while an overlay uses it) |
| `POST /api/servers/{id}/power` | `restore` field as above |

## 4. Security model

What runs with which privileges (details and the measured facts: `docs/benchmarks/` of the benchmark repository):

| Process | uid | capabilities | notes |
|---|---|---|---|
| Game JVM (cold start, as today) | 988 | none | unchanged |
| Game JVM (builder and restored) | **988** | **none (CapEff 0, no-new-privs)**, empty bounding set | verified on every restore row |
| Restore container PID 1, during `criu restore` | 0 | `SYS_ADMIN, NET_ADMIN, SYS_TIME, SETPCAP, DAC_OVERRIDE, FOWNER, SYS_CHROOT` | only this container; Docker default seccomp; read-only rootfs; no-new-privileges |
| Restore container PID 1, afterwards | 0 | **`CAP_KILL` only** (re-exec with an empty bounding set) | signal forwarding for SIGTERM |
| Builder container (criu, entry script) | 0 | `CHECKPOINT_RESTORE, SYS_PTRACE, SYS_ADMIN, NET_ADMIN, SYS_TIME, SYS_RESOURCE, DAC_READ_SEARCH, SETPCAP` | **no seccomp profile** (see below); admin-vetted templates only |
| Game JVM in the builder and after every restore | 988 | none | **Docker's default seccomp profile for a capability-less process** (`Seccomp: 2` in `/proc/<pid>/status`), carried by the CRIU image |

* **`CAP_SYS_TIME`** is needed by CRIU to restore the monotonic clock offset through a time namespace. Without a user namespace
  the same capability could set the host wall clock, so it exists only during the restore (CRIU is the only process using it) and the
  PID 1 re-executes without it; the JVM and all its children have an empty set. A user-namespace-remapped Docker would confine it further (untested).
* **Authorization**: opt-in per server in the node config only; ephemeral acknowledgement required; the builder refuses servers with
  RCON enabled (its password would be shared by every clone); API access is the node token (Panel admin).
* **Filesystem isolation**: restore containers see only the server's own volume, the console pipe directory, the server's snapshot
  image (ro), the CRIU bundle (ro) and the Wings-written scripts (ro). The overlay's lower layer is root-owned and never written
  after the build. Snapshot storage is 0700 root.
* **Snapshot memory contains secrets** (anything in the JVM heap at dump time). Treat the snapshot store like the server directory
  *and* like key material; do not back it up to untrusted storage; it is bound to the host that made it.
* **Duplicated process state**: clones share whatever existed at dump time: the login RSA key pair (use proxy forwarding to
  offline-mode backends), plugin-generated secrets/IDs, `ThreadLocalRandom` thread seeds (SecureRandom, `UUID.randomUUID`,
  `new Random()` differ), environment variables (frozen). Do not put per-instance secrets into a snapshot; create them after restore from files.
* **Seccomp.** CRIU's dump cannot run inside a seccomp-filtered container when the target is filtered itself: `PTRACE_O_SUSPEND_SECCOMP`
  is refused to a filtered tracer (`suspending seccomp failed: Operation not permitted`, reproduced with Docker's default profile). So the
  builder container has no profile, but the **JVM**, which is what runs plugin code, is started with `setpriv --seccomp-filter` using
  Docker's default profile as it applies to a process without capabilities (`snapshot/seccomp/gen_jvm_filter.py` generates the embedded
  BPF from `moby/profiles` `default.json`). CRIU stores the filter in the image; every restored JVM reports `Seccomp: 2`. Plugin code
  therefore has the same syscall surface as in an ordinary Wings container. `docker.snapshot.jvm_seccomp: false` disables it (debugging only).
  Only the root supervisor processes of the builder (criu, the entry script) run unfiltered, for the duration of a build.
* **Residual risk**: a plugin cannot be stopped from reading its own heap into the image; the builder runs a vetted template with
  `SYS_PTRACE`/`SYS_ADMIN`; the restore PID 1 holds `SYS_ADMIN`, `NET_ADMIN` and `SYS_TIME` for a second without a user namespace
  (host-root equivalent while it lasts, which is the CRIU supervisor only). See `docs/CRIU-SECURITY-REVIEW.md`.

### Capability minimisation (measured)

Restore of a clean DivineMC with each capability removed in turn (restore_caps override; "falls back" = CRIU failed, cold start):
`CHECKPOINT_RESTORE` not needed, `SYS_PTRACE` not needed (both together verified over 8 restores), `SYS_ADMIN`, `NET_ADMIN`, `SYS_TIME`,
`DAC_OVERRIDE`, `FOWNER`, `SYS_CHROOT` each needed (fallback), `SETPCAP` needed (container fails). The default set therefore has 7 entries.
Other kernels or CRIU builds may need `CHECKPOINT_RESTORE`/`SYS_PTRACE` back: `docker.snapshot.restore_caps`.

### Why a first login can be slow (not Wings, not CRIU)

Measured on CanvasMC with 10+ plugins: the restored server is up in ~0.6 s, but the login of a player name the server has not seen can take
0.5 to 5 s. A thread dump during the slow login shows `net.skinsrestorer...MojangAPIImpl.getProfileMojang` blocking
`AsyncPlayerPreLoginEvent` on an HTTPS request to `api.minecraftservices.com` (DNS 20 ms, the rest is the TLS/HTTP round trip to Mojang's CDN).
A cold start pays the same. Configuration, not code: on a proxy-fronted network set SkinsRestorer's `server.proxyMode.detection: ENABLED`
on the backends (skins are resolved on the proxy): measured p95 1.7 s instead of 4.2 s (n=12 each) with the same snapshot.

A test that separated the network cost from the plugin (isolated test machine without Internet access, n=4 restores x 3 logins per cell):
with a resolver that answers immediately a login of a never-seen name takes 0.34 to 0.47 s; with a **resolver that does not answer** the same login takes
**12.7 to 16.7 s, for every login, including repeats of a name seen before** (a failed lookup is not cached). `SkinsRestorer` `advanced.noConnections: true` or
`advanced.disableOnJoinSkins: true` removes the stall completely (0.41 to 0.49 s even with the dead resolver); `api.mojangBatchWindowSeconds: 0` does nothing.
So the first-login delay is the DNS/HTTP latency of the host, not restore: check `docker.network.dns` / the node's resolver first. The test machine had no Internet, so
the cost of the real Mojang round trip (100s of ms) is not reproduced here.

## 5. Operations

* Logs: `snapshot: restoring instead of booting`, `snapshot: restore complete ... restore_ms=`, `GOBIA-RESTORE-FAILED` /
  `GOBIA-FALLBACK` markers in the server console, counters in the status API.
* Rebuild after: kernel/CRIU/Docker image/jar/plugin/config changes (the validator refuses stale snapshots and logs why; the server starts normally meanwhile).
* Space: image size is about the JVM's RSS at dump (1 to 2.7 GB); the quota refuses builds that would exceed `quota_mb`; Wings keeps the newest two per server.

## 6. Known limits

Experimental. Minecraft 1.21.9+ protocol for the readiness client; one snapshot per template server; the restored JVM must
not have open outbound sockets or inotify watches CRIU cannot resolve (a plugin blocked in a DNS lookup at dump time breaks the dump: the build fails, it does not produce a bad snapshot);
restore needs the same hardware class as the build; an overlay on the server directory needs Wings on the host as root (Wings in a container needs a shared bind propagation for the volume path).

### Memory

A restored server must fit into the memory limit it will run under. The builder container gets `builder_memory_headroom_mb`
(default 1024) on top of the server's limit, because `criu dump` runs in the same cgroup and its buffers next to a full JVM
otherwise made the kernel OOM-kill the server mid-dump (seen in the development tests). To keep that headroom from leaking into
the snapshot, the build **refuses** (with a message naming both numbers) when the server process is resident above 92 % of the
real limit, and the restore refuses when the server's limit is now lower than at build time. Measured on the development
host: a 25-plugin CanvasMC with `-XX:MaxRAMPercentage=95` needs more than 2 GiB resident and is snapshotted/restored correctly only with a 4 GiB limit.
Without this rule a 2 GiB container restores to "killed by signal 9" and falls back to a cold start (observed: 20 s instead of 2 s).

### Diagnosing failures

* Failed build: `<root>/<server>/last-build-failure.log` (CRIU's dump log). An aborted dump is retried up to 3 times; the failed attempt leaves nothing behind.
* Failed restore: `<root>/.console/<server>/last-restore-failure.log` (CRIU's restore log); the container has already fallen back to a normal start.

## 7. Rollback

Set `docker.snapshot.enabled: false` (or remove servers from the list) and restart Wings: servers start normally. If a restore overlay is still
mounted on a server directory, `umount` it (the original directory content reappears). Delete `<root>` to remove all snapshots.
The branch `gobia/security-1.13.4` is the same code without this feature; the tag `gobia-perf-pre-1.13.4` is the state before the security merge.
