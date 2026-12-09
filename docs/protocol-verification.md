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

## LLM Proxy 参考与差异

参考文件：[decisions_bridge.py](https://github.com/zwldarren/llm-proxy/blob/38fe37a41a1240ed77adaaded524be7e247b9020/src/llm_proxy/models/decisions_bridge.py)。

本项目只参考其中 System One 与 Decisions 的字段映射，用 Go 独立实现。与通用桥接器相比：

- v0.1 仅实现 Sub2API 使用的文本 `noul` 类型，不支持 choice/score 或 criteria 扩展。
- 按 `answer.name` 匹配，不依赖上游数组顺序。
- 任何缺失、重复、未知、拒绝或非法概率导致整次失败。
- 不引入网关、数据库、Redis、调度、费用统计或模型重写。

原项目 MIT 版权和许可全文已保留在 [第三方声明](../THIRD_PARTY_NOTICES.md)。

## 构建来源

Go 版本依据：[下载列表](https://go.dev/dl/)、[官方发布记录](https://go.dev/doc/devel/release)、[Docker 官方 Go 镜像版本](https://github.com/docker-library/golang/blob/master/versions.json)。核验日最新为 1.27.5，Go 1.26/1.27 处于支持范围。

GitHub Actions 使用已核验官方仓库版本的完整提交 SHA；相应主版本在 YAML 注释中标注。CI 使用 actions/checkout、actions/setup-go、docker/setup-buildx-action、docker/build-push-action；发布增加 docker/login-action 与 docker/metadata-action。

## 验证边界

自动化测试只使用模拟上游。真实 OpenAI 请求、真实 Sub2API 部署以及生产阈值校准需要部署者完成。CI 的存在不代表任何一次 CI 已经成功，镜像体积和构建结果应以对应提交的实际 Actions 运行记录为准。
