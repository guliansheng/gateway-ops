# 自动禁用历史关联与风控安全：独立验收报告

**日期**：2026-11-18  
**工作流**：工作流 1 · 综合代码审查与独立验收  
**参与成员**：盾甲甲（安全复验）、架构通（架构及前端复验）、甄宇航（协调与汇总）  
**报告状态**：该快照的验收结论和已恢复的独立测试命令已记录；三组安全 overlay 夹具未持久保存。

---

## 📌 TL;DR

- **独立验收 FAIL / 未实现功能 BLOCKED，不得部署或进行生产核验。** 定向模拟已证明未核验来源可能参与风险计分并触发自动禁用；没有证据表明真实账号因此受影响。
- 严重度分布：🔴严重 0 项 / 🟠高 2 项 / 🟡中 2 项 / 🟢低 1 项。此为本报告针对当前快照的验收优先级归类，并非线上事故级别。
- 4 项发现建议作为发布阻塞；首屏异常重复展示为非阻塞改进。未缓存历史精确预演与大审计集续扫另属于**需求未完成**，不是已实现功能的测试失败。
- 后端离线全套、前端 9 项纯函数、类型检查、构建及 9 组 mock 浏览器局部通过；反例复现测试的 PASS 表示**缺陷成功复现**，不能当成产品通过。

---

## 🎯 核心结论卡片

| 项目 | 内容 |
|------|------|
| 整体评级 | 🔴 不通过；精确预演与续扫 BLOCKED |
| 阻塞项数量 | 已复现问题 4 项；另有 2 项未完成功能 |
| 关键行动项 | 6 条 |
| 建议下一步 | 软件开发团队转交终端通修复，固定新指纹后重新独立验收；未获得明确授权前不接触生产 |

---

## 验收范围与快照

- 对象为 `/home/ubuntu/apps/gateway-ops` 中终端通交付的 2026-11-18 快照。源码和测试相关关键文件的复验前、后 SHA-256 相同；指纹见下文。软件开发团队后续已启动修复，本报告**不代表后续修改后的代码状态**。
- 报告收口时再次核对，`backend/internal/relay/service.go`、`backend/internal/relay/user_risk.go`、`backend/internal/api/relay_stations.go` 三个文件指纹已经变化；这确认共享工作区已进入新修改阶段。新版本尚未独立复验，不能将本报告旧快照的缺陷行号或测试通过结果直接视为新版本结论。
- 安全复验由盾甲甲独立完成；架构、前端及浏览器复验由架构通独立完成；工程保障团队仅协调及汇总。实现者自测不替代本报告所述独立复验。
- Go 使用本地缓存镜像、容器断网、源码只读挂载和隔离 fixture；浏览器仅 mock、拦截外部请求。没有访问真实 Gateway、真实账号、生产数据库或生产 preview；没有执行迁移、部署、提交或推送。
- 工作区既有大量已修改及未跟踪文件，不能将整文件归为本轮独占改动；严禁 reset、clean 或覆盖既有成果。

## 🔍 审查发现（按严重度排序）

| # | 严重度 | 阻塞 | 类别 | 文件:行 | 问题与证据 | 建议修复 | 来源 |
|---|--------|------|------|---------|------------|----------|------|
| F1 | 🟠高 | 是 | 自动禁用安全 | [service.go:2900–2964](</home/ubuntu/apps/gateway-ops/backend/internal/relay/service.go#L2900-L2964>)、[service.go:3085–3123](</home/ubuntu/apps/gateway-ops/backend/internal/relay/service.go#L3085-L3123>)、[service.go:3204–3229](</home/ubuntu/apps/gateway-ops/backend/internal/relay/service.go#L3204-L3229>)、[user_risk.go:642–643](</home/ubuntu/apps/gateway-ops/backend/internal/relay/user_risk.go#L642-L643>)、[user_risk.go:698–794](</home/ubuntu/apps/gateway-ops/backend/internal/relay/user_risk.go#L698-L794>) | 隔离完整链路中，缺动作、缺时间、列表携带请求体但未读取详情、旧缓存 `SourceVerified=false` 四种来源均可形成 `ExactMatch=true`、`Incomplete=false` 的参与计数；在显式有效配置下，分数和阈值均为 25，实际发出一次**模拟**禁用并写入一条**模拟**历史。另一反例中目标来源已核验，未核验同组成员仍使目标跨越阈值；只校验目标自身不够。 | 展示评分与自动处置资格分离；所有可能影响聚合与决策的来源必须有可信性和完整性证明，否则自动处置 fail-closed；补齐四类来源、混合可信度、可信正例和白名单等完整入口回归。 | 盾甲甲 |
| F2 | 🟠高 | 是 | 历史证据可信性 | [user_risk_associations.go:112–140](</home/ubuntu/apps/gateway-ops/backend/internal/relay/user_risk_associations.go#L112-L140>)、[relay_stations.go:831–846](</home/ubuntu/apps/gateway-ops/backend/internal/api/relay_stations.go#L831-L846>)、[user-auto-disable-log-groups.ts:15–33](</home/ubuntu/apps/gateway-ops/frontend/lib/user-auto-disable-log-groups.ts#L15-L33>) | 隔离夹具复现非空损坏的新快照回退为 `legacy`，再由原有理由形成 `confirmed` 关联，两条模拟记录被合并。正常旧记录兼容与损坏的新快照应区分。 | 仅对确实未设置的旧列按既定兼容语义投影；非空损坏或不支持版本标 `unavailable/partial`，禁止经后端或前端备用路径建边，同时保留原历史展示。 | 架构通 |
| F3 | 🟡中 | 是 | 预演完整性 | [relay_stations.go:531–572](</home/ubuntu/apps/gateway-ops/backend/internal/api/relay_stations.go#L531-L572>) | 隔离 SQL 夹具模拟跨页期间删除一条、游标前新增一条，总数始终为 4，最终只扫描 3 条，却返回 `has_more=false` 且 `history_incomplete=false`。这是异常或并发变化的反例，非已观察到的生产事件。 | 核对累计数量，并提供可证明一致性读取的数据库方案；总数相等仍不足以证明无同数替换。不能证明时应显式 incomplete/一致性未验证。 | 架构通 |
| F4 | 🟡中 | 是 | 错误信息泄露 | [relay_stations.go:508–528](</home/ubuntu/apps/gateway-ops/backend/internal/api/relay_stations.go#L508-L528>)、[api.go:167–169](</home/ubuntu/apps/gateway-ops/backend/internal/api/api.go#L167-L169>) | 模拟站点读取和历史计数故障时，注入的内部错误标记原样进入响应，分别映射为 404、400；尚无真实敏感信息泄露的证据。preview 所测错误分支未复现该问题。 | 输入无效和站点不存在分别使用固定 400/404，其余内部故障使用固定脱敏 500；日志也须脱敏，不关闭访问审计。 | 盾甲甲 |
| F5 | 🟢低 | 否 | 异常分页展示 | [user-auto-disable-log-dialog.tsx:181–210](</home/ubuntu/apps/gateway-ops/frontend/components/relay/user-auto-disable-log-dialog.tsx#L181-L210>)、[浏览器测试:207–220](</home/ubuntu/apps/gateway-ops/frontend/tests/user-auto-disable-log-groups-browser.test.mjs#L207-L220>) | 首屏重复 ID 被检测并显示不完整告警，但重复元素仍留在数组中；隔离浏览器夹具观察到同一记录重复显示。现有测试仅检查告警，不检查去重。 | 保留告警，对首屏与后续页重复项稳定去重；浏览器断言卡片和计数。 | 架构通 |

## 🏗️ 架构与兼容性评估

- **未缓存精确预演 BLOCKED**：当前缺少可信、完整、有效期明确的当前用户身份投影。preview 对这类记录返回 `not_checked`，不发上游用户列表请求，不基于旧缓存新增关系；不能把这种安全保守行为称为完成了历史精确补齐。
- **大审计集可续扫 BLOCKED**：尚无具备完整性与一致性证明的分段续扫方案。历史上曾观察到 2,369 条审计，这不是当前实时统计；本轮没有查询生产，因此无实际修复后线上分组结果。
- 所测旧版显式理由和版本化历史快照在后端/前端分区规则一致；这并不证明旧证据已被重新验证。预演 `groups_before.count` 包含单账号连通分量，而页面“关联账号组”只统计多账号组，指标口径不同。
- 所测部分来源和分类引用路径通过，但“新增确认来源”的合并仅为辅助函数模拟，**不证明当前预演可以为未缓存记录生成可信候选**。
- 本地历史与 preview 所测业务路径不调用上游、不写业务历史或关联缓存。`writes=0` 不代表全系统零写：正常访问审计可能异步写入 `access_logs`。不得通过关闭审计规避；生产 preview 路由未获本轮授权。
- [迁移 0021](</home/ubuntu/apps/gateway-ops/backend/migrations/0021_registration_audit_source_verified.sql>) 静态声明旧数据默认不可信；[迁移 0020](</home/ubuntu/apps/gateway-ops/backend/migrations/0020_user_auto_disable_association_evidence.sql>)、0021、GORM AutoMigrate、真实 PostgreSQL 升级和回滚均未做数据库集成验证，不能据静态检查断言可安全升级或回退。

## 🧪 测试覆盖评估

以下为团队成员实际运行结果；均针对上文指纹快照，非生产验证。

| 检查 | 独立结果 | 说明 |
|------|----------|------|
| Go 全量离线 | 退出 0 | 所有实际执行包通过；追加 `-v` 输出含 39 条 SKIP，包括一次性 PostgreSQL 条件测试。 |
| 安全定向 | 退出 0，18 个顶层测试、41 个子测试 | 三组 overlay 反例也退出 0；这表示误封和错误回显反例成功复现。完整命令和夹具限制见下文。 |
| API 定向 | 退出 0，11 顶层测试 | 架构通运行；选择器和完整命令见下方。 |
| 架构 Go overlay | 退出 0，2 项 | `TestArchReviewedCrossPageRace`、`TestArchReviewedMalformedEvidence` 均成功复现缺陷，不是产品通过。 |
| TypeScript 分组纯函数 | 退出 0，9/9 | 现有 fixture 通过，不抵消损坏快照反例。 |
| TypeScript 类型检查 | 退出 0 | 构建增量文件位于临时目录。 |
| 前端构建 | 退出 0 | 输出至临时目录；存在 Vite 大 chunk 警告。 |
| mock Playwright | 退出 0，9 组 | 覆盖异常游标、元数据、乱序、2000/2001 条及切站竞态；截图关闭，外部请求被拦截。首屏去重需另补断言。 |
| Git/未跟踪文件 | `git diff --check` 退出 0 | 该命令不覆盖未跟踪文件；架构通另对下列 5 个文件检查尾随空白、CR 与末尾换行，不能等同完整审计或 gofmt。 |

5 个单独格式检查的未跟踪文件：[user-auto-disable-log-groups.ts](</home/ubuntu/apps/gateway-ops/frontend/lib/user-auto-disable-log-groups.ts>)、[user-auto-disable-log-groups.test.ts](</home/ubuntu/apps/gateway-ops/frontend/lib/user-auto-disable-log-groups.test.ts>)、[user-auto-disable-log-groups-browser.test.mjs](</home/ubuntu/apps/gateway-ops/frontend/tests/user-auto-disable-log-groups-browser.test.mjs>)、[relay_user_risk_association_preview_test.go](</home/ubuntu/apps/gateway-ops/backend/internal/api/relay_user_risk_association_preview_test.go>)、[relay_user_risk_association_security_test.go](</home/ubuntu/apps/gateway-ops/backend/internal/api/relay_user_risk_association_security_test.go>)。

### 已核实命令

```bash
# 仓库根目录：盾甲甲的 Go 全量离线测试
docker run --rm --pull never --network none --user "$(id -u):$(id -g)" \
  --tmpfs /tmp:rw,exec,nosuid,size=2g \
  -e GOTOOLCHAIN=local -e GOPROXY=off -e GOCACHE=/go-cache -e GOMODCACHE=/go-mod \
  -v "$PWD/backend:/src:ro" -v "$HOME/.cache/go-build:/go-cache" \
  -v "$HOME/go/pkg/mod:/go-mod:ro" -w /src \
  golang:1.26.11-alpine go test ./... -count=1
```

```bash
# frontend 目录：架构通的离线前端及 mock 浏览器测试
node --test --test-reporter=tap lib/user-auto-disable-log-groups.test.ts
./node_modules/.bin/tsc --noEmit -p tsconfig.json \
  --tsBuildInfoFile /tmp/gateway-ops-tsc-452174k2/tsbuildinfo
pnpm build --outDir /tmp/gateway-ops-build-45vgk8j8/dist
env -u USER_AUTO_DISABLE_LOG_SCREENSHOT_DIR \
  LD_LIBRARY_PATH=/home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0/libs/usr/lib/x86_64-linux-gnu \
  PLAYWRIGHT_MODULE_PATH=/tmp/gateway-ops-playwright-shim.mjs \
  PLAYWRIGHT_BROWSERS_PATH=/home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0 \
  USER_AUTO_DISABLE_LOG_TEST_PORT=3058 \
  node tests/user-auto-disable-log-groups-browser.test.mjs
```

```bash
# 仓库根目录：架构通 API 定向测试
docker run --rm --pull never --network none --user "$(id -u):$(id -g)" \
  -e GOTOOLCHAIN=local -e GOPROXY=off -e GOCACHE=/go-cache -e GOMODCACHE=/go-mod \
  -v "$PWD/backend:/src:ro" -v "$HOME/.cache/go-build:/go-cache" \
  -v "$HOME/go/pkg/mod:/go-mod:ro" -w /src golang:1.26.11-alpine \
  go test ./internal/api \
  -run 'TestRelayUserRisk(Preview|AssociationEnrichment|HistoryCache|AutoDisable)' -count=1 -v
```

```bash
# 仓库根目录：两个架构反例。临时 fixture 可能被系统清理。
fixture=/tmp/gateway-ops-arch-reviewed-z5TV2Xq9
docker run --rm --pull never --network none --user "$(id -u):$(id -g)" \
  -e GOTOOLCHAIN=local -e GOPROXY=off -e GOCACHE=/go-cache -e GOMODCACHE=/go-mod \
  -v "$PWD/backend:/src:ro" -v "$fixture:/archfixture:ro" \
  -v "$HOME/.cache/go-build:/go-cache" -v "$HOME/go/pkg/mod:/go-mod:ro" \
  -w /src golang:1.26.11-alpine \
  go test -overlay /archfixture/overlay.json ./internal/api \
  -run '^TestArchReviewed' -count=1 -v
```

### 盾甲甲安全定向命令与三组反例

在仓库根目录实际执行，输出过滤只保留测试名称和状态，`pipefail` 保留 Docker/Go 的退出状态：

```bash
set -o pipefail
docker run --rm --pull never --network none --user "$(id -u):$(id -g)" \
  --tmpfs /tmp:rw,exec,nosuid,size=2g \
  -e GOTOOLCHAIN=local -e GOPROXY=off \
  -e GOCACHE=/go-cache -e GOMODCACHE=/go-mod \
  -v "$PWD/backend:/src:ro" \
  -v "$HOME/.cache/go-build:/go-cache" \
  -v "$HOME/go/pkg/mod:/go-mod:ro" \
  -w /src golang:1.26.11-alpine \
  go test ./internal/relay ./internal/api \
  -run '^(TestUserRiskAssociationAuditProvenanceEndToEnd|TestUserRiskAssociationOldCacheDoesNotConfirmNewSnapshot|TestUserRiskAssociationPreviewDoesNotEnumerateUsers|TestUserRiskHistoricalCacheRequiresMatchingIdentityAndTime|TestUserRiskWhitelistMixedBatchOnlyDisablesAndLogsEligibleUser|TestUserRiskWhitelistIsScopedToStation|TestRelayUserRiskAssociation|TestRelayUserRiskHistory|TestRelayUserRiskPreview|TestRelayUserRiskAutoDisable)' \
  -count=1 -v 2>&1 |
python3 -c 'import re,sys; [print(s,end="") for s in sys.stdin if s.startswith(("=== RUN", "--- PASS:", "--- FAIL:", "PASS", "FAIL", "ok\t", "# ")) or s.lstrip().startswith(("--- PASS:", "--- FAIL:")) or re.match(r"^[^ :]+:[0-9]+:[0-9]+:",s)]'
```

独立反例采用同样的离线容器配置，另加 `-i`，经 heredoc 将源码写入容器内临时内存目录，然后分别运行以下实际 Go 命令；三条均退出 0，代表成功复现风险而非产品通过：

```bash
go test -overlay /tmp/overlay.json ./internal/relay \
  -run '^TestIndependentProvenanceAutoDisableFullChain$' -count=1 -v
go test -overlay /tmp/mixed-overlay.json ./internal/relay \
  -run '^TestIndependentVerifiedUserScoresUnverifiedPeer$' -count=1 -v
go test -overlay /tmp/history-overlay.json ./internal/api \
  -run '^TestIndependentHistoryDatabaseErrorsAreExposed$' -count=1 -v
```

第一项覆盖 `missing_action`、`missing_time`、`list_body_without_detail`、`old_cache`；第二项覆盖已核验目标与未核验同组成员；第三项覆盖 `station` 和 `history_count` 内部错误。**限制**：三个 overlay JSON 和替换源码仅存在于已退出并清理的一次性容器 tmpfs，虚拟 `/src` 映射目标也不是仓库文件；以上命令缺少夹具正文，不能直接独立重跑。仓库内定向测试可按前述命令复跑，三组反例需恢复原始含 heredoc 的工具调用或重新编写夹具；本报告不声称这些临时文件仍存在。

## 复验快照指纹（SHA-256）

```text
14aa972f544175822adc6ccc032a6e3ca4701563e3477eaf55f5bc680e79233d  backend/internal/relay/service.go
41b1686758d2293320740b9c2d7bbfbc972e6fa4f0f9440290db02f6917fbc99  backend/internal/relay/user_risk.go
a4393c1ac5d1d22a22c8e074560ffdf2769ea4aa9a0af36239f993f89e8e7be2  backend/internal/relay/user_risk_associations.go
68c51f0cfc3923afad74410e913c403419f6a26e035f7042865d87631a68d665  backend/internal/api/relay_stations.go
7dba5644406a5c98d8e525abb7331d7685fe0d6646a7559f50ced6d1902c39fd  backend/internal/storage/model.go
63901d6a091eeb5436144b7efdfd0c65786ee4c09f51dc1d34f1eb3b19036241  backend/internal/storage/relay_stations.go
ea7e508bad8c2ec364f7be9028619ba5e07f04a084ec5ce16588ba5e2d498708  backend/internal/storage/storage.go
e8be9b9715c75322fa3b944644a39993d0a4f807cf10e078688650ac59806390  backend/migrations/0020_user_auto_disable_association_evidence.sql
0430a6747462df620d14a7412946a48ed3e6819ce2bde0c533f38e29c7955e62  backend/migrations/0021_registration_audit_source_verified.sql
fa071187b89937853376137d0b75fe72f8c176e8c2e5280cdf4e4e68e338c0d4  frontend/components/relay/user-auto-disable-log-dialog.tsx
9fd81c5e9f776b4edb43bfdf674df89bc684d2431c44f4b7a1efb435f2c94ee8  frontend/lib/user-auto-disable-log-groups.ts
c23f10697f2deb1cf09fab94de39faa1a65d27345986c65837bd3b244039bfdc  frontend/lib/user-auto-disable-log-groups.test.ts
377d5679a34cc9f346b68cee34dfc24353123bcaf571f630bd17cc8f7c8e5a85  frontend/tests/user-auto-disable-log-groups-browser.test.mjs
```

## ✅ 行动清单（按优先级排序）

| # | 行动 | 负责角色 | 紧急度 | 预期完成 |
|---|------|---------|--------|---------|
| 1 | 修复自动处置可信性门槛；覆盖所有聚合贡献、四类来源、可信正例与模拟 PUT/历史写入断言 | 终端通；软件开发团队审核 | P0 | 下次独立复验前 |
| 2 | 区分旧空列和损坏/不支持的新快照；补后端、API、真实前端归组跨层反例 | 终端通 | P0 | 下次独立复验前 |
| 3 | 修复历史接口错误脱敏与状态映射，增加注入标记测试 | 终端通 | P1 | 下次独立复验前 |
| 4 | 为预演提供可证明一致性的读取或明确未验证；补同数替换、跨页变化和截断测试 | 终端通、架构通 | P1 | 下次独立复验前 |
| 5 | 首屏及后续重复 ID 去重，同时保留不完整提示并增加浏览器数量断言 | 终端通 | P2 | 发布前 |
| 6 | 另行设计可信用户投影与大审计集有界续扫；在一次性隔离数据库验证迁移/回滚并重新评估权限 | 软件开发团队、架构通 | P1 | 明确设计及授权后 |

---

## ⚠️ 待完善 / 已知局限

- 本报告不声称修复后线上分组数量：没有生产读取，历史基线已过时；没有对真实账号采取任何操作。
- 回滚与数据库兼容性尚未通过真实数据库测试；不得据本报告执行迁移、清理缓存、删除字段或改变生产部署。
- 三组安全反例的 overlay 和夹具仅存在于已退出的一次性容器，不能直接复跑；具体测试名称、Go 命令及恢复限制见上文。架构 overlay 在复验交接时仍存在于临时目录，但可能被系统清理。
- 本轮在现有 `gateway-ops开发团队` 群内组织独立复验；当前角色没有新建任务群权限，未声称新建团队。

---

## 📚 数据来源 & 成员产出索引

- 盾甲甲：本轮群内独立安全复验结果、断网 Go 全量及定向测试、三组内存 overlay；指出风控自动处置和历史错误回显反例。
- 架构通：本轮群内独立架构/前端复验、11 项 API 测试、2 项 Go overlay、9 项分组测试及 9 组 mock 浏览器；反例临时夹具 [arch_review_test.go](</tmp/gateway-ops-arch-reviewed-z5TV2Xq9/arch_review_test.go>)。
- 实现者交接（非独立验收证据）：[repair-user-auto-disable-association-2026-11-18.md](</home/ubuntu/apps/gateway-ops/deliverables/engineering-assurance/repair-user-auto-disable-association-2026-11-18.md>)。
- 前一轮 QA（历史版本）：[code-review-user-auto-disable-association-2026-11-17.md](</home/ubuntu/apps/gateway-ops/deliverables/engineering-assurance/code-review-user-auto-disable-association-2026-11-17.md>)。

---

> 本报告由工程保障团队 AI 协作生成，关键决策请由人类工程负责人复核。
