# Data Model — schema v4

AgentLedger 只保留 `meta`、`import_runs`、`usage_events` 三张表。schema v4 在 v3 基础上只给 `usage_events` 增加一列可空的 `cache_creation_1h_tokens`，表集合与 identity v2 不变。

- `db.Open()`（`import`、`init` 使用）遇到 schema v3 数据库时，在单个事务内执行 `ALTER TABLE ... ADD COLUMN` 并把 `schema_version` 改为 `4`；迁移前先校验完整的 v3 结构，不完整或含未知对象的库不会被升级。迁移后旧行的 `cache_creation_1h_tokens` 为 `NULL`，下一次 `import` 重新解析来源日志时补齐。
- `db.OpenReadOnly()` 只验证普通 SQLite 可读；`db.OpenReadOnlyV3()`（`serve`、`report`、`status`、`export`、merge 来源库）接受 schema v4 与 legacy v3，legacy v3 的 TTL 拆分按未知读取，不写库。
- `db.OpenReadWriteV3()`（merge 目标库、`vacuum`）只接受 schema v4；遇到 v3 时提示先运行一次 `import` 或 `init` 完成迁移。
- 升级到 v4 后，旧版本 AgentLedger 因列校验无法再打开该数据库。

v2 行不迁移，不接受 v2 `.aldb` merge。已有 v2 数据通过原始日志 clean rebuild。

## `meta`

| key | value |
|---|---|
| `schema_version` | `4`（legacy `3` 仅只读兼容，`db.Open()` 会自动迁移） |
| `identity_version` | `2` |
| `created_at` | 数据库创建时间 |

## `import_runs`

```text
id
started_at_ms
finished_at_ms
status
files_scanned
events_added
events_updated
events_skipped
events_rejected
error
```

`status` 为 `running`、`completed` 或 `completed_with_warnings`。`error` 保存脱敏 warning 摘要，不保存真实日志内容、Session ID、token 值或 source path。

## `usage_events`

### Identity

```text
event_id
identity_version
identity_strategy
identity_scope
content_sha256
parser_version
event_granularity
```

`identity_strategy` 仅使用 `native_event`、`native_message`、`native_request`、`session_turn`、`session_record`、`content_fallback`。

### 来源与模型

```text
channel
source_product
provider
model_raw
model_normalized
model_resolution
model_is_fallback
```

`model_normalized` 缺失时保存 `unknown`。尾部括号和明确的 1M context 标记 `[1m]` 会从 model ID 上剥掉，例如 `gpt-5.6-sol(max)`、`gpt-5.6-sol[1m]` 都保存为 `gpt-5.6-sol`；`model_raw` 仍保留来源原值。其他方括号后缀不会被泛化删除。思考档位和 context 标记不参与价格规则匹配。`import` 会按同一规则改写已入库的同形记录并重算 `content_sha256`。channel、source product 和 provider 是独立维度。

### 时间、Session 与 locator

```text
timestamp_ms
session_key
session_id
session_path_id
turn_id
project_path
message_id
request_id
source_file
line_number
raw_sha256
```

`timestamp_ms > 0`，`session_key` 必填。`project_path`、`source_file` 是本机私有 locator，默认 export 清空；它们不参与 event/session/content identity。

### Token 与 accounting

```text
input_tokens
output_tokens
reasoning_tokens
cache_creation_tokens
cache_read_tokens
total_tokens
source_total_tokens
raw_input_tokens
cache_creation_1h_tokens
token_accounting_method
accounting_profile
observability_level
```

所有 token 字段非负。reasoning、cache、total 的包含关系由 adapter/accounting profile 验证，不使用跨产品的统一求和公式；报表只汇总 canonical `total_tokens`，不汇总 `source_total_tokens`。

`cache_creation_1h_tokens` 是 `cache_creation_tokens` 中 1 小时 TTL 缓存写入的部分，5 分钟部分为两者之差，不单独存储。`NULL` 表示来源没有提供 TTL 拆分（非 Claude 来源、Claude 旧记录或迁移后尚未重新 import 的行），`0` 表示已知全部为 5 分钟写入。约束为 `0 <= cache_creation_1h_tokens <= cache_creation_tokens`。该字段只在非 `NULL` 时进入 content hash，因此没有拆分的事件保持原有 `content_sha256`。reconcile 时 `NULL` 可被已知值补齐（`updated`），两个不同的已知值是 `token_conflict`；缺少拆分、其余事实相同的观测（旧 parser 或 legacy v3 来源库）按 `skipped` 处理，不会抹掉已知值。

### 导入时间

```text
imported_at_ms
updated_at_ms
```

exact duplicate 不更新这两个字段。

## 不存在的 v2 字段

```text
dedupe_key
source_agent
request_count
request_started_at_ms
first_token_at_ms
completed_at_ms
total_duration_ms
ttft_ms
output_duration_ms
output_tps
recorded_cost_usd
raw_usage_json
```

## 约束与索引

- `event_id`、`content_sha256`、`channel`、`source_product`、`session_key` 非空。
- identity version 固定为 2。
- timestamp 必须大于 0，token 必须非负。
- `cache_creation_1h_tokens` 为 `NULL` 或介于 0 与 `cache_creation_tokens` 之间。
- 索引：`timestamp_ms`、`session_key`、`session_key + timestamp_ms`、`channel + timestamp_ms`、`source_product + timestamp_ms`、`model_normalized + timestamp_ms`。

## Reconcile 决策

| 条件 | 结果 |
|---|---|
| event ID 不存在，且没有符合下述规则的语义重复或 AGY 身份别名 | insert |
| event ID 不存在，双方均为 Codex 累计用量的 `session_record`，且 Session/turn identity 与完整 content facts 相同 | skip，零写入；import 与 merge 使用同一判定 |
| content hash 相同且无缺失 metadata | skip，零写入 |
| content hash 相同且仅补本机 locator metadata | update |
| 同 timestamp/session/token，仅补 missing 元数据 | update |
| fallback/unknown 模型升级为直接证据，token 相同 | update |
| 两条直接模型证据冲突 | reject |
| timestamp、session、token bucket/total 冲突 | reject |
| 已知 accounting method/profile 冲突 | reject |
| merge 输入的 event/session hash 格式或 content hash 不自洽 | reject |

Codex 跨 event ID 的累计用量去重只接受 `channel=codex`、`source_product=codex-cli`、`identity_strategy=session_record` 或带非空 `turn_id` 的 legacy `session_turn`、`identity_scope=session`、request 粒度且非零的记录。其中 legacy `session_turn` 指早期 Codex parser 用 `task_complete` 的 turn ID 作为该条用量 identity 的记录，同一条用量现在解析为 `session_record`。双方均不能带 native request/message ID，accounting method 必须为 `codex_total_delta`，并提供正数 `source_total_tokens` 与已知 `raw_input_tokens`。匹配比较 Session key、Session ID、Session path ID、turn ID，以及从完整持久化事实重算的 content hash（含 timestamp、模型证据、provider、observability、全部 token 分项、来源累计总量、TTL 和 accounting）。源文件位置、raw hash 与导入时间不参与比较。

Codex 归档会把 `YYYY/MM/DD/<rollout>` 移到 `archived_sessions/<rollout>`。当文件名符合时间与 UUID 格式（可带第二个 UUID），目录日期与文件名一致，且路径派生的 Session key 可复算时，语义去重会将归档路径映射到对应活动路径。原生会话和事件身份均相同的请求也允许这两种路径互换，其他字段仍须通过 reconcile。导入和合并都保留已存 ID。旧账本中已有的成对副本可用 [`repair-codex`](cli-reference.md#repair-codex) 另行核对和清理。

当行号或 turn 身份变化使 event ID 变化时，`codex-v1` 的 `ledger` 记录可能缺少后续才记录的服务档位。导入和合并会先找完整事实一致的记录。若仅缺服务档位，且同一会话、turn、时间、模型证据、来源累计值和全部 Token 分项都能唯一对应，则保留原事件 ID 并补齐档位。先有明确档位时跳过旧版观测。多个候选无法唯一对应时报告 `codex_tier_ambiguous`，两个不同的已知档位不会按此规则合并。归档清理仍要求包含档位在内的完整内容一致。

不同原生事件/消息/请求 ID 不会因同一毫秒和相同 token 被合并，其他来源与非累计样本也不适用此 fallback。跨 ID 的 TTL 或累计值不同，或不满足上述证据条件时，保留独立记录。同 ID 仍按正常 reconcile 补齐或拒绝冲突，不绕过 `timestamp_conflict`。

Claude Code 对带请求 ID 的主消息复算原生事件标识。无请求 ID 的消息有原生 UUID 时，`accounting_profile` 在 `claude_usage_v1` 后追加 `;origin=<摘要>`。顾问调用也使用摘要，纳入 iteration 的位置。摘要参与内容哈希，用于核实跨会话复制的历史。只补齐同一原始记录缺失的证据，保留已存事件 ID。没有来源证据时，不会仅凭相同 Token 合并跨会话消息。

`claude-v3` 对同一回复沿用首块身份。相同首块原始哈希和原生 UUID 摘要、相同模型及输入和缓存分项时，后续内容块可以补齐输出，较早的片段不会使总量回退。若旧账本仅保存了同一链上的完整末块，导入时按原始行和用量核对后沿用已存记录。块间引用和普通 Codex 响应的临时匹配信息不落库。

旧账本的用量纠正由 [独立预览和事务修复](cli-reference.md#旧账本的回复与计数修正) 处理。旧版 `codex-v1` 日志在重排后原始哈希可能变化。仅当标准 rollout、会话、时间、累计和完整旧内容哈希均吻合且候选唯一时，才接受这一兼容路径。修正保留原 ID、来源定位和导入时间，并重算内容哈希。

Antigravity 的 `request_id` 保存私有的事件身份哈希集合，分别记录带类型的原生 ID、会话内来源行键及预览版兼容键。import 与 merge 可用已知别名找到首见事件。来源行键只在至少一侧缺原生 ID、会话及用量相符时用于匹配。时间优先级和输出证据保存在 `accounting_profile` 的 `time`、`output` 后缀，参与 content hash。更强证据可补充已入账的时间或分项。

拒绝不新增行、不覆盖原行。merge 在 preflight 的虚拟状态中同步维护语义索引，包含本批次已接受的新增/更新；所有校验与去重完成后才写入，任一拒绝会回滚整次 merge。

## 已知 parser 规则升级

schema v4 与 identity version 2 不变。import/merge 对以下可确定的旧 parser 表示做受限升级：

- `claude-v1`、无 request ID、原生 message identity 且 event hash 符合旧算法的行，以原始 timestamp 生成 requestless 子标识；旧记录的 token 不做猜测性修改，重新解析可补回此前被误合并的其他调用。
- `copilot-session-state-v1` 的 raw input、缓存和总量严格符合旧算法时，改为 input 包含 cache read/write、output 包含 reasoning 的新 profile，并重算 content hash。无法证明的记录保持冲突拒绝。
- Antigravity `antigravity-v1` 预览行在身份可唯一匹配时，按 v2 观测修正并保留原 event ID。多个历史事件同时匹配，或预览版匿名 retry 缺少可对应的行身份时，报告冲突并保留原行供核对。
- Codex `accounting_profile` 可从 `ledger` / `ccusage_compatible` 补齐为 `<原值>;service_tier=<规范化档位>`，不新增 schema 列。未知可补已知；已知不被缺失值覆盖，两个已知档位不一致仍拒绝。

merge 的 identity 升级在全部 preflight 通过后才写入，拒绝仍整批回滚。默认脱敏规则不变。Copilot import 只替换本轮明确选中、同会话/模型且被 shutdown 覆盖的 OTel event ID，不基于目录存在与否删除历史。

## Session summary

数据库没有 `sessions` 表。Session summary 从当前筛选窗口内的事件实时聚合：日期范围、event count、主模型、模型数、token buckets 和即时 estimated cost。
