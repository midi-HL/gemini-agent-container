#!/bin/sh
# Start gemini-agent-container in background (Linux / phone server).
set -eu
unset CDPATH
cd "$(dirname "$0")" || exit 1
umask 077
mkdir -p workspace/logs

canonical_path() {
  readlink -f "$1" 2>/dev/null || realpath "$1" 2>/dev/null
}

agent_running() {
  case "$1" in
    ''|0*|*[!0-9]*) return 1 ;;
  esac
  kill -0 "$1" 2>/dev/null || return 1

  # A live PID can belong to another program or another installation.
  executable="/proc/$1/exe"
  if [ ! -e "$executable" ]; then
    # Some systems expose argv but not the executable link. Without
    # procfs keep the liveness check.
    [ -r "/proc/$1/cmdline" ] || return 0
    executable=$(tr '\000' '\n' < "/proc/$1/cmdline" | sed -n '1p')
    case "$executable" in
      '') return 1 ;; # exited process
      /*) ;;
      *) executable="/proc/$1/cwd/$executable" ;;
    esac
    [ -f "$executable" ] || return 1
  fi

  resolved=$(canonical_path "$executable") || resolved=
  # After replacement Linux appends " (deleted)" to the old executable's
  # path. Leave a real filename ending in that text alone.
  if [ ! -e "$resolved" ]; then
    resolved=${resolved%" (deleted)"}
  fi
  for binary in ./gemini-agent ./gemini-agent-linux-*; do
    [ -f "$binary" ] || continue
    [ "$binary" -ef "$executable" ] 2>/dev/null && return 0
    # Compare full paths when the inode changed or -ef is unavailable.
    [ -n "$resolved" ] || continue
    candidate=$(canonical_path "$binary") || continue
    [ "$candidate" = "$resolved" ] && return 0
  done
  return 1
}

if [ -f gemini-agent.pid ]; then
  pid=
  read -r pid < gemini-agent.pid || true
  if agent_running "$pid"; then
    echo "already running pid $pid"; exit 0
  fi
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
