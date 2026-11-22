# 自动禁用历史关联：返修快照独立复验报告

**日期**：2026-11-19 UTC  
**工作流**：工作流 1 · 综合代码审查与独立验收  
**参与成员**：架构通（证据解析、跨层及浏览器复验）、盾甲甲（安全、风控和隔离数据库复验）、甄宇航（协调与汇总）  
**受检范围**：实现者交接的 60 项文件及两名复验者各自列明的依赖；不是全工作区快照，也不是线上环境。

---

## 📌 TL;DR（执行摘要）

- **整体不通过／BLOCKED，不具备部署或生产核验条件。** 上轮 F2、H1、U1、M1 返修在本次各自所测范围内通过，不等于原始功能需求已经完成。
- 本轮对上述返修专项**未新增确认缺陷**：🔴严重 0 项 / 🟠高 0 项 / 🟡中 0 项 / 🟢低 0 项；这是受测专项的发现计数，不代表全系统无缺陷。重大功能降级和未交付能力单列，不计作新发现缺陷。
- 当前工作区代码的身份总闸恒为 false，暂停**全部用户风控自动禁用**。这项重大降级尚未经用户产品确认，不代表线上状态；安全阻断通过不等于原有自动禁用功能可用。
- 真实主体绑定、未缓存历史的精确预演、超过 1000 条审计的可恢复续扫，以及生产回滚验证仍为 **BLOCKED**。本轮没有访问生产或授权部署。
- 断网 Go 全套、跨层合成夹具、前端类型与构建、mock 浏览器及一次性 PostgreSQL 专项测试均有独立结果；Go 全套仍有 39 个数据库前置条件 SKIP 事件。

---

## 🎯 核心结论卡片

| 项目 | 内容 |
|------|------|
| 整体评级 | 🔴 不通过／BLOCKED；不予部署或生产核验 |
| 阻塞项数量 | 5 类：未经确认的全面自动禁用暂停，以及主体绑定、未缓存精确预演、可恢复续扫、生产回滚四项能力／验证 |
| 关键行动项 | 6 条 |
| 建议下一步 | 保持 fail-closed；由软件开发团队处理未完成能力和产品决策，形成新快照后再独立验收 |

---

## 🔍 返修复验发现（按优先级与原发现编号）

| # | 分项 | 独立结论 | 证据与限制 | 来源 |
|---|------|---------|------------|------|
| F1 | 安全入口及自动处置 | **所测安全阻断局部 PASS；功能 BLOCKED** | 真实 `EvaluateUserRisks` 入口 17 个合成场景均无模拟账号 PUT、无成功禁用历史；贡献者与单页完整性门槛另测正反例，避免只靠固定关闭总闸掩盖问题。身份闸 [user_risk.go:686–694](</home/ubuntu/apps/gateway-ops/backend/internal/relay/user_risk.go#L686-L694>) 恒 false，故当前入口所有用户风控自动禁用均暂停；动作层直接传 `complete=true` 的模拟正例不能证明真实入口可用。 | 盾甲甲 |
| F2-A | 歧义证据与归组 | **所测范围 PASS** | 23 个独立三账号合成场景经原始持久 JSON → mock SQL → 真实历史／preview handler → 实际 TS 分组；包括上轮重复 `status` 错误合组反例、根／注册／来源／旧理由重复键、大小写及 Unicode simple-fold、转义后重名、合法转义、未知唯一字段、混合来源及传递桥接。历史与 preview 的受测组数一致；另对 24 个字段、248 个单字符折叠别名及转义／重复行为做 Go 解码对照。测试未穷举所有组合，合法结构不证明主体归属。见 [解析器](</home/ubuntu/apps/gateway-ops/backend/internal/relay/user_risk_associations.go#L190-L324>)。 | 架构通 |
| H1 | 普通历史跨页一致性 | **所测提示 PASS；一致快照未实现** | mock 浏览器覆盖单／多页、稳定数据、同数替换、插入／删除、2000／2001、旧服务缺字段、游标异常、首／跨页重复 ID、失败、切站及移动端。页面披露一致性未验证，并区分读取上限、异常和请求失败；未验证并不等于已观察到缺页。preview 仍声明不完整，统计限已读取窗口。见 [历史 API](</home/ubuntu/apps/gateway-ops/backend/internal/api/relay_stations.go#L643-L666>) 和 [历史弹窗](</home/ubuntu/apps/gateway-ops/frontend/components/relay/user-auto-disable-log-dialog.tsx#L181-L298>)。 | 架构通 |
| U1 | 评分和暂停提示 | **所测提示 PASS；评分变化须人工核验** | 两处对话框提示当前版本暂停及评分可能变化／资料不完整；合成同输入对照 Git HEAD 旧算法与当前算法，人数 **2→0**、评分 **25→0**、扫描完整性 **true→false**。HEAD 不代表线上；未对手动账号操作做端到端验收。来源未核验事件仍可能参与评分聚合，评分不等于可信身份依据，不能据此自动或手动直接处置。 | 架构通、盾甲甲 |
| M1 | 迁移格式 | **PASS（字节比对）** | [0020](</home/ubuntu/apps/gateway-ops/backend/migrations/0020_user_auto_disable_association_evidence.sql>) 相对旧清单只多末尾一个 LF；0021 新旧及实际 SHA-256 一致。这不是生产迁移证明。 | 盾甲甲 |
| F4 | 历史／preview 安全边界 | **所测 handler／mock 范围 PASS** | 未调用模拟上游，未写禁用历史或关联缓存；旧缓存未新增历史关联，preview 脱敏并声明不完整，所测错误响应与 SQL logger 注入未泄漏内部标记。handler fixture 不经过全局访问审计中间件；访问审计按配置仍可能异步写日志，风险扫描仍可能写关联缓存，不能说整个系统零写。 | 盾甲甲 |
| PG | 迁移、兼容与合成恢复 | **隔离专项 PASS；生产回滚 BLOCKED** | 新建、断网、数据目录 tmpfs 的一次性 PostgreSQL 上执行 0020／0021 各两遍、旧行 `source_verified=false`、实际 AutoMigrate 两遍、模拟旧列读写及合成备份恢复，exit 0；未运行真实旧版二进制，未访问生产库或验证生产回滚。临时容器经身份核验后已清理。 | 盾甲甲 |

## 🏗️ 架构与产品影响

- 普通历史的一致性提示是**对不可证明一致性的披露**，不是跨请求一致性快照；游标、排序和总数相同无法证明页面来自同一时点。
- JSON 解析与来源字段的结构校验不能重新认证既有快照真实性，也不能仅凭邮箱、相近时间或其他不可信线索证明历史主体身份。所测旧 legacy 兼容通过不意味着所有历史关系都已确认。
- 本次安全总闸前的风险扫描可能仍访问上游并更新关联缓存；此次复验仅离线 fixture，没有实际触发真实账号操作。不能把 `writes=0` 扩大为系统或自动评估全过程零写。
- 用户尚未接受全面暂停自动禁用这一重大功能降级；文案提示本身不构成产品同意，任何上线／生产操作均须另行授权。

## 🧪 独立测试结果

| 检查 | 本轮实际结果 | 口径及限制 |
|------|-------------|------------|
| Go 全套，断网 | exit 0：588 顶层 + 815 子测试 PASS；27 顶层 + 12 子测试 SKIP；0 FAIL；13 包通过、6 包无测试 | 39 是 Go JSON 的 SKIP **事件**，均因未配置一次性 PostgreSQL 测试 URL，未执行的测试不能算覆盖；隔离迁移专项不替代这些跳过项。 |
| 安全定向 | exit 0：31 顶层 + 145 子测试 PASS；0 SKIP／FAIL | 断网本地 fixture。 |
| 安全扩展 overlay | exit 0：8 顶层 + 59 子测试 PASS；0 SKIP／FAIL | 17 个入口合成场景及独立门槛正反例、history／preview 安全。 |
| 架构定向 Go | exit 0：36 顶层 + 134 子测试 PASS；0 SKIP | 不等于 Go 全套。 |
| 实际 API → TS 桥接 | 实现者新增 10 案在新快照独立复跑 exit 0；另有独立 23 案 Go／Node 均 exit 0 | mock SQL＋真实 handler＋实际分组；原始模拟响应仅内存管道，不是生产数据。 |
| Go 字段语义 | 24 个字段、248 个单字符 Unicode simple-fold 别名，另含合法转义与重复解码检查，exit 0 | 未穷举多字符组合和所有 JSON。 |
| 前端纯函数／类型 | 10／10、0 skip；`tsc --noEmit` exit 0 | 未运行不可用的 eslint／lint，类型检查不是 lint。 |
| 前端隔离构建 | exit 0，2543 模块 | 告警：outDir 在项目外不会自动清空；压缩后 chunk 超 500 kB。 |
| mock 浏览器 | 历史脚本 10 个 PASS 组、配置脚本 1 个 PASS 组，均 exit 0；另独立同数替换场景 exit 0 | 按顺序运行，使用本机环回与 mock，屏蔽外部请求；组数不是顶层测试数，也不是生产页面实测。 |
| 隔离 PostgreSQL | exit 0 | 一次性容器、无外网、合成数据；未验证生产回滚或真实旧二进制。 |
| 代码格式 | `git diff --check` exit 0；清单中 25 个未跟踪文件 UTF-8／LF／CR／尾空白检查 0 问题；27 个 Go 文件 `gofmt -l` 修正后 exit 0、无输出 | `git diff --check` 不检查 untracked；架构方首次 gofmt 路径映射有误曾 exit 123，修正路径后才通过，原失败保留在其证据目录。 |

### 实际复跑入口与依赖

以下是复验者本次实际使用并记录退出状态的入口；重跑前应先阅读脚本及其只读、离线和一次性容器前置条件，不应改为连接真实服务：

```bash
# 两项仅使用本机缓存镜像；脚本先后校验各自依赖指纹
bash /home/ubuntu/gatewayops-independent-security-refit-20261119/replay-offline.sh
bash /home/ubuntu/gatewayops-independent-security-refit-20261119/replay-postgres.sh

# 架构 Go / 独立跨层 / TS / 隔离构建 / 三组 mock 浏览器复验
bash /home/ubuntu/gatewayops-arch-qa-refit-20261119-ieLqZiPe/replay.sh
```

- 安全全套实际以 `docker run --rm --pull never --network none`、只读挂载源码与 Go 模块、`GOPROXY=off` 执行 `go test -json ./... -count=1`；完整容器参数、定向筛选器、实际时间和 39 个跳过原因见[安全报告测试记录](</home/ubuntu/gatewayops-independent-security-refit-20261119/security-review.md#L46-L68>)及[逐项跳过原因](</home/ubuntu/gatewayops-independent-security-refit-20261119/skip-reason-audit.txt>)。
- 架构复验的逐项命令、浏览器端口、`pipefail`、本机共享库路径和日志见[架构复验脚本](</home/ubuntu/gatewayops-arch-qa-refit-20261119-ieLqZiPe/replay.sh>)及[复验报告](</home/ubuntu/gatewayops-arch-qa-refit-20261119-ieLqZiPe/architecture-review-refit-2026-11-19.md>)；`/tmp/gateway-ops-playwright-shim.mjs`、镜像和缓存未来可能不可用。证据目录位于宿主本地，不代表已有异地备份。

## 快照指纹与安全边界

- 2026-11-19 **03:38:17 UTC** 主理人核对交接 60 项全部匹配；实现方确认停止相关写入后，于 **03:38:55 UTC** 再次核对通过。交接清单自身 SHA-256：`56f8437f42e05ff2ff49b3f40e3c4ee35f811b35c4102c949917675ec4d56fe9`。
- 安全方于 03:42:02 UTC 建立 273 项独立基线，SHA-256：`1a095bcab2e306702eaf3df7c07be49936082135c2d36298153bb85333a7c157`；架构方另固定 10 条记录，部分与 60 项重合，清单 SHA-256：`ec061f553fa5dc7f9f2405cab4b4b56b98e68441362f67612585f8d19af74ac6`。测试起止核验均匹配；主理人 **04:07:12 UTC** 核验 60 项、273 项及架构附加项全部匹配。
- 清单分别见[交接 60 项](</home/ubuntu/apps/gateway-ops/deliverables/engineering-assurance/repair-user-auto-disable-refit-2026-11-19.sha256>)、[安全 273 项](</home/ubuntu/gatewayops-independent-security-refit-20261119/baseline.sha256>)、[架构附加项](</home/ubuntu/gatewayops-arch-qa-refit-20261119-ieLqZiPe/extra-fingerprints.sha256>)；架构附加项包含可能被清理的临时浏览器 shim。起止匹配不能排除中途改后恢复，也不覆盖未列文件、所有运行时依赖或整个工作区。
- 两位复验者均确认已结束本轮受检文件读取、测试及指纹采集，且没有其启动的相关运行中测试任务；盾甲甲确认自建测试容器已清理。主理人于 **04:09:35 UTC** 最终核对交接 60 项、安全 273 项和架构附加项全部匹配，**04:09:36 UTC FREEZE_ENDED**。实现方确认的冻结是成员协作约定而非文件锁，不代表整个工作区未变。
- 本轮保留既有 M／??；未访问真实 Gateway 用户列表、真实账号、生产数据库或生产 preview，未运行生产迁移／回填，未关闭审计，未部署、提交、推送或修改 `.env`。

---

## ✅ 行动清单（按优先级排序）

| # | 行动 | 负责角色 | 紧急度 | 预期完成 |
|---|------|---------|--------|---------|
| 1 | 维持 fail-closed，不部署；向用户明确当前版本全面暂停自动禁用的范围与影响，取得独立产品决策，不将测试通过当成同意 | 软件开发团队、人类负责人 | P0 | 任何生产变更决策前 |
| 2 | 设计并实现可验证的历史主体绑定，不能用时间近邻、邮箱样式或同数猜测代替；证明目标和全部贡献者的可信性 | 架构通、终端通 | P0 | 新功能交接前 |
| 3 | 在身份可证明、授权范围明确的前提下完成未缓存历史的逐记录精确预演、来源及未确认数量；不写生产历史 | 终端通、软件开发团队 | P1 | 后续单独验收前 |
| 4 | 设计并离线验证超过 1000 条审计的有界、可恢复续扫与中断恢复，标明不完整和请求上限 | 终端通、架构通 | P1 | 后续单独验收前 |
| 5 | 补齐生产备份、迁移及回滚计划，并在用户另行授权后按限定范围验证；不将合成 PG 恢复当作生产演练 | 软件开发团队、人类负责人 | P1 | 任何生产变更前 |
| 6 | 补足依赖一次性 PostgreSQL URL 的相关测试或明确排除理由；对最终新快照重新固定指纹、运行离线安全／跨层／浏览器与数据库检查 | 盾甲甲、架构通、工程保障团队 | P1 | 新快照交付后 |

---

## ⚠️ 待完善 / 已知局限

- 此次通过只覆盖所列模拟案例；未穷举所有异常 JSON、并发时序、浏览器环境或未列入指纹的依赖。
- 当前工作区功能降级并非线上事实；未测真实账号、线上评分、真实历史分组、生产 schema 或手动账号端到端路径。
- 真实身份绑定、精确预演、可恢复续扫和生产回滚仍未交付／未验证；不能以旧基线或模拟结果填补。
- 一次性数据库的恢复测试没有使用真实旧版二进制及生产备份；Go 全套的 39 个 SKIP 事件不是通过。
- 本轮使用既有 `gateway-ops开发团队` 群协调；当前身份无新建团队权限，不声称另建团队。

---

## 📚 数据来源 & 成员产出索引

- 架构通：[架构专项独立复验](</home/ubuntu/gatewayops-arch-qa-refit-20261119-ieLqZiPe/architecture-review-refit-2026-11-19.md>)、[离线重跑入口](</home/ubuntu/gatewayops-arch-qa-refit-20261119-ieLqZiPe/replay.sh>)。
- 盾甲甲：[独立安全复验](</home/ubuntu/gatewayops-independent-security-refit-20261119/security-review.md>)、[复跑说明](</home/ubuntu/gatewayops-independent-security-refit-20261119/README.md>)。
- 实现者交接（非独立结果）：[返修交接](</home/ubuntu/apps/gateway-ops/deliverables/engineering-assurance/repair-user-auto-disable-refit-2026-11-19.md>)；旧轮结论：[2026-11-19 独立 FAIL 报告](</home/ubuntu/apps/gateway-ops/deliverables/engineering-assurance/code-review-user-auto-disable-independent-2026-11-19.md>)。

---

> 本报告由工程保障团队 AI 协作生成，关键决策请由人类工程负责人复核。
