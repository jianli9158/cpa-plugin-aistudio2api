# cpa-plugin-aistudio2api (AIStudio2API for CLIProxyAPI)

<p align="center">
  <a href="./README.md">简体中文</a> | <strong>English</strong>
</p>

<p align="center">
  <a href="https://github.com/Mag1cFall/AIStudio2API"><img src="https://img.shields.io/badge/Upstream-Mag1cFall%2FAIStudio2API-blue?style=flat-square" alt="Upstream AIStudio2API" /></a>
  <a href="https://github.com/router-for-me/CLIProxyAPI"><img src="https://img.shields.io/badge/Host-CLIProxyAPI%20C%20ABI%20v1-emerald?style=flat-square" alt="CLIProxyAPI C ABI v1" /></a>
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-MIT-green?style=flat-square" alt="MIT License" /></a>
</p>

> **Upstream Attribution & Acknowledgements**  
> This repository is a native **[CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI)** dynamic-library plugin port (C ABI v1 / Schema v10) of **[Mag1cFall/AIStudio2API](https://github.com/Mag1cFall/AIStudio2API)**.  
> The core Google AI Studio protocol stack (MakerSuite `GenerateContent`, Build `CodeAssistantOffline`, Firefox/uTLS fingerprint spoofing, in-process SpiderMonkey BotGuard WAA VM, multi-account cooldown scheduling, and multi-protocol translation) originates from **[Mag1cFall/AIStudio2API](https://github.com/Mag1cFall/AIStudio2API)** under the [MIT License](./LICENSE).

> [!WARNING]
> **Security Notice: `-build` Code-Assistant Models Protected Off by Default (`v1.2.5`)**  
> Starting in `v1.2.4` / `v1.2.5` (synced with upstream [`Mag1cFall/AIStudio2API`](https://github.com/Mag1cFall/AIStudio2API) and [#11](https://github.com/jianli9158/cpa-plugin-aistudio2api/issues/11)), all `-build` code-assistant (Applet) models are **disabled by default (`enable_assistant_models: false`)**:
> 1. **How `-build` Applet Models Worked**: Under the hood, `-build` models invoked `CreateApplet` / `SaveApplet` to repeatedly create `"Untitled"` AI Studio Applets in the account's Google Drive and injected prompt overrides to hijack the Applet's internal file-editing tools for general function calling.
> 2. **Google AI Studio Applet Ban Wave**: Google recently tightened automated abuse and malware scanning on AI Studio Applets. When `-build` models were used with coding agents (such as Claude Code, Codex, or Cline), agent system prompts, shell commands, and code payloads uploaded into Applets frequently tripped Google's safety filters—resulting in permanent AI Studio account suspensions (`servicerestricted`).
> 3. **Recommended Usage**: Use standard **Playground channel models** without the `-build` suffix (e.g., `gemini-3.8-flash`, `gemini-4-argon`, `gemini-3.1-pro-preview`). If you specifically need `-build` models on disposable test accounts, explicitly set `enable_assistant_models: true` in plugin config.

---
## Key Features

- **In-Process SpiderMonkey BotGuard WAA Engine**: Statically links the Firefox 159 SpiderMonkey C++ engine directly into the plugin shared library (`.dylib` / `.so` / `.dll`), executing Google BotGuard WAA bytecode and generating fresh proofs in milliseconds inside the CLIProxyAPI process—no external browser required for inference.
- **Local Camoufox Fingerprint-Isolated Login (Zero-Download + Automatic Chrome Fallback)**: Auto-detects locally installed Camoufox (standalone AIStudio2API desktop runtime, OS app folders, Python/Playwright caches, `PATH`, or explicit `camoufox_path`) to isolate per-account fingerprints (`camoufox-fingerprint.json`, shared with the in-process SpiderMonkey runtime), falling back automatically to an isolated local Chrome window when Camoufox is absent or fails to launch—strictly zero external downloads.
- **Full Playground + Build Channel Support**:
  - **Playground Channel** (`MakerSuiteService/GenerateContent`): Supports `gemini-3.8-flash`, `gemini-4-argon`, `gemini-2.5-pro`, `gemini-2.5-flash`, Imagen, Veo, TTS, Decision, and thinking-level suffixes (both CPA parenthesized syntax `(minimal)` / `(low)` / `(medium)` / `(high)` / `(xhigh)` / `(max)` / `(<budget>)` and hyphen shorthand `-minimal` / `-low` / `-medium` / `-high` / `-xhigh` / `-max`; models whose upstream catalog does not advertise `minimal`, such as `gemini-3.8-flash`, automatically clamp to their lowest supported level `low`).
  - **Build Proxy Channel**: Supports the Build proxy channel and optional hidden-model discovery; high-risk `-build` code-assistant models are disabled by default unless `enable_assistant_models: true` is set.
- **Native 4-Protocol Input/Output**: Accepts and streams `chat-completions` (OpenAI Chat), `responses` (OpenAI Responses), `anthropic` (Claude Messages), and `gemini` (Google Gemini Native) formats.
- **Complete CLIProxyAPI Plugin Capabilities (All 9 Interfaces)**:
  1. `auth_provider`: Supports clicking **"Start Login"** directly in the ECPA / CPA OAuth dashboard (`auth.login_start` / `auth.login_poll`) to launch a local isolated browser (Camoufox fingerprint-isolated first, automatic Chrome fallback), auto-complete Drive OAuth consent, and sync 1-to-1 with `~/.cli-proxy-api/aistudio2api-<email>.json`.
  2. `model_provider`: Static + per-credential dynamic discovery of Playground & hidden model catalogs.
  3. `model_router`: Routes both prefixed (`aistudio/<model>`) and unprefixed (`gemini-3.8-flash`, `gemini-4-argon`) model requests.
  4. `scheduler`: Delegates to AIStudio2API's tier-aware (Paid / Free), restricted-account-aware, concurrency-aware, and cooldown-aware `AccountPool`.
  5. `executor`: Synchronous & streaming generation, automatic tool-call continuation, local SentencePiece + upstream `CountTokens`, and multimodal media handling.
  6. `request_lifecycle_plugin`: Tracks request completion and upstream status codes.
  7. `quota_provider`: Reports account benefit tiers, available model counts, and cooldown recovery timers in the CPA dashboard with one-click reset.
  8. `command_line_plugin`: Adds `--aistudio2api-status` and `--aistudio2api-login` CLI flags.
  9. `management_api` + Embedded Web Console (`/v0/resource/plugins/aistudio2api/accounts`): Single-button service start/stop toggle, live Camoufox/Chrome login-isolation status badge, Cookie/StorageState account import, cooldown management, and live logs.
---

## Architecture

```mermaid
flowchart LR
    Client["Client (OpenAI / Responses / Claude / Gemini)"] --> CPA["CLIProxyAPI Host"]
    CPA -->|"C ABI v1 (pluginabi)"| Plugin["aistudio2api.{dylib,so,dll}"]
    subgraph Plugin["cpa-plugin-aistudio2api (In-Process)"]
        Router["Model Router & Scheduler"] --> Runtime["AIStudio2API Runtime Manager"]
        Runtime --> Pool["Account Pool & Cooldown Manager"]
        Runtime --> SM["In-Process SpiderMonkey VM (BotGuard WAA)"]
        UTLS["Firefox 159 uTLS / HTTP2 / HTTP3 Client"]
    end
    UTLS -->|"MakerSuite RPC (GenerateContent / CodeAssistantOffline)"| Google["Google AI Studio Upstream"]
```

---

## Installation

### Option 1: Install from CLIProxyAPI Plugin Store (Recommended)
Open the CLIProxyAPI Management Center (or EasyCLIProxyAPI desktop app), navigate to **Plugins -> Store**, search for **`AIStudio2API`** (`aistudio2api`), and click **Install**.

### Option 2: Download Prebuilt Binary from GitHub Releases
1. Download the archive for your platform from [Releases](https://github.com/jianli9158/cpa-plugin-aistudio2api/releases):
   - macOS Apple Silicon: `aistudio2api_1.5.0_darwin_arm64.zip`
   - macOS Intel: `aistudio2api_1.5.0_darwin_amd64.zip`
   - Linux x86_64 (glibc 2.28+): `aistudio2api_1.5.0_linux_amd64.zip`
   - Linux ARM64 (glibc 2.28+): `aistudio2api_1.5.0_linux_arm64.zip`
   - Windows x86_64: `aistudio2api_1.5.0_windows_amd64.zip`
   - Windows ARM64: `aistudio2api_1.5.0_windows_arm64.zip`
2. Extract the dynamic library (`aistudio2api.dylib` / `aistudio2api.so` / `aistudio2api.dll`) into CLIProxyAPI's plugin directory:
   ```text
   plugins/<goos>/<goarch>/aistudio2api.{dylib,so,dll}
   ```

> [!NOTE]
> **Linux Runtime Compatibility (`glibc 2.28+` starting in `v1.2.6`)**  
> Prebuilt `linux_amd64` and `linux_arm64` `.so` libraries are compiled via Zig targeting `glibc 2.28` with C++ runtime statically linked, supporting the official `eceasy/cli-proxy-api` Docker image (Debian 12 / glibc 2.36), Debian 10+, Ubuntu 20.04/22.04/24.04, and RHEL/AlmaLinux/Rocky 8+ out of the box via the Plugin Store.  
> Alpine (`musl`) containers are not supported because the host CLIProxyAPI binary loads plugins via glibc `dlopen`.

### Option 3: Build from Source
#### Prerequisites
- Go 1.27+ with `CGO_ENABLED=1`
- C/C++ compiler (macOS: Xcode Command Line Tools; Linux: GCC/Clang; Windows: MinGW-w64 / LLVM-MinGW)

#### Build Commands
```bash
git clone https://github.com/jianli9158/cpa-plugin-aistudio2api.git
cd cpa-plugin-aistudio2api

# Automatically downloads SpiderMonkey static library and builds into dist/plugins/<goos>/<goarch>/
make build

# Run unit tests and dlopen C ABI integration tests
make test
```

---

## Configuration (`config.yaml`)

Enable the plugin in CLIProxyAPI's `config.yaml`:

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    aistudio2api:
      enabled: true
      waa_backend: "spidermonkey"
      login_browser: "auto"
      camoufox_path: ""
      data_dir: "~/.aistudio2api"
      proxy: ""
      warm_workers: 2
      max_active_workers: 5
      per_account_concurrency: 2
      route_unprefixed_models: true
      sync_auth_files: true
      fake_stream: false
      model_aliases: ""
```

| Field | Type | Default | Description |
| :--- | :---: | :---: | :--- |
| `waa_backend` | `enum` | `"spidermonkey"` | BotGuard WAA runtime engine (in-process `"spidermonkey"` VM, no external browser needed) |
| `login_browser` | `enum` | `"auto"` | Isolated login browser policy: `auto` detects a locally installed Camoufox first for per-account fingerprint isolation (sharing `camoufox-fingerprint.json` with the SpiderMonkey runtime) and falls back to Chrome if Camoufox is missing or fails to launch; `camoufox` requires local Camoufox; `chrome` forces local Chrome (never downloads external browsers) |
| `camoufox_path` | `string` | `""` | Optional explicit path to a locally installed Camoufox executable, directory, or macOS `.app` bundle (auto-detected from standalone AIStudio2API desktop runtime, env vars, OS app dirs, Python/Playwright caches, and `PATH` when empty) |
| `data_dir` | `string` | `"~/.aistudio2api"` | Directory storing internal account state, WAA cache, and model catalogs (kept outside `~/.cli-proxy-api` so internal JSON files are not scanned as credentials) |
| `proxy` | `string` | `""` | Optional upstream proxy URL (`http://`, `https://`, `socks5://`) for Google AI Studio traffic |
| `warm_workers` | `int` | `2` | Number of pre-warmed WAA workers |
| `max_active_workers` | `int` | `5` | Maximum concurrent active WAA workers |
| `per_account_concurrency` | `int` | `2` | Maximum concurrent generation requests per Google account |
| `route_unprefixed_models` | `bool` | `true` | Route unprefixed AI Studio models (`gemini-3.8-flash`, `gemini-4-argon`, etc.) while honoring per-account and global `excluded_models` |
| `sync_auth_files` | `bool` | `true` | Automatically sync/remove 1-to-1 `aistudio2api-<email>.json` files in `~/.cli-proxy-api/` while preserving host-managed fields (`excluded_models`, `model_aliases`, `prefix`, `priority`, `weight`, etc.) |
| `fake_stream` | `bool` | `false` | Collect full response upstream via non-streaming RPC before streaming events to the client |
| `model_aliases` | `string` | `""` | Comma-separated model aliases in `alias:target` or `alias=target` format (e.g. `my-argon:gemini-4-argon,my-flash:gemini-3.8-flash-preview`) |
| `account_order` | `string` | `""` | Priority account order under `fill-first` routing strategy (comma- or space-separated account email IDs) |
| `max_account_switches` | `int` | `3` | Maximum additional accounts to try per request on quota/transient errors (`0` disables account switching) |
| `max_regenerations` | `int` | `3` | Maximum same-turn regenerations on abnormal finish (`MALFORMED_RESPONSE` / `MALFORMED_FUNCTION_CALL`), stream interruption, or trailing 5xx before any visible output (`0` disables retries) |
| `youtube_links_processing` | `enum` | `"default"` | Video processing mode for attachments converted from YouTube links: `default` matches official AI Studio defaults; `agentic` uses `AGENTIC` on models with `agentic_video` capability |
| `discover_hidden_models` | `bool` | `false` | Probe and include unreleased hidden models from the AI Studio frontend bundle |
| `model_accounts` | `string` | `""` | Comma-separated model-to-account bindings in `model:account1\|account2` format (e.g. `gemini-3.1-pro-preview:a@gmail.com\|b@gmail.com`) |
| `upstream_channels` | `[]string` | `["playground"]` | Enabled upstream channels (defaults to `["playground"]`; set to `["playground", "build"]` to also enable Build proxy channel) |
| `first_event_hedge` | `string` | `"auto"` | First-event timeout backup request hedging policy (`auto` adapts to recent latency, or duration like `"6s"`, `off` to disable) |
| `first_event_hedge_models` | `string` | `""` | Target models for first-event hedging (comma-separated; when empty, automatically applies to models with `output_continuation` capability) |
| `enable_assistant_models` | `bool` | `false` | Enable high-risk `-build` code-assistant models (disabled by default to protect accounts; test accounts only) |
| `allowed_mcp_hosts` | `string` | `""` | Administrator-controlled allowlist of trusted MCP server hosts/origins for host-side connections (comma-separated, e.g. `mcp.example.com,*.trusted.example.com`; empty disables host-side MCP connections by default; non-public IPs and unallowlisted redirects are always blocked) |
| `allowed_webhook_hosts` | `string` | `""` | Administrator-controlled allowlist of trusted hosts/origins for background interaction webhook delivery (comma-separated; empty disables webhook delivery by default; non-public IPs and redirects are always blocked) |
| `first_event_timeout` | `string` | `"off"` | Per-attempt timeout waiting for the first upstream event (`off` disables, or positive seconds like `"30"`; automatically switches account on timeout) |
| `reply_tool` | `bool` | `false` | For SillyTavern: deliver replies via internal `final` tool call to mitigate streaming truncation in long/roleplay chats |
| `user_message_rewrite` | `enum` | `"off"` | For SillyTavern: rewrite outgoing user Chinese text to Traditional (`"traditional"`) or Martian (`"martian"`) while instructing the model to reply in Simplified Chinese |
| `thinking_guard` | `bool` | `false` | For SillyTavern: guide reasoning to stay brief/abstract without repeating sensitive terms and cap thinking effort at `low` |
| `account_switch_interval` | `string` | `"off"` | Minimum interval before switching accounts within a request (`off` switches immediately, or positive integer seconds like `"3"`) |
| `max_quota_switches` | `string` | `"off"` | Maximum quota-exhaustion account switches per request (`off` unlimited, `0` disables quota switching, or positive integer) |
| `hide_models` | `string` | `""` | Comma-separated catalog model IDs hidden from `/v1/models` and rejected with 404 |
| `generate_content_accounts` | `string` | `""` | Comma-separated account IDs that keep using `GenerateContent` for models migrated by Google to the Interactions task API |
| `build_chat_protocol` | `enum` | `"auto"` | Upstream protocol for `-build` code-assistant chat models: `auto` (follow account page flag), `agency` (new multi-turn tool-calling streaming protocol), or `legacy` |
| `build_chat_accounts` | `string` | `""` | Comma-separated account IDs dedicated to `-build` chat models (empty shares all accounts with standard models) |
| `model_groups` | `string` | `""` | Comma-separated model groups (`group:model1\|model2`; exhausts members in order on the same account before switching accounts, reporting the actual member model) |
| `max_high_demand_switches` | `string` | `"shared"` | Account switch limit on upstream 503 high-demand errors (`shared` shares `max_account_switches`, `0` disables switching, or positive integer) |
| `output_continuation_step` | `int` | `32768` | Per-round output token budget for automatic long-output continuation (`1`–`1048576`, default `32768`) |
| `file_sharing` | `bool` | `false` | Allow setting Drive uploads and generated videos to "anyone with the link can view" (disabled by default) |
| `file_sharing_uploads` | `bool` | `true` | When `file_sharing` is enabled, default to sharing uploaded files when the request omits `share` |
| `file_sharing_videos` | `bool` | `true` | When `file_sharing` is enabled, default to sharing generated videos when the request omits `share` |

---

## Excluded Models & Model Aliases

### 1. Excluded Models (`excluded-models`)
The plugin uses `ExecutorModelScopeOAuth` so published models are strictly bound to enabled account credentials and respect both per-credential and global exclusions:
- **Option A (Per-Credential GUI)**: In EasyCLIProxyAPI **Credentials**, edit an `aistudio2api` credential and add model names or wildcards (e.g. `gemini-2.5-flash*`, `*tts*`) under **Excluded Models**.
- **Option B (Global `config.yaml`)**:
  ```yaml
  oauth:
    excluded-models:
      aistudio2api:
        - "gemini-2.5-flash-preview-tts"
        - "imagen-*"
  ```

### 2. Model Aliases (`model_aliases` / `model-alias`)
> **Note**: EasyCLIProxyAPI's **Advanced Features -> Model Aliases** UI currently hardcodes its OAuth channel selector to 9 built-in channels on the client side and does not list third-party plugin catalogs directly. You can configure `aistudio2api` model aliases using any of the **3 methods** below—configured aliases are registered in `/v1/models` and appear in EasyCLIProxyAPI's **Agent Configuration** model selector:

- **Option A (Recommended: Plugin `model_aliases` setting)**:  
  Set `model_aliases` in **Plugins -> AIStudio2API -> Settings** (or under `plugins.configs.aistudio2api.model_aliases` in `config.yaml`) using comma-separated `alias:target` (or `alias=target`) pairs:
  ```yaml
  plugins:
    configs:
      aistudio2api:
        model_aliases: "my-argon:gemini-4-argon,my-flash:gemini-3.8-flash-preview"
  ```
- **Option B (Global `oauth.model-alias` in `config.yaml`)**:
  ```yaml
  oauth:
    model-alias:
      aistudio2api:
        - name: "gemini-4-argon"
          alias: "my-argon"
          fork: true
  ```
- **Option C (Per-Credential JSON `~/.cli-proxy-api/aistudio2api-<email>.json`)**:
  ```json
  "model_aliases": {
    "my-argon": "gemini-4-argon"
  }
  ```
---

## Account Login & Import Guide

When CLIProxyAPI starts, the plugin **automatically starts and pre-warms** in the background. You can add Google AI Studio accounts in three ways:

### Method 1: Click "Start Login" Directly in ECPA / CPA Dashboard (Easiest)
1. In EasyCLIProxyAPI (or the CLIProxyAPI Management Center), go to the **OAuth Login** or **Plugins** page, find **`AIStudio2API`**, and click **"Start Login"**.
2. With the default `login_browser: "auto"` policy, the plugin performs read-only detection for a locally installed **Camoufox** (`camoufox_path` -> `CAMOUFOX_PATH` -> plugin data dir -> standalone AIStudio2API desktop `runtime/camoufox` -> OS app dirs -> Python/Playwright caches -> `PATH`):
   - **Camoufox detected**: launches a per-account fingerprint-isolated Camoufox window (`camoufox-fingerprint.json` + egress-matched locale/timezone + ephemeral `flock` profile) sharing the exact same persisted fingerprint with the in-process SpiderMonkey WAA runtime, and auto-approves Google Drive consent.
   - **Camoufox absent (or launch fails)**: automatically falls back to an **isolated local Chrome / Edge / Brave window** (ephemeral `--user-data-dir`, never reading existing browser profiles or OS keychains).
   - Strictly Plugin Store compliant: **never downloads external binaries or modifies external Camoufox bundles**.
3. Sign in to your Google account and reach AI Studio; the plugin automatically captures the isolated session's credentials, closes the window, cleans up the temporary directory, and completes the login in ECPA.

### Method 2: Login or Relogin from the Embedded Plugin Console
Open the embedded plugin console (`http://127.0.0.1:8317/v0/resource/plugins/aistudio2api/accounts`, or click **Plugins -> AI Studio (WAA)** in the sidebar):
- The top badge displays the active login isolation engine in real time (e.g. `Login isolation: Camoufox 159.0-beta.44-stealth.2` or `Login fallback: Chrome`);
- Click the isolated login button (or run `cli-proxy-api --aistudio2api-login`) to sign in via an isolated browser window;
- Click **Isolated Relogin** on any existing account row to refresh credentials while reusing its persisted `camoufox-fingerprint.json`, proxy, locale/timezone, and existing login session (Cookie / localStorage);
- When an account hits Google's `verify-account` challenge, click **Verify (Same Fingerprint)** (v8 route `/v8/management/plugin-routes/aistudio2api/aistudio2api/accounts/verify`) to launch the isolated browser with that account's exact persisted fingerprint, proxy, and pre-injected Cookie/localStorage straight on the verification page, automatically syncing rotated cookies and restoring readiness once verified.

### Method 3: Cookie / StorageState Import (For Headless / Remote Servers)
Paste a browser request Cookie header (containing `SAPISID` and `__Secure-1PSID`), a Cookie-Editor JSON array, or a Playwright `storage-state.json` document in the plugin console and click **Import Cookie / StorageState Account**.

---

## API Request Examples

```bash
# Playground channel model (gemini-3.8-flash)
curl http://127.0.0.1:8317/v1/chat/completions \
  -H "Authorization: Bearer YOUR_CPA_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gemini-3.8-flash",
    "messages": [{"role": "user", "content": "Hello!"}],
    "stream": true
  }'

# Extra-high thinking level model (gemini-4-argon-xhigh)
curl http://127.0.0.1:8317/v1/chat/completions \
  -H "Authorization: Bearer YOUR_CPA_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gemini-4-argon-xhigh",
    "messages": [{"role": "user", "content": "Hello!"}],
    "stream": true
  }'
```

---

## License

Released under the **[MIT License](./LICENSE)**:
- Original project copyright: **[Mag1cFall/AIStudio2API](https://github.com/Mag1cFall/AIStudio2API)** (`Copyright (c) 2026 Mag1cFall`).
- CLIProxyAPI native plugin port copyright: `Copyright (c) 2026 jianli9158`.
