# Development and validation

## Environment

Use the adjacent dae repository's direnv/Nix development environment and `go.work`. Do not run `go mod tidy` or `go work sync` across the entire workspace. Host tests use dae's public plugin API. Local HTTP/3 tests use dae's existing QUIC implementation mapped to `third_party/quic-go` and do not require connections to YouTube.

Run from the dae directory:

```sh
direnv exec . make -C ../dae-mitm-youtube check
direnv exec . make -C ../dae-mitm-youtube fuzz FUZZTIME=30s
direnv exec . make -C ../dae-mitm-youtube bench

direnv exec . go test -race ./component/plugin/... ./component/pluginhost/... ./component/mitm ./pkg/membuffer/...
direnv exec . make check-boundaries
```

When dependencies are cached, prefix `make` or `go` with `env GOPROXY=off GOSUMDB=off` to prevent dependency downloads during validation. The Makefile defaults to `../dae/go.work`; use `GOWORK` to specify the actual workspace path.

All fixtures are self-written, and fixed test keys are for local tests only. Do not commit real client requests, production keys, authentication information, or third-party test blobs.

## Checks

- `check`: gofmt, go vet, and race tests for all packages.
- `fuzz`: Time-bounded fuzzing of ad_break JSON, Player/Watch rewriting, UMP framing and replay, and Onesie envelopes.
- `adbreak_test.go`: Replacement of only root-level boolean false, preservation of other bytes, rejection of duplicate keys and malformed documents, depth/length/budget/cancellation boundaries, and idempotence.
- `host_test.go`: Public `pluginhost.Configure + mitm.Load` composition, temporary CA, and domain/port scope; network access is prohibited during preparation.
- `http_test.go`: The path from observing configuration as responses are consumed to encrypted playback responses, encodings, failure replay, key isolation/rotation/expiry, reload leases, and refresh rate limiting; exact POST matching for ad_break, zero-read Protobuf bypass, successful identity/gzip/deflate/Brotli handling and replay in the original encoding, metadata cleanup, and budget release; cold UMP admission, length/ETag preservation, protocol-stage metrics, and real payload events.
- `transport_test.go`: Real H2/H3 downstream transport through the plugin wrapper, independent decryption and authentication checks, and media-byte verification, with upstream bodies supplied from memory.
- `request_test.go`: Protocol-specific key selection in the host Observe callback, cold/warm paths, malformed requests, budget rejection, and continued uploads after early responses/errors. Outcome assertions distinguish a real cache miss from an unavailable observation. The host's `component/plugin` tests cover generic Observe contracts for length, real errors, stop synchronization, and concurrent Close; these are not reimplemented in the plugin.
- `diagnostics_test.go`: Shared Report/Prometheus counters during concurrent updates, credential-free reports, nil-metrics operation, registration-failure cleanup, request/observation/control counting units, incomplete and invalid configuration observations, lazy multi-control processing, authentication/read/budget failures, and early Close. Known unsupported JSON Watch and HTTP encodings must pass through without response pre-reading or body-budget use. Public host composition exposes the report, and reconstructed instances reset counters independently of shared key leases.
- `latency_test.go`: Virtual time and channel gates verify slow uploads, ordinary Player waits for the full body, UMP pair authentication, and on-demand media delivery.
- `latency_transport_test.go`: Public `mitm.Load`, H2→H2 loopback through `ServeConn` and the host's HTTP/2 implementation, and H3→H3 loopback through `ServePacketConn`; certificate verification, rejection of H3 fallback to TCP, slow uploads, delayed stages, first payload before the tail gate for cold/warm UMP with known/unknown lengths, cancellation/early close, and budget release. A synthetic request ID correlates each exchange independently; connection counters distinguish actual reuse from a shared client. Delivery is observed only through final client consumption, without installing a representation-changing test Transform to signal Close. This does not cover the Router's transparent interception, real proxy routes, or official apps.
- `latency_performance_test.go`: Large authenticated controls through the real host, concurrent requests sharing one downstream and one upstream connection, cancellation with an active peer, and bounded-chunk 1 MiB/32 MiB media delivery. A withheld control tail and a paused client reader are separate cases. Pausing a reader does not by itself prove that transport flow-control credit is exhausted.
- `ump_test.go`: Fragmented reads, terminal errors, truncation, control-part association, low budgets, cancellation, blocked reads, and Close; increasing media size from 1 MiB to 32 MiB incurs no body-buffer budget usage.
- `codec_test.go`, `memory_test.go`: Decompression length limits, unknown algorithms/invalid crypto parameters, capacity and peak-growth accounting, accounting-record costs, and avoiding copies of unknown embedded header values.
- `wire_test.go`: Full validation before callbacks, atomic failure, byte-preserving unknown fields, framing-inclusive limits, and direct length-delimited replacement under a single-output-buffer budget. Replacement payloads are borrowed without mutation; a non-nil empty payload preserves an empty field, while nil removes it.

When changing plugin combinations, create a temporary configuration from dae's `plugins.cfg.example`. Preserve the current workspace configuration and regenerate the registry for the current selection after testing. Pure Go plugin changes do not require rebuilding eBPF or Web assets solely for tests. Node combinations should retain the `surge_nodejs` build tag and set `CGO_ENABLED=0`.

## Performance measurement

Run from the dae directory, measure repeatedly, and avoid concurrent fuzzing or other heavy workloads.

```sh
direnv exec . go test ../dae-mitm-youtube -run '^$' -bench . -benchmem -count=3
```

Compare unmatched paths, ad_break JSON rewrite/unchanged paths, Player, encrypted control parts, UMP media passthrough, and a media-copy baseline without the plugin. Record the Go version, CPU, protocol profile, control-part size, encoding, total media size, allocation counts/bytes, and first-read size.

Media benchmarks use in-memory readers and discard output, measuring only local streaming-wrapper costs. Their MB/s does not represent router network throughput. Tiny Player/control parts are not representative of real responses either. Zero media body-budget usage does not mean zero Go object allocations; compressors have fixed allocation and CPU overhead.

On the target Router, compare CPU, RSS, first-frame latency, playback errors, and existing host metrics using the same configuration, device, and playback mode. Do not hide implementation costs by broadening MITM scope or changing the configuration. Record the process/build identity and before/after stage counters for each profiling window; a host revision does not identify the exact sources of an external module reported as `(devel)`. A window without relevant playback processing is a background-workload sample, not evidence about playback-start cost. CPU samples, overlapping wall-clock stages, and client-visible first frames are different measurements.

### Local stage-latency simulation

Run from the dae directory. Do not run timing measurements alongside race tests, fuzzing, or other workloads. The following commands cover deterministic causal assertions and real host loopback measurements, concurrency regressions for connections/observers/cancellation, and large-control-part benchmarks, respectively. Race output is not used for speed comparisons; benchmark fixture generation and validation occur outside the timed region.

```sh
direnv exec . env GOPROXY=off GOSUMDB=off go test ../dae-mitm-youtube -run '^TestLatency' -count=1 -v
direnv exec . env GOPROXY=off GOSUMDB=off go test -race ../dae-mitm-youtube -run 'Test(HTTPInit|HTTPConfigObserved|HTTPColdUMP|HTTPProtocolStages|UMPFirstMedia|LatencyUMP|LatencyHostSlowUpload|LatencyHostMediaBeforeTail|LatencyHostCancellation)' -count=20
direnv exec . env GOPROXY=off GOSUMDB=off go test ../dae-mitm-youtube -run '^$' -bench '^BenchmarkOnesieSize$' -benchmem -count=3
```

The stage tests' virtual clock verifies event ordering only; it does not produce performance data. Real loopback measurements separately cover direct upstream access, the host without YouTube wrapping, cold keys, warm-key rewrite/unchanged paths, and unmatched paths. The `host` baseline retains the same scope and test timing wrapper, skipping only YouTube's `Wrap`; it does not bypass MITM entirely. Warm keys come from a synthetic configuration response on a separate API domain, and the media domain is warmed separately. Each stage/length combination reports the median of three real measurements. A cold connection is measured once and listed separately, not conflated with a cold key.

The loopback upstream waits 40 ms at one of three points: response headers, the control-data tail, or the media tail, with a no-delay control case. This does not simulate RTT, packet loss, or bandwidth. Only upstream flushes at stage boundaries; the tests do not force the host to flush. Reported timestamps are relative to request start and include next entry, upstream handler entry, upstream response headers, Wrap return, downstream response headers, the control prefix, the complete control message, first media payload, EOF, and gate release. Complete control messages and first media payload are consumed using UMP framing, not approximated by the first HTTP byte or a media frame header. Test-side decryption assertions run after timing.

Distinguish waiting from computation: complete authentication requires the control-part tail; ordinary Player rewriting waits for the entire response through Snapshot; config/log observes consumption without blocking Wrap. Both cold and warm paths for valid UMP explicitly declare `DeliveryStreaming`. The cold path preserves the original length/ETag, while the warm path's Transform makes the length unknown and removes invalid metadata. Neither infers flushing from length. Compare plugin costs with identical inputs and stages; do not attribute all waiting to decryption CPU time or use total Wrap time to measure lazy Body transforms.

The fixed stages in production `protocol_stage_duration_seconds` record only protocol work; the host owns Snapshot and upstream/downstream transport metrics. Stages can overlap, so adding or subtracting them does not yield CPU time. A complete-control event does not indicate successful authentication. The first-media event comes from actual payload being returned, not a frame header, and still does not mean the client received a packet. Test-side Logger hooks and the registry verify these boundaries; cold bypass must not perform extra parsing for observation.

Test endpoints simulate upstream reads through `Request.Forward()` and ultimately hand responses to standard clients through `Response.TakeHTTP()`. Do not export and rewrap native responses in business logic to bypass body ownership. Controlled messages constructed in tests must use the same budget.

`BenchmarkOnesieSize` measures only type25 + gzip + ads. Unknown fields contain 64 KiB, 512 KiB, or 2 MiB of fixed-seed, non-all-zero pseudorandom bytes while preserving a valid Player structure. `plain-B` is input plaintext; `wire-B` includes both UMP control frames, and their ratio can be used to check compression. This nearly incompressible fixture is a size comparison, not a representation of real YouTube response compression ratios or Router first-frame latency.

### Large controls, concurrent streams, and sustained media

```sh
direnv exec . env GOPROXY=off GOSUMDB=off go test ../dae-mitm-youtube -run '^TestLatency(LargeControl|ConcurrentStreams|SustainedMedia)$' -count=1
direnv exec . env GOPROXY=off GOSUMDB=off go test -race ../dae-mitm-youtube -run '^TestLatency(ConcurrentStreams|HostCancellation)$' -count=20
direnv exec . env GOPROXY=off GOSUMDB=off go test ../dae-mitm-youtube -run '^$' -bench '^BenchmarkLatency(Controls|Compressible|Media)$' -benchmem -benchtime=500ms -count=5
```

The control benchmark compares direct, host-only, cold-key, and warm-key paths with identical inputs for each `ads` value. Compare the unchanged path with its own `ads=false` baseline, not an advertising response of a different size. Size names describe unknown-field padding; `plain-B` and `wire-B` report actual plaintext and framed control lengths. The main sweep uses fixed-seed, nearly incompressible padding; a separate 512 KiB compressible case bounds that fixture choice without claiming either represents production traffic.

Each benchmark warms configuration and connections, validates one complete response, and checks physical downstream/upstream reuse. Control framing is prepared before timing. Media is generated and consumed in bounded chunks; raw `/videoplayback` and fixed-control UMP are separate workloads. Timed iterations exclude independent decryption checks, full payload comparisons, and budget polling. `control-ns/op` and `media-ns/op` are sample means from request start to complete control and actual first media payload, respectively; raw media has no control interval. Compare repeated samples rather than deriving tail percentiles from these means. `body-peak-B` includes configuration and control allocations, not just media, and is not a transport heap or RSS measurement. Whole-loopback B/op and allocations/op also include the synthetic client/upstream and correlation fixture.

Concurrent tests use gates for ordering, not fixed latency thresholds: a short peer must finish while another control tail or consumer remains paused. Cancellation and Close must preserve an in-flight peer and subsequent connection use. These assertions do not promise independence when a protocol's shared connection credit is exhausted. Timing runs leave debug/trace logging disabled; use existing host diagnostics in separate runs. When comparing production changes, build baseline and candidate test binaries with identical fixtures and dependencies, alternate their runs, and keep profiling, race tests, and fuzzing separate from timing.

## Real-device acceptance checklist

Offline synthetic tests cannot establish client compatibility. Before enabling the plugin in practice, record the device, operating system, YouTube app version, account, and network conditions, and verify CA trust and client admission.

1. Enable only one playback response rewriter. Test process cold start, observed configuration, and normal reload separately.
2. Check prerolls on ordinary videos, continuous playback, resuming long videos, seeking, and preservation of existing PiP behavior.
3. Observe playback actually using H2 and H3 separately. Success after blocking QUIC is not evidence of H3 support.
4. Verify that key misses, unknown protocols, low body budgets, and midstream cancellation still replay correctly or report real transport errors.
5. For ad_break, check the actual domain, method, and response MIME separately. For JSON variants, compare midrolls, retries, and playback continuity before and after throttling. Disable other ad_break scripts or empty-200 rules before testing; do not attribute their effects to this plugin. Protobuf, Shorts, SSAI, and other listed exclusions remain outside the corresponding supported scope.
6. Compare CPU, memory, and first-frame latency against identical traffic without the plugin. Account for googlevideo's connection-level MITM cost.

Deployment, Router restarts, and production packet captures require separate authorization. Retain only necessary, sanitized diagnostic information; do not output keys or user request bodies.

## Evidence needed for unsupported protocols

Before extending support, record the device operating system, YouTube app version, and actual MITM host. Client behavior in public projects does not guarantee the target app's protocol behavior.

- **Protobuf ad_break**: Requires both responses with ads and normal ad-free responses, preserving status codes, Content-Type/Encoding, and sanitized field trees: field numbers, wire types, nesting, and repetition, with values limited to necessary enums or type/length information. There is currently no reliable `adThrottled` field number or client-accepted ad-free message structure; the Player schema cannot simply be reused.
- **SABR/SSAP**: First confirm whether `POST /videoplayback` is used and identify the actual MIME/encapsulation. Then compare request structures for the same playback position before and after PREFETCH, configuration retrieval, and playback start. Focus on field21/24 of `VideoPlaybackAbrRequest`, and the presence of state(8), ads_config(2), and ad_cpns(1) in `SsapPlaybackInfo` and their relationships to position/time fields. Public custom players use `RATECONTROL_CLIENT=11`; this does not prove that arbitrary official-client states can be changed to 11.

Full HAR files, Authorization, Cookies, clientKey, PoToken, complete signed URLs, watch history, and video bodies are not needed. Replace identifiers in field trees with anonymous labels that preserve relationships across observations. Keep passthrough when evidence is insufficient; do not probe by deleting media segments.
