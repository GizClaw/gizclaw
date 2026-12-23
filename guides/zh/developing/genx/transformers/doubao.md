# Doubao Speech Adapter

Doubao Speech Adapter 将豆包语音协议适配为 `genx.Transformer`，覆盖单向识别、语音生成、实时对话、双工实时对话和语音翻译。

各 Adapter 使用 package-owned typed constructor：

```go
doubaoasr.New(doubaoasr.Config{Client: client})
doubaotts.NewSeedV2(doubaotts.SeedV2Config{Client: client, Speaker: speaker})
doubaotts.NewICLV2(doubaotts.ICLV2Config{Client: client, Speaker: speaker})
doubaoast.New(doubaoast.Config{Client: client})
doubaorealtime.New(doubaorealtime.Config{Client: client, Model: realtimeModel})
doubaorealtimeduplex.New(doubaorealtimeduplex.Config{Client: client, Model: duplexModel})
```

每个 constructor 返回实现 `genx.Transformer` 的具体类型，不接收 Workspace 或 Workflow。Config 只包含已解析的 provider client 和不可变 session option；每次 `Transform` 使用独立 session/WebSocket。Realtime Dialogue 和 Realtime Duplex 都要求显式 `Model`，空字符串或纯空白值会失败，不会使用 SDK 默认值。ASR、TTS、AST 和 Realtime Dialogue 都不接收 Toolkit 配置；Realtime Duplex 的 provider protocol 支持 function-call output continuation，因此属于 agent-capable runtime。

## 能力

| Transformer | 输入与输出 |
| --- | --- |
| `doubaoasr.Transformer` | Audio Stream → transcription Stream。 |
| `doubaotts.SeedV2` | Text Stream → generated audio Stream。 |
| `doubaotts.ICLV2` | Text Stream → ICL voice audio Stream。 |
| `doubaorealtime.Transformer` | 适配豆包 Realtime Dialogue API（`volc.speech.dialog`），显式处理 ASR、Chat、TTS 事件，并支持 Push-to-Talk、连续语音和文本输入。 |
| `doubaorealtimeduplex.Transformer` | 适配独立的 Realtime Duplex API，只处理连续双工音频；使用 transcription、response text/audio、function call 和 response cancel 事件。 |
| `doubaoast.Transformer` | Speech input → translated text/audio Stream。 |

每个 Transformer 的 typed Config 定义稳定配置；调用方通过 `Transform` 的 context 控制单次请求的生命周期。Adapter 必须在内部完成豆包事件、音频格式、usage、终态和错误到 GenX Stream 的转换。

每个 Doubao Transformer 都负责自己创建的 output route 或 MIME channel 的显式生命周期。ASR transcript 与 history audio、TTS audio、AST transcript/translation/history/audio，以及 Realtime transcript/assistant text/audio，都在第一段 data 之前或同时发出 BOS，并且只发出一个匹配的 EOS；空结果和错误终态也遵守同一约束。Transformer 没有创建的 input 或无关 route 继续透传，不替其他组件修补或关闭边界。

### ASR 中间结果与定稿

`EmitInterim=true` 时，中间文本是当前整句假设，用 `StreamCtrl.TextInterim=true` 标记；它不是文本增量。Definite utterance 与 final result 文本不带此标记。Audio Dock 保留客户端中间 transcript，只将定稿文本内容交给 Eino。每个 definite utterance 的 text EOS 仍负责 realtime 断句；Push-to-Talk 的定稿段仍在原有 route 中顺序合并。History audio 使用独立 MIME channel，其 EOS 不表示 transcript 定稿。

`EmitInterim=true` 时，已交付的定稿文本若再次作为无 utterance 的相同快照返回，不会打开第二条 interim route 或中断当前回复。显式 interim utterance 与带不同时间戳的同词定稿仍正常交付。

新输入 BOS 替换 Push-to-Talk ASR session 时，adapter 先关闭旧输入已打开的 History 音频 channel，并发送保留旧 StreamID、错误为 `interrupted` 的 transcript EOS，再继续识别新输入。旧输入的已识别部分保持原归属，后续 History 读取可以结束对该转写的等待。Realtime 继续使用分段 transcript 的中断终态。

### ASR 空识别

豆包 ASR provider session 正常结束，但 final result text 和 definite utterance text 均不包含非空白内容时，`doubaoasr.Transformer` 将本次识别作为成功的空结果结束，不发送已识别 transcript text。现有 Stream route 所需的零内容 terminal chunk 仍是成功的内部边界，不表示用户产生了已识别文本。

收到显式 audio EOS 后，`doubaoasr.Transformer` 最多等待 provider finalization 一分钟。Provider 始终静默时，transformer 会关闭该 provider session，并以 `doubao asr: finalization timeout` 错误结束 output stream，而不是继承 caller 更长的生命周期 deadline。

最后一包音频已经完成发送时，并发的 provider session 结束保留这次发送结果，正常识别仍发送 transcript EOS。真实的 provider 发送失败和 session 结束后才开始的发送继续返回各自错误。

已经打开 interim transcript route、但始终没有 definite result 的 session 仍是错误。输入替换的 `interrupted` EOS 结束旧 route，并继续处理新输入，不触发恢复重试。除此之外，下述一次恢复范围之外的 provider、protocol、调用 context 取消、malformed-audio、unsupported-format failure 和 timeout 继续传播错误。

对于 PCM 输入，ASR 会在当前 provider session 内聚合较小的实时 frame，直到达到配置的 packet size；缺省为 100 ms（16 kHz、mono、signed 16-bit PCM 对应 `3200` bytes）。完整 packet 会立即按顺序发送，显式 audio EOS 把剩余 PCM 恰好发送一次并标记为 final；精确 packet boundary 使用既有空 terminal marker，不重复音频。压缩音频保持原始 packet boundary 和 final-packet 行为。Session cleanup 只清除本 session 的空 buffer，因此音频不会跨 audio route 或 replacement session。显式 route EOS 后 outer Transformer stream 仍保持打开，下一条 audio route 创建 replacement session 并独立绑定 transcript。针对活跃音频 route 的纯控制取消/错误 EOS 会立即关闭 provider session，在 transcript 与 History audio 终态保留其 `ErrorCode`，同时保持 outer stream 打开。Continuous 与 Push-to-Talk 下的 provider packet-wait timeout（`45000081`）只结束当前 provider session，不终止 outer Transformer stream：continuous 模式把尚未定稿的已打开 interim transcript 以 `interrupted` 结束并递增分段号，使同一 `StreamID` 恢复说话时可干净重开；Push-to-Talk 模式保留已经输出的 transcript 且后续音频重开时不重复发送 BOS，迟到 audio EOS 可正常完成，replacement BOS 可正常打断（真实非取消的 Push-to-Talk 断流仍记录 `doubao asr: attempt failed` WARN 且不触发重放重试）。一次恢复范围之外的 provider error 和一分钟本地 finalization timeout 仍终止 outer stream。

### ASR 一次恢复

`doubaoasr.Transformer` 对上游 `55000000`（包括 BigASR business RPC timeout）在安全的当前输入边界自动恢复一次，总共最多两次尝试。恢复直接替换 ASR provider session，不重新执行 Workflow、Eino Graph、Memory 或 Tool。该策略不依赖最终 `STREAM_ERROR` 的 `Retryable` 投影。

Before any provider session is accepted, an EOF while opening ASR may use the same single-retry recovery budget and deadline. No audio or transcript has been accepted by the provider at that boundary. The startup retry completes as soon as the replacement opens; silence or a long utterance does not retain that opening deadline. Established-session replay still requires upload and recognition to complete within its recovery deadline. This startup case does not enable replay of an established session or change cancellation behavior. Exhausted startup failures retain their transport cause and expose `ASR_STREAM_ERROR`.

Doubao AST likewise permits one additional opening attempt for EOF before accepting a session or uploading audio; both attempts remain under the Transform context. Exhausted startup failures expose `AST_STREAM_ERROR`. GenX stream consumers use `genx.IsStreamDone` to give typed operational failures precedence over EOF/ErrDone completion, including transcription, AgentHost and composition helpers. Ordinary contextual stream completion keeps its existing semantics; raw byte and network readers retain their own EOF contracts.

恢复只支持 PCM provider session；默认输入转换得到的 PCM 也属于此范围。Push-to-Talk 在尚未交付定稿文本时保留本轮音频。Continuous ASR 以新交付 definite utterance 的有效结束时间推进检查点，只保留其后的音频；累计结果中重复出现的已定稿 utterance 不改变检查点，也不关闭当前窗口的恢复能力。replacement 返回的 utterance 时间重新映射到原音频时间轴，保留原 transcript StreamID 和 History audio 范围。Interim 是可替换假设，不向 Agent 提交第二次定稿。

输入观察器最多预读 4096 个 chunk、2 MiB Blob 数据，以便在重放上传阻塞时仍能看到 replacement BOS；超过任一预算即以明确的 input queue limit 错误结束。replacement BOS 只提前取消正在恢复的旧输入，已排队的旧后缀不会重新打开 session。每个未定稿窗口最多保留 15 秒且最多 2 MiB 音频；达到任一上限即放弃该 session 的恢复能力，识别仍可继续。重放临时副本受相同大小上限约束。每个逻辑 session 最多保留 1024 个定稿身份摘要用于累计结果去重，摘要不保留文本；超过该预算后关闭本 session 的恢复能力。恢复的连接、重放上传和等待 definite/final result 共用 15 秒期限；上传与结果均完成后才记录成功并释放该期限，下一轮继续使用健康 session。新的已确认 continuous utterance 才重置下一轮的一次重试额度。

已提交部分 PTT 文本、缺失或无效的定稿时间边界、非 PCM、超出窗口、第二次失败，以及认证、配额、协议、输入和本地 finalization timeout 均不重放。正常空识别和 continuous packet-wait boundary 保持原有语义。取消、停止、切换 Workspace/输入模式、资源删除、断线或关闭 output 会取消对应 invocation；新的输入 BOS 替换 route 时先取消旧 session 并等待其 reader/sender 退出。旧 generation 的迟到结果不能进入 replacement route。重试失败仍交付原有可诊断错误终态，不额外把所有 `STREAM_ERROR` 标为可重试。

首次失败先记录 WARN `doubao asr: attempt failed`，随后记录 WARN `doubao asr: retry start`，最后记录 WARN `doubao asr: retry success` 或 `doubao asr: retry failure`。成功恢复也使用 WARN，确保生产 WARN 门槛保留整条异常恢复证据；正常无重试成功不新增运维日志。字段包括 `retry=0/1`、`asr_request_id`（GizClaw 为本次逻辑 ASR session 生成）、`input_stream_id`、`transcript_stream_id`、`segment_index`、`duration_ms`、`retry_duration_ms`、`reason` 和错误。生产 logger 从 context 继承 `peer_public_key`、`session_id`、`workspace` 及已有入口 `request_id`；长期 runtime 不伪造入口请求 ID。

结构化上游错误保留 `error_code`、`upstream_reqid`、`upstream_connect_id`、`upstream_trace_id` 和 `upstream_log_id`；缺失标识保持空值，不与 GizClaw ID 混用。重试成功优先记录 replacement result 的上游标识。本地超时或未定稿结束保留当前 attempt 最后可用的上游标识；结构化错误缺失的标识以独立 `upstream_last_*` 字段保留，不覆盖错误原值。只有 interim、没有定稿的结束记录 retry failure；本地错误诊断只包含计数和状态，不包含识别文本。运维重试日志不复制录音、识别文本、凭据或对话历史。各 provider attempt 的 billed audio 累加计入既有 ASR usage。

### ASR 断句参数

`doubaoasr.Config` 通过 `VADSegmentDuration`、`EndWindowSize` 和 `ForceToSpeechTime` 把 BigASR VAD 请求参数传给每个 SAUC session。这些字段使用 `*int`：`nil` 表示不发送并保留 provider 默认行为，非 `nil` 表示发送对应值，包括显式的零值。

GizClaw 的 Volc ASR Builder 接受 `vad_segment_duration`、`end_window_size` 和 `force_to_speech_time`，同时兼容对应的 camelCase 名称。调用方没有提供任何断句参数时，Builder 使用 `end_window_size=500` 和 `force_to_speech_time=1000`：实测 800 ms 静音窗口让实时模式从说完到首字常超过 2 s 首响门槛，500 ms 时稳定在约 1 s 且识别结果不变（`TestEinoRealtimeFirstResponseBreakdown`）；`force_to_speech_time` 的文档最小值为 `1`，`0` 并不是合法的“无下限”取值。只要调用方提供任意一个断句参数，Builder 就只发送显式提供的字段。

外挂 ASR 返回空的定稿文本时，Doubao Realtime 的 PTT 输入在本地结束该轮，不调用 `SendText` 或 `EndASR`，下一条录音仍可正常开始。已上传音频的 turn 内部空文本 MIME 边界不会提前提交音频。

### Seed V2 分段失败

流式 TTS 的候选断句、攒批时间预算和请求长度由[共享 TTS pipeline](./stream-processing#tts-stream-processing)统一管理；单次调用可通过 `genx.WithTTSBatching` 调整。候选 segment 可合并为一个 provider 请求，`SegmentIndex` 按实际提交的 synthesis request 递增。

`doubaotts.SeedV2` 每个已提交的可朗读 batch 只请求一次上游，不重试、不切换 Voice、不合成替代内容。
规范化后的音频仍在收到时增量输出；不会等待整段成功，不增加缓存或完成等待。某段 provider
失败（包括截断和成功终态却没有规范化音频）时，该段结束，后续段继续按原顺序合成和输出。
失败前已经发出的音频保留，不回滚、不重播。

每次 segment 失败使用调用 context 记录一条 ERROR `doubao tts: segment failed`，包含
`stream_id`、从 1 开始的 `segment_index` 和 `error`。SDK 结构化错误还记录 `code`、
`message`、`request_id`、`trace_id`、`log_id`，分别来自 `doubaospeech.Error` 的对应字段。
这条运维日志不复制合成文本、音频或请求凭据；上游错误与关联 ID 不得包含秘密。

只要该 audio route 已产生音频（包括失败段已经发出的部分音频），所有段处理完后发送一次
成功 audio EOS。若所有可朗读段均失败且总音频为空，则发送空 audio BOS 和携带第一段失败
原因的 error EOS，外层 Stream 随后返回同一 provider cause。成功终态却无音频的原因保持
`doubaotts: seed v2 completed without audio`。经 Audio Dock/Peer 后，客户端保留已送达的
回复文字，文字、音频和 response epoch 的既有 EOS 均携带 `STREAM_ERROR`、
`Retryable=false`，且没有音频数据；不把
全空失败伪装成成功。所有段都失败但已经发出部分音频时仍保留这些音频，按上述部分回复完成。

SDK 默认的 HTTP TTS 流没有整个请求的固定超时，等待 headers 和读取音频都由调用 context
控制，不添加兜底或空闲计时器。SDK 的 `WithTimeout` 和自定义 HTTP client 仍尊重调用方
显式选择的超时；GizClaw 的默认 Builder 不设置这些选项。非流式 HTTP 请求的 SDK 默认值不变。

调用 context 的 cancellation、deadline、输入错误和下游 emit error 继续使用原有终止与清理
路径。是否取消后续段以 `ctx.Err()` 为准：调用 context 仍有效时，上游或 HTTP client 局部的
deadline/cancel 错误即使包装了 `context.DeadlineExceeded` 或 `context.Canceled`，也记录为
可继续的 provider segment failure。其他 TTS Adapter 的失败策略不变。

## AST Translate 输入模式

AST v2 只有 `s2t`（译文）与 `s2s`（译文及供应商语音）输出方式，没有 PTT/realtime 请求参数。`doubaoast.Transformer` 始终并发上传音频和接收事件，立即转发规范化后的 transcript、translation、history 和音频。输入结束前已经返回的译文可以直接进入外挂 TTS。

Provider source subtitle 划分转写与录音 segment；每条 translation subtitle 使用成对的文本 BOS/EOS，定稿同时通过 `MessageEnd` 提示下游立即 flush 当前合成文字，即使文字没有句末标点。同一 source subtitle 包含多条译文时，每条译文都重新开始文本生命周期；只有 final 的新字幕保留重复内容；延长此前内容的累计 final 即使没有 interim token，也只输出新增后缀并保留其中的分隔空白。Audio Dock 组合外挂 Voice，并继续使用 TTS segmentation。AST 输出队列不为每块文字添加固定等待。

PTT 的发布策略属于 [AgentHost runtime](/zh/developing/gizclaw/services/runtime/agenthost)：runtime 根据已接纳的输入 BOS 与 Workspace 默认值识别用户意图，在 History 和播放之前缓存本轮输出。用户松手的 EOS 被接纳后就放行已合成的内容，不等待 Adapter 的上传循环读到 EOS、上游 `Finish` 或全部结果完成。Realtime 输出持续放行。独立调用 GenX Transformer 不包含这层产品策略。

音频 EOS 到达 Adapter 后，Adapter 在 `Finish` 前一次性发送 500 ms 供应商专用静音，不按实时节奏等待，也不计入 history audio。这保留 zh/en 以外方向在结尾没有停顿时的最后一句。正常结束但没有译文的会话仍关闭空的 assistant 文本 route，`s2s` 还关闭空音频 route。会话在 `Finish` 后最多等待 45 秒完成。

Provider 的 transcript 与 translation token 是自带空格的子词片段（如 `"Bon"`、`"jour"`、`" à"`），同一 subtitle 内按原样拼接，只去掉文本开头的空白；同一输出 segment 的新 subtitle 与上一句都以 ASCII 字母或数字相接时才补一个空格。

接收错误立即结束输出并保留原始错误，不等待下一段输入或音频 EOS。在 `SessionFinished` 前结束的接收流（包括正常 WebSocket 关闭）返回包装 `io.ErrUnexpectedEOF` 的未完成错误。取消 context 或关闭输出流会关闭 provider session、接收循环和输入读取。每个 session 的输出及打断终态保留不可变的输入 epoch，旧 session 的迟到输出不会取得新一轮输入的归属。

## 两套 Realtime API

| 边界 | Realtime Dialogue | Realtime Duplex |
| --- | --- | --- |
| Go Adapter | `doubaorealtime.Transformer` | `doubaorealtimeduplex.Transformer` |
| Provider session | `Client.Realtime.Connect` | `Client.RealtimeDuplex.OpenSession` |
| 输入方式 | Push-to-Talk、continuous realtime、text | Continuous full-duplex audio |
| Provider events | ASR、Chat、TTS、Session | Transcription、Response text/audio、Function call、Session |
| 打断操作 | `Interrupt` | `CancelResponse` |
| Tool result | 不由该 session contract 提供 | `SendFunctionCallOutputs` |

这两个 Adapter 可以共用 GenX Stream、audio conversion、StreamID 和 lifecycle 基础设施，但不能合并 provider session interface 或 event mapping。Push-to-Talk 只属于 Realtime Dialogue API，不应由 Realtime Duplex Adapter 模拟。

Realtime Dialogue 默认请求 `tts.audio_config` 为 16 kHz、单声道 `pcm_s16le`，输出 route 标记为 `audio/x-pcm; rate=16000; channels=1; format=s16le`。Peer mixer 同样使用 16 kHz 单声道 PCM，因此 track 直接接收样本，不创建重采样器；History 按 MIME 中的实际采样率把 PCM 编码成 Ogg/Opus 录音。显式的 `output_format` 和 `output_sample_rate` 仍覆盖默认值，包括原有的 `ogg_opus`、24 kHz 配置。Ogg/Opus 解码在 Peer 侧产生 48 kHz PCM，仍需转换为 mixer 的 16 kHz。Realtime Duplex 的上游输出固定为 24 kHz，保持其独立输出与重采样路径。

### Realtime Duplex Stream identity 与输入边界

Realtime Duplex 使用 provider server VAD 连续划分 utterance。Control route BOS 与同 StreamID 的 audio MIME BOS 打开本地输入 segment；audio MIME EOS 和 control route EOS 只负责按各自边界关闭本地 codec/segment，不发送 `input_audio_buffer.commit`。BOS 或 EOS chunk 如果同时携带 audio data，Adapter 必须先发送该 payload，再完成对应边界转换；非 audio MIME 边界不能提前关闭 audio segment。

Provider session 的事件流完成后，属于本轮的成功空 audio/control EOS 只关闭本地输入，不创建新 session。下一轮 BOS、携带最终音频数据的 EOS 和输入错误仍保留给后续处理，避免遗漏 payload 或错误。

Provider 的 `ResponseID` 与 `QuestionID` 是协议元数据，同一逻辑 response 的不同 event 也可能给出不同值，因此不能作为 GenX route identity。Adapter 为当前 response 创建一个稳定的自有 StreamID，assistant text 与 audio MIME channel 共用该 StreamID，并各自发出完整 BOS/data/EOS。Provider transcription delta 可能是 token，也可能是累计 hypothesis；Adapter 只发布相对已输出内容新增的后缀，重复 hypothesis 不产生重复语义内容。

## Realtime Duplex function-tool 续跑

```go
transformer, err := doubaorealtimeduplex.New(doubaorealtimeduplex.Config{
    Client:       client,
    Model:        duplexModel,
    ToolInvoker: runtimeTools,
    MaxToolCalls: 32,
})
```

`ToolInvoker` 非空时，每次 `Transform` 都会在打开 provider session 前解析当次可用函数的名称、说明和 JSON Schema。Realtime Duplex function call 按 provider 顺序通过 `InvokeTool(name, arguments)` 执行；每个 raw JSON result 都立即使用原 provider call ID 发回，使 provider 继续同一段会话。ToolCall 和 ToolResult control data 始终留在内部，不进入公开 GenX Stream。

Transformer 自己管理 provider call ID、顺序、重复 ID 拒绝和 invocation 级 `MaxToolCalls` 额度。零值采用 32，负数非法。独立的并发 `Transform` 即使共用同一个 invoker，也各自拥有 call-ID set 和额度。nil invoker 不声明工具；此时 provider 如果仍返回 function call，该 Transform 会失败。

解析、执行、非法 result JSON、提交 result、取消、重复 ID 和额度耗尽错误只终止受影响的 Transform。注入的 invoker 负责 runtime resource lookup、权限、参数校验和 Executor dispatch。Realtime Dialogue 不变，因为它的 session contract 没有 function-result continuation 操作。

## Realtime Dialogue 输入模式

`doubaorealtime.Transformer` 支持三种输入模式：

| 模式 | 输入边界 |
| --- | --- |
| Push-to-Talk | BOS 开始一次按键讲话，audio chunks 属于当前 turn，EOS 结束输入并触发 `EndASR`。 |
| Realtime | 连续发送 audio，由 provider VAD 划分用户 utterance；输入 EOS 只关闭本地 segment。 |
| Text | 同一 StreamID 的文本片段在 EOS 合并提交，不接受 audio input。 |

Realtime 模式为每个识别句保存输入音频。Adapter 在该句 transcript EOS 之前，以同一
segment StreamID 发布完整的 `history.user_audio` BOS、音频和 EOS，使文字与录音写入同一条
Workspace History。连续两句各自消费本句音频，不重用上一句录音；replacement provider session
使用独立缓存，新的输入 route、无 transcript 的 ASR 结束和纯文字轮次都丢弃尚未识别的缓存。
已发布 final transcript 后的 ASR 结束不会丢弃下一句已开始缓存的音频。缓存最多保存 16 MiB 或
65536 个输入 chunk；超过上限时记录一次 warning，该句只保留文字，下一句重新录音，不影响实时对话。

三种模式都将带 `StreamID` 的文本片段按一条用户消息累积，在 EOS 时调用一次 provider `SendText`；累计上限为 1 MiB，超限终止本次 Transform。新输入 ID 替换尚未提交的旧文本，重复 EOS 不会重复提交；输入 EOF 不提交缺少 EOS 的片段。带错误的 EOS 丢弃缓存并返回失败，不向 provider 提交文本。没有 `StreamID` 的 text chunk 直接作为一条完整消息提交。

音频模式也接受纯文字轮次：可以先发送纯控制 BOS，再发送包含全文和 EOS 的 text chunk，或者在同一 StreamID 上分片后用 text EOS 提交。Push-to-Talk 在提交文字前完成本地输入边界、打开回复输出并绑定 response；不调用 `EndASR`，不等待 `ASREnded`，也不合成 ASR transcript。Realtime 在提交时绑定本轮 response StreamID、开启新的 response epoch 和回复期限，因此之前的语音或文字回复不会吞掉这一轮。正常回复完成后，同一 session 可继续接收语音或文字。

`Config.Model` 是必填项，transformer 不会猜测默认 model。`Config.Instructions` 是初始音频对话的语义指令。GizClaw 将它原样交给 `doubao-speech-go`；SDK 在规范化 model 后，将其映射到 O20 的 `dialog.system_role` 或 SC20 的 `dialog.character_manifest`。精确的 `SystemRole`、`SpeakingStyle` 和 `CharacterManifest` 仍是独立高级字段，由 SDK 校验兼容性。Adapter 不会把语义指令复制到 `prompt.system`，也不会向 SC20 session 注入 O-only `BotName`。

一个 provider response 只拥有一条 spoken-text route 和一条 audio route。TTS start event `350` 中的非空 sentence text 是 canonical source，每个合成句只发布一次；Chat event `550` text 先缓冲，只有整个 response 未出现任何 TTS sentence text 时才作为 fallback 发布。TTS segment-end event `351` 的非空 text 也会按到达顺序暂存：只有 `350` 和 `550` 都未提供非空文字时，才在 Chat 与 TTS 均完成后作为最后的文字来源发布，不会与前两种来源重复。第一次 TTS start 或 audio payload 发送一次 audio BOS，后续 sentence start 复用同一 route，TTS finish 发送一次 audio EOS，选中的 text source 只发送一次 text EOS。三种来源都没有文字时仍关闭空 text route；Failure 和 interruption 会丢弃尚未朗读的缓存，不会把它作为成功回复发布。

长连接生命周期由 transformer 持有。`Transform` 启动后即开始连接，并在普通 input turn 和 BOS/EOS 边界之间复用同一个健康的 Realtime Dialogue session。Realtime 模式的 BOS 打断 active response 时，会在本地关闭该 provider session，并立即使用相同的 instructions、model 和 `DialogID` 打开 replacement session；不会发送只允许 Push-to-Talk 使用的 `ClientInterrupt` event。新 route 中尚未读取的 audio 只由 replacement 消费。`ASREnded` 绑定 Realtime response 时，该 response epoch 获得一个绝对的一分钟完成期限；partial ASR 不会启动期限，后续 Chat 或 TTS 进度也不会延长它。匹配 route 完成或 interruption 会解除期限；期限到期则向仍打开的 transcript 或 assistant route 发送带 error 的 EOS，关闭 stalled session 并开始重连。旧 epoch 不能取消或触发 replacement 的期限。Provider terminal event、transport error 或 session I/O error 同样走这条带上限指数退避的 replacement 路径；只要 transform context 和 output stream 尚未结束，就不限制尝试次数。

Push-to-Talk 在匹配的 `ASREnded` 到达时，根据当前 turn 累积并 trim 后的 ASR hypothesis 分类。空 hypothesis 是成功的无输入 turn：transformer 先发布空 transcript lifecycle，再为该 turn 发布完整的空 assistant text 与 audio lifecycle，并立即让状态机回到 Idle。Provider 在空 `ASREnded` 后不会继续接受同一 session 上的新 Push-to-Talk ASR turn，因此 transformer 会关闭该 session 并立即打开 replacement，同时保留 caller 的 Transformer stream 与尚未读取的 input。这次确定性 handoff 不会启动 response deadline、报告 provider loss、发送 `ClientInterrupt` 或应用重连退避。非空 hypothesis 继续走既有 Push-to-Talk Chat/TTS response 路径；Push-to-Talk 不使用 Realtime response deadline。

已经交给失败 session 的 input 不会重放；尚未读取的 input 保留在有界 stream backpressure 之后，由 replacement session 继续消费。Push-to-Talk 中 provider loss 会使当前 turn 失效：丢弃 retained transcript 和 assistant output，在本地持续消费该 turn 剩余 chunks 直到 audio EOS，下一次 BOS 再开始新 turn。

Push-to-Talk 的新 BOS 到达时，如果上一轮已提交 `EndASR` 但尚未收到匹配的 `ASREnded`，transformer 会保留新 BOS，先关闭旧 session 并等待 event receiver 退出，再以 provider loss 的错误终态关闭仍未完成的旧 route，最后由 replacement 消费新 BOS 与音频。等待 receiver 退出期间，已经缓冲的旧 `ASREnded` 仍可正常定稿旧 transcript；已发布的 transcript 保留，未完成的助手 route 以错误结束。旧 receiver 退出前不会开始新轮，因此永久缺失的终止事件不会让后续 ASR 持续按错位 FIFO 配对。

成功发出 `EndASR` 后，适配器开始计时，等待本轮识别结束。[PTT 识别超时实现](https://github.com/GizClaw/gizclaw/blob/main/pkgs/genx/transformers/doubaorealtime/ptt_asr_wait.go) 收到匹配的 `ASREnded` 就停止计时，然后处理 Chat 或 TTS。用户松键等待期间，如果识别超时，设备会收到可重试的 `ASR_FINALIZATION_TIMEOUT`，适配器会主动重连。用户可以重新提问。重连告警记录上游会话 ID 和 GizClaw 发送 `EndASR` 的时间。

如果用户很快再次按键，此时旧 `ASREnded` 仍在途中，适配器仍会替换旧会话。新会话使用配置的 `DialogID` 和现有的重连退避策略。

Push-to-Talk 收到 SDK `DialogCommonError`（599）时，按保守恢复策略结束受影响轮次并替换 session，即使 SDK 只携带 `event.Error` 而没有终止接收流；warning 保留 event、status 与可用的问题/回复标识。Realtime 与 Text 模式保持 SDK 原有的非终止事件策略。599 并不能单独证明真实上游 session 已停止推进。若 provider loss 发生在仍录音的 PTT turn，replacement 在本地丢弃旧录音后缀直到 audio EOS，然后消费同 route 的尾随 control EOS，下一 BOS 才开启新轮；不会重播已经发送的音频。

这些恢复路径沿用 SDK 的 session Close，不保证被阻塞的网络写或 Close 有界完成。

在仓库根目录运行本地 Docker 协议回归。用例与 loopback fixture 放在已有的 `tests/genx-e2e/transformer`，沿用该目录的 `package transformer`，通过公开的 `doubaorealtime.New(Config)` 构造 adapter。本地用例不带 build tag，Docker 入口精确选择它们，不加载真实 provider 凭据：

```sh
bash tests/genx-e2e/transformer/run_doubao_ptt_docker.sh
```

脚本使用一次性 Go 容器，不发布宿主端口或读取凭据。可用 `DOUBAO_PTT_TEST_IMAGE` 选择已有的项目 Go base image，并用 `DOUBAO_PTT_GOMODCACHE` 指定只读 Go module cache；默认镜像会在容器内下载依赖。测试通过真实 Transformer 与 SDK WebSocket 发送合成 PCM，覆盖正常五轮、永久缺失 ASR 终止、599 后停滞、录音期间 599 与 MIME-only/双 EOS，以及已结束音频后的迟到 control EOS，检查后续轮恢复、录音与实际上传字节以及不重播音频。关闭旧连接时另有尝试写入旧事件的场景；SDK 可能在读取这些事件前就关闭 socket，因此该场景不证明已接收迟到事件的过滤。测试属于本地故障注入，不替代真实云端或 Peer/WebRTC 验证；容器退出后自动删除。

Realtime 模式把普通 BOS、MIME EOS 和 route EOS 只视为本地 stream boundary；它们不会调用 `EndASR`、注入静音、commit audio 或发送 `ClientInterrupt`。新的客户端输入 route 在打断既有回复时仍关闭并替换 provider session。Input EOF 仍是 transform 终态：它停止重连，并在已提交的有限 Push-to-Talk 或 Text turn 排空匹配的 Chat/TTS response 后关闭当前 session；没有待完成 response 时直接关闭，且不会触发重建。Text mode 不发送 `EndASR` 或 `ClientInterrupt`；Push-to-Talk 仍是使用这两个 provider 操作的模式。

Provider VAD 在同一输入 route 内识别到新的 `question_id` 时，已能关联问题/回复标识的 Realtime session 保持连接，关闭旧助手回复的 text/audio route，让 provider 已接收及后续的音频继续进入 ASR 和完整回复。旧问题的迟到 text、terminal 和 TTS-start 所属的匿名音频不会进入新回复；同一问题的重复 `ASRInfo` 不再次打断，retired question 历史最多保留 64 个。新的客户端 route 或文字 query 提交会清除这份 VAD 状态，文字输入与外挂 ASR 的文本提交保留原路径。不能关联标识的旧协议 `ASRInfo` 仍使用原有 close-and-replace handoff。协议标识见[火山 Realtime API](https://docs.volcengine.com/docs/DoubaoVoice/End-to-endreal-timespeechlargemodelAPIaccessdocument?lang=zh)。

PTT 的二进制音频帧不携带 question/reply ID，归属由最近一次 TTS-start 事件确定。下一轮输入开始后，上一轮尚未完成的 Chat/TTS 记录仍用于匹配迟到的带 ID 事件，但不能抢占新一轮的无 ID 音频。旧响应的结束事件只关闭自己的 route。

语义 ASR 输入、非空文字输入或主动开场对应的 provider response 如果正常结束却没有任何 assistant 文字或规范化音频，Transformer 在最后一个 assistant EOS 上报告 `doubao realtime response completed without assistant content`。调用方可以立即结束失败轮次；Transformer 与 provider session 保持可供后续轮次使用，不伪造内容、不重播输入。真正的空 Push-to-Talk ASR 继续使用成功的空 lifecycle 与既有 provider-session handoff。

### Realtime Dialogue Agent initiative

Workspace `conversation.initiative` 为 `agent` 时，`doubaorealtime.Transformer` 让对话模型自己生成开场：第一个 provider session 建立后，Transformer 立即通过 ChatTextQuery（event 501，SDK `SendText`）发送一条隐藏 query，默认文本要求模型主动打招呼并开启话题，Workflow `doubao_realtime.initiative_query` 可覆盖。隐藏 query 永远不进入 output stream 和 Workspace History，只有模型的回复以 assistant text/audio route 发布；这条 route 的 StreamID 固定为 `initiative`（Realtime 模式下带 segment 后缀），不是任何 Peer 输入 route。`Config.Initiative` 只支持 `on_reload`：每个 `Transform` session 最多发送一次，同一个已配置 Transformer 服务的每个 Workspace 各自开场，reload 得到的新 Agent generation 会再次开场；`once_when_empty` 由 factory 在 Workspace History 为空时映射为 `on_reload`，History 非空时不启用。不发送 SayHello 或 ChatTTSText。

开场回复走非 Push-to-Talk 的 event 路径：Push-to-Talk 模式下它不属于任何 turn，不经过 `pttResponses` 匹配和 turn 状态机，Chat/TTS event 直接映射到 `initiative` route，与 Realtime 模式相同；Text 模式把它当作一次普通 text response 等待。非 Text 模式为这次回复启动 response deadline。开场期间 Peer 发出 BOS（Push-to-Talk barge-in 或 Realtime 新 route）按普通 interruption 处理：`initiative` route 收到 `interrupted` EOS，Push-to-Talk 发送 `ClientInterrupt`，Realtime 走本地 close-and-replace handoff；被打断或已开始的开场不会在 replacement session 上重发。只有 provider 在回复开始前丢失（包括 `SendText` 失败）时，replacement session 才重新发送隐藏 query。

### Realtime Dialogue 文字输出

`Config.Output` 选择回复模态：默认 `audio`，由 provider 同时返回回复文本和 TTS 音频；`text`（pattern 参数 `output=text`）在 StartSession 中发送 `dialog.extra.output_modalities: ["text"]`，provider 不合成音频，也不发送 TTSSentenceStart、TTSSentenceEnd、TTSResponse 或 TTSEnded。该字段不在上游公开文档中，由 `doubao-speech-go` 的 live E2E 验证。Provider 仍要求 `tts.speaker`，所以 session 照常携带 speaker。

Text 输出下，每个 response 只拥有一条 assistant text route：ChatResponse（event 550）的文本到达即发布，ChatEnded（event 559）关闭 text route 并完成 response，不再等待 TTS。Push-to-Talk 音频输入与 text-only 输出组合在同一 SC 2.0 session 中时，provider 在 ChatEnded 后仍需收到 ClientInterrupt（event 515）才接受下一轮音频；Transformer 在发布本轮 assistant EOS 前发送该事件，保留同一 provider session 和对话上下文。Text 输入模式不发送这个信号。Push-to-Talk turn、Text 模式排空、Realtime response deadline 和 assistant lifecycle 都以 ChatEnded 为完成点；没有回复文本的 response（包括空 Push-to-Talk turn）仍发布空 audio lifecycle，客户端照常看到 text 与 audio 两个 EOS；interruption 只关闭 text route。Provider 若仍发送 TTS event 或音频，transformer 忽略它们。

Workflow `doubao_realtime.tts.voice` 配置后，factory 为 pattern 追加 `output=text`，在 reload 时校验该 RuntimeProfile Voice 可解析，并用 `audiodock` 把 assistant 回复文本流式送入 `voice/<alias>` 合成；用户音频仍直接进入 realtime 模型。`audio.output.voice` 保持必填，用于满足 provider 的 speaker 要求。

### doubaorealtime Push-to-Talk 状态机

本节只描述 `doubaorealtime.Transformer` 对 Realtime Dialogue API 原生 Push-to-Talk 模式的适配。`doubaorealtimeduplex.Transformer` 不支持 Push-to-Talk，不使用这套状态机。

```mermaid
stateDiagram-v2
    [*] --> Idle
    Idle --> Capturing: BOS
    Capturing --> Capturing: audio chunk
    Capturing --> WaitingResponse: EOS / EndASR
    WaitingResponse --> Responding: assistant output starts
    WaitingResponse --> Capturing: next BOS
    Responding --> Idle: assistant output ends
    Responding --> Capturing: BOS / interrupt response
```

`doubaorealtime.Transformer` 的 Push-to-Talk 适配必须显式跟踪当前 turn：Idle 状态不能接收 audio 或 EOS；Capturing 中每个 turn 只能接受一次 EOS；EOS 后不能继续向同一 turn 发送 audio。新 BOS 到达时，如果上一轮 assistant 仍在输出，应调用 Realtime Dialogue session 的 `Interrupt`，再为新 turn 建立输入边界。

Push-to-Talk 会保留最新 ASR hypothesis 和全部 assistant output，直到 input audio EOS 与 provider `ASREnded` 都已发生；随后只发布一次最终 transcript 和 transcript EOS，再按 provider 顺序释放 assistant chunks。如果累积 hypothesis 不包含语义文本，则改为成功关闭空 assistant text 与 audio route，并直接完成 turn，不等待 provider response event。语义 turn 的 retained assistant Opus 以规范化 packet duration 计算，最多两分钟；超过限制时丢弃整个未提交 turn，只发送一个 assistant error EOS，并保持 transformer 可供后续 turn 使用。

所有 `OpenSession`、`SendAudio`、`SendText`、`EndASR`、interrupt/cancel 和 function-call output 操作都必须使用 `Transform` 收到的 context。取消 Transform 必须能够终止 provider I/O、event receiver 和 input reader，不能启动脱离调用生命周期的 `context.Background()` 请求。

## 公共 Realtime Pipeline

Realtime 与 Realtime Duplex 可以使用不同的 provider event adapter，但应共用以下基础组件：

- audio MIME normalization、PCM/MP3/Opus decode、Opus encode/transcode 与 frame preparation；
- per-stream audio input lifecycle；
- StreamID、segment 与 response ID 管理；
- assistant interruption epoch、BOS/EOS 和 growable output buffering；
- pending input、session restart、context cancellation 与错误关闭。

Provider-specific event enum、session method 和 config conversion 留在各自 Adapter 中。公共媒体与 stream lifecycle 不能复制成 realtime/duplex 两套实现。

## 变更与回归约束

Doubao Transformers 同时处理 provider session、并发 event receiver、audio codec、StreamID 和 BOS/EOS，任何修改都必须先固定行为 contract，再改变实现。

### Bug 修复流程

1. 先在最小层级增加能够稳定失败的 regression test，证明 bug 的输入、状态和错误结果。
2. 如果问题同时存在于 Realtime 与 Duplex，先把相同 test case 加入公共 contract test；不能只修其中一份复制实现。
3. 只修改拥有该职责的层：provider event mapping、公共 media pipeline 或 GenX Stream lifecycle，不能跨层顺手重写。
4. 保持 provider event、GenX chunk、StreamID、role、label、BOS/EOS 和 error 的映射兼容；预期改变必须在同一变更中更新 contract 文档。
5. 修复后运行目标测试、完整 package tests 和 race tests，再进行一次新的代码审查。

### 必测行为矩阵

| 维度 | 必测边界 |
| --- | --- |
| Input format | PCM、MP3、raw Opus；支持的采样率和声道；非法 MIME 与损坏 frame。 |
| Stream contract | BOS、data、EOS；duplicate/out-of-order marker；StreamID、role、label 和 terminal error。 |
| Lifecycle | normal close、context cancel、provider EOF/error、blocked Send/Recv、session restart 和 repeated Close。 |
| Realtime Dialogue | Push-to-Talk 合法状态转换、每 turn 单次 EndASR、Realtime VAD、text mode、Interrupt、agent initiative 隐藏 query 与 text 输出在 ChatEnded 完成。 |
| Realtime Duplex | continuous input、transcription、text/audio response、function call output 与 CancelResponse。 |
| Barge-in | pending response、正在输出 text、正在输出 audio；只产生一次 interrupted EOS，旧 epoch 不得继续输出。 |
| Output buffering | provider audio 必须立即 drain 到 growable buffer；慢 consumer 不得反向阻塞 provider session。 |

Realtime 与 Duplex 的公共媒体和 Stream lifecycle 必须使用同一组 table-driven contract tests。Provider-specific fake session 只补充各自 event/session 差异，不能复制整套通用测试。

### 必需验证

```sh
go test ./pkgs/genx/transformers -count=1
go test -race ./pkgs/genx/transformers -count=1
go test ./pkgs/genx/... -count=1
```

涉及真实 provider contract、SDK upgrade 或 event schema 变化时，还必须运行受凭据保护的 integration test；单元测试 fake 不能替代真实 session 的 cancel、Close/Recv 并发和 event ordering 验证。

纯空白的文字轮次不调用 SendText；Push-to-Talk 在本地完成空轮次，后续文字或音频可继续使用同一 session。
