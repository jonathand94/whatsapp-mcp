# Troubleshooting

Known operational pain points and how to recover. Each entry: symptom → cause → fix.

## QR pairing fails / "Couldn't link device"

**Symptom.** The terminal QR appears, you scan it from WhatsApp on your phone, and the bridge either hangs or prints a `pair: timeout` error.

**Cause.** Three usual suspects:
1. Phone-side WhatsApp version is older than the multidevice rollout.
2. Phone is on cellular while the bridge is on Wi-Fi (rare but observed).
3. The bridge already has a session and is trying to pair again instead of resuming.

**Fix.**
- Update WhatsApp on your phone to the latest version.
- Put your phone on the same network as the bridge for the pairing step (you can switch back after).
- If you previously paired this device, delete the `store/` directory before re-running the bridge. `store/` contains the persistent multidevice session; pairing skips when one already exists.
- The QR refreshes in place every ~20 s and the bridge auto-requests a fresh batch when one expires — always scan the code currently on screen. (`pair: timeout` no longer kills the process.)
- **Windows: QR renders as garbage characters.** Legacy consoles mis-render the compact half-block glyphs under OEM codepages; the bridge already falls back to ANSI block rendering outside Windows Terminal. If it still looks wrong, use [Windows Terminal](https://aka.ms/terminal) — or skip the QR entirely: `.\bin\whatsapp-bridge.exe --pair-phone +15551234567` prints a typed code (phone side: WhatsApp › Linked Devices › Link a Device › "Link with phone number instead").

## Why is the bridge disconnected? (`last_disconnect_reason`)

`/api/status`, `/healthcheck` and the `healthcheck` tool say why the WhatsApp connection last dropped (`last_disconnect_reason`) and when (`last_disconnect_at`, unix seconds), and keep saying it after the connection is back. The log has the same line, `whatsmeow: disconnected — <reason>`. The reason starts with its kind, and the watchdog (`WATCHDOG:` lines) acts on it:

| Kind | What happened | What the bridge does | What to do |
|---|---|---|---|
| `socket_closed`, `connect_error`, `stream_error`, `session_lost` | The network, or WhatsApp ending the connection for a reason that should pass. | Retries every 5 minutes, then every 30. After 30 minutes each attempt opens a fresh socket. After 4 hours the bridge exits for its supervisor to start a fresh one, at most once every 4 hours, when `WHATSAPP_WATCHDOG_RESTART=true`: the units `scripts/install-bridge-autostart.sh` writes set it; set it for your own supervisor only if it starts the bridge again after an error exit. | Usually nothing. If it lasts, check the machine's network. |
| `client_outdated` | WhatsApp refused the client's version (405). | Looks for a later version and retries on the same schedule. Never opens a fresh socket for it or restarts. | See the next section. |
| `connect_failure`, `other` | WhatsApp refused the connection for a reason whatsmeow does not know, or ended it in a way whatsmeow does not retry. | Retries on the same schedule. Never opens a fresh socket for it or restarts: neither changes WhatsApp's answer. | Read the reason's detail in the log. If it lasts, upgrade whatsmeow. |
| `temporary_ban` | WhatsApp suspended the account for a while. | No attempt until the ban is over (plus 5 minutes), and none at all when WhatsApp gave no end. | Wait it out. Retrying during a ban can extend it. |
| `stream_replaced` | Another client opened this same session. | Nothing: two clients taking a session from each other is what gets it closed. | Stop the other one (see "StreamReplaced" below), then restart the bridge. |
| `logged_out` | WhatsApp revoked the session. | Re-enters pairing. | Pair again. |

An attempt that brought no connection says so within a minute: `WATCHDOG: attempt N brought no connection within 1m0s; last reason: …`.

## `Client outdated (405)`: the bridge stays disconnected

**Symptom.** The log repeats `Client outdated (405) connect failure (client version: 2.3000.…)`, `/api/status` says `connected: false` with `auth_state: "paired"`, and the watchdog's reconnect attempts change nothing.

**Cause.** WhatsApp refuses the WhatsApp Web version the client announces. That version is compiled into the pinned whatsmeow, and WhatsApp retires old ones after a few months. Before the fix below, restarting did not help: the bridge announced the same compiled number again. The session is fine: re-pairing is never the fix.

**Fix.** The bridge reads the current version from web.whatsapp.com before connecting and after a 405 (at most once an hour) and switches to it by itself. The `WA version:` lines in the log say what happened:
- `now announcing 2.3000.X instead of 2.3000.Y`: it switched and reconnected. Nothing to do.
- `could not read the current version from web.whatsapp.com`: no network yet, or the page changed. It reads the page again at the next 405 that comes ten minutes or more later.
- `WhatsApp refused 2.3000.X, the newest version web.whatsapp.com serves`: a newer number cannot fix it; WhatsApp wants more from the client than the number. Upgrade whatsmeow: pin a newer commit in `whatsapp-bridge/go.mod`, review the upstream diff (SECURITY.md, decision 6) and rebuild.

## "StreamReplaced" disconnect / bridge logs out

**Symptom.** The bridge was running fine, then suddenly logs `StreamReplaced` and stops receiving messages.

**Cause.** WhatsApp's multidevice protocol allows only one active session per linked-device slot. If the same slot is opened from another machine (or the WhatsApp Web browser tab), the older one gets evicted with `StreamReplaced`.

**Fix.**
- Make sure you're not running the bridge in two places simultaneously.
- Close any WhatsApp Web browser tabs that were paired to the same device slot.
- Restart the bridge. It will re-attach to the same session if `store/` is intact — no re-pair needed.

## Contact's recent messages look "silent" / search returns no history

**Symptom.** A contact you've definitely been messaging shows no recent messages, or `search_contacts` returns the contact but `list_messages` for that JID is empty.

**Cause.** WhatsApp's privacy rollout migrated most direct chats to LID-form JIDs (`<opaque>@lid`) while legacy threads stayed on `<phone>@s.whatsapp.net`. The bridge stored both forms as separate rows. Recent traffic for the same human can land under either.

**Fix.** This is handled automatically as of migration `003_jid_aliases.sql`:
- `search_contacts` returns both JID rows for a matched human, each listing the other in an `aliases` field.
- `list_messages` resolves the requested JID through `jid_aliases` and queries history under all known aliases, returning a `merged_jids` field when more than one form contributed.

If history still looks split, run `/healthcheck` and inspect the `alias_coverage` block. A non-zero `suspicious_lid_phones` count means at least one LID contact still has a stale phone column; restart the bridge to trigger `BackfillJIDAliases` which heals it.

## Voice notes have no transcript

**Symptom.** A voice note arrives, `list_messages` shows the message but the `voice_note_transcript` field is empty.

**Cause.** One of:
0. Transcription is simply off — `WHATSAPP_WHISPER_BACKEND` defaults to `off` so fresh installs boot with zero downloads. Set it to `local-cpp` (plus a model) or `openai-api` (plus a key) to enable. Media keys are persisted either way, so recent voice notes backfill automatically once you enable a backend.
1. `whisper.cpp` model missing (`models/ggml-large-v3.bin` not downloaded).
2. FFmpeg not in `PATH` (whisper needs it to decode WhatsApp's `.ogg` Opus encoding).
3. The bridge ran out of disk space and aborted the transcription.
4. `WHATSAPP_WHISPER_BACKEND=openai-api` set but `WHATSAPP_WHISPER_API_KEY` missing.

**Fix.**
- `bash scripts/check_prerequisites.sh` runs all the checks (Go, Python, FFmpeg, SQLCipher, uv, whisper.cpp). Windows: `powershell -ExecutionPolicy ByPass -File scripts\check_prerequisites.ps1`. It will tell you exactly which one is missing.
- For the Whisper model: download manually from the [whisper.cpp model repo](https://huggingface.co/ggerganov/whisper.cpp/tree/main) into `models/`. Default expected file is `models/ggml-large-v3.bin`.
- For FFmpeg on macOS: `brew install ffmpeg`. On Linux: `sudo apt-get install ffmpeg`.

## Voice notes silently fail under launchd / systemd / supervisord / cron / Docker

**Symptom.** Bridge starts cleanly. Interactive `bash` invocations transcribe voice notes fine. When the same bridge runs under launchd / systemd / supervisord / cron / Docker, every voice note logs `ffmpeg convert failed for <id>: ffmpeg: exec: "ffmpeg": executable file not found in $PATH` and the message ships with no transcript.

**Cause.** Non-interactive runners inherit a stripped `PATH` (launchd's default is `/usr/bin:/bin:/usr/sbin:/sbin`) that excludes `/opt/homebrew/bin` and `/usr/local/bin`. Go's `exec.Command("ffmpeg", ...)` resolves the binary via `$PATH` so the bare-name lookup fails even when Homebrew has ffmpeg installed at `/opt/homebrew/bin/ffmpeg`. `whisper-cli` resolution is unaffected because it accepts an absolute-path override via `WHATSAPP_WHISPER_BIN_PATH`; the same gap previously existed for ffmpeg.

**Fix.** Choose one:
- **Absolute path (recommended for non-interactive runners).** Set `WHATSAPP_FFMPEG_BIN_PATH` in the service environment to the absolute path. On Apple Silicon Homebrew: `WHATSAPP_FFMPEG_BIN_PATH=/opt/homebrew/bin/ffmpeg`. On Intel Homebrew: `WHATSAPP_FFMPEG_BIN_PATH=/usr/local/bin/ffmpeg`. On Linux: `WHATSAPP_FFMPEG_BIN_PATH=/usr/bin/ffmpeg` (output of `command -v ffmpeg`).
- **Extend PATH in the wrapper.** For a bash launchd runner script, export the full PATH before `exec` the bridge: `export PATH="/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"`.
- **Windows equivalent.** Task Scheduler tasks ("Run whether user is logged on or not") and services get the same stripped-environment behavior — set `WHATSAPP_FFMPEG_BIN_PATH` to the absolute `ffmpeg.exe` path there too.

The bridge now validates ffmpeg reachability at startup (`validateLocalCpp`), so a missing ffmpeg fails the bridge fast with a clear error instead of failing silently per voice-note job.

## SQLCipher key lost — DB unreadable

**Symptom.** Bridge fails to start with `ping db (wrong key?)` after a secret-store reset, OS reinstall, or user-folder migration.

**Cause.** The SQLite database is encrypted at rest with a key stored in the platform secret store: macOS Keychain (`service=whatsapp-mcp`, `account=default`), Windows Credential Manager (target `whatsapp-mcp:default`), or Linux libsecret. If that entry is lost, the database is unrecoverable.

**Fix.**
- The encrypted database is unrecoverable without the key. This is by design — the threat model assumes a stolen DB file should be unreadable without the live secret-store entry.
- Recovery: rename `store/messages.db` (or delete it), re-pair from scratch via QR, and let WhatsApp backfill history. The bridge captures `history_sync` events for ~6 months of recent traffic on a freshly-paired device.
- Prevention (macOS): back up the Keychain item via `Keychain Access.app` → search "whatsapp-mcp" → File → Export Items; stash the export on an encrypted USB drive or in an encrypted backup.
- Prevention (any OS): set `WHATSAPP_DB_KEY` explicitly (`openssl rand -hex 32`) and keep that value in the secure store you already trust — the bridge then never touches the platform secret store.

## Bridge exits immediately on Windows: "keychain storage not yet implemented"

**Symptom.** On versions before v0.2.0, the bridge exits at startup on Windows with `DB key: keychain storage not yet implemented for windows; set WHATSAPP_DB_KEY directly`.

**Cause.** Windows Credential Manager support didn't exist yet — and the `WHATSAPP_DB_KEY` fallback named in that error message was documented but never wired, so there was no working path at all.

**Fix.** Upgrade to v0.2.0+: the key now provisions natively in Windows Credential Manager (no extra install), and the `WHATSAPP_DB_KEY` override (64 hex chars) genuinely works on every OS.

## macOS Keychain permission prompt loops on every bridge start

**Symptom.** Every time the bridge starts, macOS pops up a "do you want to allow Claude to access the Keychain?" prompt.

**Cause.** Claude.app's TCC grant for the Keychain item is per-application-binary and per-Keychain-item. If the binary changes (Claude.app updated, MCP server moved), the grant resets.

**Fix.**
- In the Keychain Access prompt, click "Always Allow" rather than "Allow" — that persists the grant for that binary.
- If prompts persist on every launch, the Keychain Access.app entry for `whatsapp-mcp` may have an "Access Control" tab with the wrong binary listed; correct it to point at the current Claude.app or current Python binary.

## `uv sync` fails on the Python MCP server

**Symptom.** `cd whatsapp-mcp-server && uv sync` fails with:
> distutils.errors.DistutilsOptionError: Cannot access '../README.md' (or anything outside the package root)

**Cause.** `pyproject.toml` references `readme = "../README.md"` and `license = { file = "../LICENSE" }`. Setuptools 77+ refuses to read files outside the package root at build time. The published wheel is built by an external pipeline (`⚙️ Meta/scripts/publish-mcps.py`) that stages the files first, so PyPI works — but a contributor running `uv sync` locally hits this.

**Fix (for contributors).** Install dependencies directly instead of building the package:
```bash
cd whatsapp-mcp-server
python -m pip install \
    'fastmcp>=3.2.4' 'httpx>=0.27.0' \
    'python-frontmatter>=1.1.0' 'unidecode>=1.3.8' \
    'pytest>=8.0' 'pytest-asyncio>=0.23'
pytest tests/
```

A proper fix lives at the build-pipeline level (staging README + LICENSE into the package dir, or using `dynamic = ["readme"]` with a different build backend). Tracked but not yet shipped.

## Bridge `/healthcheck` returns 502 / connection refused

**Symptom.** The Python MCP server logs `bridge healthcheck failed: ConnectError` on startup and tools error at call time.

**Cause.** The Go bridge isn't running, or it's bound to a different host/port than the Python layer expects.

**Fix.**
- Check the bridge is running: `ps aux | grep whatsapp-bridge`. If not, start it (`cd whatsapp-bridge && go run .` or run the prebuilt binary).
- Check the bridge port matches what the Python layer expects. Defaults are `127.0.0.1:8080` on both sides. Override via `WHATSAPP_BRIDGE_PORT` if you need a different port (both sides must agree).
- Tail `bridge-stdout.log` for startup errors (DB key, migrations, network).

## Audit log getting large

**Symptom.** `audit.log` is hundreds of MB and growing.

**Cause.** Every tool call writes a JSON line to `audit.log` with no built-in rotation in the Python layer (the SECURITY.md threat model assumes a daily-rotate at the OS layer via `logrotate` or similar).

**Fix.**
- macOS: install `logrotate` via Homebrew and add a config under `/usr/local/etc/logrotate.d/` for the audit log.
- Or set up a launchd plist that gzips + rotates `audit.log` daily.
- Or just `rm audit.log` periodically — it's append-only, so removing it is safe between bridge starts (the bridge re-creates it on next write).

The 30-day retention promise in `SECURITY.md` is a target, not yet automated. Track via the file's last-modified date and size.
