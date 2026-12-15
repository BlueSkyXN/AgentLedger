# Source Adapters

每个 adapter 必须输出：稳定 Session、事件 identity、有效 timestamp、模型证据、token buckets、accounting method/profile、parser version 和 event granularity。Adapter 只选择权威 usage 来源，避免 request event 与 session summary 同时导入造成重复计数。

## 公共规则

- timestamp 必须有效，token 必须非负。
- 无 native Session ID 时只允许 source-root-relative Session path；不能用 absolute source file。
- 稳定 native event identity 不含 model、token、provider、cost 或设备。Claude 缺 request ID 的 message ID 可能被网关复用，此类消息额外以来源 timestamp 区分调用；不能用导入时间或文件修改时间代替。
- 一条 source record 拆多个 model/segment 时必须提供稳定 `identity_subkey`。
- 没有 native event ID 时优先使用 Session 内稳定的 `session_record(line + subkey)`；line 只在 source-root-relative Session 内解释，不与 absolute path 组合。
- 最后才用 `content_fallback`；它只保证完全相同内容重复 skip。
- 完整 source JSON 只在解析期存在；不保存正文或 raw usage。
- `raw_sha256` 是原始记录诊断 hash，不等于结构化 `content_sha256`。
- JSONL 来源（Claude、Codex、Gemini、Copilot、Cursor、WorkBuddy）逐行读取，单行上限 64 MiB。超过上限的行只跳过该行（不缓存整行内容）；行号照常计数，因此依赖行号的 identity 不变；同一文件其余记录照常导入，并输出 `skipped N oversized line(s)` parse warning。此前超长行会让整个文件解析失败。

对于使用原生会话及事件 ID 的记录，在已配置的来源中移动同一份日志后，导入和合并会验证原生身份和原始记录哈希。依赖路径定位的记录仍按各自的来源规则处理。扫描范围限于各适配器支持的目录和文件格式。

## Claude Code

```text
channel = claude
source_product = claude-code
provider = anthropic（来源模型正常化可修正）
parser_version = claude-v2（单条）或 claude-v3（已核实的多块回复）
event_granularity = request
```

Session 优先原生 session ID，回退到 Claude source-root-relative project/session path。事件优先 message ID，再用 request ID；message 内多 segment 通过 subkey 分开。optional/null 字段用结构化 JSON 类型判断，不把字符串匹配当 schema。

Token 使用 `claude_usage_sum`，包括 input、output、cache creation、cache read。来源 cost 不落库。缺 request ID 时按 Session、message ID 与来源 timestamp 去重，并把 timestamp 写入 identity subkey；同一时刻重复写入时，保留分项更完整的一条；sidechain 重放只在对应 Session 内匹配。旧 `claude-v1` 无 request ID 记录按原始 timestamp 升级 identity，避免再次导入产生重复；已被旧逻辑丢掉的调用需要从保留的源日志补回。

同一个文件内，缺少 `requestId` 的主回复可以通过 `uuid` 和 `parentUuid` 连接多个内容块。要求会话、消息 ID、模型、输入和缓存分项一致，时间及输出不回退。中间的用户消息只能包含本回复发起的工具结果。首块保留原始身份和时间，输出取最后一个已核实的值。再次写入的同源块不重复计量。独立请求、无法建立引用关系的消息和 sidechain 保留各自原有规则。回复链和分叉边界的判断参考了 [ccusage](https://github.com/ccusage/ccusage) 的实现，见 [MIT 许可](ccusage-LICENSE.txt)。

跨会话历史副本需要相同的消息 ID、请求或 UUID 证据、时间、模型和完整用量。缺少请求 ID 时，解析器使用原生消息 UUID 与分段位置的摘要，缺失 UUID 时保留原有会话边界。旧账本行只有在原始记录完全一致时才补充摘要。

`usage.iterations` 中的 `advisor_message` 按自己的模型和 token 分项形成独立事件，使用 iteration 位置作为稳定子标识；普通 `message` iteration 不再次累计。各个 message 的 TTL 分项齐全、合计与顶层缓存写入总数一致时，使用它们的 1h 合计。无法核对时沿用顶层拆分。嵌套 AgentProgress 包装同样支持，顾问缓存 TTL 分项独立读取。

缓存写入的 TTL 拆分读取 `usage.cache_creation.ephemeral_1h_input_tokens` / `ephemeral_5m_input_tokens`，写入 `cache_creation_1h_tokens`；只有 5m 字段时 1h 记为 0，`cache_creation` 缺失或为空对象时为 `NULL`（未知），1h 超过 `cache_creation_input_tokens` 时截断到总量。TTL 不能由订阅/API、主对话/subagent 推断：同一订阅主对话在超出套餐额度后会从 1h 降为 5m，各模型的 subagent 行为也不同，因此必须逐事件读取。

## Codex

```text
channel = codex
source_product = codex-cli
provider = openai（可由明确来源证据覆盖 unknown）
parser_version = codex-v2
event_granularity = request
```

Session 优先原生 session ID，回退到 `sessions`/`archived_sessions` root-relative path。事件优先明确 event/message/request ID；都缺失时使用 `session_record(line + subkey)`。后到的 `task_complete.turn_id` 只补关联 metadata，不重写已经可导入的 usage event identity，也不保存 timing。

`ledger` 对累计 `total_token_usage` 做 per-session reset-aware delta；`ccusage_compatible` 优先 `last_token_usage`，缺失时用累计 delta。source total 是权威 `total_tokens`；缓存 input 从 raw input 分离，reasoning 可能包含在 output 中。当累计 counter 局部回退导致已知分项不能完整解释 source total 时，保留 source total、把分项限制在 total 内并标记 `observability_level=partial`，不会把分项缺口伪造成某个 token bucket。该情况按 `codex_accounting_partial` diagnostic 汇总。replay matcher 继续 fail-closed。

同一 `task_started.turn_id` 内，交错写入的累计序列可能出现回退。默认口径用本次累计减去 `last_token_usage`，核对先前累计快照的输入、缓存、输出、推理及总量。全部吻合才恢复该增量。重复的累计与单次快照在响应身份一致时只计一次，不推进有效基线。真实重置仍按新段处理。未能解释的回退保留原计量并报告 `codex_counter_unresolved`。普通 `token_usage_record` 的响应 ID 只在解析期间关联，相邻累计增量与请求用量吻合时，可在同批文件之间识别相同响应的副本。只有聚合用量相等不足以合并独立请求。

默认发现 `sessions` 与同级 `archived_sessions`；同一 Codex home 下相同相对路径优先活动副本，不跨不同 home 按路径去重。Codex `local_thread_store_compression` 冷压缩产生的 `<name>.jsonl.zst` 同样被发现和流式解压（zstd，多帧兼容），session 兜底身份剥掉完整 `.jsonl.zst` 后缀，压缩前后同一 session 身份不变；同基名 `.jsonl` 与 `.jsonl.zst` 共存时按未压缩副本去重，损坏的压缩流按普通 parse error 隔离。

有 `session_meta.payload.history_base` 时，按 `thread_id` 在已发现的文件里定位父线程或上一日志段。用解压后的 `end_byte_offset` 和 `end_ordinal_exclusive` 同时校验分叉位置，从边界内最近的累计用量开始计算差值。中间段没有用量时继续沿引用回查。引用缺失、循环、边界不一致或准备后文件发生变化时，隔离受影响的文件。

对没有历史引用的子会话，仍比较父会话在分叉前的用量序列。若同一父线程分为主文件和多个独立命名的段，只有子会话首条累计值与本次用量一致、时间有效且用量与各父段均不匹配时，才按独立起始计量。`codex_replay_exact` 和 `codex_replay_rewritten` 统计因重放被跳过的用量，后者依据开头密集写入的时间间隔识别。

父会话只复制末段时，可用至少两个连续匹配的用量识别后缀。原生 `thread_settings_applied` 或 `token_usage_record` 的 `thread_id` 明确指向子会话后，停止排除父历史。缺父文件时，只有能确认归属的尾段才按新边界恢复，首条缺少累计基线时仅计明确的单次用量。未标明线程的旧版 spawn 可用首个原生请求记录划界，手动 fork 不沿用该推断。旧格式的密集重放仍使用间隔规则，此类诊断不能用来直接删除账本行。

独立压缩调用通过 `token_usage_record.payload.response_id` 与 `compacted.payload.compaction_response_id` 配对，支持两种记录顺序；仅补计尚未被相邻普通累计观测覆盖的用量。不配对的请求记录不额外计入，配对 response ID 采用全局 request identity，复制到子会话不会重复统计。压缩记录不推进普通累计基线，也不覆盖当前主请求模型。

`thread_settings_applied.thread_settings.service_tier` 的 priority/fast、default/standard、flex、batch、ultrafast 被规范化后保存在 `accounting_profile` 的 `;service_tier=...` 后缀中，schema v4 不扩列。缺少该键保持原值，明确但未知值清空；价格匹配读取此后缀，未记录档位时不猜测。旧记录可补齐未知档位，两个已知档位冲突仍拒绝。内置价表对 GPT-6 Astra 和 GPT-6.1 Sol 的明确 ultrafast 档位使用 [ccusage 的 6 倍估算规则](https://github.com/ccusage/ccusage/blob/61271ec678b31137d112d03581962e820a2017fb/rust/crates/ccusage-core/src/ultrafast-multiplier-overrides.json)，其余没有专用档位费率的模型沿用基础估价。

## Cursor

```text
channel = cursor
source_product = cursor-agent-exec
provider = unknown
parser_version = cursor-agent-exec-v1
event_granularity = request
```

只扫描 `exthost/anysphere.cursor-agent-exec/Cursor Agent Exec*.log` 中的 `Setting token details for client token ring` usage 行。`usedTokens`、`inputTokens`、`outputTokens`、`cacheReadTokens`、`cacheWriteTokens` 必须全部存在、非负，并满足：

```text
usedTokens = inputTokens + outputTokens
cacheReadTokens + cacheWriteTokens <= inputTokens
```

Cursor 的 `inputTokens` 是包含 cache 的 raw input。canonical `input_tokens` 会减去 cache read/write，`source_total_tokens` 保留 `usedTokens`；全零行跳过，非法行聚合 warning 后跳过。来源未提供 provider、request ID 或 conversation/composer ID，因此 provider 保持 `unknown`，Session 使用 `cursor-agent-exec/YYYY-MM-DD` 本地日期日志桶，不能解释成 Cursor UI 对话。日期桶不依赖文件名，日志轮转或移动不会改变 Session key。

事件使用 global `content_fallback`，语义包含毫秒 timestamp、action、model 与完整 token 分项，因此日志复制、轮转和重复 import 不重复累计。若两个真实调用在同一毫秒具有完全相同的上述字段，来源证据无法区分，adapter 会按同一事件处理。

## GitHub Copilot

同时发现 OTel 与 session-state，再按有效用量协调；空 OTel 文件不会排除历史 session-state。OTel request events：

```text
source_product = copilot-otel
parser_version = copilot-otel-v1
event_granularity = request
identity = trace+span → response ID → interaction ID
```

每条非空 `session.shutdown.data.modelMetrics.<model>` 作为该运行分段的模型用量：

```text
source_product = copilot-session-state
parser_version = copilot-session-state-v2
event_granularity = session_model
identity = shutdown ID + model subkey
```

同一 Session/规范化模型的 shutdown 覆盖 start/resume 至 shutdown 区间内的 OTel；无开始记录时使用来源 `sessionStartTime`，也缺失时仅以 shutdown 为上界。其他 Session、模型或 shutdown 之后的 OTel 保留。已入库且本次源记录再次证明被覆盖的 OTel，与汇总写入在同一事务中替换；不是依据文件存在与否清空数据。多个 shutdown 仍按分段相加，不盲目做跨 resume 累计差分。

OTel 已有 trace/span identity 时，后补 response/interaction ID 只作为关联 metadata，不改变 event identity。OTel 保持 `input_includes_cache_read` 口径；session-state 使用 `input_includes_cache_read_write_output_includes_reasoning`：input 同时减去缓存读/写，reasoning 仅为 output 子项，total = raw input + output。旧版 session-state 行仅在字段符合旧算法且分项可解释时自动规范化；其他冲突仍拒绝。`requests.count`、request cost、premium/nano 指标和 duration 不落库，也不形成跨 Agent KPI。session-state 无 shutdown ID 时使用 `session_record(line + model)`；不能制造统一 shutdown ID，也不能把 absolute `path:line` 放入 identity。`raw_sha256` 对完整 source record 求值。

## Gemini CLI

```text
channel = gemini
source_product = gemini-cli
provider = google
parser_version = gemini-v1（usageMetadata）/ gemini-v2（聊天与 stats）
event_granularity = request / session_model
```

从 root/response 的 usage metadata 读取 prompt、cache、candidates、thoughts/reasoning、tool-input 和 total；按 `gemini_usage_v1` 验证包含关系。扩展原生 Session/event/message/request/response candidate；无稳定 event ID 时使用 `session_record(line + subkey)`。缺稳定 Session、timestamp，token 为负或 total 不守恒的记录拒绝。

同时支持聊天 JSON 的 `messages[].tokens`、JSONL metadata 加 `type=gemini` 消息，以及 `stats.models.<model>.tokens` / `result.stats`。会话与模型来自显式记录上下文，时间仅使用来源 message/created_at/startTime，不使用文件修改时间。重复消息按原生 identity 合并，同批同会话/模型存在有效明细时不再叠加 stats 汇总；stats 以会话、模型和来源时间区分。JSONL `$set` 中的 metadata/旧版 messages checkpoint 会解析；不从正文、工具显示文本或 `$patch` 推断 token。

## WorkBuddy

```text
channel = workbuddy
source_product = workbuddy
parser_version = workbuddy-v1
event_granularity = request
identity = root id + native session
```

`rawUsage.prompt_tokens` 拆成非缓存 input、cache read、cache creation；completion 包含 reasoning，`total_tokens` 使用来源总量并由 `workbuddy_raw_usage_v1` 验证。部分 Gemini 路由把 thinking 记在顶层 `rawUsage.reasoning_tokens`、不计入 completion，此时来源总量等于 prompt + completion + reasoning，reasoning 并入 output；`completion_tokens_details.reasoning_tokens` 超过 completion 时视为拆分未知（reasoning=0、`partial`），保留来源总量而不丢弃整条请求。`auto` 是路由状态，保存 `model_normalized=unknown`、fallback/policy-zero；credit、正文、URL、key 和完整 providerData 不落库。

## ZCode

```text
channel = zcode
source_product = zcode-cli-db
parser_version = zcode-model-usage-v1
event_granularity = request
identity = model_usage.id + native session
```

只读 `~/.zcode/cli/db/db.sqlite` 的 `model_usage` 表（默认路径 `~/.zcode/cli/db`，可显式配置数据库文件或目录）。schema 探测 fail-closed：`model_usage`/`session` 缺列或缺表时整库拒绝，不做猜测式解析。

Session 使用 `session_id`（join `session` 取 `path`，缺失回退 `directory` 作为 project path）；事件使用 `model_usage.id`，同一 `logical_request_id` 的多次 attempt 各自成事件，不折叠。`query_source`（main_turn/subagent/…）只保留在解析期 envelope，不参与 identity。

Token 按 `zcode_model_usage_v1` 归一化：来源 `input_tokens` 包含 cache read 与 cache creation，拆成非缓存 input、cache read、cache creation；`output_tokens` 包含 reasoning；total 优先 `provider_total_tokens`，缺失回退 `computed_total_tokens`，两者不一致或与分项不守恒的行拒绝。全零 usage 行跳过；error/cancelled 但有真实 token 的调用导入。

如果推理用量超过输出，只有 `provider_total_tokens`、`computed_total_tokens` 和输入加输出三者一致，且缓存拆分有效时才保留请求。此时保留完整输出，推理拆分未知（`reasoning_tokens=0`、`observability_level=partial`），计入 `zcode_reasoning_split_unknown`。缺少供应商总量的异常拆分仍跳过。

`model-io-*.jsonl`、`turn_usage`、`raw_usage_json`、`provider_metadata_json`、message 正文与 error 文本不读取也不落库；`provider_id` 列是路由 plan/account 而非模型厂商，事件 provider 由模型家族推导（glm→zai 等）。

## Antigravity (AGY)

```text
channel = antigravity
source_product = antigravity
parser_version = antigravity-v2
event_granularity = request
```

默认发现 `~/.gemini/antigravity`、`~/.gemini/antigravity-cli`、`~/.gemini/antigravity-ide`、`~/.gemini/antigravity-backup`、`~/.gemini/antigravity-acp` 与 `~/.config/antigravity` 下的 `conversations/`。可配置父目录、conversation 目录或数据库文件，支持相对路径。每个库在同一个只读 SQLite 事务中读取 `gen_metadata.data`、`steps.metadata` 和 `trajectory_metadata_blob`。

AGY 可能把同一笔用量写入 generation 和 step。adapter 在同轮导入中收齐各库观测，再按带类型的 response、provider-assigned、message ID 归并镜像。仅一侧有 ID 时，需要来源行关联和一致的用量才能归并。主尝试镜像从 retry 列表中去除，独立无 ID 的 retry 使用来源表、行和尝试位置作为会话内身份。入账时，同一请求新增的身份标识会关联到已有事件。检测到多个可匹配的历史事件时报告冲突。

导入时在同一事务中为已有 Antigravity 事件建立内存别名索引，每次新增或更新后同步索引。单条证据冲突只拒绝该条。数据库写入失败会回滚本批 Antigravity 写入。

时间优先使用 generation 的请求时间，其次使用关联 step，最后用 trajectory 时间兜底。缺少有效时间的用量计入 `antigravity_skipped_missing_timestamp`。后续取得更高优先级的时间时可以修正事件日期。同一优先级的明确时间冲突由账本拒绝。

`antigravity_model_usage_v1` 的总量是非缓存输入、缓存写入、缓存读取和完整输出的和。单条观测的可见输出与推理之和高于报告总量时，采用观测分项。归并镜像时优先选择带一致报告总量的观测，在总量一致时优先保留有推理证据的拆分。两部分均按输出费率估算。

模型优先使用本次请求的枚举和显示名。只有内部编号时，可以用同库生成记录中该编号一致的规范化模型名补齐。该编号出现冲突名称时，重导会撤回已保存的上下文推断并保留占位符，直到取得请求自身的模型证据。generation 可用同一会话中此前的模型信息作上下文，未解析出厂商时 provider 为 `unknown`。

使用 v0.4.1 重导可以修正已经入库的输出拆分和错配的占位符原名。无原生请求 ID 的旧记录只有在会话、行、时间和输入分项一致，且新观测可以复原旧版误读的输出时，才更新输出总量。新增加的证据保存在现有 `accounting_profile`，保留原事件 ID。含这些新证据的 `.aldb` 由 v0.4.1 或更新版本合并。

已识别的表缺必需列、存在 steps/trajectory 却无 gen_metadata，或已识别的 protobuf 字段解码失败时，导入该库会给出警告。有缺省字段或额外字段的有效 protobuf 仍按已识别字段解析。无相关表的库静默跳过。对话正文、上下文和编辑器 payload 不提取。protobuf 字段映射及部分实现来自 ccusage Antigravity adapter，参见 [ccusage MIT 许可](ccusage-LICENSE.txt)。

## Parser contract 测试

每个 adapter 使用 synthetic fixture 覆盖：identity precedence、稳定 Session、同 native ID 下 model/token/path 变化不改变 event ID、subkey 拆分、非法 timestamp/token、accounting 守恒、二次 import 幂等，以及 append-only 文件分阶段补 metadata 时不产生第二个 event。fixture 不包含真实 Session、路径或客户数据。
