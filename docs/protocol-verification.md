# 协议与接入核验记录

核验日期：2026-12-09。本文记录开发前实际阅读的官方接口与仓库源码；它证明协议设计依据，不等同于使用真实账号完成了端到端联调。

## 核验版本

| 项目 | 版本或提交 |
|---|---|
| Sub2API | `87d122ded648e96a74bcdb1c5ab92fabd29cc1b5`，核验时的 main |
| LLM Proxy | `v0.6.2`，`38fe37a41a1240ed77adaaded524be7e247b9020` |
| OpenAI Decisions | 核验日官方 API reference |
| Go 构建镜像 | 官方 `golang:1.27.5-alpine`，运行兼容基线 Go 1.26 |

用户现有 Sub2API 的实际版本未在本次交付中提供，因此接入说明绑定上述源码版本。更旧或更新版本的行为应以该版本源码与实测为准。

## OpenAI Decisions 协议

[官方 create 文档](https://developers.openai.com/api/reference/resources/decisions/methods/create) 确认：

- 路径是 `POST /v1/decisions`，请求包含 `model`、`input` 和 `questions` 数组。
- 每次 1–400 个问题；谓词问题使用 `name`、`type: predicate`、`instructions`。
- 谓词答案包含 `name`、`type: predicate` 和 `probability`；拒绝答案可使用 `type: refusal`。
- 响应包含真实模型名及输入/输出 Token 统计；输入用量详情可以包含缓存统计。

适配器仅实现 Sub2API 内容审计实际需要的文本谓词子集。任何问题遭拒绝或缺少有效答案，整次调用均失败；不会将“拒绝”解释为“安全”。

与官方完整响应 schema 的一项宽容差异：适配器允许 `usage` 缺失/null，并将统计计数设为 0；一旦提供计数字段，要求其为非负整数。此差异仅涉及统计，所有问题的有效答案仍是成功返回的必要条件。

## Sub2API 请求与响应

[TypeSafe 客户端](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/pkg/typesafe/client.go)：

- `NewSystemOneRequest` 用 `url.JoinPath(baseURL, "/v1/systemone")` 创建地址，并设置 Bearer Key 与 JSON Content-Type。
- 请求模型字段是字符串，审计文本在 `state`，`questions` 是名称到问题对象的映射。
- `Evaluate` 要求响应有非空模型名，并从 `answers[name].noul` 取每个请求问题的 0–1 概率，答案类型为 `noul`。
- 指针概率字段区分合法的 0 与缺失/null。

[TypeSafe 审计实现](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation_typesafe.go)：

- 规则版本为 `content-audit-13-zh-v1`，13 个类别都生成 `noul` 问题及中文字符串指令。
- `typeSafeText` 只收集文本，统计并跳过图片；没有文本时报错。
- `callTypeSafeModeration` 使用配置模型、配置 Key、完整问题集合，并记录响应模型到 engine metadata。

适配器以请求本身为准，未复制或固定上述 13 条规则。它完整保留“收到的 state”；Sub2API 在构造审计输入之前可能执行自身的归一化或长度限制，这部分不由适配器控制。

## 网络及配置

[引擎配置](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation_engines.go)的 `updateEngineProfile` 接受自定义 `model` 与 `base_url`，没有将模型硬编码限定为 `jev-latest`。

[配置验证](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation.go#L1969-L2010)对 Base URL 使用 `url.ParseRequestURI`；该路径不要求公网或 HTTPS。结合调用路径，`http://decisions-adapter:8080` 是可用的配置形式。

[前端 RiskControlView](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/frontend/src/views/admin/RiskControlView.vue#L439-L453)对模型使用普通文本输入、对 Base URL 使用 URL 输入，因此可以填写 `gpt-6-luna` 与 Docker DNS 地址。

[共享直连客户端](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation_fastpath.go#L37-L64)克隆默认 HTTP Transport。克隆保留默认环境代理行为，因此已有全局 HTTP_PROXY/HTTPS_PROXY 的 Sub2API 部署应把适配器服务名加入 NO_PROXY。

## Sub2API 审计失败的行为

[同步与异步处理](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation.go#L1129-L1219)显示：

- `observe` 模式先入异步队列并立即允许当前请求。
- 同步 `checkSync` 在调用出错后记录 `content_moderation.audit_api_failed`，然后返回 `Allowed: true`。
- 是否额外写入错误审计记录受 `RecordNonHits` 影响。
- 只有获得有效概率并命中阈值后，才进入正常的同步拦截判定。

[现有测试](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation_engines_test.go#L107-L133)包含 `TestContentModerationTypeSafeFailureOpenAndKeyIsolation`，明确验证这一失败放行行为。

因此本项目承诺“失败如实返回”，不会宣称整个 Sub2API 链路已成为故障阻断。实现强制故障阻断需要 Sub2API 对应版本提供可配置策略或改变其调用方行为，不能靠伪造风险概率实现。

## API Key 测试及重试

[API Key 测试实现](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation.go#L812-L891)会调用实际审计引擎，而不是只检查字符串格式。没有测试文本或图片时，[测试输入构造](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation.go#L2955-L2987)返回 `hello`。

[重试逻辑](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation.go#L2011-L2054)在 Sub2API 内根据 `RetryCount` 执行。适配器自身不重试，并不消除调用方产生的重试。

## v0.3 上游 Key 可用性切换与持久化

本节记录适配器自身的选择策略，依据为 [配置加载](../internal/config/config.go)、[Key 管理与选择](../internal/keyring/manager.go)、[持久化实现](../internal/keyring/persistence.go)和[上游调用](../internal/upstream/client.go)。这些 Key 仅用于适配器到 OpenAI 的链路；Sub2API 仍然使用一个 `ADAPTER_API_KEY` 调用同一接口。

首次导入接受 `OPENAI_API_KEY` 单 Key，或者 `OPENAI_API_KEYS` JSON 数组，二者不能同时非空。非空数组含 1–128 个不同的 Key；任一上游 Key 与本地 `ADAPTER_API_KEY` 或 `ADMIN_API_KEY` 相同均被拒绝。`DATA_DIR` 非空时可以从空池启动，随后通过管理页面添加；`DATA_DIR` 和 `ADMIN_API_KEY` 都为空的内存模式仍要求配置上游 Key。

环境变量只在状态文件不存在时导入；文件已存在即采用保存列表，包括主动清空后的空列表。配置读取仍会校验非空种子变量的格式，建议在确认导入后将它们留空，不维护第二份列表。关闭 `ADMIN_API_KEY` 不关闭非空 `DATA_DIR` 的持久化，也不会将池切回环境变量。

选择策略是持续使用当前可用 Key。只有当前 Key 不可用时，后续请求才从当前位置按列表顺序循环查找，跳过冷却、认证失败及手动停用项；新增 Key 追加到列表，删除会移出列表。已恢复的早期 Key 不抢占健康的当前 Key，因此没有按请求均摊或平均分流的承诺。在线变更不会取消已经发送的请求，旧请求完成也不会撤销后续的管理变更。

| 上游状态 | 本项目的 Key 状态更新 |
|---|---|
| 401 | 标记 `auth_failed`，直到进程重启或管理员显式重新启用 |
| 403 | 冷却 10 分钟 |
| 429 | 有效未来 `Retry-After` 优先；否则按 `OPENAI_KEY_COOLDOWN_MS` 冷却，默认 60000 毫秒，配置范围 1000–3600000 毫秒 |
| 网络错误、超时、5xx 等其他失败 | 不禁用或冷却 Key |

每个审计请求最多一次上游 HTTP 调用；失败请求直接返回错误，不在同一请求内换 Key 再调用。空池或全池不可用时返回 503 `upstream_keys_unavailable`，有仍可启用的冷却项则按最早恢复时间返回 `Retry-After` 秒数；空池、全部手动停用或全因 401 失效时没有恢复时间。

Key 列表、名称及手动 enabled 状态会持久化，删除后的 Key 不会因重启重新出现。401 故障与 403/429 冷却只在内存中保存，重启会清除；显式启用也清除对应运行时状态。日志与管理接口使用持久化稳定 ID `key_1`、`key_2`，不输出密钥或密钥末尾。

状态文件包含真实上游 Key，目录要求 `0700`、文件及锁为 `0600`，没有应用层密钥加密。CRUD 使用同目录临时文件、同步和原子重命名后更新内存；替换前失败不提交候选状态。重命名后目录同步失败则保留已提交结果并标记 `state_durability_uncertain`，避免内存和文件不一致。累计统计和有限调用元数据每 5 秒批量保存，关闭时最终保存；崩溃可能丢失最后几秒统计。对应行为见 [管理器测试](../internal/keyring/manager_test.go)。

累计总量和 Key 统计不因短期记录裁剪而归零；最近记录最多 500 条且不超过 7 天，小时汇总最多 168 项。元数据只含请求 ID、时间、Key ID、模型、状态、耗时、Token、问题数、请求字节数及固定错误代码，不含文本、规则正文、响应正文、IP 或真实 Key。[响应类型](../internal/keyring/types.go)

[OpenAI 官方限额文档](https://developers.openai.com/api/docs/guides/rate-limits#how-do-these-rate-limits-work)说明限额按组织与项目层级执行。因此，同一组织/项目创建多个 Key 不会按 Key 数倍增其共享额度。[响应头说明](https://developers.openai.com/api/docs/guides/rate-limits#rate-limits-in-headers)将 `Retry-After` 用于临时限流等等待指引；本项目遵循有效未来值，允许其长于默认冷却。对于无有效未来值的 429，本项目采用固定可配置回退冷却；它不通过读取错误正文区分临时限流与额度不足，因此恢复 Key 可用状态不代表真实额度或权限已经恢复。

Sub2API 的参考 TypeSafe 客户端返回状态码但不解析 `Retry-After`；其自身重试使用 `RetryCount` 与实现内的等待间隔。适配器返回该响应头不保证 Sub2API 会按它等待，也不改变前述失败放行语义。内置 API Key 测试只触发一次当前 Key 的实际调用，不能作为整个上游 Key 池均可用的证明。

### Sub2API 对适配器 Key 的冻结

参考版本的 [`markAPIKeyError` 与状态码处理](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation.go#L2731-L2763)会冻结它管理的审计 API Key。[冻结时长常量](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation.go#L81-L83)将 429 的冻结时长设为 1 分钟、一般 HTTP 错误设为 10 秒。

这里 Sub2API 管理的是本地 `ADAPTER_API_KEY`，与适配器管理的多个上游 Key 属于两层状态。适配器把上游 401/403 映射为 502，因此 Sub2API 对该本地 Key 使用一般错误的 10 秒冻结；上游 429 继续返回 429，触发 1 分钟冻结。即使池内仍有可用的其他上游 Key，下一次实际调用也可能要等 Sub2API 冻结期结束。每个审计最多一次上游调用的原则继续有效，本项目不在当前失败请求内重试。

## LLM Proxy 参考与差异

参考文件：[decisions_bridge.py](https://github.com/zwldarren/llm-proxy/blob/38fe37a41a1240ed77adaaded524be7e247b9020/src/llm_proxy/models/decisions_bridge.py)。

本项目只参考其中 System One 与 Decisions 的字段映射，用 Go 独立实现。与通用桥接器相比：

- v0.3 的协议转换范围仍是 Sub2API 使用的文本 `noul` 类型，不支持 choice/score 或 criteria 扩展。
- 按 `answer.name` 匹配，不依赖上游数组顺序。
- 任何缺失、重复、未知、拒绝或非法概率导致整次失败。
- 管理页面和本地 JSON 存储仅管理 Key 与调用元数据，不引入通用网关、数据库、Redis、模型调度、金额计费或模型重写。

原项目 MIT 版权和许可全文已保留在 [第三方声明](../THIRD_PARTY_NOTICES.md)。

## Sub2API 自定义页面与管理认证

### iframe、完整 URL 与主题

[`CustomPageView.vue` 的 URL 模式](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/frontend/src/views/user/CustomPageView.vue#L96-L121)将目标嵌入 iframe，并提供使用同一目标 URL 的外部打开按钮；iframe 没有 `sandbox` 属性。

[`buildEmbeddedUrl`](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/frontend/src/utils/embedded-url.ts#L16-L45)用 `new URL(baseUrl)` 创建地址，自动设置 `token`、`user_id`、`theme`、`lang`、`ui_mode=embedded`、`src_host`、`src_url`。URL 模式的自定义菜单不因 admin/user 可见性而改变这套逻辑；Markdown 模式走另一条渲染路径。builder 没有为相对路径提供 base，视图又[只接受 HTTP(S) 前缀](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/frontend/src/views/user/CustomPageView.vue#L235-L259)，所以菜单必须配置完整 URL。

父页面[监听根元素 class](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/frontend/src/views/user/CustomPageView.vue#L424-L434)，根据 dark class 更新 `theme`，从而改变 iframe URL；该路径没有 `postMessage` 主题通知。适配器只读取 `theme=light|dark`，不依赖父页面 CSS 或脚本。

Sub2API 的 [CSP 中间件](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/server/middleware/security_headers.go#L52-L58)包含 `frame-src 'self'`，[自定义菜单来源收集](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/setting_public.go#L784-L834)还会加入所有菜单 HTTP(S) origin。适配器自身通过 `frame-ancestors 'self'` 和 `SAMEORIGIN` 限制嵌入来源；因此当前推荐同域 Caddy 子路径。

### 菜单可见性与后端认证是两层边界

设置页[支持 `visibility=admin`](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/frontend/src/views/admin/SettingsView.vue#L6834-L6877)，公开设置[过滤管理员菜单](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/handler/dto/settings.go#L610-L619)。但是自定义页[路由本身](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/frontend/src/router/index.ts#L411-L420)为 `requiresAuth:true`、`requiresAdmin:false`，且这些 UI 规则不能保护适配器的直接 URL。

本项目选择独立 `ADMIN_API_KEY`，所有管理 API 都通过 Authorization Bearer 验证；不接受 URL token，不信任 `user_id`，不调用 Sub2API 用户接口。Sub2API 自动添加的参数会在 HTML 返回前通过 303 清理，前端再次删除不需要的 query/hash。凭据成功验证后仅保存在按路径隔离的当前标签页 `sessionStorage`，不可用时回退内存；退出或 401 清除。实现见 [服务端](../internal/server/admin.go) 和 [前端](../internal/server/web/app.js)。

研究过的 Sub2API [`GET /api/v1/auth/me`](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/server/routes/auth.go#L250-L260)有 JWT 中间件，成功响应通过 [当前用户 handler](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/handler/auth_handler.go#L422-L456)返回 `{code:0,data:{id,role,status,...}}`。但它还执行[会话 IP/UA 绑定](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/server/middleware/session_binding.go#L55-L103)：启用时，服务器代浏览器重放 JWT 若导致指纹变化，可能撤销会话家族并返回 401。该功能[默认关闭](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/setting_features.go#L242-L250)，但不能假设用户一定保持默认。当前独立管理密钥方案不重放 Sub2API JWT，也不需要改动该安全设置。

### Caddy 路径与日志

推荐只匹配 `/decision-adaptor/admin` 和 `/decision-adaptor/admin/*`，通过 `uri strip_prefix /decision-adaptor` 转给内部 `/admin/`；不要把整个适配器监听端口代理到公网。相对资源和重定向保留外部前缀。语法依据为 Caddy 官方 [handle](https://caddyserver.com/docs/caddyfile/directives/handle) 和 [uri](https://caddyserver.com/docs/caddyfile/directives/uri)。

因为 Sub2API 的 token 在第一次请求中已经经过反向代理，服务端跳转和前端地址清理不能删除此前的访问日志。示例使用 `log_skip @decision_admin` 跳过该路径访问日志；[官方 log_skip 文档](https://caddyserver.com/docs/caddyfile/directives/log_skip)明确该指令在 2.8.0 前名为 `skip_log`。现有 Caddyfile 应局部合并并验证，保留其他站点与路径配置。

## 构建来源

Go 版本依据：[下载列表](https://go.dev/dl/)、[官方发布记录](https://go.dev/doc/devel/release)、[Docker 官方 Go 镜像版本](https://github.com/docker-library/golang/blob/master/versions.json)。核验日最新为 1.27.5，Go 1.26/1.27 处于支持范围。

GitHub Actions 使用已核验官方仓库版本的完整提交 SHA；相应主版本在 YAML 注释中标注。CI 使用 actions/checkout、actions/setup-go、docker/setup-buildx-action、docker/build-push-action；发布增加 docker/login-action 与 docker/metadata-action。

## 验证边界

自动化测试只使用模拟上游。真实 OpenAI 请求、真实 Sub2API 部署、用户 Caddy 配置及生产阈值校准需要部署者完成；源码协议核验不能替代这些联调。浏览器界面测试和后端模拟测试也不代表真实上游账号可用。CI 的存在不代表任何一次 CI 已经成功，镜像体积和构建结果应以对应提交的实际 Actions 运行记录为准。
