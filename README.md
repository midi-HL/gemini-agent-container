# Gemini Agent Container

当前版本为 0.1.2（Go 单二进制，纯标准库）。

把 Gemini 网页端套进一个标准 agent 容器壳：Gemini 是大脑（经官方
「关联应用 → 自定义 MCP 服务器」连接），这个程序是身体——工作区、
skills、记忆、待办、设置自控、定时任务、转接其他 MCP 服务，
以及本机完整的文件/shell/git 权限。官方 MCP 路线，不反代、不抓网页。

设计文档见仓库外 `Gemini-agent容器层-设计文档v2.md`（定档版）。
基础选型原定 Goose fork；实测 Goose 是 MCP 客户端、把工具反向暴露
成 MCP 服务无现成入口，改造面过大，故按同一设计自研轻量单二进制
（Go，纯标准库），工具面/目录/权限与设计一致。

## 用法

### 下载与校验

从 [v0.1.2 Release](https://github.com/midi-HL/gemini-agent-container/releases/tag/v0.1.2)
选择一个适合目标系统和架构的可执行文件，无需解压。将它和 `SHA256SUMS.txt`
下载到空目录。使用启动脚本时，另行下载同版本脚本。

| 系统 | 可执行文件 | 启动脚本 |
| --- | --- | --- |
| Linux | `gemini-agent-linux-x64`、`gemini-agent-linux-arm64`、`gemini-agent-linux-armv7`、`gemini-agent-linux-x86` | `start.sh` |
| Windows | `gemini-agent-windows-x64.exe`、`gemini-agent-windows-arm64.exe`、`gemini-agent-windows-x86.exe` | `tray.ps1` |

`SHA256SUMS.txt` 只覆盖七个程序。先按下载时的原文件名校验，再改名。
脚本可单独对照 GitHub Release 上相应附件的 SHA-256。若有任何不符，停止安装。

- Linux 使用 GNU coreutils 时，在下载目录运行
  `sha256sum --check --ignore-missing SHA256SUMS.txt`，确认所选程序显示 `OK`。
- Windows 在下载目录运行 PowerShell 命令
  `Get-FileHash -Algorithm SHA256 .\gemini-agent-windows-x64.exe`，
  将文件名换成实际下载的版本，核对清单中同名行的完整摘要。

### 安装与升级

首次安装时，新建一个专用目录，按下表放入校验过的程序和可选脚本。
首次启动会在应用目录下生成 `workspace/`，存放配置、密钥、技能和记忆。

| 系统 | 安装后的程序名 | 启动方式 |
| --- | --- | --- |
| Linux | `gemini-agent` | 在安装目录执行 `chmod 700 gemini-agent start.sh`，再运行 `./start.sh`。不用脚本时只给程序执行权限，运行 `./gemini-agent` |
| Windows | `gemini-agent.exe` | 直接运行程序，或用同目录的 `tray.ps1` 管理托盘，只选一种方式 |

升级前先在其他目录校验新文件。停止原启动任务和旧进程，确认端口已释放，
备份原程序和脚本，再替换安装目录中的同名文件，保留整个 `workspace/`。
两份脚本都优先选择表中的固定文件名。仅在旧程序旁放一个带架构名的新文件，
仍可能启动旧版。Linux 还需重新确认新文件的执行权限。

在手机的 Linux 容器中，可从已有的日常启动流程调用安装目录下的
`start.sh`（使用绝对路径）。该脚本只负责启动程序与检查 PID。
Android 开机后还需要宿主环境先拉起 Linux 容器并执行该流程。

### 验收与连接

1. 按原方式启动，查询默认的 `http://127.0.0.1:8765/healthz`。
   确认 `ok` 为 `true`、`version` 为 `0.1.2`、`audit_degraded` 为 `false`。
   若改过监听地址或端口，请使用实际配置。健康检查不需要密钥。
2. 将 MCP 地址填入 Gemini 关联应用。根路径转发时使用
   `https://<域名>/mcp/<secret>`。若 Tailscale Funnel 将 `/agent` 挂载到
   本地服务根路径，使用 `https://<域名>/agent/mcp/<secret>`。
   非标准 HTTPS 端口需在域名后附上端口号。密钥保存在 `workspace/secret.key`。
   **持有完整地址即可使用本机权限，请勿公开或写入日志。**
3. 连接后用 `tools/list` 确认工具列表，再调用 `workspace_list`
   核对实际工作区。需要切换时再调用 `workspace_open`。

本地 MCP 客户端也可从安装目录启动 stdio 模式。Linux 使用
`./gemini-agent --stdio`，Windows 使用 `.\gemini-agent.exe --stdio`。
HTTP 和 stdio 实例都会启动定时任务，请避免让多个实例同时使用同一个应用目录。
源码中的 `test_client.py` 仅用于隔离测试环境，它会清空 `/tmp/app-test`
并复制 `/tmp/gemini-agent` 进行测试。

默认应用目录始终是二进制所在目录；需要其他位置时显式指定
`--dir /absolute/app/path`。开发可用 `go run . --dir "$PWD"`；不指定
`--dir` 的 `go run` 会在 Go 临时二进制目录生成 workspace。

Linux 启动前请确保所选二进制文件有执行权限。启动脚本读取
`gemini-agent.pid`，通过 `/proc` 核对存活进程的可执行文件是否属于本目录，
忽略被其他程序占用的旧 PID。系统无法提供进程信息时只检查 PID 是否存活。
脚本先创建日志目录，启动后检查进程存活，失败以非零码退出，
错误在 `workspace/logs/server.log`。
Windows 托盘启动失败会显示错误并退出，stderr 保存在
`workspace/logs/server.stderr.log`（上次启动的日志保留为 `.1`）。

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
- `limits.max_output_chars` 按 UTF-8 字节计量，默认 12000，单次工具调用
  返回的正文或错误信息最多 512 KiB（524288 字节）。截断提示、行号、
  分页提示和搜索摘要都计入限额。通用截断提示中的数字按实际省略的
  字节数计算。限额小到放不下完整提示时，只保留能容纳的完整字符。

## 入口、安全与运行预算（0.1.2）

- 工具参数按 `tools/list` 的 schema 校验必填、类型和枚举；缺失与显式
  空字符串不同。`arguments: null` 被拒绝，参数错误不会执行工具。
- `workspace/secret.key` 只接受固定 48 位 hex（允许末尾换行，文件上限
  128 字节）。已有非法文件会明确报错，不静默覆盖；POSIX 启动/重载
  会收紧并验证 `0600`，Windows 的 chmod 为尽力而为，不替代 ACL。
  首次密钥使用独占创建，避免并发启动互相覆盖。
- 轮换时将新生成的 48 位随机 hex 钥写到**同目录临时文件**，设置权限
  后 rename 为 `secret.key`。下一次 HTTP 请求检查文件身份、mtime、
  大小及模式并重载；重载成功后旧钥失效。非法/不可读更新保留最后
  一把有效钥，stderr/audit 限频报告。已进入执行的旧请求不追溯撤销。
- 有 `Origin` 时只接受本机来源，或 HTTPS 下与已接受 Host 一致的来源；
  无 Origin 的服务端客户端可用。Host 默认接受 localhost/回环、
  `server.listen` 的具体地址及 `*.ts.net`（Funnel，须保留 Host）。
  其他反向代理域名可在现有 `[server]` 段新增
  `allowed_hosts = "agent.example.com,other.example.com"`；不信任转发头。
  POST 必须为 `application/json`，可带 charset。
- HTTP 全局在途请求上限 32，超限立即 503；body 上限 16 MiB，完整读取
  和 JSON 校验后才执行，超限 413。请求头 10 秒、body 30 秒、空闲连接
  60 秒。`WriteTimeout=0` 避免误杀最长 3600 秒的 shell；执行完成后
  单独设置 15 秒响应写期限，工具使用自身 deadline。
- HTTP/stdio 共用 JSON-RPC 校验与 batch 实现。batch 最多 32 条，超限
  整批拒绝；总响应最多 1 MiB，总执行 context 预算 3610 秒。响应/时间超限会
  明确报错并停止后续条目；当前条目可能已经完成，避免直接整批重试。
  单工具输出另有 512 KiB 硬上限，原 config 限额仍在其内生效。
- 每次工具调用锁内获取工作区快照，并显式传给路径、搜索、shell、git
  等调用。HTTP 单条 `initialize` 返回随机 `Mcp-Session-Id`，客户端后续
  请求必须回传该头，工作区和 requestId/取消域按会话隔离。会话最多
  256 个，空闲 30 分钟回收，满额返回 503；未知/过期 ID 返回 404，需
  重新初始化。`DELETE` + session 头释放会话并取消该会话任务。
  不带 session 的每个 HTTP payload 固定从容器工作区开始，切换只影响
  同一 batch 的后续条目；stdio 继续保留并持久化自己的当前工作区。
- HTTP `notifications/cancelled` 按同一 session 的 requestId 取消在途 context，并传到
  shell/skill/cron 手动执行；取消当前 batch 条目会停止后续条目。
  网络意外断连不等同于显式取消。stdio 保持有界同步执行，执行期间
  不能读取后续取消通知；仍受工具 deadline 和服务停机取消约束。
  relay 同样贯穿单次调用 context，120 秒总预算覆盖初始化、排队、写入和读取；
  stdio 超时会关管道、终止并回收子进程，停机也会关闭 HTTP/stdio relay。
- SIGTERM/SIGINT 停止接单、取消任务、停止 cron、关闭并 wait relay，
  HTTP Shutdown 最多等 10 秒，生命周期写入 audit。Unix shell 取消会
  终止普通子进程组；Windows 标准库路径只终止直接子进程。Windows
  托盘 Stop 使用强制停止，不能保证执行 Go 信号退出钩子。
- audit 统一在落盘前脱敏（包括入口钥、常见 token、凭据赋值），不随
  `sensitive_block=false` 关闭。日志 POSIX `0600`，5 MiB 轮转，保留
  `audit.log.1` 一份；审计失败继续服务，stderr 每分钟最多报告一次，
  `/healthz` 的 `audit_degraded` 表示是否降级。历史日志不会自动重写。
- stdio 工作区切换先以同目录临时文件 + Sync + rename 保存 `state.json`，
  成功后再切换内存状态；HTTP 会话状态仅在内存中，不互相改写重启默认值。
  创建必需引导文件/读取配置失败均向上传播。
- `full_access=false` 禁止所有写入/执行能力，包括 `config_set`、`git_diff`
  （Git 可能启动仓库配置的外部辅助程序）与 `mcp_tools`（懒初始化可能
  启动配置的 stdio 命令），不能通过工具自行重新开启。
- 文件正文入口（含预览、memory、skill、todo）统一检查原路径及解析后的
  实际路径；read/search 只读普通文件，分别最多 8/2 MiB，再用“上限+1”
  限量读取，读取后复核文件身份。分页与搜索在组装结果时执行字节预算。

## 定时任务与配置持久化

- `schedule` 使用五字段 `min hour dom mon dow`。支持 `*`、单值、升序范围、
  逗号列表，以及 `*/n`、`a-b/n`、`a/n` 步长。`a/n` 从 a 到字段上界，
  例如 `5/15 * * * *` 在第 5、20、35、50 分执行；下降范围、空列表项、
  非正步长等非法表达式会报错。日期/月的 `*/n` 从合法下界 1 开始。
- 星期日可写 0 或 7。日期与星期都不是 `*` 时取 OR；其中一个为 `*` 时
  只按另一个字段匹配；分钟、小时、月份始终同时满足。
- `every_minutes` 优先于 `schedule`。任务文件和内部接口的安全间隔上限为
  153722867 分钟，防止 duration 溢出；工具入口保持原有 1–525600 分钟限额。
  同名任务不重入；删除/更新后的旧快照不能启动，旧运行结果不会写入新任务。
- 调度器每 20 秒检查一次。五字段任务派发前先将该任务的触发分钟
  `last_fired_minute` 写入 `workspace/cron/jobs.json`。同一分钟内重启也不会
  重复派发，下一次匹配仍可运行。旧文件没有该字段时按 `last_run` 所在分钟
  去重。写入失败会记录审计错误，当前轮不派发这些任务。若写入后、启动命令前
  进程退出，该分钟的任务可能漏跑。`cron_run_now` 不受分钟去重限制。
- `jobs.json` 不存在表示空列表；损坏、非法任务或读取失败会阻止启动，
  原文件保留。新增、更新和删除先原子落盘，再提交内存。执行结束后即使
  结果保存失败，本进程仍保留 `last_run`，间隔任务从本次完成时间重新计时。
  保存错误写入审计日志，手动执行也会返回保存错误或 shell 错误。
  结果包含 `last_status` 和 `last_error` 字段。
- `config.toml` 支持 `[section]`、`key = value`，值为双引号字符串、单引号
  字面字符串、整数、浮点数或布尔值。节头和值后可跟 `#` 注释；引号内的
  `#` 保留。节名/键名限 `[A-Za-z0-9_-]+`；根节可直接写键。非法行带行号报错。
- `config_set` 只接受 1–65535 的整数作为 `server.port`，改动在重启后生效。
  HTTP 启动时省略 `--port` 或传 `--port 0` 会读取配置，缺省值为 8765。
  配置中的字符串、浮点数、布尔值和越界端口都会报错。显式指定的非零
  `--port` 优先于配置，同样必须在 1–65535 范围内。
- 配置和任务写入复用同目录临时文件 + Sync + rename；配置先可靠保存
  `.bak`，备份失败则原配置与内存都保持原状。新配置/任务文件和配置备份
  使用 `0600`，已有宽权限备份也在替换时收紧。

## MCP 中继配置

`mcp_tools` 按 `tools/list` 返回的 `nextCursor` 依次取页，按原顺序合并工具并
统计总数。游标缺失或为空字符串时结束，所有页面共享一次调用的 120 秒
总时限及调用方更短的截止时间。每次最多读取 100 页。游标重复、类型错误
或超过页数上限时会报错并移除缓存连接。合并后的文本仍受单工具输出限额约束。

`mcp_config` 的 `args` 推荐传字符串数组，例如
`["--config", "/path with spaces/config.json", ""]`，保留空格和空参数。
旧字符串格式继续支持：Unix 按单/双引号和反斜杠分词；Windows 按双引号、
引号前反斜杠的命令行规则分词，单引号为普通字符。均不执行 shell 展开、
变量替换、通配符、管道或重定向；未闭合引号/转义会报错。

HTTP 服务可增加 `headers` 字符串对象，例如
`{"Authorization":"Bearer <token>","X-Tenant":"example"}`。协议管理的
`Accept`、`Content-Type`、`Mcp-Session-Id` 和 `Mcp-Protocol-Version`
不会被自定义值覆盖；headers 不写入工具审计参数，配置认证值从错误中脱敏。
旧 `servers.json` 数组及 `command`、`args`、`url`、`env` 等字段继续有效。
配置损坏/不可读时明确报错，禁止按空配置覆盖；修改采用加锁的原子替换。

HTTP 中继携带初始化所得 session，收到带 session 的 404 时重新握手并重试一次，
关闭时发送 DELETE（容忍服务端不支持）。JSON/SSE 响应及 stdio 帧均有
16 MiB 上限；SSE 合并多行 data，在匹配 ID 的完整事件到达后立即返回。
正常 RPC 业务错误和工具 `isError` 仅向调用者报错，保留健康客户端。

## 构建

GitHub Actions 构建上表中的七个平台，ARMv7 仅提供 Linux 版本。
本地：`go build -o gemini-agent .`（纯标准库，无依赖下载）。
测试：`go vet ./...`、`go test ./...`；Unix 可加 `go test -race ./...`。
GitHub Release 在 tag 推送或 main 提交消息包含 `[release]` 时发布；tag 推送沿用
`github.ref_name` 作为名称和 tag，`[release]` 提交使用 `v0.1.2`。
