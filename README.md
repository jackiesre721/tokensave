# tokensave

把 [rtk](https://github.com/rtk-ai/rtk)（命令输出压缩）、[context-mode](https://github.com/mksglu/context-mode)（大输出/网页/文件索引与检索）、[codegraph](https://github.com/colbymchenry/codegraph)（代码符号图与影响面查询）和 [billion-context](https://github.com/ranxianglei/billion-context)（对话压缩内核 ACP）的核心能力合成**一个 Go 二进制**的 token-saving 工具。本仓库是独立的 Go 实现：复制并适配了 rtk 的 TOML 过滤规则，其余能力为重新实现，未复制 context-mode 的源代码。

- 一个静态二进制 `tokensave`（纯 Go + 内置 SQLite，不需要 Node/Python/其他项目）
- 一个本地 SQLite 数据库：`~/.tokensave/tokensave.db`（可用 `TOKENSAVE_DATA_DIR` 覆盖）
- 同一个核心同时服务 **OpenCode**（v2 原生插件 + MCP）和 **Claude Code**（hooks + MCP + CLAUDE.md 指引），任意外部 agent 也可以直接用 CLI 或 MCP

## 安装 / 接入

```bash
git clone https://github.com/jackiesre721/tokensave.git
cd tokensave
go build -o bin/tokensave .
ln -sf "$PWD/bin/tokensave" ~/.local/bin/tokensave   # 可选：让 tokensave 在 PATH 中

tokensave install --opencode --claude --dry-run   # 先看会改哪些文件
tokensave install --opencode --claude             # 写入插件 / hooks / MCP / CLAUDE.md（带 .tokensave.bak 备份）
tokensave doctor                                  # 体检
```

安装后**重启 OpenCode / Claude Code**。

`install` 会做：

| 宿主 | 改动 |
|---|---|
| OpenCode v2 | 写 `~/.config/opencode/plugins/tokensave/index.js`；在 `opencode.json` 的 `plugins` 里注册目录；在 `mcp` 里注册 `tokensave mcp` |
| OpenCode v1（无 `plugins` 键时） | 改为在 `plugin` 数组里注册 `file://.../plugins/tokensave/index.js` |
| Claude Code | 在 `~/.claude/settings.json` 追加 PreToolUse / PostToolUse / SessionStart hooks；在 `~/.claude/CLAUDE.md` 写入指引段；`claude mcp add --scope user tokensave -- <bin> mcp` |

所有既有配置都会保留，写入前生成 `*.tokensave.bak`；重复执行是幂等的。卸载时删除插件目录、`opencode.json` 中的 `tokensave` 条目与 hooks、以及 MCP 注册即可（备份文件可用来还原）。

## 它替你省什么

### 1. 命令输出：过滤 + 截断 + 原文召回（能力参考 rtk）

- OpenCode `shell` / `bash`、Claude `Bash` 的命令若命中 62 条内置规则（`git status/diff/log/show`、`go test/build`、`cargo`、`pytest`、`js test/tsc`、`lint`、`docker`、`grep`、`ls`、`curl` …），会被改写为 `tokensave run '<原命令>'`。
- `tokensave run` 原样执行命令（同样退出码），对输出套用过滤器并**永不更差**（过滤后不小于原文就不用），超长时截断为前 8 KB 并附召回哈希；原始输出全文入库。
- `tokensave recall <hash>`（或 `tokensave recall <hash> --full`）打印原始输出。
- `tokensave run --no-filter` 跳过过滤；`tokensave gain` 看累计节省。

### 2. 大输出 / 网页 / 文件：分块索引 + 按意图检索（能力参考 context-mode；独立 Go 实现）

- OpenCode `execute.after` / Claude `PostToolUse`：超过 4 KB 的 shell/read/webfetch/grep/glob/task 输出会自动切成块写入 SQLite FTS5 索引（默认额外内联最多 8 KB 最相关块，替换后的输出更短时才替换）。
- OpenCode `execute.before` / Claude `PreToolUse` 且无 offset/limit 时：读取超过 16 KB 的文件或 WebFetch 会被拒绝，并提示改用 `ts_explore` / `ts_index`。
- MCP 工具 `ts_index`（path / url / content）、`ts_search`（支持意图词、source 限定、scope=session/project/all、hybrid BM25+trigram）、`ts_execute`（沙箱跑 python/node/bash/ruby/php/perl/go 代码，按 intent 只返回相关块）、`ts_batch`、`ts_resume`（压缩后恢复近期命令/错误/索引源）、`ts_stats`、`ts_purge`。

### 3. 代码符号图（能力参考 codegraph）

- `tokensave graph sync [--full]` 用 Go AST 精确解析 Go 代码，用启发式解析 TS/JS（`.ts/.tsx/.js/.jsx/.mjs/.cjs`）和 Python；增量按 mtime+size；默认跳过 `node_modules/.git/vendor/dist/build` 等。
- MCP 工具（与 codegraph 的 `ts_*` 命名对齐）：
  - `ts_explore({query, maxFiles})`：按符号/路径匹配 + 一跳邻居选出最相关文件，在预算（小仓 18 KB / 大仓 35 KB）内返回带行号和行范围的源码，省掉整文件读取
  - `ts_search_symbols`、`ts_callers`、`ts_callees`、`ts_impact`、`ts_node`、`ts_files`、`ts_status`
- CLI：`tokensave graph sync|search|callers|callees|impact|node|files|status`、`tokensave explore <query>`

### 4. 对话压缩内核 ACP（能力参考 billion-context；独立 Go 实现，去掉宿主/代理胶水）

纯函数状态机，不调用模型：

- `assignRefs`：消息分配单调不复用的 `m00001` 引用与冻结 token 快照（前缀缓存稳定）
- `CompressionState` + `CompressionBlock`（3 层、promotion、合并）
- `ProtectedRefs`：保护最近 N 条消息 / 最近 N token / 最近用户消息，闭合 tool 配对，排除搜索/读取类工具
- `BuildCompressibleRanges` / `ApplyCompression`：把区间折叠成摘要块（`acp_summary_bN`），失活或 `Decompress` 后还原原文
- `decideNudge`：基于使用率、增长率、分层触发做提示；`SearchBlocks` 支持 BM25 / fuzzy / substring / hybrid / semantic 检索摘要块
- 暴露方式：MCP 工具 `ts_compress`、`ts_decompress`、`ts_acp_status`；CLI `tokensave acp status|compress|decompress`
- 线格式适配（Anthropic / OpenAI / Responses / Google）、代理服务器、注入 `globalThis.fetch` 的插件、MITM 证书、遥测、计费面板等**不移植**

## CLI 速查

```bash
tokensave run [--no-filter] [--max-inline N] [--filter NAME] [--timeout SEC] [--dir DIR] <command...>
tokensave rewrite <command...>      # 只打印改写后的命令
tokensave recall <hash> [--full] [--to-file FILE]
tokensave index <path>              # 文件/目录入索引（http(s) URL 自动走 index-url）
tokensave index-url <url>           # 抓取网页、去 HTML、分块入索引
tokensave search [--source sN] [-n N] [--project] [--sort relevance|time] <query...>
tokensave graph sync [--full]
tokensave graph status | files
tokensave graph search <query>
tokensave graph callers|callees|impact|node <symbol>
tokensave explore [--max-files N] <query...>
tokensave hook opencode|claude [Event]      # 读 stdin JSON
tokensave mcp [--project P] [--root DIR] [--agent A] [--session S]
tokensave acp status|compress|decompress [...]
tokensave serve [--addr 127.0.0.1:7788] [--open]  # 本地仪表盘 + JSON API
tokensave otlp on|off|status [--endpoint URL]        # OTLP 导出开关（开发用，默认关闭）
tokensave gain [--all] [--json]     # 节省统计（过滤命令 + Hook 索引节省 + 可搜索索引规模）
tokensave install|init [--opencode] [--claude] [--dry-run] [--bin PATH]
tokensave doctor
```

> `tokensave` 没有独立 CLI 的 `execute` / `resume` / `stats` / `purge`，这些通过 MCP 工具（`ts_execute` / `ts_resume` / `ts_stats` / `ts_purge`）或另一个宿主调用；CLI 的 `search` / `explore` 用 `--project` 搜全项目（默认按当前项目+默认 session 搜）。

> 提示：`graph` / `explore` / `search` 的 flag 要写在位置参数之前，例如 `tokensave explore --max-files 3 "git diff filter"`。

## 目录结构

```
main.go                     CLI 入口
internal/filter/            62 条内置过滤规则（rules/*.toml 用 go:embed 打包）+ 输出过滤器
internal/shell/             命令链解析与 rtk 风格命令改写
internal/runner/            执行命令、过滤、截断、召回、记录 gain
internal/store/             SQLite（WAL；recall / history / sources / chunks / graph / events / ACP 状态）
internal/index/             分块、FTS5（porter + trigram）、BM25+trigram RRF、按意图选块
internal/sandbox/           python/node/bash/ruby/php/perl/go 沙箱执行
internal/graph/             Go AST 解析、TS/JS/Python 启发式、符号图同步、查询、explore
internal/acp/               对话压缩内核（refs/blocks/保护窗口/折叠/解压/nudge/检索）
internal/hooks/             before/after 判定 + Claude / OpenCode 适配
internal/mcp/               极简 MCP stdio 服务器与 18 个 ts_* 工具
internal/install/           生成 OpenCode 插件、Claude hooks、CLAUDE.md
internal/dashboard/         本地仪表盘 page.html + JSON API（/api/overview 等）
evals/quality_eval.py       LLM 回答质量评测脚本（RAW vs 压缩 vs 恢复）
evals/reports/              最近一次质量评测 JSON/Markdown 报告
```

## 效果与回答质量指标

### 回答质量评测（LLM QA）

`evals/quality_eval.py` 用 `claude --bare -p --tools "" --no-session-persistence`（无工具、无 hooks、无 CLAUDE.md）只给模型 CONTEXT，纯按上下文答题，确定性 regex 判分；同一模型同一题对比 RAW / 压缩 / 压缩+自适应恢复（恢复操作只在首轮失败或答 `INSUFFICIENT_INFO` 时触发）：

```bash
python3 evals/quality_eval.py --fresh   # 报告写入 evals/reports/quality_eval.json + quality_report.md
```

最近一次结果（`--model haiku`，实际路由 `zhipu/glm-5.3[1m]`，2026-12-25）：

| 场景 | 条件 | 正确率 | 输入 tokens/题 | 相对 RAW 节省 |
|---|---|---:|---:|---:|
| 输出过滤（go test -v / grep） | RAW（原始输出） | 100.0% (8/8) | 3,463 | — |
| | FILTERED | 100.0% (8/8) | 1,736 | 49.9% |
| 大输出索引 + Hook | RAW（全文） | 100.0% (6/6) | 15,405 | — |
| | HOOK（PostToolUse 注入） | 100.0% (6/6) | 470 | 97.0% |
| 代码探索 | RAW（同 3 文件全文） | 100.0% (6/6) | 5,760 | — |
| | EXPLORE（ts_explore） | 100.0% (6/6) | 3,312 | 42.5% |

三个场景自适应恢复触发均为 0 次（首轮全部答对），因此 FILTERED / HOOK / EXPLORE 的最终值与首轮一致。

### Trace 回放门禁（真实语料）

`evals/trace_quality_eval.py` 从本机 trace 数据库的 `sources` / `chunks_fts` 取真实工具输出（默认 `openidea`，按时间均匀抽样），自动抽取无歧义事实生成题目，同一模型（`claude --bare`，无工具）分别只给 RAW、压缩摘要、压缩摘要 + 一次 `ts_search` 检索来回答，正则判分。**准入标准：recovery 正确率不得低于 RAW**（`--tolerance` 默认 0pp），否则脚本以非零退出码失败。

```bash
python3 evals/trace_quality_eval.py                    # 当前默认 38% 摘要预算
python3 evals/trace_quality_eval.py --digest-pct 30    # 预算实验（TOKENSAVE_DIGEST_PCT）
python3 evals/trace_quality_eval.py --dry-run          # 只生成题目和上下文，不调 LLM
```

最近一次结果（30 题 / 24 个真实输出，`zhipu/glm-5.3[1m]`，2026-12-25）：

| 条件 | 摘要预算 | 正确率 | 上下文总字节 | 输入 tokens |
|---|---|---:|---:|---:|
| RAW | — | 93.3% (28/30) | 205,325 | 60,019 |
| 压缩摘要（含声明行加权） | 38% | 43.3% (13/30) | 75,417 | 24,882 |
| 压缩摘要 + `ts_search` 恢复 | 38% | **93.3% (28/30)** | 102,945 | 32,910 |
| 压缩摘要 + `ts_search` 恢复 | 34% | 93.3% (28/30) | 98,638 | 31,702 |
| 压缩摘要 + `ts_search` 恢复 | 30% | 93.3% (28/30) | 90,351 | 29,560 |

小输出门禁（1.4–2 KB 原始输出，覆盖阈值从 3 KB 降到 1.4 KB 后的新压缩范围）：

```bash
python3 evals/trace_quality_eval.py --corpus opencode --min-bytes 1400 --max-bytes 2048 \
  --post-bytes 1400 --min-budget 800 --digest-pct 38
```

| 条件 | 正确率 | 上下文总字节 | 输入 tokens |
|---|---:|---:|---:|
| RAW | 100.0% (30/30) | 52,632 | 20,162 |
| 压缩摘要（38% 预算，最小 800 B） | 50.0% (15/30) | 20,281 | 11,502 |
| 压缩摘要 + `ts_search` 恢复 | **100.0% (30/30)** | 49,080 | 19,982 |

再降一档（1–1.4 KB 原始输出，阈值 1000 B，最小摘要预算 600 B）：RAW 100.0% (30/30)、压缩摘要 36.7% (11/30)、压缩 + `ts_search` 恢复 **100.0% (30/30)**，门禁通过。

结论：30 题下 1 题 = 3.3pp，34%/30% 与 RAW 持平但已无安全余量；38% 预算通过门禁且留有安全余量，因此保留为默认。Hook 默认阈值已从 3072 B 降到 **1000 B**、最小摘要预算 600 B，并新增支持 OpenCode `execute` 工具输出。题目只保留字面量/成员访问/函数参数等无歧义事实（排除调用/运算表达式等有多种写法的值），评分会做 HTML 反转义并去掉反引号，避免把格式差异算成答错。摘要选行已升级为**覆盖率最大化 + 命令意图加权 + 代码声明行加权**（函数/类/类型/const 等声明行权重 ×1.25，压缩后单独答题正确率在同一字节预算下从 26.7% 提升到 43.3%）。

优化前的问题与修复：

- **过滤摘要丢信息**：`go test` 摘要丢了测试名和 `[no test files]` 包列表，`grep` 丢了部分匹配行。现保留每个包的测试名（和失败详情）、grep 的所有文件/行号（函数签名压缩为 `路径:行号: func 名称`）。
- **Hook 只注入首个 chunk**：50KB 报告里只有第 1 个 chunk 被看见。现在当命令与输出无关键词重叠时，改用 `DigestChunks` 从每个 chunk 挑选高信息量（含数字、大写标识符、`key=value`、错误/重试等词）且去重的代表行，50KB 报告注入 1,078 B 仍覆盖分散在各 chunk 的 6 个事实。
- **Explore 省略文件头常量**：`ts_explore` 只保留前 14 行文件头，`ReadDenyBytes` 等常量定义丢失。现保留前 40 行（package/import/const/type），explore 输出 10,759 B 仍比 3 文件全文 19,002 B 少 43.4%。

说明：

- 评测用同模型同题对比 RAW / 压缩 / 自适应，回答仅依据 CONTEXT，regex 判分，无工具/无 hooks/无项目设置；测的是“上下文压缩对回答质量的影响”，真实宿主多轮工具调用质量仍需按项目抽题对比。
- 测试报告是合成基准（固定事实埋在 go test/grep 输出和 ops 报告里），Digest 摘要对含高信息量代表行的输出效果最好；它提高压缩上下文的召回率，但不承诺任意输出都能无损保留全部细节，真实任务可看 accuracy + 证据覆盖率 + 恢复触发率。

## Token 节省追踪 / 详情页 / OTLP

核心问题是“这一条消息到底省了多少 token、在哪里省的、有没有增大”。每条工具调用（OpenCode `execute.before/after`、Claude `PreToolUse/PostToolUse`、`tokensave run --trace-id 0d9f2ddff79a9b05f58e023d25d38e3e --trace-id`）都会形成一个 **trace**，同一 trace 下按顺序记录 span，并用带符号的 `savedTokens` 表示：

- **正数 = 省下的 token**：`filter.run`（过滤原始输出）、`hook.after`（大输出/摘要替换）、`hook.before` 拒绝大文件读取
- **负数 = 增大的 token**：任何一步 `returned > input` 直接显示红色负值，不会被 clamp 成 0
- **每一步** 都有 `raw_bytes / output_bytes / input_bytes / returned_bytes`、机制、耗时、原始 attrs JSON 和完整 trace JSON（开发者可导出数据继续优化项目）
- **输出质量**也会随 trace 记录（`quality_score`、`quality_salient_pct`、`quality_critical_lost`）：确定性信息保留启发式——从原始输出提取显著 token/数字与关键行（error/fail/panic/denied/timeout/warn），检查压缩后的文本还保留多少；trace 列表显示质量百分比，丢失关键行会亮红，OTLP attrs 同步导出。它衡量的是“压缩有没有丢信息”，不是模型最终回答是否正确；模型回答正确率仍由 `evals/quality_eval.py` 度量

启动页面（只绑定本机回环地址）：

```bash
tokensave serve --open      # http://127.0.0.1:7788
```

页面只展示两个用户最关心的整体数字，不显示任何明细：

- 大卡片 1：**已节省 Token**（全时段过滤 + Hook）
- 大卡片 2：**大模型回答质量（压缩后 vs 原始）**，读取 `~/.tokensave/quality_eval.json`：压缩后正确率、原始正确率、Δpp、题数与模型；未评测时显示 `—`（运行 `python3 evals/quality_eval.py --fresh` 生成）。文本信息保留率（`qualityScore`，启发式）只保留在 API 里供开发调试
- 每 3 秒自动刷新，仅此而已

详细的逐步 trace、span 原始 JSON、每步增大/减少、CSV 导出都只通过 API 提供（开发者用，不占页面）：

OpenCode 的 `context` hook 还会在每次请求前压缩**历史里尚未压缩的大工具输出**（包括 tokensave 开启前留下的），索引到 sources 供 `ts_search` 取回，并记为 `context_compress` 的 `hook.after` trace；持久化会话记录不变。历史输出只压缩一次并缓存，重复请求不再调用 Go 进程。 同时，除最近 4 条消息外的旧 assistant `reasoning` 块会从发送请求中剔除（持久化记录不变），记为 `reasoning_strip` 的 `hook.after` trace；推理块不建索引，仅记录其节省量。

一次性节省只算“这次工具输出少返回了多少字节”；同一段被压缩的输出会在该会话之后的每一次 LLM 请求里继续少发送，因此面板另给出**估算累计节省**：`estimatedCumulativeSavedTokens = Σ 每条 trace 的 savedTokens × 该会话其后仍发送上下文的 assistant 请求数`。请求时间戳读取本机 OpenCode `opencode.db` 的 `session_message`（type=assistant）和 Claude Code `~/.claude/projects/*/<session>.jsonl` 的 assistant 记录（按 request/message id 去重）；匹配不到请求记录的会话按 1 倍计。这是“少发送的上下文 token”估算，不区分缓存读写价格，也未扣除上下文压缩/截断。 面板同时给出这些会话的**总 Token**（`totalTokens = 输入 + 缓存读写 + 输出 + 推理`，单列 `totalContextTokens` 为输入侧之和，`activeSince` 为该项目首个 trace 的生效时间，`activeContextTokens` 为各会话从首次 trace 之后开始计算的输入侧上下文（与节省的有效窗口一致），`cumulativeSavedPct = 估算累计节省 / activeContextTokens`），用于对照节省占比；OpenCode 取自 `session_v2` 的聚合列，Claude Code 取自 transcript 中 assistant 的 `message.usage`（按 request/message id 去重）。

JSON API：

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/summary?project=all\|name` | 首页两个核心数字：savedTokens（一次性工具输出节省）、estimatedCumulativeSavedTokens（含多轮重发的估算累计节省，附 `cumulativeMultiplier` 与 `cumulative` 明细）、totalTokens/totalContextTokens（相关会话总 Token 与输入侧上下文）、activeSince/activeContextTokens/cumulativeSavedPct（开启时间、生效窗口上下文与节省占比）、sessionCostUsd/estimatedSavedCostUsd（会话成本与按混合单价估算的节省金额，仅 OpenCode）、answerQuality（LLM 回答质量评测）及质量统计 |
| GET | `/api/traces?project=all\|name&direction=saving\|increase&limit=100` | Trace 列表（含 signed savedTokens / qualityScore / mechanism / status） |
| GET | `/api/traces/{traceId}` | 单条 trace 详情 + 每一步 span（attrs 原始数据） |
| GET | `/api/traces.csv?project=all` | 导出全部 trace 明细（开发者分析用） |
| GET | `/api/overview?project=all\|name` | 全时段 filter / hookIndex / sources / graph |
| GET | `/api/search?q=…&project=…` | 检索索引 |
| GET | `/api/health` | 版本、db、OTLP 是否开启 |

```bash
curl -s 'http://127.0.0.1:7788/api/traces?project=all&direction=increase'
curl -s 'http://127.0.0.1:7788/api/traces.csv?project=all'
```

### OTLP 导出开关（仅开发时使用）

默认 **关闭**（正常使用不发起任何 OTLP 网络请求）。需要把 trace 发给 Jaeger/Tempo/Grafana/Collector 做开发分析时才打开：

```bash
tokensave otlp status
tokensave otlp on --endpoint http://127.0.0.1:4318/v1/traces   # 写入 ~/.tokensave/config.json
tokensave otlp off
# 临时覆盖：TOKENSAVE_OTLP=1 / TOKENSAVE_OTLP=0
```

开启后每个 span 以标准 **OTLP/HTTP JSON**（`POST /v1/traces`，`traceId` 32 hex、`spanId` 16 hex、attributes 包含 `tokensave.saved_tokens` / `raw_bytes` / `output_bytes` / `tool` / `session_id` / `call_id` / `message_id` 等）异步尽力发送（400ms 超时失败也不影响 hook）。同一工具调用的 before/filter/after span 共享同一个 `traceId`，可直接在 Jaeger UI 里看到一条信息的完整瀑布图。OTLP 发送失败不影响本地 trace 落库和页面。

## 如何看到效果

```bash
tokensave doctor          # 安装状态、db、当前项目统计与全库汇总
tokensave gain --all      # 实际节省：过滤命令 + Hook 输出索引；含可被 ts_search 检索的索引规模
tokensave gain --all --json
tokensave graph status    # 代码图：文件/节点/边
```

在 OpenCode / Claude Code 会话里可以直接观察：

- 工具大输出会被替换为 `[tokensave] output indexed as source sN · … · digest … more: ts_search(...)`；被过滤的命令会带 `tokensave recall <hash>` 提示，`tokensave recall <hash>` 可取回原文。
- 请求代码问题时让 agent 调用 `ts_explore({query})`，再跑 `tokensave graph status` 或 `ts_stats` 看代码图/索引/事件。
- 复现整套效果指标：`python3 evals/quality_eval.py --fresh`，或直接看 `evals/reports/quality_report.md`（同模型同题对比 RAW / 压缩 / 恢复的正确率与 token）。

> 本机旧版插件曾把 Hook 事件记到启动目录（`richie`）而不是仓库目录，因此按项目执行 `tokensave gain` 可能只看到命令过滤；`tokensave gain --all` 会汇总全部项目，新版插件已在 `execute.before/after` 中传递项目目录，重启 OpenCode 后新事件会正确归属。

## 开发

```bash
gofmt -w .
go test ./...
go build -o bin/tokensave .
```

直接依赖仅 `modernc.org/sqlite`（纯 Go SQLite，含 FTS5）与 `github.com/BurntSushi/toml`，构建时会由 Go 模块系统下载（`go.sum` 已锁定）。全部 Go 源码与 62 条过滤规则都在本仓库内；运行不依赖 Node/Python 服务，但沙箱执行等功能会在使用时调用宿主已安装的 `bash`、`python3`、`node`、`go` 等工具。

## 许可证

本项目以 Apache License 2.0 发布（见 `LICENSE` 与 `THIRD_PARTY_NOTICES.md`）：

- `internal/filter/rules/*.toml`：改编/复制自 [rtk](https://github.com/rtk-ai/rtk)（Apache-2.0），版权与完整许可证见 `THIRD_PARTY_LICENSES_rtk.txt`
- 其余 Go 代码为独立实现；设计参考了 codegraph、billion-context（均为 MIT）以及 context-mode（Elastic License 2.0，仅能力/接口参考，未包含其源代码），详见 `THIRD_PARTY_NOTICES.md`
