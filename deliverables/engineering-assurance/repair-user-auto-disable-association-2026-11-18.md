# 自动禁用历史关联：修复自测与阻塞交接

日期：2026-11-18。本文取代此前被审阅否决的初版记录；基线为 `deliverables/engineering-assurance/code-review-user-auto-disable-association-2026-11-17.md`。**结论：部分修复完成且离线自测通过，但未缓存历史的精确补齐预览仍阻塞，不能声称三项全部完成，也不建议据此生产核验或部署；待最终快照独立复审。**

## 本轮实现及限制

1. 历史前端分页：对 `total`、`has_more`、记录数、跨页/页内时间与 ID 倒序、游标和最后一条记录的一致性逐项验证。日期及 RFC3339Nano 游标、重复/不前进/缺失游标、重复 ID、跳页、后页失败、无效响应、20 页或 2000 条截断均保守提示不完整；正常终页可消除中间页的临时不完整提示。已有历史的触发时间、分数、阈值和原因未被改写。
2. 普通历史 GET 和 preview 均只读取本地历史/配置，不调用上游用户列表或审计，也不通过缓存为未确认的旧记录新建边。独立保存的历史关联快照、兼容旧记录中的显式理由仍按原有规则显示；本轮没有验证这些既有历史内容本身是否真实。
3. **未缓存精确预览 BLOCKED**：目前没有可证明当前账号仍存在、邮箱唯一且具有明确完整性和时效的可信本地账号投影；单凭历史邮箱、HMAC、旧账号 ID、审计 IP 或时间都不能证明。相关记录返回 `not_checked`、状态不完整而非假装已确认或账号不存在；preview 不做上游扫描，也没有实现可续扫超过 1000 条的注册审计方案。恢复此功能需要单独设计可信身份投影、具备明确时效和完整性证明的有界可续扫方案，并另行获得权限；不得从本轮离线授权推导生产调用授权。
4. 注册审计来源：缓存不再把缺失的原始动作和时间填成看似真实的值。新增 `source_verified` 标志，旧数据默认为 false；只有列表/详情原始字段可证明、有效且无冲突时才可在新快照形成确认来源。缺失、冲突、时间异常、来源未知或旧缓存不构成确认注册边。为保持既有风险计算缓存口径，缺失原始时间时仅在内存风险分支使用先前扫描时间作为分钟桶回退，不写成审计时间，也不能提升 `source_verified`；缺失动作也不能构成可信关联。风险评分公式未改，fixture 检查了这些特定回退输入和分数；它不是对全部线上数据及上游变化下风险结果完全不变的证明。
5. 相同注册来源的 `partial`/`unavailable` 与独立确认事实可以并存，不能被确认来源覆盖为整体 `complete`。原有快照不会因预览被持久改写。脱敏 preview 限定已加载窗口，记录审计引用与账号引用的不同类型，分别统计记录数和去重账号数，并将组数差作为配对合并次数；失败路径返回固定错误码和简短信息，不回显内部数据库错误。
6. `writes=0` 仅表示该业务路径不写禁用历史及关联缓存，**不代表整个系统没有写入**：现有访问审计中间件可能异步写访问日志。不得为验收关闭或绕过审计。

## 本轮涉及文件

- 行为：`backend/internal/api/relay_stations.go`、`backend/internal/relay/service.go`、`backend/internal/relay/user_risk.go`、`backend/internal/relay/user_risk_associations.go`、`backend/internal/storage/model.go`、`backend/internal/storage/relay_stations.go`、`frontend/components/relay/user-auto-disable-log-dialog.tsx`。
- 测试：`backend/internal/api/relay_user_risk_associations_test.go`、`backend/internal/api/relay_user_risk_association_preview_test.go`、`backend/internal/api/relay_user_risk_association_security_test.go`、`backend/internal/relay/user_risk_association_preview_test.go`、`backend/internal/relay/user_risk_association_source_provenance_test.go`、`frontend/tests/user-auto-disable-log-groups-browser.test.mjs`。
- 新增迁移文件 `backend/migrations/0021_registration_audit_source_verified.sql`：仅提供默认 false 的增量字段，不回填，**未执行迁移**。应用与数据库 schema 的实际升级、兼容性和回退仍须另行验证和授权。

上述有些文件在本轮开始前已有未提交或未跟踪内容，不能把整文件视作本轮独占改动。`UserAutoDisableLogRegistrationIPs` 是原有遗留辅助方法，仍可能访问上游用户列表；当前历史/preview 未调用它，源码已标记不得用于这两条路径，未来修改需继续防止误接入。

## 最终离线自测

Go 在仓库根目录使用本地镜像、源码只读挂载、关闭网络，实际执行并通过：

```bash
docker run --rm --pull never --network none --user "$(id -u):$(id -g)" \
  -e GOTOOLCHAIN=local -e GOPROXY=off -e GOCACHE=/go-cache -e GOMODCACHE=/go-mod \
  -v "$PWD/backend:/src:ro" -v "$HOME/.cache/go-build:/go-cache" -v "$HOME/go/pkg/mod:/go-mod" \
  -w /src golang:1.26.11-alpine go test ./... -count=1
```

所有实际运行的 Go 包通过；依赖外部数据库的条件测试未据此证明真实数据库集成。相关 fixture 覆盖来源缺动作/时间、来源冲突、旧缓存、扫描→缓存投影→快照、零用户列表调用、不可写 SQL、脱敏错误、partial 保留、按类型区分引用、组与账号/记录直方图等。

在 `frontend` 目录实际执行：

```bash
./node_modules/.bin/tsc --noEmit -p tsconfig.json
node --test lib/user-auto-disable-log-groups.test.ts
pnpm build
LD_LIBRARY_PATH=/home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0/libs/usr/lib/x86_64-linux-gnu \
PLAYWRIGHT_MODULE_PATH=/tmp/gateway-ops-playwright-shim.mjs \
PLAYWRIGHT_BROWSERS_PATH=/home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0 \
node tests/user-auto-disable-log-groups-browser.test.mjs
```

结果：类型检查通过；9 个分组纯函数测试通过；构建通过但 Vite 报现有大于 500 kB 的 chunk 警告；浏览器 9 组 PASS，含正常/异常分页、纳秒及非 UTC 时间戳、重复/跳页/失败、恰好 2000 条完整与 2001 条截断、刷新/切站竞态和移动端。浏览器仅使用 mock 请求，并拒绝外部请求。`git diff --check` 已检查 Git 跟踪内容；未跟踪文件另作检查，不能用该命令代替人工审阅。

离线预览例：2 条无可信当前身份的模拟旧记录保持 **2 组→2 组**，逐条 `not_checked`，业务 `writes=0`，上游请求为 0，响应不含模拟邮箱/IP/密钥。另一个纯模拟聚合 fixture 验证 4 组→2 组时合并数为 2、账号数与记录数分开计算；这不意味着目前可对未缓存记录实际创建候选关联。所有示例均非线上数据。

## 回退与发布边界

本轮未访问真实 Gateway、生产数据库或账号，未执行迁移、生产 preview、部署、提交或推送。原工作区已有大量修改和未跟踪文件，禁止使用 reset、clean、整文件 checkout 或按 HEAD 覆盖作为回退。若需撤回，应先完整备份当前工作区和数据库变更状态，由知情审阅者区分本轮与既有变更，逐块逆向本轮改动并重新测试；不得删除或覆盖已有未跟踪文件。迁移尚未执行，本轮无需数据库回退；若以后已执行，schema 回退或删除列须另行评估备份、其他版本兼容性并取得明确授权，不能直接运行破坏性命令。回退将重新暴露原始 QA 风险，不能据此部署。
