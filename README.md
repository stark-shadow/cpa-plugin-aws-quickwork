# Amazon QuickWork native CPA plugin

QuickWork OAuth and direct OpenAI-compatible chat execution in CLIProxyAPI (synced with upstream `aws-quickwork-2api` v0.5.0 protocol behavior). No `quickproxy`, HTTP bridge, or separate credential database is required. A desktop Profile is required only when the optional native Outpost device tools are enabled. Use only with accounts and endpoints you are authorized to access. This is not an AWS product.

## Install and sign in

Place `aws-quickwork.dll` (Windows amd64), `aws-quickwork.so` (Linux amd64), or `aws-quickwork.dylib` (macOS arm64/amd64) in the CPA plugin directory and restart CPA. The optional OMC descriptor does not change the installation or login process.

```yaml
plugins:
  enabled: true
  dir: plugins
  configs:
    aws-quickwork:
      enabled: true
      request_timeout: ""
      session_reuse: true
      session_ttl: 30m
      keep_sessions: false
      thinking_effort: ""        # "", off, low, medium, high
      chat_agent_id: ""          # optional custom QuickWork agent ID
      timezone: UTC
      locale: en-US
      proxy_url: ""              # optional http://, https://, socks5://, socks5h://, or direct
      decision_widgets: false    # use the native request_user_input tool for selectable options
```

Open **QuickWork Personal** or **QuickWork Enterprise** from CPA OAuth and keep the panel polling while completing the browser flow. Start requests can set `region` (default `us-east-1`). Both cards create native `aws-quickwork` credentials. Keep CPA's auth directory private; CPA persists the OAuth credential there. Upgrading from 0.1.0 requires removing the old DLL/library, `bridge_origins`, and old bridge credentials, then signing in again. There is no bridge fallback.

Token refresh preserves the existing `id_token` when the upstream refresh response omits it, tracks the earlier expiry between `expires_in` and JWT `exp`, exposes `expires_at` and `refresh_interval_seconds` metadata for CPA's background auto-refresh loop, proactively refreshes and persists expired/near-expiry credentials on demand (and retries once on upstream 401/403), and routes per-account refresh, quota sync, WebSocket, and attachment calls consistently through the credential's `proxy_url` (or plugin/host proxy fallback).

For a remote CPA host, start the same native OAuth flow using the management key and `GET /v8/management/oauth/auth-url?provider=aws-quickwork-personal` (or `aws-quickwork-enterprise`). After discovering the account in the browser, submit the loopback discovery URL with its `nonce` and the CPA flow's `state` as `{"state":"…","redirect_url":"…"}` to the authenticated plugin endpoint `POST /v0/management/plugins/aws-quickwork/oauth/discovery`. Open the returned `authorize_url`. Submit the final loopback URL containing `code` and `state` as `{"redirect_url":"…"}` to CPA's `POST /v8/management/oauth/callback`. Poll `GET /v8/management/oauth/status?state=…` with the management key to save the credential. Do not paste callback links into chat or logs. A stock panel may not offer a UI for the first (discovery) request.

## Chat, tools, attachments, and quota

- **Models:** Call `/v1/models` and `/v1/chat/completions` with `aws-quickwork-smart`, `aws-quickwork-fast`, `aws-quickwork-balanced`, or `aws-quickwork-auto`.
- **Image input:** OpenAI `image_url` parts accept inline Base64 data URLs. Images are uploaded as real QuickWork attachments with their MIME type instead of being replaced by text placeholders. Remote URLs are rejected to avoid SSRF.
- **File input:** Chat Completions `file` parts and CPA-translated Responses `input_file` accept inline Base64 `file_data` with `filename`. Files are uploaded as real QuickWork attachments. Remote URLs and OpenAI `file_id` are not supported.
- **Caller tools:** The runtime interprets structured tool markers and native calls against the declared tools and `tool_choice`. Explicit caller names are preserved. Generic browser navigation uses a matching Playwright tool, or CUA when that is the available interface. No browser action is pre-approved based on text. Browser availability and signed-in profiles are local to each client.
- **Decision widgets:** Set `decision_widgets: true` to let the model call Codex's native `request_user_input` tool when the caller provides it. No XML or Markdown option fallback is emitted. Disabled by default.
- **Transport:** Oversized requests over the 63 KiB wire budget upload the complete formatted conversation history as a scanned text attachment, while the inline request keeps a bounded beginning/end excerpt, the current task, and compact tool protocol when tools are present. If the complete history cannot be uploaded, the request fails instead of silently discarding context. A model context window is not the same as the bytes carried in a single request. Higher reasoning aliases (`xhigh`, `max`, `ultra`) forward as `high`.
- **Session reuse:** When `session_reuse` is enabled (default), each `(authID, model, conversation)` reuses its upstream thread and sends only incremental message deltas. `session_id`, `conversation_id`, `X-Session-Id`, `X-Conversation-Id`, `X-Thread-Id`, and `prompt_cache_key` are honored for isolation; requests without an explicit key disable reuse rather than risk cross-session collisions. Completed assistant messages are recorded so the next turn does not resend them; expired upstream threads automatically reset and retry with the full transcript before any output is emitted.
- **Official quota sync:** The quota provider queries QuickWork's official `profile/usage` endpoint (`qbs-event`) and normalizes monthly and monthly-overage minute allowances and subscription tier into CPA's quota UI. Uncapped overage limits are never fabricated as zero; if a credential or plan does not expose official usage, the quota panel explains this clearly instead of displaying zero. Quota reset remains unsupported. Responses requests work when CPA translates them to Chat Completions before dispatch.
- **TLS handshake compatibility:** If Go hits a TLS handshake timeout against QuickWork endpoints on affected hosts (upstream Issue #10), run CPA with process-scoped `GODEBUG=tlsmlkem=0` while keeping default TLS verification enabled.

## Optional multi-account native device tools

Native device tools use the local `quickwork-agent` (Outpost). Each AWS account needs its own logged-in Amazon Quick desktop Profile; CPA OAuth credentials cannot be injected into an Outpost Profile directly.

1. Open Amazon Quick, choose **Add another account** from the Profile/account menu, and sign in. Repeat for every account that needs native device execution.
2. Read `C:\Users\<user>\.quickwork\profiles.json` and record each Profile's `data_path` and 12-digit AWS account ID.
3. Configure one entry per account with a unique port and Profile root:

```yaml
plugins:
  configs:
    aws-quickwork:
      enabled: true
      outpost_auto: true
      outpost_binary: C:\Users\<user>\AppData\Local\quickwork\agent\quickwork-agent.exe
      channel: beta
      outposts:
        - account_id: 064718746122
          root: C:\Users\<user>\.quickwork\profiles\social-xxxxxxxxxxxx
          port: 8781
          name: Codex Outpost
        - account_id: 126082478399
          root: C:\Users\<user>\.quickwork\profiles\social-xxxxxxxxxxxx
          port: 8782
          name: Codex Outpost 2
```

Outpost is optional. A missing mapping does not reject a credential. Caller-declared tools and mapped browser tools keep using the caller interface; when a matching Outpost is configured, remaining native device tools run through it, otherwise caller bridging handles them. For native device requests the configured profile must be signed in and the target folder shared in Amazon Quick. An explicit `outpost_auto: false` overrides saved profiles. An empty `request_timeout` uses 30 minutes for smart/auto or 10 minutes for fast/balanced; set 1s–30m to override. A dropped connection can resume the same turn; only an explicitly expired session can be restarted before user-visible output.

## Build and validation

Use Go 1.26.10+, a CGO-compatible C compiler and Python 3. Run `go test -race ./...` (or `CGO_ENABLED=0 go test ./...` for pure-Go unit tests) and `./build.sh` (`PYTHON=python` if appropriate). The archive and checksums go to `dist/`. The GitHub Actions **Build plugin** workflow builds and tests all four platforms natively. Download `aws-quickwork-release-assets` from a successful run for the four release ZIPs and their combined `checksums.txt`; the workflow does not publish a release. See `acceptance/` for local host verification.
