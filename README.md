# dae-mitm-youtube

A native Go MITM playback ad-filtering plugin for dae. It selectively rewrites recognized Player/Watch control data and JSON ad_break throttling signals, and authenticates, decrypts, and repackages Onesie responses locally. It does not execute JavaScript, call remote Workers, or block initplayback to force client fallback.

This implementation is based on known protocol structures, not a compatibility guarantee for every YouTube client. When keys have not yet been observed or the protocol does not match, it allows ads through to prioritize preserving the original playback response.

## Integration

Requires a dae workspace providing the controlled-message API (`Handler` returns `*plugin.Response`, `Request/Response.Body()`), `BodyMemory`, and `SharedStates`, with Go 1.27.2 or later. The current module path, `example.com/dae-mitm-youtube`, is for local integration, not a published, downloadable module.

Directory layout:

```text
parent/
├── dae/
│   ├── go.work
│   └── plugins.cfg
└── dae-mitm-youtube/
    └── go.mod
```

In the dae development environment, add this directory to the existing workspace, preserving other modules and replacements:

```sh
go work use ../dae-mitm-youtube
```

Add an entry to dae's `plugins.cfg`, preserving other plugins:

```text
youtube:example.com/dae-mitm-youtube
```

Run `make plugins` in the dae directory to generate the registry, then build using dae's existing workflow. Do not manually edit the generated registration file.

Merge the following runtime configuration rather than replacing the entire configuration:

```text
mitm {
  enabled: true
}

plugins {
  youtube: true
}
```

Keep dae's existing MITM CA, client admission, and routing settings. Target clients must trust the CA and be admitted for MITM. The plugin has no additional settings; unknown settings are rejected. Enable only one YouTube playback response rewriter for the target clients to avoid processing the same response with both this plugin and Surge YouTube scripts.

Build inclusion, an enabled instance, active HTTP interception, and a committed rewrite are separate facts. `youtube: false` disables the instance; omitting it creates no instance. Use `dae plugins status --instance youtube --verbose` to inspect activation and processing results. `http_active` does not prove that a particular device was intercepted or that its player accepted a rewrite.

## Supported scope

Only HTTPS on the default port or explicit port 443 matches. API requests are limited to GET/POST, with ad_break and initplayback restricted to POST. Paths must match exactly; additional suffixes and escaped path variants are not accepted. `www.youtube.com` does not match.

| Domain and path | Behavior |
| --- | --- |
| `/youtubei/v1/player` on `youtubei.googleapis.com` and `youtubei-att.googleapis.com` | Filters Protobuf or JSON Player messages with confirmed structures |
| `/youtubei/v1/get_watch` on the same domains | Supports only Protobuf `contents(1) → player(2)` |
| `/youtubei/v1/config` and `/youtubei/v1/log_event` on the same domains | Observes Protobuf hot-config keys without rewriting the response body |
| `/youtubei/v1/player/ad_break` on the same domains | Changes only an existing `adThrottled:false` in the JSON root object to `true` |
| `*.googlevideo.com/initplayback` | Processes authenticated control parts in `application/vnd.yt-ump`, passing other parts through on demand |
| `/videoplayback` and other paths | Does not rewrite the body |

Player messages must contain a recognizable video ID and stream-format structure. The plugin does not recursively search arbitrary messages for matching field numbers. It removes only confirmed `adPlacements`, `adSlots`, and `playbackTracking.pageadViewthroughconversion` fields, preserving all others. The Protobuf Player status submessage is checked only for structural validity; unverified status enum values are not used to infer playback success. Field-rewrite callbacks run only after the entire message passes validation, once per field. A malformed tail does not trigger partial modification.

### ad_break JSON throttling

Only `application/json` responses with status 200 and no Range/Content-Range are accepted. After validating the entire document, the plugin replaces only the boolean `false` of a unique root-level `adThrottled` member, preserving all other bytes. It does not add missing fields, remove other ad fields, or return an empty 200 response. Duplicate keys, malformed JSON, nested fields with the same name, incorrect types, and values already set to `true` are not rewritten.

This handles a throttling signal with precedents in public client implementations; it is not full SSAI support. **Protobuf ad_break is bypassed before reading the body. If the target app returns only Protobuf, this feature will not apply.** It does not change SABR/SSAP request state or remove inserted media, and does not guarantee that official clients accept the signal.

### Onesie profiles

Only adjacent UMP part 10/header and part 11/data pairs are processed:

- **type 25**: The data envelope contains ciphertext, HMAC, IV, and compression type. The plaintext is an Onesie Watch message with `contents(4) → player(2)`.
- **type 0**: The header's cryptoParams contains HMAC, IV, and compression type; data is ciphertext. The plaintext must be a successful OnesieInnertubeResponse with embedded HTTP status 200, an explicit Content-Type, and a direct Player body. Protobuf may omit the default type 0.

The AES-CTR and HMAC-SHA256 keys are the first and last 16 bytes of clientKey, respectively. The plugin authenticates `ciphertext || IV` before decrypting. After a successful modification, it generates a new IV, recompresses and authenticates the result, and commits header/data together. If nothing changes, the original ciphertext and framing are preserved.

Inner control data supports no compression, gzip, and Brotli. Ordinary HTTP responses and embedded HTTP bodies support identity, gzip, deflate, and Brotli. Rewritten responses are delivered as identity, with invalid length, encoding, digest, and cache-validation metadata removed. **UMP streams with outer HTTP compression are not currently processed.**

### Explicitly unsupported

- Key extraction from JSON config, JSON Watch, and unlisted Onesie/envelope variants.
- Protobuf `ad_break`, SABR/SSAP state rewriting, feed/Shorts recommendation ads, creator-read ads, and removal of SSAI-spliced media.
- Unlocking PiP, background playback, subtitles, downloads, or other client features.
- zstd, combined Content-Encoding (including multiple header fields), Range requests, and 206/Content-Range responses.

Unknown formats, authentication failures, decompression errors, and insufficient budgets cause the original data to be replayed, not a fabricated empty response. Real upstream read errors still propagate downstream.

## Keys and lifecycle

- Keys are observed only from configuration responses in normal client traffic; the plugin does not proactively fetch them. config/log uses the host's `Body.Observe` for bounded observation as downstream consumes the body. `Wrap` does not pre-read or wait for the entire response. Only validated keys are retained after decoding.
- Devices are identified by a valid source MAC when available, otherwise by source IP, with recognizable YouTube Music user agents distinguished. Decryption is skipped when the source cannot be identified. Keys are looked up only by an exact digest of the request's encryptedClientKey; the plugin does not try keys in sequence.
- Identity-encoded initplayback requests use the host's `Body.Observe` for bounded observation as upstream consumes the body, without buffering the entire request before contacting upstream. Compressed or multiply encoded uploads pass through without key observation. When `next` returns, observation stops and the key-selection result is read. Early upstream responses, incomplete requests, or insufficient observation budgets skip decryption. The response is not blocked waiting for a key identifier, and an upload still in progress is not closed. Request bytes and real read errors remain unchanged.
- Multiple key generations are retained for rotation. The key cache and refresh state each have limits of 256 entries and 256 KiB of accounted capacity. TTL never exceeds the server-provided validity period; the default when absent is one hour, with a maximum of one day.
- On cold start or key miss, `X-Youtube-Hot-Hash-Data` is removed a limited number of times from the corresponding client's normal `/log_event` requests, preserving authentication headers. The refresh window is five minutes, with at most three attempts at least one minute apart. Refreshing stops once configuration is observed.
- Host shared-state leases preserve keys across normal reloads; keys must be observed again after a process restart. Sensitive state is not persisted, and keys, Cookies, and watch URLs are not logged.

## Memory and connection costs

Body buffering reuses the host's `BodyMemory`. Ordinary responses/control parts are limited to 8 MiB, initplayback request observation to 64 KiB, UMP control headers to 16 KiB, and the internal rewrite workspace to 96 MiB. Decompressed data is also subject to length limits. Buffer capacity, peak coexistence during growth, accounting records, and codec workspaces all require budget admission before allocation. The budget is not an RSS limit for the entire Go process.

Each ordinary response or UMP control-pair transaction retains the original bytes and newly allocated buffers until commit or replay completes. The caller owns an ordinary response's input snapshot; `workspace` owns newly allocated transaction buffers and budget references. Reads reserve space for one extra byte to detect a limit violation and for old and new buffers to coexist. Recompression likewise constrains the transaction's remaining budget by peak growth costs. JSON budgeting covers decode buffers, duplicate-key indexes, key names, and scalar decoding, not just output. Embedded HTTP copies only required header values and reserves space for MIME parameter parsing and header-name canonicalization. Brotli permits standard window-bit values up to 24, rejects the Large Window extension, and accounts for coexisting ring buffers and Huffman/context tables.

Supported ordinary Player/Watch/ad_break responses use `Body.Snapshot → in-memory rewrite → Body.Replace`. Known unsupported ordinary response formats, including JSON Watch and unsupported Content-Encoding, bypass response processing before a Snapshot or response-observer installation. UMP with a warm key uses lazy `Body.Transform`, then declares `DeliveryStreaming`. The host centrally manages bodies and invalid HTTP metadata, including deferred trailers. `Head.Body/GetBody` is not a body access point.

Exactly matched UMP responses that pass status, MIME, encoding, and Range checks declare streaming delivery even with a cold key, but do not parse the body or change Content-Length/ETag. An unsuccessful request observation does not bypass response admission checks. Timely delivery is governed by explicit host policy, not by setting the length to unknown to imply flushing.

Media parts are not buffered in full, and no goroutine or pipe is created per stream. Control parts must be fully authenticated and rewritten before commit, adding wait time for that part; over-budget data passes through. The UMP reader closes upstream before waiting for the read lock and releasing the workspace, interrupting blocked Read calls. Source errors returned alongside data are retained for subsequent reads, rather than hidden by `io.ReadFull` when the data exactly fills a frame header or control part.

**Domain scope is connection-level, not URL-level.** To handle initplayback, matching `*.googlevideo.com:443` connections enter MITM. Other media paths in the same scope may still pass through userspace even though they are not rewritten. The plugin preserves the original route, uses the host's H2/H3 support, and does not globally block QUIC. Use dae's client admission to restrict this to devices that need it.

## Protocol observability

### Processing outcomes

The existing host status API includes YouTube's report in the instance's `details.operations`. No separate command, API endpoint, or diagnostic switch is required:

```sh
dae plugins status --instance youtube --verbose
dae plugins status --instance youtube --json
```

Each report row has an `operation`, a `unit`, and nonzero `outcomes` containing `outcome` and `count`. The Prometheus metric `dae_plugin_youtube_processing_total` exposes the same counters with `operation`, `unit`, and `outcome` labels, plus the host's `plugin_type` and `plugin_instance` labels. Reports and metric collection do not read bodies or mutate key-cache/refresh state. Zero rows are omitted; an empty report means no recorded decisions in the current instance, not that interception is working.

| Unit | Operations | Counting boundary |
| --- | --- | --- |
| `request` | `player`, `get_watch`, `ad_break`, `initplayback`, `config`, `log_event` | One terminal handling decision per matched request, including pre-read bypass. An upstream error takes precedence over an earlier Range bypass. |
| `observation` | `config`, `log_event` | One completed body-observer callback, including malformed, undecodable, or keyless contents. Requesting observation without a callback adds no observation. |
| `control_candidate` | `ump` | One type-10 candidate examined by the existing UMP reader. It need not contain a supported adjacent type-10/type-11 pair; media parts do not count. |

Do not add these units into one request or ad count. Outcomes describe plugin decisions, not completion of the entire stream; later transport failures belong to the host's diagnostics. A warm initplayback request can produce several control decisions, while a cold stream is not parsed for diagnostics. Counters are cumulative: compare deltas or rates rather than treating a nonzero total as current activity. They remain with an unchanged instance and reset when the host reconstructs it; shared key-cache leases have a separate lifecycle and may survive that reset. Snapshots read concurrent counters independently, not as a cross-request transaction.

| Outcome | Meaning |
| --- | --- |
| `rewritten` | A replacement was committed to the managed response or control queue. This does not prove client delivery or ad-free playback. |
| `not_modified` | No replacement was made. This can mean no target field or an unrecognized business structure; it is not an ad-free guarantee. |
| `streaming` | A matching key was selected and the lazy UMP transform was installed. Control processing has not necessarily started. |
| `observing` | A config/log observation was requested through `Body.Observe`. It does not prove that its callback completed or a key was found. |
| `key_missing` | A usable request key identifier was observed, but its exact cache lookup missed. |
| `request_unavailable` | No usable initplayback key identifier was observed. Incomplete/malformed requests and observation limits can all cause this; it is not automatically a key-cache miss. |
| `client_unidentified` | No usable client MAC/IP identity was available. |
| `key_observed` | A completed config/log callback extracted a structurally valid key record. Repeated observations are not distinct cache-entry counts. |
| `unsupported_response`, `unsupported_encoding`, `unsupported_profile` | The MIME/business format, encoding, or UMP profile is outside the supported scope. Protobuf ad_break and JSON Watch are examples of unsupported responses. |
| `unrecognized`, `invalid_data`, `authentication_failed` | The expected structure was not recognized, data was invalid, or control authentication/crypto parameters failed validation. |
| `range_bypass`, `status_bypass` | Range/Content-Range or a non-200 response prevented processing. |
| `size_limit`, `budget_exhausted` | A size/workspace limit or the shared memory budget prevented processing. |
| `read_error`, `upstream_error`, `processing_error`, `canceled` | Reading, forwarding, processing, or cancellation/timeout/early Close interrupted the operation. Real stream errors still propagate. |

For missing-key results, let normal client config/log traffic supply keys and check the observation rows; do not fetch keys through a Worker. For unsupported results, check the support matrix rather than forcing an empty response. For budget rejection, inspect the host's shared body-budget status. An unmatched media path has no YouTube processing counters, and an active instance with no observations does not establish client admission. No result includes bodies, key identifiers, credentials, client addresses, or full URLs.

### Stage timing

The plugin reuses the host's `Services.Metrics/Logger` without adding configuration switches. `dae_plugin_protocol_stage_duration_seconds` includes host-injected `plugin_type/plugin_instance` labels and fixed `stage` values:

- `memory_transform`: Decoding, protocol rewriting, and preparation of a new representation after an ordinary response snapshot completes.
- `ump_control_buffer`: Reading and buffering a UMP control unit, including input wait time and failure returns.
- `ump_control_transform`: Authentication, decryption, rewriting, and repackaging of a complete control pair, including unchanged and failure returns.

These measure wall-clock time, not CPU time, and do not duplicate host Snapshot or transport stages. Debug logs report the same stages, plus `ump_control_complete` when parsing actually completes and `ump_first_media_payload` when media payload is first returned. Frame headers do not count as payload, and cold bypass neither parses extra data nor fabricates protocol events. Bodies, keys, and full URLs are not logged, and production logs do not prove that a client has received data.

## Development and sources

See [DEVELOPING.md](DEVELOPING.md) for tests, benchmarks, and real-device acceptance procedures. UMP integer encoding and decoding are adapted from an existing MIT-licensed Go implementation; Protobuf varints are not used as a substitute for UMP framing. See [NOTICE](NOTICE) for pinned sources, licenses, and protocol references. The remaining code is provided under [AGPLv3](LICENSE).
