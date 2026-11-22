# 成功自动禁用历史关联账号组：直接验改记录

日期：2026-11-22（UTC）

结论：本轮修补及可验证范围通过；原始完整目标仍受真实上游证据契约限制。由统筹筹直接检查、修改和运行测试，不构成另一位审阅者的独立 QA，也不是发布批准。

## 受检版本与范围

- 仓库：`/home/ubuntu/apps/gateway-ops`。
- HEAD：`2ecf6a97362e58744d18a95fc3ae423ccf39069f`，本轮未改变。
- 保留开始时所有已修改和未跟踪文件；本轮仅改变 15 个后端、前端及测试文件，具体文件和最终 SHA-256 见下文。另新增本记录。
- 未提交、推送、部署或回填；未接触真实 Gateway、生产数据库或真实账号。正式群目标保持暂停，未重新派工。

## 本轮完成

1. 本地预演将站点配置、总数和有界历史记录读取放入同一个 PostgreSQL `REPEATABLE READ READ ONLY` 事务，避免计数与列表混合时点。单次最多读取 `min(limit * 20, 2000) + 1` 条；额外一条只用于判断截断。返回的一致性范围明确为 `request`，并根据实际覆盖计算 `history_incomplete`。
2. 历史中的损坏、重复键或折叠别名评分明细不会再令整页失败。保留成功记录及保存的分数、阈值、时间，前端提示原明细不可读；独立合法关联证据仍可用，无独立证据时不从损坏明细建边。
3. 新成功动作未读取关联来源，其保存证据改为 `unavailable`，避免把“没有核验”表示成“确定没有关联”。移除未使用的缓存补边辅助路径；本地预演保持脱敏、无关联回填、`expected_group_changes=0`。
4. 保持已有安全边界：历史按保存证据或受支持的合法旧快照归组，不按邮箱模式、相近时间或相同计数猜测。普通历史分页在异常游标、重复记录、数量矛盾或读取上限时明确不完整，并始终披露跨请求一致性未获证明。

## 验证结果

所有下列命令所在任务均退出 0。后端在已有 `golang:1.26.11-alpine` 镜像中运行，`--pull never`、`GOTOOLCHAIN=local`、`GOPROXY=off`；除一次性 PostgreSQL 专项外均为 `--network none`，源码和依赖缓存只读挂载。未安装依赖或访问真实上游。

### 后端全量与专项

在仓库根目录使用的公共容器参数如下，测试参数接在数组之后：

```bash
runner=(docker run --rm --pull never --network none
  --user "$(id -u):$(id -g)"
  -e GOTOOLCHAIN=local -e GOPROXY=off
  -e GOCACHE=/go-cache -e GOMODCACHE=/go-mod
  -v "$PWD/backend:/src:ro"
  -v "$HOME/.cache/go-build:/go-cache"
  -v "$HOME/go/pkg/mod:/go-mod:ro"
  -w /src golang:1.26.11-alpine)

"${runner[@]}" go test -json ./... -count=1
"${runner[@]}" go test ./internal/relay ./internal/api ./internal/storage \
  -run 'Test(UserRisk|UserAssociationEvidence|RelayUserRisk|.*AutoDisable|.*RegistrationAudit)' -count=1
```

- 最终全量：14 个有测试包通过，6 个包无测试；1502 个 PASS 事件、40 个 SKIP 事件，事件数包含子测试，不等于独立测试函数数。
- 40 个 SKIP 中，本轮新增的 PostgreSQL 快照测试已在下述一次性数据库中单独通过；其余 39 个既有数据库或环境依赖 SKIP 未在本轮补跑。
- 旧轮次隔离数据库补测中的 35 PASS / 4 FAIL 未由本轮消除，不能用本轮非数据库全量退出 0 覆盖旧失败。
- 本轮未运行 `-race`，不沿用实现方旧快照的竞态结果。

### PostgreSQL 单快照与迁移专项

```bash
go test ./internal/storage -run '^TestUserAutoDisableHistoryPostgresSnapshot$' -count=1 -v
```

该命令在专属 Go 容器内运行，网络仅共享本轮一次性 `postgres:16-alpine` 容器；数据库为 `--network none`、tmpfs、无宿主端口映射，测试只创建自己的 schema，未使用应用数据库 URL。

实际验证：旧结构先写入合成记录，0020 / 0021 迁移各执行两次；预演 COUNT 后由另一连接删除一条并插入一条，使总数相同。断言事务为 repeatable read / read-only，预演仍得到原始 `[3,2,1]`，后续请求看到 `[4,3]`，同时间戳游标续页得到 `[2]`。旧分数、阈值与评分明细保持不变，新增证据列默认值正确。退出 0；专属容器已按名称和 ID 校验后停止，无本轮容器遗留。这不是生产升级或回滚证明。

### SQL fixture → 实际 API → 前端分组

```bash
# 使用前述公共容器参数，额外设置 -e USER_RISK_BRIDGE_EXPORT=1
go test -v ./internal/api \
  -run '^(TestRelayUserRiskAmbiguousSnapshotActualBridge|TestRelayUserRiskDamagedReasonsKeepHistoryAndIndependentEvidence)$' \
  -count=1
node frontend/tests/user-auto-disable-api-bridge.test.mjs < /tmp/gatewayops-association-verify.tCZPIeoE/go-bridge-fixtures.log
```

10 个 SQL fixture 经实际 Go 历史/预演处理和实际前端归组函数通过，覆盖重复 JSON 键、大小写/Unicode 别名、转义、合法旧快照等。新增真实 API 回归另验证坏明细不丢成功记录、独立证据保留、脱敏及业务写入为 0。SQL fixture 不是生产数据库或真实上游契约。

### 前端

工作目录为 `frontend`，依次执行：

```bash
node --test lib/user-auto-disable-log-groups.test.ts lib/user-risk-whitelist.test.ts
./node_modules/.bin/tsc --noEmit -p tsconfig.json
VITE_BACKEND_URL=http://127.0.0.1:1 pnpm build --outDir /tmp/gatewayops-association-verify.tCZPIeoE/frontend-dist

export PLAYWRIGHT_MODULE_PATH=/tmp/gateway-ops-playwright-shim.mjs
export PLAYWRIGHT_BROWSERS_PATH=/home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0
export LD_LIBRARY_PATH="$PLAYWRIGHT_BROWSERS_PATH/libs/usr/lib/x86_64-linux-gnu"
export VITE_BACKEND_URL=http://127.0.0.1:1
node tests/user-auto-disable-log-groups-browser.test.mjs
node tests/user-risk-whitelist-browser.test.mjs
```

15 个纯函数测试、TypeScript、构建通过；浏览器分组脚本 11 组、白名单脚本 1 组通过，所有 API 使用 mock 并禁止外部请求。包含损坏明细、游标异常、完整/截断分页、重复记录、刷新失败、切站竞态和手机布局。构建保留大 chunk 警告；不影响本次退出码。构建产物写在临时目录，没有替换应用静态资源。

## 明确未交付与限制

- 真实注册审计尚无经过验证的不可复用主体绑定与完整覆盖契约，因此不能新增可信注册关联，不能从未缓存旧历史精确补齐或承诺实际回填。`registration_verification_available=false`；本地保存证据预演通过不代表真实上游精确预演已交付。
- 单次预演的一致快照不等于多次普通历史请求的一致快照；未交付跨请求快照令牌、真实上游审计的跨重启恢复续扫。超过本次有界读取的部分继续明确不完整。
- 当前自动处置只采用重读当前用户后可核验的 `suspicious_email` 动作分，注册/用量并发/零使用观察分不会补足动作阈值。默认邮箱权重 10、默认阈值 80，因此默认配置下不触发；未修改默认阈值。当前用户详情 `deleted_at` 缺失或非空时拒绝，显式 null 才继续。
- 上游没有已验证的条件更新契约，动作 GET 与 PUT 不是原子操作。
- `writes=0` 指历史与预演不改禁用历史、关联缓存或真实账号；不承诺全局正常访问审计零写入。风险扫描等其他路径不在该声明内。
- 本记录不批准上线，不把未验证契约、既有跳过或旧失败标为完成。

## 证据位置与源文件绑定

本轮原始证据在临时目录，系统清理临时目录后可能失效：

- [全量 Go JSON](</tmp/gatewayops-association-verify.tCZPIeoE/go-full.json>)、[摘要](</tmp/gatewayops-association-verify.tCZPIeoE/go-full-summary.txt>)、[前端日志](</tmp/gatewayops-association-verify.tCZPIeoE/frontend.log>)。
- [PostgreSQL 日志](</tmp/gatewayops-association-verify.tCZPIeoE/postgres.log>)、[实际 API fixture 输出](</tmp/gatewayops-association-verify.tCZPIeoE/go-bridge-fixtures.log>)、[桥接日志](</tmp/gatewayops-association-verify.tCZPIeoE/bridge.log>)。
- [开始源码指纹](</tmp/gatewayops-association-verify.tCZPIeoE/source.before.sha256>)、[最终 424 文件源码指纹](</tmp/gatewayops-association-verify.tCZPIeoE/source.final.sha256>)、[本轮改动清单](</tmp/gatewayops-association-verify.tCZPIeoE/changes-this-turn.txt>)、[本轮改动指纹](</tmp/gatewayops-association-verify.tCZPIeoE/changed.final.sha256>)。

最终多次执行 `sha256sum -c --quiet` 校验全源码指纹、`git diff --check`、HEAD 相等和工作区状态比对均通过。源码最终冻结后仅增加本记录；本轮变更文件的 SHA-256 如下（仓库根目录相对路径）：

```text
fae1b1856c0c595264e4427f5d247dc97e4450a88c837679b7b802e24f64f2a9  backend/internal/api/relay_stations.go
bbb5339c337fc2e760df3e518f3675170a4147b89fb05e5e2ee11417e0f4fbc0  backend/internal/api/relay_user_risk_association_preview_test.go
83bc1242d5c2cf9d4ba9fd9998c3b7f78512b9d80a78d7161acdb66654adc2a9  backend/internal/api/relay_user_risk_association_security_test.go
cf9fcb855d92d46bef0b38f309174867af145c8183ace5d551d1ab8510c2246e  backend/internal/api/relay_user_risk_associations_test.go
6790e8668d52049e16b8b75813dfa9428ff43948b7d6aad15051d1aed409c1b1  backend/internal/api/relay_user_risk_consistency_test.go
623c739d136f1784b3d083c452e8dc96b96935b2103b52e811fbad8912109668  backend/internal/api/relay_user_risk_grouping_bridge_test.go
e0850cb2c6d6f759919b4e195b55150035dc26fdd633e9a488b6ecc3ac8e3dce  backend/internal/relay/user_risk.go
eecf658e0f679db9e0a3116d728c4396abc39473c0d75fc5cc26d6e416f8c54b  backend/internal/relay/user_risk_associations.go
facd86534c3c936b40d0cb69eaffd9d9b41e57c8134921e5d0940e3ee2f1bbbc  backend/internal/relay/user_risk_whitelist_integration_test.go
9f0789dbfd98802b6c2875c3fb1d26ab2a99d8138cc9849529afe24ab76aa141  backend/internal/storage/relay_stations.go
be1edd93ba8916bfee18304ab1b6125264d8160a9025a3a83a7e251e096e2955  backend/internal/storage/user_auto_disable_history_postgres_test.go
d311671e47b3d11a0df249e11d93e4e79516f06f869683df61c576e8d666f34b  frontend/components/relay/user-auto-disable-log-dialog.tsx
f8fb2b4d937779171f5a19db06b0f86b0a4a2c1d18404d11a8e5ef3d1d634193  frontend/lib/api-types.ts
831f9200d098b2b693b62a5d9a0873ba17cdf0f34c285404d864d3a1cde6aa12  frontend/tests/user-auto-disable-api-bridge.test.mjs
33b8d65d95943dd7aec4d8fd28c3e0c563e9739722aa1d9ff9dce14b51a325fc  frontend/tests/user-auto-disable-log-groups-browser.test.mjs
```
