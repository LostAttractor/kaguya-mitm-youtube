# kaguya-mitm-youtube

A native Go MITM playback ad-filtering plugin for `kaguya`. It selectively rewrites recognized Player/Watch control messages and JSON `ad_break` throttling signals, and locally authenticates, decrypts, and repackages Onesie control parts. It never executes JavaScript, calls remote Workers, or blocks `initplayback` to force client fallback.

This plugin relies on known protocol structures rather than universal client compatibility. When keys have not yet been observed or a payload does not match an expected format, it fails open and replays the original response so playback keeps working.

## Integration

Requires a `kaguya` workspace with Go 1.27.2 or later providing the v2 Plugin SDK (`plugin.Static`, `*plugin.Instance`, `HTTPMiddleware`, `HTTPRequest`/`HTTPResponse.Body()`), `BodyMemory`, `Outcomes`, `TraceRecorder`, and `SharedStates`. Clone this repository alongside `kaguya` and link it via `go.work` and `plugins.cfg`.

Place this repository next to `kaguya`:

```text
parent/
├── kaguya/
│   ├── go.work
│   └── plugins.cfg
└── kaguya-mitm-youtube/
    └── go.mod
```

1. Add this module to `kaguya`'s workspace (preserving existing modules and replacements):

   ```sh
   go work use ../kaguya-mitm-youtube
   ```

2. Add an entry to `kaguya/plugins.cfg` (preserving other plugins):

   ```text
   youtube:github.com/LostAttractor/kaguya-mitm-youtube
   ```

3. Run `make plugins` in `kaguya` to regenerate the plugin registry, then build `kaguya` as usual. Do not edit the generated registration file by hand.

4. Merge the following block into your runtime config (do not replace the rest of your config):

   ```text
   mitm {
     enabled: true
   }

   plugins {
     youtube: true
   }
   ```

### Operational notes

- **MITM prerequisites**: Keep your existing CA, client admission, and routing rules. Target devices must trust the MITM CA and be admitted for MITM.
- **No extra plugin options**: Unknown settings are rejected. Setting `youtube: false` disables the instance; omitting it creates no instance.
- **One rewriter per client**: Do not run this plugin alongside Surge YouTube scripts for the same clients, or responses will be processed twice.
- **Check live status**: Run `kaguya plugins status --instance youtube --verbose`. Build inclusion, an enabled instance (`http_active`), actual device interception, and a committed rewrite are separate states.

## Supported scope

Only HTTPS traffic on the default port or explicit port `443` matches. API endpoints accept `GET` and `POST`, while `ad_break` and `initplayback` require `POST`. Paths must match exactly (no extra suffixes or escaped variants), and `www.youtube.com` is never matched.

| Domain and path | Behavior |
| --- | --- |
| `/youtubei/v1/player` on `youtubei.googleapis.com` and `youtubei-att.googleapis.com` | Filters Protobuf or JSON Player messages with confirmed structures |
| `/youtubei/v1/get_watch` on the same domains | Filters Protobuf `contents(1) -> player(2)` only |
| `/youtubei/v1/config` and `/youtubei/v1/log_event` on the same domains | Passively observes Protobuf hot-config keys without rewriting the body |
| `/youtubei/v1/player/ad_break` on the same domains | Changes only an existing root-level JSON `adThrottled: false` to `true` |
| `*.googlevideo.com/initplayback` | Processes authenticated control parts in `application/vnd.yt-ump`; streams other parts through on demand |
| `/videoplayback` and all other paths | Passes body through untouched |

### Player and Watch filtering

- **Strict structure checks**: Messages must contain a recognizable video ID and stream-format structure. The plugin does not recursively scan arbitrary messages for matching field numbers.
- **Minimal field removal**: Removes only confirmed `adPlacements`, `adSlots`, and `playbackTracking.pageadViewthroughconversion` fields, leaving everything else intact.
- **Status submessage**: Protobuf Player status submessages are checked for structural validity only; unverified status enum values are not used to infer playback success.
- **Atomic validation**: Field-rewrite callbacks run once per field only after the entire message validates, so a malformed tail never causes a partial rewrite.

### ad_break JSON throttling

- **Strict admission**: Accepts only HTTP `200` `application/json` responses with no `Range` or `Content-Range` headers.
- **Surgical replacement**: After validating the entire document, replaces only the boolean `false` of a unique root-level `adThrottled` key and preserves all other bytes. It never adds missing fields, strips other ad fields, or fabricates an empty `200`. Duplicate keys, malformed JSON, nested keys with the same name, wrong types, and values already `true` are left untouched.
- **Scope boundary**: This handles a lightweight throttling signal seen in public clients—it is not full SSAI support. **Protobuf `ad_break` is bypassed before reading the body**, so clients that only use Protobuf are unaffected. It does not modify SABR/SSAP state, remove server-spliced media, or guarantee that official clients honor the flag.

### Onesie profiles

Only adjacent UMP part 10 (header) and part 11 (data) pairs are processed:

- **type 25**: Data envelope carries ciphertext, HMAC, IV, and compression type. Plaintext is an Onesie Watch message with `contents(4) -> player(2)`.
- **type 0**: Header `cryptoParams` carries HMAC, IV, and compression type; data is ciphertext. Plaintext must be an `OnesieInnertubeResponse` with embedded HTTP `200`, an explicit `Content-Type`, and a direct Player body (Protobuf may omit default type 0).

How authenticated control parts are handled:

- **Crypto**: Uses the first 16 bytes of `clientKey` for AES-CTR and the last 16 bytes for HMAC-SHA256, authenticating `ciphertext || IV` before decrypting.
- **Commit vs. passthrough**: When a rewrite succeeds, the plugin generates a fresh IV, recompresses, re-authenticates, and commits header and data together. If nothing changes, original ciphertext and framing stay intact.
- **Compression and headers**: Inner control data supports uncompressed, `gzip`, and Brotli. Ordinary HTTP responses and embedded HTTP bodies support `identity`, `gzip`, `deflate`, and Brotli. Rewritten responses are emitted as `identity` with stale length, encoding, digest, and cache-validation headers removed. **UMP streams with outer HTTP compression are not processed.**

### Explicitly unsupported

- Key extraction from JSON config, JSON Watch, and unlisted Onesie or envelope variants.
- Protobuf `ad_break`, SABR/SSAP state rewriting, feed/Shorts recommendation ads, creator-read ads, and removal of SSAI-spliced media.
- Unlocking PiP, background playback, subtitles, downloads, or other client features.
- `zstd`, combined `Content-Encoding` (including multiple header fields), `Range` requests, and `206`/`Content-Range` responses.

On unknown formats, authentication failures, decompression errors, or budget exhaustion, the plugin replays the original bytes rather than fabricating an empty response. Real upstream read errors still propagate downstream.

## Keys and lifecycle

Keys are never fetched proactively; the plugin learns them passively from normal client traffic and looks them up strictly by digest.

### Cache and refresh limits

| Resource | Limit or policy |
| --- | --- |
| Key cache | 256 entries / 256 KiB accounted capacity (retains multiple generations for rotation) |
| Key TTL | Capped at server-provided validity; default `1h` when absent, maximum `24h` |
| Refresh state | 256 entries / 256 KiB accounted capacity |
| Cold-start refresh cadence | Strips `X-Youtube-Hot-Hash-Data` from `/log_event` up to 3 times within a 5-minute interval, at least 1 minute apart; stops once config is observed |

### Observation and retention rules

- **Passive config observation**: `/youtubei/v1/config` and `/youtubei/v1/log_event` use host `Body.Observe` for bounded observation as downstream reads the body. The HTTP middleware never pre-reads or waits for the full response, and only validated keys are stored.
- **Device isolation and exact lookup**: Clients are identified by valid source MAC when available, otherwise by source IP, with recognizable YouTube Music user agents separated. Decryption is skipped if no client identity is available. Keys are matched only by an exact digest of the request's `encryptedClientKey` (never tried sequentially).
- **`initplayback` request observation**: Identity-encoded `initplayback` uploads use `Body.Observe` as upstream reads the body, avoiding full pre-buffering before dialing upstream; compressed or multiply encoded uploads pass through unobserved. Observation stops when `next` returns, then key lookup runs. Early upstream responses, incomplete uploads, or insufficient observation budgets simply skip decryption without blocking the response, closing an active upload, or altering request bytes and errors.
- **Cold-start refresh**: On cold start or key miss, removing `X-Youtube-Hot-Hash-Data` from `/log_event` prompts a fresh config while preserving authentication headers.
- **Reloads, restarts, and privacy**: Host shared-state leases preserve keys across normal reloads, while a process restart requires observing keys again. Sensitive state is never persisted to disk, and keys, Cookies, and watch URLs are never logged.

## Memory and connection costs

### Memory limits and accounting

Body buffering shares the host's `BodyMemory`. Buffer capacity, peak coexistence during growth, accounting records, and codec workspaces must all pass budget admission before allocation. These limits cap plugin buffer accounting, not whole-process Go RSS.

| Buffer / scope | Limit |
| --- | --- |
| Ordinary responses and UMP control parts | 8 MiB |
| `initplayback` request observation | 64 KiB |
| UMP control headers | 16 KiB |
| Internal rewrite workspace | 96 MiB |

Key accounting details:

- **Transaction ownership**: Each ordinary response or UMP control-pair transaction retains original bytes and newly allocated buffers until commit or replay finishes. The caller owns an ordinary response's input snapshot; `workspace` owns newly allocated buffers and budget references.
- **Growth and codec headroom**: Decompressed data is length-limited. Reads reserve one extra byte to detect overflow and account for old/new buffer coexistence; recompression similarly reserves peak growth cost.
- **Parser and header budgets**: JSON budgeting covers decode buffers, duplicate-key indexes, key names, and scalar decoding—not just output. Embedded HTTP copies only required header values and reserves space for MIME parameter parsing and header-name canonicalization. Brotli allows standard window-bit values up to 24, rejects the Large Window extension, and accounts for coexisting ring buffers and Huffman/context tables.

### Body handling and streaming

- **Ordinary responses**: Supported Player, Watch, and `ad_break` responses use `Body.Snapshot -> in-memory rewrite -> Body.Replace`. Known unsupported formats (such as JSON Watch or unsupported `Content-Encoding`) bypass before taking a snapshot or installing an observer.
- **Warm-key UMP**: Installs a lazy `Body.Transform` and explicitly declares `DeliveryStreaming`. The host centrally manages bodies, stale HTTP metadata, and deferred trailers; `Head.Body`/`GetBody` is never accessed directly.
- **Cold-key UMP**: Matched UMP responses that pass status, MIME, encoding, and `Range` checks still declare `DeliveryStreaming` without parsing the body or changing `Content-Length`/`ETag`. A failed request observation never bypasses response admission checks. Delivery timing follows explicit host policy rather than clearing `Content-Length` to imply flushing.
- **Streaming and close semantics**: Media parts are never buffered in full, and no per-stream goroutine or pipe is created. Control parts wait until fully authenticated and rewritten before commit; over-budget data passes through. On close, the UMP reader closes upstream before waiting on the read lock and releasing workspace so blocked `Read` calls unblock immediately. Source errors returned alongside data are preserved for the next read rather than hidden by `io.ReadFull` at exact frame or part boundaries.

### Connection-level MITM cost

**Domain scope is connection-level, not URL-level.** Matching `*.googlevideo.com:443` for `initplayback` routes other media paths on that host through userspace MITM even though their bodies are not rewritten. The plugin preserves original routing, uses host H2/H3 support, and does not globally block QUIC. Use `kaguya`'s client admission rules to limit this cost to devices that need it.

## Protocol observability

### Processing outcomes

YouTube processing counters are recorded via `RuntimeServices.Outcomes` and appear in the standard host status API under `operations` (and in `kaguya plugins youtube status`), with no extra toggle or duplicate counters:

```sh
kaguya plugins youtube status
kaguya plugins status --instance youtube --verbose
kaguya plugins status --instance youtube --json
```

Each row reports an `operation`, a `unit`, and nonzero `outcomes` (`outcome` and `count`). The Prometheus counter `kaguya_plugin_operations_total` exposes the exact same values with `operation` and `outcome` labels alongside the host's `plugin_type` and `plugin_instance` labels. When live Moon inspection is enabled, per-exchange attribution (matched rule, outcome, reason, and safe events such as `player_rewritten`, `ad_break_rewritten`, `ump_rewritten`) is also emitted via `ex.Trace()` with zero allocation cost when idle.

Reading reports or metrics never reads bodies or mutates key-cache/refresh state. Zero rows are omitted, so an empty report simply means no decisions were recorded in the current instance.

| Unit | Operations | Counting boundary |
| --- | --- | --- |
| `request` | `player`, `get_watch`, `ad_break`, `initplayback`, `config`, `log_event` | One terminal handling decision per matched request, including pre-read bypass. An upstream error takes precedence over an earlier `Range` bypass. |
| `observation` | `config`, `log_event` | One completed body-observer callback, including malformed, undecodable, or keyless payloads. Requesting observation without a callback adds none. |
| `control_candidate` | `ump` | One type-10 candidate examined by the UMP reader (need not form a supported type-10/type-11 pair). Media parts do not count. |

How to interpret the counters:

- **Keep units separate**: Do not add different units into one request or ad count. One warm `initplayback` request can emit multiple `control_candidate` outcomes, while cold streams are not parsed.
- **Track deltas, not raw totals**: Counters are cumulative for the current instance and reset if the host reconstructs the instance (shared key-cache leases have an independent lifecycle and may survive).
- **Decisions, not delivery**: Outcomes reflect plugin decisions rather than full stream delivery—later transport errors appear in host diagnostics. Concurrent counter snapshots are read independently, not as a cross-request transaction.

| Outcome | Meaning |
| --- | --- |
| `rewritten` | A replacement was committed to the managed response or control queue (does not prove client delivery or ad-free playback). |
| `not_modified` | No replacement was made (no target field or unrecognized business structure; not an ad-free guarantee). |
| `streaming` | A matching key was selected and the lazy UMP transform was installed (control processing may not have started yet). |
| `observing` | A `config`/`log_event` observation was requested via `Body.Observe` (does not prove the callback completed or found a key). |
| `key_missing` | A usable request key ID was observed, but exact cache lookup missed. |
| `request_unavailable` | No usable `initplayback` key ID was observed (incomplete/malformed request or observation limit; not automatically a cache miss). |
| `client_unidentified` | No usable client MAC or IP identity was available. |
| `key_observed` | A completed `config`/`log_event` callback extracted a structurally valid key record (repeated hits do not equal distinct cache entries). |
| `unsupported_response`, `unsupported_encoding`, `unsupported_profile` | MIME/business format, `Content-Encoding`, or UMP profile is out of scope (for example, Protobuf `ad_break` or JSON Watch). |
| `unrecognized`, `invalid_data`, `authentication_failed` | Expected structure was not recognized, payload was invalid, or control auth/crypto params failed validation. |
| `range_bypass`, `status_bypass` | `Range`/`Content-Range` headers or a non-200 status prevented processing. |
| `size_limit`, `budget_exhausted` | A per-item/workspace size limit or the shared body memory budget prevented processing. |
| `read_error`, `upstream_error`, `processing_error`, `canceled` | Reading, forwarding, processing, or cancellation/timeout/early `Close` interrupted the operation (real stream errors still propagate). |

Quick troubleshooting:

- **Missing keys**: Let normal client `config`/`log_event` traffic populate keys and inspect `observation` rows; do not fetch keys via a Worker.
- **Unsupported responses**: Check the support matrix instead of forcing empty `200` responses.
- **Budget rejections**: Inspect the host's shared body-budget status.
- **No counters**: Unmatched media paths emit no YouTube counters, and an active instance with zero observations does not confirm client admission.
- **Privacy**: Reports and metrics never include bodies, key IDs, credentials, client addresses, or full URLs.

### Stage timing

The plugin reuses host `Services.Metrics` and `Services.Logger` with no extra flags. `kaguya_plugin_protocol_stage_duration_seconds` exposes host-injected `plugin_type`/`plugin_instance` labels and three fixed `stage` values:

| Stage | What it measures |
| --- | --- |
| `memory_transform` | Decoding, protocol rewriting, and preparing the replacement after an ordinary response snapshot completes |
| `ump_control_buffer` | Reading and buffering a UMP control unit, including input wait time and failure returns |
| `ump_control_transform` | Authenticating, decrypting, rewriting, and repackaging a complete control pair, including unchanged and failure returns |

Notes on reading stage metrics and debug logs:

- **Wall-clock, not CPU**: Stages measure wall-clock duration and do not duplicate host Snapshot or transport stages.
- **Debug log milestones**: Debug logs emit the same stages plus `ump_control_complete` (when parsing finishes) and `ump_first_media_payload` (first actual media payload returned). Frame headers do not count as payload, and cold bypass never parses extra data or fabricates events.
- **Safe logging**: Bodies, keys, and full URLs are never logged; logs confirm plugin progress, not client packet delivery.

## Development and sources

See [DEVELOPING.md](DEVELOPING.md) for tests, benchmarks, and real-device acceptance checks. UMP integer encoding and decoding are adapted from an existing MIT-licensed Go implementation (Protobuf varints are not used for UMP framing). See [NOTICE](NOTICE) for pinned sources, licenses, and protocol references; the remaining code is licensed under [AGPLv3](LICENSE).
