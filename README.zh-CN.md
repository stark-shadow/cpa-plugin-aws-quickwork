# Amazon QuickWork CPA 原生插件

由 CPA 管理 QuickWork OAuth 登录和凭据，插件直接连接 QuickWork（已同步上游 `aws-quickwork-2api` v0.5.0 协议与特性）。**不需要 `quickproxy`、HTTP 桥接或独立账号数据库；只有启用可选的原生 Outpost 设备工具时才需要桌面 Profile。** 仅限获授权的账号和服务；本项目非 AWS 官方产品。

将 Windows amd64 的 `aws-quickwork.dll`、Linux amd64 的 `aws-quickwork.so` 或 macOS arm64/amd64 的 `aws-quickwork.dylib` 放入 CPA 插件目录，启用插件后重启核心。在 CPA 登录面板选择 **QuickWork Personal** 或 **QuickWork Enterprise**，并保持面板开启直到保存凭据。本地浏览器自动回调；远程部署可先粘贴发现链接、再通过 CPA 原生接口提交授权码回调，接口见[英文说明](README.md)。旧桥接版升级需要删除旧动态库、`bridge_origins` 和旧凭据，重新登录。

登录时参照 Trae 的双卡片方式区分个人账号与企业 SSO；这两个 QuickWork 入口不代表国内版和国际版。浏览器回调根据语言显示中英文进度、继续按钮及返回 CPA 的提示。Token 刷新时若上游未重发 `id_token` 会自动保留原值，按 `expires_in` 与 JWT `exp` 的较早时间写入 `expires_at` 和 `refresh_interval_seconds` 以接入 CPA 后台自动刷新，并在请求临近过期或遇到上游 401/403 时按需自动刷新并持久化。

调用 `/v1/models` 和 `/v1/chat/completions`，使用 `aws-quickwork-{smart,fast,balanced,auto}`，主要特性包括：

- **调用方工具**：按当前请求的工具清单和 `tool_choice` 处理原生调用和文本标记。调用方已声明的同名工具保持原样。通用网页导航可映射到已声明的 Playwright 导航工具；仅有 CUA 时使用 CUA。不会根据文字预先授权浏览器操作。具体浏览器和登录状态以当前会话实测为准。
- **决策选项**：设置 `decision_widgets: true` 后，调用方提供原生 `request_user_input` 工具时直接调用它；不再输出 `<decision>` 或其他 XML/Markdown 选项标记。默认关闭。
- **图片输入**：OpenAI `image_url` 仅支持内联 Base64 data URL；图片按真实 MIME 类型上传为 QuickWork 附件，不再替换为文本占位符。远程 URL 默认拒绝以避免 SSRF。
- **文件输入**：Chat Completions `file` 与经 CPA 转换的 Responses `input_file` 支持内联 Base64 `file_data + filename`，文件按真实 MIME 类型上传为 QuickWork 附件；不支持远程 URL 或 OpenAI `file_id`。
- **长会话传输**：超过 63 KiB 的消息会把完整格式化的对话历史上传为经扫描的文本附件，内联保留有界的开头/结尾摘录和当前任务；有调用方工具时同时保留紧凑工具协议。若完整历史无法上传，请求会明确失败，不会静默丢弃上下文。模型上下文窗口不代表每一轮都能原样发送相同长度的文本。`xhigh`、`max`、`ultra` 是兼容输入，实际上游转为 `high`。
- **会话复用**：默认开启 `session_reuse`，按账号、模型和会话键（支持 `session_id`、`conversation_id`、`X-Session-Id`、`X-Conversation-Id`、`X-Thread-Id` 与 `prompt_cache_key`）复用上游线程并增量发送新增消息；没有显式会话键的请求会禁用复用，避免跨会话串线。已完成的助手消息会记录，避免下轮重复发送。上游线程过期时在输出前自动重建并回退全量上下文。
- **官方额度查询**：通过上游 `qbs-event`（`profile/usage`）读取月度与超额分钟数配额及订阅等级，不伪造未上报的上限；当凭据或套餐不支持该接口时明确提示而非显示为零。
- **出站代理路由**：统一通过凭据级 `proxy_url` 或插件配置 `proxy_url`（支持 `http://`、`https://`、`socks5://`、`socks5h://`、`direct`）路由 WebSocket、附件上传、额度同步与 Token 刷新。若在特定环境中遇到 TLS 握手超时（上游 Issue #10），可为 CPA 进程临时设置 `GODEBUG=tlsmlkem=0`。

可选配置项见[英文说明](README.md)（`request_timeout`、`session_reuse`、`session_ttl`、`keep_sessions`、`thinking_effort`、`chat_agent_id`、`timezone`、`locale`、`proxy_url`、`decision_widgets`）。不支持配额重置；Responses 请求在 CPA 转换为 Chat Completions 后可用。

## 可选：多账号原生设备工具

原生设备工具通过本机 `quickwork-agent`（Outpost）执行。每个 AWS 账号必须对应一个已登录的 Amazon Quick 桌面 Profile；CPA 的 OAuth 凭据不能直接注入 Outpost Profile。

1. 打开 Amazon Quick，在 Profile/账号菜单中选择 **Add another account**，完成目标账号登录。重复此步骤为所有需要原生设备执行的账号建立 Profile。
2. 查看 `C:\Users\<用户>\.quickwork\profiles.json`，记录每个 Profile 的 `data_path`，并确认其 AWS 账号 ID（12 位）。
3. 在 CPA 配置中为每个账号配置独立端口与 Profile 根目录：

```yaml
plugins:
  configs:
    aws-quickwork:
      enabled: true
      outpost_auto: true
      outpost_binary: C:\Users\<用户>\AppData\Local\quickwork\agent\quickwork-agent.exe
      channel: beta
      outposts:
        - account_id: 064718746122
          root: C:\Users\<用户>\.quickwork\profiles\social-xxxxxxxxxxxx
          port: 8781
          name: Codex Outpost
        - account_id: 126082478399
          root: C:\Users\<用户>\.quickwork\profiles\social-xxxxxxxxxxxx
          port: 8782
          name: Codex Outpost 2
```

Outpost 是可选功能。没有匹配 Profile 不再导致凭据被拒。调用方声明的工具及可映射的浏览器工具仍由调用方执行；配置了匹配 Outpost 时，其余原生设备工具交给 Outpost，否则由调用方工具桥处理。使用原生设备工具时，匹配的 Profile 需要已登录，并在 Amazon Quick 中共享相关文件夹。明确设置 `outpost_auto: false` 可以保留映射但不启动服务。`request_timeout` 留空时 smart/auto 默认 30 分钟，fast/balanced 默认 10 分钟；可显式指定 1 秒至 30 分钟。断线优先续接原回合，只有明确收到会话过期且尚未输出时才重新建会话。

运行 `go test -race ./...`（无 CGO 环境可用 `CGO_ENABLED=0 go test ./...`）、`./build.sh` 构建。GitHub Actions 的 **Build plugin** 工作流原生构建并测试以上四个平台；成功运行后可下载 `aws-quickwork-release-assets`，内含四个发布 ZIP 和合并后的 `checksums.txt`，不会自动发布。
