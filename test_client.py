#!/usr/bin/env python3
"""MCP client test: act like Gemini connecting to the container."""
import json, os, subprocess, sys, urllib.request, time, shutil

APP = "/tmp/app-test"
BIN = "/tmp/gemini-agent"
shutil.rmtree(APP, ignore_errors=True)
os.makedirs(APP)
shutil.copy(BIN, APP + "/gemini-agent")
proc = subprocess.Popen([APP + "/gemini-agent", "--port", "18765"], cwd=APP,
                        stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
time.sleep(1.5)
secret = open(APP + "/workspace/secret.key").read().strip()
URL = f"http://127.0.0.1:18765/mcp/{secret}"
_id = 0
_session = None
fails = []

def rpc(method, params=None):
    global _id, _session
    _id += 1
    body = json.dumps({"jsonrpc": "2.0", "id": _id, "method": method, "params": params or {}}).encode()
    headers = {"Content-Type": "application/json"}
    if _session:
        headers["Mcp-Session-Id"] = _session
    req = urllib.request.Request(URL, data=body, headers=headers)
    with urllib.request.urlopen(req, timeout=30) as r:
        if r.headers.get("Mcp-Session-Id"):
            _session = r.headers["Mcp-Session-Id"]
        return json.loads(r.read())

def tool(name, args=None):
    r = rpc("tools/call", {"name": name, "arguments": args or {}})
    res = r.get("result", {})
    text = "".join(c.get("text", "") for c in res.get("content", []))
    return text, res.get("isError", False)

def check(label, cond, extra=""):
    print(("PASS " if cond else "FAIL ") + label + (" | " + extra[:200] if extra else ""))
    if not cond:
        fails.append(label)

try:
    r = rpc("initialize", {"protocolVersion": "2025-03-26", "capabilities": {}, "clientInfo": {"name": "test", "version": "1"}})
    check("initialize", r["result"]["serverInfo"]["name"] == "gemini-agent-container")
    r = rpc("tools/list")
    names = [t["name"] for t in r["result"]["tools"]]
    check("tools/list >=24", len(names) >= 24, str(len(names)))

    # workspace tree auto-generated
    for d in ["skills", "memory", "cron", "mcp", "projects", "logs", "config.toml", "AGENTS.md", "todo.md"]:
        check("bootstrap " + d, os.path.exists(APP + "/workspace/" + d))

    out, err = tool("workspace_create", {"name": "demo"})
    check("workspace_create", not err and "demo" in out, out)
    out, err = tool("write", {"path": "hello.txt", "content": "line1\nline2\n"})
    check("write", not err, out)
    out, err = tool("read", {"path": "hello.txt"})
    check("read", "line2" in out, out)
    out, err = tool("edit", {"path": "hello.txt", "old": "line2", "new": "LINE2"})
    check("edit", not err, out)
    out, err = tool("search", {"query": "LINE2"})
    check("search", "hello.txt" in out, out)
    out, err = tool("shell", {"command": "echo shell-ok && pwd"})
    check("shell", "shell-ok" in out and "demo" in out, out)
    out, err = tool("ls", {})
    check("ls", "hello.txt" in out, out)

    # sensitive block
    out, err = tool("read", {"path": APP + "/workspace/secret.key"})
    check("sensitive blocked", err, out)
    check("secret not leaked", secret not in out)

    # skills
    os.makedirs(APP + "/workspace/skills/greet", exist_ok=True)
    open(APP + "/workspace/skills/greet/SKILL.md", "w").write("---\nname: greet\ndescription: say hello\n---\nRun greet.sh\n")
    open(APP + "/workspace/skills/greet/greet.sh", "w").write("echo skill-hello-$1\n")
    out, err = tool("skill_list")
    check("skill_list", "greet" in out and "say hello" in out, out)
    out, err = tool("skill_read", {"name": "greet"})
    check("skill_read", "greet.sh" in out, out)
    out, err = tool("skill_run", {"name": "greet", "script": "greet.sh", "args": "world"})
    check("skill_run", "skill-hello-world" in out, out)

    # memory/todo/config
    tool("memory_write", {"text": "test memory note"})
    out, _ = tool("memory_read")
    check("memory", "test memory note" in out, out)
    tool("todo_update", {"content": "# Todo\n- [ ] ship it\n"})
    out, _ = tool("todo_list")
    check("todo", "ship it" in out, out)
    out, err = tool("config_set", {"key": "limits.max_output_chars", "value": 5000})
    check("config_set", not err, out)
    out, _ = tool("config_get", {"key": "limits.max_output_chars"})
    check("config_get", "5000" in out, out)

    # cron
    out, err = tool("cron_add", {"name": "ping", "command": "echo cron-ran >> " + APP + "/workspace/cron-proof.txt", "every_minutes": 9999})
    check("cron_add", not err, out)
    out, err = tool("cron_run_now", {"name": "ping"})
    time.sleep(0.5)
    check("cron_run_now", os.path.exists(APP + "/workspace/cron-proof.txt"))
    out, _ = tool("cron_list")
    check("cron_list", "ping" in out, out)
    tool("cron_remove", {"name": "ping"})

    # MCP relay: relay to itself via stdio
    out, err = tool("mcp_config", {"action": "add", "name": "self", "command": APP + "/gemini-agent", "args": "--stdio --dir " + APP, "description": "self test"})
    check("mcp_config add", not err, out)
    out, err = tool("mcp_list")
    check("mcp_list", "self" in out, out)
    out, err = tool("mcp_tools", {"server": "self"})
    check("mcp_tools relay", "workspace_list" in out, out[:200])
    out, err = tool("mcp_call", {"server": "self", "tool": "todo_list", "arguments": {}})
    check("mcp_call relay", "ship it" in out, out)

    # auth: wrong secret 404
    try:
        req = urllib.request.Request("http://127.0.0.1:18765/mcp/wrong", data=b"{}", headers={"Content-Type": "application/json"})
        urllib.request.urlopen(req, timeout=5)
        check("auth wrong secret", False)
    except urllib.error.HTTPError as e:
        check("auth wrong secret", e.code == 404)

    # git_diff in non-repo should not crash
    out, err = tool("git_diff", {})
    check("git_diff no crash", isinstance(out, str), out[:100])
finally:
    proc.terminate()

print("\n%d failures" % len(fails))
sys.exit(1 if fails else 0)
