# AgentKit

`pkgs/genx/agentkit` 保存可复用的 Agent stream 组合能力。它只依赖 GenX interface，不读取 Workspace、Workflow、RuntimeProfile 或 provider credential。

## Audio Dock

[`audiodock`](https://pkg.go.dev/github.com/GizClaw/gizclaw-go/pkgs/genx/agentkit/audiodock) 把文本或音频 `genx.Transformer` 与可选 ASR、TTS 组合成新的 `genx.Transformer`：

```go
dock, err := audiodock.New(audiodock.Config{
    Agent: textAgent,
    ASR:   asrTransformer,
    TTS:   ttsMux,
    ResolveVoice: func(ctx context.Context, request audiodock.VoiceRequest) (string, error) {
        return voicePattern(request.Name), nil
    },
})
```

`Config.AgentAudioInput` 选择给 Agent 原始音频，ASR 同时独立转写同一份音频。转写结果从 AudioDock 的 transcript route 输出，不再作为新的 Agent 文本 turn。原音 chunk 的进程内 `InputText(ctx)` callback 提供同一输入的定稿文本；它只在调用时等待识别，排除 interim、合并有序定稿段，并保留取消与 ASR 错误。新输入会中断尚未完成的旧 callback，包括只有文字或控制 BOS 的替换输入，使回复后正在等待转写的 Memory 收尾也能退出；迟到的旧转写不能满足新输入。AudioDock 在 Agent 回复前声明用户转写 route，确保迟到的 ASR 仍按用户、回复顺序记录；回复首字不等待识别完成。缺省时，ASR 最终文本作为 Agent 输入；interim 仅供客户端展示。ASR 的选择与对话模型的选择相互独立。

文本输入直接进入 Agent。音频输入以原有 StreamID 增量送入 ASR；缺省时，ASR 完成的 transcript 作为一轮文本输入送入 Agent。`StreamCtrl.TextInterim` 标记整句替换的中间识别假设，只用于客户端 transcript 显示；Audio Dock 转交 Agent 时清空这类 chunk 的文本，保留其 StreamID、BOS/EOS 与错误边界。未标记的定稿文本仍按顺序追加，一轮内多个定稿段不做去重或整轮替换；只有中间结果就被打断时不提交 user turn。该标记为进程内属性，`Clone` 保留它，wire 编码不暴露它。Agent 的文本输出立即可 pull，同时已交付文本会复制给 TTS。TTS 音频和文本共用 response StreamID，但各 MIME channel 独立发送 EOS。

文本内容与音频时序独立：选音色、TTS session 初始化和合成都不阻塞后续模型文本。带正文的 text EOS 会拆成立即可读的正文和延后的空文本 EOS；response epoch 仅在所有 sibling route 完成或取消后结束。每个 publisher 的 TTS 输入按原顺序排队，新 input BOS 会取消仍在选音色或启动中的旧 TTS，迟到的 provider stream 会被关闭，不向新一轮输出旧音频。这个边界同样适用于 realtime/duplex 输入；ASR 的 definite transcript 决定模型何时开始，Audio Dock 不额外等待外层音频 EOS 或播放节拍。

连续音频会在没有新 caller audio BOS 的情况下产生新的 ASR transcript BOS。这个 BOS 同样先执行旧 response 的取消与收尾屏障，再发布新 transcript 并转交 Agent；旧音频的 error EOS 因此在新回复开始前可见。History audio sideband 不触发这个边界。

Child 提供的 `ResponseEpoch` 保持原有的 identity 和输入归属。即使旧 response 的首包
在新的 input BOS 后才被 Audio Dock 读取，也不能按当时的活跃输入重新创建 epoch。
文字、TTS 音频和最终终止事件沿用该 epoch；没有提供 epoch 的 child 继续使用
Audio Dock 自身的输入边界建立 response。

Eino 语音适配器为共用 `assistant` 标签且输出名称不同的分支启用
`PreserveNamedOutputEpoch`。当语音已合成但尚未播完时，新输入触发的中断
终止事件保留原回复的 epoch。Audio Dock 最后发送标记整轮结束的终止事件，
让 History 在下一轮读取前完成被打断回复的记录。其他适配器保持默认行为。

每个 child Transformer 仍然负责自己创建的 StreamID 或 MIME channel。Audio Dock 原样保留无关的透传 route，并按 child 原始的 `(StreamID, canonical MIME)` key 验证每个 child TTS lifecycle；data-before-BOS、duplicate BOS、EOS 后继续输出、missing EOS 或完全没有 MIME lifecycle 都是 route error。多个 publisher 为同一个最终 MIME channel 合成时，Audio Dock 把已验证的 child boundary 合并为一个最终 BOS 和一个最终 EOS；它只负责这个 remap 后的最终 route，不修补不合规的 child 生命周期。

`ResolveVoice` 接收 response StreamID、输出 node/name 与 chunk metadata，返回交给 TTS mux 的 pattern。同一个 response 内的每个具名 publisher 都会独立解析，具名 publisher 可以使用不同 voice。返回空 pattern 时只保留该 publisher 的文本，不合成音频。RuntimeProfile alias 的解析属于产品 factory，不属于 Audio Dock。

输入已经路由音频到 ASR 后，ASR 的 transcript EOS 才是文字 turn 的提交边界。纯控制 EOS 可能在 RTP 音频排空期间先于音频 EOS 到达；Audio Dock 忽略同一音频输入的成功纯控制 EOS，等待 ASR 的最终文本。错误控制 EOS 按原路径传递；纯文字输入和 realtime ASR 断句使用各自的 EOS。

一个 Dock 可以并发处理多个 `Transform`。ASR session、Agent run、voice、TTS session、buffer、取消和错误都属于单次调用及其 StreamID；一个 route 失败不会终止其他调用。输出使用可增长内部队列，因此 producer 不依赖消费者及时 pull 才能继续读取 provider stream。

关闭输出会取消对应的 ASR、Agent 和 TTS 工作。被打断的 route 删除未 pull 的后缀，并在下一轮 input transcript 可见前为已声明的 MIME channel 发送带错误的 EOS。如果 TTS 已 pending、但尚未声明 audio MIME channel，Audio Dock 只补充 response-level interrupted EOS，不伪造 audio MIME lifecycle。Agent text EOS 之后，route 等待所有 TTS pipe 实际完成，不设置完成时限或空闲计时器。Provider 错误或缺失 EOS 的关闭会以错误结束 route；interrupt、disconnect 或调用 context 取消会取消 TTS 并关闭其输入与输出 stream。Audio Dock 不执行 ToolCall，也不拥有 provider 协议。

`Config.SpeakerVoices` 将说话人名字映射为 TTS mux pattern，使用 response 内的增量解析器剥离已配置的 `【名字】`。当前段与下一预取段最多同时启动两个 provider 会话，后续段等待前段完成；所有输出仍按段串行并共享最终 MIME 生命周期，因此所有段必须输出同一种音频 MIME：首段的音频 MIME 固定为该 response 的音频 MIME，后续段若不同，会以错误结束该 response 的音频与文字，而不是再开一条音频 MIME channel。调用方应为各段选择输出格式一致的 TTS pattern。未配置时继续按 publisher 解析 `ResolveVoice`。

实时文本去掉这些标记时，同一 chunk 的进程内 `HistoryText` 保留已解析的语义文本。它只在 chunk 确认送达后写入对话 History，不进入 Peer 或 Provider wire payload；跨 chunk 的半个标记会等到可显示文本出现后一起记录。

Audio Dock 返回的 stream 由 consumer 持有；`Close` 与 `CloseWithError` 取消整个 invocation，并释放尚未完成的 delivery acknowledgement。Producer 内部的正常完成仍保留缓冲供读取。已经开始的 delivery observer 会继续完成；取消后的 terminal 不再创建新的确认等待。

Seed V2 的可继续分段失败在 child TTS 内处理，Audio Dock 继续合并同一条 audio route，
不为失败句子创建额外 EOS，也不重播音频。整条回复无音频的 provider 失败仍沿用既有
error EOS；已经投递的回复文字保留。具体策略见 [Seed V2 分段失败](./transformers/doubao#seed-v2-分段失败)。

## 连续讲述背压

`Config.Backpressure` 用于单一 publisher 的连续讲述，不支持 `SpeakerVoices`。正文在 TTS 读取后才发布，交付确认传回文本 Agent；TTS 每次发出一个音频 chunk 后等待最终消费者确认。客户端断句模式保留两个有界 batch 合成任务；原生文本流模式使用 provider 会话并在消息 flush 后确认音频交付。TTS 输入队列限制为 4 MiB，超限会明确报错。TTS output 必须支持 deferred output observation；产品 Quota wrapper 与 Eino 输入检查 wrapper 保留该 capability。

空白 chunk 也按顺序进入已打开的 TTS 输入队列，避免换行提前越过尚未消费的正文；播讲文字与 History 保留模型生成的原始段落顺序。

`MessageEnd` 让 TTS flush 当前生成的剩余文字并等待其音频交付，再转交该段文字与音频的消息边界。整个 response 保持一套 BOS/EOS，Workspace recorder 可以在播讲过程中逐段落库。输入 BOS 的取消路径独立于这些交付等待，能释放阻塞中的合成与 generation。交付确认到达服务端消费者边界；Mixer 与 transport 仍管理播放缓冲，它不是设备扬声器的逐字播放回执。
