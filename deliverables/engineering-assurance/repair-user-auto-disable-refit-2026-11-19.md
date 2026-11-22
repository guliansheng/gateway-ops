# 自动禁用历史关联：独立 FAIL 后返修交接

记录时间：2026-11-19 UTC；范围：`/home/ubuntu/apps/gateway-ops` 工作区。本文是**实现者返修、自审与离线自测记录，不是独立验收或部署批准**。此前[独立复验](</home/ubuntu/apps/gateway-ops/deliverables/engineering-assurance/code-review-user-auto-disable-independent-2026-11-19.md>)结论为 **FAIL**；返修后的新快照尚未由工程保障团队独立复验，不得沿用旧结论为新快照 PASS。

## 产品和安全边界

- 当前**工作区代码**为防止无可信历史主体绑定时误封，将用户风控的自动禁用全部安全暂停，即使配置开关打开也不执行自动账号 PUT 或写成功禁用历史；这是重大功能降级，**尚未得到用户产品确认，不代表线上状态**。手动管理仅有静态路径检查，本次没有实际或端到端手动账号操作。评分公式没有改，但输入、关联数、完整性和结果可能变化，应在处置前人工核验。旧独立复验使用合成输入比较 Git HEAD 和旧受检快照得到关联数 2→0、分数 25→0、完整性 true→false；HEAD 不代表线上。
- 本轮未访问真实 Gateway、用户/账号、生产数据库或生产预演；未进行生产迁移、批量回填、部署、提交或推送，未修改 `.env`，未 reset/clean 或覆盖既有改动。访问审计未关闭。历史与预演的 `writes=0` 仅指**禁用历史和关联缓存**，正常访问审计可能异步写日志。风险扫描发生在身份总闸之前，若将来获授权运行仍可能访问上游并更新注册审计缓存，不能宣称自动评估全路径零写。
- 真实可信身份投影/历史主体证明、未缓存历史精确预演、超过 1000 条审计的可恢复续扫、生产回滚验证仍为 **BLOCKED**。未实现离线续扫引擎；上一份[实现者交接](</home/ubuntu/apps/gateway-ops/deliverables/engineering-assurance/repair-user-auto-disable-association-followup-2026-11-19.md>)所列仅是未来接口方案，不是已交付功能。
- 工作区中的安全暂停说明为静态文案，不是动态协商的能力状态。如果未来前后端混合版本单独部署，提示可能与实际后端能力不一致；本次既未部署也未验证混合版本。单页审计完整性条件、事件时间接近或邮箱相同都不能证明跨资源快照或历史身份所有权。

## 本次返修

**F2-A：重复键及字段别名。** [证据解析器](</home/ubuntu/apps/gateway-ops/backend/internal/relay/user_risk_associations.go#L190-L324>)在结构体解码前逐 token 读取 JSON 已解码键，对根对象、`registration`、每个 `sources` 对象检查重复键；已知字段的不规范 Unicode simple-fold 大小写别名一律 fail-closed。未知唯一字段依旧忽略；敏感对象中未知字段重复也视为歧义。单个经过 JSON 转义但解码后为规范字段名的键合法；若与其他字段解码后重复则拒绝。非空异常快照返回 `unavailable`、清空边，不从旧理由或顶层 IP 补边。只有空字符串、空对象或 `null` 保留 legacy；在走 legacy 前，旧理由对象也执行同样去歧义检查。合法版本化快照不依赖旧理由进行分组。反射测试核对受检对象的 JSON tags 与校验字段列表一致。此校验不认证语法和引用自洽但被人为伪造的历史数据，也不重新证明既有 legacy 或完整快照真实身份。

**H1：普通历史一致性。** [历史 API](</home/ubuntu/apps/gateway-ops/backend/internal/api/relay_stations.go#L658-L666>)新增 `history_consistency_verified=false`，[响应类型](</home/ubuntu/apps/gateway-ops/frontend/lib/api-types.ts#L574-L590>)兼容旧服务缺字段，[历史弹窗](</home/ubuntu/apps/gateway-ops/frontend/components/relay/user-auto-disable-log-dialog.tsx#L181-L298>)始终标明 COUNT 和页读取并非已证明的同一快照。UI 分别显示一致性未验证、分页异常、读取上限、请求失败和关联证据不完整；不会把“未证明一致性”说成已观察到缺失。保留正常翻页、记录去重及切站竞态保护。preview 保持 `history_consistency_verified=false`、`history_incomplete=true`、`association_data_complete=false` 和仅加载窗口的统计，不冒充可回填结果。

**U1：准确提示。** [配置对话框](</home/ubuntu/apps/gateway-ops/frontend/components/relay/user-risk-config-dialog.tsx#L252-L253>)与[历史对话框](</home/ubuntu/apps/gateway-ops/frontend/components/relay/user-auto-disable-log-dialog.tsx#L62-L66>)改为说明当前版本安全暂停、评分结果可能变化或资料不完整、处置前人工核验；删除评分和手动管理均不受影响的笼统表述。没有为了维持旧评分恢复基于时间近邻或邮箱的猜测。

**M1：迁移格式。** [0020 迁移](</home/ubuntu/apps/gateway-ops/backend/migrations/0020_user_auto_disable_association_evidence.sql>)只在末尾增加一个 LF。已将去掉该 LF 后的 SHA-256 与旧 43 项基线比对一致，证明其余字节不变；本轮未运行该迁移。

## 本轮改动及快照指纹

与 2026-11-19 独立复验冻结结束时的 43 项基线相比，以下 9 个既有文件内容变化（其中若干文件本来就是未跟踪文件，不等于本轮从零创建）：

- [证据解析](</home/ubuntu/apps/gateway-ops/backend/internal/relay/user_risk_associations.go>)、[历史 API](</home/ubuntu/apps/gateway-ops/backend/internal/api/relay_stations.go>)、[0020 迁移](</home/ubuntu/apps/gateway-ops/backend/migrations/0020_user_auto_disable_association_evidence.sql>)；
- [历史弹窗](</home/ubuntu/apps/gateway-ops/frontend/components/relay/user-auto-disable-log-dialog.tsx>)、[风险配置弹窗](</home/ubuntu/apps/gateway-ops/frontend/components/relay/user-risk-config-dialog.tsx>)、[API 类型](</home/ubuntu/apps/gateway-ops/frontend/lib/api-types.ts>)；
- [历史浏览器测试](</home/ubuntu/apps/gateway-ops/frontend/tests/user-auto-disable-log-groups-browser.test.mjs>)、[配置浏览器测试](</home/ubuntu/apps/gateway-ops/frontend/tests/user-risk-whitelist-browser.test.mjs>)、[上一份交接记录](</home/ubuntu/apps/gateway-ops/deliverables/engineering-assurance/repair-user-auto-disable-association-followup-2026-11-19.md>)首部更正说明。

新建的 3 个测试文件是 [安全解析测试](</home/ubuntu/apps/gateway-ops/backend/internal/relay/user_risk_json_security_test.go>)、[真实 handler 桥接测试](</home/ubuntu/apps/gateway-ops/backend/internal/api/relay_user_risk_grouping_bridge_test.go>) 和 [真实前端分组检查](</home/ubuntu/apps/gateway-ops/frontend/tests/user-auto-disable-api-bridge.test.mjs>)；另新增本文与指纹清单。未新增项目依赖。

[返修关键文件 SHA-256 清单](</home/ubuntu/apps/gateway-ops/deliverables/engineering-assurance/repair-user-auto-disable-refit-2026-11-19.sha256>)包含原 43 项、新增 3 项测试，以及 14 项本次前端测试涉及的配置、样式、工具和 UI 依赖，共 **60 项**；清单自身 SHA-256 为 `56f8437f42e05ff2ff49b3f40e3c4ee35f811b35c4102c949917675ec4d56fe9`。创建后 `sha256sum -c --quiet` 通过。清单不是全工作区快照，不证明未列文件未变化，也不排除检查之间改变后恢复。此文档本身不在其内；独立复验前后须重新核对清单及必要依赖。

## 实现者离线自测结果

- **后端全量**：无网络、源码和模块缓存只读挂载的 `go test -json ./... -count=1` 退出 0，13 个包通过；按 Go JSON 事件计 1,403 个 pass、39 个 skip，包含子测试事件，不等于 1,403 个顶层测试。无 fail 事件。39 个 skip 因未提供一次性 PostgreSQL 测试 URL，名单如下。此次实现者未运行真实 PostgreSQL；旧快照独立 QA 在一次性隔离 PostgreSQL 对迁移、AutoMigrate 和合成备份恢复做过局部验证，不能套到新快照，也不等于生产回滚验证。
- **安全定向**：同一断网容器执行 `go test ./internal/relay ./internal/api ./internal/storage -run 'Test(AssociationSensitiveFieldsMatchJSONStructTags|UserAssociationEvidence|UserRiskAutoDisableRejectsUnverifiedContributorsEndToEnd|TrustedRegistrationContributorsChecksEntireAggregate|RegistrationAuditActionCompletenessIndependentOfIdentityGate|UserRiskWhitelistMixedBatchOnlyDisablesAndLogsEligibleUser|RelayUserRisk|ListUserAutoDisableLogs)' -count=1 -v`，退出 0。包含 15 个真实入口模拟负例均无模拟账号 PUT/成功历史，以及身份总闸之外贡献者和审计动作门槛的独立正反例；直接传 `complete=true` 的白名单动作层正例不代表入口可禁用。
- **跨层桥接**：持久 JSON 作为 mock SQL 读取结果，调用真实历史和预演 handler，再将真实响应传给实际 TypeScript `groupUserAutoDisableLogs`；10 例退出 0，含重复/大小写/Unicode/转义、legacy 歧义及合法正例，检查历史分组与 preview 分组一致、`writes=0` 和保守一致性。SQL fixture 为严格脚本，未预期写操作失败；不是生产数据库或完整访问审计中间件测试。旧 QA 已实际跨层复现完全重复 `status`；其大小写变体仅在解析层实测、转义键当时未实测，本次返修才对相关变体做上述桥接。
- **前端**：`node --test lib/user-auto-disable-log-groups.test.ts` 为 10/10、0 skip；`./node_modules/.bin/tsc --noEmit -p tsconfig.json --tsBuildInfoFile <临时文件>` 退出 0；`pnpm build --outDir <临时目录>/dist` 退出 0、2543 模块。Vite 提示 outDir 在项目外不会自动清空，以及压缩后 chunk 超过 500 kB；构建输出位于 `/tmp/gateway-ops-refit-final-build-MVdUqO/dist`。没有运行不可用的 eslint/lint，不将类型检查冒充 lint。
- **浏览器**：顺序执行历史和风险配置两个 Playwright 脚本，均退出 0，使用本地环回 Vite 及 mock API，拦截外部请求。历史覆盖稳定分页及同数替换、实际模拟插入/删除、单页/空页、异常或重复游标、首页/跨页重复 ID、后续请求失败、2000/2001、切站竞态和移动端；配置覆盖暂停/评分提示、开关及白名单 mock 保存。此前一轮实现者历史浏览器并行一次等待提示超时，单独重跑通过，原因不明；不掩盖该历史。
- **格式**：针对本次 Go 文件的 `gofmt -l` 无输出，`git diff --check` 退出 0。后者不覆盖 untracked；单独检查本次相关未跟踪 Go、SQL、JS 文件 UTF-8、末尾 LF 和行尾空白通过。迁移末尾仅新增 LF。

### 39 个 skip 事件（按 Go JSON 测试事件，含子测试）

```text
internal/storage TestAccessLogsPostgresAcceptance
internal/storage TestDegradationAcceptanceCombinedAndAccountHistory
internal/storage TestGroupSettingsAcceptancePricingMigrationAndSnapshot
internal/storage TestGroupSettingsAcceptancePromptsRetentionAndScopedClear
internal/storage TestNewAccountTestsPostgresClaudeRoundsSnapshotAndMigration
internal/storage TestNewAccountOncePostgresIndependentTypedSwitches/quality_false_cache_false
internal/storage TestNewAccountOncePostgresIndependentTypedSwitches/quality_false_cache_true
internal/storage TestNewAccountOncePostgresIndependentTypedSwitches/quality_true_cache_false
internal/storage TestNewAccountOncePostgresIndependentTypedSwitches/quality_true_cache_true
internal/storage TestNewAccountOncePostgresTypeSelectionsAndSnapshots
internal/storage TestNewAccountOncePostgresTerminalAndInterruptedNeverRepeat
internal/storage TestNewAccountOncePostgresRollbackConcurrencyAndManualSchedule
internal/storage TestNewAccountOncePostgresLegacyScopeAndUnknownTaskType
internal/storage TestNewAccountTestsPostgresIndependentSwitches/quality_false_cache_false
internal/storage TestNewAccountTestsPostgresIndependentSwitches/quality_false_cache_true
internal/storage TestNewAccountTestsPostgresIndependentSwitches/quality_true_cache_false
internal/storage TestNewAccountTestsPostgresIndependentSwitches/quality_true_cache_true
internal/storage TestNewAccountTestsPostgresBaselineAndOnce
internal/storage TestNewAccountTestsPostgresTransactionAndExistingPlan
internal/storage TestNewAccountTestsPostgresClaimsAndSkippedTypes
internal/storage TestNewAccountTestsPostgresInterruptedRunNeverRetries
internal/storage TestNewAccountTestsPostgresStationScope
internal/storage TestChannelConsumptionTotalsAcceptanceRecharges
internal/storage TestChannelConsumptionTotalsAcceptanceRechargeScope
internal/storage TestChannelConsumptionTotalsAcceptanceLateDailyBaseline
internal/storage TestChannelConsumptionTotalsAcceptanceUnreliableDailyBaseline
internal/storage TestChannelConsumptionTotalsAcceptanceTimeBounds
internal/storage TestChannelConsumptionTotalsAcceptanceRetainedZeroBaseline/exact-midnight=false
internal/storage TestChannelConsumptionTotalsAcceptanceRetainedZeroBaseline/exact-midnight=true
internal/storage TestChannelConsumptionTotalsAcceptanceLegacyDailyMigration/sql-migration=false
internal/storage TestChannelConsumptionTotalsAcceptanceLegacyDailyMigration/sql-migration=true
internal/storage TestRatesAcceptanceRecentGroupsRangeAndFirstSeen
internal/storage TestRatesAcceptanceRecentGroupsLimitAndStableOrder
internal/storage TestRatesAcceptanceRecentChangesLimitAndStableOrder
internal/relay TestDynamicMonitorServiceReopenPersistsFreshWindow
internal/relay TestDynamicMonitorAccountAssignmentPersistsAcrossSnapshots
internal/relay TestDynamicMonitorProtectionAndDisabledRulesServiceLifecycle
internal/relay TestPublicPricingImageGroupWithoutGatewayKey
internal/relay TestPublicPricingPartialModelFailureIsVisible
```

## 实际复测入口

以下从仓库根目录运行，依赖本机已缓存的 `golang:1.26.11-alpine` 镜像和只读 Go 模块缓存，不启动服务或数据库。全量测试实际用 `-json` 并用本地 Python 聚合测试事件以得到上述计数：

```bash
docker run --rm --pull never --network none --user "$(id -u):$(id -g)" \
  --tmpfs /tmp:rw,exec,nosuid,size=2g \
  -e GOTOOLCHAIN=local -e GOPROXY=off -e GOCACHE=/go-cache -e GOMODCACHE=/go-mod \
  -v "$PWD/backend:/src:ro" -v "$HOME/.cache/go-build:/go-cache" \
  -v "$HOME/go/pkg/mod:/go-mod:ro" -w /src \
  golang:1.26.11-alpine go test -json ./... -count=1

# 实际跨层桥接：必须保留 pipefail，使 Go 失败不能被 Node 成功掩盖
set -o pipefail
docker run --rm --pull never --network none --user "$(id -u):$(id -g)" \
  --tmpfs /tmp:rw,exec,nosuid,size=2g -e USER_RISK_BRIDGE_EXPORT=1 \
  -e GOTOOLCHAIN=local -e GOPROXY=off -e GOCACHE=/go-cache -e GOMODCACHE=/go-mod \
  -v "$PWD/backend:/src:ro" -v "$HOME/.cache/go-build:/go-cache" \
  -v "$HOME/go/pkg/mod:/go-mod:ro" -w /src golang:1.26.11-alpine \
  go test ./internal/api -run '^TestRelayUserRiskAmbiguousSnapshotActualBridge$' -count=1 -v \
  | node frontend/tests/user-auto-disable-api-bridge.test.mjs
```

浏览器测试在 `frontend` 目录顺序运行（仅本机 fixture，截图变量已取消）：

```bash
export LD_LIBRARY_PATH=/home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0/libs/usr/lib/x86_64-linux-gnu
export PLAYWRIGHT_MODULE_PATH=/tmp/gateway-ops-playwright-shim.mjs
export PLAYWRIGHT_BROWSERS_PATH=/home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0
unset USER_AUTO_DISABLE_LOG_SCREENSHOT_DIR
USER_AUTO_DISABLE_LOG_TEST_PORT=3058 node tests/user-auto-disable-log-groups-browser.test.mjs
USER_RISK_WHITELIST_TEST_PORT=3059 node tests/user-risk-whitelist-browser.test.mjs
```

`/tmp` 模块 shim 与构建目录可能被清理；环境恢复参考 [AGENTS.md](</home/ubuntu/apps/gateway-ops/AGENTS.md>) 的 Playwright 操作记录。复验者应重核目标端口和工具，不连接真实服务。

## 请求后续复审

请软件开发团队审阅本次代码、测试及重大功能降级，确认快照后转工程保障团队独立重验旧 FAIL 反例和新增桥接/分页；审阅或复验不得视为用户接受全面暂停，更不授予生产读取、迁移或部署权限。可信身份、真实精确预演、可恢复续扫和生产回滚继续保持 BLOCKED。
