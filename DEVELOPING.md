# Development and validation

## Environment

Use the adjacent `kaguya` repository's direnv/Nix environment and `go.work`. Do not run `go mod tidy` or `go work sync` across the whole workspace. Host tests use `kaguya`'s public plugin API, and local HTTP/3 tests use `kaguya`'s QUIC implementation mapped to `third_party/quic-go` (no network connections to YouTube).

Run all commands below from the `kaguya` directory:

```sh
direnv exec . make -C ../kaguya-mitm-youtube check
direnv exec . make -C ../kaguya-mitm-youtube fuzz FUZZTIME=30s
direnv exec . make -C ../kaguya-mitm-youtube bench

direnv exec . go test -race ./component/plugin/... ./component/pluginhost/... ./component/mitm ./pkg/membuffer/...
direnv exec . make check-boundaries
```

Environment tips and fixture rules:

- **Offline runs**: When dependencies are cached, prefix `make` or `go` with `env GOPROXY=off GOSUMDB=off` to prevent downloads.
- **Custom workspace path**: The `Makefile` defaults to `../kaguya/go.work`; override it via `GOWORK`.
- **Synthetic fixtures only**: All fixtures are self-written with local-only fixed test keys. Never commit real client requests, production keys, credentials, or third-party test blobs.

## Checks

### Make targets

- **`check`**: Runs `gofmt`, `go vet`, and `go test -race` across all packages.
- **`fuzz`**: Runs time-bounded fuzzing for `ad_break` JSON, Player/Watch rewriting, UMP framing/replay, and Onesie envelopes.

### Test suite overview

| Test file | What it verifies |
| --- | --- |
| `adbreak_test.go` | Root-level boolean `false` replacement only, byte preservation, rejection of duplicate keys and malformed JSON, depth/length/budget/cancellation bounds, and idempotence |
| `host_test.go` | Public `pluginhost.Configure` + `mitm.Load` wiring, temporary CA, domain/port scope, and zero network access during setup |
| `http_test.go` | Passive config observation to encrypted playback rewrite, identity/gzip/deflate/Brotli handling, failure replay in original encoding, metadata cleanup, budget release, key isolation/rotation/expiry, reload leases, refresh rate limits, exact `POST` `ad_break` matching with zero-read Protobuf bypass, cold UMP admission, `Content-Length`/`ETag` preservation, protocol-stage metrics, and real payload events |
| `transport_test.go` | Real H2/H3 downstream transport through the plugin wrapper, independent decryption/auth verification, and media-byte integrity with in-memory upstreams |
| `request_test.go` | Protocol-specific key selection inside the host `Observe` callback, cold/warm paths, malformed requests, budget rejection, continued uploads after early responses/errors, and separating `key_missing` from `request_unavailable` (generic `Observe` contracts live in host `component/plugin` tests) |
| `diagnostics_test.go` | Concurrent Report/Prometheus counter updates, credential-free reports, nil-metrics safety, registration-failure cleanup, `request`/`observation`/`control_candidate` units, incomplete/invalid config observations, lazy multi-control processing, auth/read/budget failures, early `Close`, zero-read/zero-budget bypass for unsupported JSON Watch and HTTP encodings, public host report exposure, and counter resets on instance rebuild independent of shared key leases |
| `latency_test.go` | Virtual-clock and channel-gate ordering for slow uploads, full-body Player waits, UMP pair authentication, and on-demand media delivery |
| `latency_transport_test.go` | Public `mitm.Load` with H2->H2 (`ServeConn` + host HTTP/2) and H3->H3 (`ServePacketConn`) loopbacks, certificate checks, rejecting H3 fallback to TCP, slow uploads, staged delays, first media payload before tail gate (cold/warm UMP, known/unknown lengths), cancellation/early close, and budget release (uses synthetic request IDs, connection-reuse counters, and final client consumption without a representation-changing test `Transform`; does not cover router transparent interception, real proxy routes, or official apps) |
| `latency_performance_test.go` | Large authenticated controls through the real host, concurrent streams sharing one downstream and one upstream connection, cancellation with an active peer, and bounded-chunk 1 MiB/32 MiB media delivery (keeps withheld control tail and paused client reader separate; pausing a reader alone does not prove flow-control credit exhaustion) |
| `ump_test.go` | Fragmented reads, terminal errors, truncation, control-part pairing, low budgets, cancellation, blocked reads, and `Close`; scaling media from 1 MiB to 32 MiB incurs zero body-buffer budget usage |
| `codec_test.go`, `memory_test.go` | Decompression length limits, unknown algorithms/invalid crypto params, buffer capacity and peak-growth accounting, accounting-record overhead, and avoiding copies of unknown embedded header values |
| `wire_test.go` | Full validation before callbacks, atomic failure, byte-preserving unknown fields, framing-inclusive limits, and direct length-delimited replacement under a single-output-buffer budget (borrowed payloads; non-nil empty payload keeps an empty field, `nil` removes it) |

### Testing plugin combinations

When testing alternate plugin sets, build a temporary config from `kaguya`'s `plugins.cfg.example`, preserve your current workspace config, and regenerate the registry for your normal selection afterward. Pure Go plugin changes do not require rebuilding eBPF or Web assets for tests. Node combinations should keep the `surge_nodejs` build tag and set `CGO_ENABLED=0`.

## Performance measurement

### Local microbenchmarks

Run from the `kaguya` directory, repeat runs, and avoid concurrent fuzzing or other heavy workloads:

```sh
direnv exec . go test ../kaguya-mitm-youtube -run '^$' -bench . -benchmem -count=3
```

- **Paths to compare**: Unmatched paths, `ad_break` JSON (rewritten vs. unchanged), Player, encrypted control parts, UMP media passthrough, and a media-copy baseline without the plugin.
- **Metadata to record**: Go version, CPU, protocol profile, control-part size, encoding, total media size, allocation counts/bytes, and first-read size.
- **Interpreting results**: Media benchmarks use in-memory readers and discard output—they measure local wrapper overhead, not router network throughput. Tiny Player/control fixtures do not represent real response sizes. Zero media body-budget usage does not mean zero Go heap allocations; compressors still carry fixed allocation and CPU cost.

### Router profiling

- **Controlled comparisons**: Compare CPU, RSS, first-frame latency, playback errors, and host metrics under identical config, device, and playback mode. Do not broaden MITM scope or change config in ways that hide costs.
- **Sample attribution**: Record the process/build identity and before/after stage counters for each profiling interval—a host Git revision alone does not identify external modules reported as `(devel)`. An interval with no relevant playback processing is a background sample, not evidence of playback-start cost. Keep CPU samples, overlapping wall-clock stages, and client-visible first-frame time separate.

### Local stage-latency simulation

Run from the `kaguya` directory with no concurrent race tests, fuzzing, or heavy load. The three commands cover (1) deterministic causal checks and real host loopback measurements, (2) concurrency regressions for connections, observers, and cancellation, and (3) large-control-part size scaling:

```sh
direnv exec . env GOPROXY=off GOSUMDB=off go test ../kaguya-mitm-youtube -run '^TestLatency' -count=1 -v
direnv exec . env GOPROXY=off GOSUMDB=off go test -race ../kaguya-mitm-youtube -run 'Test(HTTPInit|HTTPConfigObserved|HTTPColdUMP|HTTPProtocolStages|UMPFirstMedia|LatencyUMP|LatencyHostSlowUpload|LatencyHostMediaBeforeTail|LatencyHostCancellation)' -count=20
direnv exec . env GOPROXY=off GOSUMDB=off go test ../kaguya-mitm-youtube -run '^$' -bench '^BenchmarkOnesieSize$' -benchmem -count=3
```

Do not use `-race` output for speed comparisons. Fixture generation and validation always run outside the timed region.

- **Virtual clock vs. loopback baselines**: Virtual-clock tests verify event ordering only, not timing numbers. Real loopbacks separately measure direct upstream, the `host` baseline (same scope and timing wrapper, skipping only YouTube's `HTTPMiddleware`—not bypassing MITM), cold key, warm-key rewrite, warm-key unchanged, and unmatched paths. Warm keys come from a synthetic config on a separate API domain, and the media domain is warmed separately. Each stage/length pair reports the median of 3 runs; a cold connection is measured once and reported separately from a cold key.
- **Staged delays and timestamps**: The loopback upstream waits 40 ms at one of three points—response headers, control-data tail, or media tail—plus a no-delay case (this does not simulate RTT, packet loss, or bandwidth). Only upstream flushes at stage boundaries; tests never force host flushes. Relative timestamps cover `next` entry, upstream handler entry, upstream headers, middleware return, downstream headers, control prefix, complete control message, first media payload, EOF, and gate release. Complete control messages and first media payload are detected via UMP framing (not the first HTTP byte or a media frame header), and test-side decryption checks run after timing.
- **Waiting vs. computation**: Full authentication requires the control-part tail; ordinary Player waits for the full body via `Snapshot`; `config`/`log_event` observes passively without blocking middleware return. Valid UMP declares `DeliveryStreaming` on both cold and warm paths (cold keeps original length/`ETag`; warm `Transform` makes length unknown and removes stale metadata; neither infers flushing from length). Compare with identical inputs and stages—do not attribute waiting time to decryption CPU or use middleware return time to measure lazy `Body` transforms.
- **Stage metric boundaries**: Production `protocol_stage_duration_seconds` records plugin protocol work only (the host owns Snapshot and transport metrics). Overlapping stages cannot be added or subtracted to estimate CPU time. `ump_control_complete` does not imply valid authentication, and `ump_first_media_payload` marks payload returned by the reader (not a frame header or client packet receipt). Test logger hooks and the registry verify these boundaries; cold bypass must not parse extra data.
- **Message ownership in tests**: Test endpoints simulate upstream reads via `plugin.NewHostHTTPRequest` and hand responses to standard clients via `plugin.TakeHTTPResponse`. Never export and rewrap native responses in business logic to bypass body ownership, and always use the same budget for test-constructed messages.
- **`BenchmarkOnesieSize` fixture**: Measures type 25 + gzip + ads with 64 KiB, 512 KiB, or 2 MiB of fixed-seed, non-all-zero pseudorandom unknown-field padding inside a valid Player structure. `plain-B` is input plaintext and `wire-B` covers both framed UMP control parts (their ratio reflects compression). Treat this nearly incompressible fixture as a size comparison, not real YouTube compression ratios or router first-frame latency.

### Large controls, concurrent streams, and sustained media

```sh
direnv exec . env GOPROXY=off GOSUMDB=off go test ../kaguya-mitm-youtube -run '^TestLatency(LargeControl|ConcurrentStreams|SustainedMedia)$' -count=1
direnv exec . env GOPROXY=off GOSUMDB=off go test -race ../kaguya-mitm-youtube -run '^TestLatency(ConcurrentStreams|HostCancellation)$' -count=20
direnv exec . env GOPROXY=off GOSUMDB=off go test ../kaguya-mitm-youtube -run '^$' -bench '^BenchmarkLatency(Controls|Compressible|Media)$' -benchmem -benchtime=500ms -count=5
```

- **Control sweeps (`Controls`, `Compressible`)**: Compares direct, host-only, cold-key, and warm-key paths using identical inputs per `ads` value (compare the unchanged path against its own `ads=false` baseline, not an ad-bearing payload of a different size). Size names reflect unknown-field padding; `plain-B` and `wire-B` report actual plaintext and framed control lengths. The main sweep uses fixed-seed, nearly incompressible padding; a separate 512 KiB compressible case bounds that fixture choice without claiming either represents production traffic.
- **Harness and metrics (`Media` and loopback runs)**: Each benchmark warms config and connections, validates one complete response, checks physical downstream/upstream connection reuse, and builds control framing before timing. Media is generated and consumed in bounded chunks; raw `/videoplayback` and fixed-control UMP are separate workloads. Timed iterations skip independent decryption checks, full payload diffs, and budget polling. `control-ns/op` and `media-ns/op` are sample means from request start to complete control and first media payload (raw media has no control interval)—compare repeated samples rather than deriving tail percentiles from means. `body-peak-B` includes config and control allocations (not transport heap or RSS), and whole-loopback `B/op` and `allocs/op` include the synthetic client/upstream harness.
- **Concurrency and fair comparisons**: Concurrent tests assert ordering via gates rather than fixed latency thresholds: a short peer must finish while another control tail or reader stays paused, and cancellation/`Close` must leave active peers and subsequent reuse intact (provided shared connection flow-control credit is not exhausted). Keep debug/trace logs disabled during timing runs and inspect host diagnostics in separate runs. For before/after comparisons, build baseline and candidate binaries with identical fixtures and dependencies, alternate their runs, and keep profiling, `-race`, and fuzzing separate from timing.

## Real-device acceptance checklist

Synthetic offline tests cannot prove client compatibility. Before enabling the plugin on real devices, record the device, OS, YouTube app version, account, and network conditions, and verify CA trust and client admission.

1. Enable only one playback response rewriter. Test process cold start, config observation, and normal reload separately.
2. Check prerolls on ordinary videos, continuous playback, resuming long videos, seeking, and preservation of existing PiP behavior.
3. Verify playback over H2 and H3 separately (success after blocking QUIC does not prove H3 support).
4. Verify that key misses, unknown protocols, low body budgets, and midstream cancellation replay cleanly or surface real transport errors.
5. For `ad_break`, verify the actual domain, HTTP method, and response MIME separately. For JSON variants, compare midrolls, retries, and playback continuity before and after throttling. Disable other `ad_break` scripts or empty-200 rules first so their effects are not attributed to this plugin. Protobuf, Shorts, SSAI, and other listed exclusions remain out of scope.
6. Compare CPU, memory, and first-frame latency against identical traffic without the plugin, accounting for `googlevideo` connection-level MITM cost.

Deployment, router restarts, and production packet captures require separate authorization. Keep only minimal, sanitized diagnostics—never output keys or user request bodies.

## Evidence needed for unsupported protocols

Before extending protocol support, record the device OS, YouTube app version, and actual MITM host. Behavior in public client projects does not guarantee how official apps behave.

- **Protobuf `ad_break`**: Collect both ad-bearing and normal ad-free responses, preserving status codes, `Content-Type`/`Content-Encoding`, and sanitized field trees (field numbers, wire types, nesting, repetition, and only essential enum, type, or length values). There is currently no verified `adThrottled` field number or client-accepted ad-free structure, and the Player schema cannot simply be reused.
- **SABR/SSAP**: First confirm whether `POST /videoplayback` is used and identify its actual MIME/encapsulation. Then compare request structures for the same playback position before and after PREFETCH, config retrieval, and playback start—focusing on `field21`/`field24` of `VideoPlaybackAbrRequest`, plus `state(8)`, `ads_config(2)`, and `ad_cpns(1)` in `SsapPlaybackInfo` and their relationship to position/time fields. Public custom players use `RATECONTROL_CLIENT=11`, which does not prove official clients accept changing arbitrary states to `11`.

### Sanitization rules

Do not collect full HAR files, `Authorization`, `Cookies`, `clientKey`, `PoToken`, full signed URLs, watch history, or video bodies. Replace identifiers in field trees with anonymous labels that preserve relationships across observations. Keep passthrough when evidence is insufficient—never probe by deleting media segments.
