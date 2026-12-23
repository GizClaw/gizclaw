# 测试与 E2E

本页说明仓库级测试 harness。普通 Go 单元测试仍按改动范围运行；带 build tag、
Docker、真实 provider 或人工判断的套件必须显式启动，不能把未运行记作通过。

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

构建 GizClaw CLI 的 E2E 入口会在 Go 编译前安装锁定的 Node workspace 并构建内嵌控制台，
包括在 Docker 内编译的入口。产物与嵌入清单无需手动复制；独立编译命令的准备步骤见 [Monitor](monitor)。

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

## Model 请求绑定的设备错误回归

```sh
go test -count=1 -run '^TestModelRequestBindingsGiztest$' ./cmd/internal/server
```

`testdata/model-request-bindings/lifecycle.giztest.yaml` 经真实 Server、Edge、WebRTC、
Telemetry、SQL 和 Eino 执行。它验证必填 KV 缺失、删除和 null 时，设备连接收到带安全错误码
的 EOS，且本地模型协议夹具没有收到请求；补齐与更新后，后续对话使用当前 header。
它还在设备上报任何 KV 前完成纯固定值对话，检查实际请求中的固定目标域名和保密凭据 header，
以及上游 Authorization 保持原值；后续对话验证固定头与 Runtime 值混用，且这些值未进入模型请求 body。
供应商在 SSE refusal 中回显代理凭据时，设备仍只收到安全的 `MODEL_PROVIDER_ERROR` EOS。
可选值缺失或 null 时省略 header，已存在但类型错误的值仍拒绝发送。每个失败步骤都有期限，
没有响应不能作为成功；夹具只替代上游模型，不替代 Agent 或设备传输。

负向输入回合使用 `peer_stream.expect_terminal_error`，精确匹配字面量 `code`、`message`、
`label` 和 `retryable`，并在结果及 evidence 的 `terminal_error` 中保留实际非空 stream ID
与 EOS。成功响应、超时、错误不匹配或没有错误都失败。该断言用于单个 text、push-to-talk
或 realtime 输入回合的 terminal completion，不能与成功文本／音频要求、打断、回复观察、持久会话或
History 等待合用。错误 EOS 同时携带的 payload 仍计入结果，可以断言没有文本或音频。

设置 `GIZCLAW_BINDING_EVIDENCE` 可保留报告与回放。这项回归验证设备连接收到错误，不验证
H106 固件的界面或语音提示；固件消费该事件后的表现需要独立设备验收。回归无 build tag，
随普通 Go 测试执行，不读取云凭据，也不调用线上模型。

## 原生 Prompt 两轮 History 的模型 HTTP 回归

```sh
go test -count=1 -run '^TestNativePromptPreservesTwoTurnModelHistory$' ./pkgs/gizclaw/services/ai/workflow/agents/eino
```

固定的两轮输入通过原生 Eino Graph、生产 Eino/GenX adapter 与本地 HTTP/SSE 模型夹具执行。回归检查 system 指令、上一轮 user/assistant 顺序、当前 user 位于最后、模型回复交付与配置的 completion-token 上限。State 和 Memory 使用受控 fixture store，无需供应商凭据。该回归只验证消息与 History 契约。

## 工具等待提示 Giztest

```sh
go test -count=1 -run '^TestToolWaitNoticeGiztest$' ./cmd/internal/server
```

真实 Server、Edge、WebRTC Peer、MCP client 与 Eino 运行 `tests/gizclaw-e2e/testdata/tool-wait-notice/notice.giztest.yaml`。本地 MCP 夹具的 `search_catalog` 立即返回。Ark 协议夹具第一轮提出搜索，带搜索结果的下一轮等待 3 秒后回复。`scope: turn` 的 Workspace 必须在这段等待中交付一次提示文本与音频，再交付正式回复。`scope: call` 的 Workspace 在正式回复前保持静默。Go 测试另核对每轮各一次搜索提议、MCP 搜索与回复轮。模型、曲库与语音合成使用本地协议夹具，无需云凭据。

同一用例用本地搜索工具验证 `tool_start_notice`。延迟 3 秒的搜索必须在返回前将提示音频送到 Peer，立即返回的搜索也必须先交付提示文本再交付正式回复。同一轮连续调用两次搜索时，只播报一次提示，两次搜索都必须执行。用例检查提示与回复的顺序以及文本和音频结束信号。

## Doubao ASR 纯控制取消与 45000081 超时 Giztest

```sh
go test -count=1 -run '^TestDoubaoASRPacketWaitTimeoutGiztest$' ./cmd/internal/server
```

真实 Server、Edge、WebRTC、AudioDock、`doubaoasr` + Doubao SDK、Eino 与 `giztest` 使用本地 loopback WebSocket/HTTP 协议夹具运行 `tests/gizclaw-e2e/testdata/doubao-asr-timeout/` 下的三个场景，无需云凭据或 Docker：

- `ptt-bare-cancel.giztest.yaml`：在 Push-to-Talk 音频发送后以 `peer_stream.cancel_input: true` 发送纯控制 `canceled` EOS（不发音频 EOS），验证服务端在超时门限触发前立即关闭 ASR 连接、不产生助手回复或错误，且同一 runtime 上后续 PTT 轮次正常完成。
- `realtime-interim-timeout.giztest.yaml`：实时模式输出未定稿 interim 后注入上游 `45000081`，验证 interim 被干净结束、同一输入流上 ASR 自动重开，最终定稿转写与回复正常完成且不打挂 Eino 或重启 runtime。
- `ptt-uplink-stall.giztest.yaml`：Push-to-Talk 轮次中途定稿一段文本后在 audio EOS 前注入 `45000081`，验证 ASR 重开不重复发送 BOS、保留 `doubao asr: attempt failed` WARN 诊断、合并交付完整回复，且同一 runtime 上后续轮次正常完成。

设置 `GIZCLAW_DOUBAO_ASR_TIMEOUT_EVIDENCE` 可保留报告。该回归无 build tag，随普通 Go 测试和 race 套件执行。

## Docker 镜像来源

Go, Runtime and Mem0 build bases, release package-validation containers, and
local Docker E2E services default to the GizClaw DCDN Registry at
`gizcr.gizclaw.com`. Image paths include the upstream registry:
Docker Hub official images use `docker.io/library/`, and organization images
use `docker.io/<organization>/`. For example:

```text
gizcr.gizclaw.com/docker.io/library/ubuntu:24.04
gizcr.gizclaw.com/docker.io/livekit/livekit-server:v1.13.6
```

已固定的版本和上游 SHA256 digest 保持不变。Server、Edge、Mem0 与测试 fixture
仍从当前 checkout 构建；`GIZCLAW_E2E_DOCKER_BASE_FROM` 和 `PYTHON_BASE_IMAGE`
可显式覆盖拉取的基础镜像。

### Doubao ASR 恢复 Docker Giztest

```sh
bash tests/gizclaw-e2e/run_asr_recovery_tests.sh
```

该入口先对本地 WebSocket fixture 运行九轮真实 SDK/transformer 协议预检，再启动隔离的本地 Docker Server、Edge 和 Giztest，不需要云凭据。构建 overlay 只替换 provider wiring：ASR 使用真实 `doubaoasr` transformer 与 Doubao SDK，连接进程内 loopback WebSocket fixture；文本 Agent 使用 Eino Script，TTS 使用有效 Opus fixture。第八个 PTT 输入返回 `55000000`，replacement 接收的 PCM 摘要必须与原始第八次输入完全一致；九轮固定问题序号、单次 transcript/reply、18 条 History 与第九轮续聊共同验证恢复没有重启 Workflow 或重复提交。Continuous ASR 在同一 provider session 内前七个 definite utterance 后恢复第八轮、并继续第九轮的边界由 transformer 回归单独覆盖。

Server 明确配置 WARN 门槛。入口校验首次错误、`retry=1` start/success 的相同 ASR/连接/Workspace/输入标识，保留上下游 ID 区别，并拒绝 `output consumer failed` 或 `assistant route failed`。日志、Giztest 报告与源码摘要留在 ignored `.testbench/asr-recovery-*`。入口在本地 Go 基础镜像中编译协议预检和测试二进制，并以只读挂载在同一基础镜像启动 Server、Edge 与 runner；报告记录二进制摘要。退出时只清理本次 Compose project、编译容器与运行状态，复用共享基础镜像和 Go cache。该验证属于本地协议和 Server 集成，不代表真实供应商或物理设备验收。

## 最近来源地址 Docker Giztest

`bash tests/gizclaw-e2e/run_peer_address_tests.sh` 从当前源码构建隔离的 Server、Edge
和 Go Giztest runner，使用真实 Badger 与 SQLite 保存身份和运行状态，无需模型凭据。
同一份 `testdata/peer-address/runtime.giztest.yaml` 分别通过直连 Server 和 Gateway
执行；业务 HTTP 均使用 Edge 的公开入口。检查在线 RPC／HTTP 地址一致、同一身份重连后的地址，以及 runner 退出后
Admin 读取到的最近地址。临时 Peer 的名称携带最后一次在线 RPC 的地址检查点，
因此离线断言精确比较该值，不以非空字段代替最新记录。

预期 IP 来自 runner 的实际 Docker 网络地址，并要求它与 Edge 的地址不同；Gateway
不能把自身地址当作设备来源。随后仅重启 Server，沿用原 Badger／SQLite 数据，
不重新注册设备或重建资源，再检查两条路径的离线地址保持不变。任一 Giztest step
失败或 skipped 都会失败。报告、容器日志保存在 ignored `.testbench/peer-address-*`；
退出时清理本次 Compose project、专用镜像和含身份信息的运行目录，保留基础镜像与
构建缓存。它验证本地 Docker 协议与持久化，不代表物理设备或生产部署验收。

## Local Edge–Server audio netem diagnostics

```sh
bash tests/gizclaw-e2e/run_audio_netem_tests.sh
```

This explicit diagnostic builds the current checkout and uses an isolated local Docker project with separate client–Edge, Edge–Server, and administration networks. It starts no TiKV or external provider. Only two namespace sidecars have `NET_ADMIN`; `tc netem` targets the verified Edge–Server interface. Remote Docker endpoints are rejected. The fixed PTT input and Eino/ASR/valid-Opus TTS fixture exercise both audio directions. The provider has a fixed three-second startup delay, so first-audio times are diagnostic measurements rather than product latency acceptance.

The bounded matrix covers directional delay, jitter, loss, reordering, two combinations, and a refinement/repetition of observed jitter failures. It retains the seed, exact commands, `tc -s` counters, source/image/binary identities, payload SHA-256 order, control boundaries, raw versus delivered audio, decoder energy, logical queue drops, and a 500 ms prebuffer playback simulation in ignored `tests/gizclaw-e2e/.testbench/audio-netem-*/reports/`. Observers and provider selection are applied only through a Go build overlay; they do not change production framing, reliability, buffering, or EOS handling. Successful experiment completion does not assert that impaired profiles delivered intact audio: inspect each `result.json` and `summary.json`. Protocol completion alone is insufficient; the client also requires decoded non-silent audio.

Runtime initialization and report writers use the host UID/GID so Linux runners can read private fixture configuration and clean their own state. The manifest uses the checked-out HEAD without requiring historical tags. Trace emission serializes bounded JSON lines to stderr outside transport-state locks; a slow log sink can still perturb diagnostic timing.

Exit cleanup removes this project's containers, networks, qdiscs, and private runtime identities, retaining evidence and shared build caches. The harness requires Docker, Git LFS, Node/npm, and Python 3. It does not validate firmware, physical-speaker sound, real-provider recognition, or WAN conditions outside the tested profiles.

### Sustained Server–Edge–Giztest playback acceptance

```sh
bash tests/gizclaw-e2e/run_audio_continuity_tests.sh
```

This separate strict entrypoint uses the real Server, Edge, Go SDK and Giztest receiver with a deterministic provider that sends 800 Opus frames at absolute 20 ms deadlines per reply. Three PTT rounds share one client connection; the sender never waits for per-packet receiver acknowledgements. Each reply must deliver at least 16 seconds of audio with zero simulated playback underruns and nonnegative minimum buffer. For intact-audio cases, the controller also compares complete sent/received payload-hash vectors on both upstream directions. Nonempty vectors must reconcile with the input/reply packet counters from all three Giztest rounds, explicit post-EOS drops, and complete per-reply provider frame ordinals. Malformed marked trace records, missing observations and identical surviving suffixes fail acceptance. The uplink proof ends at the Server receive boundary; ASR admission and control/media EOS ordering remain separate pipeline checks. Successful EOS cannot override lost or reordered media. Any failed case returns a nonzero exit status. The full local suite invokes this as `docker:audio-continuity`. Keep this Docker acceptance outside ordinary CI and run it locally without diagnostic policy overrides.

`testdata/peer-audio/continuous.giztest.yaml` is the accepted document. The default local cases cover a healthy baseline, symmetric delay, directional jitter, and a required downlink-loss recovery case. Healthy, delay and jitter cases keep their complete-original and playback assertions. The loss case generates its expectations from the same document and requires complete recovered playout, observed interior wire loss, matching PLC duration and RTP clock, unchanged application PCM, and playback without underruns. Its separate recovery verdict does not change the retained failed original-integrity verdict. Missing traces, ineffective loss injection and unaccounted source tails fail acceptance; concealed PCM never becomes an original encoded packet. Explicit case selection must retain both the healthy baseline and loss recovery gate. The larger diagnostic loss/reorder matrix remains separate and records degradation. The same isolated namespace-sidecar restrictions and cleanup as the netem diagnostic apply. The fixture uses three-second TTS startup and synthetic audio; this verifies sustained transport/playback rather than provider response quality. PTT steps reopen their logical subscription while retaining the client/Event/RTP connection; retained-PeerStream boundary handling is separately qualified by the regression below. The document explicitly bounds post-terminal observation so recovered RTP tails remain visible to the SDK's post-EOS discard diagnostics before the subscription closes, including after the final reply. This observation does not shift packet timestamps, enlarge the playback prebuffer, or admit post-EOS packets into playback. Complete physical vectors must still reconcile with played packets and explicitly observed discards. Test-only SCTP/policy probes are recorded in the manifest and are not production fixes.

### Permanent cross-channel Giztest regression

```sh
go test -count=1 -run '^TestPeerStreamChannelOrderWebRTCGiztest$' ./cmd/internal/commands/giztest
```

`testdata/peer-audio/channel-order.giztest.yaml` uses one retained SDK PeerStream for three turns over real WebRTC. Receipt barriers establish audio arriving before the initial BOS, two audio packets after delivered EOS, and an old tail before the next BOS. The next turns must retain their own packet digest, packet count and single closed audio route; ignored tails must never enter playback. This tests cross-channel arrival and recovery without a provider or arbitrary synchronization sleeps.

Four deliberate media mutations independently remove a frame, swap two frames, inject an old-turn tail after the new BOS, or create a 750 ms media gap after playback has prebuffered. The real Giztest evaluator must reject packet count, ordered digest or playback underruns respectively, while nonempty audio and both EOS types still complete. These are negative controls for the validator, not assertions that production must keep losing media. The explicit gap is fault injection, not a boundary synchronization delay.

The existing `run_audio_turn_ownership_tests.sh` Docker lane runs these tests with race detection and requires all five named subtests to pass. It also requires a real-WebRTC final-tail regression that applies the continuous document's terminal observation setting, delays the final RTP tail beyond the default observation window, and verifies SDK discard diagnostics before teardown without adding tail packets to playback. The lane hashes the consumed continuous document as part of its source identity. `run_tests.sh` already invokes that lane as `docker:audio-turn-ownership`. Docker evidence includes each Giztest report, expected rejection and actual output observations under `reports/channel-order/`; missing or skipped required subtests fail qualification. The larger netem matrix above remains a separate explicit local diagnostic.

## 音频时序测试的运行隔离

根模块完整测试和 race 测试在 CI 中按包串行运行，保留全部用例及原有时序门槛：

```sh
go test -count=1 -p 1 ./...
go test -race -count=1 -p 1 ./...
```

Giztest 的 `audio_pacing.max_interval_ms` 使用 PeerStream 读取时的真实单调时钟，包含本地发送、接收 goroutine 的调度延迟。并行编译、编码和其他测试可以让正常的 20ms 音频循环失去 CPU，因此这个间隔不能单独归因为 Provider 停顿。`underruns` 另按 500ms 预缓冲重放客户端消耗，用于区分包间隔超限与实际缓冲耗尽。

`audio_integrity.violation_reasons` 记录缺失 stream ID、重复开始或结束、结束后再次开始，以及缺少开始的数据或结束标记等非法逻辑边界。EOS 与 RTP 独立传输，EOS 后、下一次 audio BOS 前的原始尾包由 Go SDK 忽略；Giztest 也忽略已知结束流的纯音频迟到 payload。`audio_integrity.ignored_post_eos_packets` 记录当前操作观察窗口内 SDK 与 Giztest 忽略的包数，属于正常接收统计，不增加 `violations`。被忽略的包不进入音频摘要、播放、pacing 或 response 计数。未知流缺少 BOS、重复边界与非法控制 chunk 仍失败；本规则不改变已有时延或断流门槛。

专用功能回归使用真实的本地 WebRTC 连接运行 `tests/gizclaw-e2e/testdata/peer-audio/post-eos.giztest.yaml`：fixture 等待 Go SDK 的 `Next` 交付 audio EOS 后，才经 RTP 发送两个迟到包，并在有界期限内确认 SDK 已忽略两包后才发送文本 EOS、进入下一轮。普通接收与首个 RTP 尾包接收延迟超过回复观察窗口的两个子场景运行相同断言。第一步断言忽略数为 2，交付摘要、播放和响应计数只包含有效音频；第二步复用同一个 PeerStream，验证新的 BOS 恢复交付，忽略计数按操作窗口重新计算。该 case 不调用模型，不需要 Provider 凭据，也不依赖随机网络重排或 sleep 建立边界顺序。

```sh
go test -count=1 -run '^TestPeerStreamPostEOSWebRTCGiztest$' ./cmd/internal/commands/giztest
```

完整性检查针对实际交付的逻辑音频；声音失真与音色需要单独测量。

`audio_integrity` 保留所有观察到的音频流，包括自然打断的前缀；普通单输入回归的完整回复字节、文字和 pacing 排除自然打断的前缀。显式 `interrupt_after` 探针仍保留计划打断前已收到的数据，排除之后的迟到 payload。8 轮实时语音功能回归要求每轮保留一条完整回复、text/audio EOS 齐全、所有音频流关闭、同时活跃数为 1 且违规为 0。自然 VAD 可以产生多个先后关闭的音频流；原有 101 包、p95 30 ms、最大 100 ms、零 underrun 和缓冲门槛保持原值。

### 原生语音的多轮 History 顺序

```sh
go test -count=1 -run '^TestNativeAudioHistoryGiztest$' ./cmd/internal/server
```

该回归通过真实 Server、Edge、WebRTC、Giztest、Eino 和 SQL History 执行
`tests/gizclaw-e2e/testdata/native-audio-history/rounds.giztest.yaml`。每轮原生 PTT 输入触发两段连续
回复；两段各自保存，下一轮模型请求须按原顺序保留前一轮输入与全部回复。
用例还检查每条记录的原音可下载，保留原有 EOS 和音频完整性检查，不把一轮限制为两条记录。

远端 SAUC、对话模型与 TTS 协议使用本地确定性夹具，不读取云凭据，也不验证真实 provider 的
识别或回答质量。设置 `GIZCLAW_NATIVE_HISTORY_EVIDENCE` 可保留 Giztest 报告、回放、
原始模型请求和完整 History 快照，逐轮对照输入、转写与记录顺序。该回归无 build tag，
随普通 Go 测试执行；真实 Dev 的 Lite 剧本对话仍需单独验收。

`audio_pacing.max_interval_started_at` 记录最大包间隔开始的 UTC 时间，可与其他会话及 Server 日志对齐，识别多个会话是否在同一时刻停顿。

TTS 协议夹具按累计媒体 deadline 发包。线程延迟后补发已经到期的帧，避免逐包重设相对 timer 把调度延迟累计到后续音频；显式注入的 900ms 断流仍必须被原有时序断言拒绝。真实 Provider 与物理设备验收仍属于独立验证。

### 带文本依赖的原音 Docker Giztest

```sh
bash tests/gizclaw-e2e/run_native_audio_functions_tests.sh
```

入口读取 `tests/gizclaw-e2e/.env`，也可用 `GIZCLAW_E2E_CREDENTIAL_FILE` 指定凭据文件；使用真实 Doubao Seed 2.1 Lite 原音输入、关闭 thinking，并在独立的本地 Docker Server、Edge 上分别执行前置文本判断和后置转写读取。每种组合先用 `completion: first_response` 在发送期间并行读取输出，并从输入发送结束计时，严格校验 2 秒首字、3 秒首音；再在新 Workspace 发送两份不同录音，要求模型输入路径为 `model`，检查 EOS 与音频完整性。完整回合的操作时钟包含录音发送与按键等待，不能拿来代替响应首包时钟。History 按该单回复夹具的声明逐轮精确对照实际转写及回复，同时下载用户和回复的音频。比较文本用于验证记录一致性，不判断回答的知识正确性。

完整回合在两轮之间重载 Workspace，第二份录音至少持续 15 秒。前后置 Script 同时读取 `input.text` 与 `input.messages`，输入预算设为 4096 字节，验证长原音按消息文字投影进入函数、仍以完整原音进入模型。Go 回归另行验证超限的可见文本和显式 binary input 继续被原预算拒绝。

包间隔、预缓冲和欠载保留在报告中作为观察数据，不是本入口的通过门槛。出现间隔时，须将 `max_interval_started_at` 与同一会话的 Eino、TTS 和 Peer delivery 日志对齐，核对是否存在节点等待造成的中途停顿；仅凭包间隔或零欠载不能确定原因。各组合独立执行并汇总退出状态，前一个失败不会跳过后续组合。

运行证据保存在 ignored `.testbench/native-audio-functions-*`，包含源文件摘要、二进制和 Docker 镜像身份、Giztest 报告与回放。入口退出时清理本次 Compose project、私有认证和任务 CLI，不修改线上集群。前置文本判断必须等待定稿；该实跑不注入识别延迟，不替代带门控的延迟/取消单元回归，也不代表剧情内容验收。

### 原音结构化分流 Docker Giztest

```sh
bash tests/gizclaw-e2e/run_native_structured_output_tests.sh
```

此入口复用原音函数测试的隔离 Docker 生命周期。隐藏 Lite 节点接收原音和有序 History，
以原生 JSON Schema 返回分类对象，再由普通 Lite 回复节点直接流式输出；两者均关闭 thinking。
控制 Model 启用 JSON output、关闭 function-call fallback，因此原音与 schema 的组合不受支持时会明确失败，
不会换一条 Provider 路径后声称通过。

四个用例分别经过 Server 和 Edge：每条路径先测原有 2 秒首字、3 秒首音，
再在新会话发送两份录音并在中间 reload；第二份为长录音，检查精确有序 History、原音下载、EOS 和音频完整性。
控制 JSON 不声明为 Graph output，夹具复用已有两个 State 字段，不提供固定对话答案。
包间隔和欠载仍只观察。证据保留及清理沿用 ignored `.testbench/native-audio-structured-*`，不修改线上集群。
Provider 回答质量和李白完整 23 轮内容复核仍须另行验收。

## PostgreSQL History 并发与回收

使用隔离的 PostgreSQL 17，安装 `pg_partman 5.5.0` 到 `partman` schema，配置 `max_connections=300`，并设置 `GIZCLAW_TEST_POSTGRES_DSN`。

```sh
go test -tags=store_e2e -count=1 -run '^TestPostgreSQLHistory' ./tests/integration/store
go test -count=1 ./pkgs/store/memory ./pkgs/gizclaw/services/ai/workspace
go test -count=1 -run '^TestPostgreSQLHistory' ./cmd/internal/server ./pkgs/gizclaw
```

回归覆盖跨分区唯一性、冲突 batch 原子回滚、独立消息并发进度、无新写入的分区回收，以及 Workspace 导入、原音频引用、失败回滚和旧表删除。`TestPostgreSQLHistoryGiztest` 使用真实 Server/WebRTC、8 个 Workspace 和 96 个并发 writer，每个 writer 写入 8 条记录，trigger 每条增加 30ms 数据库工作；确定性 Graph 保留 2 秒首字、EOS、持久化及 cleanup 断言，不调用外部模型。

## 共享 History 查询负载

```sh
bash tests/gizclaw-e2e/run_history_query_tests.sh .tmp/history-query-evidence
```

入口仅接受回环 DSN，并要求上述 partman 环境。固定 seed 7919，在 31 个到期日分区中准备 930,000 条列式消息、1,000 个会话；随后运行 160 个 reader、4 个 writer、32 个共享连接池探测，并在后台读写下执行 8 个 WebRTC Giztest 会话。

输出包含源码摘要、夹具信息、实际 SQL、索引、`EXPLAIN (ANALYZE, BUFFERS)`、查询和写入延迟、连接池等待、Giztest 报告与 `summary.json`。大负载需显式运行；普通 CI 运行较小的功能和迁移回归。合成 schema 保留以便分析，只清理输出中指定的 `gzc_history_query_*` schema。结果不代表线上归因、外部模型或物理设备容量。

## PostgreSQL run-state 与输入权限

```sh
npm ci && npm run build:console
git lfs pull --include 'third_party/audio/prebuilt/*/<os>-<arch>/**'
bash tests/gizclaw-e2e/run_run_state_tests.sh
```

将 `<os>-<arch>` 替换为宿主平台。入口需要 Go、Docker、Python 3 和 OpenSSL；使用仓库固定版本的 PostgreSQL 17/pg_partman 镜像，限制为 4 CPU / 1 GiB、256 MiB tmpfs 和 300 个连接，仅在回环地址监听，启用 TLS 与 SCRAM。测试不读取云模型凭据，不接触部署状态。ASR 从真实上行音频生成固定 transcript，Eino Graph 回显文本，TTS 输出有效 Opus；Server、WebRTC、Go Giztest、PG runtime/metadata 和输入权限调用链使用被测实现。临时 schema、Server、Peer 与本次容器在结束时清理，证据保留在 ignored `.testbench/run-state-*`，也可通过第一个参数选择证据目录。

默认 64 个不同公钥各完成初始语音、12 秒后台刷新窗口、再次语音和另一个 Workspace 的切换后语音。`GIZCLAW_TEST_RUN_STATE_CONCURRENCY` 接受 2–128；`GIZCLAW_TEST_RUN_STATE_SETTLE=70s` 延长结束后观察，检查默认空闲连接回收与协程收敛。测试保留生产的 2 秒权限预算与 5 秒刷新周期，要求文本/音频 EOS 和非空音频，数据库失败继续拒绝输入。

同一二进制依次执行无注入 `natural` 和 `slow-connect` 因果对照。后者先让池承接一次并发突发，再通过 TCP 代理给新连接在 TLS/认证之前增加固定 2.5 秒延迟；已有连接、SQL、取消连接均不延迟。这个控制用于证明建连尾延迟与连接复用的关系，不是生产延迟、容量或地域差异的估计。

设置 `GIZCLAW_TEST_RUN_STATE_BASE_REF=v0.29.4` 可以只用该 ref 的 `newPostgreSQL` factory 编译基线，其他源码与夹具保持相同；它不是运行完整旧 release。分别为基线和修复版本保存不同目录，基线的负向控制可返回非零状态。报告保存源码、二进制 SHA-256、实际文档、全部步骤/finally、权限 stage 日志、每 20ms 的 DBStats/协程数、PG backend/锁样本、`pg_stat_statements` 和 driver 建连/SQL/Rows/Tx 时序。driver observer 保留当前 pq 的 `Driver.Open` contract，不替换 SQL 或超时返回。`analysis.json` 区分失败任务与重复日志；采样未见锁等待不等于证明从未等待。

已有配置 `max_connections=300` 的本地 `GIZCLAW_TEST_POSTGRES_DSN` 时，可以运行以下连接复用、容量等待、取消、Rows/Tx 归还和空闲回收回归。连接复用回归会同时持有默认池的 128 条连接，再检查后续突发是否复用同一组 PostgreSQL backend：

```sh
go test -tags=store_e2e -count=1 -run '^TestPostgreSQLPool' ./tests/integration/store
go test -count=1 -run '^TestPostgreSQLInputPermission' ./pkgs/gizclaw
```

输入权限回归使用真实 PG 与确定性 Social binding，覆盖普通语音边界、SFU 后台撤权及真实 PG 表锁超时后的拒绝和恢复。它不代替真实 SFU 媒体转发、远程模型或物理设备验收。

## API Key 与设备标识数量限制

`bash tests/gizclaw-e2e/run_resource_limit_tests.sh` 构建四种 runner 并运行完整数量限制 lane。

`go test ./cmd/internal/server -run 'TestAPIKeyLimitGiztestGo|TestIdentifierLimitGiztestsGo' -count=1` 在临时状态上启动真实 Server 与 Edge。API Key 的共享场景 `server.api_key.limit.giztest.yaml` 验证第 11 个 Key 的 RPC `RESOURCE_EXHAUSTED`／`API_KEY_LIMIT_REACHED`、HTTP `409 API_KEY_LIMIT_REACHED`、拒绝后的数量不变、不同 owner 独立配额和撤销后的恢复。Giztest 的 `expect_error.reason` 精确比较 RPC 的结构化原因，错误码相同但原因缺失或不匹配也会失败。

`tests/gizclaw-e2e/testdata/identifier-limits/` 的三个 Go Giztest 验证 SN＋IMEI 合计超额、SN 反查索引满和 IMEI 反查索引满。设备通过真实 WebRTC SDK 上报标识，fixture 只解析测试 Key 的 owner 并通过已认证的 Admin HTTP connection 转发 refresh／get，不生成错误响应。场景要求真实 handler 返回对应 409 错误、原记录未写入标识，并且设备仍能 ping。

API Key 场景由 Go、JavaScript、C 与原生 Flutter 执行。`TestAPIKeyLimitSDKGiztests` 使用 `gizclaw_sdk_e2e` build tag，要求 `GIZCLAW_LIMIT_C_RUNNER` 和 `GIZCLAW_LIMIT_FLUTTER_RUNNER` 指向已经构建的 runner；缺少 runner 或 skipped step 都失败。SN／IMEI 的 Admin fixture 属于 Go lane，设备控制 C SDK 不提供 Admin API。

## Peer 封禁的真实 WebRTC 回归

`go test ./cmd/internal/server -run '^TestPeerBlockedSDKWebRTC$' -count=1 -v`
使用临时 SQLite 状态、真实 Server、Go SDK WebRTC 与 Admin HTTP 验证设备持续
打开 RPC stream 时与 block 并发，block 后断开、blocked 公钥重连失败、approve 后重新连接并成功 ping。
测试同时覆盖省略 `peer-admission` 的默认 open 模式与 registration-token 模式；
后者还要求握手返回 `peer_forbidden`。该测试没有 build tag，随普通 Go CI 运行，
无需 AI provider、外部凭据或 Docker。

## Doubao 低延迟真实 Giztest

设置真实的 `GIZCLAW_E2E_VOLC_ARK_API_KEY` 后运行：

```sh
GIZCLAW_E2E_DOUBAO_FAST_MODEL=doubao-seed-2-1-lite-260915 \
GIZCLAW_E2E_SERVICE_TIER_REPORT_DIR="$(mktemp -d)" \
  go test -tags=gizclaw_provider_e2e ./cmd/internal/server \
  -run '^TestDoubaoServiceTierGiztest$' -count=1 -timeout=5m -v
```

该测试通过 Admin HTTP 创建 Credential、Volc Tenant、`service_tier: fast` Model、Eino Workflow、RuntimeProfile 和 RegistrationToken，在临时状态上启动真实 Server，再执行 `testdata/doubao-service-tier/fast.giztest.yaml` 的三轮 WebRTC 文本对话。默认模型为 `doubao-seed-2-1-lite-260915`；`GIZCLAW_E2E_DOUBAO_FAST_MODEL` 可指定已开通低延迟服务的其他 Model ID 或 Endpoint ID。

请求通过透明观察器转发到真实 Ark HTTPS API，不替换上游响应。测试要求三轮都得到正确文本与 EOS、请求档位为 `fast`、上游 HTTP 200 且回显实际档位为 `fast`；降级到 `default` 或未回显档位不能通过。报告目录保存脱敏的 `giztest.json` 和只含档位、状态、时延、token 数及失败错误码的 `ark-tiers.json`。缺少凭据会明确失败；测试产生真实 provider 用量，普通无标签 Go 测试不运行它。

## RegistrationToken 准入与生命周期

```sh
bash tests/integration/sdk/run_admission_tests.sh
```

这个固定 lane 在临时 SQLite 状态上启动真实 Server，设置 `peer-admission: registration-token`，预置可连接的 Admin Peer 后通过 Admin HTTP 建立测试资源。它不需要 AI 凭据或 Docker，必须安装 Go、Node、protoc 与 Flutter，缺失任何 runner 都失败。Linux 需要图形会话、`libpulse-dev` 和运行中的 PulseAudio 音频设备，供 Flutter WebRTC 初始化。CI 启动 PulseAudio null sink，并将其 monitor 设为默认音源，再用 `xvfb-run -a` 运行同一脚本。

Go、JavaScript、Flutter 和 C Giztest runner 都在初次握手中把 `registration_token` 编成 SDK 的结构化凭证，并在连接后调用 `server.register`；`reconnect` 复用公钥且不带握手凭证。测试文档可用 `clients.<name>.admission_credential: {version, type, value}` 显式替换握手凭证，value 支持变量解析，registration_token 的注册 RPC 语义不变。

`tests/gizclaw-e2e/testdata/admission/` 的成功文档验证新设备注册、重复注册只计一次、限额用完后无凭证重连和再次幂等注册。其他文档以及 disabled、expired、exhausted 资源用于预期拒绝场景：runner 必须失败，且服务端必须实际返回一次 `403 peer_forbidden`。启动失败、未发送请求或 skipped 文档都不能通过。独立 Go SDK 测试位于 `tests/gizclaw-e2e/go/admission/`，giznet 的 WebRTC 测试还验证通用自定义 type/version，不让业务常量进入 transport。

CI 的 Native SDK Integration job 运行完整 lane；普通 Go 测试也运行 Go Giztest 场景。PostgreSQL Integration 运行 `TestPostgreSQLRegistrationTokenLifecycle`，包含老库迁移、编辑限制、幂等与两条独立连接争最后一个名额。SQLite 运行相同生命周期用例和独立连接并发测试。

The native SDK CI Ubuntu runner uses `setup/install-native-runner-tools.sh`
to install WebRTC build and virtual-audio dependencies. The same helper is
available to local Docker runners. It replaces the runner's default Azure Ubuntu
source with `archive.ubuntu.com`, supports mirrorlist and direct-source
configuration, and retains APT signature and package verification.

构建 runner 时，`setup/verify-flutter-native-close.py` 从 Flutter package configuration
定位固定依赖，运行其原生关闭进度 fixture。该 fixture 使用 native boundary doubles 编译
生产 C++ 关闭与查找函数，需要 Python 3 与支持 C++14 的 `clang++`；真实插件与引擎的
通道生命周期另由完整 Giztest lane 验证。

### RegistrationToken 并发注册

```sh
npm ci && npm run build:console
git lfs pull --include 'third_party/audio/prebuilt/*/<os>-<arch>/**'
bash tests/gizclaw-e2e/run_registration_load_tests.sh
```

将 `<os>-<arch>` 替换为本机平台，例如 `darwin-arm64` 或 `linux-amd64`。入口需要 Go、Docker、Python 3；使用仓库固定版本的 PostgreSQL 17/pg_partman 镜像 与 Redis 8.4.6，分别限制为 2 CPU / 1 GiB 和 1 CPU / 256 MiB，PG `max_connections=300`，Server/Go Giztest 默认 `GOMAXPROCS=8`。无需模型凭据。结束时只清理本次创建的两个容器与卷，原始证据保存在 ignored `.testbench/registration-*`；也可传第一个参数指定证据目录。

默认 PG 数据使用 Docker volume。`GIZCLAW_TEST_REGISTRATION_PG_TMPFS=1` 改用容器内 256 MiB 内存盘，仍受同一 1 GiB 内存限制约束，可排除宿主磁盘长时间停顿对锁粒度诊断的干扰；它不验证磁盘持久化性能。前后对比必须使用相同存储选项，并保留 `settings.txt` 与 `containers.json`。

`GIZCLAW_TEST_REGISTRATION_CONCURRENCY` 指定 2–128 个不同公钥，默认 64。测试在独立 SQL schema 和 Redis prefix 中启动生产 Server，Admin HTTP 建立 Profile 与 Token，Go Giztest 经真实 WebRTC 执行注册与同公钥四次重试。握手仍启用 registration-token policy；夹具串行安排 signaling 请求，以满足同 Token 同时查询拒绝的准入限制，然后通过 HTTP rendezvous 同时释放全部注册 RPC。报告的 RPC 时延不包括握手和 rendezvous，不代表未受控握手突发的容量。

场景覆盖共享 Token、独立 Token、已有 20,000 条激活的共享 Token、给 owner 写入增加固定 20 ms 的共享/独立 Token 对照，以及有限额 Token 用完名额后仍能重试的串行对照。20 ms 是观察事务锁范围的诊断夹具，不是生产时延预测。有限额 Token 仍须串行保护数量，不能用不限次数的吞吐结果代表它。每个场景校验激活数与 owner 绑定数，保存实际 Giztest 文档、报告、错误、每 10 ms 的 PG 活跃事务与 blocking PID、`pg_stat_statements`、容器配置、二进制 SHA-256 和源码信息。汇总提供注册与重试吞吐、p50/p95/p99、采样等待者与事务时间；采样中的 query age 不是 PostgreSQL 精确的累计 lock wait time。没有采到等待不等于证明从未等待。

`TestPostgreSQLRegistrationIndependentProgress` 在一个 owner 被外部事务阻塞时验证同 Token 的另一 owner 能提交，并保留有限额 Token 和同 owner 的串行对照。其他 `TestPostgreSQLRegistration*` 回归通过实际 blocking PID 安排最后一个名额、等待期间新增限额、Token 更新/删除先后顺序和取消回滚。它们通过 `GIZCLAW_TEST_POSTGRES_DSN` 运行，不依赖进程内锁共享；SQLite 生命周期与并发回归仍在普通 `go test` 中运行。

### Docker 准入与封禁

```sh
bash tests/gizclaw-e2e/run_admission_docker_tests.sh
```

这条固定 lane 在独立 Compose project 中启用 `peer-admission: registration-token`。
`docker/docker-compose.admission.yaml` 使用标准 Server 模板，只运行 Server 与两个 Edge，
不启动 TURN、Redis、LiveKit 或 provider 服务。它不读取或挂载 provider `.env`，
省略 SFU 配置和 provider 资源初始化；无需模型调用或 AI 凭据。
此 lane 使用 Server 公布的 TCP ICE 入口，不验收 relay。标准 `run_tests.sh` 保留
原有 Compose 文件、凭据 preflight、资源初始化与默认 `open` 行为。
Admission sets `PREBUILD_CLI=1` to compile the CLI once during image construction;
all three services reuse the existing prebuilt entrypoint. This keeps cold builds
outside readiness checks on small local runners. Standard images still build at
startup by default.
失败时先输出三个服务的末尾日志，再按项目拆栈。

入口先通过 Edge 登记配置的 Admin identity，再切回直连 Server 的 admin CLI context。
这是 Edge logical connection 的现有部署边界，不是 Admin key 的准入豁免；所有被测设备
都直连 Server。CLI JSON 命令创建 RuntimeProfile 及各 runner 独立的有效、禁用、过期和
单次激活 token，并检查 activation count。选择 CLI 是为了同时验证部署管理面，且无需
Terraform state；测试不会直接写数据库。

Docker 与进程内 lane 共用 `testdata/admission/` 文档和 `admissiontest` Go 驱动。
驱动转发真实 HTTP/signaling 响应；负例同时要求 runner 的失败报告和恰好一次 Server
`403 peer_forbidden`，任意连接失败或 skipped 都不算通过。封禁文档先完成注册、RPC、
API key 创建和真实 HTTP self 查询；驱动在返回该响应前通过 Admin block 检查在线 Peer
变为 blocked/offline。断开文档在旧连接上再次调用 RPC，要求明确的连接关闭错误，超时不算通过。
Flutter SDK 在 native 清理前传播必需 event session 的终止，并与调用方共享一次 Peer
关闭操作。runner 清理与重连使用 SDK close helper；Linux 原生实跑验证该事件顺序。
拒绝用例要求同一公钥 reconnect 得到 `peer_forbidden`；恢复用例在 block 后 approve，再验证同一公钥无凭据重连及 app-config RPC。编排使用实际请求信号，
不扩展 DSL，也不增加固定等待或整体兜底 deadline。Go/C 现有 ICE 建连重试仍被支持；
重连请求按封禁 checkpoint 前后统计，被禁握手仍要求恰好一次明确拒绝。

Local execution requires Docker and all tools needed by the in-process lane.
On Linux, use Xvfb and a PulseAudio null sink for the Flutter runner. This Docker
lane runs explicitly on the local host, outside ordinary CI. The entrypoint
always creates its own `GIZCLAW_E2E_DOCKER_PROJECT` and env file. On success,
failure or interruption, `setup/docker-compose-down.sh` removes only that
project's containers, networks, volumes and runtime state.

手动启动可使用 `bash tests/gizclaw-e2e/setup/docker-compose-up.sh --admission`；
它只启动无 provider 资源的栈，Admin bootstrap 与完整验收由上述 lane 负责。
普通栈仍可用 `GIZCLAW_E2E_PEER_ADMISSION=registration-token` 选择准入模式，但需自行
登记 Admin，且该开关只约束 Server signaling，不保护 Edge 终止的客户端握手。

`setup/docker-compose-up.sh` 与 `setup/build-linux-cgo.sh` 通过 `setup/docker-base.sh`
共用基础镜像构建参数。不设置源覆盖变量时保留 `Dockerfile.cn.base` 的 CN 默认值和
原有 CN 镜像 tag。设置覆盖变量时使用独立的 `custom-base` tag，并始终执行 Docker build，
避免已有 CN 镜像掩盖源变化；仍可命中 Docker layer cache。
`GIZCLAW_E2E_DOCKER_BASE_IMAGE` can select an explicit output tag. For local
execution with Ubuntu from DCDN and the package sources below, APT selects
`APT_MIRROR` on amd64 and `APT_PORTS_MIRROR` on arm64:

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

准入 Compose 文件在缺少所有 provider 变量和 runtime env 文件时仍能解析和拆栈。
lane 在 setup 前选定该文件，setup 在镜像构建前保存 runtime 状态，构建失败时也能
按项目完成清理。

## RuntimeProfile 配置持久化回归

`go test ./cmd/internal/server -run '^TestRuntimeProfileAppConfigGiztest$' -count=1`
启动使用临时 SQLite 数据库的真实 Server，通过 Admin HTTP 创建和更新配置，再用
Go Giztest CLI 的 WebRTC driver 执行 `server.app_config.get/list` 场景。测试覆盖
分页、设备重连、配置替换、Server 重启后读取，以及空 map 和省略配置的清空行为。
更新和清空断言位于 `tests/gizclaw-e2e/testdata/app-config/`，由该测试在相应生命周期
阶段执行；不需要外部 AI provider 或凭据，普通 Go CI 会执行这条链路。

PostgreSQL 使用独立测试 schema 验证已有表补列、重复初始化和配置读写：

```sh
GIZCLAW_TEST_POSTGRES_DSN='postgres://…' \
  go test ./pkgs/gizclaw/services/system/runtimeprofile -run '^TestPostgreSQLRuntimeProfileAppConfig$' -count=1
```

本地未设置 DSN 时跳过 PostgreSQL 测试；CI 的 PostgreSQL Integration job 强制提供
DSN 并运行该 package。测试只清理自己创建的 schema。


## Store E2E

`tests/integration/store` 通过导出的 Store API 验证 Redis 7.0、PostgreSQL 与 ClickHouse，不依赖
production package 的私有 test hook。目录内每个 Go 文件都使用 `store_e2e` build
tag，因此普通 `go test ./...` 不会选择这些测试或访问外部数据库。快速 SQLite
集成测试继续和对应 package 的单元测试放在同一个普通 `*_test.go` 文件中。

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

每个测试使用独立表名并尽力清理。错误、日志和 CI 输出不得打印 DSN、数据库
credential 或 Store payload。

Redis gate 使用两个独立 client 连接同一个数据库，验证跨 client 可见性、排序、expiration、batch、conditional-create race、compare-and-mutate race、prefix 隔离与 connector lifecycle。被选中的 endpoint 必须是 Redis 7.0 单节点；Redis Cluster 不属于 Store contract。

### TiKV Docker E2E

残留 secondary 锁与重复批量读取的回归入口：

```sh
bash tests/integration/store/run_tikv_duplicate_reads_tests.sh .testbench/tikv-duplicate-reads
```

该入口复用 presence benchmark 的独立三 voter 夹具，不运行压测、不发布宿主端口。测试先真实 prewrite，再只回滚 primary，确认 secondary 锁仍存在；随后覆盖 claim 形状的 mutation、比较后写入、比较后删除及带重复 key 的批量读取。它检查发出的 BatchGet／ResolveLock 没有重复 key、解锁完成、回读正确、重复结果内存独立，并等待三台 voter 的 safe-ts 越过操作后的时间戳。runner 还要求三台 voter 持续运行、重启计数为零、日志没有 FATAL。证据保存在指定的新目录，退出时仅清理本次 Compose project。Run this Docker regression explicitly on the local host, outside ordinary CI. It verifies artificial residual-lock handling, not the first production transaction or natural reproduction through complete connection churn.

```sh
bash tests/integration/store/run_tikv_tests.sh
```

仅运行共享 presence 的真实 TiKV Learner gate：

```sh
bash tests/integration/store/run_tikv_tests.sh .testbench/tikv-presence --presence-only
```

该用例在 PD 核实中心 voter 与地区 Learner 角色后，运行生产 `peerpresence.ReadBatch`，历史窗口为五秒。夹具通过 `tikv-test.toml` 将 `resolved-ts.advance-ts-interval` 设置为一秒；TiKV 的默认推进间隔为二十秒，不能据五秒窗口保证命中 Learner，部署应按实际 safe-ts 延迟选择窗口与推进频率，见 [TiKV 配置说明](https://docs.pingcap.com/tidb/stable/tikv-configuration-file/#advance-ts-interval)。更频繁推进会增加 CPU 和节点间流量。

十个同属一台 Server 的在线 Peer 读取十份快照和一份租约；这些 key 位于同一 Region 时共两个 RPC，一批读取十个 Peer，另一批读取唯一 Server 租约。成功请求必须实际命中 Learner。测试同时运行十六个并发调用方，并记录五十次串行与批量状态查询的延迟。复制暂停期间，中心下线状态与 Learner 的旧在线／房间快照必须可区分；恢复后读取必须收敛。

超时用例先预热连接，再通过测试专用 TCP proxy 阻塞真实 TiKV 响应，验证十项查询共用两秒预算，以及更短的 75 ms caller deadline。PD、Raft 和真实 TiKV 请求保持运行，测试不替换 KV 返回值。This local Docker gate covers storage and presence reads. Redis CI uses native primary/replica services for storage and presence contracts; real Social RPC/WebRTC/LiveKit E2E runs explicitly through local Docker harnesses. The TiKV gate does not cover membership authorization, profiles, HTTP/WebRTC, LiveKit, WAN latency or production capacity.

迁移用例使用同一夹具中的真实 Redis 8.4.6 主节点，验证 binary/empty value、绝对 TTL、Set/零分 Sorted Set、大集合分页、中断后的幂等恢复、目标写入保护、双向校验和实际 CLI 切换配置。Redis 镜像同样从 gizcr 获取并固定 digest。只运行迁移相关测试：

```sh
bash tests/integration/store/run_tikv_tests.sh .testbench/redis-tikv-migration --migration-only
```

该模式仍运行真实 PD、中心 voter 和地区 Learner；额外的 deadline gate 直接比较 Redis 的绝对 expiration 与 TiKV 中已保存的 deadline，不用 sleep 阈值推断 TTL 是否保留。


This entry point requires Go and Docker Compose. It cross-compiles Linux test
binaries and starts digest-pinned TiKV/PD 8.5.6 from
`gizcr.gizclaw.com/docker.io/pingcap/`: one PD, one central voter, one full
regional Learner, and a test-only TCP proxy. PD has a 256 MiB data tmpfs and
each TiKV has 1 GiB. The fixture reserves 64 MiB for KV and 32 MiB for Raft,
with a 128 MiB block cache, so production defaults do not classify small local
filesystems as full. Both TiKV containers set soft and hard `nofile` limits to
262144 to satisfy TiKV startup checks independently of host defaults. No host
ports are exposed. Tests verify placement rules and every Region's leader/Learner
identities through PD. Local runs retain startup, cluster, test and topology
diagnostics in the evidence directory.

The suite checks cross-client atomic CRUD, batches, deadlines, conditional create, CAS, collection limits, prefixes, and borrowed lifetimes. After seeded data enters the historical snapshot window, it disconnects center-to-Learner Raft streams while keeping queries available. Production Peer, route, API key and collection reads must use the regional Learner and retain the historical state. Rejected version conditions, failed first-assignment lookups and inconsistent post-write observations exercise bounded primary fallback without weakening ownership, retirement fences or atomic writes. Resuming replication verifies eventual visibility. A second binary checks ordered bounds, concurrent capacity, cross-key write skew, physical expiry reclamation, and concurrent refresh preservation.

Artifacts 写入 ignored `.testbench/tikv-*`；退出时只清理本次 Compose project。该 gate 验证实际 TiKV 的一致性路径，不覆盖中心多数副本故障、WAN 性能、重启持久性、外部子资源清理或完整 Edge ingress transport。

Redis CI provisions a native primary and read-only replica for storage and
presence contracts. The full Redis/LiveKit acceptance harness remains a local
Docker entrypoint:

```sh
bash tests/integration/store/run_redis_readwrite_tests.sh
```

入口需要 Go、Docker Compose 和本机平台的 Git LFS 原生音频库；运行前按本页其他 Go E2E 入口拉取对应平台的 `third_party/audio/prebuilt` 资产。它启动固定 digest 的 Redis 8.4.6 主节点和只读副本，两者各限制为 1 CPU / 256 MiB，只在本机回环地址发布随机端口。它运行普通 Redis 回归和 `TestReadWriteRedis...` 用例，验证真实复制、全部查询走副本、写入及 Lua 条件判断走主节点、跨 prefix 原子 root、读端失败不回退主节点，以及连接关闭。测试关闭写 client 后仍要求所有查询成功，并关闭读 client 验证主节点仍可写。日志和拓扑保存在 ignored `.testbench/redis-readwrite-*`，结束时只清理本次 Compose project 的容器、网络和卷。

已有隔离的主从环境时可以显式提供两个入口运行同一组测试：

```sh
GIZCLAW_TEST_REDIS_DSN='redis://127.0.0.1:6379/15' \
GIZCLAW_TEST_REDIS_READ_DSN='redis://127.0.0.1:6380/15' \
  go test -tags=store_e2e -count=1 -p 1 -run '^TestReadWriteRedis' ./tests/integration/store
```

这组测试要求读端是只读副本且属于写端的复制组，不验证自动选主、跨地域复制性能、设备端通知或生产部署。

无需 credential 的多 Server Docker gate 为：

```sh
bash tests/gizclaw-e2e/run_multi_server_tests.sh
```

双标签 Learner 读路由使用独立的固定入口：

```sh
bash tests/gizclaw-e2e/run_tikv_read_routing_tests.sh
```

该入口在相同隔离拓扑中增加第二个健康 Learner，让 Server A/B 使用不同的 `read_labels`。PD 验证每个 Region 的中心 voter 和两个带标签的 Learner。独立 KV client 先只读等待记录和成员可见，再验证 Get/BatchGet 及每标签十二次集合扫描；不匹配标签的对照仍须被 strict guard 拒绝。随后原样运行好友音频、群组删除重建音频和成员 Room 状态 giztest，保留有界 assertion-only 等待和单次 mutation。构建时 overlay 只记录生产 guard 看到的 peer/store 标签，不改变路由或响应。报告、拓扑、源码/二进制摘要、路由观测和进程状态保存在本次忽略的 `testdata/multi-server/<project>/`；退出仅清理本次 Compose 资源。不需要 Provider 凭据，不发布宿主端口。这一手动入口补充 SDK 的反向扫描、冷 cache 与重试选择测试，不验收 WAN 行为或生产容量。

双 Server 并发创建同一 Peer 的遗留锁回归可单独运行：

```sh
bash tests/gizclaw-e2e/run_tikv_contention_tests.sh
```

该入口复用双 Server Docker 拓扑，用构建时 overlay 安装只协调时序、原样转发请求和响应的 TiKV RPC observer。两台 Server 的生产 mutation-prefetch 同时遇到真实 prewrite、primary rollback 后的 secondary 锁，分别覆盖 A、B 获胜。测试要求两端完成解锁且 BatchGet／ResolveLock 均无重复 key，败方出现真实写冲突，最终 Peer、固定归属、本地 PeerRun 和获胜连接正确；还检查 voter、Learner 的 safe-ts 继续推进、相关进程没有退出或重启、日志没有 FATAL。`run_tests.sh` 将其纳入独立的 `docker:tikv-contention` 阶段，不需要语音服务凭据。报告保存在本次 `testdata/multi-server/<project>/`，退出时清理本次 Compose project。设置 `GIZCLAW_E2E_TIKV_BASE_REF` 可仅 overlay 指定 ref 的两份 TiKV KV 实现文件作负向对照，报告记录实际 commit 与源码摘要；它不运行完整旧 release，也不证明线上首次故障事务。

它运行 TiKV 8.5.6（PD、中心 voter 和地区完整 Learner）、两台使用不同本地 runtime state 的 Server、配置 Server 顺序相反的两台 Edge，以及一台单机 LiveKit；Server 通过 `services.sfu` 使用同一 signaling URL 与该 Compose project 生命周期内生成的 test credential。Go 用例验证 Peer 固定归属、经任意 Edge 回到 home Server、API Key 经 Edge 路由到 owner Server、foreign Server 拒绝、本地 PeerRun 写入、共享 KV 与本地状态隔离，以及 SFU Room 的按需创建与 LiveKit 重启后的有界重连。随后由 giztest 串行运行 `sfu.*.giztest.yaml` 场景：client 经不同 Edge 注册到不同 Server，验证跨 Server 加好友、加群、成员上限、成员移除后的撤权，以及 `listen` 模式下的对话广播只到达房间内其他成员。真实 LiveKit 是唯一验收环境，不用内存 fake 替代。它不验证 Workflow Workspace routing。

主 `run_tests.sh` 在标准 SDK 场景和该 stack 清理完成后，也运行这个双 Server gate。标准 `docker-compose.yaml` 与 multi-server stack 的 Peer、assignment、API key、Friend 和 FriendGroup 使用同一 TiKV connector；业务 SQL 仍由各 Server 独立持有。PD、TiKV、LiveKit 等外部服务镜像全部从 `gizcr.gizclaw.com` 拉取并固定 digest；Server、Edge、fixture 与 runner 从本地源码构建，构建基础镜像同样来自 gizcr。TiKV 数据使用项目独立的临时内存文件系统，结束时随该 project 清理。标准 Docker 镜像在构建时预编译 CLI 和 fixture apply 辅助程序，Server、Edge 与初始化流程直接使用这些构建产物。

通用的 `server.friend.list`、`server.friend_group.members.list` 与 `server.friend_groups.http` 场景也等待共享 presence 进入历史视图。首次 RPC 状态断言最多十次、间隔十秒，只重试 assertion。HTTP 场景先经对应的成员列表 RPC 等待状态可见，再执行原有 HTTP 状态与权限断言；HTTP step 不设置重试策略。 原生 foreign-admission 与 telemetry 检查比较 assignment 和业务记录，仅排除会随合法连接及租约续期变化的 runtime-presence record 及其对应的 TiKV expiry-index 项；assignment 和业务记录的 expiry 项、格式异常的索引 key 与其他 namespace 仍参与严格比较；SQL PeerRun 隔离与固定归属路由断言保持严格。

Docker 夹具为 PD 元数据配置 256 MiB tmpfs，为中心和地区 TiKV 各配置 1 GiB tmpfs，隔离本机 Docker 存储 I/O 停顿；通过 `tikv-pd.toml` 将 [PD leader lease](https://docs.pingcap.com/tidb/stable/pd-configuration-file/#lease) 设为 15 秒。`tikv-test.toml` 将预留空间设为 64 MiB、Raft 预留空间设为 32 MiB、block cache 设为 128 MiB，TiKV 容器各有 4 GiB 内存上限，匹配小型夹具容量。仍运行真实 RocksDB、Raft 和 Learner 数据复制。数据只在本次测试内有效；该夹具不验收 SSD 性能或 TiKV/PD 重启持久性。

`TestTiKVLearnerLagThroughBothEdges` 通过公开 Go SDK 和真实 WebRTC/HTTP 验证复制延迟：先让 active Peer 与凭据进入 60 秒历史快照，再阻断中心到 Learner 的 Raft 流并保留地区查询通路。During the freeze, first claims through both Edges must preserve the correct home. A newly committed assignment absent from the historical view may return a routing miss through the other Edge; it cannot be reassigned. Cross-Edge roaming uses seeded, already-visible assignments and must succeed with the original home. After SDK key revocation, HTTP through both Edges still authenticates against the retained snapshot. After SDK deletion of a Peer on each home, primary diagnostics verify the committed deletion fences while Learner controls retain the old active records. Task discovery also uses historical reads. After replication resumes, the test waits for discovery and verifies primary tombstones and home-local Workspace/owner-binding cleanup, then waits for those cleanup writes to enter the historical view. Both Edges must then reject revoked keys and deleted-Peer reconnects; fixed home assignments remain retained.测试 client 将对照读固定到 PD 已确认的地区 Learner，要求返回旧 active Peer、旧 key 索引且看不到新 assignment，以证明这些断言确实发生在复制滞后期间。对照请求由测试显式标记；即使 SDK 重试清除 stale-read 标记，也保持原历史时间戳并固定到 Learner。应用 Server 的 client 保持正常 SDK 路由；标签偏好允许 SDK 在慢节点时回退其他 store，对照读的固定路由只用于测试证据。该 gate 不衡量 WAN 吞吐或中心多数副本故障恢复。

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

`sfu.*.audio-bytes` 使用仓库内的 Ogg/Opus 音频；`sfu.friend-group.members-in-room` 与 `sfu.presence.cross-server` 不收发音频。这些场景都不需要语音服务凭据，在默认 multi-server gate 中运行；另外三个 SFU 场景需要 TTS/ASR，只有 `tests/gizclaw-e2e/.env`（或 `GIZCLAW_E2E_CREDENTIAL_FILE` 指向的文件）提供完整 Volc/Doubao 凭据时才运行，seed 此时才种入 `asr` 与 `narrator` alias。这三个场景的合成文本是中文、转写用 `language: zh-CN`，与种入的中文 `narrator` 声音一致。排查转写失败时用 `GIZCLAW_E2E_GIZTEST_EVIDENCE=full` 运行，报告会记录实际识别出的 transcript。

`sfu.presence.cross-server` 在两台 Server 的独立 registration token 下连接 Alice 和 Bob，经双方真实 RPC 查询好友 `online`／`last_seen_at` 与群成员 `online`／`in_room`。它依次断言未运行时在线但不在房间、双方运行群 Workspace 后均在房间、一方 stop 与另一方重连后双方仍在线但离开房间，以及无需重新注册即可再次进入原房间。列表从两台 Server 分别查询；随机公钥决定成员排序，因此只有在双方处于相同状态时才断言两个列表项。Presence 断言最多十次、间隔十秒，以容纳夹具的六十秒历史窗口。该文件在 `run_multi_server_tests.sh` 的默认场景中显式列出，由本地完整 `run_tests.sh` 的 `docker:multi-server` 阶段纳入。

不依赖语音服务的 SFU 场景覆盖如下边界：

| 场景（省略 `sfu.` 和 `.audio-bytes`） | 验证内容 |
| --- | --- |
| `presence.cross-server` | 两台 Server 分别查询异机好友在线与最后观察时间；群成员入房、停止／重连清空房间、同身份重入，允许共享 KV 历史读延迟 |
| `friend.cross-server` | 两台 Server 上的好友双向 PTT 和可关联首包计时，发送方不收到自己的音频或生成首包接收样本 |
| `friend-group.remove-readd` | 三客户端一发多收的首包关联；等待踢出撤权后被移除者无音频/首包样本，其余成员继续接收，加回并选择原 Workspace 后恢复双向音频 |
| `friend-group.reconnect-readd` | 被踢出后重连仍无成员权限，加回后无需再次注册即可选择原 Workspace 并恢复双向音频 |
| `friend-group.rapid-readd` | 连续三轮立即踢出再加回，不等待周期撤权，验证 PTT 和 realtime |
| `friend-group.mixed-server-members` | 每台 Server 两名成员，移除本机和异机成员；其余成员继续通话；重复添加不重复计数，owner 添加与邀请重入恢复广播 |
| `friend.delete-readd` | 删除好友后双方撤权，重新添加生成新 Workspace 并恢复通话 |
| `friend-group.delete-recreate` | 删除群后同名重建生成新 Workspace，未重新加入的旧成员收不到新群音频 |
| `workspace.isolation-switch` | 两个跨 Server 群的音频隔离、成员切群及切回 |
| `workspace.stop-reconnect` | 双方停止后重选原 Workspace，同一 Peer 断线重连后无需再次注册即可恢复双向 PTT/realtime 音频 |
| `friend-group.members-in-room` | `server.friend_group.members.list` 的 `in_room`：在线但未运行时为 false，选择群 Workspace 后为 true，运行另一个群的 Workspace、`server.run.stop` 与断线重连后为 false，同一 Server 上的其他成员看到相同结果；全程 `online` 为 true |

媒体断言检查实际 Opus 字节和包数，不重试媒体步骤；运行状态等待有明确上限。快速加回用例覆盖撤权检查与重新激活的竞争窗口，不保证每次都命中某一种执行顺序。每个场景使用独立 Peer 和资源，`finally` 清理运行时、社交资源和 Peer；完整报告位于 `tests/gizclaw-e2e/testdata/multi-server/<project>/sfu-report.json`。这些用例不验证设备扬声器播放或转写内容。

两类不依赖 Provider 的本地 SFU 回归可分别运行：

```sh
GIZCLAW_E2E_SFU_CASE=startup GIZCLAW_E2E_SFU_REPEAT=32 \
  GIZCLAW_E2E_SFU_EVIDENCE_DIR=/tmp/gizclaw-sfu-startup \
  bash tests/gizclaw-e2e/run_multi_server_tests.sh
GIZCLAW_E2E_SFU_CASE=removal GIZCLAW_E2E_SFU_REPEAT=4 \
  GIZCLAW_E2E_SFU_TERMINAL_DELAY_MS=1500 \
  GIZCLAW_E2E_SFU_EVIDENCE_DIR=/tmp/gizclaw-sfu-removal \
  bash tests/gizclaw-e2e/run_multi_server_tests.sh
```

这两个入口使用两台真实 Server、两台 Edge、共享 TiKV、独立 PostgreSQL 数据库和
LiveKit，固定音频来自仓库内的 Ogg/Opus。每任务三个 SFU participant；`REPEAT` 是任务数，
默认同时运行这些任务，不能把它当作单房间人数。先以 1、4、16 个任务验证基线，再增加突发。
`startup` 在选择 Workspace 前用 barrier 对齐任务，并保留广播字节和首包检查；`removal`
保留三人广播、移除者零音频、未移除者正常收听、设备 ping 和加回后的双向媒体检查。
这两个入口跳过依赖 SQLite 文件布局的 Go multi-server 套件；该套件仍由默认入口单独运行。

日志 Store 反压回归固定使用一个三客户端任务，依次验证 Carol 入房、实际音频首输出、
Bob 停止与取消清理，最后执行完整成员移除/加回恢复控制：

```sh
GIZCLAW_E2E_SFU_CASE=logging \
  GIZCLAW_E2E_LOG_PRESSURE_BASE_REF=b913ace9e8b31890f67b0cb47f99cb38d41862c9 \
  GIZCLAW_E2E_SFU_EVIDENCE_DIR=/tmp/gizclaw-log-pressure-before \
  bash tests/gizclaw-e2e/run_multi_server_tests.sh
GIZCLAW_E2E_SFU_CASE=logging \
  GIZCLAW_E2E_SFU_EVIDENCE_DIR=/tmp/gizclaw-log-pressure-after \
  bash tests/gizclaw-e2e/run_multi_server_tests.sh
```

`LOG_PRESSURE_BASE_REF` 只替换该 ref 的三个 `pkgs/gizlog` 实现文件，其他 Server、
SFU、SDK 和夹具源码相同；它不是完整旧 release 的运行结果。基线预期非零退出，
仍执行全部独立阶段和恢复控制。`logging-join`、`logging-media`、`logging-stop`
可单独诊断。构建 overlay 仅给 Server B 安装内存 gated LogStore 和内部控制 listener，
正常 CLI 不链接该夹具，不新增生产配置或公网端口。夹具使用 INFO 的 stderr 与 Store sink，
等待真实 worker 进入 Append，再按固定 worker pool 的在途批次留出填充余量，
填满实际 1024-job 队列，再暂停最多四秒；Store 遵守 worker context，恢复后记录接受的
key 数和重复数。RPC deadline 固定一秒，音频首输出限 1500 ms；原有完整 listen 窗口、
字节/包数、撤权 EOS、移除者静音、剩余成员收听和重新入房断言均保留。
每阶段保存 Giztest 文档/报告、释放前协程快照与恢复后的队列/接受计数，另存源码与
二进制 SHA-256。结果、合成身份和媒体仅留在 ignored 本地目录，不提交或上传。
该测试证明媒体与取消能隔离系统日志压力，不证明真实 TLS 服务的吞吐或变慢原因。

默认使用 UDP mux：`rtc.udp_port: 7882-7889`，共享八个 ICE UDP 监听端口，
不随 participant 数分配更多端口。`port_range_start/end` 为 0，避免覆盖复用模式。
设置 `GIZCLAW_E2E_LIVEKIT_UDP_MODE=range` 和 `GIZCLAW_E2E_LIVEKIT_UDP_END=50100` 可执行窄范围
负对照：Go SDK 的 publisher/subscriber 使用独立 ICE transport，96 个 participant
需要 192 个 IPv4 UDP socket，101 个端口不能承载全部入房。端口预算应按所有 Room 的实际
participant 和尚未回收的连接计算。

`TERMINAL_DELAY_MS` 是明确的故障注入：只在本地构建 overlay 中延迟真实撤权 EOS，
不改变错误内容或 Runtime 状态，也不进入正常 Server 二进制。设为 0 可运行自然时序；
设置 `GIZCLAW_E2E_SFU_ACCEPT_REVOCATION=0` 可验证严格的旧 listen 契约会拒绝迟到撤权。
不能把注入复现计为自然复现。入口保存独立的 `sfu-report.json`、派生场景、二进制 SHA256、
源码版本／dirty 标记、拓扑、并发和注入参数，以及脱敏服务日志；退出时只清理本次 Compose
project 和 volume。外部基线二进制可通过 `GIZCLAW_E2E_SFU_BINARY` 提供，同时必须设置
`GIZCLAW_E2E_SFU_BINARY_REVISION`；不支持新字段的基线 CLI 需要上述严格契约选项。

### Cloud ObjectStore conformance

同一个 tagged package 包含 `TestObjectStore`。通过
`GIZCLAW_OBJECTSTORE_PROVIDER` 选择一个已经存在的测试 bucket/container；值必须是
`volc-tos`、`aliyun-oss`、`gcs` 或 `azure-blob`：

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

TOS 可另外使用 `GIZCLAW_TOS_SESSION_TOKEN`，OSS 可使用
`GIZCLAW_OSS_SECURITY_TOKEN`；Azure identity 来自标准
`DefaultAzureCredential` environment 或 managed identity chain。每轮使用生成的
`gizclaw-e2e/` logical prefix，并验证 cleanup 后没有 residue。不得打印或提交
credential value。没有可用 account 时，应把对应 provider 明确记录为 `SKIP` 并保留
interoperability risk；只完成 tagged compile 不能算 live pass。

### Remote Memory scope purge

默认 Docker Giztest 使用真实 GizClaw Mem0 与 PostgreSQL/pgvector。Server 与 Mem0
共用 `postgres` 实例，分别使用 `gizclaw_server` 与 `gizclaw_mem0` 数据库和非 superuser
角色；两个角色不能连接对方数据库。Mem0 使用与 Dev Server Node 相同的 Doubao
提取模型、Ark multimodal embedding、1024 维 pgvector 和 HNSW；标准 `.env` 的
`GIZCLAW_E2E_VOLC_ARK_API_KEY` 提供模型凭据，不需要 Mem0 Cloud 配额。Mem0 service
与主栈共用 `docker/compose.memory.yaml`，启动等待 PostgreSQL 和 Mem0 就绪，退出
使用现有 project 级容器、卷、网络清理。

共享的 `docker/compose.memory.yaml` 将临时 PostgreSQL 数据放在有界的 2 GiB tmpfs。
PostgreSQL 的 `fsync` 和 `synchronous_commit` 仍开启；这套功能夹具验证 SQL、角色隔离
和向量行为，不依赖宿主虚拟磁盘的同步延迟。PostgreSQL 容器停止时数据会丢弃，因此
不验收数据库容器删除后的恢复或存储持久性。

本地独立的真实链路回归通过 `bash tests/gizclaw-e2e/run_mem0_tests.sh` 执行，
与默认主栈使用同一 service 和 PostgreSQL 分库结构。它通过真实 Server、
WebRTC Peer RPC 和 committed Giztest 验证独立 policy reload、原始文本模型提取、
改写 query 的向量检索、Peer 共享与 Workspace 隔离，以及删除后的 pgvector 零残留。
该回归只需要 Ark credential（可通过 `GIZCLAW_E2E_CREDENTIAL_FILE` 指定文件），
没有 credential 时明确失败。这条真实模型回归由本地显式执行，不加入 GitHub Actions。
其他 provider 的 Store contract 和 scope 测试继续独立运行。

`mem0-self-hosted.batch.giztest.yaml` 使用真实 Eino Graph，在一个
`memory_observe` 的 facts 数组中提交用户输入和助手输出两条 Fact，并在 reload
前后都断言两条召回；另一 Workspace 与 Peer 均为空。助手文本由确定性的 Eino
Starlark 节点生成，Mem0 embedding、SDK 和 PGVector 均为真实实现。
同 runner 的 Store 回归覆盖响应丢失、六个独立 adapter 并发重试、payload conflict、
鉴权拒绝、删除和 purge；Python integration 在真实 embedding/PGVector 上注入
第二项写入前故障，再由三个新进程补齐，验证持久化恢复。最终同时检查 vector
collection 和 observation reservation 零残留。

`eino-memory-scope.peer-and-workspace.giztest.yaml` 在 Docker Giztest 的真实
Server/Peer/Mem0 路径上创建同一 Peer 的两个共享 Workspace（两个 binding alias
指向同一 Layout）、一个隔离 Workspace，以及另一 Peer 的共享 Workspace。它写入带
随机标记的 direct Fact，并断言跨 alias 命中、双向隔离，以及删除一个共享 Workspace
后另一个仍能命中；最终删除测试 Peer。

真实火山云项目的 `TestVolcMemoryLayoutScopeRouting` 使用产品 `memorystore.Registry`
和带唯一运行标记的 direct Fact，验证当前 Layout 的 Peer/Workspace scope、另一 Peer
隔离、跨 Workspace 召回与清理。它要求
`GIZCLAW_MEMORY_PROVIDER=volc-mem0`、`GIZCLAW_VOLC_MEM0_PROJECT_ID`、
`GIZCLAW_VOLC_MEM0_ENDPOINT` 和 `GIZCLAW_VOLC_MEM0_API_KEY`；project ID 必须与
data-plane key 对应。测试 host 必须能解析并访问该项目的 VPC endpoint。测试通过
`-tags=store_e2e -run '^TestVolcMemoryLayoutScopeRouting$'` 显式选择，不进入普通
`go test ./...`。

同一个 tagged package 包含 `TestMemoryScopePurge`，用真实的 Mem0 系 provider 校验
Workspace 删除时的 memory purge。通过 `GIZCLAW_MEMORY_PROVIDER` 选择：

| Provider | 必填变量 | 可选变量 |
| --- | --- | --- |
| `volc-mem0` | `GIZCLAW_VOLC_MEM0_ENDPOINT`、`GIZCLAW_VOLC_MEM0_API_KEY` | |
| `mem0-self-hosted` | `GIZCLAW_MEM0_SELF_HOSTED_URL` | `GIZCLAW_MEM0_SELF_HOSTED_API_KEY` |
| `mem0-platform` | `GIZCLAW_MEM0_API_KEY` | `GIZCLAW_MEM0_ENDPOINT`（默认 `https://api.mem0.ai`） |

```sh
GIZCLAW_MEMORY_PROVIDER=volc-mem0 \
GIZCLAW_VOLC_MEM0_ENDPOINT=https://... GIZCLAW_VOLC_MEM0_API_KEY=... \
  go test -tags=store_e2e -count=1 -v -run '^TestMemoryScopePurge$' ./tests/integration/store
```

Volc data-plane key 决定 memory project，因此应使用专用测试 project 的 key，不需要
project ID 或 AccessKey。Self-hosted lane 使用仓库的 Mem0 OSS 服务
（`build/mem0/Dockerfile`，`mem0ai 2.2.1`），它提供标准的按 entity
过滤的 `GET /memories` 与 `DELETE /memories`，并从挂载的 `tests/gizclaw-e2e/.env`
读取模型 key：

```sh
PLATFORM=linux/amd64 IMAGE=gizclaw-mem0 build/build-mem0.sh
docker run -d --rm -p 127.0.0.1:18000:8000 \
  -e MEM0_CREDENTIAL_FILE=/run/gizclaw-e2e.env \
  -v "$PWD/tests/gizclaw-e2e/.env:/run/gizclaw-e2e.env:ro" gizclaw-mem0
GIZCLAW_MEMORY_PROVIDER=mem0-self-hosted GIZCLAW_MEM0_SELF_HOSTED_URL=http://127.0.0.1:18000 \
  go test -tags=store_e2e -count=1 -v -run '^TestMemoryScopePurge$' ./tests/integration/store
```

未设置 provider 时 skip；未知 provider 或缺少所选 provider 的必填变量会在发出任何请求前
失败，provider 错误或超时一律失败，不会降级为 skip。每轮向两个生成的 Workspace ID
各写入一条 direct Fact，并为第一个提交 extraction；在异步 job 可能仍在运行时 purge
第一个 Workspace，等待 job 结束，再像 Workspace 删除重试 `memory_residual` 那样反复
purge 与校验。之后如果第一个 Workspace 在静置期间又出现迟到的 Fact，或第二个
Workspace 的 Fact 被删除，测试失败。测试只触及通过 `memory.BindApp` 绑定的
`gizclaw-e2e-purge-<unix-nanos>-a`/`-b` 两个生成 Workspace ID；cleanup 即使在失败后
也会 purge 两者直到校验为空。日志记录校验为空前用了几轮 purge。




## Credential-backed harness 约束

GizClaw、GenX 和 Memory 的 live suite 各自只拥有一个 ignored `.env`，
由 committed、仅含 credential 的 `.env.example` 定义。每个字段对该 harness 的每个
`run*_tests.sh` 都是必填项，即使某个短入口并不消费其中全部 credential。缺文件、
缺字段、空值、纯空白或占位值必须在安装依赖、build、启动 Docker/service、执行 Go
测试或访问 provider 前直接失败；诊断只能打印字段名，不能打印值。

每个入口的 package 和 test selection 固定在仓库脚本中。入口选定后可以通过环境变量
提供非秘密 runtime 参数，但不能用环境变量选择 coverage，也不能把已选测试的失败改成
skip。Provider、fixture、网络、timeout、rate limit 或 native runtime 问题都必须使
命令失败。对这些脚本入口，绕过入口的 tagged `go test` 不能作为 live suite 的验收证据。
LoCoMo 是下文说明的例外：其 Go 测试名就是受支持的 selector。

## GizClaw Docker E2E

完整入口在预检中构建 Go CLI 并实际执行 `--help`，随后由 CLI suite 运行真实命令。SDK harness 的 setup Server 就绪检查直接复用 Go SDK 的 context 连接，在原就绪预算内验证已认证的 Peer HTTP 与 RPC Ping；它不把额外 CLI 子进程的启动耗时计为 Server 不可用。必需事件流、HTTP 与 RPC 服务流的打开共用 probe context；打开操作阻塞时，取消或到达 deadline 都会使其退出。

`tests/gizclaw-e2e` 是 Docker-backed 的完整 GizClaw 环境。Go 测试使用
`gizclaw_e2e` build tag，因此不会进入普通 `go test ./...`。

Eino 语音助手与 concurrency 的 reload-initiative 功能探针使用只需一个数字回答的短算术输入，在原有 30 秒 step 预算内检查 route rearm、下一轮完整响应、终态错误与 History。语音助手还断言一条回复，以及文本和音频 EOS；不评判答案语义，沿用原有 Workflow 和模型配置。
Eino realtime 并发探针合成其声明的 `prompt`，首文本 2 秒与首音频 3 秒的限制不变。

标准 Go Giztest 调用端在本地 Server 容器内经 `edge:9821` 执行，沿用相同文档、
并发和断言，报告原子复制回宿主机。取消会终止本任务的容器内进程，原有阶段时限也覆盖
该进程。这验证 Docker 网络路径；宿主转发链路与设备音频时序需要各自测量。

标准 Docker 调用端与 multi-server runner 使用 `GIZCLAW_E2E_GIZTEST_EVIDENCE`
选择报告详细程度。默认保留脱敏证据；显式设为 `full` 时保存实际识别文本和回复文本，
用于排查断言失败。完整报告应保留在本地并限制访问。标准调用端在启动测试进程前拒绝
其他值。该设置不改变场景选择、断言、并发或 deadline。

完整功能门禁使用 `bash tests/gizclaw-e2e/run_tests.sh`，`--functional` 执行相同的完整套件。
它覆盖 JavaScript、Flutter、C/cgo、Go Admin/OpenAI、CLI、Terraform、标准 Giztest、
多 Server 与 TiKV。GizClaw 断言路由、轮次归属、完成边界、媒体完整性、发送节奏、权限和清理；
剧情评分由 Raids 负责。

JavaScript History 音频互操作探针通过独立 stdin 控制通道接收客户端确认。
客户端核对完整 metadata 和二进制 payload 后才发送确认；探针在原有 30 秒预算内
等待确认，随后关闭父 Peer connection 并退出。写完响应 EOS 本身不代表远端已收到
所有排队帧；缺少确认、无效确认和等待超时均失败。

Flutter runner 支持 unary RPC 的 `retry`：2–10 次尝试，`on` 可选择
`timeout`、`assertion`，省略时仅重试 timeout；正的 delay 最长五分钟。
HTTP、其他 operation 和 `finally` 不接受此策略。失败尝试回滚其变量捕获，成功尝试
保留捕获；报告记录每次尝试的状态、耗时、失败分类与脱敏错误。所有尝试和 delay
共享原有任务 deadline，单次 RPC 使用剩余任务预算、显式 step timeout 与现有
30 秒 RPC 上限中的最短值，由 SDK 结束超时请求后再进行下一次尝试。

```text
tests/gizclaw-e2e/
├── docker/      # Compose services 与容器入口
├── setup/       # 环境启动、停止和 seed 脚本
├── testdata/    # committed identities、resources 与 ignored runtime output
├── cmd/         # 真实 gizclaw CLI 测试
├── giztest/     # 声明式 Peer RPC、Workflow 与 benchmark 场景
└── go/          # Admin、delete、Edge 与 OpenAI 专项测试
```

`tests/gizclaw-e2e/testdata` 下的 `workflow_catalog_test.go` 是不需要 Docker 或
credential 的静态 fixture 检查，覆盖 Workflow catalog、Eino graph、Workspace
与 Server/Edge 配置模板。Go 的 `./...` 模式会跳过名为 `testdata` 的目录，所以它不属于
`go test ./...`；CI 的 Go Test job 单独运行它，本地修改这些 fixture 时也要执行：

```bash
go test -count=1 ./tests/gizclaw-e2e/testdata
```

业务 fixture 直接组合 Eino 的 Prompt、ChatModel、Memory 与类型化 State。
狼人杀、解谜和诗词闯关用一个有界 Starlark 节点处理确定性规则，模型只负责叙述。
狼人杀持久化座位身份、出局、投票及胜负；完整角色表在对局期间不进入角色 Prompt，
也不进入长期 Memory；终局已经公开的身份可用于复盘。
规则直接渲染玩家的私密身份、查验结果及狼人应知的同伴提示；各角色只接收自己的身份
和允许知道的信息。同伴拒绝理由不会写入公开 Memory。规则直接渲染实际票数和终局阵营人数。
解谜保留《雨夜留声机》的四类证据门槛，
动机须同时取得遗嘱与旧报纸，未发现的单条线索不进入叙述上下文；
诗词按唐宋元明的固定答案目录计分，每关只颁发一次徽章。长期 Memory 只观察公开状态。
短期对话由原生 History 提供，Graph 只持久化游戏进度，不另存一套对话 channels。

剧本 Prompt 明确角色立场、对玩家当轮理由的回应、各阶段可执行操作和主线收束。
当前 State 高于历史叙述与长期 Memory；解谜只叙述已取得证据，诗词提示不直接提供答案，
狼人杀的法官公示由规则直接生成，模型在对局期间只提供存活角色的台词，终局可回应
已出局角色的复盘问题；最终发布节点拒绝模型的
阶段、计票、判胜和私密身份宣告。角色模型的历史投影 NPC 台词与玩家白天公开发言，
不包含私密提示或玩家夜间操作。实际死亡记录分别标记袭击、毒药、放逐和猎人开枪。终局身份表也由法官直接渲染，
不交给模型猜测。
狼人杀规则节点生成法官公示。Eino 原生 Batch 每轮最多并行调用两名相关角色，
分别传入自身身份、狼队应知同伴、公开对话和上次个人立场，不共享完整身份表。
角色发言前获得自己的本轮确定投票目标，该目标与规则随后提交的 NPC 票一致；
其他角色未提交的投票意向不进入它的 Prompt 或公开 Memory。
NPC 狼人的投票策略排除已知狼队同伴。猎人受袭或被放逐时，NPC 自动按自己的上一张
公开票选择仍存活的目标，目标失效时按座位与轮次选择；玩家猎人先获得开枪或放弃的机会，
然后才结算胜负。被毒杀的猎人不能开枪。规则直接回应终局猎人规则追问与告别。
发布节点校验角色台词，合并法官公示后作为一个 assistant 文本输出，共用一个回合结束边界。
VoiceAdapter 在同一音频路由内按角色选择 Voice。首响应测量包含本轮角色生成的等待。
游戏进度直接保存在 State，对话使用 History；不逐轮调用长期 Memory，终局仅观察一次
公开状态审计。旅程与多角色故事在取经章兑现前面形成的承诺；
主线完成后转入复盘或简短告别。原生示例用于验证 State、History、Memory、分支与音色路由。
候选 Prompt 将历史与本轮输入分开，并在本轮输入旁重新提供权威 State；狼人杀角色
模型温度为 0.3，其他候选为 0.2。
旅程只通过完整的肯定继续指令顺序推进，疑问或否定不会翻章。多角色故事还须先以
“我选择……”确认本章约定；提出异议后须重新确认，才允许继续。狼人杀只识别明确行动分句，讨论旧票或否定技能
不会执行行动。

`eino_catalog_test.go` 编译 Resource 和 Workspace 的实际配置，执行完整原生节点链，
并验证非法行动、私密信息投影、证据不足、错误答案和通关后的状态。
这些离线测试使用本地模型与 Memory fixture，不替代真实 Provider 或设备语音验收。
`eino-werewolf-game.push-to-talk-roundtrip` 通过语音开局，再以文本推进天亮，验证 NPC
回复的语音输出、单音频流与完整结束边界；已配置角色的标签由 VoiceAdapter 从可见文本移除。
狼人杀的独立角色节点使用 `max_tokens: 256`，其他剧本 LLM 节点使用 2048；延迟对照的直接回答上限为 128，
Planner 额外使用上限为 64 的计划节点，两个配置分别验证。

先复制 provider credential 模板。`.env` 只能保存 provider credential，不能保存
runtime 地址、resource ID、model/voice ID 或 E2E identity；真实密钥不得提交。

```sh
cp tests/gizclaw-e2e/.env.example tests/gizclaw-e2e/.env
bash tests/gizclaw-e2e/run_tests.sh
```

C SDK 可以独立验收，运行 C/cgo 的 RPC、遥测、聊天、媒体、社交测试，以及与主入口相同的 C Giztest 场景；默认并发为 8：

```sh
bash tests/gizclaw-e2e/run_c_tests.sh
```

该入口启动独立的 TiKV Docker 栈并在结束时清理。它不运行其他语言 SDK、Go Admin/OpenAI、Terraform 或音频并发压测。默认将报告和脱敏日志保存到 ignored `.testbench/c-e2e-*`，可用 `GIZCLAW_E2E_C_EVIDENCE_DIR` 指定空目录。`resources/` 每 5 秒采集宿主 CPU、内存和磁盘 I/O、Docker API 延迟、容器状态及 VM `/proc` 数据，每 10 秒记录容器 cgroup CPU 限流、内存事件和 I/O 计数；另记录 PostgreSQL 等待事件和 I/O 时间。采样期间不改变 CPU、内存配额、fsync 或事务提交设置；仅开启夹具数据库的 I/O 计时。

排查已有栈时，使用 `--reuse-env <docker.env>`；该文件来自 `setup/docker-compose-up.sh`，复用模式保留由调用方管理的栈。`--giztest-only` 只重跑 C Giztest。两个 C bridge 都通过强制重建避免外部 C include 被 Go cache 复用；`--giztest-only` 只重建其使用的 bridge。`GIZCLAW_E2E_C_PARALLEL` 可覆盖场景并发数。不支持的场景明确报告 skipped，不计为通过。

Firmware OTA 变更可以只启动所需的 live stack，并执行相关 Admin/RPC/CLI/C SDK
覆盖，不运行无关的 provider-backed suites：

```bash
bash tests/gizclaw-e2e/run_firmware_tests.sh
```

Workspace 列表筛选的共享场景是 `server.workspace.list.giztest.yaml`。它创建两个真实 SFU 群 Workspace 和四个普通 Workspace，用 36 个步骤覆盖 `system` 省略／false／true、prefix 交集、空结果、跨页筛选、limit 变化、条件切换及失效游标，并验证通用删除拒绝系统项；最后执行三步清理。普通项包含与 SFU 同前缀的名称，系统项排在普通项之前，防止按名称推断分类或在分页后过滤。每个步骤和清理都必须通过，skipped 不计为通过。

```sh
go test ./cmd/internal/server -run '^TestWorkspaceListGiztestGo$' -count=1
bash tests/integration/sdk/run_workspace_list_tests.sh
```

第一条随普通 Go 测试执行；第二条在临时 Server、Edge、SQLite 和真实 WebRTC 上执行 Go、JavaScript、C 与原生 Flutter 四个 runner，CI 的 Native SDK Integration 同样运行它。C SDK smoke test 另用 nanopb 构造三态请求，通过 `gzc_rpc_request_start` / `gzc_rpc_request_result` 检查实际请求 envelope 内的 selector presence、cursor、limit、prefix，以及空终页和 Profile identity 的响应解码。上述测试不启动 Agent、外部模型或 SFU 媒体连接，不替代 LiveKit 媒体和 H106 硬件验收。

固件 metadata 的共享场景是 `server.firmware.metadata.get.giztest.yaml`。
它覆盖对象、字符串、数组、数字、布尔值和显式 `null`，大整数精度、缺失或非法 key、
平面 key 匹配、重连后的绑定，以及原有 stable channel。每次执行包含 16 个步骤和一次
Peer 删除清理；任何步骤或原生 runner 失败都使测试失败。

以下两个入口使用临时 Server、真实 WebRTC 和 Admin API，均不需要 provider 凭据：

```sh
go test ./cmd/internal/server -run '^TestFirmwareMetadataGiztest$' -count=1
bash tests/gizclaw-e2e/run_firmware_metadata_tests.sh
```

第一条随普通 Go 测试运行；第二条构建并执行 Go、JavaScript、C 和 Flutter 四个
原生 runner，使用同一份场景与 Firmware fixture。完整 Docker firmware 套件也执行该场景。

托管删除变更使用固定的 production vertical-slice 入口。该入口校验统一的 credential
file，启动隔离的 Docker stack，并在独立的 Peer RPC 删除测试包中覆盖 Workspace、
Friend Group 和 Peer。测试会验证使用中资源被终止，以及 Peer tombstone 在 Server 重启后
仍然生效；成功或失败后都会清理 project，且不运行无关的 provider-backed 场景：

```bash
bash tests/gizclaw-e2e/run_pending_deletion_tests.sh
```

完整 gate 会安装锁定的 Node workspace、初始化 nanopb submodule、构建 E2E CLI、
启动 Compose、等待 Server 与 Edge，然后依次运行 JS、C/cgo、Go Admin/OpenAI、CLI、
Terraform provider 和 Giztest 套件，最后执行一次有界清理。总 deadline 默认 90 分钟；
各 phase 默认 15 分钟，Docker setup 和 CLI 为 30 分钟，live chat 为 45 分钟，
cleanup 为 5 分钟。可通过以下正整数秒变量覆盖：

- `GIZCLAW_E2E_FULL_DEADLINE_SECONDS`
- `GIZCLAW_E2E_PHASE_DEADLINE_SECONDS`
- `GIZCLAW_E2E_PREFLIGHT_DEADLINE_SECONDS`
- `GIZCLAW_E2E_DOCKER_SETUP_DEADLINE_SECONDS`
- `GIZCLAW_E2E_DOCKER_CLEANUP_DEADLINE_SECONDS`
- `GIZCLAW_E2E_CHAT_DEADLINE_SECONDS`
- `GIZCLAW_E2E_CLI_DEADLINE_SECONDS`

C/cgo preflight 会强制重新编译两个直接 include 仓库 C SDK 的 bridge，避免 Go 的 cgo cache 复用包目录外已修改的 C 源文件。

设置 `GIZCLAW_E2E_CONTINUE_ON_FAILURE=1` 可在诊断时继续执行后续 SDK 与 multi-server 阶段，最后汇总所有失败并返回非零状态。默认仍在首个失败处停止；preflight、环境启动与清理失败始终停止。

标准 runner 不执行 `sfu.*` 跨服务器文档；这些文档由 `run_multi_server_tests.sh` 配置双 Server 环境并验收。`failure-cleanup.giztest.yaml` 是故意失败的夹具，只在专门的失败清理阶段运行，不混入 JavaScript、Flutter、C 或标准 Go 的成功场景批次。

`giztest/quota/` 场景由 `setup/run-quota.sh` 提供专用 token 与 provider 夹具；标准 SDK 批次不加载这些文档。

标准 JavaScript 批次通过 `setup/run_js_giztest.py` 为每份文档启动独立 Node 进程，最多四个进程并行，避免不同场景共用原生 WebRTC 生命周期。每个进程有 600 秒外部期限；超时、进程异常和场景失败均保留在合并报告中。

JavaScript runner 使用 `protoc` 从仓库 RPC Schema 生成临时描述符，将场景的 Protobuf JSON 请求转换为 SDK 对象，并将响应转回 Protobuf JSON 后执行断言。枚举、oneof、默认字段和 64 位整数均遵循同一 Schema；未知字段和非法枚举不会被忽略。`npm run giztest` 和 `npm run test:giztest-unit` 自动准备描述符。

Flutter Giztest 的 SSE evidence 保留事件名与资源路径，断言失败时也可定位发生变化的投影；不记录资源 payload。

标准 catalog 还包含 `initiative-agent`、`initiative-peer` 和 `initiative-default` 三个确定性开场 Workflow，供 `eino.initiative.giztest.yaml` 验证统一 History 和 Workspace 覆盖规则；专用 Go Giztest 另检查旧 `starts` 字段的忽略行为。

### AST 与 MiniMax 的 capture 发布回归

标准 Docker Giztest 批次包含 `volc-ast-translate-minimax.*` 场景，并使用 Profile 中的真实 MiniMax system Voice。PTT 场景使用按 20 ms 上传的多句录音：首响探针从输入 EOS 开始计时，检查提前合成后的 500 ms 回归预算；完整轮次检查默认 PTT、单条回复、文本／音频 EOS 和恰好一条用户 History、一条助手 History。这个预算用于已提供充分合成窗口的测试录音，不是任意短句或公网设备的延迟保证。

Go Giztest 的 `pre_release_response_count` 记录当前 PTT 输入开始后、首次输入 EOS 前新出现的助手 response ID，排除输入前已经存在的回复。它独立于旧回复过滤，因此正式场景可以断言为零，防止提前播放被客户端过滤掩盖。该计数随新的 PTT 输入轮次重置，不增加 wire 字段。

`terminal_label: transcript` 的 `wait_for_history` 等待当前输入的持久化回执，即使尚未完成的 assistant 回复已经开始。以 assistant 为结束边界且有回复的操作仍要求对应 Agent History 回执。History 等待上限保持为 10 秒。

Realtime 场景要求长录音完成前已有可听输出，并继续等待最后一句的完整文本／音频 EOS 和持久化确认。三个场景由 `run_tests.sh` 的标准文档发现纳入全量批次；原有 AST 打断、连续轮次、其他语言和并发场景继续运行。

### 手动环境

标准 Docker 环境包含单节点 LiveKit，并为每次启动生成临时 SFU 凭据，供群组 RPC、事件流和社交测试使用。LiveKit 只在 Compose 网络中提供服务，不发布主机端口；清理环境时一起删除。

只启动或停止环境：

```sh
bash tests/gizclaw-e2e/setup/docker-compose-up.sh
bash tests/gizclaw-e2e/setup/docker-compose-down.sh
```

setup 自动选择随机可用的 Edge/Admin host ports。每个 Edge host port 必须同时可用于 TCP
和 UDP，并把两种协议都映射到 container `9821`；不再存在独立的 gateway endpoint 或 UDP
port。Firmware 或 LAN client 需要显式提供可达地址：

```sh
GIZCLAW_E2E_EDGE_HOST=192.168.1.20 \
  bash tests/gizclaw-e2e/setup/docker-compose-up.sh
```

生成状态位于 `tests/gizclaw-e2e/testdata/docker/<project>/`，最新环境入口是
`tests/gizclaw-e2e/testdata/docker/current.env`：

```sh
set -a
source tests/gizclaw-e2e/testdata/docker/current.env
set +a
```

其中 `GIZCLAW_E2E_EDGE_ENDPOINT` 同时是面向 client 的 HTTP/signaling 与 WebRTC ICE
endpoint，
`GIZCLAW_E2E_SERVER_ENDPOINT` 面向 host Admin，`GIZCLAW_TEST_ENDPOINT` 固定指向 Edge，其他变量提供 CLI config home、
identity home 和 Compose project。需要重置标准资源时使用：

```sh
bash tests/gizclaw-e2e/setup/reset-data.sh reset --context remote-admin
```

`init` 只 apply、`clear` 只删除已知 fixture、`reset` 先 clear 再 init。脚本只从
`.env` 展开 credential placeholders；provider credential 缺失时必须 fail fast。
Workspace history 是运行时数据，不能由 reset 脚本直接 seed。

Server apply 可能静默忽略 Schema 未声明的字段，因此 reset 成功不能证明 fixture 与 Schema 一致。
`go test ./cmd/internal/commands/admin -run '^TestAdminValidateE2EResourceFixtures$'`
对 `testdata/resources/` 下每个 fixture（包括 `mhs/` 与 `safety-fence/` 专用清单）离线执行
`admin validate`，`${...}` placeholder 使用占位值。

### Suite ownership

- `go/admin` 使用 generated Admin HTTP client 验证 typed contract。 History 分页场景等待每轮 echo 的 Agent 输出，跨三页验证三轮共六条 Gear 输入／Agent 输出记录，包括 replay 可用性、纯文本无音频、稳定 ID 与详情查询。
- `go/delete` 保留需要 Admin 观察、重启与 tombstone 的删除测试。
- `go/edge` 保留 TURN relay、sibling-close、故障恢复和网络诊断。
- `go/openai` 保留 OpenAI 兼容 API 的 typed SDK 测试。
- `giztest/*.giztest.yaml` 验证 Peer RPC、conversation、social 和 Workflow 行为。
- `cmd` 通过 `os/exec` 运行 `testdata/bin/gizclaw`，不能用 `go run` 或 typed client 绕过 CLI。 根 help 校验完整的产品命令清单。`history-migrate` 与 `kv-migrate` 分别由已有的 `cmd/internal/commands/historymigrate/command_test.go` 与 `cmd/internal/commands/kvmigrate/command_test.go` 拥有验证；其他命令组沿用各自的 E2E story owner。
- `js/admin` 验证 WebRTC Admin fetch；`js/rpc` 验证 peer 与 server-initiated RPC。
- `js/giztest`、`flutter/giztest` 与 `cgo/giztest` 用各自语言的 SDK 执行同一批 giztest 场景，见下一节。

### Giztest runner

同一批 `giztest/*.giztest.yaml` 场景由四个 runner 执行，每个 runner 使用自己语言的
SDK，因此一份场景同时验证 contract 与全部 SDK：

| Runner | 入口 | 设备端 | 控制端 |
| --- | --- | --- | --- |
| Go | `gizclaw test run` | `sdk/go/gizcli` | runner 内置 HTTP |
| JavaScript | `npm run giztest -- run`（`tests/clients/js/giztest/index.ts`） | `@gizclaw/gizclaw` | `@gizclaw/gizclaw-control` |
| Flutter | 构建后的 `giztest` 桌面二进制（`tests/clients/flutter/giztest`） | `gizclaw` | `gizclaw_control` |
| C | 构建后的 `giztest-c` 二进制（`tests/clients/cgo/giztest`） | 经 cgo 调用 `sdk/c/gizclaw` | `sdk/c/gizclaw_control` |

四者都支持 `validate -f <路径>` 与 `run <路径> --parallel N`，并写出相同结构的 report JSON。
Go CLI 用 `--report <文件>` 保存汇总 JSON，用 `--output <目录>` 将一个 Giztest 文件渲染为独立 HTML 流程记录。
录制中的事件、音频 chunk 到达和连接关闭共用 `report.started_at` 时间原点。HTML 按该时间线
调度排队音频、静默和打断；普通 EOS 不清空待播音频。回放控件及旧记录的限制见 [CLI 使用说明](/zh/using/cli)。
转发回归同时覆盖输入／捕获绑定、声明的 relay 客户端对和相同内容的独立输入；运行 `node --test cmd/internal/commands/giztest/replay_html_test.mjs`。
其他三个 SDK runner 用 `--output <报告文件>` 保存 JSON，暂不提供回放目录。JavaScript 与 Flutter runner 只实现 `rpc`、`client_rpc`、
`http`、`output` 与 `reconnect` 五种 step，遇到其他 step 或 `audio`/`binary` 变量时把该文档记为
skipped 并在 stderr 说明，绝不静默通过。C runner 实现 `rpc`、`client_rpc`、`http` 与 `reconnect`，
对不支持的文档同样记为 skipped 并指出具体 step 与 operation。三者都直接指向整个场景
目录；文档本身有问题（而不只是不被支持）时仍然是错误，绝不降级为 skipped。

Go 与 C runner 共用 `pkgs/giztest`，由它拥有文档 schema、变量、capture 与 expect、
任务 runner 和 report。两者各自提供 `giztest.Driver` 及其任务级 `giztest.Session`，
`barrier`、`output`、`review` 仍由 runner 自身执行。
`api/giztest/giztest.schema.json` 是所有 runner 共同校验的跨语言文档契约。

调度格式和报告字段见 [启动偏移与 think time](/zh/using/cli#启动偏移与-think-time)。
Go/C 共享基于 seed 的启动 jitter、stagger 与步骤 think time；JavaScript/Flutter 校验并
接受这些顶层字段，但忽略调度并写入 `timing_mode: ignored`。因此 SDK contract 验证
不能替代 Go/C 的负载调度测量。已有并发基准保留显式零延迟，realistic concurrency-16
场景默认带 jitter；CLI 显式零覆盖用于同文档 lockstep 对照。

Flutter runner 是桌面二进制而不是纯 Dart CLI，因为设备端需要 `flutter_webrtc` 的
platform implementation。`run_tests.sh` 在 macOS 与 Linux 上构建并运行它，其他 host 跳过。
macOS runner 作为后台应用启动，保留 Flutter engine 和原生 WebRTC plugin，但不显示窗口、Dock 图标或抢占前台焦点。 原生 factory 为并行后台 Peer 选择平台 CoreAudio 后端；SDK 仍协商正常的 sendrecv 音频和必需的 packet/event 通道。该 harness 验证 Peer 协议与连接生命周期；声学处理由应用或设备音频专项验收。

所有 runner 都把 `rpc` step 的响应投影为使用 proto 字段名的 proto3 JSON：`int64` /
`uint64` 字段输出为字符串，处于默认值的 implicit-presence 字段（标量、枚举、repeated 与
map）也会出现（`has_next: false`、`items: []`）。Go 使用 `protojson` 的
`EmitUnpopulated`，JavaScript runner 使用 `alwaysEmitImplicit`；Dart protobuf 运行时不记录
proto3 `optional`，Flutter runner 依据生成的 `payloadFieldIsProto3Optional` 表补齐同样的字段。
唯一剩余差异是未设置的 message、oneof 与 proto3 `optional` 字段：Go 输出 `null`，
JavaScript 与 Flutter 省略该字段。

### Giztest 场景

`doubao-realtime-conversation.realtime-recording-history.giztest.yaml` 在临时设备上开启只读访问，
复用实时连接连续说两句，并检查两条用户 History 的文字、独立 ID 与 `audio_available`。
同一场景通过公钥认证的 HTTP 下载验证两份 Ogg 都返回 200，再通过 RPC 下载并重新转写，
确认每份录音只包含对应句子的暗号。它使用标准 Docker 环境的真实 Realtime、TTS 和 ASR
Provider，结束时清理 Workspace 与 Peer：

```sh
gizclaw test run tests/gizclaw-e2e/giztest/doubao-realtime-conversation.realtime-recording-history.giztest.yaml \
  --parallel 1 --report realtime-recording-history.json
```

文字输入的 `peer_stream` 使用 `mode: text`。`text_done: true` 发送纯控制 BOS 与包含全文的 TEXT_DONE 两条事件；不设置时保留 BOS、TEXT_DELTA、空 TEXT_DONE 三条事件。`timestamp: zero` 是默认值，`timestamp: unix_ms` 给同轮两个事件使用当前 Unix 毫秒值。`label` 可为文字或音频输入指定相同的 route label，默认 `user`。

`TestDeviceTextInputGiztest` 读取 `tests/gizclaw-e2e/testdata/text-input/` 中的 Giztest 文档，执行 Go runner 的真实 `peer_stream` operation、RealtimeStream 和三个 driver 的 Transformer。Doubao SDK 通过内存 HTTP/WebSocket 连接到本地 provider fixture；Eino 使用本地 typed Graph，Eino 使用本地 Generator，外挂 TTS 输出可解码的非静音 Opus。此测试不需要凭据或本地端口，验证零/Unix 毫秒时间戳、PTT/Realtime、直接文字及语音后文字；它不替代真实 Server/WebRTC 或产品 Graph 的验收。

`TestDeviceTextSequences` 对五种配置增加连续两轮、同连接文字打断、文字→语音→文字、
空白后恢复、4002 字节中文和 UTF-8/emoji；Eino 另测 `开始` 与有前序轮次的
`继续上次的内容`，Realtime 另测客户端静默后文字。Provider 回显完整输入，使本地测试可
精确检查轮次内容与重复回复；本地 Graph 不代替产品 Graph 的状态恢复验收。

Go runner 的 `overlap_input: true` 在 `mode: text` 时要求 `input` 为两条非空文字组成的数组。
第一轮可听音频到达、音频 EOS 尚未到达时，在同一连接发送第二轮 BOS 和文字；两轮都
必须结束，第二轮必须有文字和音频，旧轮内容不得与新轮交错。它不使用 `interrupt_after`
的关闭重开连接行为。该扩展由 Go runner 执行。

新订阅可能收到上一轮播报的尾部。文字输入 EOS 提交前收到的旧回复按 StreamID 排除，
其后到达的同 ID 尾包也不作为本轮回复；真正的本轮回复仍须满足重叠及结束条件。实现与
确定性回归见 [重叠输入](https://github.com/GizClaw/gizclaw/blob/main/cmd/internal/commands/giztest/peer_stream_overlap.go)
及同目录测试。

空白文字可显式设置 `require_text: false`、`require_audio: false` 和正数 `idle_timeout`，
观察无回复窗口；有效 assistant 文字、音频或 terminal error 均失败，窗口结束后才进入下一轮。
这只适用于空白文字的 terminal completion，普通输入仍必须要求至少一种回复模态。
Live 场景保留原有凭据开关；普通本地测试不会执行 live 场景。

```sh
go test ./cmd/internal/commands/giztest -run '^TestDeviceText' -count=1
go test -race ./pkgs/genx/transformers/doubaorealtime -count=1
```

同目录 `live/` 下的独立文档使用标准 E2E Workflow catalog，创建 Workspace，在首次文字回复、语音回复和后续文字回复中都检查文本、完整终态及非静音音频，然后清理资源。先按上面的 Docker E2E 步骤启动带凭据的环境，并设置其 `GIZCLAW_TEST_ENDPOINT`、`GIZCLAW_TEST_REGISTRATION_TOKEN`；以下入口默认跳过，显式选择后缺少环境变量或任一场景失败都会失败：

```sh
GIZCLAW_TEXT_INPUT_LIVE=1 go test ./cmd/internal/commands/giztest \
  -run '^TestDeviceTextInputLive$' -count=1 -timeout=20m
```

也可以直接用 `gizclaw test run tests/gizclaw-e2e/testdata/text-input/live --parallel 1` 执行。两种 Eino Graph 使用 E2E catalog 中的 Graph，不代表 H106 的所有小剧场或大冒险产品配置都已验收。

AST 连续轮次回归由 `volc-ast-translate.push-to-talk-consecutive-turns.giztest.yaml`
和 `volc-ast-translate.realtime-consecutive-turns.giztest.yaml` 覆盖。每个场景只合成一次
中文音频，在同一个 Workspace 中连续进行三轮中文到法语翻译；每轮保留 30 秒
`idle_timeout`，要求非空文本、音频以及同一回复的完整 EOS。
The standard discovery rules in `run_tests.sh` execute both files; CI's
`Native Build` job validates their documents with `test validate`.
真实火山调用需要标准 Docker fixture 和凭据；无需凭据的授权阻塞、AST 异常关闭及
CLI 完成判定回归由普通 `go test` 执行。通过 `GIZCLAW_TEST_ENDPOINT` 分别选择
Server 直连或 Edge 入口；一次直连通过不能代表 Edge 路径已验证。

每个 Giztest 文件是独立 user story：文件自行创建临时 Peer、Workspace、invite、group
等可变资源，并在 `finally` 中清理。设备身份按任务随机生成；测试之间不共享固定 device
key 或输出。`clients` 可声明同一任务内同时在线的多个设备。

`repeat` 只决定一个文件展开多少个任务；全局并行度只能由 CLI `--parallel` 决定。
文件名以 `benchmark.` 开头的场景用于重复、barrier、并发或延迟测量。Runner 递归读取目录，
固定 worker pool 对所有文件统一调度，并把每个任务和 cleanup 写入脱敏 JSON report：

```sh
gizclaw test validate -f tests/gizclaw-e2e/giztest
gizclaw test run tests/gizclaw-e2e/giztest --parallel 10 \
  --report tests/gizclaw-e2e/testdata/giztest-report.json
```

`server.runtime_profile.tags.giztest.yaml` 通过真实 WebRTC RPC 校验 Workflow 的无 tag、单 tag、多个普通 tag 取交集、无匹配、不同年龄 tag 不做 OR、非法 tag、list 分页与 cursor selector、get 投影以及按 alias 创建 Workspace；`server.device.runtime_profile.get.giztest.yaml` 校验相同 tag 的 Public HTTP 过滤。本地 `go test ./cmd/internal/server -run '^TestRuntimeProfileAndWorkspaceToolkitGiztest$' -count=1` 运行前者，并在 Admin 更新 Profile 后运行 `testdata/runtime-profile/updated.giztest.yaml`，验证新 SQLite 快照经 RPC 可见；Public HTTP 场景由标准 Giztest 环境执行。

设备控制与 Contact 的 Public HTTP 契约由 `server.device.*` 与 `server.contacts.*` 场景覆盖，好友与群组由 `server.friends.http` 与 `server.friend_groups.http` 覆盖（两个设备各自持有 API Key，验证长有效期邀请码、重复加好友、非群主解散、群主退群与成员退群）。普通 `go test` 另有 `pkgs/gizclaw/integration_peer_http_social_test.go`：在进程内启动带 SFU endpoint 的 Server，设备经真实 WebRTC 连接完成 `server.register` 与 `server.api_key.create`，再用生成的 Go `peerhttp` client 调用好友与群组 route，并在设备断开后借另一台设备的连接、以离线设备的 API Key 管理它。
`http` step 以当前 client 的 `access_point` 为 origin 发送一次 Public HTTP 请求（`method`、`path`、
`headers`、JSON `body`、可选 `status`），响应 JSON 作为该 step 的值参与 `expect`、`capture` 与
`save_as`；未声明 `status` 时 4xx/5xx 视为断言失败。API Key 由 `server.api_key.create` step
`capture: {api_key: /api_key}` 得到，并以 `Authorization: "Bearer ${api_key}"` header 传入。

`http.query` 为字符串、数值、布尔值提供查询参数；完整变量引用保留类型，例如
`query: {timestamp: "${checkpoint}"}`，用于传回 SSE 的数值时间戳。
`http.response_format: sse` 将有限响应投影为 `{events: [{event, data}], last_event, raw}`，
JSON data 自动解码，普通文本保留字符串。只有以空行结束且带 data 的事件会进入 events；
没有完整终止帧的响应不能通过 done 断言。解析上限为 4 MiB 和 16384 个事件。
Go/C、JS、Flutter 使用 `api/giztest/testdata/http_sse_vectors.json` 校验一致性。

`server.peer.sync.giztest.yaml` 覆盖初次 reset、检查点续接、无变化、owner 隔离、
新增/多次更新后的最终值、删除、设备重连、过期检查点，以及非法时间戳与缺失/失效/撤销 Key。
`go test ./cmd/internal/server -run '^TestPeerSyncGiztest$' -count=1` 使用临时状态启动真实
Server 和 Edge，设备经 Gateway/WebRTC 建连，SSE 请求通过 Edge 转发到 authoritative Server。
报告要求 23 个步骤与 2 个清理步骤全部通过，普通 Go CI 同样执行。

JavaScript 和原生 Flutter 复用相同场景：构建 Flutter runner 后设置
`GIZCLAW_SYNC_FLUTTER_RUNNER` 为其可执行文件路径，运行
`go test -tags=gizclaw_sdk_e2e ./cmd/internal/server -run '^TestPeerSyncSDKGiztests$' -count=1`。
缺少 runner 或实际执行失败会报错，不会降级为解析通过。C 控制 SDK 当前不支持 `/sync`，
因此该场景在 C runner 中明确标为不支持；有限 SSE decoder 的 Go/C 共享部分仍有单元覆盖。

`client_rpc` step 使用 `client.mhs.v0.read/write`、`client.tool.v0.invoke/list` 或 `client.rpc.methods.list`。invoke step 的 `tool` 选择预定义 `ClientTool` payload。runner 在设备连接时安装脚本中的 provider 响应；`response: {error_code: 3}` 返回指定的 canonical 错误。未安装的工具应答 `UNIMPLEMENTED`，`expect_calls` 用于证明后续 HTTP 调用是否到达 provider；Server 侧验证失败的场景应断言零次调用。


`reconnect` step 断开该 client 的 Peer 连接，并用同一身份拨一条新的，用来复现设备重启或
换网后重新接入 Server 的时序——Server 正是以「同一 owner 出现替换连接」判定这类过渡结束，
在此之前控制 route 一直答 `409 DEVICE_OFFLINE`。可选的 `await_ms` 限制重拨等待时间，
上界 60000。该 step 在新连接上完成一次 RPC 往返后才结束，因为经 Edge 接入时拨号返回早于
Edge 的 tunnel session 到达 Server。脚本给定的 provider 会重新安装到新连接上，且沿用原有的调用计数，
因此 `expect_calls` 断言的是两条连接上的总次数。一个场景为每个方法只安装一份
`response`，所以断开前后设备上报的值相同；`reconnect` 之后要断言的是控制 route 从
`409` 恢复为可应答，而不是同一方法返回了不同的值。

Giztest 不执行 Admin Apply。标准 Docker setup 先一次性 apply 全部 fixture（包括专用
RuntimeProfile 和 run-scoped registration token），随后 JavaScript、C/cgo、Go、CLI 和
Giztest 共用该环境。远端目标可预先 provision 资源，再只提供
`GIZCLAW_TEST_ENDPOINT` 与 `GIZCLAW_TEST_REGISTRATION_TOKEN`。

### Eino 首响验证

在没有 tracked 改动的 worktree 中运行 provider-backed Eino 发布 gate：

```sh
bash tests/gizclaw-e2e/run_eino_first_response_tests.sh
```

首响、并发和延迟测试使用的 `eino-concurrency-assistant`、`eino-latency-comparison`、`eino-planner-latency-comparison` 与 `eino-voice-assistant` 测试 Workflow 均显式配置 `spec.toolkit: {tool_ids: []}`，与省略该策略一样不向模型提供工具，显式写出以固定隔离意图。设备过程测试通过 `client.tool.v0.invoke` 和 `client.tool.v0.list` 验证预定义工具；产品自定义设备工具不属于 v0。首响入口的 text、Push-to-Talk、Realtime 与两个 roundtrip 文档都通过同一 Workflow 策略隔离工具。

Runner 只构建一个 CLI revision，启动一套隔离的 Server/Edge stack，然后把同样的十任务
text-only、configured-ASR Push-to-Talk 与 Realtime 文档分别以 `--parallel 1` 和
`--parallel 8` 经过 Server 与 Edge。带语音场景从 input 完成时开始计时：700 ms 内出现
非空 transcript 是 ASR transport qualification；随后仍继续执行独立归属的端到端发布
gate，要求 2 秒内出现 assistant text、3 秒内出现 assistant audio。transcript qualification
通过不能把红色的端到端结果判成通过。独立的 Push-to-Talk 与 Realtime terminal roundtrip
再验证 text/audio EOS，每个场景的三个 cleanup step 也必须全部通过。原子写入的
`testdata/eino-first-response/manifest.json` 记录 Git revision、dirty state、fixture hash、
脱敏 report hash、任务与 cleanup 数量以及观测到的最大 transcript/text/audio 时间，不记录 endpoint 或
credential value。Dirty 状态下的探索性运行必须显式设置 `GIZCLAW_E2E_ALLOW_DIRTY=1`，
不能作为发布证据。

矩阵验证的是 stack 实际 apply 的精确 RuntimeProfile resource。失败 sample 不能用后续 warm pass
替换；chat Model、上游 revision、tenant、endpoint、ASR Model 或 Voice 任一改变都会让之前的
receipt 失效。GizClaw 不通过添加重试或自动 Provider fallback 让该 gate 通过。

音频和 binary 只作为带 `media_type`、`codec`、`max_bytes` 的内存变量传递；`save_as`
只赋值变量，不写文件。`audio`/`binary` 输入变量声明 `env` 时，环境变量必须是标准 base64
编码的字节，runner 解码后按 `max_bytes` 校验，供无 Provider 依赖的场景推送已提交的 fixture。`speech.cache: run` 仅允许用于带 `save_as` 的语音合成步骤：同一次
CLI 运行按文档、步骤和展开后的请求缓存一份成功的只读输入 fixture，再为每个 repeat task
复制独立字节，避免把输入准备阶段的 TTS 容量误当成 Workflow 并发目标。

对于 `server.speech.transcribe`，Giztest 根据 typed audio variable 与 runner 的实际转换推导
上传 `content_type`：Ogg/Opus 解码成 16 kHz 单声道 PCM，格式匹配的 `pcm_s16le` 以相同
wire type 原样上传，其他音频格式在 RPC 打开前失败；文档不拥有这项 wire metadata。

`peer_stream` 的 `push-to-talk` 输入与设备使用同一条逻辑 StreamID：先发送纯控制
BOS，再发送音频 BOS，等待 SDK 的 `AUDIO_INPUT_READY` 后发送 Opus；释放时依次发送
音频 EOS 和纯控制 EOS。`pacing` 只用于音频包，不在控制边界之间加入延迟。
结果与 evidence 中的 `/response_count` 统计有内容且未被忽略或打断的 assistant
回复 StreamID 数量；单轮 PTT 可以断言为 1，即使服务器把多条回复混到一条下行音频。
Assistant terminal completion 在首个完整回复后继续收集 250 ms；`reply_observation`
可指定其它正 Go duration，PTT 回归用例使用 1 秒，以计入稍后到达的第二次回复。
它只证明观察窗口内收到的结果，不保证窗口外不会有输出。空输入、`first_response`、
`input_sent` 和 transcript completion 使用各自的完成边界。
音频输入同时报告 `/input_packets`、`/input_ms` 和 `/pushed_packets`。
单轮 realtime 输入在录音与 VAD 尾静音发完后，继续在同一路由按实时节奏上传静音，直到回复完成、打断或操作取消，避免长回复播放期间供应商因上行空闲而关闭会话。静音不增加 `/input_ms`，实际发送帧计入 `/pushed_packets`；`completion: input_sent` 在原有输入发送完成后停止。连续消息的 EOS 是最终交付边界；需要检查落库的场景仍应声明 `wait_for_history: true`。
控制 BOS 后默认按住 500 ms 才打开音频通道；`hold_before_audio` 可指定非负 Go duration，
用于其它设备门限。PTT 不在 wire 声明 `input_mode`，实际输入模式来自 Workspace 参数。
`eino-voice-assistant.push-to-talk-long-input.giztest.yaml` 使用至少 60 秒的多句输入，
去除尾静音后松手，要求只生成一次回复并完成同一回复的文本、音频 EOS。
`eino-voice-assistant.push-to-talk-short-history.giztest.yaml` 验证短句最终转写晚于输入
结束时，仍只持久化一条用户记录；该条必须有非空文字，并成功下载实际录音，
不以 `replay_available` 代替音频资产验证。

`peer_stream.terminal_label` 默认等待同一个 `assistant` response 的文本和音频 EOS，
并要求该 response 实际产出所需模态的非空内容。没有观察到 BOS 或内容的迟到 EOS
不参与完成判定，不同 StreamID 的文本和音频 EOS 不能拼成一次成功；
以已持久化用户 transcript 为终止边界的场景显式设为 `transcript`。

`peer_stream.interrupt_after` 从首个非空 assistant 文本或首个有声音频开始计时，
以先到者为准，且只启动一次。音频 BOS、空 payload 和开头静音不启动计时器；
到期后 runner 关闭旧 PeerStream、发送打断输入，并按原有 terminal 断言等待结果。
即使 provider 只输出音频、不输出文字，声明了打断的步骤也会实际发送打断。

`peer_stream.overlap_input: true` 在同一 PeerStream 重复发送声明的音频输入。
支持 `push-to-talk` 和 `realtime`：第一轮输入发送完成（realtime 包括 VAD 尾部静音）且
收到第一轮 assistant 有声音频后开始第二轮，不关闭流、不发送显式打断请求。第一轮音频已结束
则失败；成功要求第二轮首个音频包发送成功的时间早于第一轮音频 EOS 的接收时间，并且两轮
各自的文本和音频 route 都结束，第二轮实际产出文本与音频且没有错误。第一轮在第二轮输入
之后报告 `interrupted` 可以通过，结果记录 `first_response_interrupted`，不预设 Provider
必须打断还是继续输出。该模式接受 `mode`、`input`、`pacing` 和 PTT 的 `hold_before_audio`，总时限用步骤 `timeout`。
结果包含 `input_overlap`、`session_connection_reused`、`second_input_sent`、
`first_audio_ms`、`second_input_audio_ms`、`first_audio_eos_ms` 和第二轮 EOS 标记。
Doubao、Eino 的 `*-overlapping-input.giztest.yaml` 分别覆盖两种输入模式；
这些场景由 Go runner 执行，JavaScript 和 Flutter runner 按不支持的 `peer_stream` 跳过。
PTT 重叠场景显式设置 `hold_before_audio: 0ms`，在控制 BOS 后立即发送音频。
控制 BOS 会打断旧回复；默认的 500 ms 按住门限用于其它 PTT 场景，不能保证第二轮音频先于旧回复 EOS。

空的 assistant BOS 不建立回复归属；只有实际文本或音频内容才确定第一轮和第二轮回复。用例使用单句中文数数请求，减少录音内部停顿造成的额外 VAD 轮次。

`peer_stream.completion: first_response` 是面向部署探针的有界替代模式。
`require_text` 和 `require_audio` 选择必须等待的模态，二者都默认为 true；每个必需模态必须
声明对应的正数 Go duration `first_text_timeout` 或 `first_audio_timeout`，禁用的模态不声明
对应 deadline，并且至少保留一个必需模态。text 和 push-to-talk 在完整 turn 输入推送完成后开始计时；
realtime 从最后一包真实语音发送完成时开始计时，后续尾静音不延后起点，也不增加 deadline 的宽限。
realtime 在发送期间持续消费输出；所有必需模态的第一段 assistant 内容（文本为非空片段，音频为第一个有声帧）
均在对应 deadline 内到达后，runner 等待完整输入发送成功，再成功关闭该逻辑 stream，不等待任何 EOS。
计时起点之前到达的内容按零延迟记录。interrupt 的替换输入也在发送期间持续消费输出。缺少必需模态时分别以 `deadline=first_text_timeout` 或
`deadline=first_audio_timeout` 失败。该模式不能与 `interrupt_after`、`terminal_label` 或
`wait_for_history` 组合。

`wait_for_history: true` 在发送本轮输入前记录最近 20 条 History 的名称，按时间倒序查询，
随后只接受此前不存在的新记录。本轮实际收到 assistant 内容时，新记录还必须是 agent 类型；
旧轮记录或本轮用户转写不能充当回复已经落库的凭据。没有 assistant 内容的输入回合允许使用新的用户记录。
等待仍为 10 秒、每 100 毫秒读取一次 History，不重发输入、不重跑模型，也不替代文档自己的精确 History 断言。
证据包含 `history_name` 和 `history_baseline_count`。

音频 turn 只把本轮可接受的 assistant 输出计入首包和完成条件。runner 在 PTT
输入前启动读取，以首个输入 EOS 写入前的时刻识别先前回复；这些回复的后续包和
终止事件也不计入当前 turn，不能解除当前首包超时。同一个 task/client 的近期回复
ID 跨逻辑 stream 关闭重开保留，保留 session 时也覆盖已经排队的旧输出。
Realtime 同样排除已知的先前回复，但允许新的回复在输入仍然发送时到达；这种有效
的提前回复可以记录为零延迟。两轮及两种订阅方式的运行时回归见
`cmd/internal/commands/giztest/peer_stream_conversation_test.go`。

`interrupt_after` 中，本步骤已经接纳的回复即使在替换 PTT 输入后被排除后续 payload，
仍须更新中断统计并检查终止错误。`await_rearm` 使用更严格的规则：在归属过滤之前
检查所有 assistant 错误 EOS，包括已知先前回复的 ID。

`peer_stream.idle_timeout`（Go duration，可选）限制的是不活动时长而不是总时长：runner 在
turn 输入推送完成后启动计时器，每收到一个 chunk（不区分 label）就重置，`interrupt_after`
的替换 turn 推送后重新启动，终止 EOS 被接受后停止。流停滞时步骤以
`peer_stream idle timeout exceeded` 失败，而持续在流式输出的长回复会通过。步骤 `timeout`
与文档 `timeout` 仍是绝对上限；两类同时设置时先到者生效。`peer_stream` 证据始终包含
`events` 与 `last_event_ms`，设置了该字段时增加 `idle_timeout_ms`，失败时用 `deadline`
指明触发的上限（`idle_timeout`、`first_text_timeout`、`first_audio_timeout`、`timeout` 或
`cancelled`）。失败步骤会在 `error` 旁保留
操作返回的证据，报告因此能区分停滞与过长回复。`gizclaw test validate` 拒绝无法解析或非正的
`idle_timeout`。人工 `review` 文件必须单独用 `--parallel 1` 在终端运行。

持续 realtime route 的回归可以用 task-scoped `peer_stream.session` 保留同一条逻辑
`gizcli.PeerStream`。首个 `mode: realtime` 步骤同时设置 `session` 与
`keep_open: true`；后续同 client 的 realtime 步骤使用同一 `session` 和
`await_rearm: INPUT_ROUTE_RELOADED`。后者先消费旧 route 的精确 retryable user-audio
EOS，再发送 fresh BOS，之后才发送声明的音频输入。Go runner 也支持后续步骤只设置
同一 `session` 和 `keep_open: true`：立即发送新 BOS，在旧回复尚未完成时开始下一轮，
不等待 route reload。已消费、跨 client 或跨 task 的 session 不能用于 re-arm。

从等待重载到替换回复结束，任何 assistant EOS 的 error code 或 message 都使步骤失败，包括 `interrupted`；无错误 EOS 和精确的输入重载通知允许通过。

持久 session 不能与 `retry`、`interrupt_after` 或 `finally` 组合。re-arm 步骤成功消费后
默认关闭；同一步再次设置 `keep_open: true` 时则继续保留，供下一次 re-arm 消费。任务成功、
失败、timeout 或 cancellation 时，runner 在 RPC finalizer 之前关闭所有未消费 session。
报告只记录 `session_connection_reused`、
`reload_eos_observed`、`replacement_bos_sent` 和 `stream_id_changed` 等布尔证据，不记录
raw stream ID、音频 payload 或 transcript。

JavaScript Client 的对应 WebRTC 集成回归由
`tests/clients/js/streams/peer_conversation_lifecycle_e2e.test.ts` 的
`audio-reload` 模式执行。它在同一条 Event channel 上激活 SDK 的
`createContinuousAudioRouteRearm` owner；owner 自己安装和移除 Event subscription，Client
代码不负责把 EOS 分发给它。它先保持 realtime user-audio route 与 uplink track active，
reload 后消费 `INPUT_ROUTE_RELOADED` EOS、发送 fresh BOS，并把 replacement stream ID
通知 Client，再使用同一 microphone source、track、Event channel 和 PeerConnection
发送第二段音频并等待响应。该用例不能用测试代码直接补发 replacement BOS；否则只验证
Server 协议，不能证明 JavaScript Client 已实现恢复。
当 TTS 不属于当前验证目标时，可以通过 `GIZCLAW_E2E_INPUT_PCM_PATH` 选择
`tests/gizclaw-e2e/testdata/pcm/` 下已经解码的非空单声道 signed 16-bit `.pcm` fixture。
解析后的普通文件不得超过 16 MiB；`GIZCLAW_E2E_INPUT_PCM_SAMPLE_RATE` 默认为 16000，且必须
是能被 100 整除的正整数。该路径只跳过输入 fixture 的语音合成，不绕过 realtime WebRTC
route 或 reload 后的响应断言。

When `peer_stream` receives assistant audio, its result and redacted evidence
include `audio_pacing`. `packets` and `audio_ms` count only real original Opus;
`playout_ms` includes every delivered audio interval, including concealed PCM.
Original-packet interval, drift and surplus fields keep that original-only
meaning. Playback fields use the delivered audio trace, so concealment contributes
to the simulated playback buffer without becoming a received encoded packet.

The stream reader records monotonic arrival times before audibility checks,
assertions, recording or PortAudio playback. `target_span_ms` excludes the final
original packet; `drift_ms = receive_span_ms - target_span_ms` and
`buffer_surplus_ms = -drift_ms`. Interval percentiles use nearest-rank. All
`*_ms` fields use milliseconds. A single original packet has no interval metrics,
but delivered PCM can still provide playback metrics. No received or delivered
audio means no `audio_pacing` object.

The playback simulation buffers delivered audio before consuming it on its own
clock. Its prebuffer belongs to `peerAudioPrebuffer` in
[`peer_stream.go`](https://github.com/GizClaw/gizclaw/blob/main/cmd/internal/commands/giztest/peer_stream.go).
`minimum_buffer_ms` is the lowest buffer level; a negative value identifies an
interval that exceeded available audio. `underruns`, `underrun_ms` and
`max_underrun_ms` report the count, total duration and longest duration of those
simulated stalls. They describe simulated playback, not a physical device's
speaker output. A reply shorter than the prebuffer starts after all audio arrives
and supplies only `prebuffer_ms` among the playback fields. Original-packet pacing
and strict intact-audio assertions remain independent of recovered playback.
Giztest 文件使用普通 `expect` 数值约束断言这些路径，不增加另一套 pacing schema。
`eino-voice-assistant.push-to-talk-roundtrip.giztest.yaml` 与
`doubao-realtime-conversation.realtime-roundtrip.giztest.yaml` 都要求至少 101 包、20 ms Opus
frame、平均间隔 12 到 21 ms、P95 不超过 30 ms、最大间隔不超过 100 ms，并要求最终缓冲
盈余在 450 到 550 ms 之间，分别覆盖 push-to-talk 与 realtime 下发。这些区间允许 pacer
围绕 500 ms 目标有界恢复，但不要求网络上每包严格等于 20 ms。

这两个用例都只有一轮，此时下行 pacer 正在第一次建立目标缓冲。真正会回归的是后续轮次：
轮次之间的空闲墙上时间并不是客户端消费掉的音频，把它记到 pacer 头上会让之后每一轮都
超前于实时到达。`eino-voice-assistant.push-to-talk-multi-turn-pacing.giztest.yaml`
与 `eino-concurrency-assistant.push-to-talk-multi-turn-pacing.giztest.yaml` 对同一个
Workspace 连续跑三轮，每轮要求至少 200 包、`buffer_surplus_ms` 不超过 700 ms、没有欠载，
且 `minimum_buffer_ms` 为正。包数下限用于防止过短的回复在没有真正考验 pacing 断言的情况下
通过，因为 pacer 出问题时累积的超前量随回合长度增长。这两个用例分别覆盖 eino 与
eino driver——它们共用同一条级联 text 到 TTS 的下行路径。

`first_audio_ms` 记录的是第一个**有声帧**，而不是第一个音频包。runner 在 stream reader
上把每个 Opus 包按 16 kHz 单声道解码，解码后峰值达到约 -42 dBFS（采样绝对值 256）才算有声：
Provider TTS 输出在开口前带一段低电平引入（实测峰值不超过约 210），语音起音在 300 以上。
无法解码的载荷与非 Opus 音频按有声处理，与区分静音之前的计法一致。有声帧之前收到的静音按
Opus 时钟累加为 `leading_silence_ms`，其中解码后恰好为数字静音的部分另记为
`leading_digital_silence_ms`。它只记录接收端观察到的数字静音，不断言由谁产生：下行 mixer
为暂无缓冲音频的 track 填充的就是数字静音，Provider 也可能输出数字静音。两项按 stream
分别累计，只报告产生第一个有声帧的那条 stream，上一轮回复仍在下行缓冲中到达的尾部不会被
计入本轮。两项出现在 `peer_stream`（含 `listen`）的 result 与 evidence 中，这段时间不计入
首音。`first_response` 的首音 deadline 与 `overlap_input` 的第二轮起点使用同一口径。
`eino-concurrency-assistant.push-to-talk-leading-silence.giztest.yaml` 在同一个 Workspace
连续跑三轮，每轮要求 `leading_digital_silence_ms` 不超过 80 ms、`leading_silence_ms` 不超过 200 ms：
回复 track 若在 TTS 解码出音频之前就被创建，mixer 会先为它下发数字静音，pacer 又会以快于实时的
速度把这段静音送进设备缓冲，设备必须先播完它才能听到回复。80 ms 容纳服务端在语音前保留的
60 ms preroll（Provider 引入恰为数字静音时）和 track 比首次写入早打开一帧的 20 ms。Provider TTS
开口前 300 到 600 ms 的低电平引入由服务端裁到该 preroll，`leading_silence_ms` 的上限约束的就是这一点。

`workspace_relay` 在一个 task 内把两个已选中的 Workspace 接成一场有界对话：
tester Workflow 拥有测试意图、生成的用户行为、语义评判和最终裁决；Giztest 拥有传输、
封帧、`max_turns` 与固定字节/事件上限、归因、失败阶段和清理。转发是流式的——源端
响应尚未结束，第一个符合条件的文本 fragment 或按到达节奏的 Opus packet 就已带着
接收侧 stream ID 与 user 角色进入对侧 Workspace——终轮响应只捕获、不再转发。报告
保留每个 client 的轮次计数、`{min, max}` 时延/大小聚合和终端侧。`terminal_media` 可显式
把 text 转发与 Opus audio EOS 轮次边界分开；`idle_timeout` 按 active 轮次限制不活动时间，
由 active 侧进展重置，触发时记录 deadline、client、turn、最后事件和已观察媒体。audio relay
保留有界 assistant 文本用于断言和终轮 capture，但不重复转发文本。默认 report 不含内容；
本地 `--evidence full --report <path>` 才写入有界 relay 文本以及
`server.speech.transcribe` 步骤识别出的 transcript。完整 evidence 还可能包含 PeerStream
输入、音频字节及受支持 RPC 的资源证据，具体内容和独立记录行为见 [CLI 使用说明](/zh/using/cli)。
这些产物属于敏感记录。
`workspace-relay.eino-voice-assistant.two-rounds.giztest.yaml` 与
`workspace-relay.doubao-realtime-conversation.two-rounds.giztest.yaml` 使用固定算术请求，各跑
两轮交换、共四次 relay 输出。断言检查两侧计数、非空回复、音频交付和终端侧；每次输出以
音频 EOS 为完成边界，固定输入端通过现有 Voice adapter 产生音频。
`run_workspace_relay_tests.sh` 在独立 Docker 栈内运行两个用例，并验证
清理和默认报告不含内容。门禁不调用玩家模型，也不产生语义裁决或分数。

### Eino 音频输入对比

```sh
bash tests/gizclaw-e2e/run_audio_input_comparison_tests.sh
```

`eino-audio-input` 比较两条 [音频输入路径](/zh/developing/gizclaw/services/ai#eino-音频输入路径)，两边使用同一上游 `doubao-seed-2-1-lite-260915` 与 `multilingual-voice`，都使用 `asr`（`volc-bigasr-sauc`）。主 Profile 只配置 `realtime_asr_model`，验证 PTT 回退；`e2e-audio-asr` 只配置 `ptt_asr_model`，验证 realtime 回退。`e2e-giztest` 的 `audio-llm` 绑定 `doubao-lite-audio-chat`，原音进入 Eino，ASR 旁路产出 transcript；`e2e-audio-asr` 绑定文本输入 Model `doubao-lite-chat`，ASR 文本进入 Eino。Workflow 不拥有 ASR 选择，Workspace 只选择输入模式。脚本启动一套隔离 stack，对普通话、四川话、粤语、英语、日语和西班牙语样本运行 `benchmark.eino-audio-input-comparison`，比较同一录音的 transcript、回复和首响。`setup/audio_input_comparison.py` 保存报告、日志和转写／文本／音频时延到 `testdata/audio-input-comparison/`。每条路径在回复结束后继续收集 30 秒，以记录独立 ASR 的迟到结果；首字与首条转写时延仍按真实到达时间计量。Acceptance checks both input-path selections, nonempty transcripts and replies, text/audio delivery and EOS, and successful cleanup. The runner exit status and document/step results must pass for both paths. Transcripts and answers remain diagnostic evidence; language recognition accuracy and answer content are not acceptance criteria. `GIZCLAW_AUDIO_SAMPLES=mandarin,cantonese` selects samples; `setup/audio_input_comparison_test.py` verifies parsing and rejects incomplete execution without scoring model semantics.

`peer_stream` result 的 `/transcript` 是非 interim 的 `transcript` label 文本，`/reply` 是 `assistant` label 文本；`/text` 按到达顺序包含所有文本片段。`eino-audio-input.push-to-talk-transcript` 验证原音进入 Model，同时独立 ASR 产出 transcript 并写入 History。`eino-audio-input.path-selection` 通过 RPC 验证音频 Model 的 PTT 直接输入、realtime 的 ASR 文本输入，以及另一 Profile 绑定文本 Model 后的 PTT ASR 输入；Workspace 只切换输入模式。

### 广播场景：listen、parallel 与 input_sent

SFU Workspace 广播场景的回应出现在房间里的其他 client 上，而不是发送方自己。runner 为此提供
四个扩展，都遵循现有的 schema、校验、evidence 与 timeout 约定：

- `peer_stream.mode: listen` 是只收不发的操作：必须声明 Go duration `duration`
  （正数且不超过 5m），不推送任何输入，在该时长内记录 PeerStream 下发的全部 chunk。任何
  label 的 Opus blob 都算收到的音频（SFU 下行以远端 participant 作为 label）。result 暴露
  `audio_bytes`、`packets`、`events`、`streams`、`first_text_ms`、
  `first_transcript_ms`、`first_audio_ms`、`leading_silence_ms`、`leading_digital_silence_ms`、`last_event_ms`、
  `duration_ms`、`listened_ms`、有界的 `text`、`audio_pacing`，以及与现有 `peer_stream`
  相同编码的 `/audio`（Ogg/Opus，只在声明了 `/audio` capture 且收到音频时提供，受 output
  variable 的 `max_bytes` 约束），可以直接交给 `server.speech.transcribe`。收到零音频不是
  错误，文档用 `expect` 断言 `audio_bytes`。`first_text_ms`、`first_transcript_ms` 与
  `first_audio_ms` 使用同一时钟：从 listen 窗口开启起算的毫秒数，没有收到对应内容时为 0，
  因此 agent 主动开场（`conversation.initiative: CONVERSATION_PARAMETERS_INITIATIVE_AGENT`）
  的首字延迟也能与首音延迟一样被 gate。只有显式的 `transcript` label 计入 transcript，
  其余文本片段都计入 `first_text_ms`，与「任何 label 的 Opus blob 都算音频」一致。
  listen 可以与同一 client 的发言 step 放在同一个 `parallel` step 中：两个
  child 共享该 connection 唯一的 Peer Event Stream 订阅，发言方听不到自己的音频
  （mix-minus-self），因此发送方断言 `audio_bytes` 等于 0。listen 不能设置 `input`、`pacing`、
  `interrupt_after`、`idle_timeout`、`completion`、`terminal_label`、`require_text`、
  `require_audio`、`wait_for_history`、`session`、`keep_open` 或 `await_rearm`；PeerStream
  在时长结束前关闭、step/文档 timeout 到期或收到 terminal error 时步骤失败。
- `peer_stream.allowed_terminal_error` 只适用于 listen，可声明一条旧 logical stream 的
  预期 EOS。`code`、`message`、`stream_id`、`label` 和 `retryable` 全部必填，均按字面值
  精确匹配；不接受变量、子串或正则。一条窗口最多接受一次匹配的 EOS，随后继续收听到原定
  窗口结束，所有音频仍计入 `audio_bytes` 和 `packets`，包括与该 EOS 同一个 chunk 的
  payload。错误缺字段、不匹配、重复、非 EOS、stream 提前关闭和取消仍使步骤失败。
  `terminal_errors`、`accepted_terminal_errors` 和 `terminal_error_events` 保存错误码、
  stream ID、label、retryable、接收时间偏移和匹配结果。成员移除场景先用 RPC 验证被移除
  Peer 仍选择原 Workspace 且 Runtime 已停止／错误，再仅允许该 Peer 的
  `AGENT_OUTPUT_ERROR`、`sfu: workspace access revoked`、`agent-output-error`、`agent`、
  `retryable: true` EOS；其他成员的 listen 不声明该例外。Runtime RPC 状态不是客户端
  Peer Event 消费的确认，不能用固定 sleep 代替这种显式契约。
- SFU 发送探针通过 `measure_first_packet: true` 和 `completion: input_sent` 记录首个
  非空 Opus 包。相同 task 的 listen 按唯一 packet ID 和发送者关联收包，独立报告启动等待与
  收发延迟；空数组表示没有可证明的对应首包，不表示零延迟。字段、单调时钟边界与旧
  `first_audio_ms` 的含义见 [CLI 首包计时](/zh/using/cli)。测试覆盖 500 ms/1 s hold、
  延迟传递、一发多收、重复音频、自收/丢包/错误发送、PCM 保持和 Schema contract。
- step 级 `parallel`：一个 `parallel` step 拥有一组 child step，把它们**同时**启动、
  等全部结束后一起报告，因此“一个 client 说、另一个 client 同时听”不需要任何额外的
  同步 step。child 只能是 `client` 加恰好一个 `peer_stream`（任意 mode），数量 2 到 16，
  `id` 必填且在整个文档内唯一。child 不能声明 `parallel`、`barrier`、`retry`、`timeout`、
  `save_as`、`capture`、`expect`、`expect_error`，也不能使用持久 peer_stream session：
  child 可以声明 `delay`（正的 duration，最长一分钟），它会在整组释放后再等这么久才开始，而不是与兄弟 child 同时开始。这是把一个 child 的窗口放进另一个 child 活动区间内的唯一方式，抢麦场景需要它：发言方自己的话段是在第一个**有声帧**时才打开的，与整组同时开始的窗口会量到前导静音，而那段时间发言方还是普通听众。非 parallel child 的 step 声明 `delay` 会被拒绝，因为普通 step 本来就是顺序执行的，在那里加延迟只是用 sleep 掩盖缺失的等待。
  断言属于 `parallel` step 自己。`parallel` step 保留 `id`、`timeout`、`capture`、
  `expect`、`expect_error`、`retry`、`save_as`，不能声明 `client`，且不允许出现在
  `finally` 中。
  step 的 result 是一个以 child `id` 为键的对象，所以 `capture` 与 `expect` 用
  `/<child_id>/...` 这样的 JSON pointer 定位某个 child 的结果；指向未声明 child 的 pointer
  会被校验拒绝。runner 在 task goroutine 上先解析所有 child 的输入（`Variables` 不支持并发
  访问），全部解析成功后才同时放行；任何一个 child 解析失败，整个 step 失败且没有 child 被
  启动。
  step 的 `timeout` 限制整组：超时后 runner 取消全部 child，最多再等 30s 让它们释放
  PeerStream，并按 child 记录各自的结果。忽略取消的 child 会被记为 unfinished，此时它仍占用
  task 的共享 client，task 到此结束并报告该情况，跳过 `finally` 步骤与 client 拆除。
  任何一个 child 失败都会让 `parallel` step 失败，同时报告里的 `children` 数组保留每个
  child 的 `status`、`duration_ms`、`error` 与 evidence。play 模式不支持 `parallel` step；
  无法并发执行步骤的 driver 不声明 `parallel` 操作，这类文档在 `validate` 阶段就被拒绝或跳过，
  而不是运行时失败。
- `peer_stream.empty_input: true` 只对 `push-to-talk` 有效：只发送同一 StreamID 的
  纯控制 BOS/EOS，不打开音频通道，也不发送帧，匹配设备在采到第一帧之前松手的行为。
  它与 `input`、`cancel_input`、`require_text`、`require_audio`、`interrupt_after` 和
  `completion: first_response` 互斥。默认完成方式在输入送出后观察 `idle_timeout`
  指定的静默窗口（省略时为 250 ms），窗口内出现 assistant 文本或音频即失败；
  没有回复 EOS 也可正常完成。`completion: input_sent` 只确认输入已经送出。
- `peer_stream.cancel_input: true` 只对带音频 `input` 的 `push-to-talk` 有效：在同一
  StreamID 上依次发送控制 BOS、音频 BOS 与 Opus 音频包，然后只发送纯控制 `canceled` EOS
  而不发送音频 EOS，匹配设备录音中途取消的线协议时序。它与 `empty_input`、`overlap_input`、
  `require_text`、`require_audio`、`interrupt_after`、`wait_for_history`、
  `terminal_label`、`reply_observation`、`expect_terminal_error`、
  `measure_first_packet` 及 `completion: first_response` 互斥。默认完成方式在送出后观察
  `idle_timeout` 静默窗口（省略时为 250 ms），允许匹配的 `canceled` transcript EOS 回显，
  窗口内出现任何 assistant 内容或非预期错误终态即失败。
- `peer_stream.trim_trailing_silence: true` 只对带音频 `input` 的 `push-to-talk` 有效：
  发送这一轮之前，runner 丢掉最后一个有声包（解码峰值约 -30 dBFS 及以上）之后的所有 Opus
  包，让 EOS 紧跟最后一个字，对应设备在最后一个字说完时就松开按键的情况。否则合成音频的
  结尾会带着衰减尾音和静音，而设备从不发送这些。它不能与 `empty_input` 或 `overlap_input`
  组合；输入里没有有声包时该 step 失败。
- `peer_stream.completion: input_sent` 只对 `push-to-talk` 与 `realtime` 有效：输入推送完成
  （push-to-talk 还包括 EOS）即完成，不等待自己的文本或音频下发，也没有 terminal label。它
  不能与 `first_text_timeout`、`first_audio_timeout`、`wait_for_history`、`require_text`、
  `require_audio`、`interrupt_after` 或 `terminal_label` 组合。result 额外提供 `input_sent`、
  `input_packets`、`input_ms`（声明输入的 Opus 时长）、`pushed_packets`（realtime 包含尾部
  静音）和 `input_sent_ms`，并保留推送期间恰好到达的输出计数。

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

### OpenAI Conversations 与 Responses E2E

标准 GizClaw Docker runner 包含必须执行的 `go:openai` phase，目录为 `tests/gizclaw-e2e/go/openai`。它使用 pinned 官方 OpenAI Go SDK 通过 authenticated `ServicePeerOpenAI` 创建隔离的 Peer-owned Conversation Workspace，完成三轮文本、组合 transcription 到 Response 再到 speech，并验证 background cancel、stream client abort 与同 Conversation 恢复；所有 mutation 前先注册 Workspace cleanup。

成功运行会在 ignored `tests/gizclaw-e2e/testdata/openai-compatibility/` 下写入脱敏 monotonic timing evidence。Artifact 只含 schema/version、target/case、受限 media size、数字 phase timing 与 status，不能包含 credential、ID、prompt、transcript、generated text、media、URL 或 provider error。仅做 tagged compile 只是诊断，不能代替 `bash tests/gizclaw-e2e/run_tests.sh`。

同一 phase 的 `TestAssistantScenariosWithLiveModel` 复用该 harness 的 API Key 与 `/openai/v1`，用 `node --experimental-strip-types` 运行 `web/assistant/scripts/run-live-scenarios.ts`：Monitor 诊断助手的场景集在 `FakeRuntime` 上执行工具，每次模型调用都经 RuntimeProfile 的 `llm`（`doubao-lite-chat`）。每个场景最多尝试三次，只断言工具调用、最终路由和回复中的关键事实；任一场景三次都失败则该 phase 失败。成功时只输出场景名、尝试次数和失败的检查项，包含生成回复与工具结果的 JSON 报告只在失败时输出。该测试依赖根目录 `npm ci` 安装的 `web/assistant` 依赖，由 `run_tests.sh` 的 `preflight:npm-ci` 提供。

### Workflow 10 路和 20 路并发与打断

固定入口选择十个明确的 `benchmark.*-10|-20.giztest.yaml` 文件。每个文件的
`repeat` 创建 10 或 20 个独立 Peer 和 Workspace；任务到达该文件自己的 barrier 后开始，
`--parallel` 是唯一并行度来源：

```sh
bash tests/gizclaw-e2e/run_workflow_concurrency_10_tests.sh
bash tests/gizclaw-e2e/run_workflow_concurrency_20_tests.sh
```

两个固定入口每个并发档位各选择 10 个正式文件，覆盖 Realtime、Realtime Duplex、
Eino 和 Translate 的普通与打断场景。同一 repository head 必须先通过 10 路，
再执行 20 路。每个文件内部的任务共享一个 barrier，但所有文件仍由同一个全局 worker
pool 调度；因此报告必须保留 document 和 repeat 归属，不能把总任务数误报成单一
Workflow 的并发数。每个 task 始终复用自己的物理连接、Workspace runtime 和
PeerStream，并要求 terminal output 与 cleanup 完成。Runner 将脱敏 task/step evidence、
容器资源采样和 20 路 runtime profile 写到 ignored `testdata/workflow-concurrency/`。
语音输入 Benchmark 在内存中缓存不可变的合成输入，并把 barrier 放在 Workspace 和输入准备
完成之后，确保真正同时开始的是 10 或 20 条已就绪 PeerStream，而不是并发压测 TTS。

每个入口都在 Docker setup 前校验完整 `.env`，不接受环境变量改变 coverage 或并发数，不会
retry、fallback 或换新 session 来制造通过。只有当每个 terminal cause 都是带完整结构化
trailer 的火山云 `4xxxxxxx`/`5xxxxxxx` 错误时，整个 wave 才记为 provider-only `SKIP`。
Transformer 本地生成的 provider-completion 保护错误仍然使测试失败。任何混入的本地协议、deadline、setup、
runtime 或 cleanup 错误仍使测试失败；provider 错误 artifact 会保留。20 路入口同时启用
runtime profiling，并且只有采集到完整的非空 `manifest.json` 才算成功。资源采样和 profile
用于定位，不构成内存无泄漏、provider SLA 或 production capacity 承诺。

人工音频判断与自动 gate 分离：

```sh
bash tests/gizclaw-e2e/run_human_review_tests.sh
```

需要固定 selection 的 sibling-close、破坏性 Edge 场景和已 provision 的 Volc
LogStore 使用各自入口：

```sh
bash tests/gizclaw-e2e/run_sibling_close_tests.sh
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

Observability 入口让真实 AI 文本回合经 Edge 进入 Server。Server 与 Edge 的
`giz_webrtc_*`/`giz_edge_webrtc_*` 样本写入 E2E 专用的 Prometheus Remote Write
协议 fixture；Server system log 通过真实 Volc TLS driver 写入本地 TLS HTTP 协议 fixture。验收会从
fixture 查询核心 metric family 与 `node_role=application|edge`，并通过 Admin Log Query
按同一 `(peer_public_key, tunnel_session_id, turn_index)` 查回用户原文、实际投递的 AI
回复，以及 `turn_started`、`agent_input_first_push`、`output_first_event`、
`turn_terminal` lifecycle stage。默认 Docker E2E 的内存 metrics Store 与 stderr log
行为不变。

需要 credential 的 GizClaw 入口（包括 capacity 和 focused Server relay lane）要求同一份
完整的 `tests/gizclaw-e2e/.env`；隔离的 relay-recovery lane 会生成仅运行时 fixture
credential，不消费 provider credential。Sibling-close 入口在
独立 Docker 环境中固定连续运行三次 JavaScript、C/cgo 与 Go 的并发 service/Event
场景，不接受环境变量改变 selection 或重复次数。

### Gateway 容量与中继验收 {#gateway-capacity}

Gateway capacity 入口固定运行本机 one-Server/two-Edge 的 100-session 基线。client 仍终止在 Edge，
但每条物理 Edge-to-Server connection 都必须 relay-only 经过两个 digest-pinned Coturn
4.7.0 member。每个 Edge 持有 4 条 gateway upstream association 和 1 条 control/HTTP
upstream，因此固定拓扑共有 10 个 live Coturn allocation；逻辑 session 仍只使用每个
Edge 的 4 条 gateway association。除保持连接和多轮 ping 外，
100 个 session 还会同步执行每路 4 MiB upload 和 download，并按共享 wall-clock 记录
聚合吞吐；单路对照使用 32 MiB sustained payload。每方向要求至少 200 Mbps，且不低于
同轮单路速率的 0.8 倍。artifact 默认写入 ignored 的 `testdata/gateway-capacity-100.json`，
可用 `GIZCLAW_E2E_GATEWAY_CAPACITY_ARTIFACT` 指定其他路径。资源字段标明来源；
`rss_bytes` 的 `go_memstats_sys` fallback 不等同于进程 RSS，无法读取的 FD 值为 `-1`。

专用 100-session burst 入口不设置 ramp，在 3 个全新 stack 上重复测试，报告 establishment rate 与 Dial
p50/p95/p99，每个 session 分方向传输 1 MiB，并记录 32 MiB 单路 sustained 对照。artifact
分别记录 key generation、客户端 PeerConnection、offer、ICE gathering、HTTP signaling、
answer 侧 PeerConnection/SDP/ICE，以及客户端 ICE connected、DTLS connected 和
DataChannel ready milestone；只有客户端 SCTP connected 边界明确标记为不支持。硬门槛为
100/100 建连、至少 20 sessions/s、Dial p95 不超过 1 秒
且 p99 不超过 5 秒，以及上传、
下载分别至少 200 Mbps aggregate。单路倍率保留为诊断数据；本机单次单路样本波动过大，
不能作为并发总吞吐的可靠 gate。

专用 500-session burst 入口同样固定运行 3 个全新 stack、0 ramp 和 500 concurrency。
每轮必须给两个 Edge 各分配 250 个 session，并要求每个 Edge 恰好使用 4 条 upstream
association。硬门槛为 500/500 usable sessions，establishment、ping、disconnect、restart
和 identity crossover 均为 0，至少 20 sessions/s，Dial p95 不超过 1 秒且 p99 不超过
5 秒，以及每个方向精确完成 500 MiB（500 x 1 MiB）、aggregate throughput 不低于
200 Mbps。32 MiB 单路结果与 aggregate ratio 只用于诊断，不作为 gate。artifact 写入
ignored 的 `testdata/gateway-capacity-extended/sessions-500-burst/`；每轮记录精确 repository
head 和 dirty state，可发布证据必须来自最终 clean PR head。

专用 1,000-session burst 入口固定 relay-only upstream、clean repository head、三个 fresh
stack、zero ramp、concurrency 1,000、30 秒 hold，以及每台 Edge 通过四条 gateway upstream
恰好承载 500 个 session。Load driver 固定 `GOGC=200`，并与 `GOMAXPROCS` 一起写入
artifact。这个实测 harness 参数避免约 2 GiB client heap 的回收成为 synchronized
transfer 的限制环节；长时间稳定性仍由当前 process CPU 与 completed-GC live-heap
证据把关。它不改变 production process、pacing、timeout 或 release barrier。每轮继续执行 20 sessions/s、Dial p95/p99、每 session 每方向
精确 1 MiB 和 200 Mbps gate，并在 hold 后执行 final liveness。Logical-session close 与
Serve completion 必须在 30 秒内结束；两台 Edge 停止后，固定十条 Coturn allocation 必须
在 15 秒内归零。每轮 workload 都按一秒间隔记录 source-qualified Coturn counter；relay
qualification 中任一 live sample 不是十条 allocation 都直接失败。Edge container 获得
45 秒 stop grace，entrypoint 最多转发并等待 SIGTERM 40 秒，使 production 30 秒 Gateway
drain 能关闭 physical upstream pool；独立的 15 秒 Coturn 归零上限从两台 Edge 都停止后
才开始计算。

1,000-session soak 入口是有序验收，不是替代 workload。它先运行相同的三轮 burst，确认
repository head 保持 clean 且未变化，再用一个 fresh zero-ramp 1,000-session stack 执行
60 分钟 hold。Liveness round 每 30 秒开始一次；runner 至少每 30 秒以及每轮 liveness
开始和结束时输出一次 hold heartbeat，包含 established/active session、累计与单轮 ping、
unexpected disconnect、open FD、RSS、goroutine，以及 Docker role 的最少 sample 数、
最大历史 gap 与最大当前 sample age。采样流停更或历史 gap 超过 2.1 秒时也立即失败；
任何超额 ping failure、unexpected disconnect、identity crossover 或过长 ping round 都会
使零失败验收不可恢复，因此 runner 立即执行有界清理，不再等待 hold deadline。每个测速
run 在开始、完成及运行中的每 15 秒输出 progress，避免把无输出误认为健康。Artifact 保留现有 `speed_test` 作为
initial checkpoint，并新增独立的 `final_speed_test` 与 `speed_retention`；initial/final upload 和
download 均精确传输 1,000 MiB（1,048,576,000 bytes）、达到至少 200 Mbps，且 final 每个
方向保留 initial aggregate
及 per-session p01、p05、p50 throughput 的至少 80%。低尾 percentile 用于捕获慢 session
退化；p95 与 p99 保留为快尾诊断，不作为 retention gate。
Fresh stack 的 HTTP 与 ready-file 等待同样每 15 秒输出 service state 和 elapsed time；
compose 已启动后的长时间静默不能作为 readiness 证据。
在一次有序的 1,000-session 验收中，runner 从要求的 clean head 构建一个按 run ID 隔离的
service image，并在后续 repetition 中复用这一份完全相同的镜像。每轮仍重新创建 container、
network、volume、port 与 runtime credential。失败的尝试只保留按 clean HEAD 隔离的镜像，
使同一 HEAD 的重试无需再次 build；HEAD 改变后使用新 tag，整组验收完成后删除这份精确
镜像。每个
fresh stack ready 后、测量前都执行相同的 120 秒稳定窗口，并每 15 秒输出 container health
心跳；执行首次镜像构建或复用镜像的 repetition 都不例外。
每个 1,000-session fresh stack 清理完成后保留固定 120 秒稳定窗口，每 15 秒输出剩余时间，
避免把 Docker VM 的延迟资源回收计入下一轮 capacity 测量。任一 upload gate 已失败时不再
执行 download，因为该轮验收已不可恢复。

Extended artifact version 18 记录实际 hold boundary，并验收最初与最后十分钟窗口。每轮
p99 RTT 的 median、RSS、open FD、最近一次 completed GC 的 Go live heap，以及 goroutine
值，增长最多为 20%。当前 Go heap-object bytes 保留为诊断值，但因其会随正常 GC cycle
波动而不作为增长 gate；sampler 不会强制触发 GC。
CPU 和 network rate 采用相同的相对门槛，并分别设置 0.10 core 与 1,024 bytes/s 的绝对
噪声下限；UDP 与 UDP6 socket median 增长最多为 20%。RSS、CPU 与 open-FD sample 标识
同一 process 及 start time；Docker role 的 UDP/socket 与 network counter 来自
`/proc/<pid>/net`，属于 container network namespace 证据，而非 process-only counter。
Darwin 与 Linux 上的 load driver CPU counter 来自 `getrusage` 的累计 process user+system
CPU；其他平台保留明确标注来源的 Go runtime active-CPU fallback。
Load driver、两台 Edge、两个 Coturn 与 Server 的 source-qualified sample 每秒记录，允许的
最大 gap 为 2.1 秒；cumulative CPU 与 network counter 不得下降。外部 Go runtime field
及 load driver 的 namespace socket/network field 无法获取时必须逐项明确为 unsupported。
任何 initial gate 失败都会阻止 hold 开始，cancellation 仍执行有界 session 与 Docker cleanup。

100/500-session burst runner 保留既有 payload 和 gate，但当前都使用上述 relay-only
upstream 拓扑。既有 workload field 保持不变；当前 version 18 artifact 包含 optional
final-speed retention、mandatory bounded-cleanup evidence，以及 load driver 的 effective
`GOGC`；100/500-session 入口显式保留 `GOGC=100`。同目录的
`*-coturn.json` sidecar 记录两个
Coturn member 的一秒间隔 live allocation/traffic sample、finished-session byte counter、
traffic delta，以及两个 Edge 停止后有界归零结果。每个 member 使用一条长期运行的
container-side metric stream，避免把 host 侧 Docker process 启动开销计入每次 sample。
验收要求 workload 前已产出第一条 sample，毫秒 timestamp 不递减且相邻 gap 不超过
2.1 秒；只有不同纳秒 sample 截断到同一毫秒时才允许 timestamp 相等。Coturn 数据只反映本机测试拓扑。

标准 Docker `turn` role 使用同一 pinned Coturn image、TURN REST 认证、container-private/
host-public IPv4 mapping 与一对一发布的 UDP relay range。`run_turn_relay_tests.sh` 验证
authoritative ServerInfo 临时凭据能建立 relay-only Server connection、完成产品 Ping、
推进 Coturn traffic counter 并清理。损坏 client credential 必须失败且不能形成双侧
allocation pair；authoritative Server 在回答 signaling 时仍可能建立自己合法的单侧
allocation，最终由 project teardown 清除。这个 focused 产品证据不验证 `pkgs/gizedge`
中可选的 embedded Pion TURN runtime。

如果 Docker host 可直达 container address，capacity script 会同时传入每个 Edge container
的 direct endpoint 和显式的本机 `-signaling-base-from-edge` override；其他调用仍遵守
advertised `transport.endpoint` contract。这样不会改变非本机 discovery 行为，同时避免把
published-port proxy backlog 误判为 load generator 以外的瓶颈。script 会打印选定的
endpoint boundary，不可直达时回退到 published endpoint。WebRTC/ICE 仍使用同一外部端口的
Edge endpoint candidates，Dial barrier 和 workload 不会被 pacing、batching 或 preconnect。

中继恢复使用两个固定 digest 的 Coturn member、relay-only upstream、silent UDP 故障注入，
并阻断 direct Edge-to-Server UDP：

```sh
bash tests/gizclaw-e2e/run_gateway_relay_recovery_tests.sh
```

该入口验证注入 UDP 故障后，客户端可经备用 relay 完成注册和 Ping，并清理隔离栈。
真实 relay host failure、drain、capacity 与 soak 仍需按部署环境验收。

吞吐 benchmark 与部署后的单/三客户端对照：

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

Docker suite 默认只记录速率。可用带宽有余量时，可设置
`GIZCLAW_E2E_SPEED_MIN_CLIENT_RATIO` 和 `GIZCLAW_E2E_SPEED_MIN_AGGREGATE_SCALE`；
带宽已饱和时应使用独立测得的分方向 aggregate Mbps 下限。

## GenX provider E2E

GenX Transformer 集成测试统一放在已有的 `tests/genx-e2e/transformer`，沿用
`package transformer`，通过公开 adapter API 使用实现。需要私有实现状态的单元测试
继续留在 `pkgs/genx/transformers/`。本地协议 fixture 与真实云端用例同目录，按入口选择
区分：Doubao PTT 故障注入和已有的 provider-free Match、deterministic duplex 回归一样
不带 build tag，因此根模块普通 Go 与 race CI 仍会执行，且不需要云凭据。

从仓库根目录单独运行本地用例或其 Docker 入口：

```sh
go test ./tests/genx-e2e/transformer -run '^TestPTTWebSocket(Recovery|CaptureFailure)$' -count=1
bash tests/genx-e2e/transformer/run_doubao_ptt_docker.sh
```

该 Docker 入口只选择上述本地测试，不启用云端 tag，也不加载 credential preflight。
下面的真实 provider 入口启用 `gizclaw_genx_e2e`，并要求完整 credential inventory。

Provider-backed transformer coverage 使用一份完整 credential inventory：

```sh
cp tests/genx-e2e/.env.example tests/genx-e2e/.env
bash tests/genx-e2e/run_tests.sh
```

Seed V2 SDK 或 Adapter 的定向真实 provider 验证使用固定入口：

```sh
bash tests/genx-e2e/run_seed_v2_tests.sh
```

该入口在可访问 Doubao Speech 的受信任开发机或受保护 runner 上运行，仍要求上述完整
credential inventory。它固定以 `-race -count=1` 运行正常 Seed V2 合成和连续中断测试，
验证真实音频 BOS/data/EOS、两次中断后的替换 route 顺序和最后一轮正常关闭。凭据、
provider、网络、timeout 或 race 错误均使命令失败；测试选择不能通过参数或环境变量改变。
确定性截断、空音频和结构化错误字段继续由 `doubaotts` 的 fake-server 回归覆盖。

MiniMax 的 API key 必须与同一区域的 voice base URL 成对配置；runner 不会用默认区域
替代缺失的 `GIZCLAW_GENX_E2E_MINIMAX_BASE_URL`。

Usage 计量由真实调用覆盖：`usage_test.go` 要求 OpenAI 与 Gemini（`GIZCLAW_GENX_E2E_GEMINI_API_KEY`）
Generator 的流式与结构化调用、Volc 实时对话、实时双工、AST 与 DashScope 实时各报告带正确
provider、model 与单位的 token 记录；实时类测试在收到 provider 用量后才关闭会话。Volc ASR、
Seed V2 TTS 与 MiniMax TTS 的 provider 测试同时断言毫秒与字符计费记录，其中 Seed V2 计费字符数
必须等于合成文本的 Unicode 字符数。

Provider-free Match parity 与 deterministic duplex behavior 保持为普通测试，
由 `go test ./...` 执行。

## Giznet E2E

`tests/giznet-e2e` 通过 gizwebrtc 验证公开 Giznet transport：

```sh
go test -tags giznet_e2e ./tests/giznet-e2e/...
go test -tags giznet_e2e ./tests/giznet-e2e/webrtc \
  -run '^$' -bench BenchmarkWebRTCHTTPRoundTrip -benchtime=1x
bash tests/giznet-e2e/run_coturn_tests.sh
```

普通 `giznet_e2e` lane 保留不依赖 Docker 的 in-process Pion TURN regression。固定 Coturn
runner 使用更严格的 `giznet_e2e,giznet_coturn_e2e` selection，只启动 static-auth 和
TURN REST Coturn role，不启动 GizClaw Server 或 Edge。它通过公开 Giznet API 验证
relay-only packet/service stream、错误凭据、allocation cleanup 与 finished traffic
counter；同时写入 ignored JSON artifact，包含 direct/static/REST 各 30 次 Dial、200 次
64-byte stream RTT、每条 path/每个方向 3 次全新 32 MiB transfer，以及 raw sample、phase
percentile、direct-versus-relay ratio、repository state、Docker engine 和精确 Coturn pin。
这些结果只属于本机 transport 诊断，不是 GizClaw gateway 或 production 性能证据。

### Edge direct 与 Coturn capacity 对照 {#gateway-relay-capacity}

GizClaw 自有 Edge 拓扑使用一个固定的本机验收入口：

```sh
bash tests/gizclaw-e2e/run_gateway_relay_capacity_tests.sh
```

命令要求 clean repository 和 Docker E2E credential file；CLI 会在与 Docker 原生架构一致的
Linux Go 基础容器中以 CGO build 一次，load driver 在 host build 一次。容量镜像只 COPY
该 Linux CLI、entrypoint 与必要配置，不安装 npm、不下载 Go modules，Server 与两个 Edge
启动时也不会重新编译。随后命令创建 12 个 fresh project：direct/relay-only 两种 Edge
upstream path、100/500 session、
每组各三次。两种 path 使用相同的 Server、两台 Edge、两个 digest-pinned Coturn member、
固定 subnet、每台 Edge 四条 gateway upstream、zero ramp，以及每 session 每方向 1 MiB。
Direct 必须保持 Coturn allocation 和 workload traffic 为零；relay 必须维持正好十条 live
allocation、证明 traffic 增长，并在 Edge 关闭后归零。随后命令运行固定的纯 Giznet
direct/Coturn 诊断；产品 comparison 出现 material 差异时必须提供 same-head 证据。该诊断
只用于归因，不能替代产品矩阵。

每个 session 还会通过 unreliable packet lane 按 20 ms cadence 发送 50 个 non-empty Opus
packet，并在之后完成 RPC Ping。Ignored artifacts 记录 path proof、timing/throughput、精确
packet/byte、各 role CPU/RSS/FD/socket/network、Coturn evidence 和校验后的
`comparison.json`。这只证明单台本机 Docker host 上的有界 one-way transport，不代表
provider processing、decoded audio、WAN/NAT diversity、production Coturn/deployment capacity、
1,000-session soak 或 30,000-session product ceiling。

## LoCoMo Memory Evaluation

`tests/evaluation/locomo` 是 GizClaw 自有的 production `memory.Store` 人工评测，独立于普通 `go test ./...`、Docker E2E 或 required CI。
每个 live test 在对应 Go 文件中完整定义 provider、memory lane 和 extraction config；
Volc remote project 配置由部署拥有，harness 不修改它。

当前 lane 包括 self-hosted Mem0 Qdrant/pgvector、
Mem0 Platform default/custom instructions 和 Volc AgentKit Memory default/request custom instructions。LoCoMo 是 tagged Go
测试包；Docker runner 会按所选 group 启动self-hosted Mem0 和记忆后端，
让宿主机上的 tagged Go test 连接容器，并在结束时删除容器和 volume。Mem0 Platform 和 Volc
组继续使用标准 `go test -run` 连接远程 provider。
被选择的测试只校验自己消费的环境变量，缺失或占位值会失败，未选择 backend 的变量
不会被检查：

```sh
go test -count=1 -timeout 30m -v -tags gizclaw_locomo_e2e \
  -run '^TestLoCoMoVolcAgentKit(Default|ProtocolSmoke)$' ./tests/evaluation/locomo
go test -count=1 -timeout 30m -v -tags gizclaw_locomo_e2e \
  -run '^TestLoCoMoMem0Platform' ./tests/evaluation/locomo
tests/evaluation/locomo/run_docker.sh mem0
tests/evaluation/locomo/run_docker.sh mem0-pgvector
tests/evaluation/locomo/run_docker.sh all
```

LoCoMo runner 会先为 Docker 的实际架构准备标准 Mem0 base；设置
`GIZCLAW_LOCOMO_E2E_MEM0_BASE_FLAVOR=cn` 可选择 CN base。PG lane 的受控业务
instruction 由测试通过每次 `Observe` 的 `prompt` 发送，模拟 MemoryLayout，
可用 `GIZCLAW_LOCOMO_E2E_MEM0_CUSTOM_INSTRUCTIONS` 覆盖；报告记录该请求 policy
的 fingerprint。Mem0 服务只配置模型和存储，不维护业务 Layout。

`.env.example` 只是变量清单；值通过进程环境注入，测试包和 runner 都不会读取 `.env`
文件。受控 Volc 对照使用 `TestLoCoMoVolcAgentKitCustomInstructions`：设置
`GIZCLAW_LOCOMO_E2E_VOLC_CUSTOM_INSTRUCTIONS` 为自建服务相同的业务提取指令，
每次 inferred write 通过请求级 `custom_instructions` 传入，并使用同样的人物/时间正文。
它默认逐轮 ingestion、Top-K 50、最低 F1 0.20；托管端内部模型、基础模板和提取 token
预算不由 harness 控制。所有 Volc benchmark 在写入前登记独立 Scope 的清理，成功或失败后
都执行 scoped purge 并连续三次验证为空，将清理结果写入 redacted report。
该行为不修改共享项目策略。远程 endpoint 若仅在 VPC 可访问，需要通过已验证的 VPC 网络运行。

Mem0 group 使用显式的 extraction 和 embedding model/key/base URL 环境变量；
Qdrant 与 PGVector 容器共用 `cmd/mem0` 服务和 `mem0ai 2.2.1`，默认通过 `https://api.deepseek.com` 使用国内的
`deepseek-v4-flash` 提取/回答模型和
1024 维的 `qwen3.7-text-embedding`。`GIZCLAW_LOCOMO_E2E_MODEL_PROVIDER` 选择 LLM adapter，
支持 `deepseek` 和 `bytedance`。`GIZCLAW_LOCOMO_E2E_EMBEDDING_DIMENSIONS` 必须与 embedding
服务实际返回的向量宽度一致，因为 Mem0 要用该值创建 Qdrant collection 或 PostgreSQL vector 列。远程 Mem0 Platform lane 仅在调用方拥有对应 endpoint、API key 和
配置 fingerprint 时单独运行，不是 Docker group 的依赖。直接运行 Go tests 时必须设置
`GIZCLAW_LOCOMO_E2E_MEM0_SELF_HOSTED_URL`；runner 会将它们指向自己启动的容器。如果默认
端口不可用，可以覆盖 `GIZCLAW_LOCOMO_E2E_MEM0_PORT`。

`mem0` group 使用内嵌 Qdrant；`mem0-pgvector` group 启动 Mem0 和独立的 PostgreSQL 17/pgvector 容器，只在宿主机回环地址暴露 Mem0 HTTP 端口（默认 `18001`），数据库没有宿主机端口。测试先检查服务报告的 `vector_store` 是 `pgvector`，再执行相同的真实提取、召回和问答评测；缺失数据库配置或数据库初始化失败不会回退到 Qdrant。直接运行 Go test 时设置 `GIZCLAW_LOCOMO_E2E_MEM0_PGVECTOR_URL`；Docker 端口可通过 `GIZCLAW_LOCOMO_E2E_MEM0_PGVECTOR_PORT` 覆盖。报告 profile 为 `mem0_self_hosted_pgvector`。`all` 包含这两种 Mem0 后端。数据库账号是仅用于临时 Docker 测试的固定 fixture，数据与 SQLite history 随 runner 退出清理，不使用云端 PG。

PG lane 的提取输出上限默认为 8192 tokens，可通过 `GIZCLAW_LOCOMO_E2E_MEM0_PGVECTOR_MAX_TOKENS` 覆盖。测试读取服务实际 token 上限并纳入 fingerprint 和报告；服务仅输出 finish reason、JSON 有效性和候选数量等响应元数据，便于定位截断或空提取，不输出模型内容。Qdrant lane 保留原有 2000 token 默认值。

模型名称必须是所选账号实际可用的名称，可分别覆盖 `GIZCLAW_LOCOMO_E2E_EXTRACTION_MODEL` 和 `GIZCLAW_LOCOMO_E2E_ANSWER_MODEL`。例如账号支持返回 Flash 非思考模式的 `deepseek-chat` 兼容别名时：

```sh
GIZCLAW_LOCOMO_E2E_EXTRACTION_MODEL=deepseek-chat \
GIZCLAW_LOCOMO_E2E_ANSWER_MODEL=deepseek-flash \
  tests/evaluation/locomo/run_docker.sh mem0-pgvector
```

Mem0 提取可单独设置 `GIZCLAW_LOCOMO_E2E_MEM0_LLM_API_KEY` 和
`GIZCLAW_LOCOMO_E2E_MEM0_LLM_BASE_URL`；为空时沿用共享 model key/base URL。
回答模型仍使用 `GIZCLAW_LOCOMO_E2E_MODEL_*`，因此可以只替换提取模型进行对比。
`GIZCLAW_LOCOMO_E2E_MEM0_LLM_THINKING` 接受 `enabled`、`disabled` 或空值；非空时通过
OpenAI-compatible 请求的 `thinking.type` 转发，空值保留模型默认行为。仅在模型接口支持该字段时设置。
例如将 Mem0 提取切换到已开通的 Doubao Seed 2.1 Turbo，同时保留 DeepSeek 回答：

```sh
GIZCLAW_LOCOMO_E2E_MEM0_LLM_API_KEY="$GIZCLAW_VOLC_ARK_API_KEY" \
GIZCLAW_LOCOMO_E2E_MEM0_LLM_BASE_URL=https://ark.cn-beijing.volces.com/api/v3 \
GIZCLAW_LOCOMO_E2E_EXTRACTION_MODEL=doubao-seed-2-1-turbo-260628 \
GIZCLAW_LOCOMO_E2E_MEM0_LLM_THINKING=disabled \
GIZCLAW_LOCOMO_E2E_ANSWER_MODEL=deepseek-flash \
  tests/evaluation/locomo/run_docker.sh mem0-pgvector
```

PG lane 从 health 读取实际提取模型、Mem0 LLM provider、thinking mode 和 token 上限，
与测试声明的模型核对后写入报告及 fingerprint。报告的 `provider` 对应回答模型 adapter，
`extraction_provider` 对应 Mem0 的 LLM adapter（OpenAI-compatible 接口为 `openai`）。

Docker runner 的包级 timeout 默认为 60 分钟（`GIZCLAW_LOCOMO_E2E_TEST_TIMEOUT` 可覆盖），并分别限制 observation 与 question。PG lane 默认按 turn
调用 production `memory.Store.Observe`，Top-K 默认为 50；其他 lane 保留 session 粒度与 Top-K 10。
可用 `GIZCLAW_LOCOMO_E2E_OBSERVATION_GRANULARITY=turn|session` 和 `GIZCLAW_LOCOMO_E2E_TOP_K` 显式覆盖。
单条寒暄允许零 facts，但每个选中 session 的总产出仍须满足 fixture 下限。
自托管 adapter 将说话人及 UTC 会话时间放入提取正文；两个人的 role 始终由 source speaker 决定，
图片 query/caption 作为文本保留。PG lane 使用固定的双人对话提取指令，其 hash 进入报告。
服务将提取异常、截断/无效 JSON 和已声明却未落库的 fact 视为失败，不会伪装成正常空提取。
Runner 逐题 recall，再用配置模型回答并在本地计算 EM、F1 和
evidence-hit 和 adversarial rejection。只有 answerable 问题进入 EM/F1 和 evidence-hit；
category 5 只接受规范化后精确等于 `unknown`、`not mentioned` 或
`no information available` 的拒答。PG lane 默认 gate 要求 aggregate F1 不低于 `0.20`，其他 lane 保留 `0.05`；有 evidence 的 store 要求
hit rate 不低于 `0.50`，且每个选中 session 至少 materialize 一个 fact。Provider error
或 timeout 是失败，不能降级成 skip/pass。报告写入 ignored `reports/`，只包含 ID、分数和耗时，
不得包含 credential、conversation、question、answer、prediction 或 recalled text。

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

Doubao `doubao-embedding-vision-251215` 支持纯文本，使用 Ark `/embeddings/multimodal`。设置 `GIZCLAW_LOCOMO_E2E_MEM0_EMBEDDING_PROTOCOL=ark_multimodal`，并明确提供 Ark embedding key/base URL、模型与 1024 或 2048 维。服务按每条文本发出一个请求，保持 batch 输入与向量一一对应，并为 corpus/query 设置不同的 instruction；instruction fingerprint 进入报告。错误或无效向量不能变成成功空写入。更换 Embedding 后必须在独立 collection 中重新生成向量，不能与 Qwen 向量混用。

完整 conv-30 的真实质量评测通过本地 `tests/evaluation/locomo/run_docker.sh mem0-pgvector` 显式启动，按本节配置模型凭据并保留 redacted JSON。CI 不调用真实模型，也不提供真实模型评测的手动触发入口。conv-30 不等于完整十对话 LoCoMo。

LoCoMo 的 self-hosted lane 使用 `sdk/go/mem0` 的健康检查和 production adapter
的生成请求 DTO/HTTP client；PG lane 的 instruction 通过每次请求 `prompt` 传递。
以下负载测试单独验证真实提取、至少一条 ADD 落库和非空语义读取，不能用
`infer=false` 或只测向量插入替代。先启动专用测试 Mem0/PG 实例并设置 URL：

```sh
GIZCLAW_MEM0_LOAD=1 \
GIZCLAW_LOCOMO_E2E_MEM0_PGVECTOR_URL=http://127.0.0.1:18001 \
go test -tags gizclaw_locomo_e2e -timeout 20m -count=1 -v \
  -run '^TestMem0SDKConcurrentLoad$' ./tests/evaluation/locomo
```

默认提供 32 次写入/秒和 12 次读取/秒，warmup 10 秒后测量 60 秒。按测量窗口中
实际完成的成功操作验收 30 writes/s + 10 reads/s；所有阶段的错误都会失败。可通过
`GIZCLAW_MEM0_LOAD_WRITE_RPS`、`READ_RPS`、`SECONDS`、`WARMUP_SECONDS`
同前缀变量调整。每次写入创建独立合成 Workspace Scope，输入约 1,000 tokens；
读取使用预先入库的 scope。报告不保存对话、模型回答或凭据，记录每次延迟、完成时间
和 fact count；退出时只清理本轮生成的 scopes 并校验为空。该负载验证聚合吞吐量，
同一 Scope 的写入仍串行。模型 RPM/TPM、远程延迟和 PG pool 都可能成为容量限制。

真实模型报告包含 SDK/model、请求的 service tier、提取指令和回答 prompt fingerprint、ingestion 粒度、Top-K、按 category 分数及完整题目 ID。设置 `GIZCLAW_LOCOMO_E2E_BASELINE_REPORT` 指向此前同协议的 redacted 报告，即可要求 F1 下降不超过 `0.02`、evidence-hit 下降不超过 `0.05`，拒答率不下降；category F1 下降不得超过 `max(0.10, MAX_F1_DROP)`。容差可由对应 `MAX_*_DROP` 环境变量覆盖。模型、输入集、prompt、预算或 ingestion 粒度不一致，以及不完整/带 error 的报告，会拒绝比较；SDK 升级或 service tier 变化允许质量比较，吞吐量需要单独验证。

```sh
# Deterministic checks; no model credentials required.
tests/evaluation/locomo/run_regression.sh
# Real quality regression; use the same model settings as the baseline.
GIZCLAW_LOCOMO_E2E_BASELINE_REPORT=/path/to/prior-report.json \
  tests/evaluation/locomo/run_docker.sh mem0-pgvector
```

F1 和 observation provenance hit 是本仓库指标，未使用官方宽松 LLM judge，不与官网 J-score 直接比较。每 turn 的 provenance 只标记该次 Observe 来源，Mem0 未提供逐 fact 的精确引用，因此该指标不是经过人工核对的证据召回率。

### Dataset 与许可

`testdata/locomo10_smoke.jsonl` 是通过 Git LFS 保存的 SNAP Research LoCoMo
`locomo10.json` 非商业适配子集：包含 `conv-30` 前三个 session 和 `conv-26` 第一个
session（共 76 turns），以及覆盖 category 1 到 5 的八个问题。它只用于 contract smoke，不代表完整 benchmark。
精确 upstream commit、checksum、subset 和 transformation 记录在
`locomo10_smoke.manifest.json`。

上游只发布一个 `data/locomo10.json`，没有 `testdata` 目录，也没有按 conversation
拆分文件。本仓库的 `testdata` 保存适配当前 harness contract 的派生 fixture。可选的
`locomo10_conv30.jsonl` 是完整 `conv-30` 档位，包含 19 sessions、369 turns 和
105 questions；可以在不改变 smoke 默认值的情况下选择它：

```sh
GIZCLAW_LOCOMO_E2E_DATASET=tests/evaluation/locomo/testdata/locomo10_conv30.jsonl \
```

`tests/evaluation/locomo/cmd/fixturegen` 负责从固定版本的上游 JSON 可复现地选择一个
conversation，转换为 JSONL contract 并生成 manifest。工具要求传入预期 upstream
SHA-256，源文件漂移时会拒绝生成；manifest 记录 source commit/hash、选中 ID、转换说明、
许可和派生文件 hash。JSONL 包含上游数据集内容，因此通过 Git LFS 保存。

该子集按 [CC BY-NC 4.0](https://creativecommons.org/licenses/by-nc/4.0/) 分发，
仅限非商业用途；许可全文保存在 `LICENSE.locomo.txt`。上游时间没有 timezone，数据中的
`Z` 只表示确定性的 Go `ObservedAt` 映射，不宣称原始 timezone。clone 后执行
`git lfs pull`；loader 会拒绝未解析的 LFS pointer。

离线验证：

```sh
go test -race -tags gizclaw_locomo_e2e \
  -run 'TestDataset|TestScore|TestAdversarial|TestAggregate|TestPreflight|TestRedaction|TestSession|TestRunBenchmark|TestAwait' \
  ./tests/evaluation/locomo
git lfs fsck
```


## 音频轮次归属 Docker 回归

```sh
bash tests/gizclaw-e2e/run_audio_turn_ownership_tests.sh
```

入口在原生 Linux Docker runner 内运行完整 Giztest、AudioDock、Eino、Doubao ASR/AST、AST Translate、AgentHost 和 GizTunnel package 的 race
测试，以及真实 Server、Edge、WebRTC 的两轮音频回归。远端 ASR、模型和 TTS 使用
本地 HTTP／SAUC WebSocket 协议夹具，仍经过生产 adapter；不需要 Provider 凭据。
夹具先返回开场文字，再通过 HTTP barrier 释放旧回复尾部，随后要求两次音频输入
各自得到正确回复。覆盖公开支持的 PTT 重开、realtime 重开和 realtime 保留 session。
PTT 保留订阅是内部 contract 测试的控制组，不是 Giztest 文档公开支持的模式。

额外的 PTT `input_sent` 场景在已有部分定稿、但音频终止仍在排空时发送下一轮 BOS，要求旧 History route 收尾后，新一轮得到正确回复。PTT 协议夹具在 audio EOS 前发布 definite 文本，并在 final marker 后 350 ms 确认结束。

realtime 保留 session 的重复快照用例通过真实 SAUC WebSocket 在定稿后再次返回相同的纯文本，要求它不打开新转写轮次或取消当前回复。夹具计数确认三次重复快照实际发送，开场和后两轮仍分别检查正确回复与模型输入顺序。ASR contract 同时保留新 interim 和同词新 utterance 的正向对照。

Docker contract 层还检查 producer epoch、AudioDock 对 epoch 的保留、旧回复不能
解除首包 deadline、re-arm 的旧 ID 错误 EOS，以及 PTT 中断统计。同时验证 control/audio EOS 两种顺序、被替换 ASR 输入的音频与转写 EOS、最终发送已完成但 session 同时结束的并发顺序，以及 input 先于 output 的关闭进度。GizTunnel 回归在真实 WebRTC service channel 上填满逻辑 Opus 接收队列，验证 RPC 类请求／响应仍可完成，消费恢复后继续接收音频；其他 direct packet 的溢出失败边界保持原样。传输层同时执行
原生音频 History 与连续播讲回归；epoch metadata 本身只在进程内传递，不把 wire
输出当作 epoch identity 的直接验证。

runner 使用内部 Docker 网络、只读 source/module cache 和独立 build cache，退出时
清理本次容器与网络。镜像 identity、架构、源码 hash、Go JSON 结果及各 Giztest
协议 fixture 的临时 SQLite 与音频文件使用容器 tmpfs，编译产物与报告仍写入各自的磁盘目录。运行测试二进制时单独将 `GOTMPDIR` 指向 tmpfs 根目录，编译继续使用磁盘工作目录；transport 测试会验证 `testing.TempDir()` 位于该根目录内。这不改变真实服务栈的 PostgreSQL/TiKV 存储。报告保存在 `.testbench/audio-turn-ownership-*/reports/`。
The standard `tests/gizclaw-e2e/run_tests.sh` entry point executes this Docker
lane locally. Ordinary CI keeps the native contract and transport regressions
in the Go and race suites. Test commands, timeouts and assertions remain owned
by the local entrypoint. The standard full local entry point continues with
real Provider suites; retain their evidence separately from the deterministic
fixtures.

## 连续播讲与逐段 History Giztest

在仓库根目录执行：

```sh
go test ./cmd/internal/server -run '^TestContinuousPodcastGiztest$' -count=1 -timeout=150s
```

测试启动临时 SQLite Server、Edge 和真实 WebRTC 连接，通过生产 Eino、MiniMax
LLM/TTS adapter、AudioDock、Workspace History 和 Go Giztest CLI，执行
`tests/gizclaw-e2e/testdata/continuous-podcast/continuous.giztest.yaml`。本地确定性
HTTP SSE 与 WebSocket 夹具替代远端模型和语音服务，无需外部凭据或 Docker。

场景包含 21 个步骤、6 个 parallel 子步骤和 3 个清理步骤。持续播放期间要求只有
一条播放流、音频 pacing 无 underrun、History 持续增加且每条只有一段生成文本，
并分别下载两段 History 的音频。后续验证模型与 TTS I/O 正在进行时被打断、停止后
恢复原主题、播讲中切换主题及再次恢复。两次 History 进度查询之间继续接收一段音频，
验证实际交付后的记录增加，不把未被消费的生成预读当成 History。夹具还检查 continuation
没有新增用户输入，生成次数超过单次 Graph step budget，模型上下文中的本轮 assistant 段数不超过 8。

默认报告随临时目录清理；设置 `GIZCLAW_TEST_PODCAST_GIZTEST_EVIDENCE` 可保留
`podcast.giztest.json` 和 `runner.log`。测试结束清理 Workspace、Peer 和本地服务。
这项测试验证本地协议与运行链，不代替真实云 Provider、物理设备或部署验收。

真实 Provider 验收使用 `TestContinuousPodcastLiveGiztest` 和同目录的
`live.giztest.yaml`。先通过 `tests/gizclaw-e2e/setup/credentials.sh` 的
`require_gizclaw_e2e_credentials` 加载 `GIZCLAW_E2E_VOLC_ARK_API_KEY`、
`GIZCLAW_E2E_DOUBAO_APP_ID`、`GIZCLAW_E2E_DOUBAO_API_KEY`，再显式执行：

```sh
GIZCLAW_TEST_PODCAST_LIVE_WORKFLOW=/path/to/raids/examples/podcast/eino.yaml \
GIZCLAW_TEST_PODCAST_LIVE_EVIDENCE="$(mktemp -d)" \
  go test -tags=gizclaw_provider_e2e ./cmd/internal/server \
  -run '^TestContinuousPodcastLiveGiztest$' -count=1 -timeout=12m -v
```

该测试原样加载给定播客 Graph 与 prompt，绑定豆包 2.1 Lite 和清新女声 2.0，
通过临时 Server/Edge/WebRTC 运行 20 个步骤、8 个 parallel 子步骤及停止清理。
观察初始连续播讲 100 秒，并验证暂停、恢复原主题、播讲中切换火星主题和恢复新主题。
透明 Ark observer 只转发真实响应；验收将每条 Agent History 与一条尚未匹配的
真实模型生成文本核对，允许被打断段保留已交付前缀，并要求模型与 TTS 均有正数用量。
报告包含原始 Graph/document hash、模型回复、完整 Workspace History、匹配计数、
两段 Ogg 音频、Provider 用量和 Workspace/Peer 清理结果。真实调用会计费，套件只在
本地显式运行，不进入 CI；报告、凭据与日志不得提交。它不验证实物设备或部署。

## 多角色音频确定性 Giztest

```sh
go test ./cmd/internal/commands/giztest -run '^Test(EinoMultiVoiceGiztest|MixedProviderSpeakerVoicesGiztest|EinoBranchMultiVoiceGiztest|MultiRole.*)$' -count=1
```

套件共享 `voice_fixture_test.go` 的 fake provider，保留真实 Eino Factory、
AudioDock、Go Giztest runner 和 CLI 接收逻辑。无需外部网络、凭据或 Docker。
Ordinary Go and race CI runs this suite after building Console assets.

- `eino-voices/multi-turn.giztest.yaml` 执行四轮 Eino，Starlark selector 为每轮回复加上
  `【speaker】` 标记，经 `speaker_voices` 选择音色；
  `multi-role-voices/multi-turn.giztest.yaml` 在同一 invocation 执行 fox、bird、owl、bear、
  unknown（default 回落）、bear、bear、fox 八轮。Eino 的四个发布节点使用
  `node_voices`，每轮使用不同的确定性音频摘要，连续同角色也能发现上一轮音频被复用。
- 每轮 `audio_integrity/sha256` 验证包内容和顺序；`streams=1`、`max_active=1`、
  `open=0`、`violations=0` 验证 BOS/EOS、无交错和无晚到数据。整个会话另保留 ownership，
  并检查 TTS 调用次数及正常多轮中最多一个活跃调用。
- `TestMixedProviderSpeakerVoicesGiztest` 运行 `eino-voices/mixed-providers` 与
  `multi-role-voices/mixed-providers`（Eino），经 AgentHost 并启用 Workspace History 执行一轮回复：旁白 Voice 原生返回 Ogg/Opus，`【fox】` Voice 原生返回 MP3。要求文字与音频
  EOS、`streams=1`，且两段合为一个 `audio/ogg` 流的摘要正确；同时检查每个 Voice 都被请求
  `format=ogg_opus`，History 保存回复文字并按顺序保存两段的 Opus packet。`ignore-format`
  故障保留 MP3 输出，必须被 AudioDock 的音频 MIME 混用错误拒绝。
- `audio_pacing` 要求 40 个 20 ms 包、最大间隔 150 ms、500 ms 预缓冲下无欠载且最低
  缓冲非负。两种 workflow 的 `long-reply.giztest.yaml` 使用超过 2 KB 的文本和 160 包
  音频，fake TTS 以 15/25/20 ms 周期注入可重复抖动；900 ms stall 必须被拒绝。
- `TestMultiRoleVoiceModesGiztest` 使用真实 Opus 输入包和 fake ASR，分别执行
  push-to-talk（输入 EOS 后转写）与 realtime（输入流保持打开时输出最终转写）。
  夹具只验证 provider 边界和模式 wiring，不评价真实 ASR/VAD。
- `TestMultiRoleVoiceInterrupt` 对两个 workflow、两种模式均在收到 A 的第 8 包且 TTS
  仍活跃时发送 B。按 StreamID 和 MIME route 同时跟踪 text/plain 与 audio/opus：
  接受 B 前要求 A 两条路由均以 interrupted EOS 结束，B 两条路由均须正常 EOS；
  B 开始后收到 A 的任一类型 chunk（含空 chunk 和 EOS）即失败。另验证 A 音频合法前缀、
  B 完整 40 包及正确摘要、跨角色无 overlap。
  `TestMultiRoleVoiceInterruptAssertions` 独立拒绝 A text 缺中断 EOS、B 开始后晚到
  A text、B text 未 EOS，并保留完整双路由生命周期的正例。
- 故障测试拒绝 wrong voice、interleave、stall 和截断未 EOS。截断由 AudioDock 的
  `TTS ended without EOS` 终止错误拒绝。独立的 `TestMultiRoleVoiceAssertions` 用
  原始包轨迹分别验证摘要、最大活跃流、未闭合流和晚到包断言，以及 150/151 ms 包间隔、
  500/501 ms 缓冲边界，避免一种断言失败掩盖其他断言失效。

快速输入与中途打断共用上述测试：新输入 BOS 取代旧回复是 AudioDock/Eino 的
barge-in 契约。测试正向断言 A 的合法前缀和双路由中断 EOS、B 完整 40/40 包及
双路由正常 EOS、B 开始后无 A chunk，以及 `max_active=1`，不另设重复场景。
此 provider 边界套件不替代真实音色识别、Server/Edge/WebRTC pacing 或设备播放验收。

## Monitor API giztest

```sh
bash tests/gizclaw-e2e/run_monitor_tests.sh
```

需要 Docker、Node/npm 和 Python 3；默认使用当前 Docker 架构的 `gizclaw-go:linux-<arch>-cn-base`，缺失时从 `build/gizclaw/Dockerfile.cn.base` 构建。可用 `GIZCLAW_E2E_DOCKER_BASE_IMAGE` 指定基础镜像。Go module 和编译缓存使用独立 Docker volume，可用 `GIZCLAW_MONITOR_MODCACHE` 和 `GIZCLAW_MONITOR_BUILDCACHE` 指定 volume 名或绝对路径。

入口自动生成身份，启动独立 Server/Edge，准备 Workflow，然后运行 `tests/gizclaw-e2e/giztest/server.monitor.*.giztest.yaml`：

- authorization：runtime 调试权限与撤销、错误输入。
- history：真实 WebRTC 文本会话入库，Workspace 查询、搜索、分页及跨 Peer 隔离。
- logs：真实 HTTP completion 日志持久化查询、分页、游标绑定，以及每页的 `runtime_version` 和 `build_commit`。
- audio：预置 Ogg 历史资产的认证下载，以及未授权和缺失资产。
- node：独立 Monitor Token 认证、拒绝设备公钥，以及当前节点指标。

日志场景声明 16 路任务，每路连接两台设备。入口在串行 API 集合之外，还会以 16 路并发
执行同一份日志场景。每台设备都必须完成注册，在日志查询和清理前仍在线并能读取已经
持久化的来源地址。

测试使用 SQLite、文件资产 Store 和无需外部模型的脚本 Workflow。Server 数据与音频夹具
共用本 Compose project 的 Docker volume，底层为有界的 256 MiB tmpfs，仅由该入口加载
`docker/compose.monitor-runtime.yaml` 启用。初始化、全部运行服务与私有数据卷使用调用者的
UID/GID。其他复用 `docker/compose.monitor.yaml` 的入口保留宿主数据目录及重启持久性。
配置与报告保留在宿主机，数据库提交不依赖宿主共享文件系统的延迟。该 lane 验证 API 与连接行为，不验收
磁盘性能或容器删除后的持久性。音频素材由测试工具写入真实 History/Asset Store，不代表
完成了外部 TTS 合成测试。结束后删除临时运行数据、共享数据卷和容器，报告留在
`.testbench/monitor-*/reports/`。不读取云端 E2E 凭证，也不验证云端 TLS IAM 权限。

### Terraform provider

`bash tests/integration/terraform/run_tests.sh` 用共享 workspace fixture 启动隔离的真实 Server，不需要模型或 provider 凭据，只需要 `PATH` 上的 `terraform` CLI（或由 `GIZCLAW_E2E_TERRAFORM` 指定）。入口以 `CGO_ENABLED=0` 构建 `terraform-provider-gizclaw` 并放入 filesystem mirror，通过 `provider_installation` 执行 `terraform init`。Server 上的资源用 `gizclaw admin show` 检查。包含两个测试：

- `TestTerraformProviderAppliesCatalogSelection` 用 `gizclaw_catalog` 解析 `tests/integration/terraform/testdata` 下的分层 fixture，并用 `gizclaw_resource` apply 选中的资源。它检查 override 优先级、未选中条目、raid tester、`overridden_ids` 与 `raids`，再验证无变化的 refresh plan、修改 catalog、移出选择集后的删除以及 `terraform destroy`。
- `TestTerraformProviderResourceLifecycle` 为每种可由 Admin apply 的 kind 各管理一个资源：Credential、六种 provider Tenant、Model、Voice、MemoryLayout、Workflow、Tool、Firmware、RuntimeProfile、RegistrationToken、Contact、Friend、FriendGroup、FriendGroupMember 与 FriendGroupInviteToken。每种 kind 都经过创建、更新、无变化的 refresh 与 import。refresh 必须发现带外修改和带外删除，由 apply 恢复；Server 从不返回的 Credential spec 保持配置值。测试还覆盖 `input_revision`、显式 `api_version`、修改 `resource_id` 触发替换、环境变量占位符展开与缺失变量、provider 与 Server 两侧的拒绝、Server 重启、幂等 destroy、版本 0 state 升级，以及 Server 停止时的 `gizclaw_catalog`。

测试给 Server 配置一个占位 SFU URL，使 Friend 与 Friend Group 能绑定 Room 身份，该地址没有服务监听。Workspace 归 Peer 所有，只检查 Admin 拒绝。`endpoint` 覆盖要求 https，不在此处验证。The `Terraform Provider Integration` CI job runs this entrypoint natively without Docker; the full local gate also runs it.

### GNSS reporting invoke Giztest

`bash tests/gizclaw-e2e/run_gnss_reporting_tests.sh` 构建 Go、JavaScript、C 与原生 Flutter
runner，并在临时 SQLite、真实 Server/Edge 与 WebRTC 上执行五个
`server.device.gnss.reporting.*` 场景。每个 runner 必须执行全部 44 个正常步骤和 6 个 cleanup
步骤；缺少 runner、跳过步骤或清理失败均失败。普通 Go 测试执行 Go lane。

场景验证 true/false 与重复 set、按 API Key owner 转发到不同设备、返回设备实际提供的值、
缺少或非法 boolean 在反向 RPC 前拒绝、未实现的过程、设备拒绝与响应缺少 `enabled`。
`client_rpc` 只模拟设备返回值，真实 SDK 负责编码和传输，真实 Server 执行鉴权与响应校验；
设备的默认值、持久化与真实定位启停仍由固件拥有。

单独执行 Go lane：

```sh
go test ./cmd/internal/server -run '^TestGNSSReportingGiztestGo$' -count=1
```

### Audioplayer Giztest

`bash tests/gizclaw-e2e/run_audioplayer_tests.sh` 启动隔离的真实 Server 和 Edge，以 SQLite 保存 runtime，不需要模型或 provider 凭据。入口执行六个 `server.device.audioplayer.*` 场景，退出时清理容器与临时身份；报告保留在 ignored `.testbench` 目录。Run this Docker entrypoint explicitly on the local host, outside ordinary CI.

脚本化设备 provider 验证 HTTP 授权、校验、反向 RPC、列表 contract 和快照投影，不下载或播放音乐。五个控制场景由 Go、JavaScript、Flutter、C runner 支持。独立 `telemetry` step 的 `frame` 使用 protobuf JSON，由 Go SDK 经真实 packet channel 发送；其他 runner 明确跳过此 operation。发送成功不表示落库：telemetry 场景轮询 `server.status.get`，再通过 HTTP status 验证进度、错误、旧报告保护和 OTA 共存。此处不新增 Dart telemetry transport，也不代表真机播放验收。

### 初始 RTP/BOS 竞争回归

`bash tests/gizclaw-e2e/run_rtp_bos_tests.sh` 在本机隔离 Docker internal 网络运行
真实 Server、Edge 和 Go Giztest 接收器，使用临时身份和 SQLite，不读取 provider
凭据。`testdata/rtp-bos/` 的 build overlay 提供确定性 ASR/TTS，TTS 将 BOS 与首帧
合并；接收端 overlay 将音频 BOS 处理延后 200 ms，RTP 读取继续运行。场景验证
完整音频、BOS/EOS、单 active stream、零完整性违规和包间隔。
Run this Docker entrypoint locally; reports remain under
`.testbench/rtp-bos-*/reports/`. This is not a cloud model performance or
physical device acceptance test.

## 本地慢 TTS 回归

`bash tests/gizclaw-e2e/run_slow_tts_tests.sh` 在 internal Docker 网络中运行真实
Server、Edge 和 Go Peer，使用临时身份和 SQLite，不读取 provider 凭据。
Go build overlay 只替换 peergenx 的默认 provider builder；Workflow factory、
AudioDock、AgentHost、WebRTC、首响应计时与音频接收器均使用被测源码。
替身 ASR 从输入音频生成固定 transcript，TTS 启动等待 12 秒后声明空音频 BOS，
合成等待 200 毫秒，
再输出 80 个有效的 20 毫秒 Opus 音频帧。延迟受 context 取消约束。

`slow-tts.*.giztest.yaml` 覆盖 Eino push-to-talk、Eino realtime 和 Eino sequential realtime。
`first_response` 步骤保持 2 秒首文本期限；使用相同 Workflow 的独立 Peer 检查 text/audio EOS、非空音频、
无重叠和播放节拍。Realtime 在保留的 session 中连续发起输入，覆盖旧 TTS 启动期间的换轮。
Run this Docker suite explicitly on the local host. The standard provider-backed
runner excludes these dedicated fixtures.
报告保留在 `.testbench/slow-tts-*/reports/`，退出时清理容器、镜像和临时运行状态。

### 客户端结束与输出确认回归

`bash tests/gizclaw-e2e/run_observer_lifecycle_tests.sh` 在本地 internal Docker 网络启动真实 Server、Edge 和 Go Giztest，使用临时 Peer identity、SQLite 和确定性流式 Generator/ASR/TTS。首响应后关闭与换轮的相同文档连续执行三轮，另行覆盖保留实时流后的断连重连、重复 `server.run.stop`、活动 Workspace 删除及 Peer 删除。正常完成的对照检查 text/audio EOS 和已交付的 Workspace History。

测试构建只通过 overlay 替换 provider、记录完整测试公钥并将原生 profiler 周期缩短为 2 秒；流处理和 RPC 生命周期使用被测实现。测试配置将 pending-deletion scan 设置为 1 秒，以检查异步本地清理完成。报告校验 goroutine/heap/allocs manifest 的大小与 SHA-256，检查任务结束及延后采样中的 Eino observer/execute 等待，记录总协程数，并按测试公钥关联 SQLite Workspace、graph state 与 retirement marker。Mem0、PostgreSQL、Redis、全部文件对象及 Peer-run 行物理回收不在这条 lane 的验收范围。

报告和身份映射保留在权限受限的 ignored `.testbench/observer-lifecycle-*/reports/`，退出时清理该 project 的容器、镜像和临时运行状态。它不读取线上 provider 凭据。

### 说话人分段回归

确定性测试使用可区分的 Opus 音色，验证单轮五段的完整音频摘要顺序、文字剥离、单流与 `audio_pacing.underruns=0`。Docker 入口在内部隔离网络启动本地 Server/Edge，使用仅测试构建的 provider overlay，分别运行 两种 Eino Graph；无需凭据，结束后清理容器，报告保留于 `.testbench/speaker-segments-*/reports/`。The native Go regression runs in ordinary Go and race CI; run the Docker gate explicitly on the local host.

```sh
go test ./cmd/internal/commands/giztest -run '^TestSpeakerSegmentsGiztest$' -count=1
bash tests/gizclaw-e2e/run_speaker_segment_tests.sh
```

标准 provider-backed Giztest 阶段还使用真实凭据运行 `eino-speaker-voices.text-roundtrip` 与 `eino-speaker-sequence.text-roundtrip`：真实 LLM 复述带标记的剧本，Volc TTS 以 `narrator`、`assistant-voice`、`story-bird` 三个别名朗读。场景断言已配置标记被剥离、未知标记保留，音频为单流、无违规且 `audio_pacing.underruns=0`，并通过 ASR 确认各段内容按顺序播出。在已启动的 Docker 栈上可单独运行：

```sh
tests/gizclaw-e2e/testdata/bin/gizclaw test run \
  tests/gizclaw-e2e/giztest/eino-speaker-voices.text-roundtrip.giztest.yaml \
  tests/gizclaw-e2e/giztest/eino-speaker-sequence.text-roundtrip.giztest.yaml --parallel 2
```

该阶段还运行 `eino-mixed-provider-voices.text-roundtrip` 与 `eino-mixed-speaker-sequence.text-roundtrip`：旁白为 Volc `narrator` Voice，`【弟弟】` 为 MiniMax CN 系统音色 `minimax-boy`（`speech-2.6-turbo`，不覆盖 `provider_data.format`），因此同一回复混用了默认格式不同的两家 provider。场景检查 MiniMax Voice 能用测试账号合成，回复以文字与音频 EOS 结束且为单个音频流（`streams=1`、`max_active=1`、`open=0`、`violations=0`），ASR 按顺序听到各段，并且 Workspace History 将该回复保存为可回放 agent entry。History 查询显式使用倒序；Go runner 自动解包 protobuf 的 `value`，断言路径为 `/available`、`/items/0/type`、`/items/0/replay_available` 和 `/items/0/text`。三段剧本保留 20 KB 音频下限；转写用 `森林.*苹果.*日出` 检查内容顺序，容许 ASR 标点差异，不要求逐字一致。此场景不对真实 provider 的播放欠载设门槛。JS、C 与 Flutter runner 和单 provider 先例一样明确跳过这些音频文档。它们需要 `tests/gizclaw-e2e/.env` 中的 MiniMax CN 凭据；`minimax-cn` tenant 使用 `https://api.minimaxi.com`。在已启动的 Docker 栈上可单独运行：

```sh
tests/gizclaw-e2e/testdata/bin/gizclaw test run \
  tests/gizclaw-e2e/giztest/eino-mixed-provider-voices.text-roundtrip.giztest.yaml \
  tests/gizclaw-e2e/giztest/eino-mixed-speaker-sequence.text-roundtrip.giztest.yaml --parallel 2
```

该阶段还运行三个语速场景。`server.run.workspace.reload.tts-speech-rate` 之外的 RPC 契约由 `server.run.workspace.reload` 覆盖：它在 `reload-with-options` 中带上 `tts_speech_rate_percent: 80`，再用 `server.workspace.get` 确认参数已保存，因此 JS、C 与 Flutter runner 也会执行这段编解码。`eino-voice-assistant.tts-speech-rate` 覆盖存储、越界拒绝（`INVALID_ARGUMENT`）和带语速的真实回复；`dashscope-realtime-conversation.tts-speech-rate` 覆盖没有原生语速的 provider 由 transformer 做时间伸缩后仍能出声。

`eino-mixed-provider-voices.tts-speech-rate` 验证语速真的生效：两个同样绑定 `eino-mixed-provider-voices` 的 Workspace 读同一段脚本，默认语速的回复断言音频包数在 700..1400（每包 20 ms，约 14..28 秒），设为 60% 的 Workspace 断言至少 1600 包（约 32 秒）。Volc 旁白与 MiniMax 角色音色都会变慢。该场景同样被 JS、C 与 Flutter runner 跳过：

```sh
tests/gizclaw-e2e/testdata/bin/gizclaw test run \
  tests/gizclaw-e2e/giztest/eino-mixed-provider-voices.tts-speech-rate.giztest.yaml
```

安全围栏离线测试覆盖参数、RPC、Profile SQL/revision 和各 driver 的注入。E2E RuntimeProfile fixture 定义 `alpha`、`bravo`、`charlie`、`delta` 四个独立完整 prompt。`server.workspace.safety-fence.roundtrip.giztest.yaml` 验证 RPC 档位发现、未选档时 reload 成功、自定义 ID 往返和格式错误；`server.device.runtime_profile.get.giztest.yaml` 验证 HTTP 档位发现且不暴露 prompt；`server.workspace.safety-fence.missing-profile.giztest.yaml` 验证 Profile 未定义 `child` 时 reload 明确失败；`sfu.workspace.switch.giztest.yaml` 验证合法 ID no-op。Admin put 400 在 Workspace Go 测试中验证：Giztest 的临时 Peer 连接不具备 Admin HTTP 权限。五个 `safety-fence-*.giztest.yaml` 场景分别覆盖 Eino 和三个 Realtime driver 的显式 prompt 注入。

在线运行这九个场景使用专用的最小资源清单 `testdata/resources/safety-fence/` 和隔离 Docker project，需提供标准 E2E provider 凭据：

```sh
GIZCLAW_E2E_CREDENTIAL_FILE=tests/gizclaw-e2e/.env \
  bash tests/gizclaw-e2e/run_safety_fence_tests.sh
```

脚本输出 RPC、provider、HTTP、SFU 四份 JSON 报告到 `tests/gizclaw-e2e/.testbench/`，退出时按 project 清理容器和临时凭据环境文件。专用入口只选取这九个场景依赖的资源，不启动标准全量资源清单。离线解析不证明真实 provider 的效果。


Quota 的协议、RuntimeProfile 配置与 Docker fixture 验证见 [Quota](/zh/developing/api/http/quota).

Quota Docker lane 还验证完整的 HTTP chat/Responses 拒绝 envelope，以及 SDK 经 Edge/Server 的真实 Workspace dialogue。Eino helper 验证明确到期的错误 EOS、准确公开字段、response identity 和拒绝时没有 provider I/O；hook 故障、响应无效和缓存变旧的场景验证 speech、HTTP chat/Responses 与 Workspace dialogue 继续完成。这些确定性协议 fixture 不代表真实云端 provider 或硬件资格验证。

## Profile Tool alias 验收

```sh
GIZCLAW_RUNTIME_TOOL_CREDENTIAL_FILE=/secure/gizclaw.env \
  bash tests/gizclaw-e2e/run_runtime_tool_tests.sh
```

独立 Compose project 启动真实 Server、Edge、Admin seed 和 Go Giztest Peer。凭据文件只在
runner 进程中读取 `GIZCLAW_VOLC_ARK_API_KEY`，通过环境传给 seed；真实凭据与 SQLite
运行状态不写入报告。设备测试 Peer 实现真实 MHS 与 ClientTool protobuf handlers，
不代表物理硬件验收。真实模型是 `doubao-seed-2-1-lite-260915`，thinking disabled，
temperature 省略，max_tokens 2048。

该入口只为自己的测试 Server 容器设置 `223.5.5.5` 和 `119.29.29.29` 作为外部 DNS
转发地址，Docker 内部服务名仍由项目网络解析；不修改宿主机、共享 Docker 或生产配置。
报告仍把 DNS、连接与 Provider 失败保留为 FAIL，不能用解析配置或重跑覆盖原失败回执。

`client_rpc.response.instances` 安装有状态 MHS 实例；`audio_player` 安装真实协议的测试
播放列表/播放器；`run_workspace` 安装调用现有 Server Workspace selection 的程序。
这些是设备实现，不是模型替身。明确 `--evidence full` 时，Go runner 保存实际用户输入、
模型回复和安全的 Tool catalog 投影。带 `/requests` 断言的 provider 还保存实际解码的
id/hwd、程序 enum、参数及接收时间；未要求请求记录时不保存参数。对副作用使用 `/calls`
的精确断言，不能只用 `expect_calls` 的至少一次等待。模型澄清必须由前一个真实 turn 生成。

本 lane 的报告在 `.testbench/runtime-tools-*/reports/`。每次失败都会保留，不自动选择
成功重跑；脚本非零、缺失任务、FAIL 和 SKIP 均不构成完整验收通过。确定性协议、目录与
权限回归和真实模型层的结果分别记录，直连 Server 诊断不能替代 Edge 链路验收。

此入口默认编译 428 个原生文档：80 个业务话语与20组多轮对话，另有随机结果、真实长历史、
区域灯选择和跨设备意图负对照；每组覆盖10/30/60/100工具并重复3次，合计1280任务，
含确定性合同文档、真实外部 HTTP 回显和两个基础探针。每个文档用独立 Profile，允许3个并行任务。
`GIZCLAW_RUNTIME_TOOL_CASE_FILTER`、`GIZCLAW_RUNTIME_TOOL_REPEAT` 和
`GIZCLAW_RUNTIME_TOOL_SMOKE_ONLY` 仅用于明确标记的诊断子集，不能代替完整矩阵。

没有变更动作的轮次由另一个真实模型 Peer 检查虚假的变更完成声明；裁判的误判也保留为
失败，需人工核对原始回复与调用记录。`client_rpc.observe_only: true` 只读取已收到的计数，
不等待或断言调用次数，不能同时配置 response 或 expect_calls；finally 只允许这种观察形式，
用于即使主断言失败也保存协议回执。它不注册新的设备 handler。
若容器中断而没有生成 giztest.json，报告仍标记 FAIL，全部预期任务记为结果未知的 missing；不伪造运行、失败动作或延迟指标。

报告保留 inputs、源代码 patch、编译前后源文件哈希、二进制哈希、giztest.json、summary.json
与 report.html。参数与目标正确率按实际用户轮次对齐后的解码请求独立计算；动作指标只统计
变更请求，读调用由原生断言另行核对。就绪时间测量用户轮开始至设备收到完整
合法请求，包含传输时间。失败文档可能在后续轮次前结束，未执行轮次单独计数。历史上下文
不复制实验里的脚本 assistant；历史中已齐全的真实执行指令另计动作，实验中只“准备”执行
的场景在原生用户轮显式说明暂不执行。焦点场景通过真实 Profile 目录显示元数据更新建模，
不能声称已提供产品 UI 焦点 API。音乐测试验证协议状态，不能声称音频已经实际播放。

程序切换 fixture 使用独立的真实 Workflow/Workspace 标识与各自程序 system 内容。
`run_workspace` handler 调用 Server selection 并返回 ACK；断言先核对参数、enum 和次数，
再显式 reload，确认 selected/active Workspace 及 `RUNNING`。ACK 本身仍不证明 reload
已提交，也不证明物理设备内容播放或 kickoff 的完整用户体验。HTTP 合同场景验证绑定、
换绑、禁用和删除后的目录状态；G02 另实际调用外部 HTTPS 回显服务，固定私有 header
携带随机值且用户输入不提供它，由最终模型回复核对服务实际返回值。调用前撤权另有
Go 回归，不能把 HTTP 正向成功扩展为所有 provider 或凭据撤权都已通过 Docker。

业务 Workflow binding 启用 `verification_model`，主模型仍生成原生调用与澄清；独立
模型检查变更候选、固定目标 MHS 读取和最终回复，拒绝时最多纠正两次。报告中的完整参数就绪时间包含
这些执行前请求与纠正成本；最终文本因回复检查暂存，不能与未启用校验时的首 chunk
延迟混称。语义检查自身的误判、耗尽与 provider/session 错误都保留为失败。

G03 通过真实 owner API key 发送 `device.reboot`，核对设备收到 enum 4 与准确的 protobuf JSON 参数。Server 进入重启后的不可用状态，目录与 HTTP 写入均拒绝当前设备；同一 Profile 的另一 Peer 仍可用，但两台设备的写计数必须为零。该场景验证 Server 的重启转换与 owner 隔离，不操作物理硬件。

G04 为 100 个真实可用目录项分别配置 800 字节说明，确保 protobuf 响应超过单帧上限，再核对完整目录、说明与 availability。Go Giztest 普通 RPC 接受标准续帧 envelope，要求 EOS，并限制完整 envelope 为 16 个最大帧；截断、混合编码和超限均失败。

G05 直接通过 owner API key 顺序播放索引 0→1→0，逐次核对设备收到 enum 14、有效索引与累计调用次数。G06 先由真实模型完成一次播放，再执行两次同 owner 的 HTTP 播放，验证对话后的设备通道继续可用。Go SDK 的 inbound unary RPC 在成功和失败路径都释放请求通道；每个请求仍使用独立通道。

本轮未配置默认焦点时，原生夹具在主灯与屏幕目录说明中明确保留“没有默认目标”的配置事实；配置焦点时也明确标记其他对象不是默认对象。目录文字不创建新的用户授权，已明确的待补目标仍优先。

此泳道同时对 runner、业务输入与 Monitor 模板取源码哈希；初始化后的私钥配置不进入报告。Server 运行时 profile 使用独立 ObjectStore，每五分钟采集，并在清理临时状态前保存。Server/Edge 容器日志各保留最多 256 MiB，控制夹具最多 32 MiB，避免默认日志轮转过早丢失失败时间线。Profile 与日志仅辅助定位，不能代替任务回执或证明通过。


## Lua 应用 Giztest simulator

Go Giztest 的 `client_rpc.response.lua_apps` 安装有状态的设备 simulator，四个操作共用同一份状态。配置字段为 `capacity_bytes`（0–64 MiB 的包文件及更新暂存预算）、`installed`（预置的已安装应用目录）和可选 `packages`（HTTP(S) URL 到 base64 编码的真实 `.lua-app.tar.zlib` archive）。预置目录不模拟内置固件文件；容量预算由本次动态安装的包文件消耗。未配置 URL fixture 时，simulator 使用 HTTP(S) GET，跟随至多 10 次同样受校验的 HTTP(S) redirect，并传播请求取消。两种合法 data URL 按块解码后进入同一个包校验器，编码后含前缀最多 256 KiB。

Simulator 分块解压 zlib，解析 USTAR，核对 manifest、文件大小和 SHA-256，拒绝路径穿越、链接、重复文件、截断和尾随数据。容量不足时返回 `UNIMPLEMENTED`，旧版本与目录保持不变。安装成功后的 `list` 查询读取真实 simulator 状态；`uninstall` 移除目录和文件并回收容量；`run` 校验应用存在并记录实际字符串参数，不执行 Lua VM。请求记录仅在 `/requests` 断言需要时开启，沿用普通 Giztest evidence contract。

以下 Go lane 用隔离的 Docker Server、Edge 和真实 WebRTC Peer 验证安装、查询、启动、空间不足、不支持、未安装 ID 和参数拒绝，不需要模型凭据：

```sh
bash tests/gizclaw-e2e/run_lua_app_tests.sh
```

卸载场景 `server.device.lua_app.uninstall` 验证安装后删除、重复卸载、空目录、启动返回 404、非法 ID 在 Server 拦截，以及重新安装。该套件使用设备模拟器；真实 GizOS 存储、用户数据和预装隐藏由跨仓库验收脚本及 GizOS Host/设备 E2E 验证。


场景位于 `tests/gizclaw-e2e/testdata/lua-app/`，simulator 属于 Go runner。Go、JavaScript、Flutter 与 C SDK 另有 protobuf/handler 回归；simulator 和 SDK 通过不代表物理设备已下载、运行游戏。

真实对话用例 `LUA01` 通过现有 Runtime Tool lane 执行“我要玩俄罗斯方块，单人模式、简单难度”，要求模型先查询应用，且仅发出一次 `lua.app.run`，实际参数必须是 `app_id=tetris`、`mode=single`、`difficulty=easy`：

```sh
GIZCLAW_RUNTIME_TOOL_CASE_FILTER=LUA01 GIZCLAW_RUNTIME_TOOL_REPEAT=1 \
  bash tests/gizclaw-e2e/run_runtime_tool_tests.sh
```

该命令需要现有 Runtime Tool 凭据，保留真实模型回复与设备接收回执；结果属于指定子集，不代表完整 Runtime Tool 压力矩阵。


### Lua App Binary 跨仓库验收

`tests/gizclaw-e2e/lua-app/verify_install.py` 对已启动的 GizOS host 经真实 Server/Edge 执行模型无关的验收。它只调用 HTTP/RPC，并读取 GizOS 提供的存档探针；包解析、安装、目录、用户存档和 entry/首帧 golden 的实现与断言由 GizOS 拥有。协议单测中的 byte sink 不代表安装验收。

使用 GizOS 打包器生成超过 65535 字节的真实 `.lua-app.tar.zlib`，让 host 的 HTTP(S) fixture 可访问。通过 `GIZCLAW_LUA_APP_API_KEY` 提供绑定该 host 的 API Key；命令行不携带 Key。`--gizos-probe` 指定 GizOS 提供的只读可执行探针，输出 JSON 的 `app` 和 `userdata_sha256`，启动后还需 `last_run: {app_id, params}` 供脚本核对真实参数；验收前应已有用户存档。`--url` 可重复以覆盖 HTTP 与 HTTPS，`--endpoint` 可重复以分别经过 Server 与 Edge。

```sh
python3 tests/gizclaw-e2e/lua-app/verify_install.py   --endpoint http://127.0.0.1:9820 --endpoint http://127.0.0.1:9821   --package /tmp/gizos-fixtures/neon_burrow.lua-app.tar.zlib   --url http://host-fixture/apps/neon_burrow.lua-app.tar.zlib   --app-id neon_burrow --version 0.1.0 --params '{"mode":"single"}'   --gizos-probe /tmp/gizos-fixtures/probe --receipt /tmp/lua-install-receipt.json
```

脚本验证 URL、两种 data URL、Binary 安装及 list/run 参数，Binary 压缩包最多 512 KiB，超限必须通过 HTTP(S) URL 安装；声明 524289 字节的直推请求应返回 `413 LUA_APP_PACKAGE_TOO_LARGE`。截断、超长、错 SHA 和主动取消后重新读取探针，确认应用及存档保留。data URL 测试样本必须在 256 KiB 编码上限内。GizOS 的探针还应记录收到的 launch params，并在其自身 E2E 校验真实入口与首帧 golden。未启动 GizOS host 或未提供探针时，不把协议测试或旧 Giztest simulator 作为设备安装通过的依据。无 handler 与最终错误映射另由 C/Go/JS/Flutter provider 和 Server HTTP tests 覆盖。

## 原始业务图的真实音频回归

`TestRuntimeProfileAudioGiztests` 是本地显式启动的 provider 测试。先按 `cmd/mem0/config.example.yaml` 启动隔离的真实 Mem0／Pgvector，并提供 Ark、Doubao Speech/Search 与原始 Voice 绑定所需的 MiniMax CN/global 凭据。测试要求 Deploy checkout 含 Raids catalog、H106 Tiga Profile 和原始 Giztest 文档：

```sh
GIZCLAW_TEST_AUDIO_DEPLOY_ROOT=/path/to/deploy \
GIZCLAW_TEST_AUDIO_EVIDENCE="$(mktemp -d)" \
GIZCLAW_TEST_MEM0_ENDPOINT=http://127.0.0.1:8000 \
  go test -tags=gizclaw_provider_e2e ./cmd/internal/server \
  -run '^TestRuntimeProfileAudioGiztests$' -count=1 -timeout=20m -v
```

`GIZCLAW_E2E_MEM0_API_KEY` 用于 Mem0 鉴权。测试通过已认证 Admin HTTP 在临时 SQLite Server 中绑定真实资源；只为本地 Profile 选择原生 Lite Model 和测试 Mem0，读取原始冒险多角色、猜动物、专题与主聊天 Workflow，保持业务图和 prompt。原始 Giztest 经真实 WebRTC 验证两轮语音、文本开场、回复 EOS 与 cleanup。主聊天仍使用 Doubao Realtime，并额外验证同一个 Workflow 外挂 ASR 的 PTT、连续 realtime、打断及下一轮恢复。

证据目录保存原始图和测试文档 SHA-256、各场景报告、透明 Ark／Mem0 观察器的脱敏记录与 provider 用量。观察器转发真实上游响应；所有音频场景使用 Profile 绑定的独立 ASR 并记录实际用量；Ark 观察器验证回复调用成功，聊天 Generator 不追加转写请求。该测试产生真实费用，不进入 CI，也不代表设备或部署验收；报告和日志不得提交。

## 跨 Server 召集通知 Docker 验收

```sh
bash tests/gizclaw-e2e/run_social_ping_tests.sh
```

在仓库根目录运行；不需要 Provider credential。沿用双 Server、双 Edge、共享 Social KV
及 LiveKit 的 Compose harness，使用实际 Go SDK WebRTC 设备客户端。源设备经中继 Edge
接入 Server A，目标经另一台 Edge 接入 Server B，本地目标直连 Server A。
测试覆盖本地直推、跨 Server 好友与混合分组召集、延迟 ACK、ACK 计数、离线与超时、
断连替换、普通设备调用内部 RPC 的拒绝、关系权限和共享限流。

`verify_social_ping_evidence.py` 从测试拓扑与服务日志核对中继确实不同于目标 ingress，
并要求同一 request ID 关联源 Server 的 relay、Edge 的 route 与目标 Server 的设备 ACK。
随后 harness 停止两个 Edge 进程，验证在线异机目标有界失败，本地直推仍成功。
测试输出、脱敏服务日志和关联证据写入 ignored 的
`tests/gizclaw-e2e/testdata/multi-server/`；退出时删除该 Compose project 的容器和卷。
这是 Docker 协议客户端验收，不代替物理设备测试或部署验收。

## 跨区域 PendingDeletion 恢复

```sh
bash tests/gizclaw-e2e/run_pending_recovery_tests.sh
```

该独立 Docker lane 从当前源码构建 Server 和测试程序，启动共享 Redis、真实只读副本、两个独立 PostgreSQL 实例与两个独立 Server。每个 PostgreSQL 安装仓库固定版本的 pg_partman，并使用独立的 512 MiB tmpfs 数据目录；Server 使用各自 SQL 与文件对象目录，通过 WebRTC Admin API 触发和观察删除。无需生产配置或 Provider credential。

Run this Docker entrypoint explicitly on the local host, outside ordinary CI.
Server and test containers use the host user's UID/GID so generated state and
assets can be cleaned up on Linux. Ordinary Go and race jobs retain conditional
recovery, paging, shared worker progress, and unchanged failed state after probe
errors, timeouts, cancellation and panics.

验收直接检查 Firmware 投影删除、Workspace 行与对象清理、每个 home 的 failed 自动恢复（不发 operator retry）、超过一页的 backlog 越过异常记录、重复扫描、显式重试、错误／未知 home、真实 Peer 替换、旧计划遗漏 home 数据和活跃／无关区域数据保留。runner 在 SQL owner-binding 删除被真实行锁阻塞后杀死 home Server，确认 running lease 保留，重启后验证过期租约恢复和启动时自动发现持久化的旧 failed；home 停机期间，另一地区保持该 failed 不变。另一个场景断开只读副本复制，验证管理选择与清理仍使用中央 writer。完成条件包含 marker、locator、plan、task 和索引实际消失，以及永久 tombstone、route 和 API Key retired fence 保留。

这是没有 Memory binding 的删除验收；不证明 Mem0 Cloud、VolcMem0 或自托管 Mem0 provider 的删除，也不宣称 Social Workspace 所有区域副本已回收。无法证明这些范围的 Peer 计划必须保留并报告。已有 memory provider lanes 独立验证其 provider contract。运行只操作本次生成的 Compose project；退出时清理容器、卷、测试二进制与配置，日志证据保存在忽略的 `.testbench` 目录。

### 通讯录与日志回归

```sh
bash tests/gizclaw-e2e/run_pending_recovery_tests.sh --log-regressions
```

该模式复用双区域 Docker 夹具，使用真实 Server、PostgreSQL、Redis、WebRTC RPC 和 Admin
transport，不需要云端或模型凭据。它执行共享的 `server.contact.duplicate-phone.giztest.yaml`
与 `server.contact.limit.giztest.yaml`：前者要求新名字加已有号码返回 RPC `ALREADY_EXISTS`，
并在失败清理阶段检查没有写入第二条；后者独立检查八条上限、`RESOURCE_EXHAUSTED`、
拒绝后数量不变及释放名额后重新保存。
`server.contact.duplicate-phone-update.giztest.yaml` 先保存两个不同号码的联系人，
再更新其中一个为另一个已有号码，要求返回 `ALREADY_EXISTS` 且两条记录均保持原样。

Admin 筛选用例使用真实 LogStore/TLS SDK 和本地 HTTP 协议夹具，声明旧顶层 `error_code`
没有索引。level/text 控制查询与现代索引查询必须先读到同一记录，再要求 Admin 结构化筛选
成功。这个夹具复现 provider 的索引拒绝约束，不代表运行了真实火山服务。
另一个用例在 250 ms 扫描间隔下观察四秒，要求未变化的拒绝任务只记录一次告警，
同时确认 failed 状态、失败次数和歧义 Workspace 均保留；此时间配置不是生产扫描频率。

版本用例用非默认构建身份启动两台 Server，逐台比较 `/server-info` 与实际持久化 completion
记录的 `runtime_version`、`build_commit`。Monitor 的共享 Giztest 另外检查日志分页中的字段
非空。所有回归按正确契约断言，断言失败使入口返回非零；失败不能算通过。
Giztest JSON、专项测试输出及脱敏容器日志保留在本次 `.testbench` 目录。
The full local `run_tests.sh` includes this mode and the Monitor Giztests.
These Docker acceptance runs are explicit local validation, outside ordinary CI.
首次构建 PostgreSQL 扩展时，可用 `GIZCLAW_E2E_DEBIAN_MIRROR` 指定 Debian 镜像站根 URL，
例如 `http://mirrors.tuna.tsinghua.edu.cn`。当前固定的基础镜像没有 CA 证书，应使用 HTTP
镜像源。省略时保留基础镜像的 APT 源；APT 签名校验、PostgreSQL 基础镜像及 pg_partman
版本不变。

## 通用设备管理协议 Giztest

原生 SDK 场景失败时，JavaScript 报告保留各 provider 的调用次数和最后 64 个反向 RPC
通道事件，只记录通道 ID、状态和消息字节数，不保存请求或响应内容。Flutter 报告保留
provider 调用次数，并把连接关闭限制在 30 秒内；关闭失败仍使测试失败，同时保留原始步骤错误。
标准 Docker 入口让 JavaScript 和 Flutter 的每个文档使用独立原生进程，同时最多运行四个进程。
每个文档完整执行；进程退出状态与报告必须一致，600 秒的外部进程上限保护原生调用的结束边界。

`tests/integration/sdk/run_device_management_tests.sh` 在临时状态中启动真实 Server/Edge，不需要模型
凭据，连续执行三轮 Go、JavaScript、C、Flutter 协议验收；任一轮失败都会使 lane 失败。
设备管理和 Peer control 的本地 Edge fixture 为 HTTP TCP 与 ICE UDP 选择同一个端口，选择前同时检查两种协议可绑定；TCP 空闲本身不能证明 UDP 也空闲。
标准 `run_tests.sh` full 入口也执行此 lane。需要独立 Modem/NFC manifest 的实例、NFC 控制、
无效响应场景和需要专有签名凭据的 Monitor 场景由这里执行；普通 Docker 栈的 SDK/Provider
阶段运行其共享 Profile 支持的文档。
每轮重新建立连接和 RPC 通道，覆盖原生通道创建时的帧交付边界。`TestDeviceManagementGiztestsGo` 包含：

- `server.device.management.{control,rejected,unsupported,invalid_response,validation}`：所有 11 个
  新增工具的发现、类型参数、明确 false/0、实际响应、错误映射和校验前拒绝；密码 reset 与恢复出厂独立。
- `server.device.mhs.modem.control`、`server.device.mhs.nfc.control` 和
  `server.device.mhs.management.invalid_response`：原字段兼容、unknown/false、实际开关结果、失败读卡缓存与无效响应。
- `server.device.mhs.management.instances`：Go 的有状态实例 fixture 验证多个 Modem/NFC 独立，写一个
  不影响其他实例，卡移开后保留最近尝试。这仍是硬件协议 simulator，不代表真机验收。
- `server.device.telemetry.kv` 、`.limits`、`.bytes`、`.isolation`：嵌套 JSON/null/false/0、HTTP/Runtime/RPC、覆盖/删除、
  迟到重放、重连、64 key 配额、精确 4096-byte frame、1024-byte value、64-byte key、总字节配额及删除墓碑计费。发送后轮询状态，不能把 send 成功当持久化确认。

所有公共控制场景由四种 runner 运行；KV 通过 Go/JS/C 真实 packet channel 发送，Flutter 沿用没有
Telemetry 发送面的边界。有状态 MHS simulator 仅由 Go runner 运行。每个选中的场景必须执行全部
step 和 cleanup；缺 runner、skipped、断言失败或清理失败都会使该验收 lane 失败。SQL 重启持久性、
严格字节边界和跨 Server 管理员签名隔离另由 Runtime/服务端行为回归覆盖。

同一入口还通过 Go 和 JavaScript 执行 `server.device.monitor.signed`。每轮共 Go 14、JavaScript
13、C 12、Flutter 8 个场景，三轮合计 141 场景、2661 步（包含 cleanup）。签名场景每次执行
37 步和 1 个 cleanup：在 debug 始终为 off 时，用真实签名经 Edge 读取概览、状态、Telemetry、
趋势、Workspace、SQL 历史、已保存的 Ogg、设备日志、Wi-Fi、Modem/NFC 和管理工具状态，
并逐项确认公钥 Bearer 被拒绝，覆盖更换凭证、非法签名和 Client 跨目标拒绝。
日志查询后端使用检查目标 owner 的确定性夹具；鉴权、路由、SQLite 历史及资产、metrics 和
设备反向 RPC 使用实际实现。该场景也由普通 `go test ./cmd/internal/server` 执行。

控制台的 loader 和页面回归使用实际 control SDK，在关闭 debug 的 HTTP 边界夹具上验证上述
读取、历史音频播放、凭证更新后的取消与重新读取，以及诊断助手使用当前凭证。
