# AgentKit

`pkgs/genx/agentkit` contains reusable Agent stream composition. It depends only on GenX interfaces and does not read Workspace, Workflow, RuntimeProfile, or provider credentials.

## Audio Dock

[`audiodock`](https://pkg.go.dev/github.com/GizClaw/gizclaw-go/pkgs/genx/agentkit/audiodock) composes a text `genx.Transformer` with optional ASR and TTS into another `genx.Transformer`:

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

`Config.AgentAudioInput` forwards original audio to Agent while ASR independently transcribes the same input. AudioDock publishes ASR text only on its transcript route, without creating another Agent turn. The audio chunk's process-local `InputText(ctx)` callback resolves final text for that input, excluding interim segments and preserving cancellation and ASR errors. A replacement input interrupts the previous pending callback, including text-only or control-only BOS; late transcripts cannot satisfy another input. It declares the user transcript route before Agent can reply, preserving user-before-reply History order even when ASR finishes later; first reply text does not wait for recognition. By default ASR final text becomes Agent input, with interim text visible only to clients. ASR selection remains independent of the conversation model.

Text input enters the Agent directly. Audio input is streamed incrementally to ASR with its original StreamID; by default the completed transcript becomes one text turn for the Agent. Agent text is immediately pullable and is also queued for TTS in its original order. Synthesized audio and text share the response StreamID, with independent EOS markers for each MIME channel.

Text content is independent of audio timing: voice resolution, TTS session startup, and synthesis do not block subsequent model text. A text EOS carrying content is split into immediately readable content and a deferred empty text EOS; the response epoch ends only after sibling routes finish or are cancelled. Each publisher queues TTS input in order. A new input BOS cancels old TTS work even during voice resolution or startup, and a late provider stream is closed without emitting old audio into the next turn. This boundary also applies to realtime/duplex input: the ASR definite transcript determines when the model starts, and Audio Dock adds no wait for the outer audio EOS or playback cadence.

Continuous audio can produce another ASR transcript BOS without a new caller audio BOS. That boundary first cancels and terminates the old response, then publishes the new transcript and forwards it to the Agent, so the old audio error EOS precedes the replacement reply. History audio sidebands do not trigger this boundary.

A child-provided `ResponseEpoch` keeps its identity and owning input route.
The first chunk of an old response may reach Audio Dock after a replacement
input BOS; Audio Dock must not recreate that epoch from the then-active input.
Text, sibling TTS audio, and the final terminal retain the same epoch. Children
without an epoch continue to use Audio Dock's own input boundary.

The Eino voice adapter enables `PreserveNamedOutputEpoch` for named outputs
that share the `assistant` label. If new input interrupts synthesized speech
while audio is still draining, the replacement terminals retain the original
response epoch. Audio Dock sends the terminal that ends the epoch last so
History can finish recording the interrupted reply before the next turn
reads it. Other adapters keep the default behavior.

Every child Transformer remains responsible for the StreamID or MIME channels it creates. Audio Dock preserves unrelated pass-through routes and validates each child TTS lifecycle by the child's original `(StreamID, canonical MIME)` key. Data before BOS, duplicate BOS, output after EOS, a missing EOS, or a child stream with no MIME lifecycle is a route error. When multiple publishers synthesize the same final MIME channel, Audio Dock merges their validated child boundaries into one final BOS and one final EOS; it owns only that remapped final route and does not repair an invalid child lifecycle.

`ResolveVoice` receives the response StreamID, output node/name, and chunk metadata, and returns the pattern passed to the TTS mux. It is resolved independently for each named publisher inside a response, so named publishers may use different voices. An empty pattern keeps that publisher's text without synthesizing it. RuntimeProfile alias resolution belongs to the product factory, not Audio Dock.

Once an input routes audio to ASR, the ASR transcript EOS commits its text turn. Control-only EOS can arrive before audio EOS while RTP drains; Audio Dock ignores a successful control-only EOS for that audio input and waits for ASR's final text. Error-bearing control EOS follows its existing path; text input and realtime ASR utterances keep their own EOS boundaries.

One Dock supports concurrent `Transform` calls. ASR sessions, Agent runs, voices, TTS sessions, buffers, cancellation, and errors are scoped to one call and StreamID; one failing route does not terminate other calls. Output uses a growable internal queue, so producers do not depend on consumers pulling promptly before provider streams can be drained.

Closing output cancels the corresponding ASR, Agent, and TTS work. An interrupted route drops its unpulled suffix and emits error-bearing EOS markers for announced MIME channels before the next input transcript becomes visible. If TTS is pending but has not announced an audio MIME channel yet, Audio Dock emits a response-level interrupted EOS without fabricating an audio MIME lifecycle. After Agent text EOS, the route waits for every TTS pipe to finish, without a completion deadline or inactivity timer. Provider errors or stream closure without EOS fail the route; interruption, disconnection, or invocation context cancellation cancels TTS and closes its input and output streams. Audio Dock does not execute ToolCall or own provider protocols.

The returned Audio Dock stream belongs to its consumer. `Close` and `CloseWithError` cancel the whole invocation and release pending delivery acknowledgements. Internal producer completion still preserves buffered output for reading. Delivery observers that have already started finish normally, and cancellation terminals cannot create new acknowledgement waits.

`Config.SpeakerVoices` maps speaker names to TTS mux patterns. A response-local incremental parser removes configured `【name】` markers. At most two provider sessions start concurrently for the current and next segment; later segments wait for earlier completion. Output remains ordered and shares the final MIME lifecycle. Every segment must therefore produce the same audio MIME type: the first segment's audio MIME type is fixed for the response, and a later segment with a different one ends the response's audio and text with an error rather than opening a second audio MIME channel. Callers select voices whose TTS patterns share one output format. Without this mapping, `ResolveVoice` continues to select each publisher independently.

When live text drops these markers, process-local `HistoryText` on the same chunk retains the parsed semantic text. It enters conversation History only after delivery acknowledgement and is excluded from Peer and provider wire payloads. Split marker prefixes wait until displayable text is available before they are recorded.

## Continuous narration backpressure

`Config.Backpressure` supports continuous narration from a single publisher and rejects `SpeakerVoices`. Text is published when TTS reads it, forwarding delivery acknowledgement to the text Agent. TTS waits for final consumer acknowledgement after each audio chunk. Client segmentation retains two bounded synthesis batches; native text streaming uses a provider session and confirms delivery before acknowledging a message flush. The TTS input queue has a 4 MiB limit and fails explicitly on overflow. TTS output must support deferred output observation; the product Quota wrapper and Eino input guard preserve that capability.

Whitespace chunks also enter an open TTS input queue in order. Paragraph breaks
cannot overtake text awaiting consumption, so narration and History retain the
model's original paragraph order.

`MessageEnd` flushes the current generation’s remaining text, waits for its audio delivery, and then forwards its text and audio message boundaries. The response keeps one BOS/EOS lifecycle while Workspace History persists each message during playback. Input-BOS cancellation is independent of these delivery waits and releases blocked synthesis and generation. Acknowledgement reaches the server consumer boundary; Mixer and transport still manage playback buffers, so it is not a word-by-word speaker playback receipt.
