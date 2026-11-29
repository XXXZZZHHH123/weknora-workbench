# Af8 阶段结果

分支 `codex/qa4-af8-wip`，基于 `codex/qa4-redesign` 的 `d1a9f618`。上一代理的未完成提交是 `133abe78`。本轮核过 Af7 抽测评分、四条失败轨迹的工具回执，以及收尾与中断渲染代码，没有按推测改路径。私有项目记忆目录不存在，`PROGRESS.md` 未同步。没有开 PR，没有改主分支，没有调用线上模型，没有跑线上抽题。

## 根因

工具回执里已经有数值。终稿丢掉它们，是因为两条出口只认“已准入的核实事实”，不认本题已经执行过的回执。

1. 正常收尾。`budget_exhausted`、`table_evidence_unverified`、`answer_evidence_missing` 进入 `commitTerminalResult` / `selectFinalReadPublication` 之后，正文只从已准入事实渲染。准入集合为空或只剩目录时，发布器写出“数据查询已执行”“本轮查阅了…目录”，并用“本轮未读到…原始记录”覆盖回执里的值。
   - KB-22：`analyze_table` 已返回 17790（2023-09-01）和 13830（2023-03-16），`inspect_source` 读到了对应单元格。SQL 是带 `tag` 的两行结果，不是单行 MIN/MAX 函数，严格极值投影不收。预算耗尽后草稿被丢掉，终稿写成未读到。
   - KB-16 第 2 次：`query_series` 的 `last_valid` 已有 2023-09-22、17110、B4705。`table_evidence_unverified` 没有把这条回执选进正文。
   - KB-31 第 3 次：`inspect_source` 已有 B3340=5160，文档第 18 页正文已有 60.6 万吨。`answer_evidence_missing` 仍按未读到发布。
2. 中断恢复。`InterruptedEvidenceFromSteps` 对文档读取只保存页名和片段范围，结构化观测也只保留已通过严格单元格规则的项。KB-28 第 1 次的库内 298.93（G87，2023-10-31）和图片描述里的 331.2 没有进入可渲染事实，终稿只剩“已读取…第 6 页 / 查证未完成”。

## 改了什么

收尾前从本题真实工具回执收集已读数值、日期、来源和能直接对齐的比较，写成实质正文。过程句不再单独成篇。回执里没有的数不编造。来源授权或版本已变的值仍按原规则排除。多个同字段候选无法唯一对齐时，列出已读候选和来源。

新开关 `WEKNORA_AGENT_TERMINAL_READ_RECEIPTS_ANSWER` 默认开启（未设置或解析失败视为开）。它叠在实质正文之上：`VERIFIED_PUBLICATION` → `RELAXED_TERMINAL_EVIDENCE` → `FINAL_READ_ANSWER` → `SUBSTANTIVE_FINAL_ANSWER` → 本开关。任一上级为显式 `false`，或本开关为 `false`，回执写作器和中断回执渲染都不进入，终稿回到 Af7。

没有新增模型调用、工具调用、失败码或硬性拒绝。`EVIDENCE_COMPLETION` 仍默认 `false`，`GAP_KNOWLEDGE_RECALL` 仍默认 `false`，`SCOPED_READ_RECOVERY` 仍默认 `true`。产品代码没有写入题号、文件名、文件类型、“周报”、金标准数值、单元格地址或页码；这些只出现在测试和回放夹具里。

主要文件（相对 `d1a9f618`，含上一代理的 WIP）：

| 文件 | 作用 |
| --- | --- |
| `WeKnora/internal/agent/terminal_read_receipts.go` | 从结构化回执选择并发布已读值 |
| `WeKnora/internal/agent/terminal_document_receipts.go` | 从文档正文和图片描述提取已读值 |
| `WeKnora/internal/agent/terminal_evidence_delivery.go` | 失败收尾在发布前改用回执正文 |
| `WeKnora/internal/agent/terminal_delivery.go` | 新开关，默认开 |
| `WeKnora/internal/agent/interrupted_evidence.go` | 中断检查点保存回执中的值，而不只是页名 |
| `WeKnora/internal/agent/task_coverage_evidence.go` | 回执投影可识别多行极值；关闭时原投影不变 |
| `WeKnora/internal/agent/analysis_input_evidence.go` | 回执路径区分原生数值列和同依赖的计算列 |
| `WeKnora/internal/application/service/agent_interrupted_evidence.go` | 恢复时按当前文件、分块和图片版本核权 |
| `WeKnora/internal/agent/qa4_af8_terminal_replay_test.go` | 11 条 Af7 轨迹回放 |
| `WeKnora/internal/agent/testdata/qa4/replay/qa4_af8_terminal.json.gz` | 回放夹具 |

本轮在 WIP 之上只补了文档回执单测的夹具：共享分块仓库只对指定文档返回行，物理页读取认的是正文里的页边界，不是单独的 locator。夹具补上页边界后，该单测通过。没有为了通过而删产品代码。

## 开关关掉时

| 开关 | 关掉后 |
| --- | --- |
| `WEKNORA_AGENT_TERMINAL_READ_RECEIPTS_ANSWER=false` | 不从回执补写。11 条轨迹终稿与 Af7 归档正文一致，包括四条失败样本的原状态句。 |
| `WEKNORA_AGENT_VERIFIED_PUBLICATION=false` | 上级关闭，回执写作器关闭，走原核实发布关闭路径。 |
| `WEKNORA_AGENT_RELAXED_TERMINAL_EVIDENCE=false` | 上级关闭，回执写作器关闭，走原严格终稿路径。 |
| `WEKNORA_AGENT_FINAL_READ_ANSWER=false` | 上级关闭，回执写作器关闭，不再走最终读取发布。 |
| `WEKNORA_AGENT_SUBSTANTIVE_FINAL_ANSWER=false` | 上级关闭，回执写作器关闭，实质正文回到关闭前。 |
| `WEKNORA_AGENT_EVIDENCE_COMPLETION` | 仍默认 `false`。回执写作不打开它，也不依赖它。显式 `false` 与默认相同。 |
| `WEKNORA_AGENT_SCOPED_READ_RECOVERY=false` | 仍只关掉 Af7 的比较窗口准入和最后有效值定向补查。它不单独开关回执写作。要连回执写作一起回到 Af7，把回执开关或上面任一上级设为 `false`。 |
| `WEKNORA_AGENT_GAP_KNOWLEDGE_RECALL` | 仍默认 `false`，终稿不自动补搜。 |

回放在 `false`、未设置、`true` 三种回执开关下都跑了。未设置与 `true` 行为相同。七条 Af7 成功样本在开关打开时与归档正文一致，没有退步。

## 回放结果

`TestQA4Af8TerminalReceiptReplay` 使用夹具里的 11 条 Af7 轨迹，不调用模型，不访问外部数据服务。默认开关下四条失败样本的终稿是：

- KB-22（`budget_exhausted`）：写出最高 17790.0（2023-09-01，B4690）和最低 13830.0（2023-03-16，B4575），来源为棉花数据库.xlsx / 郑棉期货 / 收盘价。
- KB-16 第 2 次（`table_evidence_unverified`）：2024-03 无有效记录，同字段最近有效记录为 2023-09-22 的 17110.0（B4705）。
- KB-31 第 3 次（`answer_evidence_missing`）：写出 2023-09-21 的 5160（B3340），以及棉花周报20240310.pptx 第 18 页“合计60.6万吨”。同页其他已读候选一并列出，不写未读到。
- KB-28 第 1 次（`agent_run_interrupted`）：331.2 高于库内约 298.93，差约 32.27，并写明单位尚未对齐。两侧来源、2023-10-31 和 G87 都在。

四条都不再是单独的过程句、状态句或“未读到”。

## 测试

Go 使用 `go1.26.0`，`CGO_ENABLED=1`，`-tags sqlite_fts5`，`-count=1`。

| 命令 | 结果 |
| --- | --- |
| `go test ./internal/agent` | 通过，81.9 秒 |
| `go test ./internal/agent/...` 其余包（approval、collaboration、compaction、hitl、operations、policy、skills、token） | 通过 |
| `go test -run 'TestQA4Af8\|TestTerminalReadReceipts\|TestAf8Document' ./internal/agent` | 通过 |
| `TestQA4Af8TerminalReceiptReplay` | 通过：11 条 × `false` / 默认 / `true` |
| `cd structured-data && PYTHONPATH=src python -m pytest -q tests` | 1883 passed，6 skipped，0 failed，14 subtests passed。没有新增失败。本环境没有复现“基线 1 个已知失败”。Python 产品代码无改动。 |

`./internal/agent/tools` 与 `./internal/application/service/...` 另有失败，都不在本轮差分里：

- `TestSkillPythonPackageRecoveryInstallsWithoutPip/ensurepip`：环境里的 Python 没有 `ensurepip`。
- `TestBuildTurnBodyMessages_*` 三条：断言期望 `HumanContent` 为空，现有 `agent_history.go` 会写入原文。该文件不在 Af8 差分中。
- `TestExcelNativeReplacementRejectsBeforeSavingOrChangingOriginal`：错误文案是“相同的文件类型”，断言仍查找“结构化”。
- `TestMemoryConsistencyRealMessagePaging`：SQLite 缺少表 `message_evidence_records`。

开发环境 18190 和生产环境 18090 都没有操作。
