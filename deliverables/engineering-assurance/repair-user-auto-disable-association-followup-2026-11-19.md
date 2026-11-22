# 自动禁用历史关联：安全修复、自测与独立复验交接

> **更正与历史状态**：本文记录的是后续返修前的旧快照，所列指纹和测试不是最新版本结论。该快照经[2026-11-19 独立复验](</home/ubuntu/apps/gateway-ops/deliverables/engineering-assurance/code-review-user-auto-disable-independent-2026-11-19.md>)判定 **FAIL**：重复键可造成错误合组，普通历史缺少一致性提示，评分提示不准确，迁移文件缺少结尾换行。虽然评分公式没有改变，采集输入和结果可能变化或不完整；独立合成反例中旧、新快照的分数分别为 25 和 0，不能把旧快照当线上状态。手动路径只作静态核查，不能据此声称端到端不受影响。当前工作区自动禁用的全部暂停是尚未经用户产品确认的降级，不代表线上已生效。关于本次返修和最新指纹，请以另行生成的返修交接记录及独立复验为准。

时间：2026-11-19 UTC。工作区：`/home/ubuntu/apps/gateway-ops`。本文为实现者自测记录，**不是独立验收报告，也不是部署批准**。此前[独立验收报告](</home/ubuntu/apps/gateway-ops/deliverables/engineering-assurance/code-review-user-auto-disable-independent-2026-11-18.md>)对旧快照的结论为 FAIL；它不代表下面的新工作区快照已经通过。

## 重要行为变化与边界

- 为防止无法证明历史身份归属时误封，**本工作区代码中的自动禁用当前全部安全暂停**。即使开启配置，`EvaluateUserRisks` 也不能执行自动账号 PUT 或写入成功禁用历史；这不是已经部署的线上状态。风险评分公式及手动账号管理未改。配置界面与历史弹窗均提示配置开启不代表可以执行。
- [身份总闸](</home/ubuntu/apps/gateway-ops/backend/internal/relay/user_risk.go#L684-L694>)目前固定返回 false：审计列表/详情的字段可信和邮箱匹配，不足以证明注册事件主体就是当前账号；邮箱可能换绑或回收，事件与创建时间相近也不构成所有权证明。此降级牺牲自动处置可用性，不是完整身份验证实现。只有经过单独设计和验证的可信绑定才能取代它，不提供配置开关绕过。
- 总闸目前在扫描之后参与判断，并非提前退出。将来若部署，已启用配置的风险调度仍可能读取上游、更新注册审计缓存并产生“风险数据不完整”的调度警告；不能称这条扫描路径零写。已有缓存即使来源全部核验也不证明单页一致性，因此只用于评分，不能作为动作完整性证明；持续刷新缓存可能延长动作门槛不满足的时间。以上均为代码行为推断，没有连接真实环境验证。
- 历史及预演路径的 `writes=0` 仅指**禁用历史和关联缓存**。正常访问审计可能异步写入访问日志；本次未关闭、跳过或绕过访问审计。未执行生产预演、批量回填或账号操作。
- 工作区已有大量已修改及未跟踪内容，下面列出的文件不是本轮独占变更；未使用 reset、clean、整文件还原、提交或推送。

## F1–F5 实现范围

1. **F1 自动动作安全**：除固定关闭的身份总闸外，[风险评估](</home/ubuntu/apps/gateway-ops/backend/internal/relay/user_risk.go#L696-L725>)要求所有能影响同 IP 计分的贡献者来源可核验、完整且聚合计数一致，而非只验证目标。用户列表必须具备保守的单页完整性条件；[注册审计](</home/ubuntu/apps/gateway-ops/backend/internal/relay/service.go#L2775-L2816>)将展示/缓存完整性与动作完整性分开，只有新扫描的单页、元数据和所有来源符合条件才满足后者。**单页条件不证明用户与审计跨资源同一快照，也不证明身份绑定**。
2. **F2 损坏版本化快照**：[解析器](</home/ubuntu/apps/gateway-ops/backend/internal/relay/user_risk_associations.go#L117-L228>)只对空字符串、空对象及 `null` 作狭义 legacy 投影；非空损坏 JSON、错误结构、不支持版本、缺失或不一致的证明、未知来源种类/状态均投影为 `unavailable`，不回退旧理由造边。已确认来源不能把另一来源的非完整状态掩盖为 `complete`。这些是结构约束，**不能鉴别语法与引用均自洽的历史伪造或重新证明已有证据的真实性**；已有 legacy/有效快照按兼容规则展示，并不代表已验证其真实归属。
3. **F3 预演完整性**：[预演](</home/ubuntu/apps/gateway-ops/backend/internal/api/relay_stations.go#L523-L655>)限制加载范围并检查页数、记录和游标等，但当前分开查询不提供一致性快照：即使计数相等，也固定返回 `history_consistency_verified=false`、`history_incomplete=true`、`association_data_complete=false`。输出的分组统计只针对已加载记录，不代表可回填或全局完整；未缓存历史匹配保持 `not_checked`。
4. **F4 错误脱敏**：历史和预演对输入错误/站点不存在分别使用固定 400/404，对内部读取和后续分页故障使用固定脱敏 500；仅对相关的站点与历史查询静默 GORM SQL trace，以免 driver 错误进入 SQL 日志，未改变访问审计。SQL logger fixture 对站点、计数和分页分别注入标记，验证响应及日志均不回显。
5. **F5 异常页重复展示**：[历史弹窗](</home/ubuntu/apps/gateway-ops/frontend/components/relay/user-auto-disable-log-dialog.tsx>)对首屏和跨页重复记录去重，并保留不完整告警；浏览器 fixture 验证展示卡片和计数。

## 尚未交付和接口方案（BLOCKED）

没有实现真实当前用户可信投影、可信历史主体绑定、未缓存历史精确补齐预演、超过 1000 条审计的可恢复续扫，或真实 PostgreSQL 迁移及回滚验证；不能把 mock 测试或目前的 `not_checked` 宣称为完成。

供后续评估的接口方案，仅为设计、尚未实现：

- 以单独的 `IdentitySnapshot` 输入绑定站点、可信来源、生成时刻与版本、覆盖/删除语义、有效期、稳定用户 ID 和必要匹配材料；事件主体、历史记录用户 ID 与当前 ID 必须有可信历史所有权证明，且事件时间不晚于历史触发时间。缺证明为 `identity_unproven/not_checked`；重复 ID/邮箱、删除语义不明、换绑/回收或来源冲突均 fail-closed。邮箱或摘要不进响应和日志。
- 审计输入必须携带可验证不可变快照版本与稳定游标，或等价的固定上界内不可修改/删除、稳定排序筛选及不跳项游标契约；最大 ID、页码、总数相等或两次扫描结果相同都不能替代该证明。身份与审计快照还需明确共同观察时点或已证明的版本关系。
- 分段状态绑定 run、站点、操作者、身份/审计版本、范围、上界、顺序版本、下一游标、已处理事件、重试、阶段和到期时间；按 `(run_id, audit_id)` 幂等并原子推进。预算耗尽标 `partial`；游标停滞、ID 内容冲突、快照变化、取消、过期或失权须停止或标记失效。客户端仅取不含敏感数据的不可猜测句柄。示例预算可用 10 页、200 详情、并发 4、30 秒进行离线试验，不能据此判断线上负载。
- 纯内存只支持进程内恢复；跨重启恢复需单独获批的隔离持久状态、原子性、加密、访问控制及 TTL。不要复用会写业务缓存的现有风险扫描路径来实现零业务写预演。历史跨页需同一只读一致性快照，否则继续标未验证；关闭的事务不能跨请求被假定仍存在。
- 将来离线验收须覆盖超过 1000 条事件的分批、幂等重试/重复/恢复与基准比对，以及缺详情、版本变化、取消、过期、游标停滞、重复身份、邮箱换绑回收、同数替换和逐记录脱敏；同时断言无账号 PUT、成功历史写入和关联缓存写入。真实来源核验、生产只读、真实预演、持久化、迁移、部署和账号操作均需单独取得用户授权。

## 已执行的离线自测

- 后端在仓库根目录使用缓存镜像、`--network none`、源码及依赖只读挂载执行以下命令，退出 0。它验证实际执行的包；条件跳过的真实 PostgreSQL 测试、迁移和回滚不在结论内。

```bash
docker run --rm --pull never --network none --user "$(id -u):$(id -g)" \
  --tmpfs /tmp:rw,exec,nosuid,size=2g \
  -e GOTOOLCHAIN=local -e GOPROXY=off -e GOCACHE=/go-cache -e GOMODCACHE=/go-mod \
  -v "$PWD/backend:/src:ro" -v "$HOME/.cache/go-build:/go-cache" \
  -v "$HOME/go/pkg/mod:/go-mod:ro" -w /src \
  golang:1.26.11-alpine go test ./... -count=1
```

- 另以同一隔离容器定向执行真实 `EvaluateUserRisks` 入口的 15 个场景，覆盖缺动作/时间、列表携带 body 未获取详情、旧缓存、已验证缓存但缺单页证明、可信目标与未验证同组贡献者、异常分页、未匹配来源、注册事件早于账户以及字段完整但无身份所有权证明，均无模拟账号 PUT 或成功历史写入。加入总闸前，时间反例曾复现一次模拟成功历史写入；加入后通过。模拟扫描自身允许操作模拟审计缓存。
- 因当前身份总闸恒 false，入口负例本身不能证明其他门槛有效。另有 `TestTrustedRegistrationContributorsChecksEntireAggregate`、`TestRegistrationAuditActionCompletenessIndependentOfIdentityGate` 独立测试门槛正反例；直接调用 `autoDisableRiskUsers(..., true)` 的白名单正例只证明动作层隔离逻辑，**不证明当前真实入口能执行禁用**。
- 后端跨层共享 fixture 有 12 个版本化/legacy 案例；同数替换、2000/2001、脱敏错误及日志标记、预演零业务写等使用隔离 SQL/HTTP fixture 验证。fixture 的 PostgreSQL 方言不等于真实 PostgreSQL 实例或事务验证。
- 前端在 `frontend` 目录：`node --test lib/user-auto-disable-log-groups.test.ts` 为 10/10；`./node_modules/.bin/tsc --noEmit -p tsconfig.json --tsBuildInfoFile <临时文件>` 和 `pnpm build --outDir <临时目录>/dist` 均退出 0。构建有大于 500 kB 的 Vite chunk 警告。
- Playwright 历史与风险配置测试均运行本地环回 mock Vite、阻断外部请求，分别验证去重/游标/2000–2001/切站/移动端和暂停提示/白名单保存。历史测试与其他任务并行的一次在暂停提示等待上超时；单独重跑退出 0。不能断定超时原因，但须向独立复验披露。历史和配置分别执行 `node tests/user-auto-disable-log-groups-browser.test.mjs`、`node tests/user-risk-whitelist-browser.test.mjs`，使用 [AGENTS.md](</home/ubuntu/apps/gateway-ops/AGENTS.md>) 已记录的 Playwright 模块、浏览器及共享库环境，端口分别为 3058、3059。
- 涉及的 Go 代码/测试已用断网容器 `gofmt -l` 检查无输出；`git diff --check` 退出 0，但后者不覆盖未跟踪文件。未运行前端 lint：当前项目无可用 eslint 配置，不能把类型检查等同 lint。

## 本次交接关键文件 SHA-256

以下仅固定本次相关关键文件，不声称冻结了整个共享工作区；独立复验前后请自行核对这些文件及其依赖、未跟踪内容。如任何指纹变化，先核对新快照再复测，不要把本自测结果沿用为新快照结论。

```text
c907abf5c985075d95e8363795217640676448699608b775edcbd65ebececde7  backend/internal/relay/service.go
73f9ace4bc67d6edce243e1664372d8f7e82da493227ed11f140c13880623a55  backend/internal/relay/user_risk.go
a80bc613dfbf11b8bbd61e6d731f46bfcc4ded96d9790095d6ad879991649c2b  backend/internal/relay/user_risk_associations.go
105d41f1cab883a0abd1d6e5368a2acc204298463251347c65214f36f6c1110e  backend/internal/relay/user_risk_associations_test.go
bdd2662d6f90135eb0cc8831055ec5505c6b7b5c39b8a0f1a0d2b5080021b37a  backend/internal/relay/user_risk_failclosed_integration_test.go
5570bd3bbd060f2b5b5b64a4473f8b3dac202a83d08623f74b8db9ad720df2d2  backend/internal/relay/user_risk_association_source_provenance_test.go
9f5f9ac2251cbcd7c01d546329a8c3e82cf2197995c990bd2990776b2ca23d77  backend/internal/relay/user_risk_association_preview_test.go
8c9d1cd8fe6854ba455fad031d414f91ebc29df028305db89fcf56a149b38c26  backend/internal/relay/user_risk_whitelist_test.go
c57b4223066e1a3d2f96db75c7eb28c7a2df9f619419f3d6d4eb0fbe1616cbff  backend/internal/relay/user_risk_whitelist_integration_test.go
94bf9fef78aadd08396a58488067cf922663b49bf2edaa2beec30e06a139d2c6  backend/internal/api/relay_stations.go
45b2f3d6d3d52e3b4e73b845a6154d3bc3008bdf07144cfc84d02d2e01bb2246  backend/internal/api/relay_user_risk_association_preview_test.go
e50219413426bee46846233f6b6cf5a1bb4718788b84e368d11ff13f8e773ce4  backend/internal/api/relay_user_risk_association_security_test.go
f3902d064ce8f8b7fbc8776bfd0bbe3cb354aab5b4c2cbf4a78299068f1dea0a  backend/internal/api/relay_user_risk_associations_test.go
8834a3c189829d8db14be7917b63773722c5a63d6656ba3c6935ed5f4890506b  backend/internal/api/relay_user_risk_consistency_test.go
5475b080dd67ff771dec5929023dc43e459b6680765ada61df1b8e4421984bbb  backend/internal/api/testdata/user-auto-disable-snapshot-cases.json
4a2d1dcab92842ac2f891c2182530140df85af46a84bbf116255a4b0bf698d44  backend/internal/storage/relay_stations.go
1ef2d4740039eee3911bca41178fe3e95ba9c06251bf3ed22e76cf17e6b43f4e  backend/internal/storage/relay_stations_test.go
7dba5644406a5c98d8e525abb7331d7685fe0d6646a7559f50ced6d1902c39fd  backend/internal/storage/model.go
e8be9b9715c75322fa3b944644a39993d0a4f807cf10e078688650ac59806390  backend/migrations/0020_user_auto_disable_association_evidence.sql
0430a6747462df620d14a7412946a48ed3e6819ce2bde0c533f38e29c7955e62  backend/migrations/0021_registration_audit_source_verified.sql
fe25c01963c69d2df8266f518430d0bdaa6b292f5c16686565496644688108cd  frontend/components/relay/user-auto-disable-log-dialog.tsx
77e04081a52fb8d8973de535b45fffc63d5497385d2d5b3e0385308e6237a732  frontend/components/relay/user-risk-config-dialog.tsx
f43328d66c57cbe22ed8222c7b80fc8e400f28ff68ed4a3031a4a9ec52a54b32  frontend/lib/user-auto-disable-log-groups.ts
580e0d5d8171b1f1100ce6f6db720ceeef4922567756d45da4b51748eab09617  frontend/lib/user-auto-disable-log-groups.test.ts
9ce8729a21532791406945d25f04269c91084bb6e593e5a781799f81892f0790  frontend/tests/user-auto-disable-log-groups-browser.test.mjs
dcd899b5c84debb0f781eb0d46c958c5c207cf5794235967b9ac2db3f4113fd3  frontend/tests/user-risk-whitelist-browser.test.mjs
```

## 请求复审

请软件开发团队先审阅上述安全暂停、兼容性、测试和既有变更边界，再以复核后的最新指纹交工程保障团队独立复验 F1–F5 与新增身份时间反例。独立复验应重建旧报告中已丢失的临时反例，区分“反例被复现”与“修复通过”，并明确真实身份、精确预演、续扫及 PostgreSQL 的 BLOCKED 状态。**复验通过也不自动授予部署或生产访问授权。**
