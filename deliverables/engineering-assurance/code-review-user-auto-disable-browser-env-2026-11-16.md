# 成功自动禁用历史关联分组：浏览器环境恢复与既有脚本实测记录

**日期**：2026-11-16（UTC）  
**工作流**：工作流 1（综合代码审查的独立 QA 环境准备；不是修复后最终验收报告）  
**参与成员**：工程保障团队（执行环境核对、命令运行及结果记录）

---

## 📌 TL;DR（执行摘要）

- 环境结论：Playwright 1.65.0 与匹配的 Chromium revision 1254 已实际启动，原默认缓存缺失阻塞已解除。
- 页面实测：现有 mock-only 浏览器脚本执行退出码 0，输出五组 `PASS:`；不是语法检查。
- 严重度分布：本次环境检查中 🔴严重 0 项 / 🟠高 0 项 / 🟡中 0 项 / 🟢低 0 项；没有进行新业务实现的风险评级。
- 阻塞状态：浏览器环境阻塞 0 项；修复后独立 QA 尚未开始，不能据此认定业务修复完成。

---

## 🎯 核心结论卡片

| 项目 | 内容 |
|------|------|
| 整体评级 | 🟢 通过，仅指运行环境与当前既有脚本基线 |
| 环境阻塞项数量 | 0 |
| 关键后续行动项 | 3 条，见行动清单 |
| 建议下一步 | 软件开发团队完成正式实现及新 fixture 后，再交独立复验 |
| 安全边界 | 仅隔离 mock 页面；未访问生产 API、真实账号或生产数据库 |

---

## 已核对的规范与工作区

重新完整读取了 [AGENTS.md](../../AGENTS.md) 和 [2026-11-15 实施前 QA 基线](../../docs/engineering-assurance/qa-baseline-user-auto-disable-log-groups-2026-11-15.md)，并执行 `pwd`、`git status --short --branch`。工作目录为 `/home/ubuntu/apps/gateway-ops`，分支 `main...origin/main`。大量既有修改和未跟踪文件均保留。

本次没有修改业务源码、现有测试脚本、项目 package/lock 或生产配置，没有 reset、clean、提交、推送、部署、系统包安装、服务重启、生产容器操作或付费模型请求。新内容仅为用户缓存中的浏览器/解包库和 QA 文档、日志。

## 环境发现与恢复

前一日的错误 `Executable doesn't exist` 对应默认浏览器缓存路径缺失；本日进一步定位，在 `/tmp/gatewayops-ms-playwright` 和 `/tmp/gatewayops-security-browsers` 中发现了非默认缓存的 revision 1254。不能把默认路径缺失解释为全主机没有浏览器。

本次还建立了独立用户缓存，避免后续依赖这些临时浏览器目录：

| 项目 | 实际值 |
|------|------|
| Node | v24.21.0 |
| Playwright | 1.65.0 |
| Playwright 模块 | [index.js](/home/ubuntu/.npm/_npx/e41f203b7505f1fb/node_modules/playwright/index.js) |
| ESM shim | [gateway-ops-playwright-shim.mjs](/tmp/gateway-ops-playwright-shim.mjs)，导出 `pw.chromium` |
| 浏览器 revision | chromium-headless-shell 1254 |
| 浏览器版本 | Google Chrome for Testing 158.0.8127.18 |
| 浏览器缓存根目录 | `/home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0` |
| 共享库目录 | `/home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0/libs/usr/lib/x86_64-linux-gnu` |
| libgbm 来源 | 现有缓存包 `libgbm1_26.0.8-1ubuntu0.3_amd64.deb`，仅 `dpkg-deb -x` 解包 |
| libasound 来源 | 现有缓存包 `libasound2t64_1.2.15.3-1ubuntu1.1_amd64.deb`，仅 `dpkg-deb -x` 解包 |
| 测试端口 | 本机回环 3048；测试前空闲、脚本结束后已释放 |

浏览器下载命令，退出码 **0**：

```bash
PLAYWRIGHT_BROWSERS_PATH=/home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0 \
  node /home/ubuntu/.npm/_npx/e41f203b7505f1fb/node_modules/playwright/cli.js \
  install --only-shell chromium
```

实际下载 headless shell 125.9 MiB，并自动下载 FFmpeg revision 1013（2.2 MiB），均进入上述用户缓存。CLI 输出了项目未安装 Playwright 依赖的通用提示；本项目规范要求使用外部 Playwright，因此没有按提示修改项目依赖。

共享库准备命令，退出码 **0**：

```bash
mkdir -p /home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0/libs
dpkg-deb -x /tmp/sub2api-auth-libs/libgbm1_26.0.8-1ubuntu0.3_amd64.deb \
  /home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0/libs
dpkg-deb -x /tmp/sub2api-auth-libs/libasound2t64_1.2.15.3-1ubuntu1.1_amd64.deb \
  /home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0/libs
LD_LIBRARY_PATH=/home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0/libs/usr/lib/x86_64-linux-gnu \
  ldd /home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0/chromium_headless_shell-1254/chrome-headless-shell-linux64/chrome-headless-shell
LD_LIBRARY_PATH=/home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0/libs/usr/lib/x86_64-linux-gnu \
  /home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0/chromium_headless_shell-1254/chrome-headless-shell-linux64/chrome-headless-shell --version
```

`ldd` 全部解析成功，无 `not found`；libgbm 和 libasound 均解析到独立用户缓存。`--version` 输出 `Google Chrome for Testing 158.0.8127.18`。没有使用系统级 `install-deps` 或修改动态库搜索配置。

## mock 浏览器实际执行

执行目录：`/home/ubuntu/apps/gateway-ops/frontend`。脚本为 [user-auto-disable-log-groups-browser.test.mjs](../../frontend/tests/user-auto-disable-log-groups-browser.test.mjs)。

```bash
set -o pipefail
PLAYWRIGHT_MODULE_PATH=/tmp/gateway-ops-playwright-shim.mjs \
PLAYWRIGHT_BROWSERS_PATH=/home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0 \
LD_LIBRARY_PATH=/home/ubuntu/.cache/gateway-ops-qa/playwright-1.65.0/libs/usr/lib/x86_64-linux-gnu \
node tests/user-auto-disable-log-groups-browser.test.mjs 2>&1 | tee \
  /home/ubuntu/apps/gateway-ops/deliverables/engineering-assurance/qa-browser-env-user-auto-disable-2026-11-16.log
```

**退出码：0。** 原始输出保存在 [浏览器运行日志](qa-browser-env-user-auto-disable-2026-11-16.log)，五组检查全部输出 `PASS:`：

| 检查组 | 实测结果 |
|------|------|
| 可信/间接分组、独立账号计数、重复封禁记录、无关记录、原分数展开 | PASS |
| 刷新重新分组、移除旧关联警告、刷新错误保留历史 | PASS |
| 切站清除旧分组、忽略迟到响应 | PASS |
| 空历史清除旧分组 | PASS |
| 375px 手机长文本/IPv6 换行、分数可访问展开、关闭再打开 | PASS |

脚本还实际执行并通过了 `unexpected == []`、`pageErrors == []` 和历史 GET 请求数至少 7 次的断言。只允许本机隔离 Vite 页面和 mock 历史 GET；其他 API/外部请求会被拦截并令测试失败。没有把生产 Gateway 用户列表作为验收入口。

本次没有启用截图变量，没有生成含真实业务信息的截图。未重复执行 Go、TS、类型或构建：前一日的 18 个 Go 顶层测试、8 个 TS 分组测试及类型/构建结果仅保留为历史基线，不记作本日新实现结果。

## 测试输入指纹与清理结果

测试前后以下 SHA-256 完全一致，表示本次浏览器运行时这些输入没有发生变化：

| 输入 | SHA-256 |
|------|------|
| [浏览器脚本](../../frontend/tests/user-auto-disable-log-groups-browser.test.mjs) | `810de1d2dafe9023ba82b8e6ad54099457e83d53edc829bbb0be04be032fb170` |
| [历史对话框](../../frontend/components/relay/user-auto-disable-log-dialog.tsx) | `016b9c143fdc6284e05f9f59797a84ba7dc1d2a41d86dd7dd132fe6d1ee9d27b` |
| [分组辅助函数](../../frontend/lib/user-auto-disable-log-groups.ts) | `d87df8428661cade2f1114e389dd7620d88a9741655f0701bc5713fa48d3c643` |
| [API 调用](../../frontend/lib/api.ts) | `299c0417a9670602a4fdf6b08d483a827b3f90a7435e3e13f4ab07e99c72b00b` |
| [API 类型](../../frontend/lib/api-types.ts) | `03f4a13c83ffc3f42ef3974b5ec433e2113b5c9174067859ccbed2b16a7183ff` |

脚本的 `finally` 已执行浏览器关闭与 Vite 关闭，`ss -ltn '( sport = :3048 )'` 只有表头、无监听项。下载后台任务已回收输出，退出码 0，没有本次仍需等待的后台任务。

---

## ✅ 行动清单（按优先级排序）

| # | 行动 | 负责角色 | 紧急度 | 预期完成 |
|---|------|---------|--------|---------|
| 1 | 完成正式证据采集/缓存、独立快照、历史游标和只读 preview 实现及 fixture 自测，再转交确定版本 | 软件开发团队 | P1 | 最终独立 QA 开始前 |
| 2 | 对交付版本重新执行 Go/TS/类型/构建及更新后的 mock 浏览器脚本，覆盖真实列表/详情、跨页、零得分、缺失证据及请求计数 | 工程保障团队 | P1 | 实现交付后的独立复验 |
| 3 | 汇总独立 QA、脱敏预演影响范围与回滚步骤；生产落地另按授权决策 | 软件开发团队汇总，统筹筹协调 | P1 | 任何生产落地前 |

---

## ⚠️ 待完善 / 已知局限

- 这是环境恢复和旧脚本实际基线。既有浏览器脚本仍按旧 `limit=100` 响应和旧标题测试；本次没有证明新列表/详情契约、历史分页、缓存请求上限或补齐预演满足需求。
- 当前生产分组结果未查询，不能把历史现场统计或 mock 的分组数称为修复后的实际生产结果。
- 最终实现还需由软件开发团队转交，不能给出最终修复 `IS_PASS:YES`。
- shim 在 `/tmp`，Playwright 模块来自外部 npx 缓存；缓存若被清理，重跑前需核对三个环境变量指向的实际路径。浏览器和两个库已放入独立用户缓存。

---

## 📚 数据来源 & 成员产出索引

- 项目规范：[AGENTS.md](../../AGENTS.md)。
- 工程保障团队前一日原始产出：[实施前基线与验收清单](../../docs/engineering-assurance/qa-baseline-user-auto-disable-log-groups-2026-11-15.md)。
- 本次实际运行输入：[mock 浏览器脚本](../../frontend/tests/user-auto-disable-log-groups-browser.test.mjs)。
- 本次五组 PASS 原始输出：[浏览器运行日志](qa-browser-env-user-auto-disable-2026-11-16.log)。
- 复用本记录中的三个环境变量即可运行现有脚本；不需要向项目添加 Playwright 依赖。

> 本报告由工程保障团队 AI 协作生成，关键决策请由人类工程负责人复核。本记录不构成修复完成或生产发布批准。
