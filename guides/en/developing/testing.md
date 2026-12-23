# Testing and E2E

This page documents repository-level test harnesses. Ordinary Go unit tests
still run according to the changed scope. Suites that require a build tag,
Docker, live providers, or human judgment must be started explicitly and must
not be reported as passing when they were not run.

## CI scope

Pull requests, pushes to `main`, and manual dispatches of
[CI](https://github.com/GizClaw/gizclaw/blob/main/.github/workflows/ci.yml)
run compilation, unit tests, and host-native integration. CLI builds run natively
on Linux amd64 and arm64. Integration services use native PostgreSQL 16 with
`pg_partman 5.5.0` and a native Redis primary/read-only replica. Root Go and race
suites require no cloud credentials or live model calls. Ordinary CI runs no
Docker E2E.

Docker harnesses remain available for explicit local execution; ordinary Go and
race suites keep their native regressions. ClickHouse remains a supported
storage/metrics backend; run its tests manually against a provisioned service.
E2E and quality evaluations that need an online database, real model calls, or
provider credentials also run explicitly on the local host, outside CI.

Before committing changes to a service integration or Docker harness, run the
corresponding local tests for the affected behavior. Keep these heavier checks
outside ordinary push/PR CI. Record failures and unavailable prerequisites;
checks that were not run must not be reported as passing.

The separate release-tag workflow still builds and tests release artifacts using
containers.

E2E entrypoints that build the GizClaw CLI install the locked Node workspaces
and build the embedded console before Go compilation, including container builds.
No manual asset or manifest copy is required; standalone build prerequisites are
documented in [Monitor](monitor).

## Test layout and native entrypoints

Repository harnesses use this layout. Unit and integration tests that need
package-private access stay beside the implementation under `cmd/`, `pkgs/`,
and `sdk/`.

```text
tests/
├── integration/
│   ├── store/
│   ├── sdk/
│   ├── terraform/
│   └── audio/
├── clients/           # js/, cgo/, flutter/, setup/
├── evaluation/locomo/
├── testsupport/       # shared test helpers and service startup scripts
├── gizclaw-e2e/
├── genx-e2e/
└── giznet-e2e/
```

The three `*-e2e` suites remain self-contained manual harnesses. Shared SDK
clients and their setup live under `tests/clients/`; native Terraform fixtures
and their entrypoint live together under `tests/integration/terraform/`.
Reusable test helpers and service startup scripts, including coturn, belong under
`tests/testsupport/`. Fixed input files and samples stay in the owning suite's
`testdata/` directory.

Run native integration from the repository root:

```sh
bash tests/integration/store/run_native.sh postgres
bash tests/integration/store/run_native.sh redis
bash tests/integration/sdk/run_admission_tests.sh
bash tests/integration/sdk/run_workspace_list_tests.sh
bash tests/integration/sdk/run_device_management_tests.sh
bash tests/integration/terraform/run_tests.sh
```

The Store entrypoint requires the selected backend's existing DSNs:
`GIZCLAW_TEST_POSTGRES_DSN` for PostgreSQL, or `GIZCLAW_TEST_REDIS_DSN` and
`GIZCLAW_TEST_REDIS_READ_DSN` for Redis. It does not provision services, Docker,
or cloud resources. SDK and Terraform entries start native local Server fixtures
and require their language/build tools. CI invokes these same entrypoints.

## Device errors from Model request bindings

```sh
go test -count=1 -run '^TestModelRequestBindingsGiztest$' ./cmd/internal/server
```

`testdata/model-request-bindings/lifecycle.giztest.yaml` runs through real Server,
Edge, WebRTC, Telemetry, SQL and Eino. Missing, deleted and null required values
must deliver a safe error EOS to the device connection without calling the local
model protocol fixture. Later turns recover after telemetry arrives and use
updated headers. A fixed-only conversation succeeds before any KV telemetry;
the actual HTTP request contains the fixed target hostname and protected credential
header while preserving upstream Authorization. Later turns combine fixed and
Runtime headers without inserting their values into the model request body.
A provider SSE refusal that echoes proxy credentials still delivers only a safe
`MODEL_PROVIDER_ERROR` EOS to the device.
Missing or null optional values omit the header; present values
of the wrong type still prevent requests. Every failing turn has a deadline, so
silence cannot pass. Only the upstream model is replaced by a fixture.

`peer_stream.expect_terminal_error` checks literal `code`, `message`, `label` and
`retryable` values for a single text, push-to-talk or realtime input turn with
terminal completion. Results and evidence retain the actual nonempty stream ID
and EOS under `terminal_error`. Success, timeout, a different error or no error
fails. This assertion cannot require successful text/audio or combine with
interruption, reply observation, persistent sessions or History waiting. Payload carried by the
error EOS still counts toward text and audio assertions.

Set `GIZCLAW_BINDING_EVIDENCE` to retain reports and replay. This regression proves
delivery to the device connection; H106 firmware UI and spoken error handling
require separate device qualification. It runs with ordinary Go tests, without
cloud credentials or live model calls.

## Native two-turn Prompt History over model HTTP

```sh
go test -count=1 -run '^TestNativePromptPreservesTwoTurnModelHistory$' ./pkgs/gizclaw/services/ai/workflow/agents/eino
```

Two fixed inputs run through the native Eino Graph, production Eino/GenX adapter and a local HTTP/SSE model fixture. The regression checks system instructions, previous user/assistant ordering, the current user last, delivered model output and configured completion-token limits. State and Memory use controlled fixture stores; no provider credentials are required. This verifies message and History contracts.

## Doubao ASR bare cancel and packet-wait timeout Giztest

```sh
go test -count=1 -run '^TestDoubaoASRPacketWaitTimeoutGiztest$' ./cmd/internal/server
```

Real Server, Edge, WebRTC, AudioDock, `doubaoasr` + Doubao SDK, Eino, and `giztest` run the three scenarios under `tests/gizclaw-e2e/testdata/doubao-asr-timeout/` against a local loopback WebSocket/HTTP protocol fixture without cloud credentials or Docker:

- `ptt-bare-cancel.giztest.yaml`: sends push-to-talk audio followed by `peer_stream.cancel_input: true` (bare control-only canceled EOS without audio EOS) and verifies the ASR socket closes before its timeout guard fires, no assistant reply or error is emitted, and a follow-up push-to-talk turn succeeds on the same runtime.
- `realtime-interim-timeout.giztest.yaml`: emits an unconfirmed realtime interim hypothesis followed by provider code `45000081` and verifies the interim closes cleanly, ASR reopens on the same input stream, and the definite transcript and reply complete without failing Eino or restarting the runtime.
- `ptt-uplink-stall.giztest.yaml`: commits a definite push-to-talk utterance mid-turn, injects provider code `45000081` before audio EOS, and verifies ASR reopens without duplicate BOS, preserves the `doubao asr: attempt failed` WARN diagnostic, delivers the combined turn reply, and handles a follow-up turn on the same runtime.

Set `GIZCLAW_DOUBAO_ASR_TIMEOUT_EVIDENCE` to retain reports. The regression has no build tag and runs in ordinary Go and race suites.

## Docker image sources

Go, Runtime and Mem0 build bases, release package-validation containers, and
local Docker E2E services default to the GizClaw DCDN Registry at
`gizcr.gizclaw.com`. Image paths include the upstream registry:
Docker Hub official images use `docker.io/library/`, and organization images
use `docker.io/<organization>/`. For example:

```text
gizcr.gizclaw.com/docker.io/library/ubuntu:24.04
gizcr.gizclaw.com/docker.io/livekit/livekit-server:v1.13.6
```

Existing versions and upstream SHA256 digests are retained. Server, Edge, Mem0
and test fixtures build from the current checkout. `GIZCLAW_E2E_DOCKER_BASE_FROM`
and `PYTHON_BASE_IMAGE` explicitly override the base image to pull.

### Doubao ASR recovery Docker Giztest

```sh
bash tests/gizclaw-e2e/run_asr_recovery_tests.sh
```

This lane first checks nine real SDK/transformer turns against the local WebSocket fixture, then starts isolated Docker Server/Edge/Giztest without cloud credentials. A disposable build overlay changes only provider wiring: the real `doubaoasr` transformer and Doubao SDK connect to a process-local loopback WebSocket fixture, while Eino Script and valid Opus fixtures supply deterministic replies. The eighth PTT input returns `55000000`; replacement PCM must hash identically to the original eighth recording. Nine sequential question numbers, one transcript/reply each, eighteen History entries, and the ninth turn prove recovery does not restart the Workflow or duplicate committed turns. Transformer regressions separately cover continuous ASR recovering its eighth utterance after seven committed utterances within the same provider session, then continuing the ninth.

The Server explicitly uses a WARN threshold. The runner checks the original error and correlated `retry=1` start/success, distinct local/upstream IDs, and absence of output-consumer or assistant-route failures. Logs, Giztest reports, and source hashes remain in ignored `.testbench/asr-recovery-*`. The local Go base compiles the protocol preflight and binaries; read-only mounts run Server, Edge, and Giztest from that same base, and the manifest records the binary digest. Cleanup removes only this Compose project, compiler container, and runtime state; the base and Go cache are reused. This is local protocol/Server integration evidence, not cloud-provider or physical-device acceptance.

## Last source address Docker Giztest

`bash tests/gizclaw-e2e/run_peer_address_tests.sh` builds an isolated Server, Edge,
and Go Giztest runner from the current checkout. Real Badger and SQLite retain
identity and runtime state; no model credentials are needed. The same
`testdata/peer-address/runtime.giztest.yaml` runs against the direct Server and
Gateway; business HTTP uses the public Edge ingress in both cases. It checks
matching online RPC/HTTP addresses, same-identity reconnects,
and offline Admin reads after runner exit. The temporary Peer name retains the
last online RPC address as a checkpoint, so offline assertions compare the
exact value rather than accepting any nonempty address.

The expected IP is the runner's actual Docker network address and must differ
from the Edge address. The Gateway cannot substitute its own address. The lane
then restarts only the Server, retains the original Badger/SQLite data, and
checks both offline addresses without registering devices or reseeding resources.
Any failed or skipped Giztest step fails acceptance. Reports and container logs
remain under ignored `.testbench/peer-address-*`; cleanup removes this Compose
project, its dedicated image, and runtime identities while retaining the base
image and build caches. This is local Docker protocol and persistence evidence,
not physical-device or production qualification.

## Isolating audio timing tests

CI runs the complete root-module and race suites with one package at a time, preserving every test and its timing limits:

```sh
go test -count=1 -p 1 ./...
go test -race -count=1 -p 1 ./...
```

Giztest's `audio_pacing.max_interval_ms` uses the real monotonic clock at PeerStream reads, including local sender and receiver goroutine scheduling delays. Concurrent compilation, encoding and other tests can deprive a healthy 20ms audio loop of CPU, so the interval alone cannot establish a Provider stall. `underruns` separately replays client consumption with a 500ms prebuffer, distinguishing a packet-gap violation from exhausted playback buffering.

`audio_integrity.violation_reasons` counts invalid logical boundaries such as missing stream IDs, duplicate starts or ends, starts after an end, and payload or end markers without a start. EOS and RTP use independent transports. The Go SDK ignores raw tail packets after EOS and before the next audio BOS; Giztest also ignores payload-only audio chunks for a known-ended stream. `audio_integrity.ignored_post_eos_packets` counts packets ignored by the SDK and Giztest during the current operation's observation window. This is normal receiver accounting and does not increase `violations`. Ignored packets do not enter the audio digest, playback, pacing or response count. Unknown streams without BOS, duplicate boundaries and malformed control chunks still fail; existing timing and underrun limits remain in force.

The dedicated functional regression runs `tests/gizclaw-e2e/testdata/peer-audio/post-eos.giztest.yaml` over a real local WebRTC connection. The fixture waits for the Go SDK's `Next` to deliver audio EOS before sending two late RTP packets, then confirms within a bounded deadline that the SDK ignored both packets before sending text EOS or starting the next turn. Normal reception and reception with the first RTP tail delayed beyond the reply-observation window run the same assertions. The first step asserts an ignored count of 2 and verifies that the delivered digest, playback and response count contain only valid audio. The second step reuses the same PeerStream, verifies that a fresh BOS resumes delivery, and checks operation-local ignored accounting. This case requires no model or Provider credentials and uses an observed boundary rather than random network reordering or sleeps to establish the order.

```sh
go test -count=1 -run '^TestPeerStreamPostEOSWebRTCGiztest$' ./cmd/internal/commands/giztest
```

Integrity checks apply to delivered logical audio. Sound distortion and voice timbre require separate measurements.

`audio_integrity` retains every observed audio stream, including naturally interrupted prefixes. Kept-reply text, bytes and pacing for a single-input regression exclude naturally interrupted prefixes. Explicit `interrupt_after` probes retain the prefix already received before their planned interruption and exclude later stale payload. The eight-turn realtime functional case requires one kept complete reply per turn, paired text/audio EOS, all observed audio streams closed, maximum active count one and zero violations. Natural VAD may create multiple serial audio streams. The existing 101-packet, p95 30 ms, maximum 100 ms, zero-underrun and buffer limits remain unchanged.

`audio_pacing.max_interval_started_at` records the UTC start of the largest packet gap, allowing correlation across sessions and Server logs to identify simultaneous stalls.

The TTS protocol fixture schedules packets against cumulative media deadlines. After a delayed wakeup it emits overdue frames instead of resetting a relative timer and carrying the delay into later audio. Explicitly injected 900ms stalls must still fail the original timing assertions. Real-provider and physical-device qualification remain separate.

### Original-audio Docker Giztest with text dependencies

```sh
bash tests/gizclaw-e2e/run_native_audio_functions_tests.sh
```

The entry reads `tests/gizclaw-e2e/.env`, or `GIZCLAW_E2E_CREDENTIAL_FILE`, and runs real Doubao Seed 2.1 Lite original-audio input with thinking disabled through isolated local Docker Server and Edge routes. Each route exercises pre-response and post-response text dependencies. A `completion: first_response` probe drains output during input transmission and checks first text within 2 seconds and first audio within 3 seconds, measured after sending input. A separate Workspace then completes two turns with different recordings, requires the `model` input path, checks EOS and audio integrity, compares exact per-turn transcripts and replies with History, and downloads user and reply audio.

Reports retain pacing and underrun observations. Each combination runs independently and contributes its exit status. Ignored `.testbench/native-audio-functions-*` evidence contains source hashes, binary and image identity, reports and replay; the entry cleans its Compose project, private authentication and task CLI. Deterministic delay/cancellation regressions and script-content assessment retain their own gates.

## Shared History query load

```sh
bash tests/gizclaw-e2e/run_history_query_tests.sh .tmp/history-query-evidence
```

The entrypoint accepts only loopback PostgreSQL 17 with `pg_partman 5.5.0` installed in schema `partman` and `max_connections=300`. Seed 7919 prepares 930,000 column-based messages across 31 expiration-day partitions and 1,000 conversations. It then runs 160 readers, four writers, 32 shared-pool probes, and eight real WebRTC Giztest sessions under background database traffic.

Evidence includes source hashes, fixture information, actual SQL, indexes, `EXPLAIN (ANALYZE, BUFFERS)`, query/write latency, pool waiting, Giztest reports and `summary.json`. Large loads are opt-in; ordinary CI runs smaller functional/migration regressions. The synthetic `gzc_history_query_*` schema is retained for inspection. Results do not qualify production attribution, remote models or physical-device capacity.

## PostgreSQL run-state and input permissions

```sh
npm ci && npm run build:console
git lfs pull --include 'third_party/audio/prebuilt/*/<os>-<arch>/**'
bash tests/gizclaw-e2e/run_run_state_tests.sh
```

Replace `<os>-<arch>` with the host platform. This entrypoint requires Go, Docker, Python 3 and OpenSSL. It provisions the repository-pinned PostgreSQL 17/pg_partman image with 4 CPU, 1 GiB RAM, 256 MiB tmpfs, 300 connections, loopback-only access, TLS and SCRAM. It reads no cloud provider credentials or deployment state. Deterministic ASR consumes real uplink audio, an Eino Graph echoes text, and TTS produces valid Opus. Server, WebRTC, Go Giztest, PostgreSQL runtime/metadata and the permission path use the tested implementation. Temporary schemas, Server, Peers and the invocation's container are cleaned up; evidence remains under ignored `.testbench/run-state-*` or the directory supplied as the first argument.

By default 64 distinct public keys each complete initial voice input, a 12-second background refresh window, another voice turn and voice after selecting a second Workspace. `GIZCLAW_TEST_RUN_STATE_CONCURRENCY` accepts 2–128. `GIZCLAW_TEST_RUN_STATE_SETTLE=70s` extends observation after load to check default idle-session reclamation and goroutine convergence. The production two-second permission budget and five-second refresh interval remain unchanged. Scenarios require text/audio EOS and nonempty audio; database failures continue to reject input.

The same binary runs `natural` without injection, then a `slow-connect` causal control. The latter warms a concurrent burst before a TCP proxy adds 2.5 seconds to new sessions before TLS/authentication. Established sessions, SQL and cancellation connections are unaffected. This control demonstrates the interaction of connection reuse and establishment tails; it does not estimate production latency, capacity or regional differences.

`GIZCLAW_TEST_RUN_STATE_BASE_REF=v0.29.4` compiles only that ref's `newPostgreSQL` factory as the baseline, keeping the rest of the source and harness identical. It is not a full old-release run. Save baseline and fixed runs in different directories; the negative baseline control can exit nonzero. Reports preserve source, binary SHA-256, actual documents, every step/finalizer, permission-stage logs, DBStats/goroutine samples every 20ms, PostgreSQL backend/lock samples, `pg_stat_statements` and driver connection/SQL/Rows/Tx timing. The driver observer preserves pq's current `Driver.Open` contract without replacing SQL or timeout results. `analysis.json` separates failing tasks from repeated log records. No sampled lock waits does not prove none occurred.

With an existing local `GIZCLAW_TEST_POSTGRES_DSN` configured with `max_connections=300`, run reuse, capacity waiting, cancellation, Rows/Tx return and idle reclamation regressions. The reuse regression holds all 128 default-pool connections simultaneously, then checks that later bursts reuse the same PostgreSQL backends:

```sh
go test -tags=store_e2e -count=1 -run '^TestPostgreSQLPool' ./tests/integration/store
go test -count=1 -run '^TestPostgreSQLInputPermission' ./pkgs/gizclaw
```

The permission regression uses real PostgreSQL and a deterministic Social binding resolver to check ordinary voice boundaries, background SFU revocation, and fail-closed behavior/recovery under a real table lock. It does not qualify real SFU media forwarding, remote models or physical devices.

### Native structured-control Docker Giztest

```sh
bash tests/gizclaw-e2e/run_native_structured_output_tests.sh
```

This lane uses the same isolated Docker lifecycle as the native-audio function
tests. A hidden Lite node receives original audio and ordered History, returns
a native JSON-schema object, and hands control to a normally streamed Lite
reply node. Both models disable thinking. The control Model enables JSON output
and disables function-call fallback, so unsupported native audio/schema
combinations fail rather than taking a different provider path.

Four cases cover Server and Edge: each runs the unchanged 2s text/3s audio
first-response probe and a fresh two-recording conversation with reload, a long
second recording, exact ordered History, downloadable recordings, EOS and audio
integrity. Control JSON is not declared as a Graph output. The fixture reuses
the existing two State fields; it does not provide fixed dialogue answers.
Packet spacing and underruns remain observations. Evidence and cleanup use the
runner's ignored `.testbench/native-audio-structured-*` directory; no deployed
cluster is modified. Provider quality and the Li Bai 23-round content review
remain separate acceptance work.

## PostgreSQL History concurrency and retention

Use isolated PostgreSQL 17 with `pg_partman 5.5.0` in schema `partman`, `max_connections=300`, and `GIZCLAW_TEST_POSTGRES_DSN`:

```sh
go test -tags=store_e2e -count=1 -run '^TestPostgreSQLHistory' ./tests/integration/store
go test -count=1 ./pkgs/store/memory ./pkgs/gizclaw/services/ai/workspace
go test -count=1 -run '^TestPostgreSQLHistory' ./cmd/internal/server ./pkgs/gizclaw
```

Regressions cover cross-partition identity, atomic conflicting batches, independent-message progress, retention without writes, Workspace import, original audio references, rollback and source deletion. `TestPostgreSQLHistoryGiztest` uses real Server/WebRTC, eight Workspaces and 96 writers with eight records each; a trigger adds 30ms per row. A deterministic Graph preserves the two-second first-text, EOS, persistence and cleanup assertions without remote models.

The default Docker Giztest stack uses real self-hosted GizClaw Mem0 with pgvector.
Server and Mem0 share one PostgreSQL instance using separate databases and
non-superuser roles. `bash tests/gizclaw-e2e/run_mem0_tests.sh` runs real model
extraction, semantic vector recall, independent policy reload, Peer/Workspace
isolation and cleanup through Server and WebRTC RPC. This real-model regression
is started explicitly on the local host and is not part of GitHub Actions. It
uses the local E2E credential file and does not use Mem0 Cloud quota. Compose
waits for service readiness and cleans its own containers,
volumes and network on exit.

The shared `docker/compose.memory.yaml` keeps temporary PostgreSQL data in a
bounded 2 GiB tmpfs. PostgreSQL still runs with `fsync` and `synchronous_commit`
enabled; this functional fixture tests SQL, role isolation and vector behavior
without depending on host virtual-disk synchronization latency. Its data is
discarded when the PostgreSQL container stops, so it does not qualify recovery
across database-container removal or storage durability.

`mem0-self-hosted.batch.giztest.yaml` submits user input and assistant output
through one real Eino `memory_observe` node, asserting two recalled facts before
and after reload and empty recall from another Workspace and Peer. A deterministic
Eino Starlark node produces the answer; Mem0 SDK, embedding and PGVector are real.
The same runner tests a lost committed HTTP reply, six independent adapters
retrying concurrently, payload conflicts, authentication, delete and purge.
Python integration injects failure before the second real candidate write, then
uses three fresh processes to resume against real embedding/PGVector. Final
cleanup checks both the vector collection and observation reservations are empty.

## API key and device identifier limits

`bash tests/gizclaw-e2e/run_resource_limit_tests.sh` builds all four runners and executes the complete resource-limit lane.

`go test ./cmd/internal/server -run 'TestAPIKeyLimitGiztestGo|TestIdentifierLimitGiztestsGo' -count=1` starts a real Server and Edge on temporary state. The shared `server.api_key.limit.giztest.yaml` scenario verifies rejection of the eleventh key with RPC `RESOURCE_EXHAUSTED`/`API_KEY_LIMIT_REACHED` and HTTP `409 API_KEY_LIMIT_REACHED`, unchanged counts after rejection, independent owner quotas, and restored capacity after revocation. Giztest's `expect_error.reason` compares the structured RPC reason exactly; a matching code with a missing or different reason also fails.

The three Go Giztests in `tests/gizclaw-e2e/testdata/identifier-limits/` cover the combined SN/IMEI limit, a full SN reverse index, and a full IMEI reverse index. Devices report identifiers through the real WebRTC SDK. The fixture only resolves the test key's owner and forwards refresh/get over authenticated Admin HTTP; it never creates an error response. Scenarios require the real handler's corresponding 409 error, no identifiers written to the source record, and a still-usable device ping.

Go, JavaScript, C, and native Flutter execute the API key scenario. `TestAPIKeyLimitSDKGiztests` uses the `gizclaw_sdk_e2e` build tag and requires `GIZCLAW_LIMIT_C_RUNNER` and `GIZCLAW_LIMIT_FLUTTER_RUNNER` to name built runners. Missing runners or skipped steps fail. The SN/IMEI Admin fixture belongs to the Go lane; the device control C SDK does not provide Admin APIs.

## Real WebRTC Peer blocking regression

`go test ./cmd/internal/server -run '^TestPeerBlockedSDKWebRTC$' -count=1 -v`
uses temporary SQLite state, a real Server, Go SDK WebRTC, and Admin HTTP to
verify concurrent RPC stream opening and online block disconnection, blocked-key
reconnect rejection, and successful reconnect/ping after approve. It covers omitted `peer-admission`
(default open) and registration-token mode; the latter also requires handshake
`peer_forbidden`. It has no build tag and runs in normal Go CI without an AI
provider, external credentials, or Docker.

## Live Doubao low-latency Giztest

Set a real `GIZCLAW_E2E_VOLC_ARK_API_KEY`, then run:

```sh
GIZCLAW_E2E_DOUBAO_FAST_MODEL=doubao-seed-2-1-lite-260915 \
GIZCLAW_E2E_SERVICE_TIER_REPORT_DIR="$(mktemp -d)" \
  go test -tags=gizclaw_provider_e2e ./cmd/internal/server \
  -run '^TestDoubaoServiceTierGiztest$' -count=1 -timeout=5m -v
```

The test creates a Credential, Volc Tenant, `service_tier: fast` Model, Eino Workflow, RuntimeProfile, and RegistrationToken through Admin HTTP. It starts a real Server with temporary state and runs three WebRTC text turns from `testdata/doubao-service-tier/fast.giztest.yaml`. The default model is `doubao-seed-2-1-lite-260915`; `GIZCLAW_E2E_DOUBAO_FAST_MODEL` can select another Model ID or Endpoint ID with low-latency service enabled.

A transparent observer forwards requests to the real Ark HTTPS API without replacing upstream responses. All three turns must return the expected text and EOS, request `fast`, receive HTTP 200, and report actual upstream execution as `fast`. A fallback to `default` or an absent tier fails acceptance. The report directory contains redacted `giztest.json` and `ark-tiers.json` with only tier, status, timing, token metadata, and failure codes. Missing credentials fail explicitly. This test incurs real provider usage and is excluded from ordinary Go tests without the build tag.

## RegistrationToken admission and lifecycle

```sh
bash tests/integration/sdk/run_admission_tests.sh
```

This fixed lane starts a real Server over temporary SQLite state with `peer-admission: registration-token`, provisions an administrative Peer, and creates resources through Admin HTTP. It needs no AI credentials or Docker. Go, Node, protoc, and Flutter are required; a missing runner fails. Linux requires a graphical session, `libpulse-dev`, and a running PulseAudio device for Flutter WebRTC initialization. CI starts a PulseAudio null sink, makes its monitor the default source, and runs the same script under `xvfb-run -a`.

The Go, JavaScript, Flutter, and C Giztest runners encode `registration_token` as an SDK credential during initial signaling and call `server.register` after connecting. Reconnect reuses the public key without a handshake credential. Documents can override signaling with `clients.<name>.admission_credential: {version, type, value}`; value supports variables and registration_token retains its registration RPC meaning.

The successful document under `tests/gizclaw-e2e/testdata/admission/` covers new registration, idempotent repeats, credential-free reconnect after exhausting capacity, and repeated registration. Negative documents and disabled/expired/exhausted resources require both runner failure and exactly one real Server `403 peer_forbidden` response. Startup failures, missing requests, and skipped documents do not pass. A standalone Go SDK case lives in `tests/gizclaw-e2e/go/admission/`; giznet WebRTC e2e additionally checks custom generic type/version values.

The Native SDK Integration CI job runs the complete lane. Ordinary Go tests run the Go Giztest scenarios. PostgreSQL Integration runs `TestPostgreSQLRegistrationTokenLifecycle`, covering old-schema migration, editable limits, idempotence, and independent connections racing for the last slot. SQLite runs equivalent lifecycle and independent-connection concurrency tests.

### Concurrent RegistrationToken activation

```sh
npm ci && npm run build:console
git lfs pull --include 'third_party/audio/prebuilt/*/<os>-<arch>/**'
bash tests/gizclaw-e2e/run_registration_load_tests.sh
```

Replace `<os>-<arch>` with the host platform, such as `darwin-arm64` or `linux-amd64`. This entry requires Go, Docker and Python 3, with no model credentials. It pins PostgreSQL 17 and Redis 8.4.6 by digest, limits them to 2 CPU / 1 GiB and 1 CPU / 256 MiB respectively, and sets PG `max_connections=300`. Server/Go Giztest defaults to `GOMAXPROCS=8`. Cleanup removes only this run's containers and volumes. Evidence remains in ignored `.testbench/registration-*`, or the directory supplied as the first argument.

PG defaults to a Docker volume. `GIZCLAW_TEST_REGISTRATION_PG_TMPFS=1` selects a 256 MiB memory filesystem within the same 1 GiB container limit to isolate lock behavior from long host disk stalls. It does not measure disk persistence performance. Before/after comparisons must use the same storage option and retain `settings.txt` and `containers.json`.

`GIZCLAW_TEST_REGISTRATION_CONCURRENCY` selects 2–128 distinct public keys, defaulting to 64. The fixture starts the production Server with an isolated SQL schema and Redis prefix, provisions Profile/Token resources over Admin HTTP, and uses Go Giztest over real WebRTC for registration and four retries per public key. Signaling still uses registration-token admission. The fixture serializes signaling HTTP requests to respect the policy's concurrent same-token lookup rejection, then releases all registration RPCs through an HTTP rendezvous. RPC timing excludes setup and rendezvous and does not represent unrestricted handshake burst capacity.

Cases cover a shared token, independent tokens, a shared token with 20,000 existing activations, shared/independent tokens with a fixed 20 ms owner-write delay, and a limited token whose exhausted capacity still permits retries. The delay is a lock-scope diagnostic, not a production latency prediction. Limited tokens still serialize capacity checks; unlimited-token throughput does not describe that path. Each case verifies activation and owner counts and saves generated Giztest documents, reports, errors, PG activity and blocking PIDs sampled every 10 ms, `pg_stat_statements`, container settings, binary SHA-256 and source information. Summaries include throughput, p50/p95/p99, sampled waiters and transaction age. Sampled query age is not exact cumulative PostgreSQL lock-wait time; missing a wait in samples does not prove it never occurred.

`TestPostgreSQLRegistrationIndependentProgress` holds one owner's row in an external transaction and requires a different owner sharing the token to commit. Limited tokens and same-owner retries provide serialization controls. Other `TestPostgreSQLRegistration*` cases use actual blocking PIDs to coordinate last-slot races, limits added while waiting, both orders of token update/delete races, and cancellation rollback. They use `GIZCLAW_TEST_POSTGRES_DSN` and independent service instances. SQLite lifecycle and concurrency coverage remains part of ordinary `go test`.

### Docker admission and blocking

```sh
bash tests/gizclaw-e2e/run_admission_docker_tests.sh
```

This fixed lane enables `peer-admission: registration-token` in an isolated Compose
project. `docker/docker-compose.admission.yaml` runs Server and two Edges using the
standard Server template, without TURN, Redis, LiveKit or provider services. It
neither reads nor mounts the provider `.env`, and omits SFU configuration and
provider resource initialization. No model calls or AI credentials are needed.
The lane uses the advertised Server TCP ICE listener; relay behavior is outside
its acceptance scope. The standard `run_tests.sh` keeps its original Compose file,
credential preflight, resource initialization and default `open` behavior.
Admission sets `PREBUILD_CLI=1` to compile the CLI once during image construction;
all three services reuse the existing prebuilt entrypoint. This keeps cold builds
outside readiness checks on small local runners. Standard images still build at
startup by default. Failures print the tail of all three service logs before
project-scoped cleanup.

The entrypoint registers the configured Admin identity through Edge, then uses the
direct-Server admin CLI context. This is the existing Edge logical-connection boundary,
not an admission exemption for the Admin key; every tested device connects directly
to Server. CLI JSON commands create a RuntimeProfile and independent valid, disabled,
expired and single-activation tokens per runner, and check activation counts. CLI
administration exercises the deployed management surface without Terraform state;
the tests never write directly to a database.

Docker and in-process lanes share the `testdata/admission/` documents and the
`admissiontest` Go driver. It forwards real HTTP/signaling responses. Negative cases
require both a failed runner report and exactly one Server `403 peer_forbidden`;
unrelated connection failures and skipped documents cannot pass. The block document
first completes registration, RPC, API-key creation and a real HTTP self lookup.
Before releasing that response, the driver issues Admin block and checks that the
online Peer becomes blocked/offline. A disconnect document calls RPC on the old
connection and requires an explicit connection-closed error; timeouts cannot pass.
The Flutter SDK propagates mandatory event-session closure before native cleanup
and shares one Peer close operation with caller cleanup. The runner uses the SDK
close helper for cleanup/reconnect; Linux native execution verifies this ordering. The rejection case requires
`peer_forbidden` on reconnect with the same public key. The recovery case approves the blocked Peer
and verifies credential-free reconnect and app-config RPC with that same key.
Orchestration follows real requests without adding DSL operations, fixed sleeps or
an overall fallback deadline. Existing Go/C ICE establishment retries remain valid;
reconnect offers are counted relative to the block checkpoint, while forbidden
handshakes still require exactly one refusal.

Local execution requires Docker and all tools needed by the in-process lane.
On Linux, use Xvfb and a PulseAudio null sink for the Flutter runner. This Docker
lane runs explicitly on the local host, outside ordinary CI. The entrypoint
always creates its own `GIZCLAW_E2E_DOCKER_PROJECT` and env file. On success,
failure or interruption, `setup/docker-compose-down.sh` removes only that
project's containers, networks, volumes and runtime state.

For manual stack startup, use
`bash tests/gizclaw-e2e/setup/docker-compose-up.sh --admission`. This starts the stack
without provider fixtures; the lane above owns Admin bootstrap and full acceptance.
The ordinary stack also accepts `GIZCLAW_E2E_PEER_ADMISSION=registration-token`, but
requires Admin provisioning. This switch governs Server signaling only and does
not protect client handshakes terminated at Edge.

The base-image builders in `setup/docker-compose-up.sh` and `setup/build-linux-cgo.sh`
share `setup/docker-base.sh`. Unset source overrides preserve `Dockerfile.cn.base`'s
CN defaults and existing CN image tag. Overrides use a separate `custom-base` tag
and always evaluate the Docker build, so a cached CN image cannot hide changed
sources; Docker layer caching still applies. `GIZCLAW_E2E_DOCKER_BASE_IMAGE` can
select an explicit output tag. For local execution with Ubuntu from DCDN and
the package sources below, APT selects `APT_MIRROR` on amd64 and
`APT_PORTS_MIRROR` on arm64:

```sh
GIZCLAW_E2E_DOCKER_BASE_FROM=gizcr.gizclaw.com/docker.io/library/ubuntu:24.04 \
GIZCLAW_E2E_APT_MIRROR=http://archive.ubuntu.com/ubuntu \
GIZCLAW_E2E_APT_PORTS_MIRROR=http://ports.ubuntu.com/ubuntu-ports \
GIZCLAW_E2E_GO_MIRROR=https://go.dev/dl \
GIZCLAW_E2E_NODE_MIRROR=https://nodejs.org/dist \
GIZCLAW_E2E_GOPROXY=https://proxy.golang.org,direct \
GIZCLAW_E2E_GOSUMDB=sum.golang.org \
GIZCLAW_E2E_NPM_REGISTRY=https://registry.npmjs.org \
  bash tests/gizclaw-e2e/run_admission_docker_tests.sh
```

The admission Compose file can also be parsed and torn down without any provider
variables or generated runtime env file. The lane selects that file before setup,
and setup persists its runtime state before building images, so build failures
retain project-scoped cleanup.

## RuntimeProfile configuration persistence regression

`go test ./cmd/internal/server -run '^TestRuntimeProfileAppConfigGiztest$' -count=1`
starts a real Server with temporary SQLite storage, creates and updates configuration over
Admin HTTP, and runs the `server.app_config.get/list` scenarios through the Go Giztest CLI's
WebRTC driver. It covers pagination, device reconnect, configuration replacement, reads after
a Server restart, and clearing with an empty map or omitted configuration. The update and
clear assertions live in `tests/gizclaw-e2e/testdata/app-config/` and run at their corresponding
lifecycle stages. No external AI provider or credentials are required; ordinary Go CI runs
this path.

PostgreSQL uses isolated test schemas to verify existing-table column addition, repeated
initialization, and configuration persistence:

```sh
GIZCLAW_TEST_POSTGRES_DSN='postgres://…' \
  go test ./pkgs/gizclaw/services/system/runtimeprofile -run '^TestPostgreSQLRuntimeProfileAppConfig$' -count=1
```

Local runs skip PostgreSQL when the DSN is unset. The PostgreSQL Integration CI job requires
the DSN and runs this package. Each test cleans up only its own schema.


## Store E2E

`tests/integration/store` verifies Redis 7.0, PostgreSQL, and ClickHouse through exported Store APIs
without production-package-private test hooks. Every Go file in the directory
uses the `store_e2e` build tag, so ordinary `go test ./...` neither selects these
tests nor contacts an external database. Fast SQLite integration stays beside
the corresponding package unit tests in a normal `*_test.go` file.

Redis, PostgreSQL, and ClickHouse tests use `TestRedis...`, `TestPostgreSQL...`,
and `TestClickHouse...` names respectively. CI selects Redis and PostgreSQL tests
against native services provisioned by their jobs. ClickHouse storage and metrics
remain supported; run ClickHouse tests manually against a provisioned service.
A selected backend fails rather than skips when its DSN is absent:

```sh
GIZCLAW_TEST_REDIS_DSN='redis://127.0.0.1:6379/15' \
  go test -tags=store_e2e -count=1 -p 1 -run '^TestRedis' ./tests/integration/store
GIZCLAW_TEST_POSTGRES_DSN='postgres://…' \
  go test -tags=store_e2e -count=1 -p 1 -run '^TestPostgreSQL' ./tests/integration/store
GIZCLAW_TEST_CLICKHOUSE_DSN='clickhouse://…' \
  go test -tags=store_e2e -count=1 -p 1 -run '^TestClickHouse' ./tests/integration/store
```

Every test uses an isolated table name and performs best-effort cleanup. Errors,
logs, and CI output must not print DSNs, database credentials, or Store payloads.

The Redis gate uses two independent clients against one database and verifies cross-client visibility, ordering, expiration, batches, conditional-create races, compare-and-mutate races, prefix isolation, and connector lifecycle. The selected endpoint must be single-node Redis 7.0; Redis Cluster is outside the Store contract.

Redis CI provisions a native primary and read-only replica for storage and
presence contracts. The full Redis/LiveKit acceptance harness remains a local
Docker entrypoint: `bash tests/integration/store/run_redis_readwrite_tests.sh`.

The credential-free multi-Server Docker gate is:

```sh
bash tests/gizclaw-e2e/run_multi_server_tests.sh
```

Run the fixed two-label Learner routing lane separately:

```sh
bash tests/gizclaw-e2e/run_tikv_read_routing_tests.sh
```

It extends the same isolated topology with a second healthy Learner and gives
Server A and B distinct `read_labels`. PD verifies a center voter and both
labelled Learners in every Region. Independent KV clients first wait for point
read visibility, then check Get/BatchGet and twelve collection scans per label;
an unmatched-label control must still fail the strict read guard. The existing
friend audio, group delete/recreate audio and members-in-room Giztest documents
then run unchanged, with bounded assertion-only visibility waits and single
mutation calls. A test-build overlay records selected peer/store labels at the
production guard without changing routing or responses. Reports, topology,
source/binary hashes, route observations and process health remain under the
run's ignored `testdata/multi-server/<project>/`; cleanup removes only its
Compose resources. No provider credentials or host ports are used. This manual
lane complements SDK tests for reverse scans, cold caches and retry selection;
it does not qualify WAN behavior or production capacity.

Run the residual-lock regression for concurrent creation of the same Peer separately:

```sh
bash tests/gizclaw-e2e/run_tikv_contention_tests.sh
```

This entry reuses the two-Server Docker topology. A build overlay installs a TiKV RPC observer that coordinates timing and forwards requests and responses unchanged. Both Servers' production mutation-prefetch reads encounter a real secondary lock left after prewrite and primary rollback, with separate cases for A and B winning. The test requires completed cleanup on both clients, unique BatchGet/ResolveLock keys, a real write conflict on the loser, and correct Peer, fixed assignment, local PeerRun and winning connection. It also checks voter and Learner safe-ts progress, no process exits or restarts, and no FATAL logs. The full `run_tests.sh` includes the independent `docker:tikv-contention` phase without speech-provider credentials. Reports remain under this run's `testdata/multi-server/<project>/`; exit cleans up only its Compose project. `GIZCLAW_E2E_TIKV_BASE_REF` overlays only the selected ref's two TiKV KV implementation files for a negative control and records their commit and source digests. It does not run the entire old release or establish the first production failure transaction.

It runs TiKV 8.5.6 (PD, a central voter and a full regional Learner), two Servers with distinct local runtime state, two Edges whose configured Server order is reversed, and one single-node LiveKit; both Servers point `services.sfu` at the same signaling URL with test credentials generated for that Compose project's lifetime. The Go cases verify fixed Peer homes through both Edges, API Key routing through an Edge to the owner Server, foreign-Server rejection, local-only PeerRun writes, shared-KV versus local-state isolation, lazy SFU Room creation, and bounded reconnection after a LiveKit restart. giztest then runs the `sfu.*.giztest.yaml` scenarios serially: clients register on different Servers through different Edges and verify cross-Server friend creation, group join, the member cap, revocation after member removal, and that a `listen`-mode broadcast reaches only the other members of the room. The real LiveKit is the only acceptance environment; no in-memory fake replaces it. It does not test Workflow Workspace routing.

The main `run_tests.sh` also runs this two-Server gate after the standard SDK scenarios and their stack cleanup. Both `docker-compose.yaml` and the multi-server stack bind Peers, assignments, API keys, Friends and FriendGroups to TiKV; each Server retains its own business SQL database. External services including PD, TiKV and LiveKit use images from `gizcr.gizclaw.com` with pinned digests. Server, Edge, fixture and runner images are built from local sources, with build bases also from gizcr. TiKV data uses project-scoped temporary memory filesystems removed with that project. Standard Docker images precompile the CLI and fixture apply helper during image construction. Server, Edge and initialization use those binaries directly.

The common `server.friend.list`, `server.friend_group.members.list`, and `server.friend_groups.http` documents also wait for shared presence to enter the historical view. The first RPC presence check allows ten assertion-only attempts spaced ten seconds apart. The HTTP document waits through the corresponding member-list RPC before executing its original HTTP presence and permission assertions; HTTP steps have no retry policy. The native foreign-admission and telemetry checks compare durable assignment and business records while excluding runtime-presence records and only their matching TiKV expiry-index entries, which change on legitimate connections and lease renewal. Expiry entries for assignment and business records, malformed index keys and unrelated namespaces remain in the strict comparison. SQL PeerRun isolation and fixed-home routing assertions remain strict.

The Docker fixture gives PD metadata a 256 MiB tmpfs and each central/regional TiKV a 1 GiB tmpfs to isolate local Docker storage I/O stalls. It sets the [PD leader lease](https://docs.pingcap.com/tidb/stable/pd-configuration-file/#lease) to 15 seconds in `tikv-pd.toml`. `tikv-test.toml` sets reserved space to 64 MiB, reserved Raft space to 32 MiB, and block cache to 128 MiB, with a 4 GiB memory limit per TiKV container, to match the small fixture. RocksDB, Raft and Learner replication run normally. Data lasts only for this test; the fixture does not validate SSD performance or TiKV/PD restart durability.

`TestTiKVLearnerLagThroughBothEdges` uses the public Go SDK with real WebRTC and HTTP under replica lag. It seeds active Peers and credentials into a 60-second historical snapshot, then blocks center-to-Learner Raft streams while preserving regional reads. During the freeze, first claims through both Edges must preserve the correct home. A newly committed assignment absent from the historical view may return a routing miss through the other Edge; it cannot be reassigned. Cross-Edge roaming uses seeded, already-visible assignments and must succeed with the original home. After SDK key revocation, HTTP through both Edges still authenticates against the retained snapshot. After SDK deletion of a Peer on each home, primary diagnostics verify the committed deletion fences while Learner controls retain the old active records. Task discovery also uses historical reads. After replication resumes, the test waits for discovery and verifies primary tombstones and home-local Workspace/owner-binding cleanup, then waits for those cleanup writes to enter the historical view. Both Edges must then reject revoked keys and deleted-Peer reconnects; fixed home assignments remain retained. The diagnostic client pins control reads to the Learner confirmed by PD; those reads must retain the old active Peers and key index and miss the new assignments. The test explicitly marks diagnostic requests, preserving their historical timestamp and Learner destination even when an SDK retry clears its stale-read flag. Application Server clients retain normal SDK routing. Label preferences permit SDK fallback from slow stores; the pinned route is only for test evidence. This proves the assertions run during replication lag; the gate does not measure WAN throughput or central-majority recovery.

This fixed entrypoint runs the provider-free native SDK lag gate and Edge connector-isolation checks. Its coverage cannot be changed through an environment selector:

```bash
bash tests/gizclaw-e2e/run_tikv_learner_lag_tests.sh
```

The separate fixed Docker Giztest entry exercises stale reads and guarded updates through two Servers and Edges:

```bash
bash tests/gizclaw-e2e/run_tikv_usage_giztest_tests.sh
```

It runs seven committed `tikv.usage.*.giztest.yaml` documents serially: readonly queries/reconnects, invitation renewal, Group incarnation changes, Peer retirement, Friend incarnation/recovery, fresh-key revocation, and Presence claim ordering. The fixture uses a two-second history offset, one-second resolved-ts advancement on both TiKV nodes, and bounded visibility checks. Build overlays expose private request gates and actual-service/SQL diagnostics inside the isolated Docker network. They retain real TiKV data and responses; diagnostic operations are identified separately from tested device RPC/HTTP. HTTP forwarding is limited to the fixed Edge and private control origins, uses validated resource paths, bypasses environment proxies, and returns redirects without following them. The full multi-server entry retains its SDK and SFU coverage. Reports include the exact overlay/source manifest and Giztest step results; no environment variable can truncate these dedicated suites.

Shared single-server Go, JavaScript, Flutter and C scenario discovery excludes these dedicated documents. Their fixed runner still selects all seven. Race branches require a 2xx response unless an expected status is explicit, and expose actual branch codes under `http_status`; redirects are never followed. Source manifests record untracked symlink targets without reading through them. The retirement case includes real Workspace admission before a SQL fence and rejection after it, followed by actual Peer cleanup.

The fresh-key case and both historical Friend receipt phases retain actual SDK cached timestamps in the test build and wait for successful Learner reads at those snapshots before the competing writes. Friend controls restore live cache access after each phase, and the Admin projection checks the actual read version. Both real revocation paths must then observe a native missing response at the retained read version. Fresh writer timestamps, SDK read validation and GC checks remain active; fixture reset restores the live cache accessor. This keeps `DataIsNotReady` fallback distinct from the missing-target recovery being tested.

`sfu.*.audio-bytes` uses the committed Ogg/Opus fixture; `sfu.friend-group.members-in-room` and `sfu.presence.cross-server` exchange no audio. These scenarios need no speech-provider credentials and run in the default multi-server gate. The other three SFU scenarios need TTS/ASR and only run when `tests/gizclaw-e2e/.env` (or the file `GIZCLAW_E2E_CREDENTIAL_FILE` points at) carries the complete Volc/Doubao credentials, which is also when the seed adds the `asr` and `narrator` aliases. Those three synthesize Chinese phrases and transcribe with `language: zh-CN`, matching the seeded Chinese `narrator` voice. To debug a transcript assertion, run with `GIZCLAW_E2E_GIZTEST_EVIDENCE=full`: the report then records the transcript that was actually recognized.

`sfu.presence.cross-server` connects Alice and Bob using the two Servers' independently seeded registration tokens. Real RPCs from both sides read friend `online`/`last_seen_at` and member `online`/`in_room`. It asserts online outside the Room before a runtime starts, both members in the Room while running the group Workspace, online outside the Room after one stops and the other reconnects, and re-entry without registering again. Both Servers query each stage. Random public keys determine member order, so both entries are asserted only while their states match. Presence checks allow ten attempts spaced ten seconds apart for the fixture's sixty-second historical window. The default `run_multi_server_tests.sh` scenario list explicitly includes this file, so the local full `run_tests.sh` includes it through `docker:multi-server`.

The provider-free SFU scenarios cover these boundaries:

| Scenario (without `sfu.` and `.audio-bytes`) | Coverage |
| --- | --- |
| `presence.cross-server` | Both Servers query remote friend online/last-seen state and member room entry, stop/reconnect clearing and same-identity re-entry, allowing shared KV historical-read delay |
| `friend.cross-server` | Bidirectional PTT and correlated first-packet timing between friends on different Servers, without self audio or packet samples |
| `friend-group.remove-readd` | Three-client first-packet correlation; after revocation the removed member receives no audio or packet sample while the remaining member keeps receiving; re-add and select the original Workspace to restore both directions |
| `friend-group.reconnect-readd` | Reconnect while removed without regaining membership; after re-add, select the original Workspace and restore both audio directions without registering again |
| `friend-group.rapid-readd` | Three immediate remove/add cycles without waiting for periodic revocation, with PTT and realtime audio |
| `friend-group.mixed-server-members` | Two members per Server; local and remote removal preserves remaining audio; duplicate add preserves the member count; owner-add and invite-rejoin restore broadcasts |
| `friend.delete-readd` | Both friends are revoked after deletion; re-adding creates a new Workspace and restores audio |
| `friend-group.delete-recreate` | Reusing a deleted group's local name creates a new Workspace; former members not invited back cannot hear the new group |
| `workspace.isolation-switch` | Two cross-Server groups remain isolated while a member switches groups and returns |
| `workspace.stop-reconnect` | Both runtimes stop and select the same Workspace again; a same-identity Peer reconnect restores bidirectional PTT/realtime audio without registering again |
| `friend-group.members-in-room` | `in_room` on `server.friend_group.members.list`: false while online without a runtime, true after selecting the Group's Workspace, false while running another Group's Workspace, after `server.run.stop` and after a reconnect; another member on the same Server sees the same values; `online` stays true throughout |

Media assertions check actual Opus bytes and packet counts without retrying media steps; runtime waits are bounded. The rapid-add case exercises the revocation/activation race window without guaranteeing a particular interleaving. Each scenario uses isolated Peers and resources and cleans up runtimes, social resources, and Peers in `finally`. The report is written to `tests/gizclaw-e2e/testdata/multi-server/<project>/sfu-report.json`. These cases do not verify device speaker playback or speech transcripts.

The provider-free system LogStore pressure diagnostic runs Carol admission, real audio
first output, Bob stop/cancellation and the full member removal/re-add recovery control:

```sh
GIZCLAW_E2E_SFU_CASE=logging \
  GIZCLAW_E2E_LOG_PRESSURE_BASE_REF=b913ace9e8b31890f67b0cb47f99cb38d41862c9 \
  GIZCLAW_E2E_SFU_EVIDENCE_DIR=/tmp/gizclaw-log-pressure-before \
  bash tests/gizclaw-e2e/run_multi_server_tests.sh
GIZCLAW_E2E_SFU_CASE=logging \
  GIZCLAW_E2E_SFU_EVIDENCE_DIR=/tmp/gizclaw-log-pressure-after \
  bash tests/gizclaw-e2e/run_multi_server_tests.sh
```

`LOG_PRESSURE_BASE_REF` replaces only that ref's three `pkgs/gizlog` implementation
files; other Server, SFU, SDK and fixture sources remain identical. It does not run
an entire old release. The negative baseline exits nonzero after still executing all
independent phases and recovery. Individual `logging-join`, `logging-media` and
`logging-stop` cases are also supported. An explicit build overlay installs a gated
in-memory LogStore and internal control listener only on Server B. Normal CLI builds
do not link the fixture or add production configuration or published ports. The
fixture uses INFO stderr and Store sinks, waits for the real worker to enter Append,
allows fill headroom for the fixed worker pool’s in-flight batches, fills the actual 1024-job queue
and pauses for at most four seconds while honoring worker context. Recovery records
accepted identities and duplicate counts. RPC deadlines remain one second and first
audio is limited to 1500 ms. Full listen windows, byte/packet counts, revocation EOS,
removed-member silence, surviving-member audio and rejoin checks remain intact.
Each phase preserves its Giztest document/report, pre-release goroutine snapshot and
post-recovery queue/acceptance counts, together with source and binary SHA-256 receipts.
Reports, synthetic identities and media stay in ignored local evidence and must not
be committed or uploaded. This verifies media/cancellation isolation from system log
pressure, not real TLS service throughput or the cause of a backend slowdown.

### Cloud ObjectStore conformance

The same tagged package contains `TestObjectStore`. Select exactly one
pre-existing test bucket or container with `GIZCLAW_OBJECTSTORE_PROVIDER` set to
`volc-tos`, `aliyun-oss`, `gcs`, or `azure-blob`:

```sh
GIZCLAW_OBJECTSTORE_PROVIDER=volc-tos \
GIZCLAW_TOS_ENDPOINT=https://tos-cn-beijing.volces.com \
GIZCLAW_TOS_REGION=cn-beijing GIZCLAW_TOS_BUCKET=... \
GIZCLAW_TOS_ACCESS_KEY_ID=... GIZCLAW_TOS_ACCESS_KEY_SECRET=... \
  go test -tags=store_e2e -count=1 -run '^TestObjectStore$' ./tests/integration/store

GIZCLAW_OBJECTSTORE_PROVIDER=aliyun-oss \
GIZCLAW_OSS_ENDPOINT=https://oss-cn-hangzhou.aliyuncs.com \
GIZCLAW_OSS_BUCKET=... GIZCLAW_OSS_ACCESS_KEY_ID=... \
GIZCLAW_OSS_ACCESS_KEY_SECRET=... \
  go test -tags=store_e2e -count=1 -run '^TestObjectStore$' ./tests/integration/store

GIZCLAW_OBJECTSTORE_PROVIDER=gcs GIZCLAW_GCS_BUCKET=... \
GOOGLE_APPLICATION_CREDENTIALS=/secure/credentials.json \
  go test -tags=store_e2e -count=1 -run '^TestObjectStore$' ./tests/integration/store

GIZCLAW_OBJECTSTORE_PROVIDER=azure-blob \
GIZCLAW_AZURE_BLOB_ACCOUNT_URL=https://example.blob.core.windows.net \
GIZCLAW_AZURE_BLOB_CONTAINER=... \
  go test -tags=store_e2e -count=1 -run '^TestObjectStore$' ./tests/integration/store
```

TOS may additionally use `GIZCLAW_TOS_SESSION_TOKEN`; OSS may use
`GIZCLAW_OSS_SECURITY_TOKEN`. Azure identity comes from the standard
`DefaultAzureCredential` environment or managed identity chain. Each run uses a
generated `gizclaw-e2e/` logical prefix and verifies cleanup leaves no residue.
Never print or commit credential values. When an account is unavailable, record
that provider as `SKIP` and retain the interoperability risk; a tagged compile
without a live account is not passing live evidence.

### Remote Memory scope purge

The same tagged package contains `TestMemoryScopePurge`, which checks the
Workspace deletion memory purge against a live Mem0-family provider. Select it
with `GIZCLAW_MEMORY_PROVIDER`:

| Provider | Required variables | Optional |
| --- | --- | --- |
| `volc-mem0` | `GIZCLAW_VOLC_MEM0_ENDPOINT`, `GIZCLAW_VOLC_MEM0_API_KEY` | |
| `mem0-self-hosted` | `GIZCLAW_MEM0_SELF_HOSTED_URL` | `GIZCLAW_MEM0_SELF_HOSTED_API_KEY` |
| `mem0-platform` | `GIZCLAW_MEM0_API_KEY` | `GIZCLAW_MEM0_ENDPOINT` (default `https://api.mem0.ai`) |

```sh
GIZCLAW_MEMORY_PROVIDER=volc-mem0 \
GIZCLAW_VOLC_MEM0_ENDPOINT=https://... GIZCLAW_VOLC_MEM0_API_KEY=... \
  go test -tags=store_e2e -count=1 -v -run '^TestMemoryScopePurge$' ./tests/integration/store
```

The Volc data-plane key selects the memory project, so use a key of a dedicated
test project; no project ID or AccessKey is needed. The self-hosted lane targets
the repository's Mem0 OSS service (`build/mem0/Dockerfile`,
`mem0ai 2.2.1`), which serves the standard entity-scoped `GET /memories` and
`DELETE /memories` routes and reads its model key from a mounted
`tests/gizclaw-e2e/.env`:

```sh
PLATFORM=linux/amd64 IMAGE=gizclaw-mem0 build/build-mem0.sh
docker run -d --rm -p 127.0.0.1:18000:8000 \
  -e MEM0_CREDENTIAL_FILE=/run/gizclaw-e2e.env \
  -v "$PWD/tests/gizclaw-e2e/.env:/run/gizclaw-e2e.env:ro" gizclaw-mem0
GIZCLAW_MEMORY_PROVIDER=mem0-self-hosted GIZCLAW_MEM0_SELF_HOSTED_URL=http://127.0.0.1:18000 \
  go test -tags=store_e2e -count=1 -v -run '^TestMemoryScopePurge$' ./tests/integration/store
```

An unset provider skips the test; an unknown provider or a missing required
variable fails before any request, and provider errors or timeouts fail rather
than skip. Each run writes a direct Fact to two generated Workspace IDs and
submits an extraction for the first, purges the first while an asynchronous job
may still run, waits for the job to finish, and repeats purge and verification
the way Workspace deletion retries `memory_residual`. It then fails if the first
Workspace gains a late Fact during a settle interval or if the second Workspace
lost its Fact. The generated `gizclaw-e2e-purge-<unix-nanos>-a`/`-b` Workspace IDs
bound through `memory.BindApp` are the only scopes the test touches, and cleanup
purges both until verification reports empty, also after a failure. The log
records how many purge rounds verification needed.


### TiKV Docker E2E

To verify duplicate batch reads against residual secondary locks:

```sh
bash tests/integration/store/run_tikv_duplicate_reads_tests.sh .testbench/tikv-duplicate-reads
```

This entrypoint reuses the isolated three-voter presence benchmark fixture without running load or exposing host ports. It prewrites a real transaction, rolls back only its primary and verifies that its secondary remains locked. Claim-shaped mutations, compare-and-set, compare-and-delete and duplicate batch reads must issue unique BatchGet/ResolveLock keys, complete cleanup and return correct, independently owned values. All three voters must advance their safe timestamps past the operations, remain running with zero restarts, and produce no FATAL log. Evidence stays in the supplied new directory; cleanup affects only this Compose project. Run this Docker regression explicitly on the local host, outside ordinary CI. Artificial residual locks do not identify the first production transaction or establish natural reproduction through complete connection churn.

```sh
bash tests/integration/store/run_tikv_tests.sh
```

To run only shared presence against a real TiKV Learner:

```sh
bash tests/integration/store/run_tikv_tests.sh .testbench/tikv-presence --presence-only
```

PD verifies the center voter and regional Learner roles before production `peerpresence.ReadBatch` reads five-second historical snapshots. The fixture advances resolved timestamps every second. Ten online Peers sharing one Server and application Region use eleven distinct keys in two successful Learner RPCs. Sixteen callers complete 160 pages. Frozen Raft replication preserves old online/room state until replication resumes. Test-only TCP proxies stall actual TiKV responses to verify a shared two-second page budget and a shorter 75 ms caller deadline. This local Docker gate covers KV and presence. Redis CI uses native primary/replica services for storage and presence contracts; real Social RPC/WebRTC/LiveKit E2E runs explicitly through local Docker harnesses. These tests do not establish WAN performance or production capacity.

Migration tests use a real Redis 8.4.6 primary in the same fixture to verify binary/empty values, absolute TTLs, Sets/zero-score Sorted Sets, paged large collections, interrupted-import recovery, destination write protection, bidirectional verification and the actual CLI across a configuration cutover. Redis is also pinned by digest through gizcr. To run only migration-related tests:

```sh
bash tests/integration/store/run_tikv_tests.sh .testbench/redis-tikv-migration --migration-only
```

This mode retains real PD, the center voter and regional Learner. A separate deadline gate directly compares Redis absolute expiration with the stored TiKV deadline rather than inferring TTL preservation from sleep thresholds.


This entry point requires Go and Docker Compose. It cross-compiles Linux test binaries and starts digest-pinned TiKV/PD 8.5.6 from `gizcr.gizclaw.com/docker.io/pingcap/`: one PD, one central voter, one full regional Learner, and a test-only TCP proxy. PD has a 256 MiB data tmpfs and each TiKV has 1 GiB. The fixture reserves 64 MiB for KV and 32 MiB for Raft, with a 128 MiB block cache, so production defaults do not classify small local filesystems as full. Both TiKV containers set soft and hard `nofile` limits to 262144 to satisfy TiKV startup checks independently of host defaults. No host ports are exposed. Tests verify placement rules and every Region's leader/Learner identities through PD. Local runs retain startup, cluster, test and topology diagnostics in the evidence directory.

The suite checks cross-client atomic CRUD, batches, deadlines, conditional create, CAS, collection limits, prefixes, and borrowed lifetimes. After seeded data enters the historical snapshot window, it disconnects center-to-Learner Raft streams while keeping queries available. Production Peer, route, API key and collection reads must use the regional Learner and retain the historical state. Rejected version conditions, failed first-assignment lookups and inconsistent post-write observations exercise bounded primary fallback without weakening ownership, retirement fences or atomic writes. Resuming replication verifies eventual visibility. A second binary checks ordered bounds, concurrent capacity, cross-key write skew, physical expiry reclamation, and concurrent refresh preservation.

Artifacts remain in ignored `.testbench/tikv-*`; cleanup affects only this Compose project. This gate covers actual TiKV consistency paths, not center-quorum failure, WAN performance, restart durability, external child-resource cleanup, or the complete Edge ingress transport.


## Credential-backed harness contract

GizClaw, GenX, and Memory live suites each own one ignored `.env`,
described by a committed credential-only `.env.example`. Every field is
mandatory for every `run*_tests.sh` entrypoint in that harness, including
shorter entrypoints that do not consume every credential. Missing files,
missing/empty/whitespace values, and placeholder values fail before dependency
installation, builds, Docker or service startup, Go tests, and provider calls.
Diagnostics print names, never values.

Entrypoints have fixed checked-in package and test selections. Environment
variables may supply non-secret runtime parameters after an entrypoint is
chosen, but cannot select coverage or turn a selected failure into a skip.
Provider, fixture, network, timeout, rate-limit, and native-runtime failures
therefore fail the command. Direct tagged `go test` commands are not accepted
as live-suite evidence for those script-owned harnesses. LoCoMo is the
exception described below: its Go test names are the supported selectors.

## GizClaw Docker E2E

The full entry builds and launches the Go CLI with `--help` during preflight; the CLI suite executes real commands. SDK harness setup readiness reuses the Go SDK context connection and checks authenticated Peer HTTP plus RPC Ping within the existing readiness budget, keeping native CLI startup outside the Server availability verdict. Mandatory event, HTTP and RPC service opens share the probe context, so a stalled open exits when that context is cancelled or reaches its deadline.

`tests/gizclaw-e2e` is the Docker-backed full GizClaw environment. Its Go tests
use the `gizclaw_e2e` build tag and are therefore excluded from ordinary
`go test ./...` runs.

The Eino voice-assistant and concurrency reload-initiative probes synthesize a closed one-digit arithmetic request. They check route rearm, the next complete response, terminal errors and History within the original thirty-second step budget. The voice-assistant probe also asserts one reply and both text and audio EOS; answer semantics are not graded. They use the original workflows and model settings.
The Eino realtime concurrency probe synthesizes its declared `prompt`, retaining
the original two-second first-text and three-second first-audio limits.

The standard Go Giztest caller runs inside the local Server container through
`edge:9821`, using the same documents, parallelism and assertions. Its report is
copied atomically to the host. Cancellation stops the owned container process;
the existing phase deadline also bounds that process. This qualifies the Docker
network path. Host forwarding and device audio timing need their own measurements.

The standard Docker caller and multi-server runner use
`GIZCLAW_E2E_GIZTEST_EVIDENCE` to select report detail. The default keeps evidence
redacted; explicitly setting `full` retains actual recognized transcripts and
reply text for assertion diagnosis. Keep full reports local and access
controlled. The standard caller rejects other values before starting its test
process. This setting does not change scenario selection, assertions,
parallelism or deadlines.

The full functional gate is `bash tests/gizclaw-e2e/run_tests.sh`.
`--functional` runs the same complete suite. It covers JavaScript, Flutter,
C/cgo, Go Admin/OpenAI, CLI, Terraform, standard Giztest, multi-server and TiKV.
GizClaw asserts routing, ownership, turn completion, media integrity, pacing,
authorization and cleanup. Screenplay scoring belongs to Raids.

The JavaScript History audio interoperability probe receives a client receipt
over its private stdin control channel. The client verifies all metadata and
binary payload bytes before acknowledging. The probe waits within its existing
thirty-second budget before closing the parent Peer connection and exiting.
Writing response EOS alone does not establish remote delivery of queued frames;
missing or invalid receipts and expired waits fail the test.

The Flutter runner supports unary RPC `retry`: two through ten attempts, with
`on` selecting `timeout` or `assertion` and defaulting to timeout alone. A positive
delay may be at most five minutes. HTTP, other operations and `finally` reject
this policy. Failed attempts roll back captured variables; successful captures
remain available. Reports include every attempt's status, duration, classified
failure and redacted error. Attempts and delays share the existing task deadline.
Each RPC uses the shortest remaining task budget, explicit step timeout and
existing thirty-second RPC limit, letting the SDK terminate a timed-out request
before starting another attempt.

```text
tests/gizclaw-e2e/
├── docker/      # Compose services and container entrypoints
├── setup/       # environment lifecycle and seed scripts
├── testdata/    # committed identities/resources and ignored runtime output
├── cmd/         # real gizclaw CLI tests
├── giztest/     # declarative Peer RPC, Workflow, and benchmark scenarios
└── go/          # focused Admin, delete, Edge, and OpenAI tests
```

`workflow_catalog_test.go` below `tests/gizclaw-e2e/testdata` holds static
fixture checks that need neither Docker nor credentials. They cover the Workflow
catalog, Eino graphs, Workspaces, and the Server/Edge config templates. Go
`./...` patterns skip directories named `testdata`, so the package is not part
of `go test ./...`; the CI Go Test job runs it separately, and local fixture
changes must run it too:

```bash
go test -count=1 ./tests/gizclaw-e2e/testdata
```

Business fixtures compose Eino Prompt, ChatModel, Memory and typed State directly.
A bounded Starlark node owns deterministic Werewolf, mystery and poetry rules;
the model narrates the authoritative result. Werewolf persists seats, roles,
eliminations, ballots and victory. During play, the complete role map stays out
of character prompts and long-term Memory; publicly revealed final identities
may be used for review. Rules render the player's private role, inspection and
wolf teammate hints directly. Each character receives its own role and allowed
knowledge. Teammate rejection details stay out of public Memory. Rules render
actual ballot counts and surviving faction counts directly.
The mystery retains the four evidence requirements of Rainy Night
Gramophone; motive requires both the will and newspaper, and undiscovered
individual clues stay out of narration context. Poetry uses the Tang/Song/Yuan/Ming answer catalogue, awards each
badge once and adds 100 points per checkpoint. Memory observes public state.
Native History supplies conversation turns; only game progress is persisted in
Graph State, without a second conversation channel store.

Screenplay prompts specify character positions, responses to the player's current
reasoning, available actions at each stage and narrative closure. Current State
overrides prior narration and long-term Memory. Mystery narration uses acquired
evidence only, poetry hints do not supply answers, and Werewolf dialogue follows
fixed seats without replacing rule decisions. The Werewolf referee announcement
is rendered directly from rules; the model supplies living-character dialogue
during play and may answer as an eliminated character in the final review.
The final publisher rejects model declarations of phases, tallies, victory or
private identities. Character history projects NPC dialogue and the player's
public daytime statements, excluding private hints and night actions. Death records distinguish attacks,
poison, exile and hunter shots. The final identity table is rendered directly by
the referee and stays outside long-term Memory. Werewolf renders the referee
announcement in its rules node. Native Eino Batch calls at most two
relevant characters in parallel with separate identities, wolf teammate
knowledge, public dialogue and each character's last position. They do not share
the full role table during play. Each character also receives its own deterministic ballot target before
speaking, matching the NPC ballot subsequently committed by rules; other
characters' unsubmitted intentions stay out of its prompt and public Memory.
NPC wolf voting excludes known teammates. An attacked or exiled NPC hunter
shoots a surviving target from its last public ballot, with a seat-and-round
fallback when that target is unavailable. A player hunter gets a shoot-or-decline
choice before victory is settled. Poisoned hunters cannot shoot. Rules answer
final hunter-rule questions and farewells directly.
The publisher validates character speech and combines it with the referee
announcement in one assistant text output with one turn-ending boundary.
VoiceAdapter selects character Voices within one audio route. First-response
measurement includes this turn's character generation. Game progress uses State and dialogue uses History;
long-term Memory is observed once for a public final audit, rather than every
turn. Journey and ensemble stories
resolve earlier commitments in the final chapter, then enter review or a brief
farewell. These native examples exercise State, History, Memory, branching and voice routing.

Candidate prompts separate history from the current input, repeat authoritative
State beside that input. Werewolf characters use temperature 0.3; other candidates
use 0.2. Journey advances only through a complete affirmative continuation command;
questions and negations leave the chapter unchanged. Ensemble stories also require
an explicit current-chapter agreement, renewed after an objection, before advancing. Werewolf
recognizes explicit action clauses without executing past ballot discussion or negated
skills.

`eino_catalog_test.go` compiles actual Resource and Workspace configurations,
executes their native pipelines, and checks illegal actions, private projections,
insufficient evidence, wrong answers and completed games. These local model and
Memory fixtures do not replace live-provider or device voice acceptance.
`eino-werewolf-game.push-to-talk-roundtrip` starts a game by voice, then advances
to daylight with text to verify voiced NPC replies, one audio stream and complete
turn boundaries. VoiceAdapter removes configured character markers from visible text.
Werewolf character nodes use `max_tokens: 256`; other screenplay LLM nodes use
2048. Latency comparisons use a 128-token direct
answer and an additional 64-token planner in the planned variant. Both are
validated independently.

Copy the provider credential template first. `.env` is only for provider
credentials; runtime addresses, resource/model/voice IDs, and E2E identities do
not belong there. Never commit real credentials.

```sh
cp tests/gizclaw-e2e/.env.example tests/gizclaw-e2e/.env
bash tests/gizclaw-e2e/run_tests.sh
```

The C SDK has an independent gate covering the C/cgo RPC, telemetry, chat, media and social suites, followed by the same C Giztest scenarios as the main entrypoint, with concurrency 8 by default:

```sh
bash tests/gizclaw-e2e/run_c_tests.sh
```

It creates and cleans its own TiKV Docker stack. It does not run other language SDKs, Go Admin/OpenAI, Terraform, audio load tests or screenplay scoring. Reports and redacted logs go to ignored `.testbench/c-e2e-*`; `GIZCLAW_E2E_C_EVIDENCE_DIR` selects an empty output directory. The `resources/` directory samples host CPU, memory and disk I/O, Docker API latency, container states and VM `/proc` counters every five seconds, and cgroup CPU throttling, memory events and I/O counters every ten seconds. PostgreSQL wait events and I/O timings are also recorded. Sampling leaves CPU and memory quotas, fsync and commit settings unchanged; only the fixture database's I/O timing is enabled.

Use `--reuse-env <docker.env>` to inspect a stack initialized by `setup/docker-compose-up.sh`; the caller retains ownership of that stack. Add `--giztest-only` to rerun only C Giztest. Both C bridges are forcibly rebuilt to avoid cached includes outside their Go package; `--giztest-only` rebuilds only its bridge. `GIZCLAW_E2E_C_PARALLEL` overrides scenario concurrency. Unsupported documents are explicitly reported as skipped and never counted as passing.

Firmware OTA changes can run their focused live stack and Admin/RPC/CLI/C SDK
coverage without the unrelated provider-backed suites:

```bash
bash tests/gizclaw-e2e/run_firmware_tests.sh
```

The shared Workspace list scenario is `server.workspace.list.giztest.yaml`. It creates two real SFU group Workspaces and four ordinary Workspaces, then uses 36 steps to cover omitted/false/true `system`, prefix intersections, empty results, filtered pagination, changing limits, changed selectors, invalid cursors and forbidden generic system deletion. Three cleanup steps retire the groups and Peer. An ordinary name shares the Social prefix, and both system names sort before every ordinary name, detecting name-based classification and filtering after pagination. Every step and cleanup must pass; skipped execution is not success.

```sh
go test ./cmd/internal/server -run '^TestWorkspaceListGiztestGo$' -count=1
bash tests/integration/sdk/run_workspace_list_tests.sh
```

The first runs with ordinary Go tests. The second runs Go, JavaScript, C and native Flutter runners against temporary Server, Edge and SQLite state over real WebRTC; CI also executes it in Native SDK Integration. The C SDK smoke test separately builds three-state nanopb requests and exercises `gzc_rpc_request_start` / `gzc_rpc_request_result`, inspecting selector presence, cursor, limit and prefix inside the actual request envelope, plus empty terminal-page and Profile identity decoding. These tests start no Agent, external model or SFU media connection, and do not replace LiveKit media or H106 hardware acceptance.

The shared firmware metadata scenario is `server.firmware.metadata.get.giztest.yaml`.
It covers objects, strings, arrays, numbers, booleans, explicit null, large integer precision,
missing or invalid keys, exact flat-key matching, binding after reconnect, and the existing
stable channel. Each run executes 16 steps and one Peer deletion cleanup; a failed step or
native runner fails the test.

Both entry points below use temporary Servers, real WebRTC, and Admin APIs without provider credentials:

```sh
go test ./cmd/internal/server -run '^TestFirmwareMetadataGiztest$' -count=1
bash tests/gizclaw-e2e/run_firmware_metadata_tests.sh
```

The first runs with ordinary Go tests. The second builds and runs the Go, JavaScript, C,
and Flutter native runners against the same scenario and Firmware fixture. The full Docker
firmware suite also executes this scenario.

Managed-deletion changes use a fixed production vertical-slice entrypoint. It
validates the shared credential file, starts an isolated Docker stack, and runs
the dedicated Peer RPC deletion package for Workspace, Friend Group, and Peer
resources. The suite covers active-use termination and Peer tombstone
survival across a Server restart, then cleans the project after success or
failure without running unrelated provider-backed scenarios:

```bash
bash tests/gizclaw-e2e/run_pending_deletion_tests.sh
```

The full gate installs locked Node workspaces, initializes nanopb, builds the
E2E CLI, starts Compose, waits for Server and Edge, runs JS, C/cgo, Go
Admin/OpenAI, CLI, Terraform provider, and Giztest phases in order, and performs one bounded
cleanup. The total deadline defaults to 90 minutes. Per-phase defaults
are 15 minutes, with 30 minutes for Docker setup and CLI, 45 minutes for live
chat, and 5 minutes for cleanup. Positive integer seconds may be supplied in:

- `GIZCLAW_E2E_FULL_DEADLINE_SECONDS`
- `GIZCLAW_E2E_PHASE_DEADLINE_SECONDS`
- `GIZCLAW_E2E_PREFLIGHT_DEADLINE_SECONDS`
- `GIZCLAW_E2E_DOCKER_SETUP_DEADLINE_SECONDS`
- `GIZCLAW_E2E_DOCKER_CLEANUP_DEADLINE_SECONDS`
- `GIZCLAW_E2E_CHAT_DEADLINE_SECONDS`
- `GIZCLAW_E2E_CLI_DEADLINE_SECONDS`

C/cgo preflight forces both bridges that directly include repository C SDK sources to rebuild, preventing Go's cgo cache from reusing modified C files outside the package directory.

Set `GIZCLAW_E2E_CONTINUE_ON_FAILURE=1` for diagnostic runs that execute subsequent SDK and multi-server phases, then summarize every failure and return nonzero. The default stops at the first failure. Preflight, environment startup, and cleanup failures always stop the run.

Standard runners exclude cross-server `sfu.*` documents, which are verified by `run_multi_server_tests.sh` with its two-Server environment. The intentionally failing `failure-cleanup.giztest.yaml` runs only in its dedicated cleanup phase, outside the successful JavaScript, Flutter, C, and standard Go scenario batches.

Documents under `giztest/quota/` require the dedicated tokens and provider fixtures supplied by `setup/run-quota.sh`; standard SDK batches exclude them.

The standard JavaScript batch uses `setup/run_js_giztest.py` to start a separate Node process for each document, with at most four processes running concurrently. This isolates native WebRTC lifetimes between scenarios. Each process has a 600-second external deadline; timeouts, process failures, and scenario failures remain failures in the combined report.

The JavaScript runner uses `protoc` to generate temporary descriptors from the repository RPC schema. It converts scenario Protobuf JSON requests into SDK objects and converts responses back into Protobuf JSON before assertions. Enums, oneofs, default fields, and 64-bit integers follow the same schema; unknown fields and invalid enums are rejected. Both `npm run giztest` and `npm run test:giztest-unit` prepare the descriptors automatically.

Flutter Giztest SSE evidence retains event names and resource paths even when assertions fail, identifying the projection that changed without recording resource payloads.

The standard catalog also includes deterministic `initiative-agent`, `initiative-peer`, and `initiative-default` opening Workflows for `eino.initiative.giztest.yaml` to verify shared History and Workspace overrides. The dedicated Go Giztest additionally checks that the obsolete `starts` field is ignored.

### AST and MiniMax capture publication regression

The standard Docker Giztest batch includes `volc-ast-translate-minimax.*` scenarios with the Profile's real MiniMax system Voice. PTT uses multi-sentence input paced at 20 ms. Its first-response probe measures from input EOS and checks a 500 ms regression budget after allowing synthesis to overlap capture. The complete turn checks default PTT, one reply, text/audio EOS, and exactly one user History entry and one assistant entry. This fixture budget is not a latency guarantee for arbitrary short phrases or public-network devices.

Go Giztest reports `pre_release_response_count`: new assistant response IDs first seen after the current PTT input began and before its first input EOS, excluding replies known before input. It is separate from earlier-response filtering, allowing scenarios to assert zero rather than hide premature playback behind that filter. It resets for each PTT input and adds no wire field.

With `terminal_label: transcript`, `wait_for_history` waits for the current input receipt, even if an unfinished assistant response has already begun. Assistant-terminal operations with a response still require its Agent History receipt. The History wait remains bounded to 10 seconds.

The realtime scenario requires audible output before the long recording ends, then waits for the final sentence's text/audio EOS and persistence receipt. Standard document discovery in `run_tests.sh` includes all three cases; existing AST interruption, consecutive-turn, language and concurrency scenarios continue to run.

### Manual environment

The standard Docker environment includes a single-node LiveKit with temporary SFU credentials generated for each setup. Group RPC, event-stream, and social tests use this service inside the Compose network. LiveKit publishes no host ports and is removed with the test environment.

Start or stop only the environment with:

```sh
bash tests/gizclaw-e2e/setup/docker-compose-up.sh
bash tests/gizclaw-e2e/setup/docker-compose-down.sh
```

Setup selects random free Edge and Admin host ports. Each Edge host port is
available for both TCP and UDP and maps both protocols to container port
`9821`; it does not have a separate gateway endpoint or UDP port. Firmware or
LAN clients need an explicitly reachable address:

```sh
GIZCLAW_E2E_EDGE_HOST=192.168.1.20 \
  bash tests/gizclaw-e2e/setup/docker-compose-up.sh
```

Generated state lives below `tests/gizclaw-e2e/testdata/docker/<project>/` and
the latest environment entrypoint is
`tests/gizclaw-e2e/testdata/docker/current.env`:

```sh
set -a
source tests/gizclaw-e2e/testdata/docker/current.env
set +a
```

`GIZCLAW_E2E_EDGE_ENDPOINT` is the client-facing HTTP/signaling and WebRTC ICE
endpoint, and
`GIZCLAW_E2E_SERVER_ENDPOINT` is host-Admin-facing, while `GIZCLAW_TEST_ENDPOINT`
always points to the Edge. The remaining generated
variables provide the CLI config home, identity home, and Compose
project. Reset the standard resource set with:

```sh
bash tests/gizclaw-e2e/setup/reset-data.sh reset --context remote-admin
```

`init` only applies fixtures, `clear` only removes known fixtures, and `reset`
performs both. Only credential placeholders are expanded from `.env`; missing
provider credentials fail before a partial setup can be treated as valid.
Workspace history is runtime data and must not be seeded by the reset script.

Server apply may silently ignore fields the Schema does not declare, so a
successful reset does not prove the fixtures match the Schema.
`go test ./cmd/internal/commands/admin -run '^TestAdminValidateE2EResourceFixtures$'`
runs `admin validate` offline over every fixture under `testdata/resources/`,
including the dedicated `mhs/` and `safety-fence/` catalogs, with placeholder
values for `${...}` references.

### Suite ownership

- `go/admin` validates typed contracts with the generated Admin HTTP client. Its History pagination case waits for the Agent output of each echo turn and verifies all six Gear-input/Agent-output entries across three pages, including replay availability, absent text-only audio, stable IDs, and detail lookup.
- `go/delete` retains deletion checks that require Admin observation, restart, and tombstones.
- `go/edge` retains TURN relay, sibling-close, failure recovery, and network diagnostics.
- `go/openai` retains typed SDK coverage of the OpenAI-compatible API.
- `giztest/*.giztest.yaml` covers Peer RPC, conversation, social, and Workflow behavior.
- `cmd` executes `testdata/bin/gizclaw` with `os/exec`; it must not bypass the CLI with `go run` or typed clients. Root help checks the complete product-command inventory. The maintenance commands `history-migrate` and `kv-migrate` route to their existing `cmd/internal/commands/historymigrate/command_test.go` and `cmd/internal/commands/kvmigrate/command_test.go` owners; other command groups retain their E2E story owners.
- `js/admin` covers WebRTC Admin fetch; `js/rpc` covers peer and server-initiated RPC.
- `js/giztest`, `flutter/giztest`, and `cgo/giztest` run the same giztest scenarios with their own SDKs; see the next section.

### Giztest runners

The same `giztest/*.giztest.yaml` scenarios run under four runners, each using
its own language's SDK, so one scenario suite validates the contract and every
SDK:

| Runner | Entry point | Device side | Controller side |
| --- | --- | --- | --- |
| Go | `gizclaw test run` | `sdk/go/gizcli` | HTTP inside the runner |
| JavaScript | `npm run giztest -- run` (`tests/clients/js/giztest/index.ts`) | `@gizclaw/gizclaw` | `@gizclaw/gizclaw-control` |
| Flutter | the built `giztest` desktop binary (`tests/clients/flutter/giztest`) | `gizclaw` | `gizclaw_control` |
| C | the built `giztest-c` binary (`tests/clients/cgo/giztest`) | `sdk/c/gizclaw` through cgo | `sdk/c/gizclaw_control` |

All four support `validate -f <path>` and `run <path> --parallel N` and write the
same report JSON structure. The Go CLI uses `--report <file>` for aggregate JSON
and `--output <directory>` to render one Giztest file as a standalone HTML flow recording.
Events, audio chunk arrivals and transport closure share the `report.started_at`
origin. The HTML schedules queued audio, silence and interruptions on that timeline;
ordinary EOS does not discard queued audio. See [CLI usage](/en/using/cli) for controls
and older-recording limitations.
Replay regression tests cover input/capture bindings, declared relay pairs and
identical independent inputs: `node --test cmd/internal/commands/giztest/replay_html_test.mjs`.
The other three SDK runners use `--output <report-file>` for JSON and do not provide replay exports. The
JavaScript and Flutter runners implement only the `rpc`, `client_rpc`, `http`,
`output` and `reconnect` step kinds; a document using any other step kind, or
an `audio` or `binary` variable, is reported as skipped on stderr rather than
passing silently. The C runner implements `rpc`, `client_rpc`, `http` and
`reconnect`, and reports
an unsupported document the same way, naming the step and operation. All three
are pointed at the whole scenario directory; a document that is malformed
rather than merely unsupported is still an error, never a skip.

The Go and C runners share `pkgs/giztest`, which owns the document schema,
variables, captures and expectations, the task runner, and the report. Each
supplies a `giztest.Driver` and its per-task `giztest.Session` while the runner
keeps `barrier`, `output`, and `review`. `api/giztest/giztest.schema.json` is
the cross-language document contract every runner validates against.

See [Start offsets and think time](/en/using/cli#start-offsets-and-think-time)
for scheduling and report fields. Go/C share seeded start jitter, stagger and
step think time. JavaScript/Flutter validate and accept these top-level fields
but ignore scheduling and record `timing_mode: ignored`, so SDK contract checks
do not replace Go/C load measurements. Existing concurrency benchmarks retain
explicit zero delays; the realistic concurrency-16 scenario defaults to jitter.
Explicit zero CLI overrides provide a lockstep control with the same document.

The Flutter runner is a desktop binary rather than a plain Dart CLI because the
device side needs the `flutter_webrtc` platform implementation. `run_tests.sh`
builds and runs it on macOS and Linux and skips it on other hosts.
On macOS the runner starts as a background application. Its Flutter engine and native WebRTC plugin remain active without showing a window or Dock icon, or taking foreground focus. The native factory uses the platform CoreAudio backend for concurrent background Peers. The SDK still negotiates normal sendrecv audio and mandatory packet/event channels. This harness qualifies the Peer protocol and connection lifecycle; acoustic processing belongs to application/device audio acceptance.

Every runner projects an `rpc` step response to proto3 JSON with proto field
names: `int64` and `uint64` fields are strings, and implicit-presence fields
left at their default — scalars, enums, repeated fields, and maps — are present
(`has_next: false`, `items: []`). Go uses protojson's `EmitUnpopulated`, the
JavaScript runner uses `alwaysEmitImplicit`, and the Flutter runner fills the
same fields from the generated `payloadFieldIsProto3Optional` table because the
Dart protobuf runtime does not record proto3 `optional`. The one remaining
difference is an unset message, oneof, or proto3 `optional` field: Go renders it
as `null`, while JavaScript and Flutter omit it.

### Giztest scenarios

AST consecutive-turn regressions live in
`volc-ast-translate.push-to-talk-consecutive-turns.giztest.yaml` and
`volc-ast-translate.realtime-consecutive-turns.giztest.yaml`. Each synthesizes
Chinese audio once and replays it for three Chinese-to-French turns in one
Workspace, retaining a 30-second `idle_timeout` and requiring nonempty text,
audio, and matching response EOS boundaries. The standard discovery rules in
`run_tests.sh` execute both files; CI's `Native Build` job validates their
documents with `test validate`. Live Volc calls require the standard Docker fixtures and credentials.
Authorization blocking, abnormal AST closure, and CLI completion regressions run
under ordinary `go test` without credentials. Set `GIZCLAW_TEST_ENDPOINT` to test
the direct Server or Edge entrypoint separately; a direct pass does not verify Edge.

Each Giztest file is an independent user story. It creates its own mutable
Peers, Workspaces, invites, groups, and related resources and removes them in
`finally`. Device identities are generated per task; files do not share fixed
device keys or outputs. `clients` may keep several devices connected within one
task.

`repeat` only expands a file into tasks. CLI `--parallel` is the sole global
parallelism control. Files prefixed with `benchmark.` own repeat, barrier,
concurrency, or latency measurements. Recursive directory runs use one fixed
worker pool and write every task and cleanup result to a redacted JSON report:

```sh
gizclaw test validate -f tests/gizclaw-e2e/giztest
gizclaw test run tests/gizclaw-e2e/giztest --parallel 10 \
  --report tests/gizclaw-e2e/testdata/giztest-report.json
```

`server.runtime_profile.tags.giztest.yaml` uses real WebRTC RPC to verify unfiltered, single-tag, and multi-tag Workflow queries with AND semantics, no match or OR across age tags, invalid tags, list pagination with selector-bound cursors, get projection, and Workspace creation by alias. `server.device.runtime_profile.get.giztest.yaml` checks the corresponding Public HTTP filter. Local `go test ./cmd/internal/server -run '^TestRuntimeProfileAndWorkspaceToolkitGiztest$' -count=1` runs the RPC scenario and, after an Admin Profile update, `testdata/runtime-profile/updated.giztest.yaml` to confirm the rotated SQLite snapshot is visible over RPC. The Public HTTP scenario runs in the standard Giztest environment.

The device control and Contact Public HTTP contract is covered by the `server.device.*` and
`server.contacts.*` scenarios, and friends and Friend Groups by `server.friends.http` and
`server.friend_groups.http` (two devices with their own API keys cover long-lived invite codes, a
repeated befriend, a non-owner dissolving, the owner leaving, and a member leaving). Plain `go test`
also runs `pkgs/gizclaw/integration_peer_http_social_test.go`: it starts an in-process Server with an
SFU endpoint, devices complete `server.register` and `server.api_key.create` over real WebRTC
connections, and the generated Go `peerhttp` client calls the friend and friend group routes, then
manages a disconnected device with its API key over another device's connection. An `http` step sends one Public HTTP request to the current client's
`access_point` origin (`method`, `path`, `headers`, JSON `body`, optional `status`); the response JSON
is the step value for `expect`, `capture`, and `save_as`, and a 4xx/5xx without a declared `status` is
an assertion failure. The API key comes from a `server.api_key.create` step with
`capture: {api_key: /api_key}` and is sent as the `Authorization: "Bearer ${api_key}"` header.

`http.query` supports string, number, and boolean query parameters. Exact variable
references retain their types, such as `query: {timestamp: "${checkpoint}"}` for
server-issued SSE checkpoint numbers. `http.response_format: sse` projects a finite
response as `{events: [{event, data}], last_event, raw}`. JSON data is decoded,
other data stays text, and only blank-line-terminated events with data dispatch.
An incomplete terminal frame cannot satisfy a done assertion. Parsing is bounded
to 4 MiB and 16384 events. Go/C, JS, and Flutter use
`api/giztest/testdata/http_sse_vectors.json` for shared conformance tests.

`server.peer.sync.giztest.yaml` covers initial reset, continuation, unchanged
state, owner isolation, creation, coalesced final updates, deletion, device
reconnect, stale checkpoints, and invalid timestamps or missing/invalid/revoked
API keys. `go test ./cmd/internal/server -run '^TestPeerSyncGiztest$' -count=1`
starts real Server and Edge processes over temporary state. Devices connect
through Gateway/WebRTC, and Edge forwards HTTP SSE to the authoritative Server.
The report requires all 23 steps and both cleanup steps to pass; ordinary Go CI
runs this test too.

JavaScript and native Flutter reuse the same scenario. Build the Flutter runner,
set `GIZCLAW_SYNC_FLUTTER_RUNNER` to its executable, and run
`go test -tags=gizclaw_sdk_e2e ./cmd/internal/server -run '^TestPeerSyncSDKGiztests$' -count=1`.
Missing runners and execution failures fail rather than counting validation as
acceptance. The C controller SDK currently has no `/sync` route, so its runner
explicitly marks this scenario unsupported; Go/C share decoder unit coverage.

A `client_rpc` step names `client.mhs.v0.read/write`, `client.tool.v0.invoke/list`, or `client.rpc.methods.list`. For an invoke step, `tool` selects the predefined `ClientTool` payload. The runner installs the scripted provider response when the client connects; `response: {error_code: 3}` answers a canonical error. Uninstalled tools answer `UNIMPLEMENTED`, and `expect_calls` proves that a later HTTP call reached the provider. A Server-side validation case expects zero calls.


A `reconnect` step drops that client's Peer connection and dials a replacement
on the same identity, reproducing how a device reaches the Server again after a
reboot or a network switch. The Server ends such a transition exactly when a
replacement connection arrives for the same owner; until then control routes
answer `409 DEVICE_OFFLINE`. The optional `await_ms` bounds the redial and is
capped at 60000. The step completes after one RPC round trip on the replacement,
because behind an Edge the dial returns before the Edge's tunnel session reaches
the Server. The scripted providers are reinstalled on the new connection
and keep their call counts, so `expect_calls` asserts the total across both.
A scenario installs one `response` per method, so the device reports the same
values before and after; what a step after `reconnect` asserts is that a control
route recovered from `409`, not that a method answered differently.

Giztest never performs Admin Apply. Standard Docker setup applies all fixtures,
including the dedicated RuntimeProfile and run-scoped registration token, once
before JavaScript, C/cgo, Go, CLI, or Giztest starts. A pre-provisioned remote
target may instead provide `GIZCLAW_TEST_ENDPOINT` and
`GIZCLAW_TEST_REGISTRATION_TOKEN` directly.

### Eino first-response qualification

Run the provider-backed Eino release gate from a clean tracked worktree:

```sh
bash tests/gizclaw-e2e/run_eino_first_response_tests.sh
```

The runner builds one CLI revision, starts one isolated Server/Edge stack, and
runs the same ten-task text-only, configured-ASR Push-to-Talk, and Realtime
documents through Server and Edge at `--parallel 1` and `--parallel 8`.
Voice-enabled cases record a non-empty transcript within 700 milliseconds as
the ASR transport qualification, then continue to enforce the separately owned
end-to-end release gate of assistant text within 2 seconds and assistant audio
within 3 seconds, all from the completed-input origin. Passing the transcript
qualification does not make a red end-to-end result pass. Separate Push-to-Talk
and Realtime terminal roundtrips verify text/audio EOS, and all scenarios
require their three cleanup steps.
The atomic `testdata/eino-first-response/manifest.json` records the Git revision,
dirty state, fixture hashes, redacted report hashes, task and cleanup counts,
and maximum observed transcript/text/audio timings without recording endpoint or
credential values. A dirty exploratory run must opt in with
`GIZCLAW_E2E_ALLOW_DIRTY=1`; it is not release evidence.

The matrix qualifies the exact RuntimeProfile resources applied by the stack.
A warm follow-up pass cannot replace a failed sample, and changing the chat
Model, upstream revision, tenant, endpoint, ASR Model, or Voice invalidates the
previous receipt. GizClaw does not add retries or automatic Provider fallback
to make this gate pass.

Audio and binary values remain in bounded memory with declared `media_type`,
`codec`, and `max_bytes`. `save_as` assigns a variable and never writes a file.
An `audio` or `binary` input variable that declares `env` reads standard base64
bytes from that environment variable; the runner decodes them and applies
`max_bytes`, so provider-free scenarios can push a committed fixture.
`speech.cache: run` is limited to saved synthesis steps. It caches one successful
immutable input fixture per document, step, and resolved request for the current
CLI invocation, then gives every repeated task its own byte copy. This preserves
isolated task variables without turning input-fixture TTS capacity into the
Workflow concurrency target.

For `server.speech.transcribe`, Giztest derives the upload `content_type` from
the typed audio variable and the runner's conversion. Ogg/Opus is decoded to
16 kHz mono PCM; matching `pcm_s16le` input passes through with that same wire
type. Other audio formats fail before the RPC opens. The document does not own
this wire metadata.

Push-to-talk `peer_stream` input uses the device lifecycle on one logical
StreamID: control-only BOS, audio BOS, Opus packets after the SDK receives
`AUDIO_INPUT_READY`, audio EOS, then control-only EOS. `pacing` applies only
to audio packets and adds no delay between control boundaries.
`/response_count` in the result and evidence counts assistant response StreamIDs
with content that were neither ignored nor interrupted. A single PTT turn can
assert 1 even when the server mixes several replies into one audio downlink.
Assistant terminal completion continues collecting output for 250 ms after
the first complete reply. `reply_observation` sets another positive Go duration;
the PTT regressions use 1 second to include late second replies. This is a
bounded observation, not proof against output beyond that window. Empty input,
`first_response`, `input_sent`, and transcript completion use their own bounds.
Audio input also reports `/input_packets`, `/input_ms`, and `/pushed_packets`.
After recording and VAD tail silence, single-turn realtime steps keep uploading paced silence on the same route until response completion, interruption or cancellation. This keeps long replies from idling out the upstream provider. Silence does not extend `/input_ms`; actual frames count toward `/pushed_packets`. `completion: input_sent` stops after its original input finishes. Continuous-message EOS marks final delivery; scenarios that inspect persisted History still declare `wait_for_history: true`.
Audio BOS waits 500 ms after control BOS by default. `hold_before_audio` can
set another nonnegative Go duration for a different device threshold. PTT
omits wire `input_mode`; Workspace parameters determine the actual input mode.
`eino-voice-assistant.push-to-talk-long-input.giztest.yaml` sends at least 60
seconds of multi-sentence speech, trims tail silence before release, and requires
one reply with matching text and audio EOS.
`eino-voice-assistant.push-to-talk-short-history.giztest.yaml` verifies that a
short utterance whose final ASR arrives after input end keeps one user history
entry with nonempty text and a downloadable recording. `replay_available` alone
is not evidence of an audio asset.

`peer_stream.terminal_label` defaults to `assistant`; that completion requires
text and audio EOS boundaries from the same response, with nonempty content
for each required modality. Late EOS events without an observed BOS or content
do not complete a turn, and EOS events from different StreamIDs cannot be combined.
Turns that complete on the
persisted user transcript declare `transcript` explicitly.

`peer_stream.overlap_input: true` repeats the declared audio input on the same PeerStream.
It supports `push-to-talk` and `realtime`. After sending the first input (including realtime
VAD tail silence) and receiving first-response audible assistant audio, it starts the second input
without closing the stream or sending an explicit interruption. An already completed first
audio response fails. Success requires the second input's first audio packet to be successfully
sent before receipt of the first response's audio EOS. Both responses must close their text
and audio routes; the second must contain text and audio and complete without errors.
A first response reporting `interrupted` after the second input is allowed and recorded as
`first_response_interrupted`; the test does not require a particular provider interruption policy.

Go also supports text overlap with two nonblank text inputs. A new subscription can receive the prior
narration's tail: responses received before the first text input's EOS commit are excluded by StreamID,
including later packets with the same ID. The actual current response must still satisfy the overlap
and completion conditions. See the [overlap implementation](https://github.com/GizClaw/gizclaw/blob/main/cmd/internal/commands/giztest/peer_stream_overlap.go)
and its deterministic regressions.
Only `mode`, `input`, `pacing`, and PTT `hold_before_audio` can accompany this option; use the step `timeout` for the bound.
Results include `input_overlap`, `session_connection_reused`, `second_input_sent`,
`first_audio_ms`, `second_input_audio_ms`, `first_audio_eos_ms`, and second-response EOS flags.
The Doubao, Eino, and Eino `*-overlapping-input.giztest.yaml` scenarios cover both input
modes in the Go runner. JavaScript and Flutter runners skip the unsupported `peer_stream` operation.
PTT overlap scenarios explicitly set `hold_before_audio: 0ms` to send audio immediately after
control BOS. Control BOS interrupts the old response; the default 500 ms button hold belongs
to other PTT scenarios and cannot guarantee that second-input audio precedes the old response's EOS.

Empty assistant BOS events do not establish response ownership; actual text or audio content does. The scenarios use a single Chinese counting request to reduce extra VAD turns caused by pauses within the recording.

`peer_stream.completion: first_response` is the bounded deployment-probe
alternative. `require_text` and `require_audio` select its required modalities
and both default to true. Every required modality needs its corresponding
positive `first_text_timeout` or `first_audio_timeout` Go duration; a disabled
modality omits its deadline, and at least one modality must remain required.
PTT deadlines start after input is pushed. Realtime starts its response clock
after the last speech packet, before tail silence finishes; reading and input
pacing remain concurrent. The runner succeeds after input has been sent and it
has observed the first
assistant content for every required modality (a non-empty text fragment, or
the first audible audio frame); it does not wait for
either EOS. A missing required modality fails with
`deadline=first_text_timeout` or `deadline=first_audio_timeout`. This completion
cannot be combined with `interrupt_after`, `terminal_label`, or
`wait_for_history`.

Only eligible assistant output contributes to an audio turn's first response
and deadline rescue. PTT reads before input and excludes responses first seen
before the first input EOS write, including those responses' later packets and
terminal events. Recent response IDs are scoped to the task and client, survive
logical stream close/reopen, and cover a retained session's queued output.
Realtime also excludes known earlier responses, while allowing fresh replies
to arrive during paced input and report zero latency. The two-turn runtime
regressions for both subscription lifecycles are in
`cmd/internal/commands/giztest/peer_stream_conversation_test.go`.

For `interrupt_after`, a response already admitted by the operation still updates
interruption bookkeeping and reports terminal errors after the replacement PTT
input excludes its later payload. The stricter `await_rearm` contract checks all
assistant error EOS before ownership filtering, including known earlier IDs.

`peer_stream.idle_timeout` (Go duration, optional) bounds inactivity instead of
total length: the runner arms the timer after the turn input is pushed, resets
it on every received chunk regardless of label, re-arms it after an
`interrupt_after` replacement turn, and stops it once the terminal EOS is
accepted. A stall fails the step with `peer_stream idle timeout exceeded`,
while a long reply that keeps streaming passes. The step `timeout` and the
document `timeout` remain absolute bounds; when both kinds are set the earlier
expiry wins. `peer_stream` evidence always carries `events` and
`last_event_ms`, adds `idle_timeout_ms` when the field is set, and on failure
names the bound that fired as `deadline` (`idle_timeout`,
`first_text_timeout`, `first_audio_timeout`, `timeout`, or `cancelled`). Failed
steps keep the evidence their operation returned next to
`error`, so reports distinguish a stall from an over-long reply. `gizclaw test
validate` rejects unparsable or non-positive `idle_timeout` values.
Interactive `review` files must run alone in an attached terminal with
`--parallel 1`.

A continuous realtime-route regression can retain the same logical
`gizcli.PeerStream` with a task-scoped `peer_stream.session`. The first
`mode: realtime` step sets both `session` and `keep_open: true`; a later
realtime step for the same client uses that `session` with
`await_rearm: INPUT_ROUTE_RELOADED`. The latter first consumes the exact
retryable user-audio EOS for the old route, sends a fresh BOS, and only then
sends its declared audio input. The Go runner also lets later steps use the same
`session` and `keep_open: true` without re-arm: it sends a new BOS immediately
to start another turn while the previous response is pending. Consumed,
cross-client, or cross-task sessions cannot be used for re-arm.

From waiting for reload through completion of the replacement response, any assistant EOS error code or message fails the step, including `interrupted`; error-free EOS and the exact input-reload notification remain valid.

Persistent sessions cannot be combined with `retry`, `interrupt_after`, or
`finally`. A re-arm step closes the consumed session after success unless it
also sets `keep_open: true` to retain it for another re-arm. On task success,
failure, timeout, or cancellation, the runner closes every unconsumed session
before RPC finalizers. Reports record only boolean evidence such as
`session_connection_reused`, `reload_eos_observed`, `replacement_bos_sent`,
and `stream_id_changed`; they do not record raw stream IDs, audio payloads, or
transcripts.

The corresponding JavaScript Client WebRTC integration regression runs in the
`audio-reload` mode of
`tests/clients/js/streams/peer_conversation_lifecycle_e2e.test.ts`. It
activates the SDK's `createContinuousAudioRouteRearm` owner on the same Event
channel. The owner installs and removes its own Event subscription; Client code
does not dispatch EOS events into it. It keeps the realtime user-audio route and
uplink track active, consumes the `INPUT_ROUTE_RELOADED` EOS, sends a fresh BOS
after reload, and reports the replacement stream ID to the Client. The test then
sends a second audio segment and waits for a response with the same microphone
source, track, Event channel, and PeerConnection. The test must not frame the
replacement BOS itself; doing so would verify only the Server protocol, not
JavaScript Client recovery.
When TTS is outside the behavior under test,
`GIZCLAW_E2E_INPUT_PCM_PATH` may select a pre-decoded, non-empty mono signed
16-bit `.pcm` fixture below `tests/gizclaw-e2e/testdata/pcm/`. The resolved
regular file is limited to 16 MiB. `GIZCLAW_E2E_INPUT_PCM_SAMPLE_RATE` defaults
to 16000 and must be a positive integer divisible by 100. This bypasses only
input-fixture synthesis, not the realtime WebRTC route or its post-reload
response checks.

When `peer_stream` receives assistant Opus, its result and redacted evidence
expose receiver-side pacing under `audio_pacing`: `packets`, `audio_ms`,
`target_span_ms`, `receive_span_ms`, `mean_packet_ms`, `mean_interval_ms`,
`p95_interval_ms`, `max_interval_ms`, `drift_ms`, `absolute_drift_ms`,
`buffer_surplus_ms`, and the continuous-playback simulation `prebuffer_ms`,
`underruns`, `underrun_ms`, `max_underrun_ms`, and `minimum_buffer_ms`. Intervals
use the stream reader's monotonic receipt time. A separate stage decodes Opus,
classifies audibility, and observes events after that timestamp, so its work,
assertions, persistence, and PortAudio playback cannot delay the next receipt
measurement. A positive `buffer_surplus_ms` means network delivery is ahead of
the Opus media clock.
`max_interval_ms` remains diagnostic: one arrival gap can exceed 100 ms while
the 500 ms prebuffer still carries continuous playback. The Doubao realtime
roundtrip gates playback with zero underruns and a positive minimum buffer,
alongside mean/P95 cadence and an upper bound on buffer surplus, rather than
a hard maximum gap. A covered arrival gap can lower cumulative buffer surplus
below the 500 ms pacing target without interrupting playback, so the roundtrip
does not impose a lower bound on that diagnostic value.
All `*_ms` values use milliseconds. `target_span_ms` is the sum of every packet
duration except the last, `drift_ms = receive_span_ms - target_span_ms`, and
`buffer_surplus_ms = -drift_ms`. P95 uses nearest-rank selection over arrival
gaps. With one packet, only `packets` and `audio_ms` are present; with no
assistant Opus, `audio_pacing` is absent.

The playback simulation replays the arrival trace through a client that
buffers `prebuffer_ms` (500 ms) before it starts and then consumes audio on
its own clock. `minimum_buffer_ms` is the lowest the buffer ever falls; a
negative value means one gap outlasted the audio held at that moment, which
the listener hears as a stall. `underruns` counts those stalls and
`underrun_ms` and `max_underrun_ms` report the total and longest silence.
A single stall cannot move the P95 interval, so playback continuity is
asserted through `underruns` and `minimum_buffer_ms` instead. A reply
shorter than `prebuffer_ms` only starts once every packet has arrived and
cannot underrun, so only `prebuffer_ms` is reported.
Giztest documents assert these paths through ordinary numeric `expect`
constraints rather than a separate pacing schema.
`eino-voice-assistant.push-to-talk-roundtrip.giztest.yaml` and
`doubao-realtime-conversation.realtime-roundtrip.giztest.yaml` require 20 ms
Opus frames, a mean interval from 12 through 21 ms, P95 no greater than 30 ms,
maximum interval no greater than 100 ms, at least 101 packets, no underruns
with a positive `minimum_buffer_ms`, and final buffer
surplus from 450 through 550 ms. The two cases cover push-to-talk and realtime
delivery respectively. Those ranges permit bounded recovery around the 500 ms
target without demanding an unrealistic exact 20 ms arrival for every network
packet.

Both of those cases exercise a single turn, where the downlink pacer is
building its target for the first time. The turns that follow are the ones that
regress: the idle wall clock between them is not audio the client consumed, so
charging it to the pacer makes every later turn arrive ahead of real time.
`eino-voice-assistant.push-to-talk-multi-turn-pacing.giztest.yaml` and
`eino-concurrency-assistant.push-to-talk-multi-turn-pacing.giztest.yaml` take
three turns against one Workspace and require at least 200 packets on each, a
`buffer_surplus_ms` no greater than 700 ms, no underruns, and a positive
`minimum_buffer_ms`. The packet floor keeps a short reply from satisfying the
pacing assertions without exercising them, since the surplus a broken pacer
accumulates grows with the length of the turn. The two cases cover the eino
and eino drivers, which share the same cascaded text-to-TTS downlink.

`first_audio_ms` records the first **audible frame**, not the first audio
packet. The runner decodes every Opus packet on the stream reader at 16 kHz
mono and counts a frame as audible once its decoded peak reaches about
-42 dBFS (sample magnitude 256): provider TTS output opens with a low-level
lead-in before speech (measured peaks up to about 210), and speech onsets
measure 300 and above. A payload that cannot be decoded, and non-Opus audio,
count as audible, as every payload did before silence could be told apart.
Silence received ahead of the first audible frame is summed on the Opus clock
as `leading_silence_ms`, and the part of it that decodes to exact digital
silence is reported again as `leading_digital_silence_ms`. It records what the
receiver observed, not who produced it: the downlink mixer fills a track that
has no buffered audio with digital silence, and a provider could emit it too.
Both are accumulated per stream and reported for the
stream that produced the first audible frame, so the tail of an earlier reply
still arriving from the downlink buffer is not charged to this one. Both are
present in the `peer_stream` (including `listen`) result and evidence, and
that time is not credited as first audio. The `first_response` audio deadline
and the `overlap_input` second-turn start use the same definition.
`eino-concurrency-assistant.push-to-talk-leading-silence.giztest.yaml` takes
three turns on one Workspace and requires `leading_digital_silence_ms` of at most
80 ms and `leading_silence_ms` of at most 200 ms on each: a reply track created
before its TTS has decoded audio makes the mixer send digital silence for it
first, the pacer delivers that silence into the device buffer faster than real
time, and the device must play it before the reply can be heard. The 80 ms
bound leaves room for the 60 ms preroll the server keeps ahead of speech,
should a provider's lead-in be digital silence, plus one 20 ms frame for a
track that opens a frame before its first write lands. The 300 to 600 ms
low-level lead-in provider TTS emits before speech is trimmed by the server to
that preroll, which the `leading_silence_ms` bound holds it to.

`workspace_relay` connects two selected Workspaces in one task as one bounded
conversation: the tester Workflow owns test intent, generated user behavior,
semantic evaluation, and its final verdict, while Giztest owns transport,
framing, `max_turns` and fixed byte/event bounds, attribution, failure stages,
and cleanup. Forwarding is streaming — the first eligible text fragment or
arrival-paced Opus packet reaches the receiving Workspace before the source
response completes, with a receiving-side stream ID and user role — and the
terminal response is captured without being forwarded. Reports keep per-client
turn counts, `{min, max}` latency/size aggregates, and the terminal side.
`terminal_media` may explicitly separate a text-forwarded turn from its Opus
audio EOS boundary. `idle_timeout` bounds inactivity per active turn, resets on
active-side progress, and records deadline, client, turn, last-event, and
observed-media evidence when it fires. Audio relays retain bounded assistant
text for assertion and terminal capture without forwarding duplicate text.
Reports remain content-free by default; local `--evidence full --report <path>`
adds bounded relay text plus the transcript a `server.speech.transcribe` step
recognized. Full evidence can also retain PeerStream inputs, audio bytes and
supported RPC resource evidence; see [CLI usage](/en/using/cli) for its content
and standalone recording behavior. Treat these artifacts as sensitive.
`workspace-relay.eino-voice-assistant.two-rounds.giztest.yaml` and
`workspace-relay.doubao-realtime-conversation.two-rounds.giztest.yaml` each run
two exchanges using a fixed arithmetic request, for four relay turns. Assertions
check both participant counts, nonempty replies, audio delivery and the terminal
side. Every relay turn completes on audio EOS; the fixed source uses the existing
Voice adapter to provide audio. `run_workspace_relay_tests.sh` runs
both cases in one isolated Docker stack and verifies cleanup and content-free
reports. No player model, semantic verdict or score is part of this gate.

### Eino audio input comparison

```sh
bash tests/gizclaw-e2e/run_audio_input_comparison_tests.sh
```

`eino-audio-input` compares two [audio input paths](/en/developing/gizclaw/services/ai#eino-audio-input-path) using the same upstream `doubao-seed-2-1-lite-260915` and `multilingual-voice`. Both Profiles use `asr` (`volc-bigasr-sauc`). The main Profile configures only `realtime_asr_model` to exercise PTT fallback; `e2e-audio-asr` configures only `ptt_asr_model` to exercise realtime fallback. `e2e-giztest` binds `audio-llm` to `doubao-lite-audio-chat`, sending original audio to Eino with sideband ASR transcription; `e2e-audio-asr` binds the alias to text-only `doubao-lite-chat`, sending ASR text to Eino. Workflow does not select ASR, and Workspace selects input mode only. The script starts one isolated stack and runs `benchmark.eino-audio-input-comparison` for Mandarin, Sichuanese, Cantonese, English, Japanese and Spanish, comparing transcripts, replies and latency for the same recording. `setup/audio_input_comparison.py` saves reports, logs and transcript/text/audio timings to `testdata/audio-input-comparison/`. Each path keeps collecting for 30 seconds after reply completion to observe late independent ASR output; first-text and first-transcript latency still use actual arrival times. Acceptance checks both input-path selections, nonempty transcripts and replies, text/audio delivery and EOS, and successful cleanup. The runner exit status and document/step results must pass for both paths. Transcripts and answers remain diagnostic evidence; language recognition accuracy and answer content are not acceptance criteria. `GIZCLAW_AUDIO_SAMPLES=mandarin,cantonese` selects samples; `setup/audio_input_comparison_test.py` verifies parsing and rejects incomplete execution without scoring model semantics.

A `peer_stream` result's `/transcript` contains non-interim `transcript` text, `/reply` contains `assistant` text, and `/text` retains all text in arrival order. `eino-audio-input.push-to-talk-transcript` verifies direct Model audio alongside independent ASR and History recording. `eino-audio-input.path-selection` uses RPC to verify direct PTT audio, realtime ASR text, and PTT ASR text under a Profile binding a text-only Model. Workspace selects input mode only.

### Broadcast scenarios: listen, parallel, and input_sent

In SFU Workspace broadcast scenarios the response appears on the other clients
in the room rather than on the sender. The runner provides four extensions for
that, each following the existing schema, validation, evidence, and timeout
conventions:

- `peer_stream.mode: listen` is a receive-only operation. It requires a Go
  duration `duration` (positive, at most 5m), pushes no input, and records every
  chunk the PeerStream delivers within that window. An Opus blob with any label
  counts as received audio, because SFU downlink labels identify the remote
  participant. The result exposes `audio_bytes`, `packets`, `events`,
  `streams`, `first_text_ms`, `first_transcript_ms`, `first_audio_ms`,
  `leading_silence_ms`, `leading_digital_silence_ms`, `last_event_ms`, `duration_ms`, `listened_ms`, bounded `text`, `audio_pacing`, and `/audio` in the same encoding as the
  existing `peer_stream` result (Ogg/Opus, present only when a `/audio` capture
  is declared and audio arrived, bounded by the output variable's
  `max_bytes`), so it feeds `server.speech.transcribe` directly. Receiving no
  audio is not an error; the document asserts `audio_bytes` with `expect`.
  `first_text_ms`, `first_transcript_ms`, and `first_audio_ms` are measured on
  the same clock — milliseconds from the moment the listen window opens, and 0
  when nothing of that kind arrived — so an agent-initiated greeting
  (`conversation.initiative: CONVERSATION_PARAMETERS_INITIATIVE_AGENT`) can gate
  its first-text latency as well as its first-audio latency. Only an explicit
  `transcript` label counts as a transcript; every other text fragment counts
  toward `first_text_ms`, matching how any Opus blob counts as received audio.
  A listen may sit in the same `parallel` step as the speaking client's own
  turn: both children share that connection's single Peer Event Stream
  subscription, and the speaker's own audio never comes back
  (mix-minus-self), so the sender asserts `audio_bytes` equal to 0. Listen
  cannot set `input`, `pacing`, `interrupt_after`, `idle_timeout`,
  `completion`, `terminal_label`, `require_text`, `require_audio`,
  `wait_for_history`, `session`, `keep_open`, or `await_rearm`. The step fails
  when the PeerStream closes before the window ends, when the step or document
  timeout expires, or when a terminal error arrives.
- SFU send probes use `measure_first_packet: true` with `completion: input_sent`
  to record the first nonempty Opus packet. Same-task listeners correlate its
  unique ID and sender, separating startup wait from send-to-receive latency.
  An empty array means no corresponding packet could be proved, not zero latency.
  See [CLI packet timing](/en/using/cli) for fields and monotonic clock boundaries.
  Regression tests cover holds, delivery delay, fan-out, repeated audio, lost/self/
  failed delivery, PCM preservation and the Schema contract.
- Step-level `parallel`. A `parallel` step owns a list of child steps, starts
  every one of them at the same moment, waits for all of them, and reports
  them together, so "one client speaks while another listens" needs no
  separate synchronization step. A child is a plain step body: `client` plus
  exactly one `peer_stream` operation in any mode, between 2 and 16 of them,
  each with an `id` that is required and unique across the whole document. A
  child cannot declare `parallel`, `barrier`, `retry`, `timeout`, `save_as`,
  `capture`, `expect`, or `expect_error`, and cannot use a persistent
  peer_stream session: the assertions belong to the parallel step. A child may
  declare `delay`, a positive duration up to one minute, and then starts that
  long after the group is released instead of with it. That is the one way to
  place a child's window inside another child's activity, which a contention
  scenario needs: a speaker's own utterance opens on its first voiced frame,
  so a window that starts with the group measures the leading silence, when
  the speaker was still an ordinary listener. `delay` is rejected on any step
  that is not a parallel child, because a plain step already runs in order and
  a delay there would only be a sleep hiding a missing wait. The
  parallel step itself keeps `id`, `timeout`, `capture`, `expect`,
  `expect_error`, `retry`, and `save_as`, takes no `client`, and is not
  allowed in `finally`.
  The step's result is an object keyed by child `id`, so `capture` and
  `expect` address one child's result with a `/<child_id>/...` JSON pointer; a
  pointer that names no declared child is rejected by validation. The runner
  resolves every child's inputs on the task goroutine first, because
  `Variables` is not safe for concurrent use, and releases the children only
  once all of them are prepared; when one child fails to prepare, the step
  fails and no child starts.
  The step's `timeout` bounds the whole group: on expiry the runner cancels
  every child, waits up to 30s more for them to release their PeerStream, and
  reports each child's own outcome. A child that ignores cancellation is
  recorded as unfinished and still owns the task's shared clients, so the task
  ends there and reports it: `finally` steps and client teardown are skipped
  rather than run against a stream that is still in use.
  One failing child fails the parallel step, and the report's `children` array
  keeps every child's `status`, `duration_ms`, `error`, and evidence. Play
  mode does not support parallel steps, and a driver that cannot run steps
  concurrently does not list the `parallel` operation, so such a document is
  rejected or skipped by `validate` instead of failing at run time.
- `peer_stream.empty_input: true` is valid for `push-to-talk` only. It sends
  control-only BOS/EOS on one StreamID without opening an audio channel or
  sending frames, matching a device released before its first captured frame.
  It cannot combine with `input`, `cancel_input`, `require_text`,
  `require_audio`, `interrupt_after`, or `completion: first_response`. Default
  completion observes the `idle_timeout` quiet window after sending (250 ms
  when omitted) and rejects assistant text or audio. No reply EOS is required.
  `completion: input_sent` only confirms delivery of the input.
- `peer_stream.cancel_input: true` is valid for `push-to-talk` with audio
  `input` only. It sends control BOS, audio BOS, and the audio packets on one
  StreamID, then terminates the turn with a bare control-only `canceled` EOS
  without an audio EOS, matching device mid-capture cancellation. It cannot
  combine with `empty_input`, `overlap_input`, `require_text`, `require_audio`,
  `interrupt_after`, `wait_for_history`, `terminal_label`, `reply_observation`,
  `expect_terminal_error`, `measure_first_packet`, or
  `completion: first_response`. Default completion observes the `idle_timeout`
  quiet window (250 ms when omitted), accepts a matching `canceled` transcript
  EOS echo, and rejects assistant content or unexpected terminal errors.
- `peer_stream.trim_trailing_silence: true` is valid for `push-to-talk` with
  audio `input` only: before the turn is sent, the runner drops every Opus
  packet after the last voiced one (decoded peak of about -30 dBFS or more),
  so the EOS follows the last word the way a device ends a turn when the key
  is released as the word ends. Synthesized input otherwise ends with a
  decaying tail and silence that a device never sends. It cannot be combined
  with `empty_input` or `overlap_input`, and input without a voiced packet
  fails the step.
- `peer_stream.completion: input_sent` is valid for `push-to-talk` and
  `realtime`: the step completes once the input is fully pushed (including the
  EOS for push-to-talk) without waiting for its own text or audio output and
  without a terminal label. It cannot be combined with `first_text_timeout`,
  `first_audio_timeout`, `wait_for_history`, `require_text`, `require_audio`,
  `interrupt_after`, or `terminal_label`. The result adds `input_sent`,
  `input_packets`, `input_ms` (the Opus duration of the declared input),
  `pushed_packets` (realtime includes the tail silence), and `input_sent_ms`,
  and keeps counts of any output that happened to arrive while pushing.

```yaml
steps:
  - id: alice_speaks
    timeout: 20s
    parallel:
      - id: bob_listen
        client: bob
        peer_stream:
          mode: listen
          duration: 8s
      - id: alice_speak
        client: alice
        peer_stream:
          mode: push-to-talk
          input: ${alice_audio}
          completion: input_sent
    capture:
      bob_received: /bob_listen/audio
    expect:
      /bob_listen/audio_bytes: {minimum: 2000}
      /bob_listen/packets: {minimum: 50}
      /alice_speak/input_sent: {equals: true}
  - id: bob_transcript
    client: bob
    speech:
      method: server.speech.transcribe
      request: {model_name: asr, language: zh-CN}
      input: ${bob_received}
    expect:
      /transcript: {contains: 今天的天气非常好, normalize: [case, punctuation, whitespace]}
```

### Ten- and twenty-lane Workflow concurrency and interruption

The fixed entrypoint selects ten explicit `benchmark.*-10|-20.giztest.yaml`
files. Each file's `repeat` creates 10 or 20 independent Peers and Workspaces;
tasks wait at that file's barrier, and CLI `--parallel` is the only concurrency
control:

```sh
bash tests/gizclaw-e2e/run_workflow_concurrency_10_tests.sh
bash tests/gizclaw-e2e/run_workflow_concurrency_20_tests.sh
```

Each fixed entrypoint selects ten required files covering ordinary and
interruption scenarios for Realtime, Realtime Duplex, Eino, and
Translate. The 10-lane gate must pass before the 20-lane gate on the same
repository head. Repeats within one file share one barrier, while one global
worker pool schedules tasks from every selected file. Reports therefore retain
document and repeat ownership rather than presenting the total task count as
one Workflow's concurrency. Every task keeps its own physical connection,
Workspace runtime, and PeerStream until terminal output and cleanup complete.
Voice-input benchmarks cache the immutable synthesized input in memory and place
their barrier after Workspace and input preparation, so the measured wave starts
10 or 20 ready PeerStreams together rather than concurrently load-testing TTS.
Redacted task/step evidence, container resource samples, and 20-lane runtime
profiles are stored under ignored `testdata/workflow-concurrency/`.

Each entrypoint validates the complete `.env` before Docker setup. Environment
variables cannot change coverage or concurrency, and retry, provider fallback,
or replacement sessions cannot manufacture a pass. A terminal failure becomes a
provider-only `SKIP` only when every cause is a complete structured Volcengine
error with a `4xxxxxxx` or `5xxxxxxx` code. Transformer-owned provider-completion
guards still fail the test. Any local protocol,
deadline, setup, runtime, or cleanup error mixed into the wave still fails it;
the provider failure artifact remains available. The 20-lane entrypoint also
enables runtime profiling and succeeds only when a complete non-empty
`manifest.json` is collected. Resource samples and profiles support diagnosis;
they are not proof of leak freedom, a provider SLA, or production capacity.

Human audio review is separate from the automated gate:

```sh
bash tests/gizclaw-e2e/run_human_review_tests.sh
```

The disruptive Edge and provisioned Volc LogStore selections have their own
fixed entrypoints:

```sh
bash tests/gizclaw-e2e/run_edge_failure_tests.sh
bash tests/gizclaw-e2e/run_gateway_capacity_tests.sh
bash tests/gizclaw-e2e/run_gateway_capacity_100_tests.sh
bash tests/gizclaw-e2e/run_gateway_capacity_500_tests.sh
bash tests/gizclaw-e2e/run_gateway_capacity_1000_tests.sh
bash tests/gizclaw-e2e/run_gateway_capacity_1000_soak_tests.sh
bash tests/gizclaw-e2e/run_turn_relay_tests.sh
bash tests/gizclaw-e2e/run_observability_tests.sh

GIZCLAW_E2E_VOLC_LOG_ENDPOINT=... \
GIZCLAW_E2E_VOLC_LOG_REGION=... \
GIZCLAW_E2E_VOLC_LOG_TOPIC_ID=... \
  bash tests/gizclaw-e2e/run_volc_log_tests.sh
```

The observability entrypoint sends one real AI text turn through Edge to the
Server. Server and Edge `giz_webrtc_*`/`giz_edge_webrtc_*` samples go to an
E2E-only Prometheus Remote Write protocol fixture, while Server system logs go
through the real Volc TLS driver into a local TLS HTTP protocol fixture. Acceptance queries the fixture for
the core metric families and `node_role=application|edge`, then uses Admin Log
Query to retrieve the user input, the AI response actually delivered, and the
`turn_started`, `agent_input_first_push`, `output_first_event`, and
`turn_terminal` lifecycle stages under one
`(peer_public_key, tunnel_session_id, turn_index)`. The default Docker E2E
memory metrics Store and stderr log behavior remain unchanged.

Credential-backed GizClaw entrypoints, including capacity and the focused
Server relay lane, require the same complete `tests/gizclaw-e2e/.env`. The
isolated relay-recovery lane generates runtime-only fixture credentials instead
of consuming provider credentials.

### Gateway capacity and relay qualification {#gateway-capacity}

The gateway-capacity entrypoint fixes the local
one-Server/two-Edge selection at the 100-session baseline. Its clients still
terminate at Edge, while every physical Edge-to-Server connection is
relay-only through two digest-pinned Coturn 4.7.0 members. Each Edge holds four
gateway upstream associations plus one control/HTTP upstream, so the fixed
topology has ten live Coturn allocations even though logical sessions use only
the four gateway associations per Edge. In addition to
connection hold and ping rounds, all 100 sessions synchronously upload and
download 4 MiB each, with aggregate throughput measured over one shared
wall-clock interval. The single-session control uses a sustained 32 MiB
payload. Each direction must reach 200 Mbps and retain at least 0.8 of the
same-run single-session rate. The artifact defaults to ignored
`testdata/gateway-capacity-100.json`; set
`GIZCLAW_E2E_GATEWAY_CAPACITY_ARTIFACT` to choose another path. Resource fields
identify their sources: a `go_memstats_sys` fallback for `rss_bytes` is not
process RSS, and an unavailable FD count is `-1`.

The dedicated 100-session burst entrypoint repeats three fresh-stack runs with no ramp,
reports establishment rate and Dial p50/p95/p99, transfers 1 MiB per session
in each direction, and records a sustained 32 MiB single-session control. Its
artifact separates key generation, client PeerConnection, offer, ICE
gathering, HTTP signaling, answer-side PeerConnection/SDP/ICE, and the client
ICE-connected, DTLS-connected, and DataChannel-ready milestones. Only the
client SCTP connected boundary is explicitly unsupported. Its hard gates are
100/100 establishment, at least 20 sessions/s,
Dial p95 at most
1 second and p99 at most 5 seconds, and at least 200 Mbps aggregate in each
direction. The single-session ratio remains a reported diagnostic because a
single local sample is too variable to be a reliable concurrent-throughput
gate.

The dedicated 500-session burst entrypoint uses the same fixed three-fresh-
stack, zero-ramp contract with concurrency 500. Each run assigns exactly 250
sessions to each Edge and requires exactly four upstream associations per
Edge. Hard gates are 500/500 usable sessions, zero establishment, ping,
disconnect, restart, or identity-crossover failures, at least 20 sessions/s,
Dial p95 at most 1 second and p99 at most 5 seconds, and exactly 500 MiB
(500 x 1 MiB) transferred in each direction at no less than 200 Mbps aggregate.
The 32 MiB single-session measurements and aggregate ratios are diagnostics,
not gates. Artifacts are written under ignored
`testdata/gateway-capacity-extended/sessions-500-burst/`; every run records the
exact repository head and dirty state, so publishable evidence must come from
the clean final PR head.

The dedicated 1,000-session burst entrypoint fixes relay-only upstreams, a
clean repository head, three fresh stacks, zero ramp, concurrency 1,000, a
30-second hold, and exactly 500 sessions per Edge across four gateway
upstreams. The load driver uses `GOGC=200` and records that value with
`GOMAXPROCS` in the artifact. This measured harness setting keeps collection
of the roughly 2 GiB client heap from becoming the limiting stage during the
synchronized transfer; current process CPU and completed-GC live-heap evidence
still gate long-lived stability. It does not change production processes,
pacing, timeouts, or the release barrier. Each
run retains the 20 sessions/s, Dial p95/p99, exact 1 MiB per session and
direction, and 200 Mbps gates. A final liveness round runs after the hold.
Logical-session close and Serve completion must finish within 30
seconds, and stopping both Edges must return the fixed ten Coturn allocations
to zero within 15 seconds. Source-qualified Coturn counters are sampled once
per second during every workload, and any live allocation count other than ten
fails the relay qualification. Edge containers receive a 45-second stop grace
and their entrypoint forwards SIGTERM for up to 40 seconds, so the production
30-second Gateway drain can close its physical upstream pool. The separate
15-second Coturn-zero bound starts only after both Edges stop.

The 1,000-session soak entrypoint is intentionally sequential rather than a
replacement workload. It first runs the same three burst repetitions, verifies
that the repository head stayed clean and unchanged, then starts one fresh
zero-ramp 1,000-session stack for a 60-minute hold. Liveness rounds start every
30 seconds. The runner prints a hold heartbeat at least every 30 seconds and at
the start and end of each liveness round. Each line reports established and
active sessions, cumulative and per-round ping results, unexpected disconnects,
open FDs, RSS, goroutines, and the minimum sample count, largest historical gap,
and largest current sample age across Docker roles. A stalled sample stream or
a historical gap above 2.1 seconds also fails immediately. Any excess ping
failure, unexpected disconnect, identity crossover, or overlong ping round makes
the zero-failure qualification irrecoverable, so the runner performs bounded
cleanup instead of waiting for the hold deadline. Every speed run prints progress
at start, completion, and every 15 seconds while active, so missing output is not
treated as healthy execution. The artifact keeps the existing
`speed_test` as the initial checkpoint and adds a distinct `final_speed_test`
plus `speed_retention`.
Initial and final concurrent upload/download each transfer exactly 1,000 MiB
(1,048,576,000 bytes) at no less than 200 Mbps, and each final direction
retains at least 80% of its
initial aggregate and per-session p01, p05, and p50 throughput. The lower-tail
percentiles catch slow-session degradation; p95 and p99 remain upper-tail
diagnostics and are not retention gates.
Fresh-stack HTTP and ready-file waits likewise print the service state and
elapsed time every 15 seconds; silence after Compose startup is not readiness
evidence.
Within one ordered 1,000-session qualification, the runner builds one
run-ID-scoped service image from the required clean head and reuses that exact
image for later repetitions. Containers, networks, volumes, ports, and runtime
credentials remain fresh for every repetition. A failed attempt retains only
the clean-HEAD-scoped image so a retry on that same head avoids another build;
a changed head uses a different tag, and a completed qualification removes its
exact image. After every fresh stack reaches readiness, including the
one that performed the initial image build, a 120-second stabilization window
prints 15-second container-health heartbeats before measurement. Repetitions
that reuse the image follow the same window.
After each 1,000-session fresh stack is removed, a fixed 120-second stabilization
window reports its remaining time every 15 seconds so delayed Docker-VM resource
reclamation is not charged to the next capacity measurement. A failed upload
gate skips download because the run can no longer qualify.

Extended artifact version 18 records actual hold boundaries and qualifies the
first and last ten-minute windows. Median round p99 RTT, RSS, open FDs,
completed-GC Go live heap, and goroutine values may grow by at most 20%. Current
Go heap-object bytes remain diagnostic and are not gated because they vary with
the normal GC cycle; the sampler does not force a GC. CPU and network-rate
comparisons apply the same relative limit with 0.10-core and 1,024-byte/s
absolute noise floors; UDP and UDP6 socket medians may grow by at most 20%.
RSS, CPU, and open-FD samples identify one process and start time. The Docker
roles' UDP counts and network counters come from `/proc/<pid>/net`, which is
container-network-namespace evidence rather than a process-only counter.
The load driver's Darwin/Linux CPU counter is cumulative process user plus
system CPU from `getrusage`; other platforms retain an explicitly named
Go-runtime active-CPU fallback.
Source-qualified samples cover the load driver, both Edge roles, both Coturn
roles, and Server once per second, with a maximum accepted gap of 2.1 seconds.
Cumulative CPU and network counters cannot decrease. Unsupported external Go
runtime fields and load-driver namespace socket/network fields are enumerated
explicitly. Any failed initial gate prevents the hold from starting, and
cancellation still performs bounded session and Docker cleanup.

The 100- and 500-session burst runners preserve their accepted payloads and
gates but now use that relay-only upstream topology. Existing workload fields
remain stable. The current version 18 artifact includes optional final-speed
retention, mandatory bounded-cleanup evidence, and the load driver's effective
`GOGC`; the 100- and 500-session entrypoints explicitly retain `GOGC=100`. A
sibling `*-coturn.json`
artifact records each Coturn
member's one-second live allocation and traffic samples, finished-session byte
counters, traffic delta, and the bounded return to zero after both Edge
processes stop. Each member uses one persistent container-side metric stream so
host-side Docker process startup is not part of every sample. It is accepted
only after a pre-workload sample and a non-decreasing millisecond timeline
with no gap above 2.1 seconds. Equal timestamps are accepted only when distinct
nanosecond samples truncate to the same millisecond. Coturn data describes only
the local test topology.

The standard Docker `turn` role uses the same pinned Coturn image with TURN
REST authentication, a private-container/public-host IPv4 mapping, and a
one-to-one published UDP relay range. Run `run_turn_relay_tests.sh` to verify
that authoritative ServerInfo temporary credentials create a relay-only
Server connection, carry a product Ping, advance Coturn traffic counters, and
clean up. A corrupted client credential must fail without forming the two-sided
allocation pair; the authoritative Server can still create its own valid
one-sided allocation while answering signaling, which project teardown removes.
This focused product evidence does not test the optional embedded Pion TURN
runtime in `pkgs/gizedge`.

When the Docker host exposes container addresses, the capacity script passes
each Edge container's direct endpoint together with the explicit local
`-signaling-base-from-edge` override. The gateway runner otherwise retains the
advertised `transport.endpoint` contract. This avoids published-port proxy
backlog as a load-generator artifact without changing non-local discovery
behavior. The script prints the selected endpoint boundary and falls back to
the published endpoint when direct access is unavailable. WebRTC/ICE still uses
the Edge endpoint candidates on that same external port; the Dial barrier and workload are not paced,
batched, or preconnected.

Relay recovery uses two digest-pinned Coturn members, relay-only upstreams,
a silent UDP fault boundary, and a blocked direct Edge-to-Server UDP path:

```sh
bash tests/gizclaw-e2e/run_gateway_relay_recovery_tests.sh
```

It verifies registration and Ping through the alternate relay after an injected UDP fault,
followed by isolated-stack cleanup. Relay host
failure, drain, capacity, and soak still require deployment qualification.

Throughput benchmarks and the deployed one-versus-three-client comparison:

```sh
go test -tags giznet_e2e ./tests/giznet-e2e/webrtc \
  -run '^$' -bench BenchmarkWebRTCServiceThroughput -benchtime=1x -count=5
go test ./pkgs/gizedge \
  -run '^$' -bench BenchmarkGatewayServiceThroughput -benchtime=1x -count=5
GIZCLAW_E2E_SPEED_MIN_UPLOAD_AGGREGATE_MBPS='<upload floor>' \
GIZCLAW_E2E_SPEED_MIN_DOWNLOAD_AGGREGATE_MBPS='<download floor>' \
go test -tags gizclaw_e2e ./tests/gizclaw-e2e/go/edge \
  -run '^TestGatewaySpeedOneVersusThreeClients$' -count=1 -v
```

The Docker suite records rates by default. A runner with bandwidth headroom can
set `GIZCLAW_E2E_SPEED_MIN_CLIENT_RATIO` and
`GIZCLAW_E2E_SPEED_MIN_AGGREGATE_SCALE`; a saturated link needs independently
measured directional aggregate Mbps floors.

## GenX provider E2E

GenX Transformer integration lives in `tests/genx-e2e/transformer`, using its
existing `package transformer` and public adapter APIs. Tests that require private
implementation state remain beside the adapter in `pkgs/genx/transformers/`.
Local protocol fixtures and live provider tests share this directory and use
separate execution paths. The Doubao PTT fault-injection cases have no build tag,
like the provider-free Match and deterministic duplex regressions, so ordinary
root-module Go and race CI continue to run them without cloud credentials.

From the repository root, run the local cases natively or in Docker:

```sh
go test ./tests/genx-e2e/transformer -run '^TestPTTWebSocket(Recovery|CaptureFailure)$' -count=1
bash tests/genx-e2e/transformer/run_doubao_ptt_docker.sh
```

The Docker entrypoint selects only those local cases, does not enable the live
provider tag, and does not load the credential preflight. The real-provider
entrypoints below enable `gizclaw_genx_e2e` and require the credential inventory.

Provider-backed transformer coverage uses one complete credential inventory:

```sh
cp tests/genx-e2e/.env.example tests/genx-e2e/.env
bash tests/genx-e2e/run_tests.sh
```

For focused live-provider validation of the Seed V2 SDK or adapter, use the fixed entrypoint:

```sh
bash tests/genx-e2e/run_seed_v2_tests.sh
```

Run it on a trusted development host or protected runner with Doubao Speech access and the
same complete credential inventory. It runs normal Seed V2 synthesis and repeated interruption
with `-race -count=1`, checking real audio BOS/data/EOS, replacement-route ordering after two
interruptions, and clean completion of the final turn. Credential, provider, network, timeout,
and race errors fail the command; arguments and environment variables cannot change test
selection. Deterministic truncation, empty audio, and structured error fields remain covered
by the `doubaotts` fake-server regressions.

The MiniMax API key must be paired with the voice base URL for the same region;
the runner does not substitute a default region when
`GIZCLAW_GENX_E2E_MINIMAX_BASE_URL` is missing.

Live calls cover usage metering: `usage_test.go` requires the OpenAI and Gemini
(`GIZCLAW_GENX_E2E_GEMINI_API_KEY`) Generators' streamed and structured calls,
Volc realtime dialog, realtime duplex, AST, and DashScope realtime to report
token records with the correct provider, model, and unit; the realtime tests
keep the session open until the provider's usage arrives. The Volc ASR, Seed V2
TTS, and MiniMax TTS provider tests also assert the millisecond and character
records, and Seed V2's billed characters must equal the Unicode character count
of the synthesized text.

Provider-free Match parity and deterministic duplex behavior remain ordinary
tests and run under `go test ./...`.

## Giznet E2E

`tests/giznet-e2e` exercises the public Giznet transport through gizwebrtc:

```sh
go test -tags giznet_e2e ./tests/giznet-e2e/...
go test -tags giznet_e2e ./tests/giznet-e2e/webrtc \
  -run '^$' -bench BenchmarkWebRTCHTTPRoundTrip -benchtime=1x
bash tests/giznet-e2e/run_coturn_tests.sh
```

The ordinary `giznet_e2e` lane keeps its in-process Pion TURN regression and
requires no Docker. The fixed Coturn runner adds the stricter
`giznet_e2e,giznet_coturn_e2e` selection and starts only static-auth and TURN
REST Coturn roles—never GizClaw Server or Edge. It verifies relay-only packet
and service streams, invalid credentials, allocation cleanup, and finished
traffic counters through public Giznet APIs. It also writes an ignored JSON
artifact with 30 direct/static/REST dials, 200 64-byte stream RTT samples, and
three fresh 32 MiB transfers per path and direction, including raw samples,
phase percentiles, direct-versus-relay ratios, repository state, Docker engine,
and the exact pinned Coturn image. These are local transport diagnostics, not
GizClaw gateway or production performance evidence.

### Edge direct-versus-Coturn capacity {#gateway-relay-capacity}

The GizClaw-owned Edge topology has one canonical local qualification command:

```sh
bash tests/gizclaw-e2e/run_gateway_relay_capacity_tests.sh
```

It requires a clean repository and the Docker E2E credential file. The CLI is
CGO-built once in the Linux Go base image matching Docker's native architecture,
and the load driver is built once on the host. The capacity image only copies
that Linux CLI, the entrypoints, and required configuration; it does not install
npm dependencies, download Go modules, or compile again when Server and Edge
containers start. The command then creates 12 fresh projects: direct and
relay-only Edge upstreams at 100 and 500 sessions, three repetitions each.
Both paths keep the same Server, two Edges, two digest-pinned Coturn members,
fixed subnet, four gateway upstreams per Edge, zero ramp, and 1 MiB upload and
download per session. Direct requires zero Coturn allocations and traffic;
relay requires exactly ten live allocations, traffic growth, and return to
zero after Edge shutdown. It then runs the fixed pure-Giznet direct/Coturn
diagnostic and requires same-head evidence when the product comparison is
material; that diagnostic attributes a delta but never replaces the product
matrix.

Every session also sends 50 non-empty Opus packets at 20 ms cadence through the
unreliable packet lane and completes a following RPC Ping. The ignored run
artifacts contain path proof, timing and throughput, exact packet/byte counts,
role CPU/RSS/FD/socket/network samples, Coturn evidence, and a validated
`comparison.json`. This is bounded one-way transport evidence on one local
Docker host. It does not qualify provider processing, decoded audio, WAN/NAT
diversity, production Coturn/deployment capacity, 1,000-session soak, or the
30,000-session product ceiling.

## LoCoMo Memory Evaluation

`tests/evaluation/locomo` is a GizClaw-owned manual evaluation of production
`memory.Store` implementations. It does not use Eino's evaluator and is
not part of ordinary `go test ./...`, Docker E2E, or required CI. Each live Go
test owns its complete provider, memory-lane, and extraction configuration.
Volc remote project configuration remains deployment state and the harness
does not mutate it.

Current lanes cover Eino Redis 8 BM25 single-pass, hybrid single/two-pass,
self-hosted Mem0 with Qdrant/pgvector, Mem0 Platform default/custom-instructions, and Volc AgentKit
Memory default/request custom instructions. LoCoMo is a tagged Go test package. The Docker runner starts the
pinned Redis 8 service, self-hosted Mem0 and its backend for the selected group, runs
the tagged Go tests from the host against those containers, and always removes
their containers and volumes. The Mem0 Platform and Volc groups continue to use
standard `go test -run` against their remote providers.
Selected tests validate only the environment variables they consume. Missing
or placeholder values fail, and unselected backend variables are not inspected:

```sh
go test -count=1 -timeout 30m -v -tags gizclaw_locomo_e2e \
  -run '^TestLoCoMoVolcAgentKit(Default|ProtocolSmoke)$' ./tests/evaluation/locomo
go test -count=1 -timeout 30m -v -tags gizclaw_locomo_e2e \
  -run '^TestLoCoMoMem0Platform' ./tests/evaluation/locomo
tests/evaluation/locomo/run_docker.sh mem0
tests/evaluation/locomo/run_docker.sh mem0-pgvector
tests/evaluation/locomo/run_docker.sh all
```

Use `.env.example` as a variable inventory and inject values through the
process environment; the test package and runner do not read `.env` files.
For a controlled Volc comparison, select `TestLoCoMoVolcAgentKitCustomInstructions`
and set `GIZCLAW_LOCOMO_E2E_VOLC_CUSTOM_INSTRUCTIONS` to the same business extraction
instructions as the self-hosted service. Each inferred write sends request-local
`custom_instructions` and the same speaker/time text. Defaults are turn ingestion,
Top-K 50 and minimum F1 0.20. The managed backend's internal models, base templates
and extraction token budget remain provider-controlled. Every Volc benchmark
registers cleanup before writing, purges only its independent Scope after success
or failure, verifies it empty three consecutive times, and records cleanup in the
redacted report. Shared project strategies are not modified. VPC-only endpoints
require verified access through the project's VPC.

The Mem0 group uses the same extraction and embedding model/key/base-URL
environment variables as Eino. Both Qdrant and PGVector containers use the `cmd/mem0` service pinned to `mem0ai 2.2.1`, and
defaults to the domestic `deepseek-v4-flash` extractor/answer model through
`https://api.deepseek.com`
and `qwen3.7-text-embedding` with 1024 dimensions. Select the LLM adapter with
`GIZCLAW_LOCOMO_E2E_MODEL_PROVIDER`; supported values are `deepseek` and
`bytedance`. Keep `GIZCLAW_LOCOMO_E2E_EMBEDDING_DIMENSIONS` aligned with the
selected embedding service because Mem0 must create its Qdrant collection or PostgreSQL vector column with
the exact vector width.
Run a remote Mem0 Platform lane separately only when its endpoint, API key, and
configuration fingerprint are available; those credentials are not required by
the Docker groups. Direct Go test runs require the matching `GIZCLAW_LOCOMO_E2E_MEM0_SELF_HOSTED_URL`; the runner points both at its Docker
services. Override `GIZCLAW_LOCOMO_E2E_MEM0_PORT` when the default port is unavailable.

The LoCoMo runner prepares a standard Mem0 base for the actual Docker architecture.
Set `GIZCLAW_LOCOMO_E2E_MEM0_BASE_FLAVOR=cn` for the CN base. The PG lane sends
its controlled business instruction through each Observe request as `prompt`,
matching MemoryLayout delivery. Override it with
`GIZCLAW_LOCOMO_E2E_MEM0_CUSTOM_INSTRUCTIONS`; reports fingerprint that request
policy. The service owns model/storage configuration and no business Layout registry.

The `mem0` group uses embedded Qdrant. `mem0-pgvector` starts Mem0 and an independent PostgreSQL 17/pgvector container, exposes only the Mem0 HTTP port on host loopback (default `18001`), and publishes no database port. Its test requires the health response's `vector_store` to be `pgvector` before running the same real extraction, recall, and question-answering evaluation. Missing database configuration or failed initialization never falls back to Qdrant. Direct Go tests use `GIZCLAW_LOCOMO_E2E_MEM0_PGVECTOR_URL`; override the Docker HTTP port with `GIZCLAW_LOCOMO_E2E_MEM0_PGVECTOR_PORT`. The report profile is `mem0_self_hosted_pgvector`. `all` includes both Mem0 backends. Database credentials are fixed temporary Docker fixtures; database data and SQLite history are removed when the runner exits. This lane does not use cloud PostgreSQL.

The PG lane defaults to an 8192-token extraction output budget, overridden by `GIZCLAW_LOCOMO_E2E_MEM0_PGVECTOR_MAX_TOKENS`. The test reads the service's actual budget and includes it in its fingerprint and report. The service logs only response metadata such as finish reason, JSON validity, and candidate count to diagnose truncation or empty extraction without logging model content. The Qdrant lane retains its original 2000-token default.

Model names must be available to the selected account. Override `GIZCLAW_LOCOMO_E2E_EXTRACTION_MODEL` and `GIZCLAW_LOCOMO_E2E_ANSWER_MODEL` separately. For an account supporting the non-thinking Flash compatibility alias `deepseek-chat`:

```sh
GIZCLAW_LOCOMO_E2E_EXTRACTION_MODEL=deepseek-chat \
GIZCLAW_LOCOMO_E2E_ANSWER_MODEL=deepseek-flash \
  tests/evaluation/locomo/run_docker.sh mem0-pgvector
```

Set `GIZCLAW_LOCOMO_E2E_MEM0_LLM_API_KEY` and
`GIZCLAW_LOCOMO_E2E_MEM0_LLM_BASE_URL` to override only Mem0 extraction. Empty
values retain the shared model key/base URL. Answer generation continues to use
`GIZCLAW_LOCOMO_E2E_MODEL_*`, allowing an extraction-only comparison.
`GIZCLAW_LOCOMO_E2E_MEM0_LLM_THINKING` accepts `enabled`, `disabled`, or an empty
value. Nonempty values are forwarded as `thinking.type` in the OpenAI-compatible
request; empty values preserve the model's default behavior. Set this only when
the model API supports the field. For example, use an enabled Doubao Seed 2.1
Turbo endpoint for Mem0 extraction while retaining DeepSeek answers:

```sh
GIZCLAW_LOCOMO_E2E_MEM0_LLM_API_KEY="$GIZCLAW_VOLC_ARK_API_KEY" \
GIZCLAW_LOCOMO_E2E_MEM0_LLM_BASE_URL=https://ark.cn-beijing.volces.com/api/v3 \
GIZCLAW_LOCOMO_E2E_EXTRACTION_MODEL=doubao-seed-2-1-turbo-260628 \
GIZCLAW_LOCOMO_E2E_MEM0_LLM_THINKING=disabled \
GIZCLAW_LOCOMO_E2E_ANSWER_MODEL=deepseek-flash \
  tests/evaluation/locomo/run_docker.sh mem0-pgvector
```

The PG lane reads the actual extraction model, Mem0 LLM provider, thinking mode,
and token budget from health, verifies the declared model, and records them in
the report and fingerprint. The report's `provider` identifies the answer model
adapter; `extraction_provider` identifies Mem0's LLM adapter (`openai` for an
OpenAI-compatible API).

The Docker runner defaults to a 60-minute package timeout (`GIZCLAW_LOCOMO_E2E_TEST_TIMEOUT`) and bounded observation and
question stages. PGVector defaults to one production `memory.Store.Observe` per turn and Top-K 50; other lanes retain session ingestion and Top-K 10. Override these with `GIZCLAW_LOCOMO_E2E_OBSERVATION_GRANULARITY=turn|session` and `GIZCLAW_LOCOMO_E2E_TOP_K`. Empty turns are allowed, but each selected session must still satisfy the fixture fact minimum. The self-hosted adapter includes speaker names and UTC source times in extraction text. Fixtures assign roles consistently by speaker and retain image query/caption text. PGVector uses fixed two-person extraction instructions and records their hash. Extraction errors, incomplete/invalid JSON, and reported facts missing from storage fail instead of becoming valid empty writes. The runner
recalls for every question, asks the configured model to answer, and computes
EM, F1, evidence-hit, and adversarial-rejection metrics locally. Only answerable
questions contribute to EM/F1 and evidence-hit. Category 5 accepts the exact
normalized rejections `unknown`, `not mentioned`, and
`no information available`. PGVector requires aggregate F1 of at least `0.20`; other lanes retain `0.05`, evidence hit rate of at least `0.50` for evidence-aware
stores, and one materialized fact per selected session. Provider failures and
timeouts remain failures. Ignored `reports/` output contains IDs, scores, and
timings, but no conversation, question, answer, prediction, or recalled text.

Regression checks have two layers. CI's `Mem0 Contract Tests` invokes
`bash tests/evaluation/locomo/run_offline.sh` for Go Mem0 and LoCoMo
fixture/scoring/regression contracts and code-generation checks, without Docker
or model credentials. For local integration,
`tests/evaluation/locomo/run_regression.sh` calls that offline entrypoint first,
then runs Docker-backed Python HTTP/config and real PostgreSQL checks for
known-vector similarity conversion, filtering/ranking, and scope isolation.
The Docker regression is explicit local validation outside CI; `run_docker.sh`
remains the live-provider evaluation entrypoint. Passing either regression layer
does not establish live model quality.

Doubao `doubao-embedding-vision-251215` accepts text through Ark `/embeddings/multimodal`. Set `GIZCLAW_LOCOMO_E2E_MEM0_EMBEDDING_PROTOCOL=ark_multimodal` and explicitly provide the Ark embedding key/base URL, model, and 1024 or 2048 dimensions. Each text is one request, preserving one vector per batch input. Corpus/query instructions differ and their fingerprint enters reports. Provider errors or invalid vectors cannot become successful empty writes. Changing embedders requires regenerating vectors in a separate collection; Qwen and Doubao vectors cannot be mixed.

Run complete conv-30 quality evaluation explicitly on the local host with `tests/evaluation/locomo/run_docker.sh mem0-pgvector`, configuring model credentials as described here and retaining redacted JSON. CI neither calls real models nor provides a manual trigger for live model evaluation. Conv-30 is not the complete ten-conversation LoCoMo benchmark.

Self-hosted LoCoMo uses `sdk/go/mem0` health checks and the production adapter
with generated request DTOs/HTTP clients. PG instructions travel as request-local
`prompt`. The separate load test requires real extraction, at least one persisted
ADD and nonempty semantic reads; direct import or vector inserts do not qualify.
Start a dedicated test Mem0/PG instance and set its URL:

```sh
GIZCLAW_MEM0_LOAD=1 \
GIZCLAW_LOCOMO_E2E_MEM0_PGVECTOR_URL=http://127.0.0.1:18001 \
go test -tags gizclaw_locomo_e2e -timeout 20m -count=1 -v \
  -run '^TestMem0SDKConcurrentLoad$' ./tests/evaluation/locomo
```

Defaults offer 32 writes/s and 12 reads/s, warm up for 10 seconds and measure
60 seconds. Acceptance counts actual successful completions within that window
against 30 writes/s + 10 reads/s; errors in any phase fail. Override the matching
`GIZCLAW_MEM0_LOAD_WRITE_RPS`, `READ_RPS`, `SECONDS` and `WARMUP_SECONDS`
variables with the same prefix. Each write gets an independent synthetic
Workspace Scope and approximately 1000 input tokens; reads use a preseeded scope.
Reports contain timing, completion and fact counts without dialogue, model
answers or credentials. Cleanup only purges this run's generated scopes and
verifies they are empty. This qualifies aggregate throughput; one Scope's writes
remain serialized. Model RPM/TPM, remote latency and PG pooling can limit capacity.

Live reports record SDK/models, the requested service tier, extraction-policy and answer-prompt fingerprints, ingestion granularity, Top-K, category metrics, and question IDs. Set `GIZCLAW_LOCOMO_E2E_BASELINE_REPORT` to a prior redacted report to reject F1 drops greater than `0.02`, provenance-hit drops greater than `0.05`, or any adversarial-rejection decline. Category F1 drops cannot exceed `max(0.10, MAX_F1_DROP)`. Override tolerances through the matching `MAX_*_DROP` variables. Different datasets, models, prompts, budgets, or ingestion units, and incomplete/error-bearing reports are incompatible; SDK upgrades and service-tier changes remain comparable for quality. Throughput requires separate validation.

```sh
# Deterministic checks; no model credentials required.
tests/evaluation/locomo/run_regression.sh
# Live quality regression; retain the baseline model settings.
GIZCLAW_LOCOMO_E2E_BASELINE_REPORT=/path/to/prior-report.json \
  tests/evaluation/locomo/run_docker.sh mem0-pgvector
```

Token F1 and observation-provenance hit are repository metrics, not the official permissive LLM judge score. Provenance identifies the Observe input; Mem0 provides no exact per-fact citations, so this is not a manually verified evidence-recall rate.

### Dataset and license

`testdata/locomo10_smoke.jsonl` is a Git LFS object adapted for noncommercial
use from SNAP Research's LoCoMo `locomo10.json`. It contains the first three
sessions of `conv-30` plus session 1 of `conv-26` (76 turns total) and eight
questions across categories 1 through 5. It is a contract smoke set, not a
full benchmark. Exact
upstream commit, checksum, subset, and transformation information is recorded
in `locomo10_smoke.manifest.json`.

The upstream project publishes one `data/locomo10.json` file rather than a
`testdata` directory or one file per conversation. This repository's
`testdata` directory contains derived, harness-native fixtures. The optional
`locomo10_conv30.jsonl` fixture is the complete `conv-30` tier: 19 sessions,
369 turns, and 105 questions. Select it without changing the smoke default:

```sh
GIZCLAW_LOCOMO_E2E_DATASET=tests/evaluation/locomo/testdata/locomo10_conv30.jsonl \
```

`tests/evaluation/locomo/cmd/fixturegen` reproducibly converts one conversation from
the pinned upstream JSON into the JSONL contract and writes its manifest. The
generator requires the expected upstream SHA-256 and refuses drift; each
manifest records the source commit/hash, selected IDs, transformation, license,
and derived hash. The JSONL fixtures are stored with Git LFS because they
contain upstream dataset content.

The subset is distributed under
[CC BY-NC 4.0](https://creativecommons.org/licenses/by-nc/4.0/) for
noncommercial use only; `LICENSE.locomo.txt` preserves the license. Upstream
timestamps have no timezone. The stored `Z` is only a deterministic Go
`ObservedAt` mapping and does not claim an original timezone. Run `git lfs pull`
after cloning; the loader rejects unresolved LFS pointers.

Offline validation:

```sh
go test -race -tags gizclaw_locomo_e2e \
  -run 'TestDataset|TestScore|TestAdversarial|TestAggregate|TestPreflight|TestRedaction|TestSession|TestRunBenchmark|TestAwait' \
  ./tests/evaluation/locomo
git lfs fsck
```


## OpenAI Conversations and Responses E2E

The standard GizClaw Docker runner owns a mandatory `go:openai` phase under `tests/gizclaw-e2e/go/openai`. It uses the pinned official OpenAI Go SDK over authenticated `ServicePeerOpenAI`, creates an isolated Peer-owned Conversation Workspace, completes three text turns, composes transcription to Response to speech, exercises background cancel and streamed-client abort followed by same-Conversation recovery, and registers Workspace cleanup before mutation.

Successful runs write redacted monotonic timing evidence below ignored `tests/gizclaw-e2e/testdata/openai-compatibility/`. Artifacts contain only schema/version, target/case, bounded media sizes, numeric phase timings, and status; they must not contain credentials, IDs, prompts, transcripts, generated text, media, URLs, or provider errors. A tagged compile is diagnostic only and does not replace `bash tests/gizclaw-e2e/run_tests.sh`.

`TestAssistantScenariosWithLiveModel` in the same phase reuses that harness's API key and `/openai/v1` to run `web/assistant/scripts/run-live-scenarios.ts` with `node --experimental-strip-types`: the Monitor diagnostic assistant's scenario set executes tools against `FakeRuntime` while every model call goes to the RuntimeProfile `llm` (`doubao-lite-chat`). Each scenario gets up to three attempts and is judged only on tool calls, the final route, and key facts in the reply; a scenario that fails all three fails the phase. A passing run prints only scenario names, attempts, and failed checks; the JSON report with generated replies and tool results is printed only on failure. The test needs the `web/assistant` dependencies installed by the root `npm ci`, which the runner's `preflight:npm-ci` phase provides.

## Audio turn ownership Docker regressions

```sh
bash tests/gizclaw-e2e/run_audio_turn_ownership_tests.sh
```

The native Linux Docker runner executes the full Giztest, AudioDock, Eino, Doubao ASR/AST, AST Translate, AgentHost and GizTunnel
package race tests and consecutive audio turns through real Server, Edge and
WebRTC. Local HTTP and SAUC WebSocket fixtures replace remote ASR, model and
TTS services while retaining the production adapters; Provider credentials are
not required. An HTTP barrier releases an earlier opening tail before two
audio inputs must receive their own replies. The transport cases cover the
publicly supported PTT reopen, realtime reopen and retained realtime session.
A retained PTT subscription is an internal contract-test control, not a
supported Giztest document mode.

An additional PTT `input_sent` case advances after partial recognition while audio termination is still draining. The previous History routes must retire and the next input must receive its own reply. The PTT protocol fixture publishes definite text before audio EOS and acknowledges the final marker after 350 ms.

A retained realtime case sends an unchanged text-only snapshot after definite speech over the real SAUC WebSocket protocol. It must neither open another transcript route nor cancel the active reply. A fixture counter proves all three repeated snapshots were sent; the opening and two later turns retain their reply and model-input-order assertions. ASR contract tests preserve new interim hypotheses and new utterances with identical words.

The Docker contract layer also checks producer epochs, AudioDock epoch
preservation, old replies failing to rescue modality deadlines, re-arm error
EOS for known old IDs, and PTT interruption bookkeeping. It also verifies both control/audio EOS orders, old audio/transcript EOS on ASR replacement, completed final sends surviving a concurrent session close, and input-first runtime shutdown progress. GizTunnel regression fills the logical Opus receive queue over a real WebRTC connection while service request/response remains usable, then verifies resumed audio; other direct-packet overflow retains its failure boundary. The transport layer
also runs native audio History and continuous podcast regressions. Epoch
metadata remains in-process, so wire output is not a direct epoch identity
assertion.

The runner uses an internal Docker network, read-only source/module mounts and
a separate build cache, and removes its container and network on exit. Image
identity, architecture, source hashes, Go JSON results and Giztest reports are
retained under `.testbench/audio-turn-ownership-*/reports/`. Protocol fixtures use container tmpfs for temporary SQLite and audio files; build output and reports retain their separate disk paths. The runner sets `GOTMPDIR` to the tmpfs root for the executed test binaries while compilation uses its disk work directory. The transport test verifies that `testing.TempDir()` stays beneath that root. The real service stack keeps its PostgreSQL/TiKV stores. The standard
`tests/gizclaw-e2e/run_tests.sh` entry point executes this Docker lane locally.
Ordinary CI keeps the native contract and transport regressions in the Go and
race suites. The standard full local entry point continues with real Provider
suites; retain their evidence separately from the deterministic fixtures.

## Continuous narration and per-section History Giztest

Run from the repository root:

```sh
go test ./cmd/internal/server -run '^TestContinuousPodcastGiztest$' -count=1 -timeout=150s
```

The test starts a temporary SQLite Server, Edge and real WebRTC connections. It
runs `tests/gizclaw-e2e/testdata/continuous-podcast/continuous.giztest.yaml` through
production Eino, MiniMax LLM/TTS adapters, AudioDock, Workspace History and the Go
Giztest CLI. Deterministic local HTTP SSE and WebSocket fixtures replace the
remote model and speech services; no external credentials or Docker are needed.

The scenario executes 20 steps, six parallel children and three cleanup steps.
While narration continues, it requires one playback stream, audio pacing without
underruns, advancing History with one generated section per entry, and separate
audio downloads for two entries. It then interrupts active model and TTS I/O,
stops and resumes the original topic, redirects during playback, and resumes the
new topic. Provider receipts also require no synthetic user inputs, more
generations than the per-execution Graph step budget, and at most eight current
turn assistant sections in model context.

Reports are temporary by default. Set `GIZCLAW_TEST_PODCAST_GIZTEST_EVIDENCE` to
retain `podcast.giztest.json` and `runner.log`. The test cleans up the Workspace,
Peer and local services. This validates the local protocol and runtime path;
live cloud providers, physical devices and deployment require separate acceptance.

Live provider acceptance uses `TestContinuousPodcastLiveGiztest` and the adjacent
`live.giztest.yaml`. Load `GIZCLAW_E2E_VOLC_ARK_API_KEY`,
`GIZCLAW_E2E_DOUBAO_APP_ID` and `GIZCLAW_E2E_DOUBAO_API_KEY` with
`require_gizclaw_e2e_credentials` from `tests/gizclaw-e2e/setup/credentials.sh`,
then run explicitly:

```sh
GIZCLAW_TEST_PODCAST_LIVE_WORKFLOW=/path/to/raids/examples/podcast/eino.yaml \
GIZCLAW_TEST_PODCAST_LIVE_EVIDENCE="$(mktemp -d)" \
  go test -tags=gizclaw_provider_e2e ./cmd/internal/server \
  -run '^TestContinuousPodcastLiveGiztest$' -count=1 -timeout=12m -v
```

The test loads the supplied podcast Graph and prompts unchanged, binds Doubao
2.1 Lite and the Qingxin female 2.0 Voice, and runs 20 steps, eight parallel
children and stop cleanup through temporary Server/Edge/WebRTC. It observes
100 seconds of initial narration, pause, resumption, redirection to Mars during
playback, and resumption of the new topic. The transparent Ark observer only
forwards real responses. Each Agent History must match one unused real model
generation, allowing the delivered prefix of an interrupted section. Both model
and TTS usage must be positive.

Evidence includes source Graph/document hashes, model replies, complete Workspace
History, matching counts, two Ogg audio files, provider usage, and Workspace/Peer
cleanup results. Real calls incur charges. This lane runs locally and explicitly,
outside CI; never commit reports, credentials or logs. It does not qualify
physical devices or deployments.

## Deterministic multi-role audio Giztest

```sh
go test ./cmd/internal/commands/giztest -run '^Test(EinoMultiVoiceGiztest|MixedProviderSpeakerVoicesGiztest|EinoBranchMultiVoiceGiztest|MultiRole.*)$' -count=1
```

The suite shares the fake provider in `voice_fixture_test.go` while retaining real
Eino factories, AudioDock, the Go Giztest runner and CLI receiver. No
external network, credentials or Docker are required. Ordinary Go and race CI
runs this suite after building Console assets.

- `eino-voices/multi-turn.giztest.yaml` runs four Eino turns whose Starlark selector
  prefixes each reply with a `【speaker】` marker selected through `speaker_voices`.
  `multi-role-voices/multi-turn.giztest.yaml` runs fox, bird, owl, bear, unknown
  (default fallback), bear, bear and fox in one invocation. Four Eino publisher
  nodes use `node_voices`. Distinct deterministic payloads for every turn detect
  stale TTS audio even across consecutive turns with the same role.
- Per-turn `audio_integrity/sha256` verifies payload and order; `streams=1`,
  `max_active=1`, `open=0` and `violations=0` check BOS/EOS, interleaving and late
  data. Session-wide ownership and TTS call counts also verify that ordinary
  multi-turn synthesis has at most one active call.
- `TestMixedProviderSpeakerVoicesGiztest` runs `eino-voices/mixed-providers` and
  `multi-role-voices/mixed-providers` (Eino): one reply whose narrator Voice
  natively returns Ogg/Opus and whose `【fox】` Voice natively returns MP3,
  through AgentHost with Workspace History. It requires text and audio EOS,
  `streams=1` and the digest of both segments as one `audio/ogg` stream, checks
  that every Voice was asked for `format=ogg_opus`, and that History stores the
  reply text with both segments' Opus packets in order. The `ignore-format`
  fault keeps the MP3 output and must fail with AudioDock's mixed audio MIME
  error.
- `audio_pacing` requires 40 packets of 20 ms, a maximum interval of 150 ms, no
  underruns with a 500 ms prebuffer and a nonnegative minimum buffer. Both
  workflows have `long-reply.giztest.yaml` cases with over 2 KB of text and 160
  packets. Fake TTS injects repeatable 15/25/20 ms jitter; a 900 ms stall must fail.
- `TestMultiRoleVoiceModesGiztest` sends real Opus input to fake ASR in push-to-talk
  (transcribe after input EOS) and realtime (final transcript while input remains
  open) modes. This validates provider boundaries and mode wiring, not real ASR/VAD.
- `TestMultiRoleVoiceInterrupt` sends B after receiving A's eighth packet while
  TTS remains active, for both workflows and input modes. It verifies A's valid
  audio prefix and B's complete 40 packets and digest, with no cross-role overlap.
  Both text/plain and audio/opus routes are tracked by StreamID and MIME route:
  A must have interrupted EOS on both routes before B is accepted, and B must
  have normal EOS on both routes. Any A chunk after B starts, including empty
  chunks and EOS, fails. `TestMultiRoleVoiceInterruptAssertions` independently
  rejects missing A text interrupted EOS, late A text after B starts, and missing
  B text EOS, alongside a complete dual-route positive case.
- Fault tests reject wrong voice, interleave, stall and truncation without EOS.
  AudioDock rejects truncation with `TTS ended without EOS`. Independent
  `TestMultiRoleVoiceAssertions` cases feed raw packet traces to individual digest,
  maximum-active, open-stream and late-packet expectations, plus the 150/151 ms
  interval and 500/501 ms buffer boundaries. One failing expectation cannot mask
  a broken sibling expectation.

Rapid input shares the interruption test above: a new input BOS superseding the
previous reply is the AudioDock/Eino barge-in contract. The test positively
asserts a valid A prefix and interrupted EOS on both routes, all 40/40 B packets
and normal EOS on both routes, no A chunks after B starts, and `max_active=1`, without a duplicate scenario. This provider-boundary
suite does not qualify real voice identity, Server/Edge/WebRTC pacing or device
playback.

## Monitor API giztest

```sh
bash tests/gizclaw-e2e/run_monitor_tests.sh
```

Requires Docker, Node/npm and Python 3. The runner uses `gizclaw-go:linux-<arch>-cn-base` for the Docker architecture, building it from `build/gizclaw/Dockerfile.cn.base` if absent. Override it with `GIZCLAW_E2E_DOCKER_BASE_IMAGE`. Go modules and build outputs use dedicated Docker cache volumes; `GIZCLAW_MONITOR_MODCACHE` and `GIZCLAW_MONITOR_BUILDCACHE` accept volume names or absolute paths.

The runner generates identities, starts isolated Server/Edge processes, seeds a Workflow and runs `tests/gizclaw-e2e/giztest/server.monitor.*.giztest.yaml`:

- authorization: runtime debug access, revocation and invalid input.
- history: real WebRTC text conversations persisted before workspace lookup, search, pagination and cross-peer isolation.
- logs: persisted HTTP completion records, pagination, cursor binding, and `runtime_version`/`build_commit` on each page.
- audio: authenticated retained Ogg download, missing credentials and missing assets.
- node: independent Monitor Token authentication, rejection of device public keys and local node metrics.

The log scenario declares 16 tasks, each opening two devices. In addition to the
serial API collection, the runner executes this same scenario with all 16 tasks
in parallel. Every device must register, remain online and expose its persisted
source address before its log queries and cleanup.

SQLite, filesystem assets and a script Workflow avoid external model dependencies.
Server data and the audio fixture share a project-scoped Docker volume backed by
a bounded 256 MiB tmpfs, enabled only by this runner's
`docker/compose.monitor-runtime.yaml` override. Initialization and all runtime
services use the invoking user's UID/GID, including ownership of the private
data volume. Other runners that reuse `docker/compose.monitor.yaml` keep their
host data directories and restart persistence. Configuration and reports remain on the host; database
commits do not depend on host shared-filesystem latency. This lane checks API and
connection behavior, not disk performance or persistence across container removal.
The audio fixture writes an Ogg asset into the real History/Asset Store; this is
not a TTS synthesis test. Containers, the shared data volume and temporary runtime
data are removed on exit; reports remain under `.testbench/monitor-*/reports/`.
This lane neither reads cloud E2E credentials nor validates cloud TLS IAM permissions.

### Terraform provider

`bash tests/integration/terraform/run_tests.sh` starts an isolated real Server from the shared workspace fixture and needs no model/provider credentials, only a `terraform` CLI on `PATH` (or named by `GIZCLAW_E2E_TERRAFORM`). It builds `terraform-provider-gizclaw` with `CGO_ENABLED=0` into a filesystem mirror and installs it through `provider_installation` with `terraform init`. Resources are checked on the Server with `gizclaw admin show`. It runs two tests:

- `TestTerraformProviderAppliesCatalogSelection` resolves `gizclaw_catalog` from the layered fixtures under `tests/integration/terraform/testdata` and applies the selection with `gizclaw_resource`. It checks override precedence, unselected entries, raid testers, `overridden_ids`, and `raids`, then a no-change refresh plan, a catalog edit, deselection deletes, and `terraform destroy`.
- `TestTerraformProviderResourceLifecycle` manages one resource of every Admin-appliable kind: Credential, the six provider Tenants, Model, Voice, MemoryLayout, Workflow, Tool, Firmware, RuntimeProfile, RegistrationToken, Contact, Friend, FriendGroup, FriendGroupMember, and FriendGroupInviteToken. Every kind goes through create, update, a no-change refresh, and import. Refresh must detect out-of-band changes (Credential specs, which the Server never returns, stay configured) and out-of-band deletes, and apply restores them. The test also covers `input_revision`, explicit `api_version`, replacement on `resource_id` change, environment placeholder expansion and a missing variable, provider-side and Server-side rejections, a Server restart, idempotent destroy, version 0 state upgrade, and `gizclaw_catalog` with the Server stopped.

The Server gets a placeholder SFU URL so Friend and Friend Group resources can bind their Room identity; nothing listens there. Workspace is Peer-owned and only its Admin rejection is checked. The `endpoint` override is not exercised because it requires https. The `Terraform Provider Integration` CI job runs this entrypoint natively without Docker; the full local gate also runs it.

### GNSS reporting invoke Giztest

`bash tests/gizclaw-e2e/run_gnss_reporting_tests.sh` builds the Go, JavaScript, C and native
Flutter runners and executes five `server.device.gnss.reporting.*` scenarios against temporary
SQLite state, a real Server/Edge and WebRTC. Every runner must execute all 44 regular steps
and 6 cleanup steps. Missing runners, skipped steps or failed cleanup fail the lane. The
ordinary Go tests run the Go lane.

The scenarios cover true/false and repeated set requests, API-key owner routing to separate
devices, preserving device-provided values, rejecting missing or invalid booleans before
reverse RPC, unavailable procedures, device rejection and a response without `enabled`.
`client_rpc` simulates device responses only. Real SDKs encode and transport the calls, and
the real Server performs authentication and result validation. Firmware owns defaults,
persistence and actual GNSS reporting behavior.

Run the Go lane alone:

```sh
go test ./cmd/internal/server -run '^TestGNSSReportingGiztestGo$' -count=1
```

### Audioplayer Giztest

`bash tests/gizclaw-e2e/run_audioplayer_tests.sh` starts an isolated real Server and Edge with SQLite runtime storage and no model/provider credentials. It runs the six `server.device.audioplayer.*` scenarios and always cleans up its containers and ephemeral identities; reports remain under the ignored `.testbench` directory. Run this Docker entrypoint explicitly on the local host, outside ordinary CI.

Scripted device providers test HTTP authorization, validation, reverse RPC, playlist contracts and snapshot projection; they do not download or play music. The five control scenarios are supported by Go, JavaScript, Flutter and C runners. The separate `telemetry` step sends a protobuf-JSON `frame` with the Go device SDK over the actual packet channel; other runners explicitly skip this operation. Packet acceptance is not persistence: the telemetry scenario polls `server.status.get`, then checks HTTP status for progress, errors, stale-observation protection and OTA coexistence. It does not add a Dart telemetry transport or claim hardware playback acceptance.

### Initial RTP/BOS ordering regression

`bash tests/gizclaw-e2e/run_rtp_bos_tests.sh` runs a real Server, Edge and Go
Giztest receiver on an isolated local Docker internal network, using ephemeral
identities and SQLite without provider credentials. The `testdata/rtp-bos/` build
overlay supplies deterministic ASR/TTS with BOS attached to the first audio frame,
and delays receiver audio BOS processing by 200 ms while RTP reading continues.
The scenario checks complete audio, BOS/EOS, one active stream, zero integrity
violations and packet pacing. Run this Docker entrypoint locally; reports remain
under `.testbench/rtp-bos-*/reports/`. This is not a cloud model performance
or physical device acceptance test.

## Local slow TTS regression

`bash tests/gizclaw-e2e/run_slow_tts_tests.sh` runs a real Server, Edge and Go Peer
on an internal Docker network with ephemeral identities and SQLite. It reads no
provider credentials. A Go build overlay substitutes only the default peergenx
provider builder; Workflow factories, AudioDock, AgentHost, WebRTC, first-response
timing and the audio receiver use the revision under test. The ASR fixture emits
a fixed transcript from input audio. TTS waits 12 seconds at startup, announces an empty
audio BOS, waits 200 ms for synthesis, then emits 80 valid 20 ms Opus frames. Context cancellation bounds
these delays.

`slow-tts.*.giztest.yaml` covers Eino push-to-talk, Eino realtime and Eino
realtime. First-response steps retain the 2-second text deadline; a separate
Peer with the same workflow checks text/audio EOS, nonempty audio, overlap and pacing. Realtime
turns reuse the session to replace input during earlier TTS startup. Run this
Docker suite explicitly on the local host. The standard provider-backed runner
excludes these dedicated fixtures. Reports remain in `.testbench/slow-tts-*/reports/`; exit
cleanup removes containers, the image and temporary runtime state.

### Client teardown and output acknowledgement regression

`bash tests/gizclaw-e2e/run_observer_lifecycle_tests.sh` starts a real local Server, Edge and Go Giztest in an internal Docker network, using temporary Peer identities, SQLite and deterministic streaming Generator/ASR/TTS providers. The same first-response close/replacement document runs three times. Separate cases keep a realtime stream open before disconnect/reconnect, repeated `server.run.stop`, active Workspace deletion and Peer deletion. Normal-completion controls check text/audio EOS and delivered Workspace History.

The build overlay replaces only providers, records full test public identities and shortens the native profiler cadence to two seconds. Stream handling and RPC lifecycle use the tested implementation. Pending-deletion scanning runs every second to verify asynchronous local cleanup. Reports verify goroutine/heap/allocs manifest sizes and SHA-256, check task-end and delayed Eino observer/execute waits, record total goroutine counts, and join SQLite Workspaces, graph states and retirement markers by test Peer ownership. This lane does not qualify Mem0 scopes, PostgreSQL, Redis, all filesystem objects or physical Peer-run row reclamation.

Reports and identity mappings remain in the permission-restricted ignored `.testbench/observer-lifecycle-*/reports/` directory. Teardown removes the project's containers, image and temporary runtime state. The lane reads no live provider credentials.

### Speaker segment regression

Deterministic tests use distinguishable Opus voices to verify five ordered segments, exact audio digests, stripped text, a single stream and `audio_pacing.underruns=0`. The Docker runner starts local Server/Edge on an internal network with a test-only provider overlay and runs both Eino Graph configurations without credentials. Containers are cleaned up; reports remain under `.testbench/speaker-segments-*/reports/`. The native Go regression runs in ordinary Go and race CI; run the Docker gate explicitly on the local host.

```sh
go test ./cmd/internal/commands/giztest -run '^TestSpeakerSegmentsGiztest$' -count=1
bash tests/gizclaw-e2e/run_speaker_segment_tests.sh
```

The standard provider-backed Giztest phase also runs `eino-speaker-voices.text-roundtrip` and `eino-speaker-sequence.text-roundtrip` with real credentials. The real LLM repeats a marked script, and Volc TTS speaks it with the `narrator`, `assistant-voice` and `story-bird` aliases. The scenarios assert that configured markers are stripped while unknown markers remain, that audio arrives as one stream with no violations and `audio_pacing.underruns=0`, and that ASR transcribes the segment content in order. Run them alone against a started Docker stack:

```sh
tests/gizclaw-e2e/testdata/bin/gizclaw test run \
  tests/gizclaw-e2e/giztest/eino-speaker-voices.text-roundtrip.giztest.yaml \
  tests/gizclaw-e2e/giztest/eino-speaker-sequence.text-roundtrip.giztest.yaml --parallel 2
```

`eino-mixed-provider-voices.text-roundtrip` and `eino-mixed-speaker-sequence.text-roundtrip` also run in that phase. The narrator is the Volc `narrator` Voice and the `【弟弟】` character is the MiniMax CN system Voice `minimax-boy` (`speech-2.6-turbo`, no `provider_data.format` override), so one reply mixes providers whose Voices default to different formats. The scenarios check that the MiniMax Voice synthesizes with the test account, that the reply ends with text and audio EOS as one audio stream (`streams=1`, `max_active=1`, `open=0`, `violations=0`), that ASR hears the segments in order, and that Workspace History stores the reply as a replayable agent entry. History requests explicitly use descending order; the Go runner unwraps the protobuf `value`, so assertions use `/available`, `/items/0/type`, `/items/0/replay_available`, and `/items/0/text`. The three-segment script retains a 20 KB audio minimum; transcription uses `森林.*苹果.*日出` to check content order while allowing ASR punctuation differences instead of requiring verbatim text. These scenarios do not impose a playback-underrun threshold on live providers. JS, C, and Flutter runners explicitly skip these audio documents, as they do the single-provider precedent. They need the MiniMax CN credential from `tests/gizclaw-e2e/.env`; the `minimax-cn` tenant uses `https://api.minimaxi.com`. Run them alone against a started Docker stack:

```sh
tests/gizclaw-e2e/testdata/bin/gizclaw test run \
  tests/gizclaw-e2e/giztest/eino-mixed-provider-voices.text-roundtrip.giztest.yaml \
  tests/gizclaw-e2e/giztest/eino-mixed-speaker-sequence.text-roundtrip.giztest.yaml --parallel 2
```

Three speech-rate scenarios also run in that phase. `server.run.workspace.reload` carries the RPC contract: it sends `tts_speech_rate_percent: 80` with `reload-with-options` and confirms the stored parameter with `server.workspace.get`, so the JS, C, and Flutter runners exercise that encoding too. `eino-voice-assistant.tts-speech-rate` covers storage, out-of-range rejection (`INVALID_ARGUMENT`), and a real reply spoken at the rate; `dashscope-realtime-conversation.tts-speech-rate` covers a provider without a native rate still speaking through the transformer time-stretch.

`eino-mixed-provider-voices.tts-speech-rate` proves the rate takes effect: two Workspaces bound to `eino-mixed-provider-voices` read the same script, the reply at the Workflow rate asserts 700..1400 audio packets (20 ms each, about 14..28 seconds), and the Workspace set to 60% asserts at least 1600 packets (about 32 seconds). Both the Volc narrator and the MiniMax character segment slow down. JS, C, and Flutter runners skip this scenario as well:

```sh
tests/gizclaw-e2e/testdata/bin/gizclaw test run \
  tests/gizclaw-e2e/giztest/eino-mixed-provider-voices.tts-speech-rate.giztest.yaml
```

Offline safety-fence tests cover parameters, RPC, Profile SQL/revisions, and driver injection. The E2E RuntimeProfile fixture defines four independent complete prompts named `alpha`, `bravo`, `charlie`, and `delta`. `server.workspace.safety-fence.roundtrip.giztest.yaml` covers RPC discovery, successful reload without a selection, custom identifier roundtrip, and malformed values; `server.device.runtime_profile.get.giztest.yaml` covers HTTP discovery without exposing prompts; `server.workspace.safety-fence.missing-profile.giztest.yaml` verifies that reload fails for an undefined `child` entry; and `sfu.workspace.switch.giztest.yaml` verifies valid-identifier no-op behavior. Workspace Go tests verify Admin put 400 because Giztest ephemeral Peer connections have no Admin HTTP permission. The five `safety-fence-*.giztest.yaml` scenarios cover explicit prompt injection for Eino, and three Realtime drivers.

Run these nine scenarios with the dedicated minimal resource catalog in `testdata/resources/safety-fence/`, an isolated Docker project, and standard E2E provider credentials:

```sh
GIZCLAW_E2E_CREDENTIAL_FILE=tests/gizclaw-e2e/.env \
  bash tests/gizclaw-e2e/run_safety_fence_tests.sh
```

The script writes separate RPC, provider, HTTP, and SFU JSON reports under `tests/gizclaw-e2e/.testbench/` and removes its project containers and temporary credential environment on exit. The dedicated entrypoint selects only the dependencies of these nine scenarios instead of the full standard resource catalog. Offline parsing does not prove real provider behavior.


For quota protocol, RuntimeProfile configuration and real Docker fixture acceptance, see [Quota](/en/developing/api/http/quota).

The quota Docker lane additionally checks complete HTTP chat/Responses rejection envelopes and real SDK Workspace dialogue over Edge/Server. Its Eino helpers verify explicit-expiry error EOS, exact public details, response identity, and no denied provider I/O. Hook-failure, invalid-response, and stale-cache scenarios verify that speech, HTTP chat/Responses, and Workspace dialogue remain available. These deterministic protocol fixtures do not claim live cloud-provider or hardware qualification.

## Runtime Tool aliases

Run the isolated native Server/Edge/Peer lane with the authorized provider
credential file; its contents remain process-local:

```bash
GIZCLAW_RUNTIME_TOOL_CREDENTIAL_FILE=/secure/gizclaw.env \
  bash tests/gizclaw-e2e/run_runtime_tool_tests.sh
```

The default matrix contains 428 native documents and 1280 tasks: 80 business
utterances, 20 actual-model dialogs, unpredictable results, long history and
target-isolation cases at 10/30/60/100 available Tools with three repetitions,
plus contract checks, an external HTTPS echo and two probes. Each task has an
independent Profile. Filter/repeat/smoke overrides are diagnostic subsets and
cannot replace full acceptance. Every failure and skipped or missing task is
retained under ignored `.testbench/runtime-tools-*/reports/`, with exact source
and binary hashes, source patch, inputs, decoded protocol receipts and reports.
If a container interruption produces no giztest.json, the summary is FAIL with every
expected task missing and its outcome unknown; it fabricates no execution or timing scores.

Only this lane's test Server container uses `223.5.5.5` and `119.29.29.29` as external DNS
forwarders. Docker service names still resolve within the project network; host, shared Docker
and production settings are not changed. DNS, connection and provider failures remain FAIL,
and neither resolver configuration nor a rerun overwrites an earlier failed receipt.

Business bindings select `verification_model`; the primary model still produces
native calls and clarification. Independent checks cover each mutating proposal, fixed-target MHS read
and final reply, with at most two corrections. Complete-parameter readiness
includes this execution cost. Final text is buffered for checking, so its first
chunk latency must be distinguished from unverified streaming. Semantic
misclassification, exhausted corrections and provider/session errors remain
failures. Mutation counts, fixed targets and parameters use exact native
assertions; a separate real model checks zero-action replies for false claims.

Program fixtures have independent Workflow/Workspace IDs and program system
content. After checking the acknowledged selection's enum, parameters and count,
the lane explicitly reloads and checks selected/active Workspace and `RUNNING`.
An ACK alone does not prove committed reload or physical script playback.
G02 executes an external HTTPS Tool and requires the model to use the random
value returned from a private fixed header, absent from user input. Positive
echo acceptance does not qualify every provider or credential-revocation path.
Focus fixtures update real Profile metadata; audio fixtures qualify protocol
state. Neither proves a production focus UI or physical audio playout.

G03 invokes `device.reboot` using a real owner API key and checks enum 4 and exact protobuf JSON parameters. During the acknowledged reboot transition, catalog and HTTP writes reject that owner while another Peer on the same Profile stays available. Both write counters must remain zero. This qualifies the Server transition and owner isolation without physical hardware.

G04 configures an 800-byte description for each of 100 genuinely available catalog entries, forcing a protobuf continuation envelope, then checks the entire catalog, descriptions and availability. Go Giztest unary RPC requires EOS and bounds a complete envelope to 16 maximum frames; truncated, mixed and oversized envelopes fail.

G05 directly plays indices 0→1→0 through an owner API key, checking enum 14, the effective index and cumulative decoded calls after each action. G06 first completes one real model playback turn, then issues two same-owner HTTP playback calls to prove the device channel remains available after a conversation. Go SDK inbound unary RPC releases its request transport on both success and failure; every request still owns a separate channel.

Native fixtures explicitly retain the absence of a default focus in lamp/screen catalog descriptions. With a configured focus, other objects are explicitly identified as non-default. This context grants no new user intent, and an existing pending target still takes precedence.

The lane hashes its runner, business inputs and Monitor templates alongside code; initialized private-key configuration is excluded from reports. Server runtime profiles use a dedicated ObjectStore, are captured every five minutes and are retained before temporary-state cleanup. Server and Edge container logs each retain up to 256 MiB, with 32 MiB for the control fixture, preserving failure timelines beyond default rotation. Profiles and logs support diagnosis and do not replace task receipts or prove acceptance.


## Lua application Giztest simulator

The Go Giztest runner installs a stateful device simulator through `client_rpc.response.lua_apps`; the three Lua procedures share one state. Configuration contains `capacity_bytes` (a 0–64 MiB budget for package files and update staging), `installed` (the initial installed-app catalog), and optional `packages` (HTTP(S) URLs mapped to base64-encoded, real `.lua-app.tar.zlib` archives). Initial catalog entries do not model built-in firmware files; dynamically installed files consume the capacity budget. URLs without an explicit fixture are fetched by HTTP(S) GET, with at most ten equally validated HTTP(S) redirects and request cancellation propagation. Both valid data URL forms are decoded incrementally into the same package validator, with a 256 KiB encoded limit including the prefix.

The simulator incrementally decodes zlib and USTAR, verifies the manifest, lengths and SHA-256 values, and rejects path traversal, links, duplicate files, truncation and trailing data. Insufficient capacity returns `UNIMPLEMENTED` and preserves the previous version and catalog. After successful installation, `list` reads the simulator's actual state. `run` checks that the app exists and records the received string parameters without executing a Lua VM. Requests are recorded only when `/requests` assertions need them, under the ordinary Giztest evidence contract.

This Go lane runs isolated Docker Server, Edge and real WebRTC Peer processes to cover installation, listing, launch, insufficient space, unsupported handlers, missing IDs and rejected parameters, without model credentials:

```sh
bash tests/gizclaw-e2e/run_lua_app_tests.sh
```

`server.device.lua_app.uninstall` covers removal, repeated uninstall, an empty catalog, launch returning 404, invalid-ID rejection before device RPC, and reinstallation. This suite uses the device simulator; real GizOS storage, saved data and preinstalled hiding are covered by the cross-repository acceptance script and GizOS host/device E2E.


Scenarios are in `tests/gizclaw-e2e/testdata/lua-app/`; the simulator belongs to the Go runner. Go, JavaScript, Flutter and C have separate protobuf/handler regressions. Simulator and SDK success does not qualify downloads or game execution on physical hardware.

The real-model `LUA01` case in the Runtime Tool lane requests the Tetris game in single-player, easy mode. It requires application discovery followed by exactly one `lua.app.run`, with the received `app_id=tetris`, `mode=single` and `difficulty=easy`:

```sh
GIZCLAW_RUNTIME_TOOL_CASE_FILTER=LUA01 GIZCLAW_RUNTIME_TOOL_REPEAT=1 \
  bash tests/gizclaw-e2e/run_runtime_tool_tests.sh
```

This command uses the existing Runtime Tool credentials and retains the real model reply and decoded device receipts. It qualifies this selected subset, not the complete Runtime Tool pressure matrix.

## Live audio regression for original business Graphs

`TestRuntimeProfileAudioGiztests` is a local opt-in provider test. Start an isolated real Mem0/Pgvector service using `cmd/mem0/config.example.yaml`, and supply Ark, Doubao Speech/Search and the MiniMax CN/global credentials required by the original Voice bindings. The Deploy checkout must contain the Raids catalog, H106 Tiga Profile and original Giztest documents:

```sh
GIZCLAW_TEST_AUDIO_DEPLOY_ROOT=/path/to/deploy \
GIZCLAW_TEST_AUDIO_EVIDENCE="$(mktemp -d)" \
GIZCLAW_TEST_MEM0_ENDPOINT=http://127.0.0.1:8000 \
  go test -tags=gizclaw_provider_e2e ./cmd/internal/server \
  -run '^TestRuntimeProfileAudioGiztests$' -count=1 -timeout=20m -v
```

`GIZCLAW_E2E_MEM0_API_KEY` authenticates Mem0. Authenticated Admin HTTP binds real resources in a temporary SQLite Server. Only the local Profile selects native Lite and the test Mem0 service; the original multirole adventure, animal guessing, topic and main chat Workflows retain their business Graphs and prompts. Original Giztests exercise two audio turns, the text opening, reply EOS and cleanup over real WebRTC. Main chat keeps Doubao Realtime and additionally tests the same Workflow with external ASR for PTT, continuous realtime, interruption and next-turn recovery.

Evidence includes source Graph/document SHA-256, scenario reports, sanitized transparent Ark/Mem0 observations and provider usage. Observers forward real upstream responses. All audio lanes use Profile-selected ASR and record its usage. Ark observations verify successful reply calls without implicit Generator transcription requests. This test incurs real provider charges and stays outside CI. It does not qualify physical devices or deployments. Never commit its reports or logs.

## Cross-Server notification Docker acceptance

```sh
bash tests/gizclaw-e2e/run_social_ping_tests.sh
```

Run from the repository root; provider credentials are unnecessary. The existing
two-Server, two-Edge, shared Social KV and LiveKit Compose harness uses actual
Go SDK WebRTC devices. The source reaches Server A through the relay Edge, the
target reaches Server B through the other Edge, and a local target connects
directly to Server A. Coverage includes local delivery, cross-Server Friend and
mixed Group pings, delayed ACKs, delivery counts, offline and timeout paths,
connection replacement, internal RPC rejection for ordinary devices, relationship
permissions and shared rate limits.

`verify_social_ping_evidence.py` requires the relay to differ from target ingress
and correlates the source relay, Edge route and target device ACK by request ID.
The harness then stops both Edges and verifies bounded remote failure while
local delivery still succeeds. Test output, redacted service logs and correlated
evidence remain in ignored `tests/gizclaw-e2e/testdata/multi-server/`. The harness
removes its Compose containers and volumes on exit. This is Docker protocol
client acceptance; physical devices and deployment require separate validation.

## Regional PendingDeletion recovery

```sh
bash tests/gizclaw-e2e/run_pending_recovery_tests.sh
```

This isolated Docker lane builds the current Server and test binaries, runs shared Redis plus a real read-only replica and two independent PostgreSQL/Server instances, and invokes Admin APIs over WebRTC. Each PostgreSQL cluster uses a separate 512 MiB tmpfs data directory. It checks actual SQL rows, file objects, task/marker/locator/plan/index removal and permanent tombstone/route/API-key fences. Cases cover Firmware projection, normal cleanup, automatic failed recovery on both homes with no operator retry, a multi-page backlog past unsafe records, repeated scans/calls, foreign/unknown home, replacement, omitted home data and unrelated data preservation. The runner kills the home Server while a real SQL row lock blocks binding deletion, then verifies expired-lease recovery and startup discovery of a persisted legacy failure. The foreign Server leaves that failed task unchanged while its home is stopped. Another case disconnects replication and verifies authoritative management and cleanup reads.

Run this Docker entrypoint explicitly on the local host, outside ordinary CI.
Server and test containers use the host user's UID/GID so generated state and
assets can be cleaned up on Linux. Ordinary Go and race jobs retain conditional
recovery, paging, shared worker progress, and unchanged failed state after probe
errors, timeouts, cancellation and panics.

Fixtures have no Memory binding. This lane does not establish Mem0 Cloud, VolcMem0 or self-hosted Mem0 provider deletion, nor completion of distributed Social Workspace replicas. Unsupported scopes remain retained. The runner uses only its generated Compose project, removes containers, volumes, binaries and configuration on exit, and retains ignored `.testbench` evidence logs.

### Contact and log regressions

```sh
bash tests/gizclaw-e2e/run_pending_recovery_tests.sh --log-regressions
```

This mode reuses the two-region Docker fixture with real Servers, PostgreSQL,
Redis, WebRTC RPC and Admin transport. It needs no cloud or model credentials.
The shared `server.contact.duplicate-phone.giztest.yaml` requires a new name
with an existing phone number to return RPC `ALREADY_EXISTS`; its cleanup also
checks that the failed request did not store a second contact.
`server.contact.limit.giztest.yaml` independently checks the eight-contact cap,
`RESOURCE_EXHAUSTED`, unchanged count after rejection, and saving after freeing a slot.
`server.contact.duplicate-phone-update.giztest.yaml` first saves two contacts
with different phone numbers, then rejects changing one to the other's number
with `ALREADY_EXISTS` while preserving both original records.

The Admin filter case uses the real LogStore/TLS SDK and a local HTTP protocol
fixture declaring the legacy top-level `error_code` index absent. Level/text and
modern-index control queries must retrieve the same record before the structured
Admin filter is required to succeed. This reproduces a provider index constraint,
not a locally running Volc service. Another case observes four seconds at a
250 ms scan interval and requires one warning for an unchanged rejected task,
while preserving its failed state, failure count and ambiguous Workspace.
That interval is a test configuration, not a production scan frequency.

The version case starts both Servers with a nondefault binary identity and
compares `/server-info` against `runtime_version` and `build_commit` in each
Server's persisted completion record. The shared Monitor Giztest also requires
nonempty fields across log pages. Assertions express the correct contract;
failures return a nonzero exit status and do not count as passes. Giztest JSON,
test output and redacted container logs remain in the run's `.testbench` directory.
The full local `run_tests.sh` includes this mode and the Monitor Giztests.
These Docker acceptance runs are explicit local validation, outside ordinary CI.
For the initial PostgreSQL extension build, `GIZCLAW_E2E_DEBIAN_MIRROR` may select
a Debian mirror root URL, such as `http://mirrors.tuna.tsinghua.edu.cn`.
Use an HTTP mirror with the pinned base image, which lacks CA certificates.
Omitting it preserves the base image's APT sources. APT signature verification,
the PostgreSQL base image and the pg_partman version are unchanged.

## Generic device management Giztests

The standard Docker entry point gives each JavaScript and Flutter document its own native process, with
at most four processes running together. Each document executes completely; process exit and report
status must agree, and a 600-second external process limit bounds native calls.

`tests/integration/sdk/run_device_management_tests.sh` starts temporary real Server/Edge services without model
credentials. Device management and Peer control Edge fixtures select one port for HTTP TCP and ICE UDP, checking that both protocols can bind before startup. An available TCP port alone does not establish UDP availability. `TestDeviceManagementGiztestsGo` runs all eleven new management tools through discovery, typed
arguments, false/zero results, applied responses, rejection, unsupported tools and invalid-result/argument
scenarios. Modem/NFC cases cover unknown versus false, writes, cached failed attempts and independent
instances. KV cases cover nested JSON/null/false/zero, Runtime/status/RPC, updates/deletes/replays/reconnects,
64-key and total-byte storage quotas, exact 4096-byte frames, 1024-byte values, 64-byte keys, two-device isolation and charged tombstones. They poll state after sending, rather than treating send as
persistence acknowledgement.

The standard `run_tests.sh` full entry point also runs this lane. Instance, NFC control and invalid-response
documents requiring its Modem/NFC manifest, and the Monitor document requiring its signed credentials,
execute here. The ordinary Docker SDK/provider phases run documents supported by their shared Profile.

Go/JS/C/Flutter run the common control contracts. Go/JS/C send actual KV packets; Flutter retains its existing
no-telemetry-sender boundary. Stateful MHS simulation runs on Go. Every selected step and cleanup must pass;
missing executables, skips or failures fail the lane. Fixtures exercise protocol behavior, not physical NFC,
Modem power or usage enforcement. Runtime/Server behavior tests separately verify SQL restart persistence,
strict byte limits and cross-Server signed authorization.

The same lane also runs `server.device.monitor.signed` through Go and JavaScript. Each round runs Go 14,
JavaScript 13, C 12 and Flutter 8 scenarios: 141 scenarios and 2661 steps including cleanup over three
rounds. The signed scenario has 37 steps and one cleanup. With debug kept off, real signed requests cross
Edge to read overview/status, telemetry/trends, Workspaces, SQL History and retained Ogg audio, logs,
Wi-Fi, Modem/NFC and management state. Every corresponding public-key request is denied; replacement
credentials, invalid signatures and cross-target Client rejection are covered. The log backend is a
deterministic owner-checking fixture; authorization, routing, SQLite History/assets, metrics and reverse
device RPC use production implementations. Ordinary Go tests run the Go scenario as well.

Console loader and rendered-page regressions use the real control SDK with a debug-off HTTP boundary
fixture, including audio playback, credential replacement and current-credential assistant reads.
