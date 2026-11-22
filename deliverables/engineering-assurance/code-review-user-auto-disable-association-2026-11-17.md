# 成功自动禁用历史记录关联账号组：独立验收报告

**日期**：2026-11-17  
**工作流**：工作流 1（综合代码审查 / 独立 QA）  
**参与成员**：工程保障团队（独立验收）

---

## 📌 TL;DR

- 整体结论：**本轮独立验收不通过（IMPLEMENTATION_QA_FAIL）**。核心后端采集与本地读路径通过 fixture 核验，但历史 preview 尚不能判断未缓存记录是否可从上游精确补齐；前端完整分页会保留错误的截断警告。
- 严重度分布：🔴严重 0 项 / 🟠高 0 项 / 🟡中 3 项 / 🟢低 0 项。
- 阻塞 / 非阻塞：preview 能力与分页状态行为未满足既定验收要求，修复并补测前不建议部署或批量回填；本轮未访问生产或触发账号操作。

## 🎯 核心结论卡片

| 项目 | 内容 |
|------|------|
| 整体评级 | 🔴 不通过 |
| 阻塞项数量 | 2（历史补齐 preview 能力、前端完整分页状态） |
| 关键行动项 | 4 条 |
| 建议下一步 | 完成只读精确补齐预演、修正分页完整性计算，再交独立 QA 复验 |

---

## 🔍 审查发现（按严重度排序）

| # | 严重度 | 类别 | 文件:行 | 问题描述 | 建议修复 | 来源 |
|---|--------|------|---------|---------|---------|------|
| 1 | 🟡中 | 功能 / 可复查性 | `backend/internal/api/relay_stations.go:480-549`、`backend/internal/api/relay_stations.go:552-621` | preview 复用本地历史 GET 路径，只读取本地日志和已缓存的 confirmed 投影；不会读取当前上游用户/注册审计列表与详情。它可以报告“本地缓存已确认”的关系，却无法逐条判断未缓存旧记录是否可精确补齐、用户是否已删除或详情是否缺失。并且默认仅分析一页，当前返回 `has_more`，不构成全量历史预演。 | 在显式 preview 路径实现只读、限量的上游列表/详情同步与精确匹配；逐记录分类并附最小来源引用；对分页/超时/缺失明确 incomplete。全程禁止写历史表和调用状态变更接口。若本轮不提供上游预演，应将其明确标为“本地缓存预览”而非历史补齐 dry-run，并判定需求 C 未完成。 | 工程保障团队 |
| 2 | 🟡中 | 前端分页 / 状态 | `frontend/components/relay/user-auto-disable-log-dialog.tsx:143-171` | 后端 `history_incomplete` 表示当前页之后仍有记录（见 `backend/internal/api/relay_stations.go:544-549`）。前端把首屏值写入 `historyIncomplete`，随后通过逻辑或累积后续页的值，因此第一页有后续页时，该值即使最终读完仍保持 `true`；成功读完 2 页后仍会展示“历史记录达到读取上限，当前列表不完整”的错误警告。另一方面，`has_more=true` 但 `next_cursor` 缺失时，循环不会运行，`hasMore` 计算为 false，前端没有自行标记异常游标不完整。 | 将“当前页尚有下一页”与“达到 20 页/2000 条上限或读取失败”分开计算；仅在达到上限、游标缺失/重复/异常或请求失败时标记不完整。增加多页完整加载后无警告、`has_more` 缺 cursor、重复 cursor、下一页失败等浏览器 fixture。 | 工程保障团队 |
| 3 | 🟡中 | 证据完整性 | `backend/internal/api/relay_stations.go:585-619` | 读取本地 registration cache enrichment 时无条件把记录顶层 `evidence.Status` 设为 `complete`。若原快照含 confirmed 注册证据缺失、但并发来源仍为 `partial`，加入注册 IP 后会把总状态升成 complete；并发来源本身虽仍被前端拒绝用于建边，但 API 的 `association_data_complete` 检查只看顶层状态，可能因此不显示“部分关联信息暂不可用”警告。 | 合并缓存来源时保留其他 source 的 partial/unavailable 状态；只有所有要求的来源完整时才升为 complete。添加“confirmed 注册缓存 + partial 并发来源”的 API/前端回归用例。 | 工程保障团队 |

### 已核实通过的实现点

- `backend/internal/relay/service.go:2839-2885` 固定使用 `page_size=200`，最多 100 页；遇到重复/无效审计 ID、总数/页数不满足、空页或安全上限时标记扫描不完整。`backend/internal/relay/service.go:2887-2969` 对缺少列表请求体的记录使用最多 8 个 worker 拉取详情，并把失败纳入不完整状态。
- `backend/internal/relay/service.go:2972-3126` 仅对详情邮箱与当前用户邮箱规范化后唯一匹配、注册状态成功、IP 合法且无列表/详情来源冲突的记录设置精确证据；完整审计覆盖不成立时会撤销本轮匹配结果，未观察到按时间近邻确认。
- `backend/internal/relay/service.go:3272-3362` 缓存写入的是必要投影与带站点/密钥作用域的 HMAC 邮箱 fingerprint；不把原始邮箱或完整请求体写入缓存。失败详情设置退避重试状态。
- `backend/internal/storage/relay_stations.go:160-218` 不完整新扫描会保留已有 confirmed cache 行；`backend/internal/relay/service.go:3138-3266` 复用要求缓存新鲜、完整且当前用户邮箱 fingerprint 精确匹配。
- `backend/internal/relay/user_risk.go:563-598` 独立构造关联证据；`backend/internal/relay/user_risk.go:723-748` 仅远端禁用 PUT 成功后写入自动禁用历史，并单独持久化原因和关联 JSON。旧时间/原因/分数不会由历史读取代码重算。
- `backend/internal/api/relay_stations.go:484-549` 历史读取本地分页和快照，不调用上游用户列表/审计接口；`frontend/lib/user-auto-disable-log-groups.ts:15-49` 仅接受已确认的版本化来源，旧记录只兼容明确的显式正向证据；`frontend/lib/user-auto-disable-log-groups.ts:57-103` 保留传递并查集，外部 related user 只作桥接、不增加展示账号数。
- `backend/migrations/0020_user_auto_disable_association_evidence.sql:5-43` 仅新增字段、索引与最小投影表；`backend/internal/storage/storage.go:107-150` 注册两个模型 AutoMigrate。未执行迁移或任何生产写入。

### 测试覆盖缺口

- 零得分/未达单项阈值时，代码路径会独立构造 `Associations`，但现有 `TestUserRiskAssociationExplanationSnapshotsOnlyScoredMatchingReasons`（`backend/internal/relay/user_risk_associations_test.go:84-131`）主要断言计分原因未产生，没有断言此情形的 `Associations` 仍包含 confirmed 证据，也没有专门验证“其他信号使用户达到总阈值后，零得分关联仍写入成功禁用历史”。
- 采集测试验证了 `page_size=200`、详情邮箱匹配、8 worker、退避和最多 100 页 fail-closed；没有独立测试返回 `page` 字段与请求页不一致、重复 cursor、跨页真实边界或列表请求体包含邮箱时跳过详情。
- 浏览器 fixture 仍以旧式 `registration_ip`/`reasons` 证据为主，没有覆盖新的 `association_evidence` 零得分快照，也没有覆盖异常 cursor 与完整加载 100+ 条后的准确完整性状态。
- 没有运行真实 PostgreSQL 实例集成验证；迁移文件只做了静态审阅和项目 AutoMigrate 登记核对。

## ✅ 行动清单（按优先级排序）

| # | 行动 | 负责角色 | 紧急度 | 预期完成 |
|---|------|---------|---------|---------|
| 1 | 完成受限只读上游 preview：逐条验证现存用户、成功注册详情邮箱唯一精确匹配、合法 IP；输出脱敏来源与分组前后变化，写入计数固定为 0 | 软件开发团队 | P0 | 下一轮 QA 前 |
| 2 | 修正前端 `history_incomplete` 累积逻辑，并将缺失/重复 cursor、请求失败和触达上限显式标为不完整 | 软件开发团队 | P0 | 下一轮 QA 前 |
| 3 | 缓存 enrichment 保留每个证据 source 的 partial/unavailable 状态，补充对应 API/UI fixture | 软件开发团队 | P1 | 下一轮 QA 前 |
| 4 | 增加零得分 confirmed evidence 的端到端快照测试，以及审计分页响应页码异常/重复 cursor 测试 | 软件开发团队 / 测试专家 | P1 | 下一轮 QA 前 |

## ⚠️ 待完善 / 已知局限

- 生产分组数据未重新取数；本轮完全没有访问生产站点、生产数据库、Gateway 用户列表或审计接口。
- 未执行迁移、历史批量补齐、账号禁用/启用、部署、提交或推送。
- 当前 5 组 Playwright PASS 证明 mock 页面交互、刷新、切站竞态和手机布局基本正常，不覆盖上述新状态边界；不能据此认定修复全部通过。
- 全量 Go fixture、TypeScript、浏览器与构建结果通过，不等于实现满足全部业务验收标准。

## 📚 数据来源 & 成员产出索引

- 工程保障团队独立代码审阅：本报告记录的实现路径、失败条件和测试断言。
- 实施前 QA 基线：[qa-baseline-user-auto-disable-log-groups-2026-11-15.md](../../docs/engineering-assurance/qa-baseline-user-auto-disable-log-groups-2026-11-15.md)
- 架构设计/实施记录：[2026-11-15-user-auto-disable-association-evidence.md](../../docs/superpowers/plans/2026-11-15-user-auto-disable-association-evidence.md)

---

> 本报告由工程保障团队 AI 协作生成，关键决策请由人类工程负责人复核。
