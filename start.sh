#!/bin/sh
# Start gemini-agent-container in background (Linux / phone server).
cd "$(dirname "$0")" || exit 1
if [ -f gemini-agent.pid ] && kill -0 "$(cat gemini-agent.pid)" 2>/dev/null; then
  echo "already running pid $(cat gemini-agent.pid)"; exit 0
fi
BIN=./gemini-agent
[ -x "$BIN" ] || BIN=$(ls gemini-agent-linux-* 2>/dev/null | head -1)
nohup "$BIN" >> workspace/logs/server.log 2>&1 &
echo $! > gemini-agent.pid
echo "started pid $! ; MCP path /mcp/<secret> (workspace/secret.key)"
