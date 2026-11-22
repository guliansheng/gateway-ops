# 自动禁用历史关联与风控安全：2026-11-19 独立复验

**日期**：2026-11-19 UTC  
**工作流**：工作流 1 · 综合代码审查与独立验收  
**参与成员**：盾甲甲（安全和隔离数据库复验）、架构通（架构及前端复验）、甄宇航（协调汇总）  
**快照范围**：实现者交接的 26 项文件及相关依赖；不代表整个共享工作区，也不代表线上状态。

---

## 📌 TL;DR

- **验收 FAIL，不具备部署或生产核验条件。** 异常版本化证据可在隔离跨层反例中错误合组；评分提示也与合成对照结果不符。
- 严重度分布：🔴严重 0 项 / 🟠高 1 项 / 🟡中 2 项 / 🟢低 1 项。已复现缺陷与尚未交付的能力分别记录，不混称为测试通过。
- 安全入口在所测场景阻止模拟禁用，但原因包含固定关闭的身份总闸：**这份工作区代码暂停全部用户风控自动禁用**。该重大功能降级未获用户确认，也不表示线上已生效。
- 主体身份绑定、未缓存历史精确预演、超过 1000 条审计的可恢复续扫及生产回滚仍为 **BLOCKED**；一次性 PostgreSQL 测试不等于生产升级或回滚验收。

---

## 🎯 核心结论卡片

| 项目 | 内容 |
|------|------|
| 整体评级 | 🔴 不通过 |
| 阻塞项数量 | 3 项已复现问题需返修或明确一致性提示；另有 4 项能力 / 验证 BLOCKED |
| 关键行动项 | 5 条 |
| 建议下一步 | 固定指纹收口后，由软件开发团队协调终端通修复，再对新快照独立复验；不得据此部署 |

---

## 验收范围、指纹和安全边界

- 交接报告所列 26 项文件起始指纹与实现者报告一致；盾甲甲清单包含 26 项和 11 项依赖，架构通清单包含 26 项和 10 项依赖。两清单并集共 **43 项**，含交接文档和项目规范，不代表全工作区冻结。
- 2026-11-19 **02:55:52 UTC** 合并核对时，两份原始清单以及并集 `sha256sum -c` 均退出 0、所有条目匹配；完整终止指纹及起始比较可复查 [43 项指纹清单](</home/ubuntu/apps/gateway-ops/deliverables/engineering-assurance/qa-fingerprint-user-auto-disable-2026-11-19.sha256>)。该清单自身 SHA-256：`e3af3e88d6722cb65ce24b85540ee0d436f727e1a44e5f7934364288481a3361`。
- 起止指纹相同不能证明未列文件未变化，也不能排除期间变化后恢复。后续返修生成的新快照必须另行取指纹和复验。
- 两位复验者均已交付本轮结论，工具状态显示空闲；2026-11-19 **02:58:22 UTC** 再次校验 43 项全部匹配并结束本轮冻结（`FREEZE_ENDED`）。返修从此可由软件开发团队协调，不改变本报告对受检快照的结论。
- 只使用离线容器、合成 HTTP/SQL fixture 和环回 mock 浏览器；没有访问真实 Gateway、真实账号、生产数据库或生产 preview，没有修改业务源码、部署、提交或推送。
- `writes=0` 仅指所测历史 / preview 业务处理不写**禁用历史和关联缓存**；全局访问审计可能异步写日志，风险扫描可能更新关联缓存。本轮没有关闭访问审计。

## 🔍 审查发现（按严重度排序）

| # | 严重度 | 类别 | 文件:行 | 已验证事实 | 建议 | 来源 |
|---|--------|------|---------|------------|------|------|
| F2-A | 🟠高 | 证据解析 / 错误合组 | [user_risk_associations.go:193–205](</home/ubuntu/apps/gateway-ops/backend/internal/relay/user_risk_associations.go#L193-L205>) | 来源对象的重复 `status` 可令后值覆盖前面的未知状态；大小写别名也可映射到同一字段。断网合成 fixture 经持久 JSON → 历史 API → 实际前端归组及 preview 形成错误合组。反例测试 exit 0 表示成功复现，**不是产品通过**。这是异常数据反例，非已观察到的线上事件，也未触发真实禁用。 | 对各敏感对象的解码字段做严格去歧义处理；拒绝重复键、大小写别名及 JSON 解码后映射到同一字段的歧义；保留真实空值 / `{}` / `null` 的合法 legacy，异常 unavailable，禁止理由或顶层字段回退建边。转义键应纳入修复测试，不能仅依赖原始字面键检查。 | 架构通 |
| H1 | 🟡中 | 普通历史跨页一致性 | [relay_stations.go:279–307](</home/ubuntu/apps/gateway-ops/backend/internal/storage/relay_stations.go#L279-L307>)、[user-auto-disable-log-dialog.tsx:181–250](</home/ubuntu/apps/gateway-ops/frontend/components/relay/user-auto-disable-log-dialog.tsx#L181-L250>) | 合成浏览器例子中两页间同数插删并回填，总数及游标仍正常，却混合两个时点且无提示；未证实生产发生，也未确认存在单条删除入口。preview 的未验证提示是另一条路径，不能推断普通历史也已披露。 | 如果不能提供可验证一致快照，就明确提示普通历史跨页一致性未验证；不能仅以总数或游标相等证明完整一致。保留截断和异常游标告警。 | 架构通 |
| U1 | 🟡中 | 评分提示误导 | [历史对话框:64](</home/ubuntu/apps/gateway-ops/frontend/components/relay/user-auto-disable-log-dialog.tsx#L64>)、[配置对话框:253](</home/ubuntu/apps/gateway-ops/frontend/components/relay/user-risk-config-dialog.tsx#L253>) | 同一组合成输入比较 Git HEAD 旧采集与受检快照，聚合数 **2→0**、得分 **25→0**、完整性 **true→false**；所以“风险评分和手动管理不受影响”没有充分依据。HEAD 不代表线上；手动路径只静态检查，未做真实或端到端手动操作。 | 明确工作区版本的自动禁用暂停、评分输入与结果可能变化或数据不完整，处置前应人工核验；不要恢复不安全猜测以维持旧数字，也不要断言手动功能端到端已验证。 | 盾甲甲、架构通 |
| M1 | 🟢低 | 格式 | [0020 迁移](</home/ubuntu/apps/gateway-ops/backend/migrations/0020_user_auto_disable_association_evidence.sql>) | 架构通对 18 个未跟踪相关文件单查，发现该文件缺末尾换行；这不是 SQL 功能失败。 | 在不覆盖既有改动的前提下，返修时补末尾换行并检查格式。 | 架构通 |

## 🏗️ 分项结论与兼容性边界

| 分项 | 独立结论 | 范围和限制 |
|------|----------|------------|
| F1 自动处置 | **局部 PASS / 功能 BLOCKED** | 真实 `EvaluateUserRisks` 入口 16 个离线场景中，模拟账号 PUT=0、成功历史写入=0；贡献者和单页门槛另有不依赖固定 false 总闸的正反例。总闸固定 false，导致当前入口全部自动禁用暂停；动作层直接传入 `complete=true` 的正例有 1 次模拟 PUT 和 1 条模拟记录，不能证明入口可实际禁用。扫描发生在总闸前，仍可能写关联缓存。 |
| F2 证据 fail-closed | **FAIL** | 多数普通损坏 / legacy fixture 通过，但重复键和大小写别名导致错误合组，见 F2-A；现有快照或 legacy 可显示不等于已重新证明历史主体身份。 |
| F3 preview | **所测保守声明 PASS / 精确预演 BLOCKED** | 所测同数替换、插删、异常页及 2000/2001 条边界均声明 `history_consistency_verified=false`、`history_incomplete=true`、`association_data_complete=false`；结果仅是已加载窗口，不能作为可回填的完整结果。普通历史跨页风险另见 H1。 |
| F4 错误脱敏 | **所测路径 PASS** | 历史及 preview 的站点 / 计数 / 分页错误注入测试检查固定响应、内部错误和相关 GORM trace 脱敏；未关闭访问审计。处理器 fixture 不经过全局访问审计中间件，不等于全系统无写入。 |
| F5 历史重复记录 | **所测路径 PASS** | mock 浏览器验证了首屏及跨页去重、告警、异常游标、2000/2001 和切站竞态；不证明线上数据具有相同契约。 |
| 身份 / 预演 / 续扫 | **BLOCKED** | 真实主体可信绑定、未缓存历史的精确预演、超过 1000 条的可恢复续扫及其离线引擎均未交付；不得放宽安全门槛、用相近时间或邮箱形状代替证明。 |
| PostgreSQL / 回滚 | **隔离局部 PASS；生产回滚 BLOCKED** | 一次性无网 tmpfs PostgreSQL 中原样执行 0020/0021 各两遍、旧行默认 `source_verified=false`、真实 AutoMigrate 两遍、模拟旧列读写及合成备份恢复通过；未运行真实旧版二进制，不证明生产备份、升级兼容或回滚。 |

## 🧪 独立测试及可复现材料

| 检查 | 结果 | 证据与限制 |
|------|------|------------|
| Go 全套，断网 | exit 0；13 包通过、6 包无测试；输出 1,348 条 PASS、39 条 SKIP、0 条 FAIL | SKIP 包括外部数据库 / 网关前置条件；是输出行数，不是独立顶层测试总数。[摘要](</home/ubuntu/gatewayops-independent-security-20261119/go-suite-summary.txt>) |
| 安全 / 风控定向 | exit 0；46 顶层、119 子测试，0 SKIP / FAIL | [摘要](</home/ubuntu/gatewayops-independent-security-20261119/go-suite-summary.txt>) |
| 安全独立 overlay | exit 0；8 顶层、54 子测试 | 含入口 16 场景和独立门槛正反例；[复验说明](</home/ubuntu/gatewayops-independent-security-20261119/README.md>)列复跑入口。 |
| 隔离 PostgreSQL | 最终 exit 0 | [结果摘要](</home/ubuntu/gatewayops-independent-security-20261119/postgres-replay-summary.txt>)。调试期间曾因就绪探测和挂载分别 exit 2、125，修正后才通过；不掩盖失败历史。 |
| 架构 / API 断网定向 | exit 0；32 顶层、83 子测试，0 SKIP | [架构复验记录](</tmp/gateway-ops-arch-20261119-ZkhRiYnq/architecture-review-2026-11-19.md>)；临时目录可能被清理。 |
| 前端分组与类型 | 10/10，tsc exit 0 | 隔离 buildinfo；不等同于 eslint 检查。 |
| 前端构建 | exit 0，2543 模块 | 构建到临时目录，存在 >500 kB chunk 警告。 |
| mock 浏览器 | 历史 10 组、配置 1 组，均 exit 0 | 本地环回与模拟 API，屏蔽外部请求；另有独立历史同数替换反例。 |
| Git / 未跟踪文件 | `git diff --check` exit 0 | 不覆盖未跟踪文件；架构通单查 18 个发现 M1，不能等同完整审计或 gofmt。 |

### 运行入口及证据时效

- 安全与一次性 PostgreSQL 的复跑脚本及脱敏合成夹具保存在 `/home/ubuntu/gatewayops-independent-security-20261119/`；入口、镜像、只读源码、网络隔离和局限见 [README](</home/ubuntu/gatewayops-independent-security-20261119/README.md>)。脚本先校验对应基线，返修后不应当作新快照测试；运行前应阅读脚本。
- 架构方完整实际命令、可执行 overlay、反例和日志位于 `/tmp/gateway-ops-arch-20261119-ZkhRiYnq/`，[报告](</tmp/gateway-ops-arch-20261119-ZkhRiYnq/architecture-review-2026-11-19.md>)第 26–61 行列出前端、浏览器、Go 定向和跨层复现命令。**`/tmp` 不是持久交付，可能被系统清理**；结果只对应本报告指纹，测试通过可能表示缺陷被复现。
- 本报告未复述示例邮箱、IP、完整请求体或密钥；复验数据均为合成数据。源码、文档及日志的链接指向原工作区或测试现场，后续返修可能使代码行号移动。

## ✅ 行动清单（按优先级排序）

| # | 行动 | 负责角色 | 紧急度 | 预期完成 |
|---|------|---------|--------|---------|
| 1 | 严格拒绝证据敏感对象中解码后的重复键与字段别名歧义；补持久 JSON→API→前端 / preview 跨层正反例 | 终端通；软件开发团队审核 | P0 | 新快照独立复验前 |
| 2 | 修正两处风险评分与手动管理提示；明确自动禁用暂停、数据可能变化、人工核验 | 终端通 | P1 | 新快照独立复验前 |
| 3 | 普通历史无法证明跨页一致快照时明确披露；覆盖同数替换、插删、正常结束及异常游标 / 去重 | 终端通、架构通 | P1 | 新快照独立复验前 |
| 4 | 核对并修正 0020 末尾换行；保留全部既有修改 | 终端通 | P2 | 新快照独立复验前 |
| 5 | 在不削弱 fail-closed 的前提下，明确身份主体证明、可信投影、可恢复续扫、用户对功能降级的产品决策及生产回滚条件 | 软件开发团队、架构通、人类负责人 | P1 | 另行设计和授权后 |

---

## ⚠️ 待完善 / 已知局限

- 用户尚未确认接受全面暂停自动禁用；独立测试证明的安全降级不等于完整功能交付，更不授予部署权限。
- 线上账号、评分、历史分组、数据库 schema 和实际生产回滚情况本轮均未读取或验证，不能以 Git HEAD 或模拟输出替代。
- 真实 PostgreSQL 的测试仅限新建隔离实例和合成备份恢复；实际生产备份和回滚需单独计划、验证及授权。
- 此次团队在现有 `gateway-ops开发团队` 群内协作；当前身份无新建任务团队权限，不声称另建团队。

---

## 📚 数据来源 & 成员产出索引

- 盾甲甲：本群独立安全复验和持久化 [README](</home/ubuntu/gatewayops-independent-security-20261119/README.md>)、[Go 摘要](</home/ubuntu/gatewayops-independent-security-20261119/go-suite-summary.txt>)、[隔离 PostgreSQL 摘要](</home/ubuntu/gatewayops-independent-security-20261119/postgres-replay-summary.txt>)。
- 架构通：本群架构及前端独立复验、临时 [架构复验记录](</tmp/gateway-ops-arch-20261119-ZkhRiYnq/architecture-review-2026-11-19.md>)及同目录可复现夹具；临时目录可能清理。
- 实现者交接（非独立验收结论）：[repair-user-auto-disable-association-followup-2026-11-19.md](</home/ubuntu/apps/gateway-ops/deliverables/engineering-assurance/repair-user-auto-disable-association-followup-2026-11-19.md>)。
- 上一轮历史结论：[code-review-user-auto-disable-independent-2026-11-18.md](</home/ubuntu/apps/gateway-ops/deliverables/engineering-assurance/code-review-user-auto-disable-independent-2026-11-18.md>)。

---

> 本报告由工程保障团队 AI 协作生成，关键决策请由人类工程负责人复核。
