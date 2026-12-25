开始工作前，若以下通用约定未被自动展开，先读取：
- @[GENERAL](/home/fainic/data/my-agent-kit/human-agent-collaboration-rules/GENERAL.md)

涉及代码设计、编写、评审或测试时，先读取：
- `/home/fainic/data/my-agent-kit/human-agent-collaboration-rules/CODE.md`

## 知识库

- **统一检索 MCP**：`vela`（`http://127.0.0.1:8180/mcp`，按 `kb` 参数区分库）
- **项目专属知识库**：`/home/fainic/data/kbs/vela-kb`（`kb: "vela-kb"`）
- **个人通用知识库**：`/home/fainic/data/kbs/personal-kb`（`kb: "personal-kb"`）
- **读取原则**：**不要默认读入**；仅当我明确提到“知识库”或要求查阅/记录时，再按需读取（操作前先调用 `vela` 的 `get_meta` 读取并遵循该库约定）。
