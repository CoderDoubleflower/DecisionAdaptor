# 协议与接入核验记录

审计协议初次核验日期为 2026-12-09。2026-12-10 补充核验 Sub2API 的管理员登录、审计重试与密钥冻结规则。2026-12-11 复核上游 Key 切换、输入错误、会话绑定与用量统计。以下依据为协议、源码和测试，真实账号的响应应以实际部署记录为准。

## 核验版本

| 项目 | 版本或提交 |
|---|---|
| Sub2API 审计协议 | `87d122ded648e96a74bcdb1c5ab92fabd29cc1b5` |
| Sub2API 自定义页面、登录、重试与密钥冻结 | `741c287a78c0d70dbfeaed0c7d2ee7a84f962495`，v0.4.1 核验基线 |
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

适配器将 `usage` 与审计结果分开处理。用量缺失或计数无效时仍可返回完整的有效评分，具体统计规则见下文[拒答与诊断](#拒答与诊断)。

## Sub2API 请求与响应

[TypeSafe 客户端](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/pkg/typesafe/client.go)：

- `NewSystemOneRequest` 用 `url.JoinPath(baseURL, "/v1/systemone")` 创建地址，并设置 Bearer Key 与 JSON Content-Type。
- 请求模型字段是字符串，审计文本在 `state`，`questions` 是名称到问题对象的映射。
- `Evaluate` 要求响应有非空模型名，并从 `answers[name].noul` 取每个请求问题的 0–1 概率，答案类型为 `noul`。
- 指针概率字段区分合法的 0 与缺失/null。

[TypeSafe 审计实现](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation_typesafe.go)：

- 规则版本为 `content-audit-13-zh-v1`，13 个类别都生成 `noul` 问题及中文字符串指令。
- `typeSafeText` 只收集文本，统计并跳过图片；没有文本时报错。
- `callTypeSafeModeration` 使用配置模型、配置 Key、完整问题集合，并记录响应模型到 engine metadata。[审计结果](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/service/content_moderation_typesafe.go#L103-L105)使用评分和引擎元数据，不读取 `result.Usage`。

适配器以请求本身为准，未复制或固定上述 13 条规则。它完整保留“收到的 state”；Sub2API 在构造审计输入之前可能执行自身的归一化或长度限制，这部分不由适配器控制。

## 网络及配置

[引擎配置](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation_engines.go)的 `updateEngineProfile` 接受自定义 `model` 与 `base_url`，没有将模型硬编码限定为 `jev-latest`。

[配置验证](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation.go#L1969-L2010)对 Base URL 使用 `url.ParseRequestURI`；该路径不要求公网或 HTTPS。结合调用路径，`http://decisions-adapter:8080` 是可用的配置形式。

[前端 RiskControlView](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/frontend/src/views/admin/RiskControlView.vue#L439-L453)对模型使用普通文本输入、对 Base URL 使用 URL 输入，因此可以填写 `gpt-6-luna` 与 Docker DNS 地址。

[共享直连客户端](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation_fastpath.go#L37-L64)克隆默认 HTTP Transport。克隆保留默认环境代理行为，因此已有全局 HTTP_PROXY/HTTPS_PROXY 的 Sub2API 部署应把适配器服务名加入 NO_PROXY。

## Sub2API 审计失败的行为

[同步与异步处理](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/service/content_moderation.go#L1124-L1219)显示以下行为。

- `observe` 模式先入异步队列并立即允许当前请求。
- 同步 `checkSync` 在调用出错后记录 `content_moderation.audit_api_failed`，然后返回 `Allowed: true`。
- 是否额外写入错误审计记录受 `RecordNonHits` 影响。
- 只有获得有效概率并命中阈值后，才进入正常的同步拦截判定。

[现有测试](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation_engines_test.go#L107-L133)包含 `TestContentModerationTypeSafeFailureOpenAndKeyIsolation`，明确验证这一失败放行行为。

因此本项目承诺“失败如实返回”，不会宣称整个 Sub2API 链路已成为故障阻断。实现强制故障阻断需要 Sub2API 对应版本提供可配置策略或改变其调用方行为，不能靠伪造风险概率实现。

## API Key 测试及重试

[API Key 测试实现](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation.go#L812-L891)会调用实际审计引擎，而不是只检查字符串格式。没有测试文本或图片时，[测试输入构造](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/backend/internal/service/content_moderation.go#L2955-L2987)返回 `hello`。

[重试逻辑](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/service/content_moderation.go#L2006-L2054)在 Sub2API 内根据 `RetryCount` 执行。每次尝试前重新选择可用 Key。收到 400 后直接停止，不再等待或重试。如果下一次尝试时已无可选 Key，最终错误会变为 `no moderation api key available`。当 Sub2API 只配置一把入口 Key 时，增加 `RetryCount` 无法绕过该 Key 的冻结。适配器在返回 HTTP 状态前可自行切换一次上游 Key。

## v0.4 上游 Key 可用性切换与持久化

本节记录适配器自身的选择策略，依据为 [配置加载](../internal/config/config.go)、[Key 管理与选择](../internal/keyring/manager.go)、[持久化实现](../internal/keyring/persistence.go)和[上游调用](../internal/upstream/client.go)。这些 Key 仅用于适配器到 OpenAI 的链路；Sub2API 仍然使用一个 `ADAPTER_API_KEY` 调用同一接口。

首次导入接受 `OPENAI_API_KEY` 单 Key，或者 `OPENAI_API_KEYS` JSON 数组，二者不能同时非空。非空数组含 1–128 个不同的 Key；任一上游 Key 与本地 `ADAPTER_API_KEY` 相同均被拒绝。`DATA_DIR` 非空时可以从空池启动，随后通过管理页面添加；未启用管理且 `DATA_DIR` 为空的内存模式仍要求配置上游 Key。

环境变量只在状态文件不存在时导入；文件已存在即采用保存列表，包括主动清空后的空列表。配置读取仍会校验非空种子变量的格式，建议在确认导入后将它们留空，不维护第二份列表。将 `SUB2API_BASE_URL` 留空关闭管理，不会关闭非空 `DATA_DIR` 的持久化，也不会将池切回环境变量。

适配器持续使用当前可用 Key。需要切换时，从当前位置按列表顺序循环查找，跳过冷却、认证失败及手动停用项。新增 Key 追加到列表，已恢复的早期 Key 不抢占健康的当前 Key。在线变更不会取消已发出的请求，旧请求完成也不会撤销后续的管理变更。

| 上游状态 | 本项目的 Key 状态更新 |
|---|---|
| 401 | 标记 `auth_failed`，直到进程重启或管理员显式重新启用 |
| 403 | 冷却 10 分钟 |
| 429 | 有效未来 `Retry-After` 优先；否则按 `OPENAI_KEY_COOLDOWN_MS` 冷却，默认 60000 毫秒，配置范围 1000–3600000 毫秒 |
| 网络错误、超时、5xx 等其他失败 | 不禁用或冷却 Key |

每次上游返回 401、403 或 429，适配器都按上表更新对应 Key 的状态。仅当首次调用收到这三种状态之一、请求仍有效且另有可用 Key 时，适配器才切换 Key 并用同一请求体立即再试一次。两次尝试共用调用方的截止时间和 `TIMEOUT_MS`，每次审计最多调用上游两次。网络错误、超时、5xx、输入错误、拒答和响应解析失败均不触发切换。详见[多 Key 测试](../internal/upstream/multikey_test.go)。

| 调用情况 | 适配器对 Sub2API 的响应 |
|---|---|
| 首次选取时无可用 Key | 503 `upstream_keys_unavailable`，不调用上游。若存在已启用且正在冷却的 Key，按最早恢复时间返回 `Retry-After` 秒数 |
| 切换后获得完整评分 | 200，返回第二次评分，不传递首次的 `Retry-After` |
| 最后一次返回 401、403 或 429，池内仍有可用 Key | 400 `upstream_failover_exhausted`，结束本次审计，不再尝试第三把 Key，后续请求可继续选取 |
| 最后一次返回 429，已无可用 Key | 429 `upstream_rate_limited`。池内有多把 Key 时，按全池最早恢复时间返回 `Retry-After`，即使本次只调用了一次上游。单 Key 时保留通过校验的上游 `Retry-After` |
| 最后一次返回 401 或 403，已无可用 Key | 502 `upstream_authentication_failed` |

切换后遇到其他错误时，按最后一次调用的实际错误处理。空池、全部手动停用或全因 401 失效时没有可预估的恢复时间。

Key 列表、名称及手动 enabled 状态会持久化，删除后的 Key 不会因重启重新出现。401 故障与 403/429 冷却只在内存中保存，重启会清除；显式启用也清除对应运行时状态。日志与管理接口使用持久化稳定 ID `key_1`、`key_2`，不输出密钥或密钥末尾。

状态文件包含真实上游 Key，目录要求 `0700`、文件及锁为 `0600`，没有应用层密钥加密。CRUD 使用同目录临时文件、同步和原子重命名后更新内存；替换前失败不提交候选状态。重命名后目录同步失败则保留已提交结果并标记 `state_durability_uncertain`，避免内存和文件不一致。累计统计和有限调用元数据每 5 秒批量保存，关闭时最终保存；崩溃可能丢失最后几秒统计。对应行为见 [管理器测试](../internal/keyring/manager_test.go)。

[调用统计](../internal/keyring/stats.go)按已通过入口鉴权的审计请求累计。总量、小时汇总和最近记录每次审计只计一次，Key 统计按各自尝试分别计数。例如 `key_1` 返回 429，切换到 `key_2` 成功，则总计一次成功，`key_1` 计一次失败，`key_2` 计一次成功。最近记录关联最终 Key，[审计日志](../internal/server/server.go)的 `failover_from` 另记首次尝试的 Key ID、上游状态码和耗时。该字段不写入状态文件，存储格式不变。

累计总量和 Key 统计不因短期记录裁剪而归零。最近记录最多 500 条且不超过 7 天，小时汇总最多 168 项。调用记录包含请求 ID、时间、Key ID、模型、状态、耗时、Token、问题数、请求字节数、错误代码及受限诊断元数据，不含审核文本、规则正文、拒答理由、IP 或真实 Key。[响应类型](../internal/keyring/types.go)

[OpenAI 官方限额文档](https://developers.openai.com/api/docs/guides/rate-limits#how-do-these-rate-limits-work)说明限额按组织与项目层级执行。因此，同一组织/项目创建多个 Key 不会按 Key 数倍增其共享额度。[响应头说明](https://developers.openai.com/api/docs/guides/rate-limits#rate-limits-in-headers)将 `Retry-After` 用于临时限流等等待指引；本项目遵循有效未来值，允许其长于默认冷却。对于无有效未来值的 429，本项目采用固定可配置回退冷却；它不通过读取错误正文区分临时限流与额度不足，因此恢复 Key 可用状态不代表真实额度或权限已经恢复。

Sub2API 的参考 TypeSafe 客户端返回状态码，但不解析 `Retry-After`。其自身重试使用 `RetryCount` 与实现内的等待间隔。适配器返回该响应头不保证 Sub2API 会按它等待，也不改变前述失败放行语义。内置 API Key 测试也可能触发适配器切换。测试成功只说明本次审计拿到了有效评分，无法证明池中每把 Key 都可用。

### Sub2API 对适配器 Key 的冻结

Sub2API [TypeSafe 客户端](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/pkg/typesafe/client.go#L160-L172)读取 HTTP 状态，丢弃错误正文。[审计服务](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/service/content_moderation_typesafe.go#L89-L102)把状态码传给密钥管理逻辑。该层管理本地 `ADAPTER_API_KEY`，与适配器上游 Key 池独立。

- [错误处理](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/service/content_moderation.go#L2731-L2763)和[时长常量](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/service/content_moderation.go#L81-L83)规定，400 不新增冻结，502 等一般 HTTP 错误触发 10 秒冻结，429 触发 1 分钟冻结。适配器会先处理可切换的单 Key 故障，Sub2API 只看到最终状态。
- [选 Key](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/service/content_moderation.go#L2632-L2676)时会跳过冻结项。同一引擎同一 Key 上已发出的调用稍后成功时，[成功处理](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/service/content_moderation.go#L2713-L2729)会清零失败次数并解除冻结。
- [Sub2API 的 400 回归测试](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/service/content_moderation_test.go#L1333-L1357)验证 400 不会冻结密钥。

[上游调用](../internal/upstream/client.go)将上游 400、413、422 统一映射为 400 `upstream_invalid_request`，明确拒答沿用 v0.4.1 的 400 `upstream_refusal`。上游原始状态码保留在 `upstream_status_code` 中，不转发错误正文。[审计入口](../internal/server/server.go)对超过 `MAX_REQUEST_BYTES` 的请求直接返回 400 `request_too_large`，不调用上游。[管理接口](../internal/server/admin.go)的请求体超限仍返回 413。

上述 400 会让 Sub2API 结束本次审计，不新增入口 Key 冻结。[调用失败](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/service/content_moderation.go#L1191-L1216)仍返回放行，不构成命中或审核通过。

### 拒答与诊断

[响应解析器](../internal/bridge/response.go)只为完整的有效评分返回成功。顶层或题级 `refusal` 为非空白字符串或布尔值 `true` 时表示拒答。顶层明确拒答时，`answers` 可以缺失、为 `null` 或空数组。非空数组仍须逐题校验，缺题、重名或非法概率等协议错误优先于拒答。

题级 `type: "refusal"` 可附带对象形式的 `refusal` 详情。[诊断解析](../internal/bridge/diagnostics.go)只记录字段类型，不保留对象内容。顶层和 `predicate` 的对象形式仍属协议错误。对合法 `predicate`，`refusal` 为 `null`、空白字符串或 `false` 不视为拒答，仍校验名称和概率。

分类名在诊断中只允许 13 个标准值，其余问题记为 `custom`。顶层明确拒答记为 `response`，不计入题目级 `refusal_count`。诊断最多保留 16 项，不保存拒答文本。详见[日志字段和回滚要求](../README.md#六日志数据和可靠性)。

[用量统计](../internal/bridge/response.go)通过 `usage_status` 区分以下情况。

- `missing` 表示没有可记录的输入、输出或缓存计数。`usage` 或计数为 `null` 与缺失等价，对应计数记 0。
- `reported` 表示至少有一项可记录的计数，显式的 0 也算上报。例如 `cache_write_tokens` 或 `total_tokens` 为 `null` 时，其他合法计数仍保留。
- `invalid` 表示用量结构错误，或计数为负数、非整数、超出 `int64` 范围等。此时整组计数归零，仍保留有效评分或原本的拒答结果。响应整体仍须通过 JSON 语法、重复字段等检查。

## LLM Proxy 参考与差异

参考文件：[decisions_bridge.py](https://github.com/zwldarren/llm-proxy/blob/38fe37a41a1240ed77adaaded524be7e247b9020/src/llm_proxy/models/decisions_bridge.py)。

本项目只参考其中 System One 与 Decisions 的字段映射，用 Go 独立实现。与通用桥接器相比：

- v0.4 的协议转换范围仍是 Sub2API 使用的文本 `noul` 类型，不支持 choice/score 或 criteria 扩展。
- 按 `answer.name` 匹配，不依赖上游数组顺序。
- 任何缺失、重复、未知、拒绝或非法概率导致整次失败。
- 管理页面和本地 JSON 存储仅管理 Key 与调用元数据，不引入通用网关、数据库、Redis、模型调度、金额计费或模型重写。

原项目 MIT 版权和许可全文已保留在 [第三方声明](../THIRD_PARTY_NOTICES.md)。

## Sub2API 自定义页面与管理认证

本节固定于 Sub2API `741c287a78c0d70dbfeaed0c7d2ee7a84f962495`，以及本项目的 [认证实现](../internal/server/auth.go)、[管理路由](../internal/server/admin.go)、[配置验证](../internal/config/sub2api.go)和[管理页面](../internal/server/web/app.js)。

### iframe、完整 URL 与令牌续接

[`CustomPageView.vue` 的 URL 模式](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/frontend/src/views/user/CustomPageView.vue#L96-L121)通过 iframe 嵌入目标，并提供使用同一 URL 的外部打开按钮；iframe 没有 `sandbox` 属性。

[`buildEmbeddedUrl`](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/frontend/src/utils/embedded-url.ts#L16-L45)使用 `new URL(baseUrl)`，自动附带当前 `token`、`user_id`、`theme`、`lang`、`ui_mode=embedded`、`src_host`、`src_url`。URL 模式的管理员/用户菜单使用相同方法；Markdown 模式另行渲染。builder 没有为相对路径提供 base，视图又[只接受 HTTP(S) URL](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/frontend/src/views/user/CustomPageView.vue#L235-L259)，所以菜单应配置完整 HTTPS 地址。

同一段 computed `embeddedUrl` 依赖 `authStore.token`。Sub2API [performTokenRefresh](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/frontend/src/stores/auth.ts#L210-L223)续期后更新 access token，使 iframe src 更新并重新载入。适配器因此只接收当前 access token，不获取 refresh token、不读父窗口 localStorage，也不代替 Sub2API 续期。[主题监听](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/frontend/src/views/user/CustomPageView.vue#L424-L434)同样通过更新 URL 的 theme 参数工作，不是 postMessage 主题桥。

Sub2API [CSP 中间件](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/server/middleware/security_headers.go#L52-L58)允许 `frame-src 'self'`，[菜单 origin 收集](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/service/setting_public.go#L784-L834)还加入菜单 HTTP(S) 来源。适配器的 `frame-ancestors 'self'` 和 `SAMEORIGIN` 要求同源嵌入，因此部署采用现有 Caddy 的同域子路径。

### 在线管理员鉴权

设置页[支持管理员可见性](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/frontend/src/views/admin/SettingsView.vue#L6834-L6877)，公开设置[过滤 admin 菜单](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/handler/dto/settings.go#L610-L619)。但[自定义页路由](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/frontend/src/router/index.ts#L411-L420)仅要求登录，且菜单隐藏不能保护适配器 API，所以后端仍须验证当前管理员身份。

v0.4 移除独立 `ADMIN_API_KEY`。前端从唯一、格式有效的 query token 捕获一次凭据，立即清理除合法主题外的 query/hash；token 仅保留在内存，后续 API 使用 Authorization Bearer。缺失、重复或非法 token 不进入管理页；不会把 query `user_id`、`role` 或 source URL 当作可信身份。管理 API 自身只接受 Bearer，不接受 query token。

通过本地预检后，后端对每次管理请求都访问固定 `SUB2API_BASE_URL` 下的 `GET /api/v1/auth/me`，没有授权缓存，拒绝重定向、限时读取并绕过环境出站代理。该端点[接入 JWT 中间件](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/server/routes/auth.go#L250-L259)，中间件[验证令牌、当前用户 active 状态、TokenVersion 和会话绑定](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/server/middleware/jwt_auth.go#L60-L98)。

成功体由 [GetCurrentUser](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/handler/auth_handler.go#L422-L456)、[User DTO](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/handler/dto/types.go#L12-L25)和[标准响应包装](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/pkg/response/response.go#L15-L39)组成：`{code:0,data:{id,role,status,...}}`，没有 `data.user` 层。普通用户的 `/auth/me` 也可能成功，因此适配器还必须要求 `id>0`、`role=admin`、`status=active`。只有后端完成全部检查后，前端才显示管理数据。

[用户资料](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/handler/user_handler.go#L541-L565)可能包含内联头像 `avatar_url`。适配器将 `/api/v1/auth/me` 成功响应体上限从 64 KiB 调整到 256 KiB。无论是否声明 `Content-Length`，超过上限均返回 503 `sub2api_auth_unavailable`。

401 `invalid_sub2api_token` / `sub2api_context_mismatch` 和 403 `sub2api_admin_required` 会清除当前页面 token 和数据；503 `sub2api_auth_unavailable` 显示验证故障并允许重试内存 token。清理 URL 后独立刷新不会恢复登录，应从 Sub2API 父页面重新打开。适配器不另建密码或会话体系；实时验证遵从 Sub2API `/auth/me` 的实际有效性判断，并不把“撤销 refresh token”推断成所有已签发 access token 立即失效。

### 会话绑定与代理契约

Sub2API 的[绑定指纹](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/service/session_binding.go#L15-L33)由规范化的 IP、换行和 User-Agent 计算。启用绑定且 JWT 有 bnd 时，[指纹不匹配](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/server/middleware/session_binding.go#L55-L103)会撤销该会话家族的 refresh token、记录安全事件并返回 401。功能[默认关闭](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/service/setting_features.go#L242-L250)，但不能假定用户保持默认。

本地 `bnd` 预检与 Sub2API 的 [SessionBindingContext](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/server/middleware/session_binding.go#L18-L30) 和[文本归一化](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/server/middleware/request_metadata.go#L10-L25)保持一致。先去除 User-Agent 中的无效 UTF-8 和首尾空白，再按完整 UTF-8 字符边界截断到最多 512 字节。计算指纹前再次去除首尾空白。截断仅用于本地比较，转发给 `/api/v1/auth/me` 时仍保留浏览器的原始 User-Agent。

适配器只对 `SUB2API_TRUSTED_PROXIES` 内的直接来源采信客户端 IP 头，按 CF-Connecting-IP、X-Real-IP、X-Forwarded-For 的兼容规则选择有效地址，并向身份端点转发统一的规范化地址。默认可信范围为 loopback、RFC1918、IPv6 ULA，可以收窄。`none` 表示不采信转发头。bnd 预检只能拒绝明显的上下文不匹配，不能据此授权。即使匹配也必须在线验证签名及管理员身份。

Sub2API 的 [IP 解析](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/backend/internal/pkg/ip/ip.go#L88-L172)先支持自定义 IP 头，默认标准头为 CF→Real→XFF，优先有效公网地址、保留私网回退。`security.trust_forwarded_ip_for_api_key_acl` 兼容设置开启时采用转发头；关闭时使用 Gin 的 `server.trusted_proxies` 链。

因此：

- 同域 Caddy 到适配器的路径应保留与 Sub2API 登录时一致的真实客户端 IP 和 UA。存在 CDN 时不能用边缘节点 IP 覆盖真实地址；应维护已有可信代理配置。
- **若 Sub2API 关闭转发兼容模式且启用会话绑定，必须把适配器访问 Sub2API 的实际来源 IP/CIDR 加入 Sub2API 的 `server.trusted_proxies`，同时保留原 Caddy 等代理。**
- 采用自定义 IP 头的部署，应在 Caddy 管理路径把可信解析后的真实地址映射为标准头。具体代理链未知时，不能保证任意部署的绑定解析完全一致。
- 上下文失败应核对代理信任与转发，不建议关闭会话绑定。预检只减少明显不匹配的重放，不能代替端到端配置验证。

### Caddy 路径与日志

只匹配 `/decision-adaptor/admin` 和 `/decision-adaptor/admin/*`，通过 `uri strip_prefix /decision-adaptor` 转给内部 `/admin/`；相对资源与跳转保留外部前缀，不公开 `/v1/systemone`。语法依据为 Caddy 官方 [handle](https://caddyserver.com/docs/caddyfile/directives/handle)、[uri](https://caddyserver.com/docs/caddyfile/directives/uri)与[请求头默认行为](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy#defaults)。

初次 query token 已经过反向代理，因此 JS 地址清理不能删除此前日志。示例使用 `log_skip @decision_admin`，该指令在 2.8.0 前[名为 skip_log](https://caddyserver.com/docs/caddyfile/directives/log_skip)。现有 Caddyfile 应局部合并并验证，保留其他配置；前置 CDN/代理也应避免记录该路径的原始查询参数。

## 构建来源

Go 版本依据：[下载列表](https://go.dev/dl/)、[官方发布记录](https://go.dev/doc/devel/release)、[Docker 官方 Go 镜像版本](https://github.com/docker-library/golang/blob/master/versions.json)。核验日最新为 1.27.5，Go 1.26/1.27 处于支持范围。

GitHub Actions 使用已核验官方仓库版本的完整提交 SHA；相应主版本在 YAML 注释中标注。CI 使用 actions/checkout、actions/setup-go、docker/setup-buildx-action、docker/build-push-action；发布增加 docker/login-action 与 docker/metadata-action。

## 验证边界

自动化测试只使用模拟上游。真实 OpenAI 请求、真实 Sub2API 部署、用户 Caddy 配置及生产阈值校准需要部署者完成；源码协议核验不能替代这些联调。浏览器界面测试和后端模拟测试也不代表真实上游账号可用。CI 的存在不代表任何一次 CI 已经成功，镜像体积和构建结果应以对应提交的实际 Actions 运行记录为准。
