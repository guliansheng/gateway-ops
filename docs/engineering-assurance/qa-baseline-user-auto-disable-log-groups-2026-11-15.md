# 用户自动禁用历史记录关联账号组：工程保障实施前基线与验收清单

**日期**：2026-11-15（UTC）  
**工作流**：工作流 1（综合代码审查的独立验收前置基线；本文件不构成最终通过结论）  
**参与成员**：工程保障团队（本轮独立 QA 基线）

## 1. 范围与安全边界

本轮只建立实施前基线和后续独立验收清单，不修改业务代码，不重置或覆盖工作区既有改动，不提交、不推送、不部署，不调用付费模型，不操作账号禁用/启用状态，不写生产历史。

测试应使用离线 Go fixture、前端纯函数测试和 mock-only 浏览器测试。任何生产复核仅允许禁用日志 GET、上游审计 GET 和只读 SQL；严禁调用可能触发自动风控的 Gateway 用户列表路径。审计请求体只提取必要证据，不打印或保存邮箱、注册 IP、完整请求体、密钥。

## 2. 工作区基线

- 工作目录：`/home/ubuntu/apps/gateway-ops`
- 分支：`main`，跟踪 `origin/main`。
- `git status --short --branch` 退出码：`0`。
- 工作区在本轮开始前已经存在大量修改和未跟踪文件，包含风险关联相关的 `backend/internal/relay/service.go`、`backend/internal/relay/user_risk.go`、`backend/internal/relay/user_risk_associations.go`、对应 API/fixture，以及 `frontend/components/relay/user-auto-disable-log-dialog.tsx`、`frontend/lib/api-types.ts`、`frontend/lib/user-auto-disable-log-groups.ts` 等；同时存在与本问题无关的其他改动。
- 已执行的操作没有 `git reset`、`git clean`、`git checkout`、提交或推送；基线后再次检查未发现测试命令导致的业务文件变化。

## 3. 已执行基线命令与结果

| 检查 | 命令 | 退出码 | 结果 |
|---|---|---:|---|
| 前端纯函数 | `cd frontend && node --test lib/user-auto-disable-log-groups.test.ts` | 0 | 8/8 通过 |
| 前端类型 | `cd frontend && ./node_modules/.bin/tsc --noEmit -p tsconfig.json` | 0 | 无诊断输出 |
| 前端构建 | `cd frontend && pnpm build` | 0 | Vite 6.4.6 构建成功，转换 2543 个模块；仅报告 chunk 大于 500 kB 的优化提示 |
| 后端风险 fixture | `docker run --rm --pull never --network none --user "$(id -u):$(id -g)" -e GOTOOLCHAIN=local -e GOPROXY=off -e GOCACHE=/go-cache -e GOMODCACHE=/go-mod -v "$PWD/backend:/src:ro" -v "$HOME/.cache/go-build:/go-cache" -v "$HOME/go/pkg/mod:/go-mod" -w /src golang:1.26.11-alpine go test ./internal/relay ./internal/api -run 'TestUserRisk|TestRelayUserRisk' -count=1` | 0 | `internal/relay`、`internal/api` 均通过 |
| 后端目标测试数 | 同上测试选择器配合 `-list '^(TestUserRisk|TestRelayUserRisk)'` | 0 | 命中 18 个顶层测试；详细运行中所有顶层测试及表驱动子测试均 PASS |

后端测试使用 `golang:1.26.11-alpine`、`--network none`、backend 只读挂载和本地缓存，不连接真实账号、站点或数据库。

## 4. 浏览器环境基线与阻塞

现有浏览器测试入口已找到：

- mock-only 测试：`frontend/tests/user-auto-disable-log-groups-browser.test.mjs`
- 测试默认端口：`3048`，可用 `USER_AUTO_DISABLE_LOG_TEST_PORT` 覆盖。
- 测试只允许 mock 的历史 GET，代码中明确拒绝外部请求、写操作和非预期 API。
- 可用 Playwright 模块：`/home/ubuntu/.npm/_npx/e41f203b7505f1fb/node_modules/playwright/index.js`，版本 `1.65.0`。
- 由于该模块是 CJS，按 `AGENTS.md` 规则使用了临时 ESM shim `/tmp/gateway-ops-playwright-shim.mjs` 导出 `pw.chromium`；该临时文件不在仓库内。

浏览器基线命令：

```bash
cd frontend
PLAYWRIGHT_MODULE_PATH=/tmp/gateway-ops-playwright-shim.mjs \
  node tests/user-auto-disable-log-groups-browser.test.mjs
```

结果：退出码 `1`，不是业务断言失败，而是当前环境没有匹配的 Chromium。Playwright 报告的精确缺失路径为：

`/home/ubuntu/.cache/ms-playwright/chromium_headless_shell-1254/chrome-headless-shell-linux64/chrome-headless-shell`

`~/.cache/ms-playwright` 不存在，系统 PATH 中也未发现 `chromium`、`chromium-browser`、`google-chrome`、`google-chrome-stable` 或 `chrome`。因此当前不能把浏览器脚本语法/模块加载结果当作页面验收；最终 QA 必须先提供与 Playwright 1.65.0 revision 1254 匹配的浏览器及必要共享库，再重新执行并记录逐行 `PASS:` 输出。首次直接指定 CJS 模块还暴露了 `chromium` 命名导出为 `undefined` 的环境问题，已按项目规范通过 shim 排除该非业务阻塞。

## 5. 实施完成后的独立验收清单

### A. 上游审计证据获取

- [ ] fixture 模拟 `auth.register` 列表每页最多 200 条，列表不含 `request_body`，详情 GET 才含必要邮箱字段；实现不能依赖列表请求体。
- [ ] 跨页读取覆盖服务端分页上限，不能把单页 200 条误认为完整审计集合。
- [ ] 证据通过精确用户/审计记录来源绑定；邮箱/IP 缺失、详情超时、详情错误、用户删除或审计分页不完整时标识资料不完整。
- [ ] 历史页读取不能每次对全部审计记录发起无界 N+1；验证有界分页、定向详情、缓存或批量同步，并检查请求计数上界。
- [ ] 不使用相同账号数、相近时间、邮箱样式、风险分数或其他元数据猜测关联。

### B. 证据与风险评分解耦

- [ ] 新成功自动禁用快照独立保存可信关联证据；即使风险项零得分或未计分，可信关系仍可保存。
- [ ] 旧记录读取兼容旧 JSON/缺失字段，保留原始封禁时间、原始原因和原始分数，不因补齐改写这些历史字段。
- [ ] 前端分组只使用保存/明确补齐的可信证据；缺失证据不得强行合组。
- [ ] 同注册 IP、同 IP 并发、传递关联、同用户重复封禁均可正确合组，且不重复展示历史记录。

### C. 历史补齐 dry-run 与可复查性

- [ ] 提供只读预演入口/路径，逐条报告记录来源、可信证据状态、可补齐/无法确认数量和预期分组变化。
- [ ] 预演不写生产历史、不改变封禁状态；删除用户、缺少审计详情、超时或分页不完整均明确为未确认。
- [ ] 对每条可补齐关系能回溯到最小必要的审计来源标识/状态，不输出敏感邮箱、注册 IP 或完整请求体。

### D. 历史窗口与界面语义

- [ ] 验证固定最近 100 条和最多存储 200 条不会截断一个应完整展示的关联组；采用有界分页或完整分组读取并验证跨 100/200 边界。
- [ ] 新增/读取历史分页不会把手动封禁或其他禁用方式混入“成功自动禁用历史记录”。
- [ ] UI 明确标题/说明为“成功自动禁用历史记录”，关联信息不完整时给出可理解的提示。
- [ ] 测试桌面和手机长邮箱/IPv6 等布局，页面无横向溢出；浏览器错误为空。

### E. 回归命令

实现交付后至少重新运行：

```bash
cd frontend
node --test lib/user-auto-disable-log-groups.test.ts
./node_modules/.bin/tsc --noEmit -p tsconfig.json
pnpm build
PLAYWRIGHT_MODULE_PATH=/tmp/gateway-ops-playwright-shim.mjs \
  node tests/user-auto-disable-log-groups-browser.test.mjs
```

```bash
docker run --rm --pull never --network none --user "$(id -u):$(id -g)" \
  -e GOTOOLCHAIN=local -e GOPROXY=off -e GOCACHE=/go-cache -e GOMODCACHE=/go-mod \
  -v "$PWD/backend:/src:ro" -v "$HOME/.cache/go-build:/go-cache" \
  -v "$HOME/go/pkg/mod:/go-mod" -w /src golang:1.26.11-alpine \
  go test ./internal/relay ./internal/api -run 'TestUserRisk|TestRelayUserRisk' -count=1 -v
```

若实现新增定向测试，应按同一离线容器、mock-only HTTP/SQL fixture 方式运行；不得因验收而连接真实站点或调用付费模型。

## 6. 当前 QA 状态

- 实施前离线基线：**通过**。
- 现有纯函数覆盖：**通过，但不能证明真实列表/详情契约**。
- 浏览器页面实测：**阻塞，等待匹配 Chromium 运行环境**。
- 修复后独立验收：**未开始；不提前给出通过/不通过结论**。

> 本文件是工程保障团队的实施前基线和验收计划，不是最终验收报告。最终报告必须以实现完成后的实际命令、请求计数、fixture 结果和 mock 浏览器 `PASS:` 输出为准。

## 7. 2026-11-16 后续复核：浏览器环境阻塞已解除

以上保留 2026-11-15 的历史基线。2026-11-16 已找到非默认浏览器缓存，并准备独立用户缓存中的 Chromium revision 1254（158.0.8127.18）及 libgbm/libasound 解包库；`ldd` 全部依赖解析成功。现有 mock-only 浏览器脚本已实际执行，退出码 **0**，五组 `PASS:` 全部出现，外部/非预期请求与页面异常断言通过。

复用命令，在前端目录执行：

```bash
PLAYWRIGHT_MODULE_PATH=/tmp/gateway-ops-playwright-shim.mjs \
PLAYWRIGHT_BROWSERS_PATH=/home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0 \
LD_LIBRARY_PATH=/home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0/libs/usr/lib/x86_64-linux-gnu \
node tests/user-auto-disable-log-groups-browser.test.mjs
```

本次没有修改业务代码、测试脚本、项目依赖或生产数据；尚未开始新实现的最终 QA。完整环境发现、准备命令、退出码、输入 SHA-256 和后续行动见 [浏览器环境恢复报告](../../deliverables/engineering-assurance/code-review-user-auto-disable-browser-env-2026-11-16.md)，原始输出见 [五组 PASS 日志](../../deliverables/engineering-assurance/qa-browser-env-user-auto-disable-2026-11-16.log)。
