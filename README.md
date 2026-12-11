# Gemini Agent Container

把 Gemini 网页端套进一个标准 agent 容器壳：Gemini 是大脑（经官方
「关联应用 → 自定义 MCP 服务器」连接），这个程序是身体——工作区、
skills、记忆、待办、设置自控、定时任务、转接其他 MCP 服务，
以及本机完整的文件/shell/git 权限。官方 MCP 路线，不反代、不抓网页。

设计文档见仓库外 `Gemini-agent容器层-设计文档v2.md`（定档版）。
基础选型原定 Goose fork；实测 Goose 是 MCP 客户端、把工具反向暴露
成 MCP 服务无现成入口，改造面过大，故按同一设计自研轻量单二进制
（Go，纯标准库），工具面/目录/权限与设计一致。

## 用法

1. 下载对应平台包，解压到任意目录。
2. 运行 `gemini-agent`（Windows 双击或托盘脚本，Linux `./start.sh`）。
   首次启动自动生成 `workspace/`（配置、密钥、skills、记忆全在里面，
   不往系统其他地方散文件；删应用目录 = 清理干净）。
3. 把 MCP 地址填进 Gemini 关联应用：`https://<你的域名>/mcp/<secret>`
   secret 在 `workspace/secret.key`。对外暴露建议走 Tailscale Funnel。
   **拿到地址 = 拿到这台机器完整远程执行权，绝不外传。**
4. Gemini 连上后先 `workspace_list` / `workspace_open`，按需
   `skill_list`→`skill_read`、`mcp_list`→`mcp_tools`→`mcp_call`。

本地测试：`gemini-agent --stdio` 或 `python3 test_client.py`。

## 工具（27 个，懒加载压上下文）

- 工作区：workspace_list / open / create
- Skills：skill_list / read / run（SKILL.md 标准格式，放 workspace/skills/）
- MCP 转接：mcp_list / tools / call / config（用到才连接展开）
- 记忆待办：memory_read / write、todo_list / update
- 设置自控：config_get / set（完整控制本应用，改动留 .bak）
- 执行文件：read / write / edit / ls / search / shell / git_diff
- 定时：cron_list / add / remove / run_now

## 边界（写死）

- 完整权限、不逐项问；敏感凭据文件读取拦截 + 输出脱敏保留。
- 定时任务本地自跑留痕，**不能唤醒 Gemini**（官方无此入口）；
  Gemini 下次连上读日志/todo 接上。提醒类任务让脚本自己发 Telegram。
- 返回统一截断（config limits.max_output_chars），省上下文。

## 构建

GitHub Actions 多平台：Windows/Linux × x64/ARM64/ARMv7/x86-32。
本地：`go build -o gemini-agent .`（纯标准库，无依赖下载）。
