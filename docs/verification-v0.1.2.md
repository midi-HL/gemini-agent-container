# Gemini Agent Container v0.1.2 验收记录

2026-12-15 验收通过。[v0.1.2 Release](https://github.com/midi-HL/gemini-agent-container/releases/tag/v0.1.2) 的 7 个程序均可从源码逐字节重建。设备升级测试覆盖 Windows x64 和 Android 手机中的 Linux ARM64（Termux/PRoot）。另在隔离环境中运行了 Linux x64 客户端测试。

## 发布文件与重建

[发布提交 5caec6e](https://github.com/midi-HL/gemini-agent-container/commit/5caec6e01d85e7ff33257f7d66653a8f8bac7a94) 的 [Actions 构建与发布](https://github.com/midi-HL/gemini-agent-container/actions/runs/49297775197) 全部通过。11 个发布附件的大小和 SHA-256 均与 GitHub 记录一致。校验清单覆盖 Linux x86、x64、ARMv7、ARM64 和 Windows x86、x64、ARM64。将这 7 个程序和清单下载到同一目录后，运行 `sha256sum -c SHA256SUMS.txt` 即可复核。

Go 会把构建时可见的版本标签写入模块信息。直接从带有 v0.1.2 标签的副本构建时，部分文件的摘要与发布版不同。复现发布时的状态可按以下步骤操作。

1. 使用 `git clone --no-tags` 获取独立副本，检出上述发布提交。
2. 使用 Go 1.24.13，按[该提交的工作流](https://github.com/midi-HL/gemini-agent-container/blob/5caec6e01d85e7ff33257f7d66653a8f8bac7a94/.github/workflows/build.yml) 运行检查。构建前保留 `vet-test.log` 作为唯一未跟踪文件，即可复现 `go version -m` 显示的 `vcs.modified=true`。
3. 按工作流矩阵设置 `GOOS` 和 `GOARCH`，ARMv7 另设 `GOARM=7`。设置 `CGO_ENABLED=0`，使用 `go build -trimpath -ldflags="-s -w"` 和工作流中的输出路径构建。对照发布清单并逐字节比较，7 个文件全部匹配。

## 客户端与设备实测

`go vet` 通过。119 个顶层 Go 测试通过，另 1 个权限测试以非特权用户补测通过。Linux x64 发布程序通过 36 项客户端检查，覆盖工作区、文件操作、技能、定时任务、鉴权和 MCP 中继。

两台设备从 v0.1.1 升级后，各自通过本机和 HTTPS Funnel 复测 MCP。四条路径均通过健康检查和初始化，列出 27 个不同工具，成功调用 `workspace_list` 和 `skill_list`，最后关闭会话。手机首次复用 HTTP 连接时出现客户端异常，分别使用新连接和复用连接复测均通过，首次异常原因未确定。

手机的 PRoot 日常启动流程已把 Agent 接入第 1 组，冷启动成功，重复执行仍只有一个实例。统一看门狗随日常启动流程运行，只检查本机 `/healthz` 的 HTTP 状态，不读取响应 JSON，也不检查 Funnel 或完整 MCP 路径。轮询休眠间隔为 45 秒，单项实际探测间隔可能更长。第 1 组活动时，连续两次失败会调用同一 Agent 启动脚本，并沿用约 180 秒冷却和每滚动小时最多 5 次的上限。Agent 已退出或 PID 已失效时可重新启动。若同一 Agent 进程仍存活但卡死或 HTTP 失败，启动脚本不会终止它。隔离循环测试只验证两次失败会调用一次启动函数，未对生产进程进行故障注入。Android 整机重启后宿主是否自动启动 PRoot 和日常组仍未验证。若这段启动链路未运行，仍需先进入 PRoot 并启动日常组或 Agent。
