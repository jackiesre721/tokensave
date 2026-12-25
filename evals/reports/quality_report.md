# tokensave LLM 回答质量评测

- 时间：2026-12-25T01:41:39Z
- 模型（claude --bare --model haiku，无工具/无 hooks/无项目设置）：zhipu/glm-5.3[1m]
- 判分：确定性 regex 证据匹配（非 LLM judge）；每题先要求“仅依据 CONTEXT，信息不足输出 INSUFFICIENT_INFO”
- 隔离：临时数据目录（不改动生产库）；来源二进制 `bin/tokensave`

## 汇总

| 场景 | 条件 | 正确率 | 证据覆盖率 | 输入 tokens/题 | 输出 tokens/题 | 总成本 USD | 调用数 | 相对 RAW Token 节省 |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| 输出过滤 | RAW（原始输出） | 100.0% (8/8) | 100.0% | 4266 | 119 | 0.1915 | 8 | +0.0% |
| 输出过滤 | FILTERED（仅过滤；纯 LLM 无法 recall） | 100.0% (8/8) | 100.0% | 1747 | 101 | 0.0859 | 8 | +59.0% |
| 输出过滤 | FILTERED + 自适应 recall | 100.0% (8/8) | 100.0% | 1747 | 101 | 0.0859 | 8 | +59.0% |
| 索引检索 | RAW（全文） | 100.0% (6/6) | 100.0% | 15405 | 72 | 0.1958 | 6 | +0.0% |
| 索引检索 | HOOK（PostToolUse 注入） | 100.0% (6/6) | 100.0% | 470 | 74 | 0.0212 | 6 | +97.0% |
| 索引检索 | HOOK + 自适应 search | 100.0% (6/6) | 100.0% | 470 | 74 | 0.0212 | 6 | +97.0% |
| 代码探索 | RAW（同 3 文件全文） | 100.0% (6/6) | 100.0% | 12182 | 186 | 0.3916 | 6 | +0.0% |
| 代码探索 | EXPLORE（ts_explore） | 100.0% (6/6) | 100.0% | 5196 | 132 | 0.1738 | 6 | +57.4% |
| 代码探索 | EXPLORE + 自适应 ts_node | 100.0% (6/6) | 100.0% | 5196 | 132 | 0.1738 | 6 | +57.4% |

> 说明：自适应条件的 token 成本 = 首轮压缩上下文调用 + 仅失败题触发的恢复调用；准确率按题最终结果（恢复成功则计对）。

## 1) 输出过滤（go test -v / grep）

- 原始/过滤字节：gotest 2,310 → 1,134 B；grep 26,901 → 8,112 B
- recall hashes：gotest `5248f4000808`，grep `9996d08ebd2f`
- 自适应触发/恢复：0 次恢复调用，恢复成功率 100.0%

| 题 | RAW | 压缩条件 | 自适应最终 | 证据在压缩上下文? |
|---|---|---|---|---|
| F_GR1 | ✓ | ✓ (internal/shell/shell.go:165) | ✓ | yes |
| F_GR2 | ✓ | ✓ (internal/graph/query.go:331) | ✓ | yes |
| F_GR3 | ✓ | ✓ (3) | ✓ | yes |
| F_GR4 | ✓ | ✓ (internal/hooks/hooks_test.go:24) | ✓ | yes |
| F_GT1 | ✓ | ✓ (TestSyncParseAndQuery, TestExplore) | ✓ | yes |
| F_GT2 | ✓ | ✓ (tokensave, tokensave/internal/app, tokensave/internal/store,) | ✓ | yes |
| F_GT3 | ✓ | ✓ (12) | ✓ | yes |
| F_GT4 | ✓ | ✓ (TestRewrite, TestSplitChain) | ✓ | yes |

## 2) 大输出索引 + Hook 注入

- 报告字节 50,065；Hook 注入 additionalContext 1,078 B（压缩 97.8%）
- Hook 上下文 chunk 头：--- chunk 0 (digest) ---, --- chunk 2 (digest) ---, --- chunk 4 (digest) ---, --- chunk 6 (digest) ---, --- chunk 8 (digest) ---
- 若每题都附带 search 结果，证据覆盖率：100.0%
- 自适应触发/恢复：0 次恢复调用，恢复成功率 100.0%

| 题 | RAW | 压缩条件 | 自适应最终 | 证据在压缩上下文? |
|---|---|---|---|---|
| F_F1 | ✓ | ✓ (maxAttempts=7, backoff=250ms) | ✓ | yes |
| F_F2 | ✓ | ✓ (Timeout: 45 seconds; pgbouncer port: 6432) | ✓ | yes |
| F_F3 | ✓ | ✓ (Feature flag: **ROLLBACK_SAFE**; required migration: **0042*) | ✓ | yes |
| F_F4 | ✓ | ✓ (LRU, 4096 entries, 300s) | ✓ | yes |
| F_F5 | ✓ | ✓ (24 and 512) | ✓ | yes |
| F_F6 | ✓ | ✓ (The auth signing key rotates every **36 hours**, and its cur) | ✓ | yes |

## 3) 代码探索（ts_explore）

- 查询：`Rewrite function shell hook constants`；选中文件：internal/hooks/hooks.go, internal/shell/shell.go, internal/hooks/adapters.go, internal/store/store.go, internal/hooks/hooks_test.go
- EXPLORE 输出 17,089 B vs 同 3 文件全文 41,084 B（压缩 58.4%）
- 自适应触发/恢复：0 次恢复调用，恢复成功率 100.0%

| 题 | RAW | 压缩条件 | 自适应最终 | 证据在压缩上下文? |
|---|---|---|---|---|
| C_Q1 | ✓ | ✓ (16384) | ✓ | yes |
| C_Q2 | ✓ | ✓ (4096) | ✓ | yes |
| C_Q3 | ✓ | ✓ (tokensave, rtk, ts) | ✓ | yes |
| C_Q4 | ✓ | ✓ (`tokensave run '<cmd>'` Per the comment on `Rewrite` in inte) | ✓ | yes |
| C_Q5 | ✓ | ✓ (**action: `"deny"`** — plus an extra **`"reason"`** field (u) | ✓ | yes |
| C_Q6 | ✓ | ✓ (8000) | ✓ | yes |
