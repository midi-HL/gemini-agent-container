#!/bin/sh
# Start gemini-agent-container in background (Linux / phone server).
set -eu
cd "$(dirname "$0")" || exit 1
umask 077
mkdir -p workspace/logs
if [ -f gemini-agent.pid ]; then
  pid=
  read -r pid < gemini-agent.pid || true
  case "$pid" in
    ''|*[!0-9]*) ;;
    *) if kill -0 "$pid" 2>/dev/null; then
         echo "already running pid $pid"; exit 0
       fi ;;
  esac
fi
BIN=./gemini-agent
if [ ! -f "$BIN" ] || [ ! -x "$BIN" ]; then
  BIN=
  for candidate in ./gemini-agent-linux-*; do
    if [ -f "$candidate" ] && [ -x "$candidate" ]; then
      BIN=$candidate
      break
    fi
  done
fi
if [ -z "$BIN" ]; then
  echo "no executable gemini-agent binary found" >&2
  exit 1
fi
rm -f gemini-agent.pid
nohup "$BIN" --dir "$PWD" >> workspace/logs/server.log 2>&1 &
pid=$!
sleep 1
if ! kill -0 "$pid" 2>/dev/null; then
  if wait "$pid"; then status=1; else status=$?; fi
  echo "agent failed to start; see workspace/logs/server.log" >&2
  exit "$status"
fi
if ! echo "$pid" > gemini-agent.pid; then
  kill "$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
  echo "could not save agent pid" >&2
  exit 1
fi
echo "started pid $pid ; MCP path /mcp/<secret> (workspace/secret.key)"
