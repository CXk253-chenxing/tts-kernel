[简体中文](README.md) | English

# TTS Kernel

> **Tread The Sky** — a standalone multi-protocol download kernel written in Go
> (sidecar / NDJSON over stdio). Current version: **v0.6.0** (pairs with plugin 0.6.0+).
> Powers the [dsh-chunk-download](https://github.com/CXk253-chenxing/dsh-chunk-download) plugin, and can also be used as a standalone CLI or by other ecosystems.

> **Rename notice (Dec 2026)**: the project was renamed from `dsh-dl-kernel` to **TTS Kernel**
> (repository `tts-kernel`, executable `tts-kernel`, assets `tts-kernel-*`).
> Historical releases also keep the legacy `dsh-dl-*` asset aliases so older plugin versions keep working.

## Features

- **Protocols**: HTTP/HTTPS (auto-picks HTTP/1.1 or HTTP/2 by a small-sample speed test), FTP/FTPS/FTPES
  (directory trees, recursive), SFTP, Metalink (`.meta4`), HLS (VOD + live, AES-128 streamed download with Go streaming decrypt; the Rust `decrypt` helper is kept for explicit/test use),
  DASH (SegmentTemplate/List/Base, `$Time$`, A/V tracks downloaded in parallel; merging picks pure-Go for inputs < 8MiB and the streaming Rust muxer for larger ones, with ffmpeg as the last fallback),
  BitTorrent (`.torrent` / magnet, selective files, seeding, tracker subscriptions, peer/piece stats), ED2K (server.met + KAD).
- **Resolver (0.6.0)**: `resolver: auto|ytdlp|js|command|none` with `resolverScript` / `resolverCommand` / `resolverPath`;
  parses video pages, playlists (`playlist`) and netdisk shares (`netdisk`), then hands the resolved URLs to the normal downloader;
  `tts-kernel resolve <url>` and the NDJSON `resolve` op return results without downloading.
- **Post-processing (0.6.0)**: `autoExtract` (zip/7z/rar/tar*, Zip-Slip/symlink/size guarded), `extractDir`/`extractDelete`,
  `category`/`autoClassify`, `postScript` (argv + `TTS_*` env, no shell), `webhooks`; GitHub mirrors via `githubMirror`/`githubMirrorAuto`.
- **Segmented concurrency**: 16 connections by default (1–64), host limit 32, work stealing.
- **Resume**: per-segment state, optional per-segment SHA-256 verification (`verifyResume`).
- **Mirrors**: latency-sorted mirrors with failover and `autoMirror` prefixes; Metalink fallback.
- **Rate limits**: per-task and global (HTTP family, HLS, DASH, BT), token bucket.
- **Timeout / retries / cleanup**: `timeoutMs`, `retries`, `cleanupOnFailure`.
- **Checksums**: md5 / sha1 / sha256 / sha512 (bare hex, `algo:hex`, or SRI base64).
- **Proxy**: manual `proxy`; `autoProxy` routes overseas hosts through the proxy and keeps domestic hosts direct;
  custom headers / UA / Cookie.
- **Queue, priority, batch add**; `--resume` restores paused tasks on start.
- **NDJSON over stdio (`serve`)**: control-plane protocol used by the plugin; rejects inline binary payloads and
  accepts local `.torrent` / `.meta4` paths instead.
- **aria2 JSON-RPC compatibility (`rpc`)**: a standalone subcommand exposes HTTP `/jsonrpc` (default `127.0.0.1:6800`),
  implementing common aria2 methods (addUri/addTorrent/addMetalink/tellStatus/tellActive/tellWaiting/tellStopped/
  pause/unpause/remove/getGlobalStat/changeGlobalOption/system.multicall, etc.). The same endpoints can also be started
  on demand from the MCP `rpc` tool (`aria2` / `chunk_download_rpc` aliases) or NDJSON `rpc-start` / `rpc-status` / `rpc-stop`
  ops; non-loopback listeners require a `secret`, and the secret is never echoed. NDJSON never starts this HTTP layer implicitly.
- **FTP multi-connection downloads**: segmented parallel FTP transfers using independent control connections and `REST` offsets, with persisted per-segment progress and fallback to a single connection when `REST` is unavailable.
- **Runtime switches (CLI / MCP)**: `tts-kernel config` and MCP `config` (get/set/unset/toggle/reset) persist `allowPrivateNetwork`, `allowHTML`, `maxConcurrent`, `globalRate`, `hostLimit`, `connections`, `minSegmentSize`, `httpMode`, `muxMode`, `proxy`, `autoProxy`, `resolver`, `jsRuntime`, `githubMirrorAuto`, `verifyResume`, `fsync`, `autoExtract`, `autoClassify`, `autoSeed`, `btUpload`, `ftpsInsecure`, `autoMirror`, `githubMirror`, `category` to `stateDir/settings.json`; defaults apply to new tasks and rate/concurrency/host limits take effect immediately.
- **MCP stdio server (`mcp`, new)**: `tts-kernel mcp` speaks JSON-RPC 2.0 over stdio (`initialize`, `tools/list`,
  `tools/call`; tools `download/status/wait/control/probe/resolve/bt/verify/extensions/protocols/config/rpc`, plus `chunk_download*`
  aliases). It is independent from the plugin's NDJSON `serve` channel; plugins keep using `serve`.
- **Security defaults (new)**: SSRF guard rejects private/loopback/link-local/cloud-metadata/CGNAT targets (including
  redirects, HLS/DASH segments and Metalink mirrors; dialing uses the resolved IP against DNS rebinding); opt in with
  `--allow-private`/`allowPrivateNetwork` (loopback-origin tasks allow loopback). Share-page/error-page HTML is rejected
  by default (`allowHTML` or `.html/.htm` links opt in; Range 206 and gzip HTML are sniffed). `Content-Disposition`
  supports `filename*=ISO-8859-1''...` and MIME encoded-words; single-stream gzip responses are decompressed;
  `--allow-dir` fails closed when explicitly configured but empty/invalid; NDJSON `version` op reports `api`/`minPlugin`.
- **Android**: platform/asset mapping includes `tts-kernel-android-*`; CGO/bionic binaries; the goja sandbox sets
  `RLIMIT_AS` from the current `VmSize` on Android (the binary reserves ~12 GB virtual address space at startup).
- **Next release notes draft**: `docs/release-notes-next.md` (prepared locally; not pushed/tagged; branch merge left until release).
- **CLI**: `fetch | serve | rpc | mcp | detect | resolve | protocols | extensions | config | version`.

## Build and run

```bash
go build -o tts-kernel .                 # Go 1.27+, module tts-kernel
./tts-kernel version && ./tts-kernel protocols
./tts-kernel fetch <url> --dir ~/Downloads --conn 16
```

### Android arm64-v8a (for non-DSH ecosystems; no Go needed on the device)

Android devices have no Go toolchain — cross-compile on the host (Linux / macOS / WSL / Git Bash):

```bash
./scripts/build-android.sh                     # -> dist/tts-kernel-android-arm64
./scripts/build-android.sh --abi arm64-v8a --out /tmp/tts-kernel-android-arm64
```

The script sets `GOOS=android GOARCH=arm64 CGO_ENABLED=1` and adds `-checklinkname=0`
(Go ≥1.23: `anet`, used by `anacrolix/torrent`, relies on `//go:linkname`). An Android NDK is required
(`ANDROID_NDK_HOME`, or `/opt/android-ndk`, or `$ANDROID_HOME/ndk/*`); set `GO_ANDROID_API` to choose the API level (default 24).
`--abi armeabi-v7a|x86_64|x86` are also supported (`GOARCH=arm|amd64|386`).

> **Why CGO is required on Android**: Android has no `/etc/resolv.conf`, so Go's pure resolver cannot resolve hostnames.
> CGO uses bionic `getaddrinfo` (via Android netd). The C++ runtime is linked statically with `-static-libstdc++`;
> the binary only depends on system libraries `libc/libm/libdl/liblog` and runs through the Android linker
> (`/system/bin/linker64`) on Android 8+ arm64 devices.

## Prebuilt binaries (GitHub Releases)

Release pages provide prebuilt binaries (static `CGO_ENABLED=0` builds with `-trimpath -s -w`, except the Android build which uses CGO):

| Platform | Asset |
| --- | --- |
| Linux arm64 / amd64 | `tts-kernel-linux-arm64` / `tts-kernel-linux-amd64` |
| Linux 386 / x86 (32-bit; auto-selected by plugin 0.5.4+) | `tts-kernel-linux-386` |
| macOS arm64 / amd64 | `tts-kernel-darwin-arm64` / `tts-kernel-darwin-amd64` |
| Windows amd64 | `tts-kernel-windows-amd64.exe` |
| Windows 386 / x86 (32-bit; auto-selected by plugin 0.5.4+) | `tts-kernel-windows-386.exe` |
| Android arm64-v8a (`GOOS=android GOARCH=arm64`, CGO/bionic resolver) | `tts-kernel-android-arm64` |

Download URL pattern: `https://github.com/CXk253-chenxing/tts-kernel/releases/latest/download/tts-kernel-linux-amd64`.
The `dsh-chunk-download` plugin automatically downloads and caches the matching binary under
`~/.dsh/chunk-download/bin/<platform>/tts-kernel`; you can also put it on `PATH` or configure `kernel` / `TTS_KERNEL`.

Historical releases also keep the legacy `dsh-dl-*` asset names for compatibility with older plugin versions.

## Protocols and design notes

For the detailed design notes, benchmarks and M0–M6.6 development history (Chinese), see [README.md](README.md).
Quick summary: HTTP/1.1 vs HTTP/2 auto-selection, segmented downloads with work stealing, per-segment resume
verification, mirror probing and failover, HLS/DASH segment scheduling, BitTorrent via `anacrolix/torrent`,
ED2K via server.met/KAD, NDJSON control plane, and aria2-compatible JSON-RPC.

## License

MIT
