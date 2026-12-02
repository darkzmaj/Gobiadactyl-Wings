# Benchmarks

Gobia Wings 1.13.6-gobia.2 against stock Wings v1.13.6, measured on 2026-12-01.

![Start to joinable server: Gobia Wings is 16 to 21% faster in every scenario](assets/benchmark-start.svg)

| Scenario | Stock v1.13.6 | Gobia 1.13.6-gobia.2 | Change |
| --- | --- | --- | --- |
| Restart from stopped | 6.54 s (6.49 to 6.80) | 5.37 s (5.21 to 5.73) | −18% |
| Start after a crash | 6.54 s (6.39 to 6.84) | 5.52 s (5.26 to 5.63) | −16% |
| Start after Wings restarts | 6.75 s (6.39 to 6.89) | 5.32 s (5.26 to 5.57) | −21% |
| First boot, new container | 6.69 s (6.43 to 6.80) | 5.57 s (5.37 to 5.67) | −17% |

Median of 5 runs, fastest to slowest in brackets.

## What was measured

Each sample is the time from the panel's start call to the moment the Minecraft server answers a status ping, followed by a
real player login (every login succeeded). The four scenarios are the ways a server starts in practice:

- **Restart from stopped:** the server was stopped normally.
- **Start after a crash:** the server process was killed.
- **Start after Wings restarts:** Wings itself was restarted first, as after an update.
- **First boot, new container:** no container existed yet.

Most of the gain comes from two things stock Wings does on every start: it asks the image registry whether the image changed,
and it deletes the container and creates it again. Gobia Wings skips the registry call when the image was checked within the
hour, and reuses the container when nothing about it changed.

## Setup

- Machine: Intel i7-14700KF, 16 vCPU under WSL2, Docker.
- Server: CanvasMC 1.21.11, no plugins, `java -Xmx1500M`, image `ghcr.io/pterodactyl/yolks:java_25`.
- Both daemons built with Go 1.27.4, `CGO_ENABLED=0 -trimpath`. Stock is upstream tag v1.13.6, unmodified.
- The real Wings binary was driven by a scripted panel. 27 of 27 compatibility checks
  passed for both builds.

The time a server takes to load its world is the same with both daemons. Gobia Wings saves the time around it.
