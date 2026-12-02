---
name: memory
description: 跨会话的持久记忆（remember/recall/link）。当用户提到"上次说过/之前决定过"、需要记住长期偏好与决策、或要查历史结论时使用。
---

# memory（持久记忆）

记忆存在本机 SQLite 里，跨会话、跨项目保留。写入的是**结论**，不是过程：
「用户要求所有 Go 错误必须用 %w 包装」值得记，「刚才读了 3 个文件」不值得。

## 什么时候用

- 用户表达了长期有效的偏好/约定/决策（技术选型、命名规范、不要做什么）。
- 用户说「记住」「以后都这样」「上次我们定的」。
- 开工前想确认历史决策：先 `recall`，别猜。
- **宿主已自动召回**：每次新输入都会把最相关的几条记忆拼进 system prompt 末尾的
  `<memory_context>` 段。看到那段就直接用，别为同一件事再 `recall` 一遍；
  只有它明显不够（话题换了、或要找的是别的切入点）时才自己查。
- **不要**在每轮都 recall；只在任务与历史有关时查。

## 怎么用

1. **recall**（先查，避免重复记）

   ```
   memory(action="recall", query="错误处理约定", intent="WHY", limit=5)
   ```

   `intent` 可选：`WHY`(原因) / `WHEN`(时间) / `ENTITY`(人物/组件) / `GENERAL`。
   不传则按查询自动判定。只需要快速关键词匹配时用 `search`（不走向量/图扩展）。

2. **remember**（存一条新结论）

   ```
   memory(action="remember",
          content="用户要求所有 Go 错误必须用 %w 包装后再返回",
          category="preference", importance=4,
          tags=["go", "error-handling"])
   ```

   - `category`：`preference` | `decision` | `fact` | `insight` | `context` | `general`
   - `importance`：1–5（5 = 长期硬约束，1 = 临时上下文）
   - 单条 ≤ 8000 字符；一条只讲一件事，长内容拆成多条
   - 返回里的 `action=skipped` 表示内容完全重复，没有写入
   - 返回里的 `semantic_candidates` / `causal_candidates` 是**候选**，不是已建立的关联

3. **link**（确认候选里真的有关联时才连）

   ```
   memory(action="link", source_id="<新 id>", target_id="<候选 id>",
          edge_type="causal", weight=0.8, meta='{"reason":"因为 X 所以改成 Y"}')
   ```

   `edge_type`：`semantic` | `causal` | `temporal` | `entity`。
   相似度高**不等于**相关：不同的两个事实用词可能很像，别乱连。

4. **维护**：`show(id)` 看全文，`forget(id)` 退休过期结论，`status` 看总量与占用。

## 边界

- 不记密钥、口令、token、私钥、一次性调试输出。
- 不记能从代码/文档直接读到的内容（那是 read/grep 的事）。
- 旧结论被新决策取代时：先 remember 新结论，再 `forget` 旧 id —— 静默覆盖会让
  下一个人（或下一次会话）看到互相矛盾的记忆。
- 记忆是辅助：与当前代码冲突时以代码为准，并顺手更新记忆。
