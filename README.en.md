[简体中文](README.md) | English

# TTS Kernel

> **Tread The Sky** — a multi-protocol download kernel written in Go
> (single binary; sidecar / NDJSON over stdio / MCP stdio / aria2 JSON-RPC compatible layer).
> Current version: **v0.6.2** (pairs with plugin 0.6.2+). Powers the
> [dsh-chunk-download](https://github.com/CXk253-chenxing/dsh-chunk-download) plugin, and can also be used as a
> standalone CLI or by other ecosystems.

> **Docs**: [Building & handover](docs/BUILDING.md) · [Release page](docs/RELEASE_PAGE.md) · [MCP](docs/mcp.md) · [aria2 RPC](docs/aria2-rpc.md) · [NDJSON protocol](docs/ndjson-protocol.md) · [Plugin repo](https://github.com/CXk253-chenxing/dsh-chunk-download)

> **Rename notice**: the project was renamed from `dsh-dl-kernel` to **TTS Kernel** (repository `tts-kernel`,
> executable `tts-kernel`, release assets `tts-kernel-*`). New releases from v0.6.0 use only `tts-kernel-*`;
> historical releases (v0.5.5 and earlier) keep the legacy `dsh-dl-*` aliases. The Rust helper is still named
> `dsh-dl-rs`; it is a separate tool, not the kernel binary.

## Features

- **Protocols**: HTTP/HTTPS (auto HTTP/1.1 vs HTTP/2 by a small-sample speed test; optional **HTTP/3 (QUIC)** via `httpMode: "h3"` / `--http3`, preferred on weak networks with automatic h1/h2 fallback), FTP/FTPS/FTPES (directory trees, recursive), SFTP, Metalink (`.meta4`), HLS (VOD + live, AES-128 streamed decrypt, quality cap, subtitle tracks), DASH (SegmentTemplate/List/Base, `$Time$`, parallel A/V tracks, size-based pure-Go/Rust streaming mux with ffmpeg fallback, subtitle tracks), BitTorrent (`.torrent`/magnet, file selection, seeding, tracker subscriptions, peer/piece stats), ED2K (server.met + KAD).
- **Ranges + resume**: 16 connections by default (1–64), work stealing, resume across restarts, optional per-segment SHA-256 verification (`verifyResume`); FTP multi-connection ranges (single-connection fallback when REST is unavailable).
- **Mirrors**: latency-sorted mirrors with failover, `stripeMirrors` (Range segments striped across multiple mirrors; failed/slow sources demoted; in stripe mode mirrors with a different ETag are dropped), `autoMirror` prefixes, `githubMirror`/`githubMirrorAuto`, Metalink fallback.
- **Rate limits & queue**: per-task and global (HTTP family / HLS / DASH / BT), adjustable at runtime; batches up to 50 URLs; priority; timeout/retry/cleanup.
- **TLS/auth**: `tlsCAFile` (custom CA PEM replacing system roots), `tlsClientCert`/`tlsClientKey` (mTLS), `tlsInsecureSkipVerify` (explicitly skip verification; dangerous, default false); `netrc`/`netrcFile` (Basic Auth from `~/.netrc` or a custom netrc when the request has no Authorization header); `digestAuth` (on 401 + `WWW-Authenticate: Digest`, compute Digest Authorization per RFC 2617/7616 and retry once; MD5/MD5-sess/SHA-256/SHA-256-sess and qop=auth; credentials from URL userinfo or netrc; GET/HEAD only); `ntlmAuth` (complete NTLMv2 handshake when the server requests NTLM/Negotiate; credentials from URL userinfo or netrc; NTLMv2 only). HSTS/OCSP are not implemented yet.
- **Proxies**: HTTP/HTTPS and **SOCKS5/SOCKS5H** (username/password auth; `socks5h` resolves DNS at the proxy). With a proxy configured, HTTP/3 falls back to h1/h2; the proxy target follows the same SSRF policy as the HTTP proxy.
- **Cookies / login state**: `cookies` (Netscape/curl format file, loaded into a **per-task** cookie jar at start) and `saveCookies` (atomically write back cookies seen during the task, 0600). Redirects/sub-requests follow cookie-domain rules; nothing leaks cross-host. Browser-cookie import belongs to the plugin/host; the kernel never reads browser databases.
- **Compression**: non-Range text/manifest/small-file requests negotiate and decompress `gzip`/`br`/`zstd` (multi-layer encodings decoded in list order); Range segments still use identity; single-stream downloads auto-decompress even when the server ignores negotiation (total size is post-decompression).
- **Resolver**: `resolver: auto|ytdlp|js|command|none`; video pages, playlists (`playlist`), netdisk shares (`netdisk`), FTP directory trees, same-host HTTP recursion; JS scripts run in the built-in **goja** sandbox by default (no external Node.js needed), with `jsRuntime: auto|goja|node`.
- **Post-processing**: `autoExtract` (zip/7z/rar/tar*, Zip-Slip/symlink/size guarded), `extractDir`/`extractDelete`, `category`/`autoClassify`, `postScript` (file path as argv[1] + `TTS_*` env vars, no shell), `webhooks`.
- **BT management**: `trackers[]`, `trackerSubscriptions[]`, `autoSeed`, `seedOnly`, `seedName`, `btUpload`; `BTTaskInfo` and NDJSON `btstats` op (`detail=true` adds peer/piece details).
- **Runtime switches**: `tts-kernel config` and MCP `config` support `get/set/unset/toggle/reset`, persisted to `stateDir/settings.json`.
- **Security**: SSRF guard (**off by default**; enable with `blockPrivateNetwork` / `--block-private` to block private/loopback/link-local/cloud-metadata targets, then `allowPrivateNetwork` / `--allow-private` opts back in; covers HTTP redirects, HLS/DASH segments, Metalink mirrors, FTP/FTPS/SFTP targets and Webhook callbacks + redirects), HTML/share-page rejection, filename/path sanitizing, fail-closed allow-lists checked on **real paths** (resolving symlinks of the target dir and all existing parents), symlink rejection, extraction safety, cross-host sensitive-header stripping, aria2 RPC hardening (non-loopback listeners require a secret; the Host header is no longer used for access control). With a proxy the final target is resolved by the proxy, so local SSRF checks cannot guarantee what the proxy resolves; only use trusted proxies in strict mode.
- **Entry points**: CLI, NDJSON `serve`, MCP stdio, aria2 JSON-RPC compatible layer; MCP/NDJSON can start/stop aria2 endpoints on demand.

## HTTP/3 (QUIC; on main, next release)

- **Opt-in**: `httpMode: "h3"` (CLI `--http3`, plugin/NDJSON/MCP `httpMode`, `tts-kernel config set httpMode h3`). `auto` still only compares H1/H2 and never switches to QUIC by default.
- **Conditions**: HTTPS only, no proxy configured, server must support HTTP/3; otherwise it falls back to HTTP/1.1 (or HTTP/2 when `http2: true`).
- **Multi-connection**: in h3 mode the kernel opens `min(4, connections)` QUIC connections per host by default (independent cwnd/loss recovery/connection flow-control windows; shared UDP socket and host failure cache). `h3Connections: 1` disables pooling, `2..16` sets it explicitly. Pooling isolates loss on weak networks at the cost of extra handshakes and server-side connection count.
- **Tuning off by default**: `h3CongestionControl` (`newreno`/`prague`; quic-go has no BBR), `h3MaxStreamWindow`, `h3MaxConnWindow`; leaving them unset means NewReno + quic-go defaults (6MiB/15MiB). Download throughput is mainly governed by the server/CDN congestion control.
- **Weak-network tolerance**: after a host fails over QUIC, h3 is skipped for that host for 5 minutes and requests go straight to TCP, instead of waiting for a handshake timeout on every segment. `appliedHttpMode` / `probe.httpProto` record the protocol actually used (`h3`/`h2`/`h1`).
- **Security**: same SSRF policy as H1/H2 (per-request check + dial only validated IPs, preventing DNS rebinding); h3 is disabled when a proxy is configured (never bypasses the proxy); TLS 1.3 with system roots and default verification.
- See [docs/HTTP3.md](docs/HTTP3.md) (Chinese).

## New in v0.6.2

- **HTTP/3 (QUIC)**: `httpMode: "h3"` / `--http3`; multi-connection QUIC pool per host (default `min(4, connections)`, `h3Connections` 1–16), optional congestion-control/window tuning (off by default); automatic fallback to h1/h2 on QUIC failure with 5-minute per-host failure cache; HTTPS-only and disabled with proxies; `appliedHttpMode`/`probe.httpProto` shows the protocol actually used. See [docs/HTTP3.md](docs/HTTP3.md).
- **Proxy / login state / compression**: SOCKS5/SOCKS5H in `proxy` (with auth); `cookies`/`saveCookies` (Netscape file, per-task private jar, atomic 0600 write-back); automatic `gzip`/`br`/`zstd` negotiation for non-Range requests (multi-layer decoded in list order).
- **TLS / auth**: `tlsCAFile`, `tlsClientCert`/`tlsClientKey` (mTLS), `tlsInsecureSkipVerify`, `netrc`/`netrcFile`; `digestAuth` (401 Digest challenge retry, MD5/MD5-sess/SHA-256/SHA-256-sess, qop=auth); `ntlmAuth` (NTLMv2 handshake via go-ntlmssp, NTLMv2 only).
- **Mirrors / media**: `stripeMirrors` (round-robin Range striping with EWMA throughput/failure demotion and ETag mismatch rejection); `subtitles` (HLS/DASH subtitle tracks → `<name>.<lang>.vtt`); `audioLang` (DASH audio language); HLS/DASH assembly now preallocates output and writes segments concurrently with pwrite (completion still tracked per segment, never by file size).
- **Remote control / sessions**: aria2 `saveSession`/`--save-session`/`--input-file` (input-file round-trip); aria2 WebSocket `ws://…/jsonrpc`; aria2 XML-RPC `POST /rpc` (string/i4/int/boolean/double/base64/array/struct, `<fault>`); MCP HTTP/SSE (`mcp --http`, `/sse` + `/messages` + `/health`, loopback only); MCP `extensions` tool (list/install/uninstall/test/validate, persisted to `<stateDir>/extensions.json`, loaded at startup).
- **Scheduling**: `startAt` delayed start; `scheduleWindows` time-window plan (local-time `[{start,end,days,rate,pause}]`; rate-limit or pause inside windows and restore the base global rate outside; overnight windows use the start day; manual pause/cancel wins); wired through `serve --schedule-windows`, MCP `config`, and plugin config.
- **Fixes**: FTP multi-connection resume now validates missing/truncated `.part` (preallocation means file size cannot indicate completion; prevents sparse corrupt files after segments are skipped); NDJSON `optionsAllowedFields` now includes `digestAuth`/`ntlmAuth` with a reflection drift test; XML-RPC `addUri` test now waits for completion (fixes TempDir cleanup flake).
- Compatibility: NDJSON `api` remains 2 and `minPlugin` remains `0.6.0`; plugin 0.6.2 pins `v0.6.2`. Full notes in [docs/RELEASE_PAGE.md](docs/RELEASE_PAGE.md).

## New in v0.6.1 (historical)

- **Probing & timing**: the H1/H2 auto speed test runs only for HTTPS files >= 32MiB with a cold cache; per-host results are cached for 30 minutes (max 256 entries) and reused by small files, which skip probing; http->https 302 large files probe the final redirected URL; the auto choice is written only to `appliedHttpMode` and never persisted into `httpMode`; when both probes fail the run skips the choice instead of freezing the H1 fallback; timing is split into `probeMs` (HTTP probe/speed test) and `downloadMs` (pure transfer phase timed directly by the kernel), both reset on every run and zeroed for non-HTTP protocols.
- **Security**: the subdirectory built from `relDir` is checked against the real-path allow-list and symlink-chain check before `add` and before any FTP write (closing the `--allow-dir` bypass); FTP directory-tree and HTTP recursive resolvers inherit the engine-level SSRF settings; `RunPostProcess` honours the task's `blockPrivateNetwork`; the Webhook transport clones `DefaultTransport` (keeping environment proxies) and closes idle connections afterwards, with `allowLoopback` only when `allowPrivate` is set; a loopback aria2 RPC listener without a secret rejects non-loopback `Host` and `Sec-Fetch-Site: cross-site` (DNS-rebinding defence), and once a secret is configured authentication depends only on the token; `setdir` validates the allow-list before creating directories and an empty `dir` reset is validated too; `RealPath` fails closed on non-`NotExist` errors such as `ELOOP`.
- **Fixes**: the `h2Prefs` cache is strictly capped at 256 entries (evicts the oldest after expiry cleanup); `Task.ProbeMs` / `Task.DownloadMs` / `Task.AppliedHTTPMode` are returned in task snapshots; see the [release page](docs/RELEASE_PAGE.md) for details.
- Capabilities introduced in v0.6.0 — MCP stdio, aria2 RPC on demand, Resolver (with goja sandbox), post-processing, DASH/HLS streaming, BT management and `config` runtime switches — are unchanged and remain compatible with 0.6.0 plugins.

## Interfaces and commands

```bash
tts-kernel fetch <url> [options]       # download a direct URL
tts-kernel serve [options]             # NDJSON over stdio (used by the plugin; rpc-start on demand)
tts-kernel mcp [options]               # MCP stdio (independent; --http 127.0.0.1:8090 serves HTTP/SSE; rpc tool can start/stop aria2 RPC)
tts-kernel rpc [options]               # aria2 JSON-RPC compatible layer (HTTP /jsonrpc; standalone process)
tts-kernel detect <url> [--http-mode auto|h1|h2|h3]  # protocol probe (JSON: protocol/size/Range/ETag/filename/httpProto)
tts-kernel resolve <url> [options]     # resolve only (yt-dlp / JS / command / FTP tree / HTTP recursion)
tts-kernel protocols                   # list protocol support
tts-kernel extensions                  # list registered extensions (--extension loads manifests)
tts-kernel config [--state DIR] <get|set|unset|toggle|reset> [key] [value]
tts-kernel dir [dir]                   # show/set the default download directory (Android default: /storage/emulated/0/Download)
tts-kernel version
```

- **NDJSON `serve` ops**: `add`, `list`, `pause`, `resume`, `cancel`, `retry`, `remove`, `limit`, `resolve`, `getdir`, `setdir`, `version`, `btstats`, `extensions`, `register`, `unregister`, `rpc-start`, `rpc-status`, `rpc-stop`, `shutdown`; events `progress`/`state`/`added`/`ok`/`error`/`resolved`/`version`/`rpc`; receipts echo `rid` when provided.
- **MCP tools**: `download`, `status`, `wait`, `control`, `probe`, `resolve`, `bt`, `verify`, `extensions` (list/install/uninstall/test/validate; installs persist to `<stateDir>/extensions.json`), `protocols`, `config`, `rpc`; aliases `chunk_download*`, `list`, `settings`, `aria2`.
- **aria2 JSON-RPC**: supports HTTP, **WebSocket** (`ws://.../jsonrpc`) and **XML-RPC** (`POST /rpc`); `addUri`/`addTorrent`/`addMetalink`/`tellStatus`/`tellActive`/`tellWaiting`/`tellStopped`/`pause`/`unpause`/`remove`/`getGlobalStat`/`changeGlobalOption`/`system.multicall` etc.; default `127.0.0.1:6800/jsonrpc`.
- **Scheduled start**: `startAt` (Unix ms; CLI `--start-at` accepts Unix s/ms, RFC3339 or durations like `10m`): the task stays `queued` until then and starts automatically; `--resume`/manual resume also respects it.
- **Time-window schedule**: `scheduleWindows` setting (local-time array `[{start,end,days,rate,pause}]`; via `config set scheduleWindows '[...]'`, MCP `config`, or `serve --schedule-windows`): inside a window applies a global rate limit or pauses downloads (queued tasks are not started, running tasks are paused); outside all windows restores the base global rate; overnight windows use `end <= start` with `days` referring to the start day; tasks you paused/canceled manually are never auto-resumed.
- **DASH audio track**: `audioLang` (empty = highest bandwidth; e.g. `zh`/`en`, prefix-matches `zh-Hans`); unknown languages fall back to the highest bandwidth.
- **Subtitles**: HLS/DASH `subtitles` (`all` or comma-separated language codes such as `zh,en`) saves tracks as `<name>.<lang>.vtt` (WebVTT segments merged, single WEBVTT header; failures go to `postStatus` without failing the main download).
- **Config keys**: `allowPrivateNetwork`, `blockPrivateNetwork`, `allowHTML`, `maxConcurrent`, `globalRate`, `hostLimit`, `connections`, `minSegmentSize`, `httpMode`, `muxMode`, `proxy` (http/https/socks5/socks5h), `autoProxy`, `resolver`, `jsRuntime`, `githubMirrorAuto`, `verifyResume`, `fsync`, `autoExtract`, `autoClassify`, `autoSeed`, `btUpload`, `ftpsInsecure`, `autoMirror`, `githubMirror`, `category`.

Full interfaces and options: [BUILDING.md](docs/BUILDING.md), [mcp.md](docs/mcp.md), [aria2-rpc.md](docs/aria2-rpc.md), [ndjson-protocol.md](docs/ndjson-protocol.md).

## Build and run

```bash
go build -trimpath -ldflags "-s -w" -o tts-kernel .
./tts-kernel version && ./tts-kernel protocols
./tts-kernel fetch "https://example.com/file.zip" --dir ./downloads --conn 16
```

Android (CGO / bionic DNS; requires the Android NDK):

```bash
./scripts/build-android.sh --abi arm64-v8a --out tts-kernel-android-arm64
```

`--abi armeabi-v7a|x86_64|x86` are also supported (`GOARCH=arm|amd64|386`; `x86_64` outputs `tts-kernel-android-amd64`).

### Default download directory and how to change it

- **Android default**: `/storage/emulated/0/Download/` (other platforms keep `.`).
- Override the default download location (highest priority first):
  1. Per-run flag: `tts-kernel fetch <url> --dir <dir>` or `tts-kernel serve --dir <dir>`
  2. Environment variable: `TTS_DIR=<dir>` (legacy `DSH_DL_DIR` still accepted)
  3. Persistent setting: `tts-kernel dir <dir>` (writes `<stateDir>/config.json`; override the config path with
     `TTS_CONFIG=<file>`, legacy `DSH_DL_CONFIG` still accepted)
     - `tts-kernel dir` — show the current default; `--json` outputs `{"dir":"...","source":"..."}`
     - `tts-kernel dir --set <dir>` — same as `dir <dir>`
     - `tts-kernel dir --reset` — clear the setting and restore the platform default
  4. Platform default: Android → `/storage/emulated/0/Download/`; others → `.`
- **Directory allow-list (for host plugins)**: `serve --allow-dir <dir>` (repeatable) constrains the `serve` default directory, `setdir`, and `add` calls that omit `options.dir` to those roots (both lexical and real paths). Without `--allow-dir`, standalone mode is unrestricted. The `dsh-chunk-download` plugin passes `--dir` / `--allow-dir` (`passAllowDir: false` disables the allow-dir flags).
- **NDJSON `serve` interface**:
  - `{"op":"getdir"}` → `{"ev":"dir","dir":"...","source":"..."}`
  - `{"op":"setdir","dir":"/path"}` sets and persists the default directory for subsequent `add` calls that omit `options.dir`;
    `{"op":"setdir","dir":""}` clears it and restores the platform default.
- **Go library interface**: `engine.Config{DefaultDir: "..."}`, `eng.SetDefaultDir(dir)` / `eng.DefaultDir()`.
- On Android, when `HOME` is unset or `/` (e.g. adb shell), the state/config directory falls back to
  `/sdcard/.dsh/tts-kernel`; override it with `--state <dir>` or `TTS_CONFIG=<file>`.

See [BUILDING.md](docs/BUILDING.md) for the layered build, platform matrix, and pitfalls.

## Prebuilt binaries (GitHub Releases)

Static `CGO_ENABLED=0` builds with `-trimpath -s -w`, except the Android build which uses CGO:

| Platform | Asset |
| --- | --- |
| Linux arm64 / amd64 | `tts-kernel-linux-arm64` / `tts-kernel-linux-amd64` |
| Linux 386 / x86 | `tts-kernel-linux-386` |
| macOS arm64 / amd64 | `tts-kernel-darwin-arm64` / `tts-kernel-darwin-amd64` |
| Windows amd64 | `tts-kernel-windows-amd64.exe` |
| Windows 386 / x86 | `tts-kernel-windows-386.exe` |
| Android arm64-v8a | `tts-kernel-android-arm64` |
| Android x86_64 (`GOOS=android GOARCH=amd64`, CGO/bionic resolver; emulators / non-DSH ecosystems) | `tts-kernel-android-amd64` |

Download URL pattern: `https://github.com/CXk253-chenxing/tts-kernel/releases/latest/download/tts-kernel-linux-amd64`.
The `dsh-chunk-download` plugin automatically downloads and caches the matching binary under
`~/.dsh/chunk-download/bin/<platform>/tts-kernel`; you can also put it on `PATH` or configure `kernel` / `TTS_KERNEL`.

## Tests

```bash
gofmt -l .
go vet ./...
go test -count=1 ./...
# optional: Rust tool path
TTS_RUST_TOOL=../dsh-chunk-download/bin/linux-arm64/dsh-dl-rs go test -count=1 ./...
# optional: real ED2K link (TestE2EED2K is skipped when unset)
DSH_E2E_ED2K_LINK='ed2k://...' go test -count=1 -run TestE2EED2K ./...
```

Release verification (2026-12-30): `go test -count=1 ./...` passed **171** tests, all-protocol e2e **16/16**, `gofmt` / `go vet` clean; all 9 `tts-kernel-*` assets built and passed `SHA256SUMS` verification. See the [release page](docs/RELEASE_PAGE.md).

## Acknowledgements

- [YunX](https://github.com/CYQawa/YunX) — original inspiration
- [Gopeed](https://github.com/GopeedLab/gopeed) / [goed2k](https://github.com/monkeyWie/goed2k) (MIT) — ED2K client
- [anacrolix/torrent](https://github.com/anacrolix/torrent) (MPL-2.0) — BitTorrent
- [jlaffaye/ftp](https://github.com/jlaffaye/ftp), [pkg/sftp](https://github.com/pkg/sftp) — FTP / SFTP
- [reqwest](https://github.com/seanmonstar/reqwest), RustCrypto (md-5 / sha1 / sha2) — Rust tools
- DEEPSEEK_HARNESS / DSH — plugin mechanism and runtime environment

## License

**MIT** (see `LICENSE`). Third-party libraries keep their own licenses: `goed2k` (MIT), `jlaffaye/ftp` (BSD), `pkg/sftp` (BSD), `anacrolix/torrent` (MPL-2.0 as a library dependency), `golang.org/x/*` (BSD).
