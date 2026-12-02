#!/bin/sh
# PID 1 of a Gobia snapshot RESTORE container (written by Wings from snapshot/scripts, mounted read-only at /opt/gobia).
#
#   phase 1 (this process, root, restore capabilities): `criu restore -d` resurrects the checkpointed server tree.
#   phase 2 (re-exec'd with every capability dropped except CAP_KILL): supervision only. SIGTERM/SIGINT (docker stop, the
#            Wings stop signal) is forwarded to the restored JVM (normal Minecraft shutdown + world save), the server log is
#            streamed to stdout (the Wings console) and the console input is bridged into the server's stdin FIFO.
#
# Why the re-exec: CAP_SYS_TIME / SYS_ADMIN / SYS_PTRACE / NET_ADMIN / CHECKPOINT_RESTORE are only needed for the restore itself.
# After it, nothing running in this container holds them (the restored JVM runs with an empty capability set by construction).
#
# A failed restore never leaves a half-started server: with GOBIA_FALLBACK_CMD set the container falls back to a NORMAL cold start
# of the same volume as the unprivileged server uid; without it the container exits 70.
IMG=${GOBIA_IMG:-/img}; WORK=${GOBIA_WORK:-/tmp/crwork}; LOG=${GOBIA_LOG:-/home/container/srv.log}

if [ "$1" = "--supervise" ]; then
  PID=$2
  trap 'kill -TERM "$PID" 2>/dev/null' TERM INT
  while kill -0 "$PID" 2>/dev/null; do sleep 0.2 & wait $!; done
  exit 0
fi

mkdir -p "$WORK"
# watchdog: a damaged image can make criu spin forever instead of failing (observed with a truncated pages image)
timeout -k 2 "${GOBIA_RESTORE_TIMEOUT:-15}" /opt/criu/criu restore -D "$IMG" -W "$WORK" -d --shell-job --tcp-close --file-locks --pidfile "$WORK/pid" -v2 -o restore.log 2>"$WORK/stderr"
rc=$?
if [ "$rc" -ne 0 ]; then
  echo "GOBIA-RESTORE-FAILED $GOBIA_MARKER_NONCE (rc=$rc; 124/137 = watchdog timeout)" >&2
  # whatever half-restored tasks exist must die before anything else starts (a cold-start fallback would otherwise fight them for the port and the files)
  for p in $(ls /proc | grep -E '^[0-9]+$'); do [ "$p" != 1 ] && [ "$p" != "$$" ] && kill -9 "$p" 2>/dev/null; done
  cp "$WORK/restore.log" /gobia/console/last-restore-failure.log 2>/dev/null  # kept on the host for diagnosis
  grep -a -E "Error" "$WORK/restore.log" 2>/dev/null | grep -v -E "tun.c|RLIMIT" | tail -8 >&2
  if [ -n "$GOBIA_FALLBACK_CMD" ] && [ -n "$GOBIA_JVM_UID" ]; then
    echo "GOBIA-FALLBACK $GOBIA_MARKER_NONCE: cold start" >&2
    cd /home/container && exec env -u GOBIA_MARKER_NONCE setpriv --reuid "$GOBIA_JVM_UID" --regid "$GOBIA_JVM_UID" --clear-groups --bounding-set=-all --inh-caps=-all --no-new-privs sh -c "exec $GOBIA_FALLBACK_CMD"
  fi
  exit 70
fi
PID=$(cat "$WORK/pid")
echo "GOBIA-RESTORED $GOBIA_MARKER_NONCE pid=$PID"
# console input: the snapshot's JVM reads /gobia/console/stdin (a FIFO on its own bind mount, NOT inside the overlay volume: a second opener
# of the FIFO; each command opens and closes it. A bridge that kept the FIFO open (cat) made the JVM's exit block forever in
# pipe_release on this kernel (6.18 WSL2), so the JVM never terminated and the container never stopped); bridge the container's stdin (the Wings attach) into it.
# Done here, while setuid is still available: the bridge runs as the server uid (this PID 1 has no CAP_DAC_OVERRIDE after the
# restore and the FIFO belongs to the server uid) and survives the re-exec below as a child of PID 1.
# (dash gives async jobs /dev/null as fd 0, so the real stdin is saved on fd 4 first)
exec 4<&0
if [ -p /gobia/console/stdin ]; then
  setpriv --reuid "$GOBIA_JVM_UID" --regid "$GOBIA_JVM_UID" --clear-groups --bounding-set=-all --inh-caps=-all --no-new-privs sh -c 'while IFS= read -r l <&4; do printf "%s
" "$l" > /gobia/console/stdin; done' &
fi
# The server log lives in the server's volume (its owner can replace it with a symlink): follow it as the server uid, never as root.
setpriv --reuid "$GOBIA_JVM_UID" --regid "$GOBIA_JVM_UID" --clear-groups --bounding-set=-all --inh-caps=-all --no-new-privs tail -n 0 -F "$LOG" &
exec setpriv --bounding-set=-all,+kill --inh-caps=-all,+kill --no-new-privs sh /opt/gobia/restore-entry.sh --supervise "$PID"
