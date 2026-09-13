#!/bin/bash
# Development helper: build and (re)start the server in the background.
#   scripts/dev.sh restart|stop|status|log
set -e
cd "$(dirname "$0")/.."
PIDFILE=bin/openhiknvr.pid
LOG=${OPENHIKNVR_LOG:-bin/server.log}
stop() {
  if [ -f $PIDFILE ] && kill -0 "$(cat $PIDFILE)" 2>/dev/null; then
    kill -INT "$(cat $PIDFILE)"
    for i in $(seq 1 50); do kill -0 "$(cat $PIDFILE)" 2>/dev/null || break; sleep 0.1; done
  fi
  rm -f $PIDFILE
}
case "${1:-restart}" in
  stop) stop ;;
  restart)
    go build -o bin/openhiknvr ./cmd/openhiknvr
    stop
    nohup ./bin/openhiknvr >> "$LOG" 2>&1 &
    echo $! > $PIDFILE
    sleep 1; kill -0 $! 2>/dev/null && echo "started pid $!" || { echo "failed:"; tail -5 "$LOG"; exit 1; }
    ;;
  status) [ -f $PIDFILE ] && kill -0 "$(cat $PIDFILE)" 2>/dev/null && echo "running pid $(cat $PIDFILE)" || echo "not running" ;;
  log) tail -n "${2:-30}" "$LOG" ;;
esac
