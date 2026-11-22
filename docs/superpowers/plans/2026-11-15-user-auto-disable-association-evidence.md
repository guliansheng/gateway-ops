# 用户自动禁用记录关联证据修复设计

- 日期：2026-11-15
- 状态：实现已落地，离线回归通过，等待独立验收
- 范围：GatewayOps 中“成功自动禁用历史记录—关联账号组”
- 约束：本轮只设计，不覆盖已有未提交改动；不提交、不推送、不部署、不批量写生产历史，不操作远端账号状态，不调用付费模型。

## 1. 目标与非目标

### 目标

1. 以 Sub2API 注册审计详情中的精确邮箱匹配为唯一可信的注册账号归属依据，兼容“列表无 `request_body`、详情有 `request_body`”及服务端分页上限 200。
2. 把“关联证据”从风险分数/原因快照中拆出：即使信号未达到计分阈值或权重为 0，只要证据可信，仍保存关联；旧记录的封禁时间、原因、分数和阈值不变。
3. 历史记录补齐先提供只读、逐记录、可复查的 dry-run；缺证据、超时、删除用户、重复邮箱或上游分页不完整时明确标记未确认，不按账号数、相近时间、邮箱样式猜测关系。
4. 消除历史读取固定最近 100 条和存储最多 200 条导致的分组截断；保留旧客户端兼容，同时提供稳定游标读取。
5. 前端明确这是“成功自动禁用历史记录”，只展示 GatewayOps 已成功调用远端禁用后保存的记录，不混入手动封禁或其他禁用方式。

### 非目标

- 不恢复已删除的远端用户，不自动解封，不修改风险策略，不改变既有风险分数语义以外的业务策略。
- 不保存完整审计请求体、密码、API Key、Token 或用于报告的邮箱/IP明文清单。
- 不在历史读取请求中逐条实时请求上游详情；不把详情同步失败变成阻塞历史展示。
- 不把“同样观察数量”“相近注册时间”“邮箱格式相似”“同一风险分数”当作关联证据。

## 2. 当前实现与根因复核

已核对的实现位置（均存在其他未提交改动，实施时必须增量修改）：

- `backend/internal/relay/service.go:2763-2875` 的 `registrationIPs` 请求 `/api/v1/admin/audit-logs` 时传 `page_size=500`，按列表 `request_body.email` 匹配用户；实际服务端每页最多 200，列表可不返回 `request_body`，详情 `GET /api/v1/admin/audit-logs/{id}` 才提供请求体。
- `backend/internal/relay/user_risk_associations.go:12-103` 当前历史补齐有 3 秒总超时，先拉用户再拉注册审计，并依赖 `ExactMatch`；它不能解决列表/详情契约，也不应把时间近邻升级为确定关联。
- `backend/internal/relay/user_risk.go:539-629` 的 `evaluateUserRisk` 在风险项正向计分时才生成 `UserRiskReason`，关联字段因此与得分耦合；`backend/internal/relay/user_risk.go:650-693` 只把 `ReasonsJSON` 写入自动禁用记录。
- `backend/internal/api/relay_stations.go:461-522` 的历史 API 读取最多 200 条，前端 `frontend/components/relay/user-auto-disable-log-dialog.tsx:133-149` 固定请求 `limit=100`。
- `backend/internal/storage/relay_stations.go:124-131` 的 `ListUserAutoDisableLogs` 固定 `limit <= 200`；`backend/internal/storage/model.go:468-482` 已有记录模型，但 `backend/internal/storage/storage.go:107-147` 的 `AutoMigrate` 列表目前未显式包含该模型，实施时要核对现有生产表并补齐模型迁移路径。
- `frontend/lib/user-auto-disable-log-groups.ts:38-84` 已使用并查集支持同注册 IP、同 IP 并发、重复封禁和传递关联；该算法可保留，但数据源必须改为独立可信证据，且输入记录必须可完整分页读取。

工作区基线已检查：存在大量 `M` 与 `??` 文件，尤其上述 relay/API/storage/frontend 文件；本设计文档是本轮唯一新增设计产物，不得 reset、覆盖、提交或推送其他改动。

## 3. 架构决策

### 3.1 选择缓存化的注册审计详情索引

采用“审计列表索引 + 定向详情同步 + 本地最小投影缓存”，不采用每次页面打开时的 N+1 请求。

| 方案 | 结果 | 取舍 |
|---|---|---|
| 每次历史 GET 对所有审计日志请求详情 | 拒绝 | 实现直接，但 2369 条量级会产生 N+1、超时和上游限流；页面读取还会反复付出同样成本 |
| 只依赖列表 `request_body` | 拒绝 | 请求数少，但与真实上游契约不符，无法建立精确归属 |
| **缓存列表元数据，首次/增量只对缺详情项定向 GET** | **采用** | 首次同步仍可能有较多详情请求，但结果可复用、可重试、可复查；后续风险评估和历史页不再重复 N+1 |
| 按创建时间最近邻强行绑定 | 拒绝 | 在并发注册下会串号；只能作为历史诊断候选，不能进入可信证据、自动禁用或分组 |

同步规则：

1. 注册审计列表请求固定使用服务端实际上限 `page_size=200`，读取响应中的 `page/pages/total/page_size`；不假设请求值一定被接受。
2. 继续翻页直到 `pages`/`total` 满足，或出现空页；检测重复审计 ID、页码不前进、达到安全页上限时返回 `incomplete`，不得静默当作完整。
3. 列表只保存 ID、时间、状态码、客户端 IP 等元数据；详情请求只解析需要的邮箱字段和必要的 IP/时间一致性信息，立即丢弃原始请求体。
4. 详情同步使用有界并发（建议 8 个 worker）和调用方上下文；成功详情永久/长 TTL 复用，失败或未匹配项按退避重试。历史 GET 不触发全量同步；风险评估/显式 dry-run 才能触发有界同步。
5. 仅当注册成功、IP 合法且详情邮箱与当前用户列表规范化后唯一相等时建立 `confirmed` 归属。邮箱只在进程内用于比较，不进入缓存、日志、报告或关联快照。
6. 列表 IP 与详情 IP 若同时存在且冲突，标记 `source_conflict`，不产生关联；详情缺 IP 时可使用同一审计列表的 IP，但来源须记录为列表元数据 + 详情邮箱匹配。

### 3.2 独立关联证据快照

保留现有 `ReasonsJSON` 作为触发时的风险原因/分数快照，不改字段含义；新增 `AssociationEvidenceJSON` 作为记录级关联证据快照。两者互不推导：

```go
// 命名和字段以实现时的 Go 类型为准；JSON 版本必须显式保留。
type UserAssociationEvidence struct {
    Version           int                         `json:"version"`
    Status            string                      `json:"status"` // complete | none | partial | unavailable | legacy
    Registration      *RegistrationIPEvidence     `json:"registration,omitempty"`
    ConcurrentUserIDs []int64                    `json:"concurrent_user_ids,omitempty"`
    Sources           []AssociationEvidenceSource `json:"sources,omitempty"`
}

type RegistrationIPEvidence struct {
    IP           string  `json:"ip"`
    AuditLogIDs  []int64 `json:"audit_log_ids,omitempty"`
    MatchMethod  string  `json:"match_method"` // registration_detail_email_exact
}

type AssociationEvidenceSource struct {
    Kind          string `json:"kind"` // audit_log_detail | usage_overlap | legacy_snapshot
    Status        string `json:"status"`
    ReferenceIDs  []int64 `json:"reference_ids,omitempty"`
    WindowSeconds int    `json:"window_seconds,omitempty"`
}
```

实现约束：

- `complete` 表示本次关联数据源已完整读取且没有发现跨账号关系；`none` 表示完整读取后没有关系；`partial/unavailable` 表示存在尚未确认的来源；`legacy` 仅用于旧记录的只读投影。
- `Registration` 只能来自 `confirmed` 的详情邮箱精确匹配；不从 `Observed`、账号数量或时间差计算。
- `ConcurrentUserIDs` 只能来自实际合法 IP 的并发重叠事件，记录有效的其他用户 ID，即使并发数量低于计分阈值或权重为 0；不从 `same_user_multi_ip`、相同计数或同时间戳推导跨账号关系。
- 只保存规范化后的必要关联值、审计 ID/来源类型/窗口参数；不保存完整 `request_body`、邮箱、密钥或原始用量事件。
- 无可信证据时字段省略，不能用空证据把两个账号连接起来。新记录即使没有得分原因，也必须保存 `Status=complete/none` 或明确的 `partial/unavailable`。

风险评估返回值应扩展为：

```go
type userRiskEvaluation struct {
    Score         int
    Level         string
    Reasons       []string
    Details       []UserRiskReason       // 原有计分快照，保持兼容
    Associations  UserAssociationEvidence // 独立证据快照
}
```

建议拆出 `collectUserAssociationEvidence`，在计分前后均可调用，但不得复用 `addQuantity` 的“得分大于 0 才追加”分支。`autoDisableRiskUsers` 在远端 PUT 成功后，沿用现有行为一次写入 `ReasonsJSON` 和 `AssociationEvidenceJSON`；封禁时间、原因、分数、阈值仍使用原值。

对现有 `registrationIPInfo` 建议增加来源状态（如 `Confirmed`、`Inferred`、`Unavailable`），而不是继续用一个 `ExactMatch` 布尔值承载所有含义：

- `Confirmed` 可用于计分、关联、历史分组。
- 旧时间近邻候选若为兼容显示而保留，只能标为 `Inferred`，不能写入 `AssociationEvidenceJSON`，不能参与自动禁用的完整性通过条件，也不能参与历史分组。
- 审计列表分页、详情或匹配不完整时，自动禁用整轮跳过；风险页可展示不完整状态，但不能把不完整数据当作安全确认。

### 3.3 最小敏感数据缓存表

新增 `RelayRegistrationAuditEvidence` 存储最小投影，不存邮箱和完整请求体：

| 字段 | 约束/用途 |
|---|---|
| `relay_station_id` + `audit_log_id` | 唯一键；按站点隔离审计 ID |
| `action` | 固定 `auth.register`，避免混入其他审计动作 |
| `audit_created_at`、`status_code` | 保留来源元数据 |
| `client_ip` | 规范化后的必要证据；仅供证据计算，不进入报告/日志 |
| `matched_user_id` | 仅唯一精确匹配成功时填写；删除/不匹配保持空 |
| `match_status` | `confirmed`、`no_current_user`、`missing_email`、`ambiguous`、`invalid_ip`、`source_conflict`、`detail_unavailable`、`list_incomplete` |
| `detail_fetched_at`、`last_seen_at`、`retry_after` | 缓存新鲜度和退避控制 |
| `last_error_code` | 只存稳定错误码，不存响应体/密钥/邮箱 |

缓存表不改变自动禁用历史；它是可重新同步的派生索引。`confirmed` 才能构造注册 IP 证据。用户删除或当前列表中不存在时保留 `no_current_user` 状态，预演中报告“未确认”，不移除原自动禁用日志。

## 4. 历史记录模型、兼容与 API 约定

### 4.1 数据库模型

在 `relay_user_auto_disable_logs` 增加：

- `association_evidence_json TEXT NOT NULL DEFAULT '{}'`。
- 复合索引 `(relay_station_id, triggered_at DESC, id DESC)`，为稳定游标读取服务。

同时加入 `RelayUserAutoDisableLog` 和 `RelayRegistrationAuditEvidence` 的 `AutoMigrate`/手工迁移对照。现有记录默认 `{}`，不得回写 `ReasonsJSON`，不得重算 `RiskScore`、`Threshold`、`TriggeredAt`、`Email` 或 `Username`。

建议按当前工作区最新迁移号创建 `backend/migrations/0020_user_auto_disable_association_evidence.sql`（实施前再次确认序号）：

1. 添加历史表的新 JSON 列和索引。
2. 创建审计详情最小投影表及唯一约束/查询索引。
3. 不在迁移脚本中访问上游、不批量回填历史、不更新远端用户。

### 4.2 历史 GET 兼容与稳定游标

保留现有路径：

```text
GET /api/relay-stations/:id/user-risk-auto-disable-logs
```

兼容规则：

- 旧 `limit=100` 仍合法，但只表示第一页大小，不再隐含“全部历史”；默认响应增加 `total`、`has_more`、`next_cursor`。
- 新客户端使用 `limit`（建议默认 100、上限 500）和不透明 `cursor`；游标绑定 `(triggered_at,id)`，条件为严格早于游标，排序仍 `triggered_at DESC, id DESC`，避免新记录插入导致跳页/重复。
- 响应增加 `history_kind: "auto_disable_success"`，并保留 `association_data_complete` 旧布尔字段；可另增 `association_summary`（confirmed/legacy/partial/unavailable 计数）。
- 每条记录增加独立 `association_evidence` 投影。为兼容旧客户端，继续保留顶层 `registration_ip` 和 `reasons` 中已有字段，但新前端只以 `association_evidence` 为分组来源。
- 历史 GET 优先读取持久化快照/缓存，不同步全量上游详情；缺证据时返回记录本身、状态为不完整，并明确“缺少证据的账号不会强行合并”。

旧记录只读兼容：

1. `association_evidence_json` 有内容时优先使用新快照。
2. 新列为空但 `ReasonsJSON` 中有显式、合法、正向计分的 `registration_ip` 或 `related_user_ids` 时，可在内存中投影为 `legacy` 证据；不得把 `observed`/计数转换成证据，也不得写回旧 JSON。
3. 旧记录没有显式证据时，才由缓存/只读同步尝试补齐；失败仍返回历史记录，但 `association_data_complete=false`。

### 4.3 历史补齐 dry-run

新增只读服务能力，并可暴露为管理端 GET（建议路径）：

```text
GET /api/relay-stations/:id/user-risk-auto-disable-associations/preview
```

该接口只读本地历史、只读远端用户/审计列表/详情，绝不写 `relay_user_auto_disable_logs`，默认不触发远端状态变更。响应必须逐记录可复查，但不得包含邮箱、注册 IP 或完整请求体：

```json
{
  "data": {
    "mode": "dry-run",
    "writes": 0,
    "scanned_logs": 84,
    "records": [
      {
        "log_id": 123,
        "user_id": 456,
        "outcome": "confirmed|already_confirmed|no_current_user|ambiguous|missing_detail|timeout|incomplete",
        "source_kind": "audit_log_detail|usage_overlap|legacy_snapshot|none",
        "source_reference_ids": [789],
        "would_write": false
      }
    ],
    "counts": {
      "confirmed": 0,
      "already_confirmed": 0,
      "no_current_user": 0,
      "ambiguous": 0,
      "missing_detail": 0,
      "timeout": 0,
      "incomplete": 0
    },
    "groups_before": {"count": 0, "size_histogram": {}},
    "groups_after": {"count": 0, "size_histogram": {}},
    "expected_group_changes": 0
  }
}
```

示例数字只表示结构，不是生产结果。真实响应不返回 IP、邮箱、请求体或错误响应原文；`source_reference_ids` 仅允许必要的审计/本地记录 ID。预演应使用与前端相同的证据归并规则，输出分组数量、大小分布和变化数量，不能只报一个总数。

当前轮不提供 apply 路径、不执行历史批量写入。后续若要落地，应采用显式维护命令/受保护管理动作，默认 dry-run，要求二次确认和站点范围；写入只更新 `AssociationEvidenceJSON`，不改原因/分数/时间。

## 5. 历史回填与回滚

### 回填流程（后续明确批准后）

1. 只读预检：记录站点、日志总数、已有新证据数、缓存覆盖度和上游分页完整性。
2. 运行 dry-run，保存脱敏摘要和逐记录结果；若存在 `incomplete/timeout`，不允许声称全量完成。
3. 生成 `run_id`，按站点加互斥锁；每条只读证据先校验当前 `association_evidence_json` 仍等于预演基线。
4. 在事务/批次中写入新证据，并保留 `run_id + log_id + before_json + after_json + outcome` 的变更记录。不得写入 `ReasonsJSON`、风险分数、触发时间或远端用户。
5. 回填后再次只读计算分组，输出变化摘要；任何未确认记录保持独立。

为支持可逆落地，建议增加单表 `relay_user_auto_disable_association_backfill_items`（或使用等价的受控变更记录）：保存 `run_id`、站点、日志 ID、写入前后 JSON、结果和时间。回滚时只对当前值仍等于该 run 写入值的行恢复 `before_json`；发现后续人工/新任务已改变该行则拒绝覆盖并报告冲突。缓存索引不回滚，它是可重建的只读派生数据。

### 最小回滚

- 代码回滚：旧二进制忽略新增列/表；新增字段均为可选/默认值，旧 `ReasonsJSON` 不变。
- schema 回滚：保留新增列/缓存表是安全回滚首选，不执行破坏性 `DROP`；只有在确认无新证据、无回填 run 且有数据库备份时，才可另行清理。
- 数据回滚：按 `run_id` 使用变更记录和乐观校验恢复证据 JSON；不触碰远端账号状态。
- 任何回滚前都要保存只读 SQL 计数和 run 摘要，禁止用“重算原因”代替恢复原始快照。

## 6. 前端分组与完整读取

### 数据源

改造 `frontend/lib/api-types.ts`：增加 `UserAssociationEvidence`、记录级 `association_evidence`、来源状态和分页字段。改造 `frontend/lib/user-auto-disable-log-groups.ts`：

1. 首选记录级独立证据；只有兼容旧记录时才读取明确的旧 reason 字段。
2. 可信注册 IP 和并发用户 ID 仍用并查集做传递归并；零得分但已确认的证据必须参与分组。
3. 不使用邮箱模式、时间、分数、观察计数或未知用户 ID 建边；未知关联 ID可以作为桥接证据，但不计入当前返回的已禁用账号数量。
4. 分组函数保持纯函数、不修改历史记录输入。

### 读取策略

改造 `frontend/components/relay/user-auto-disable-log-dialog.tsx`：

- 首次打开请求第一页，按 `next_cursor` 继续读取，直到无更多页或达到显式安全上限；可采用自动加载全部已知历史，也可在大数据量时提供“加载更多”，但未读完时必须显示“分组可能尚未完整”。
- 刷新/切换站点要取消或丢弃旧请求，重新从第一页构造分组；不能把上一站点的记录合并进来。
- UI 标题和说明固定强调“成功自动禁用历史记录（只含远端禁用成功后保存的记录）”，不要显示为泛化的“禁用记录”。
- 关联证据不完整时只显示警告和独立记录，不强行合并；保留原始封禁时间、原因、风险分数和阈值。
- 不因为历史页缺证据而阻塞已有记录展示，也不在页面打开时调用远端用户禁用接口。

有界策略建议：单页 100、最大连续自动读取页数/记录数作为显式常量（例如 20 页/2000 条，最终由产品确认）；达到上限时响应和界面都标记 `history_incomplete=true`，不能把截断结果称为全量分组。后端存储查询本身不再硬编码最多 200 条。

## 7. 实施任务（按序）

### 阶段 1：存储与契约（终端通负责实现）

1. 新增/更新 `RelayUserAutoDisableLog` 的关联证据字段、缓存模型、游标查询和必要索引；核对 `backend/internal/storage/storage.go:107-147` 的 `AutoMigrate` 清单。
2. 编写 `backend/migrations/0020_user_auto_disable_association_evidence.sql`（序号以实施时最新迁移为准），只做 additive schema，不接触远端。
3. 保持旧 JSON、旧 API 字段、原始时间/原因/分数兼容；先加类型和 fixture，再接业务。

### 阶段 2：上游证据采集与风险解耦

1. 在 `backend/internal/relay/service.go` 增加真实分页上限适配、详情读取、缓存复用、失败状态和完整性检测；详情解析不得打印/保存完整请求体。
2. 替换 `registrationIPs` 的单一 `ExactMatch` 语义；时间近邻仅可作为非可信候选，不能进入关联证据或自动禁用通过条件。
3. 在 `backend/internal/relay/user_risk.go:539-693` 拆出独立关联证据收集和持久化；验证零得分/低于阈值仍保存可信关联。
4. 重做 `backend/internal/relay/user_risk_associations.go` 的历史读取：优先快照/缓存，缺失时只读补齐，失败可见但不阻塞历史。

### 阶段 3：API、预演与前端

1. 扩展 `backend/internal/api/relay_stations.go:461-522` 的游标历史响应和记录级 evidence 投影，保留 `limit=100` 兼容行为。
2. 增加只读 preview 服务/API，输出逐记录来源、状态、可补齐数量和预期分组变化；响应脱敏。
3. 更新 `frontend/lib/api-types.ts`、`frontend/lib/user-auto-disable-log-groups.ts`、`frontend/components/relay/user-auto-disable-log-dialog.tsx`，移除“最近最多 100 条”作为全量暗示，支持完整/有界游标读取和状态提示。

### 阶段 4：回归与独立验收

1. 实施者先完成 Go/TS fixture 和本地 dry-run，不写生产历史。
2. 软件开发团队将代码和测试结果交工程保障团队独立验收；验收人员不得依赖实现者口头结论。
3. 验收通过后只汇报变更文件、命令、实际输出、预期/实际分组变化和未解决项；本轮仍不提交、推送、部署或批量回填。

## 8. 必测场景与命令

### Go 后端

至少新增/更新以下隔离 fixture：

- 审计列表每页 200、列表无 `request_body`、详情包含邮箱；跨页匹配且不漏页。
- 详情成功、详情超时、HTTP 错误、缺邮箱、非法/本地 IP、列表/详情来源冲突。
- 当前用户存在、已删除/不在当前列表、重复邮箱导致 ambiguous；任何一种都不按时间近邻建立关系。
- 缓存命中不重复请求详情；未确认状态按退避重试；历史 GET 不触发全量 N+1。
- 注册 IP 同 IP 合组、并发直接关联、传递关联、零得分/低于阈值仍保存独立 evidence；同计数/相近时间/邮箱格式不合组。
- 旧 `ReasonsJSON` 能读取且原字段不变；旧记录历史补齐只读不改 `ReasonsJSON`。
- 游标边界同时间戳、插入新记录、空页、重复 ID、总数/页数矛盾；超过安全上限正确报告 incomplete。
- preview 逐记录来源、预期分组变化、writes=0；apply/rollback fixture（若本轮实现）验证乐观冲突不覆盖后续修改。

按 `AGENTS.md` 的离线容器环境执行适用测试，核心命令：

```text
cd backend && go test ./internal/relay ./internal/api -run 'TestUserRisk|TestRelayUserRisk' -count=1
```

如宿主无 Go，使用 `AGENTS.md` 记录的 `golang:1.26.11-alpine` 离线容器流程；不得连真实账号或生产数据库。

### 前端

```text
cd frontend && node --test lib/user-auto-disable-log-groups.test.ts
cd frontend && node tests/user-auto-disable-log-groups-browser.test.mjs
cd frontend && ./node_modules/.bin/tsc --noEmit -p tsconfig.json
cd frontend && pnpm build
```

纯函数和浏览器 fixture 必须覆盖真实列表/详情契约的 mock 结果、跨页完整分组、零得分 evidence、旧记录、刷新失败/切站竞态、完整性警告和手机换行。浏览器无法启动时如实报告环境阻塞，不能用脚本语法检查代替页面验收；`pnpm lint` 若仍因仓库无 eslint 依赖不可用，也单独记录。

## 9. 只读预演与验收路径

1. 本地隔离 fixture：先验证缓存、详情解析、证据快照、游标和 preview；确认所有 HTTP 仅 GET，SQL fixture 无 INSERT/UPDATE/DELETE。
2. 本机/测试站点：运行 preview，检查逐记录状态和分组前后计数；不调用远端用户状态更新路径。
3. 生产只读核验（需要另行确认后）：只允许自动禁用日志 GET、上游注册审计列表/详情 GET 和只读 SQL；不要为了验收调用 Gateway 用户列表路径，因为该路径可能执行自动风控。不得触发任何禁用、解禁、付费模型或生产批量写入。
4. 预期核对只报告脱敏统计：历史基线为 84 条/84 用户，当前保存证据曾显示 2 个双账号组和 80 条独立记录；重新取数后，若详情精确匹配仍成立，预期可确认的账号关系为 8 个多账号组（大小 14、12、12、12、10、6、4、2）及 10 个单账号 IP 记录，另有 2 条因用户已删除/无法确认而保持独立。该统计是历史基线/预期，不得代替验收时重新取数。
5. 只有在 preview 完整、Go/TS/浏览器回归及工程保障团队独立验收均通过后，才提交具体生产落地范围供用户再次确认；本轮不部署、不推送、不批量改写历史。

## 10. 风险、监控与停止条件

- **上游分页/详情契约再次变化**：记录稳定错误码和 `incomplete`，停止自动禁用；不要放宽到时间近邻。
- **详情数量大或被限流**：有界并发、缓存、退避；超过上下文/预算即预演失败或部分完成，不能伪装完整。
- **缓存陈旧**：记录 `detail_fetched_at/last_seen_at`；风险评估使用过期或不完整 evidence 时跳过自动禁用。
- **删除/重复用户**：状态为 `no_current_user/ambiguous`，不建立边；原自动禁用历史继续展示。
- **PII 泄露**：日志只记录站点、审计 ID、稳定错误码和计数；禁止记录请求体、邮箱、API Key、Token；报告只保留脱敏统计。
- **前端截断**：存在 `has_more/history_incomplete` 时显示明确警告，不能显示为完整分组。
- **证据与分数回归**：任何变更导致历史原因、分数、阈值或触发时间变化即停止验收；只接受独立 evidence 新增。

停止条件是：审计列表不完整、详情匹配不唯一、缓存/数据库写入失败、游标结果不稳定、preview 不能逐记录说明来源，或任意自动禁用状态变更路径被意外触发。

## 11. 当前实现核验

- 已实现固定 `page_size=200`、最多 100 页、8 个并发详情 worker；列表/详情字段冲突、详情失败、重复 ID、分页不完整均 fail closed。缓存只保存站点范围内的最小投影与 keyed email fingerprint，不保存邮箱或请求体；完整快照仅在 5 分钟内且当前用户 ID/邮箱指纹精确匹配时复用。失败详情按缓存 `retry_after` 退避。
- 缓存增强仅供本地历史 GET/preview 使用；历史读取不访问上游、不写数据库。preview 返回脱敏逐记录结果、分组前后摘要、`writes=0`，没有 apply。完整新扫描不会撤销未再出现在上游窗口中的已确认历史事实；扫描水位只用于缓存复用。
- 离线验证通过：`go test ./... -count=1`（`golang:1.26.11-alpine`，network none）；`tsc --noEmit -p tsconfig.json`；`node --test lib/user-auto-disable-log-groups.test.ts`（9/9）；Playwright mock 浏览器（5 组 PASS）；`pnpm build`。构建仅有超过 500 kB 的既有 chunk 提示。
- `git diff --check` 通过。尚未执行隔离 PostgreSQL 实例集成验证、工程保障团队独立验收、生产只读核对、回填、部署或提交；不得据此声称生产就绪。
