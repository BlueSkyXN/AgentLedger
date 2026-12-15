# CLI Reference

## `init`

```bash
agent-ledger init
agent-ledger init --reset
```

创建配置和 schema v4 数据库；已有 schema v3 数据库会在事务内自动迁移到 v4。`--reset` 删除当前配置指向的 DB/WAL/SHM，属于破坏性操作；对正式库执行前必须有 exact backup 和明确授权。

## `import`

扫描启用 adapter 的稳定日志文件，解析 usage event，并按 identity v2 reconcile。输出固定计数：files、added、updated、skipped、rejected。若已入库 model ID 仍带尾部括号或 `[1m]` context 标记，import 会先改写这些 `model_normalized`，并额外输出 `Model IDs repaired`。存在 parse/reconcile warning 时 run 状态为 `completed_with_warnings`，命令仍处理其余有效记录。

import 会重新读取稳定文件；本版不保存 file offset/checkpoint。重复正确性来自 event identity，不来自“未变化文件跳过”。

## `audit`

```bash
agent-ledger audit
agent-ledger audit claude --json
agent-ledger audit codex --json
```

只读扫描已启用的 Claude Code 和 Codex 稳定日志，与已有 schema v4 账本逐项核对。可以选一个来源定位问题。输出没有原始消息、会话 ID 或源记录明细。

- `changes` 按类别统计可修正的账本行。Claude 的 `claude_block` 表示同一回复的额外内容块，`claude_progress` 表示需要补齐最终输出或缓存时长的首块。Codex 的 `codex_snapshot` 表示重复快照，`codex_counter` 表示可还原正确增量的计数。
- `removed` 和 `updated` 是计划删除和更新的行数。`tokens_removed` 是原用量减去修正后用量，负值表示补回。
- `unresolved` 统计在账本中找到候选但无法核实旧值或保留项的情况。没有对应历史行的来源观测不会进入修正清单。缺失、隔离和超长行等还要看 `files_skipped`、`warnings` 和 `diagnostics`。
- `diagnostics` 汇总来源解析情况。不同日志可能包含同一事件，来源中识别的内容块数可以大于实际可删除的行数。

## `repair-codex`

运行 `agent-ledger repair-codex` 只读预览 schema v4 账本中可清理的 Codex 归档副本数和 Token 数。只匹配标准日期目录和扁平归档目录中同名的 rollout，要求同一时刻、同一 turn 和完整用量事实一一对应。多条候选、原生请求与消息、不同累计值或不同计价档位均保留。

停止其他写入并备份 SQLite 账本，核对预览后再运行 `agent-ledger repair-codex --apply`。命令在同一事务中重新核对并删除归档副本，保留活动版及原导入记录。执行失败会回滚。再次运行预览检查剩余数量，然后用 `verify` 检查数据库完整性。命令不修改源日志。

## `repair-history`

`agent-ledger repair-history` 只读预览 schema v4 账本中可以核实的 Codex 和 Claude Code 历史修正。它读取配置中启用的来源。预览只显示汇总，Token 数是将扣除的重复计量。

- Codex 的 `corrected` 是扣除继承基线后保留增量的事件数，`removed` 是没有增量的重复首条记录数。仅处理 `ledger` 口径，要求日志边界、父段累计值、子段原始记录和账本计数一致。
- Claude Code 的 `legacy` 是路径身份与原生身份的同源副本，`copies` 是源日志能核实的跨会话消息副本。无法一一对应的候选保留。

停止其他写入，使用 SQLite 备份功能保存账本，核对预览后再执行 `agent-ledger repair-history --apply`。命令在一个事务中更新账本，保留来源日志。随后运行 `agent-ledger import` 补入先前被隔离且现已能解析的用量，再运行两种修复预览和 `agent-ledger verify`。如果旧归档副本和分段问题同时存在，先按上节修复归档副本。所有修复都应在导出和跨设备合并前完成。

### 旧账本的回复与计数修正

这类修正使用独立清单。停止其他写入，使用 SQLite 备份功能保存账本，先在隔离账本复算并检查重复导入结果。再对目标账本运行完整的 `agent-ledger audit --json` 或 `agent-ledger repair-history --responses --json`，核对清单并取出 `digest`。只扫描单一来源的摘要可能不涵盖全部变更。

```bash
agent-ledger repair-history --responses --apply --expect "<已核对的完整清单摘要>"
agent-ledger import
agent-ledger audit
agent-ledger verify
```

执行时重新读取来源和账本，在同一事务中核对涉及的事件、变更前后内容和保留项。摘要不同或写入出错时整批回滚。没有 `--apply` 时只做预览。该命令不改源日志。缺失来源或不能确认保留项时，保留已有记录。

## `status`

只读输出 DB path、schema version、event 数、import run 数和 total token，不输出金额、request count 或 timing。

## `doctor`

只读检查当前 config、启用 adapter 和 discovery 路径。`doctor codex` 会额外输出 Codex 解析与 duplicate-policy 对照；`doctor cursor` 会解析 Cursor Agent Exec 日志并输出非零 usage、语义去重、token 分项和模型汇总，但不写数据库。输出可能含本机私有路径，公开分享前应脱敏。

## `verify`

通过普通只读 SQLite 连接执行 `PRAGMA integrity_check`。它验证物理 SQLite 完整性，不等于 schema 业务查询已验收；还需运行 `status`、report 和 API smoke。

## `report`

```text
report daily
report weekly
report monthly
report models
report channels
report sources
report providers
report projects
report sessions
```

所有 report 统一支持：

| Flag | 含义 |
|---|---|
| `--since` | 起始日期 `YYYY-MM-DD` 或 RFC3339。 |
| `--until` | 结束日期；日期值按所在 timezone 的下一日边界排他处理。 |
| `--channel` | channel filter。 |
| `--source` | source product filter。 |
| `--provider` | provider filter。 |
| `--model` | normalized model ID filter。 |
| `--session` | session key 或 native session ID。 |
| `--project` | 派生 project label。 |
| `--cost` | `estimated`（默认）或 `none`。 |
| `--pricing` | 显式 pricing profile override；无效则命令失败。 |
| `--json` | JSON 输出。 |

`report models` 另支持 `--last-import` 和 `--unpriced`。前者取最近一次已完成导入（含带警告完成）的起止时间，按 `imported_at_ms` 选出仍在库的新增事件。后者按未计价 Token 倒序列出缺口，包含部分事件无法计价的分项，排除按策略计零的用量。未计价事件数仅包含整条无法计价的事件。配合 `--json` 可查看每个模型的完整用量和 `pricing.unpriced_tokens`。

```bash
agent-ledger report models --unpriced
agent-ledger report models --last-import --unpriced
agent-ledger report models --unpriced --since 2026-01-01 --until 2026-01-31
```

不存在 `report slow`、`--cost recorded/both`、slow sort/limit。

## `export`

```bash
agent-ledger export -o device-a.aldb
```

输出可移植 SQLite，schema 版本与源库一致（v4，或尚未迁移的 legacy v3）。默认 redacted export 清空 `project_path`、`source_file` 和 import warning，但保持 event/session/content identity 与 token totals。

## `merge`

```bash
agent-ledger merge device-a.aldb
```

目标库必须是 schema v4（v3 目标库需先运行一次 `import` 或 `init` 迁移）；来源库接受 schema v4 或 legacy v3，均要求 identity v2。legacy v3 来源的事件没有缓存 TTL 拆分，不会覆盖目标库中已知的拆分。merge 不复制 incoming `import_runs`；先全量 preflight，任一冲突整事务零写入。成功输出 inserted/updated/skipped，重复 merge 应全部 skipped。

## `vacuum`

对已经存在且完整的 schema v4 数据库执行 SQLite `VACUUM`；legacy v3 库会被拒绝并提示先经 `import` 或 `init` 迁移。它会重写 DB 文件；执行前停止 writer 和 serve，并保留可恢复备份。

## `serve`

```bash
agent-ledger serve --addr 127.0.0.1:54217 --static-dir web/dist
```

只接受 loopback host，提供 GET-only `/api/v2/*` 和静态面板。浏览器/API 不触发 import、merge、vacuum、reset 或配置写入。

## 已删除命令/接口

```text
compact-raw
report slow
/api/v1/*
/api/v2/analytics/slow
```
