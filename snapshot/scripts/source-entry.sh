#!/bin/sh
# PID 1 of the snapshot SOURCE container (the builder). Starts the server exactly as a normal start would (same STARTUP
# command and environment from the Panel), detached, as the UNPRIVILEGED server uid with an empty capability set, then idles so that
# `docker exec criu dump` can checkpoint it from inside the same namespaces.
#
# Requirements for a restorable process: stdout/stderr go to a file (srv.log) and stdin is a FIFO (/gobia/console/stdin)
# so console input survives; java.io.tmpdir lives inside the volume (JVM native libraries are mmapped from there).
# Wings creates .tmp (in the volume) and the console FIFO /gobia/console/stdin (a separate bind mount, owned by the server uid) before this container starts: PID 1 here is root WITHOUT
# CAP_DAC_OVERRIDE/CAP_FOWNER (the ordinary Wings capability drops stay in force), so it must not touch the volume itself.
[ -n "$GOBIA_JVM_UID" ] || { echo "GOBIA_JVM_UID is required: the server JVM must never run as root" >&2; exit 1; }
cd /home/container || exit 1
# burn pids so the server tree gets high pids/tids: a restore container needs the ORIGINAL pids free, and its own helpers use low ones
i=0; while [ "$i" -lt "${GOBIA_PID_BASE:-400}" ]; do (:); i=$((i+1)); done
export JAVA_TOOL_OPTIONS="-Djava.io.tmpdir=/home/container/.tmp -XX:+UseSerialGC -XX:-UsePerfData ${JAVA_TOOL_OPTIONS:-}"
# everything that touches the volume runs as the server uid: the FIFO is opened read-write there so the JVM never sees EOF on stdin.
# The startup line ({{VAR}} -> ${VAR}, then eval, as the Pterodactyl images do) is expanded INSIDE that child: it can run scripts from the
# server directory ($(...) in the egg), which the server owner can edit, so it must never be evaluated as root here.
SECC=''
# The builder container has no seccomp profile (CRIU's dump needs an unfiltered tracer); the JVM, which runs plugin code, gets Docker's default
# profile for a capability-less process instead. CRIU stores the filter in the image, so the restored JVM keeps it. See docs/CRIU.md.
if [ "${GOBIA_JVM_SECCOMP:-1}" = 1 ]; then
  # never run the JVM unfiltered inside this unconfined container by accident (no filter for this architecture = no build)
  [ "$(uname -m)" = x86_64 ] && [ -f /opt/gobia/jvm-seccomp-amd64.bpf ] || { echo "snapshot: no JVM seccomp filter for $(uname -m); refusing to build" >&2; exit 1; }
  SECC='--seccomp-filter /opt/gobia/jvm-seccomp-amd64.bpf'
fi
setsid setpriv --reuid "$GOBIA_JVM_UID" --regid "$GOBIA_JVM_UID" --clear-groups --bounding-set=-all --inh-caps=-all --no-new-privs $SECC   sh -c 'P=$(echo "$STARTUP" | sed -e "s/{{/\${/g" -e "s/}}/}/g" | eval echo "$(cat -)"); exec 3<>/gobia/console/stdin; exec env ${P} > /home/container/srv.log 2>&1 <&3' &
echo $! > /tmp/jpid
exec sleep infinity
