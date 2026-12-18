# Changelog

## 0.3.8-test.outpost-bridge.1

- Restores native Outpost coexistence with Codex/caller tool bridging: configured Outposts are selected even when caller tools or injected `request_user_input` make the bridge active.
- Caller-declared tools and mapped browser tools keep their caller-side handling; non-caller native device tools use the matching Outpost when configured, or fall back to caller bridging when no Outpost is configured.
- Preserves `tool_choice=none` and forced-function behavior, and adds regression coverage for Outpost selection and same-socket execution with an active caller bridge.

## 0.3.7-test.tool-continuity.1

- Prevents stale assistant messages that claim the cloud model has no local device or caller tools from being reused in long-history inline excerpts. The complete history attachment remains unchanged.
- Explicitly tells tool-enabled sessions that the Codex runtime is local and that listed caller tools execute on the user's machine, reducing cloud-only refusals after compaction or session reuse.
- Adds regression coverage for preserving early history and the current request while dropping stale no-tool refusals.

## 0.3.6

- Share one WebSocket per account across concurrent threads and improve session recovery.
- Preserve oversized conversation history by uploading the transcript as a text attachment. Fail explicitly if the upload fails.
- Improve Codex tool calls, attachments, and quota failover. Native Outpost and decision widgets are opt-in.

## 0.3.6-test.model-capabilities.124-full-history

- Rejects conversations larger than the supported attachment limit before serializing them into a WebSocket frame, avoiding unnecessary memory use while still refusing to silently drop history.

## 0.3.6-test.model-capabilities.123-full-history

- Applies the same current-request-first inline excerpt to oversized requests without caller tools, so both tool-enabled and plain Chat Completions requests preserve complete history consistently.

## 0.3.6-test.model-capabilities.122-full-history

- Puts the current user request and the bounded inline history excerpt before the attachment note, so faster models do not misclassify the turn as an unreadable file-only request. The complete history remains attached, and upload failures still stop the request instead of discarding context.

## 0.3.6-test.model-capabilities.121-full-history

- Adds a bounded inline excerpt from the beginning and end of the complete history alongside the full-history attachment. This keeps early tasks readable on faster models that intermittently treat text attachments as unavailable, while the attachment still preserves every message.
- If the complete history cannot be uploaded, the request now fails explicitly instead of silently compacting history and continuing with missing context.

## 0.3.6-test.model-capabilities.120-full-history

- Also attaches the complete conversation when a new upstream thread is created from a short fallback or continuation prompt. This closes the case where the inline prompt fits in one frame but the underlying conversation is still larger than the wire limit.

## 0.3.6-test.model-capabilities.119-full-history

- Preserves the complete conversation history for oversized tool-enabled requests by uploading it as a scanned QuickWork text attachment. The inline request keeps the current user task and compact tool protocol, so earlier messages, assistant replies, tool calls, and tool results are no longer discarded just because the single WebSocket frame is limited to 63 KiB.
- Falls back to the previous compact recent-history behavior only when the full-history attachment cannot be uploaded. Normal-sized requests and incremental session reuse are unchanged.

## 0.3.6-test.model-capabilities.117-native-user-input

- Re-injects Codex's native `request_user_input` tool into the QuickWork request when `decision_widgets` is enabled, because CPA strips the `message_user` namespace before plugin dispatch. The model can now produce real selectable options instead of raw XML.

## 0.3.6-test.model-capabilities.114-native-user-input

- Uses only Codex's native `request_user_input` tool for selectable options. Removes the experimental `<decision>` markup fallback so QuickWork no longer emits raw XML option blocks.

## 0.3.6-test.model-capabilities.113-native-options

- Prefers the caller's native `request_user_input` tool when available, so Codex and Dot can render their built-in selection UI. Falls back to `<decision>` markup only when the caller does not expose the native tool.

## 0.3.6-test.model-capabilities.112-decision-widgets

- Adds an opt-in `decision_widgets` setting that asks the model to emit native `<decision>` option widgets for clients such as Dot. The setting is disabled by default so other clients keep plain-text answers.

## 0.3.6-test.model-capabilities.111-continuation-fallback

- Keeps the latest assistant or tool progress when a short continuation has to fall back to a new upstream thread after a conversation-prefix mismatch.

## 0.3.6-test.model-capabilities.110-continuation-boundary

- Limits short-continuation progress to messages after the previous real user task, preventing stale tool results from older tasks leaking into the compacted request.

## 0.3.6-test.model-capabilities.109-continuation-fix

- Preserves the original task and the latest assistant or tool progress when an oversized history ends with a short continuation such as "continue" or "继续", instead of reducing the request to the continuation word alone.
- Removes obsolete isolated-home Outpost code that was superseded by direct profile roots and had no callers.

## 0.3.6-test.model-capabilities.108-fork-audit

- Upgrade from `.107` if the gateway rejects a previously accepted `xhigh`, `max` or `ultra` request. These are accepted input aliases, not distinct upstream reasoning levels. The effective level remains `high`.

## 0.3.6-test.model-capabilities.107-fork-routing

- Recommended for users of the earlier test builds. Browser requests no longer grant permissions or force an account switch based on keywords. Caller-defined tools keep their names and arguments. Generic navigation can use a declared Playwright tool, with CUA as an alternative when available.
- Keep the current multi-line task, latest tool output and caller instructions together when long histories are compacted. Native tool results no longer start a second user turn. A failed submitted request is not silently replayed on a new upstream thread.
- Keep concurrent replies isolated, retain upstream errors and avoid closing a queue while an event is being delivered. Explicit timeouts and `outpost_auto: false` now take effect even with saved profiles.
- Only the exact unmetered usage-limit notice or a quota error is treated as quota exhaustion. Normal text starts streaming without a fixed 64-byte delay. The model list distinguishes the four forwarded reasoning levels from compatibility aliases.

## 0.3.6-test.model-capabilities.106-final

- Treats QuickWork's in-band `You've reached your usage limit` reply as a credential-scoped 429 instead of a normal assistant message, so the core rotates to the next signed-in account instead of showing the limit text or stalling.
- Falls back to caller-provided tools for non-browser requests on accounts without a dedicated Outpost profile, so quota failover is no longer pinned to the single profile-backed account.
- Routes browser-intent requests to the account with a dedicated Outpost profile. Those accounts are the only ones that advertise QuickWork's native browser tools; other accounts now return a credential-scoped 503 so the core rotates instead of silently answering `browser tools are unavailable`.
- Pre-approves the native browser tool set for browser-intent turns, matching the desktop client's browser permission payload.
- When no Outpost profile is available, maps `browser_navigate` / `browser_launch` to the caller's CUA tool so a desktop browser can still be used without QuickWork native browser tools.
- Sends only the latest user message for a fresh turn even when trailing environment or developer context follows it, so forked conversations no longer leak their old task history into the upstream prompt.

## 0.3.6-test.model-capabilities.90-stopstale

- Sends `stop_generation` for the thread whenever a turn fails, matching the desktop client's stop behavior and preventing a stale upstream turn from occupying the account queue.

## 0.3.6-test.model-capabilities.89-final

- Uses the actual CPA-bound CUA tool name `mcp__cua_repl__js` for native browser bridging, which was the missing link in earlier fanqienovel/browser tests.
- Removes temporary tool-list diagnostics; keeps the client-style session resume, long-wait windows, task-focused prompt, and Outpost Node fallback.

## 0.3.6-test.model-capabilities.86-taskfocus

- For a fresh user turn with caller tools, sends only the latest user message (up to 8 KB) plus compact tool definitions instead of compacted history, so large Codex threads no longer lose the actual task or spend 18 minutes on old context.

## 0.3.6-test.model-capabilities.85-subonce

- Subscribes each thread with `session_connect` only once per WebSocket connection; reconnects clear the subscription set and re-subscribe active threads. This avoids repeated session connects that triggered QuickWork's automated content check.

## 0.3.6-test.model-capabilities.84-clientresume

- Adds a reconnect regression test proving the plugin re-subscribes with `session_id`/`last_event_id` and sends `stream_resume` after a dropped WebSocket.

## 0.3.6-test.model-capabilities.83-resume

- Matches the QuickWork client's reconnect path: each thread subscribes with `session_connect` carrying `session_id` and `last_event_id`; on a dropped WebSocket the session redials, re-subscribes active threads, and sends `stream_resume` instead of failing the turn immediately.

## 0.3.6-test.model-capabilities.82-promptguard

- Strengthens the inline protocol wording: tool results are outcomes of the model's own calls in this session, not user-provided attachments, and the model must not claim browser/command/file tools are unavailable.

## 0.3.6-test.model-capabilities.81-clientwait

- Disables the first-token abort by default and matches the QuickWork client's long-wait behavior: smart/auto get a 30-minute request window, fast/balanced get 10 minutes. Keepalive and reconnect remain active; no arbitrary 5-minute 502.

## 0.3.6-test.model-capabilities.80-smartwindow

- Gives smart/auto a 10-minute request window and disables the 150s first-token abort for those Opus-backed modes; fast/balanced keep the 150s fast retry.

## 0.3.6-test.model-capabilities.79-stalltimeout

- Adds `first_token_timeout` (default 150s): a turn with no upstream event is cancelled and retried on a fresh upstream thread instead of waiting for the full 5-minute request timeout.

## 0.3.6-test.model-capabilities.78-freshretry

- Drops old tool-result dumps when compacting a new user turn, while preserving tool results that follow the latest user message.
- Retries once with a fresh upstream thread when a turn ends with an empty truncated stream, avoiding a direct 502 after a long zero-token stall.

## 0.3.6-test.model-capabilities.77-toolresult

- Fixes compacted continuations that dropped tool results arriving after the last user message, which made browser turns repeat "I'll open the browser" and end with stream disconnects.

## 0.3.6-test.model-capabilities.76-codenode

- Prefers Codex's own Node runtime (`NODE_REPL_NODE_PATH`, `CODEX_CLI_PATH` siblings, or `~/.cache/codex-runtimes/.../node.exe`) for `QUICKWORK_NODE_PATH`, so Outpost browser support does not depend on the Amazon Quick desktop Electron bundle.

## 0.3.6-test.model-capabilities.75-nodepath

- Adds `outpost_node_path` and auto-detects the system Node (`node.exe`) for `QUICKWORK_NODE_PATH`, so the desktop Outpost browser can run without the app's bundled Electron Node. Users without the desktop agent still use the CUA/caller-tool bridge.

## 0.3.6-test.model-capabilities.74-cuabridge

- Bridges native QuickWork `browser_launch` / `browser_navigate` calls to the caller's `mcp__cua_repl.js` tool when present, so users without the desktop browser runtime can open pages through Codex's own browser automation.
- Returns a clear, fast tool error when neither a caller CUA tool nor a local Outpost is available, instead of waiting on the desktop browser.

## 0.3.6-test.model-capabilities.73-contextmeta

- Documents the probed 1,000,000-token context and full reasoning level set in each model's metadata. Live probes returned `context_window=1000000` for every effort and for smart (Opus 5.5), fast (Haiku 5.5), balanced (Sonnet 5.5), and auto.

## 0.3.6-test.model-capabilities.72-usagecontext

- Reports QuickWork's `context_window` and `resolved_model_id` in OpenAI usage instead of discarding them, so clients can size context from the actual upstream turn.

## 0.3.6-test.model-capabilities.71-toolctx

- Never moves oversized instructions or transcripts to attachments when caller tools are active; uses a compact inline instruction prompt and a compacted recent transcript instead.
- Drops previous cloud-identity refusals from the compacted transcript and adds a transport note that tool markers are executed by the runtime.

## 0.3.6-test.model-capabilities.70-compacttools

- Keeps compact tool names, parameter keys, and one-line descriptions inline when oversized session instructions are moved to an attachment, so the model no longer loses the caller tool interface or refuses to call Codex tools.
- Explicitly marks attachment names as transport labels and forbids passing them to file tools.

## 0.3.6-test.model-capabilities.69-configfields

- Exposes the Outpost, multi-account, channel, and idle-timeout settings in the plugin config metadata so management clients can edit them instead of requiring manual config edits.

## 0.3.6-test.model-capabilities.68-wssession

- Keeps each turn's `working_session_id` aligned with the shared WebSocket handshake so cloud-to-device Outpost routing stays bound to the same session.

## 0.3.6-test.model-capabilities.67-sessionrace

- Fixes a connection race where concurrent first requests each opened their own WebSocket before the shared session finished its handshake, hitting the account connection limit.

## 0.3.6-test.model-capabilities.66-multiplex

- Reuses one QuickWork WebSocket per AWS account and multiplexes concurrent turns by `thread_id`, so parallel subagents no longer consume one cloud connection each.
- Ends a turn as soon as the last `message_complete` arrives instead of waiting for the five-second idle grace, reducing per-turn latency.
- Reconnects on transport failure and keeps the existing credential rotation behavior; a failed account no longer blocks the next account.
- Ignores stale terminal events briefly after a turn ends, preventing a trailing `text_complete` from ending the next turn on the same thread.

## 0.3.6-test.model-capabilities.61-probe

- Fails fast when an Outpost Profile is not logged in and cleans up the unregistered agent process instead of waiting 60 seconds or leaving it running.

## 0.3.6-test.model-capabilities.60-probe

- Adds multi-account `outposts` configuration with per-account `root`, `port`, and `name`; each AWS account is routed to its own isolated `QUICKWORK_ROOT` Profile and lazily started Outpost manager.
- Preserves the legacy single-Outpost settings and reuses unchanged Profile managers across reconfigurations.
- Multi-account native execution requires one logged-in Amazon Quick desktop Profile per AWS account; CPA OAuth credentials are not injected into Outpost profiles.

## 0.3.6-test.model-capabilities.59-probe

- Routes every non-caller native tool call through the local Outpost, not only Python tools, matching the desktop courier and preventing file/shell device calls from stalling the upstream stream.

## 0.3.6-test.model-capabilities.58-probe

- Makes the QuickWork feature channel configurable with `channel` (`beta` or `prod`) instead of hardcoding beta in the plugin.

## 0.3.6-test.model-capabilities.57-probe

- Adds `outpost_account_id` and a credential-scoped, retryable mismatch error so CPA rotates away from AWS accounts that do not own the registered Outpost instead of silently serving cloud-only turns.

## 0.3.6-test.model-capabilities.56-probe

- Sends the desktop client's `X-Channel: beta` upgrade header so cloud-side feature flags match the local Outpost's beta channel.

## 0.3.6-test.model-capabilities.55-probe

- Advertises the installed Amazon Quick desktop version `1.2.4760` in OAuth, WebSocket handshakes, and turns so cloud-side device-tool capability gates match the local Outpost.

## 0.3.6-test.model-capabilities.54-probe

- Aligns the WebSocket URL, headers, session handshake, and user turn with the desktop client's stable `workingSessionId`, which is required for cloud-to-device tool routing.
- Keeps the same-session native Python execution and Outpost lifecycle fixes introduced in `.53-probe`.

## 0.3.6-test.model-capabilities.53-probe

- Native Python device tools now execute through the local Outpost `/local/invoke_tool` endpoint and return `tool_result` on the same QuickWork WebSocket, matching the desktop client's cloud-to-device relay instead of handing the call back to Codex and stalling the upstream turn.
- Added native tool-call deduplication, loopback Bearer-token authentication, request timeout propagation, and a 60 KB device-result cap with UTF-8-safe truncation.
- Reuses the running Outpost across unrelated plugin reconfigurations so changes to other providers no longer kill and restart the local agent mid-turn.
- Aligns the WebSocket URL, headers, session handshake, and user turn with the desktop client's stable `workingSessionId`, which is required for cloud-to-device tool routing.
- Added regression tests for local native execution, duplicate completion events, the Outpost HTTP protocol, and same-WebSocket tool-result delivery.

## 0.3.6-test.model-capabilities.52-probe

- Rebuilt the caller tool bridge for reliable Codex use: compact tool definitions, JSON-aware tag parsing, strict object arguments, custom tools, `allowed_tools`, parallel calls, and explicit protocol errors instead of silent `{}` fallbacks.
- Tool-enabled streams now emit safe prose incrementally without leaking protocol tags, preserve upstream finish reasons, and emit usage only when requested by Chat Completions or required by CPA Responses translation.
- Conversation reuse now isolates by account, model, and explicit session key, records completed assistant turns, preserves mid-conversation developer messages, avoids resending full instructions, and never evicts active sessions. Requests without an explicit key disable reuse and delete their upstream session.
- The 63 KB frame limiter now measures the actual Base64-wrapped WebSocket event, trims history only, protects caller instructions and tool definitions, and transports oversized instructions as an attachment with a compact inline tool protocol.
- Added real image and file input through QuickWork attachments. OpenAI `image_url` and Chat Completions `file` / CPA-translated Responses `input_file` accept inline Base64 data only; remote URLs and OpenAI `file_id` are rejected to avoid SSRF and unsupported Files API dependencies.
- Hardened native tool event state, AWS event-stream decoding, UTF-8 truncation, MIME handling, attachment naming, and the 16 MiB RPC ceiling for CPA duplicated/base64 payloads.
- Added regression coverage for tool parsing, streaming, session reuse, oversized frames, images, files, usage, and protocol detection.
- Added structural JSON repair for missing closing brackets/trailing commas and re-injects a compact tool/persona protocol on reused turns to prevent post-compaction capability denial.
- Strengthened post-compaction handling: attachments are optional reference data only, and reused turns re-inject the compact caller tool protocol.
- Restored neutral relay wording after upstream documentation confirmed that explicit identity-denial instructions can trigger safety refusals; caller instructions and tool markers remain the authoritative task channel.
- Neutralized tool execution wording to avoid cloud/local identity conflicts and accepted Markdown-fenced JSON inside tool-call tags.
- Aligned turn metadata with the AWS Quick desktop client and added native `tool_result` delivery for upstream tool calls, while keeping the caller tool bridge for arbitrary Codex tools.
- Accepted Markdown-fenced JSON supplied as a string-valued tool argument, preventing valid tool calls from failing with backtick parse errors.
- Removed Codex host `AGENTS.md` and environment blocks from upstream instructions so compacted sessions do not reinterpret the coding harness as the model's identity; real task instructions remain intact.
- Stripped Codex harness prompt blocks from user messages as well as instructions, and ignored tool tags mentioned inside inline code so refusals or examples do not become false tool-call parse errors.
- Returned marker-based caller tool results through the desktop-compatible `frontend_tool_result` event instead of a synthetic user message, preserving upstream tool state after compaction.
- Added a native shell bridge: AWS `run_python_on_device` / `run_python_outpost_local` calls are translated into Codex `exec_command` calls and returned through the upstream native `tool_result` channel.
- Restored `exec_command` to the marker-tool list for accounts without native device tools, and moved the active tool protocol ahead of the user transcript so it is read as session instruction rather than untrusted suffix text.
- Added a compact continuation turn after tool results so compacted sessions retain the latest user task without resending the full Codex harness prompt.
- Restored the latest real user task when a reused turn contains an automatic-compaction summary, preventing the model from continuing without a task.
- Recognized Codex Desktop's actual `Session-Id` and `Thread-Id` headers, enabling upstream session reuse across tool results and automatic compaction.
- Added a same-session fallback for compaction summaries that replace the entire message history, restoring the last real task even when incremental delta matching is no longer possible.
- Allowed compaction fallback when Codex rewrites the system prompt during compression, while retaining strict prompt matching for normal incremental turns.
- Preserved the tail of long user messages when rebuilding continuation prompts, keeping the actual task instead of truncating it away with background context.
- Kept marker-tool results in a task-aware text continuation turn; reserved native `tool_result` events for actual upstream native calls to avoid resetting model context.
- Placed continuation tasks before tool setup and reduced restored task context to a short tail, preventing long background text from burying the actual request.
- Fixed reused-session lifecycle so the upstream thread is not deleted after the first turn; previously every reuse attempted to continue a deleted thread and fell back to a task-less compaction summary.
- Added same-session fallback for tool-result turns whose history was rewritten, even when no compaction keyword is present.
- Reduced restored continuation tasks to the final non-empty request line, avoiding repetitive background text in compressed follow-up turns.
- Reused the existing upstream thread for every same-key request when incremental history matching fails, preventing task-less new sessions after Codex rewrites its message history.
- Limited same-key fallback turns to the original task plus current tool results or request, avoiding duplicate assistant/tool history in upstream messages.
- Restarted a fresh upstream thread with the restored task when incremental reuse fails, avoiding invalid requests against stale or compacted thread state.
- Accepted structured content in tool/function result messages, preventing valid multi-step tool results from being rejected as unsupported text requests.
- Kept attached instruction prompts compact by referencing tool schemas without repeating the full tool-name list, reducing the chance that the user task is moved into an attachment.
- Simplified tool protocol wording to positive call/result instructions, reducing safety-filter triggers from negative enforcement language.
- Converted harness-only compaction messages into a neutral continuation prompt instead of failing with an empty-message error, allowing same-session task restoration to run.
- Removed the unused frontend tool-result branch and bookkeeping; marker tools use task-aware text continuation, while native calls use `tool_result`.
- Preserved a factual local workspace anchor when stripping Codex environment context, reducing cloud-identity drift in real harness sessions.
- Excluded the local workspace anchor from task extraction so compaction continuations restore the real request instead of only the workspace path.
- Added a headless Outpost probe: plugin-managed quickwork-agent lifecycle, invokingOutpostId/Name, and working session fields for native device-tool binding.
