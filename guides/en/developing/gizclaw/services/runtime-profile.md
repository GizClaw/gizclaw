# RuntimeProfile and device registration

`RuntimeProfile` is the connection-scoped environment exposed to a device. Administrators create canonical Workflow, Model, Voice, Tool, and Path resources; a Peer cannot create those resources. A Peer may create Workspace state.

## Declarative structure

```yaml
apiVersion: gizclaw.admin/v1alpha1
kind: RuntimeProfile
metadata:
  id: default
spec:
  workflows:
    doubao-realtime:
      resource_id: doubao-realtime-conversation
      tags: [6-8, assistant]
      i18n:
        en: {display_name: Doubao Assistant}
        zh-CN: {display_name: 豆包助手}
    journey:
      resource_id: eino-journey-guide
      tags: [6-8, stories]
      i18n:
        en: {display_name: Journey Guide}
        zh-CN: {display_name: 旅途向导}
  resources:
    models:
      chat:
        resource_id: doubao-seed-2-0-lite
        i18n:
          en: {display_name: Chat}
          zh-CN: {display_name: 对话}
      extraction:
        resource_id: deepseek-v4-flash
        i18n:
          en: {display_name: Extraction}
          zh-CN: {display_name: 信息提取}
      embedding:
        resource_id: qwen3.7-text-embedding
        i18n:
          en: {display_name: Embedding}
          zh-CN: {display_name: 文本向量}
      asr:
        resource_id: volc-bigasr-sauc
        i18n:
          en: {display_name: Speech Recognition}
          zh-CN: {display_name: 语音识别}
    memories:
      assistant-memory:
        layout_id: assistant-memory
        driver: mem0
        connection:
          type: mem0_self_hosted
          endpoint: http://127.0.0.1:18000
    voices:
      cute-pet:
        resource_id: volc-tenant:volc-main:zh_male_naiqimengwa_mars_bigtts
        i18n:
          en: {display_name: Cute Pet}
          zh-CN: {display_name: 奶气萌宠}
```

`workflows` and `resources` are both optional, and omitting one means it is empty. For example, a Profile that only declares `mhs` devices does not need empty objects.

`workflows` is a flat map keyed by alias. Each binding can carry an array of opaque string `tags`. The Server matches tags exactly: multiple requested tags use AND, and an empty selector returns every Workflow. Tags do not define Workflow identity, so changing them does not change an existing Workspace's workflow name. RuntimeProfile create and update validate every referenced canonical Workflow ID, its driver, and the Model, Voice, and Tool aliases used inside the Workflow. Friend and Friend Group Workspaces remain bound to the built-in `system-sfu` Workflow.

Workflow aliases live under `workflows.<alias>` and are unique within a RuntimeProfile. RuntimeProfile supplies Workflow membership, tags, list ordering, and alias-level `en` and `zh-CN` display text. Clients own menu structure, icons, and tag display text.

Each Workflow binding can set optional `sort_order`, a signed int32. Both `server.workflow.list` and `GET /gizclaw/v1/device/runtime-profile` return matching Workflows by ascending `sort_order`, then alias; an omitted value uses zero. Setting a preferred entry to `-1` puts it before ordinary entries in its tag-filtered list without changing its alias, canonical resource, or Workspace. Filtering preserves that order, including the runtime-index and fallback paths. RPC cursor pagination follows the configured order and rejects a cursor from another Profile revision. Model, Voice and Tool bindings reject `sort_order`; their lists retain alias order.

The maps under `resources` bind environment aliases to canonical Admin resource IDs. Model aliases name semantic roles such as `chat`, `extraction`, `embedding`, `asr`, `realtime`, and `translation`; they do not contain provider or canonical Model names. Model and Voice aliases are independent environment variables, not Workflow members. Workflow specs and Workspace parameters store symbolic aliases, so each Workspace reload resolves the latest active binding. The same binary can therefore use production or debug RuntimeProfiles without rebuilding.

`resources.tools` binds Admin HTTP resources, fixed current-Peer MHS operations, or predefined ClientTool procedures. Each Profile Workflow binding explicitly selects aliases through `toolkit.tool_names`; omission injects none. Workspace policies only narrow those aliases. See [Runtime Tools](/en/developing/gizclaw/services/runtime/toolkit).

Every RuntimeProfile alias is 1-63 bytes of dot-separated lowercase kebab-case segments. Undotted names such as `asr` and `extract` identify shared capabilities; names such as `journey.model`, `journey.narrator`, and `story.journey-center-earth` provide independently bindable consumer slots. Each complete name remains one opaque key in a flat map. The Server preserves it exactly and performs no segment lookup, prefix matching, wildcard matching, or fallback from `journey.narrator` to `narrator`. Dotted and hyphenated forms such as `journey.narrator` and `journey-narrator` are distinct aliases. Empty segments, underscores, and leading or trailing hyphens within a segment are invalid.

`resources.memories` is the Admin deployment binding for long-term Memory. Each alias selects one `MemoryLayout`, driver, and typed connection. Driver `mem0` selects Cloud `mem0` (endpoint, API key, Project ID) or self-hosted `mem0_self_hosted` (endpoint, optional API key); driver `volc_mem0` selects its matching connection (endpoint, API key, Memory Project ID). The Profile owns connection values without Credential references or Peer projection. The self-hosted service owns model and vector-store configuration. Driver/connection mismatches, unknown fields, and missing parameters are rejected.

The binding alias identifies the named physical source selected by a Workflow's scalar `memory` field. Within the same Workspace, driver, and physical binding, changing extraction policy, Graph Recall/Observe policy, prompts, or `top_k` does not create another canonical data namespace. Changing the driver or connection can select another source without migrating or deleting the old one. Deleting a Workspace purges only its data in the current binding; see [Memory Store](/en/developing/stores/memory#memorylayout-runtimeprofile-and-workflow).

## MCP servers

`resources.mcp_servers` holds private Streamable HTTP connections. Each Eino
Workflow binding explicitly selects resource access and remote tool names through
`mcp`. The Server shares connections and local resource snapshots across Workflow
generations using the same binding, polls for updates, and retains the previous
version on refresh failure. Configuration, authorization, lifecycle, and examples
are described in [Runtime MCP](./runtime/mcp).

## app_config

`app_config` is stored in the `app_config_json` column of the same RuntimeProfile row. Creation, updates, and every read path preserve the original string values. Omitted configuration is stored as JSON `null`, and an explicit empty map as `{}`; both represent no configuration and clear previous values on update. Initialization adds the column to existing tables that lack it while preserving other fields and versions. Administrators must resubmit configuration that was never stored.

`spec.app_config` is the optional opaque configuration downlink for the device itself. It puts device-owned product configuration into the RuntimeProfile the device already selects, so switching environments does not require a firmware rebuild. It is a key-value map: keys use exactly the RuntimeProfile alias syntax shared with every other binding (1-63 bytes of dot-separated lowercase kebab-case segments), and values are arbitrary strings.

The Server stores and returns each value verbatim: it never parses, trims, re-encodes, or checks whether a value is JSON. The encoding is the device's choice. The Server validates only the key syntax, a 4096-byte ceiling per value, and a 64-entry ceiling per profile, and rejects a write whose keys collide after normalization. Key syntax and the byte ceiling are both enforced during normalization: OpenAPI 3.0 has no `propertyNames` keyword and its `maxLength` counts characters, while Clients decode into static buffers sized in UTF-8 bytes, so normalization is stricter than the schema.

```yaml
spec:
  app_config:
    ui.theme: dark
    app.entrypoints: |
      {"home": "/tab/home", "settings": "/tab/settings"}
    feature.flags: beta-voice,beta-pet
```

app_config keys and binding aliases such as Workflow, Model, Voice, and Tool are independent namespaces and do not participate in global alias uniqueness: `chat` under `app_config` and `chat` under `resources.models` do not collide.

Clients read it through `server.app_config.list` and `server.app_config.get` and have no write method. Every device bound to one RuntimeProfile reads identical content; there is no per-Peer configuration. Any registered device holding that binding can read every key and value, so credentials, API keys, and other secrets must not be stored here; credentials stay in Credential and ProviderTenant, resolved on the Server and never projected.

app_config participates in spec normalization and revision computation, so changing configuration publishes a new revision and a Client can cache the revision and skip a refetch while it is unchanged.

The normalized spec has an opaque deterministic revision. Catalog list/get responses include the RuntimeProfile ID and revision. Pagination cursors are revision-bound. Each list, get, Workspace reload, and standalone Speech call obtains one current profile snapshot; a concurrent update affects the next operation.

RuntimeProfile create and update validate the complete dependency graph before publishing a revision. Snapshot reads, including Workspace reload, trust that persisted revision and do not traverse Workflow, Model, Voice, Tool, or Memory dependencies again. Each consumer resolves only the exact bindings it uses; an unavailable selected dependency fails in that consumer, while unrelated unavailable resources do not block the snapshot or an unaffected Workspace.

## RegistrationToken

A `RegistrationToken` is an ordinary Admin-managed binding resource with caller-supplied `metadata.id`. Its required `spec.token` uses `runtime_profile_id` to select one canonical RuntimeProfile ID and may independently use `firmware_id` to bind one Firmware ID. Admin create, put, get, list, delete, apply, and show all use the same readable state. The Server persists that complete state and maintains a unique token index; changing the token atomically updates the index, and applying the same ID and configuration is unchanged.

RuntimeProfile and RegistrationToken have independent deployment ownership. Raids provides reusable
base resources plus the public `RuntimeProfile/default` and
`RegistrationToken/default-runtime` contract. Desktop consumes that pair for local Servers; its
deterministic UUID is a public enrollment identifier, not an Admin credential. Product platforms and
other deployments still own their RegistrationTokens and may independently install default or
product-specific profiles and bind explicit tokens to either.

`server.register` associates the connection with the RuntimeProfile and persists canonical RuntimeProfile and optional Firmware IDs internally. The `runtime_profile_name` wire field carries the canonical RuntimeProfile ID verbatim because RuntimeProfile has no separate Peer name; this is the normal Peer-name projection rule, not a compatibility field. Registration returns no Firmware identity. The Server resolves Firmware only from the internal `firmware_id` binding, and `server.firmware.get` returns the selected channel configuration. Owner-bound Workspaces resolve the current revision from the persisted canonical RuntimeProfile ID even while the owner is offline; a later successful registration replaces the owner's selection. Neither RegistrationToken nor Peer stores a Firmware channel: stable, beta, or develop selection remains device-owned. Updating or switching the profile changes the environment used by later operations; it does not rewrite Workspace context or persisted internal bindings.

RegistrationToken performs registration through `server.register` on a reliable Peer connection. With the [registration-token admission policy](../server/security-policy), the same token can also be sealed inside a WebRTC offer for a read-only admission check. That check binds no owner, firmware, or runtime, and does not pass the token through Conn. Other Public HTTP endpoints do not accept RegistrationToken. Neither handshake nor registration logs include submitted tokens.

### Lifecycle and activation

Admin create/put and declarative `spec` accept `enabled` (defaults to true), `expires_at` (RFC3339 timestamp; null or omitted means no expiration), and `max_activations` (nonnegative integer; null or omitted means unlimited). Expiration is exclusive; zero capacity prevents new activations. Admin get/list/create/put/delete responses include the current `activation_count`.

An activation is a new public key's first successful `server.register` with that token. SQL `registration_token_activations` has a unique `(token_id, peer_public_key)` key and records the first `activated_at`; its row count is the activation count. Repeating the same token/public-key registration is idempotent, including after the administrator disables, expires, or restricts the token. Deleting a token or replacing its value makes the old value invalid. Deletion removes its activation records but retains existing owner/firmware bindings.

`server.register` is authoritative. A transaction locks the token configuration, checks enabled/expiration/capacity and previous activation, inserts the activation, and writes the RuntimeProfile and firmware binding in `runtime_profile_owners`. PostgreSQL uses `FOR SHARE` for unlimited tokens: different public keys can register concurrently, while administrative updates and deletes wait for their transactions to commit. Limited tokens use `FOR NO KEY UPDATE`. Registration explicitly uses Read Committed and counts activations in a separate statement after obtaining the exclusive lock, so the count includes a last slot committed while waiting. If an administrator adds a limit while the shared lock waits, registration rolls back before opening an exclusive transaction, avoiding a lock upgrade deadlock. SQLite retains its writer reservation before snapshot reads to avoid concurrent read-to-write upgrades. Exactly one new device can claim the last slot.

Unlimited admission and registration do not scan activation totals. Repeated registration checks the activation's unique key and skips reinserting an existing record. New limited activations still count inside the transaction; Admin responses always return the actual `activation_count`. Every registration protects token configuration until commit without substituting a cached decision. Rejection returns `PermissionDenied`; SQL failure rolls back the whole transaction. Connection snapshots publish only after commit. Peer firmware reads prefer this SQL binding, falling back to existing Peer data when no SQL firmware binding exists.

Administrators may extend or shorten expiration and raise or lower capacity, including below current usage. Edits preserve incarnation / row_version optimistic concurrency and return 409 on conflict. Null or omission clears nullable limits; omitted enabled resets to true. Restrictions prevent new activations without revoking devices: available known Peers can reconnect without credentials. Handshake preflight is read-only and reserves no slot; a device that loses capacity before register receives a rejection without a partial binding. Administrative recovery becomes visible after at most one second of negative caching; the independent failure budget can still deny queries within its window.

Initialization adds columns to old databases with PostgreSQL `ADD COLUMN IF NOT EXISTS` or SQLite column inspection followed by `ADD COLUMN`. Existing tokens remain enabled, unexpired, and unlimited. Migration does not infer historical token activation ownership; existing bindings and credential-free reconnects remain available.

```yaml
spec:
  token: device-enrollment
  runtime_profile_id: default
  enabled: true
  expires_at: "2035-01-01T00:00:00Z"
  max_activations: 100
```

CLI `admin registration-tokens create/put -f` accepts the corresponding JSON fields. Terraform `gizclaw_resource` uses the same spec and preserves omitted defaults without perpetual plan drift. `web/console` is a monitoring console and has no RegistrationToken management page.

## Peer surface and ownership

- Workflow, Model, Voice, and Tool list/get return safe scoped-name projections only. An AST Workflow projection includes its Workspace language-pair default so a client never infers behavior from a dynamic name. Projections do not expose Admin resource IDs, providers, tenants, credentials, owners, or private HTTP execution routing. Tool projections include their fixed hardware instance or procedure target.
- Workflow list accepts multiple tags as an AND filter. Workflow get uses the name projected by the current RuntimeProfile. There is no `source=runtime|owned` selector.
- Workflow, Model, Credential, and Tool create/put/delete are not Peer RPC methods. Admin owns canonical resource management.
- Workspace create requires `workflow_name`; Workspace list has no required filter. The Server stores the workflow name as an internal Workspace label and does not return generic labels through Peer RPC. The same typed create capability is used by OpenAI Conversation creation; Admin cannot create or apply a Workspace.
- A removed Workflow binding does not hide or delete its Workspace. List/get still return it, while reload/run fails with not found until the same Peer name is restored.

Firmware remains an independent Admin resource and is not part of the RuntimeProfile projection. A RegistrationToken may bind its Firmware ID independently of the RuntimeProfile, without binding a channel. Credentials and ProviderTenants remain Server-only dependencies of canonical Model and Voice resources.

RuntimeProfile uses SQL `runtime_profiles`, `registration_tokens`, `registration_token_activations`, and `runtime_profile_owners`. Resource configuration remains JSON; identities, versions, limits, and bindings use separate columns. Lists push cursors and limits into SQL. Profile/token updates and deletes compare incarnation and row_version. Registration and snapshot publication serialize by owner within each process. PostgreSQL allows unrelated owners to share unlimited tokens concurrently; exclusive token row locks enforce finite capacity across processes.

At initialization, `services/runtime/runtimeprofile` builds a pure in-memory SQLite index from every persisted RuntimeProfile. Persistent SQL remains authoritative and stores each complete Profile. The memory database splits each Workflow, Model, Voice, Tool, Memory, app_config, safety fence, and MHS v0 device into a separate `(runtime_profile_id, kind, name, value_json)` row, with Workflow tags in searchable rows. `Index.ListProfileIDs` enumerates all Profiles, `Index.GetEntry` resolves one Profile ID/kind/name, and `Index.ListEntries` reads entries across Profiles by kind, and `Index.ListWorkflowsByTags` uses AND semantics for opaque tag strings without disk access. The device Workflow catalog also filters through this SQLite snapshot at a matching Profile revision. These internal reads do not expose credential-bearing entries to Peers. A published memory SQLite instance is read-only. After a local RuntimeProfile commit, the Server builds and publishes a new instance; it also rebuilds every five minutes. Publication atomically switches readers to the new instance and closes the old one. A durable write returns success after commit even if refreshing the memory snapshot fails; the Server logs the failure, revision-aware reads retry it, and the five-minute rotation retries it. Writes by other Servers appear on the next rotation, or earlier through `RefreshMemoryIndex`. Shutdown releases the memory database, and startup rebuilds it from persistent data.

Persistent Profiles are read in canonical-ID batches of at most 64. Each SQL cursor and connection
lease is released before invoking the memory-index consumer, so slow construction does not hold
the business SQL connection. The scan captures an upper ID; later IDs enter a subsequent refresh.
Concurrent changes do not form one global point-in-time snapshot. Each complete Profile retains
its persisted revision, device reads still verify the current revision, and failures retain the
published index. Consumer errors or cancellation stop construction without publishing partial results.

Admin creation and updates require registration-token input to fit within 512 UTF-8 bytes, rather than 512 characters, matching the admission value limit. Oversized input returns 400 before persistence.

## Workspace safety fences

The six AI Workspace parameter variants use the optional string `safety_fence_level` to select a stable identifier in RuntimeProfile `spec.safety_fences`. An identifier starts with a lowercase ASCII letter and contains 1–64 lowercase letters, digits, `_`, or `-`; each Profile defines a nonempty set of independent levels, with no fixed level count in GizClaw. GizClaw defines no names, ordering, strictness, or prompt text, and never inherits or concatenates prompts. Each complete `prompt` contains 1–4096 Unicode characters; optional `display_name` contains 1–128 characters. This synthetic example is not product wording:

```yaml
spec:
  safety_fences:
    alpha: {display_name: Alpha, prompt: Complete alpha test rule}
    bravo: {display_name: Bravo, prompt: Complete bravo test rule}
    charlie: {display_name: Charlie, prompt: Complete charlie test rule}
    delta: {display_name: Delta, prompt: Complete delta test rule}
```

Devices discover the bound Profile's available names and display labels in `server.workflow.list`'s `safety_fences` response. API key holders can also read IDs and labels from `GET /gizclaw/v1/device/runtime-profile`. Both catalogs are sorted by identifier, carry the current Profile revision, and omit prompt text. The Workspace stores and returns the selected `safety_fence_level`. Omitting it from `server.workspace.parameters.set` or `server.run.workspace.reload-with-options.parameters` preserves the stored selection. An explicit empty string or malformed ID is rejected on write. The common patch has no clear operation; Admin `put` can remove the parameter property, after which the Workspace runs without a fence. Old Profile `general` and `child` properties remain ordinary map entries. A stored `off` is an ordinary ID and resolves only if the Profile defines it. The old Protobuf enum varint tags are reserved; clients must send the new string fields, and old requests cannot be mistaken for another level.

Selection is optional: a Workspace with no selection runs without a fence and its Workflow receives an empty string, whether or not the Profile defines fences. A system-prompt-capable Workspace that selects an ID its Profile does not define fails reload explicitly instead of falling back to no fence. Errors identify the Workspace, ID, and Profile; with a selection, unavailable Profiles and invalid prompts also fail. Configuration changes and reload read the owner's current Profile snapshot: removing a selected ID causes the next reload to fail. Parameter persistence and reload are separate transactions; a failed reload retains the selection until the Profile is fixed or an available ID is selected.

GizClaw provides the selected complete prompt as a named Workflow variable. Each Workflow, including one inside a raid, decides whether and where to use it. Age tags remain separate content metadata; choosing a fence does not rewrite a raid's own prompt.

| Driver | How a Workflow references the fence |
| --- | --- |
| Eino | The reserved `input.safety_fence` binding (`string`), inherited by batch, race, and subgraph runs; bind it into a prompt node with `inputs: {safety_fence: {from: input.safety_fence}}` and use it in the template. |
| Doubao Realtime, Doubao Realtime Duplex, DashScope Realtime | The `${input.safety_fence}` placeholder in Workflow or Workspace `instructions`. The fence travels as the `safety_fence` transformer pattern parameter; peergenx replaces every placeholder and trims surrounding whitespace while building the transformer, and passes instructions without the placeholder to the provider unchanged. The dotted name keeps the `${NAME}` environment expansion of `gizclaw admin apply` and the Terraform provider from consuming it. |

The current ASTTranslate provider path has no system-prompt entry point: syntactically valid IDs are stored, but provide no variable and never resolve the Profile. SFU system Workspaces accept syntactically valid IDs without storing or resolving them.

A fence is a system prompt sent to the model. Its effectiveness depends on the selected model; this configuration does not implement a separate content moderator.

## Audio input and ASR

Each Workflow binding selects `ptt_asr_model` and `realtime_asr_model` from this Profile's `resources.models` aliases. ASR and conversation Models are selected independently. AudioDock publishes all ASR transcripts; Eino PTT audio Graphs receive original audio alongside ASR, while text-dependent Graphs and continuous realtime input consume ASR final text. Both modes can share one ASR Model.

The current input mode prefers its own ASR alias. If that field is omitted or `null`, it falls back to the other mode's alias. A single configured alias can serve both PTT and realtime; ASR still runs in the current input mode. An explicitly invalid alias does not trigger fallback. Eino accepts text only when both fields are omitted or `null`. Doubao Realtime can omit ASR to retain native provider audio or select independent ASR and use provider text input.

```yaml
spec:
  workflows:
    assistant:
      resource_id: eino-assistant
      realtime_asr_model: asr
      i18n:
        en: {display_name: Assistant}
        zh-CN: {display_name: 助手}
  resources:
    models:
      asr:
        resource_id: volc-bigasr-sauc
        i18n:
          en: {display_name: Speech recognition}
          zh-CN: {display_name: 语音识别}
```

This example selects the same ASR for both modes. Graph and conversation Model audio capabilities determine whether PTT original audio enters Eino directly. Workflow does not select ASR; legacy `eino.voice_adapter.asr_model` is accepted but ignored. Workspace selects the input mode only.

RuntimeProfile writes validate that:

- These fields appear only on Workflow bindings, contain valid Model aliases, and reference `kind: asr` resources bound in `resources.models`.
- External ASR is supported by the `eino` and `doubao-realtime` drivers. The current `doubao-realtime-duplex` and `dashscope-realtime` Adapters accept only audio; Profile writes reject external ASR for them.
- All aliases for one canonical Workflow ID must have identical effective PTT and realtime ASR selections after fallback. Their stored fields can differ when they resolve to the same selections, because Workspaces store canonical IDs.

Both fields participate in Profile revisions and are not projected as writable Peer parameters. Each reload resolves the owner's current Profile. ASR construction failure fails reload without changing paths. Direct audio support depends on the bound Model and driver; see [Eino audio input path](/en/developing/gizclaw/services/ai#eino-audio-input-path).

## MHS v0 hardware manifest

RuntimeProfile owns `spec.mhs.v0`, which declares HWD instances on a product rather than accepting a device report. Each entry has an `id` and an `hwd` type; one HWD may have multiple distinct IDs. `api/proto/rpc/payload/mhs_v0.proto` defines its read and write fields.

```yaml
spec:
  mhs:
    v0:
      devices:
      - {id: display.main, hwd: display}
      - {id: led.left, hwd: led}
      - {id: led.right, hwd: led}
      - {id: battery.main, hwd: battery}
```

IDs are unique across the manifest, case-sensitive and at most 64 ASCII bytes matching `^[a-z][a-z0-9]*([.-][a-z0-9]+)*$`. HWD is one of wifi, ble, modem, battery, mic, display, led or speaker. Description and natural-language tags are optional. Create, PUT and apply validate the whole manifest before storage. `runtime_profiles.mhs_json` persists it and contributes to the spec revision. The control manifest endpoint projects only this hardware catalog, works offline and returns `{"devices":[]}` when unconfigured. See [Public API](/en/developing/api/http/public#mhs-v0-hwds).


## Quota

`spec.quota` is an optional discriminated policy. Omission/null defaults to unlimited; explicit `{type: unlimited}` also skips quota checks. `{type: custom, endpoint: ..., api_key: ...}` binds the external Quota HTTP API and requires both valid fields. Supplied empty, incomplete or unknown policies are rejected. SQL `runtime_profiles.quota_json` stores absence as null and explicit policies as tagged objects; quota participates in the Profile revision. Usage persistence is independently optional, while custom policy requires SQL usage for reports. See [Quota](/en/developing/api/http/quota) for the protocol, background refresh, usable expiry and Docker acceptance.

## Profile Tool aliases

`resources.tools` uses dedicated source bindings. `workflows.<alias>.toolkit.tool_names` controls runtime opt-in. Workspace aliases can only narrow it. HTTP resource IDs, fixed current-Peer MHS instances and predefined ClientTool programs use the same [runtime catalog](./runtime/toolkit). Legacy Workflow fixed Tool IDs grant nothing. Devices report concrete MHS instance capabilities through `client.rpc.methods.list.mhs_v0`. The catalog treats missing capabilities as unknown by default.
