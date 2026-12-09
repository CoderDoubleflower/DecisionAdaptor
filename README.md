# DecisionAdaptor

将 Sub2API 的 **TypeSafe System One 内容审计请求**转换为 **OpenAI Decisions API** 请求的轻量服务。使用 Go 标准库，无第三方 Go 模块、数据库、Redis 或 Web 管理界面。

`Sub2API → POST /v1/systemone → DecisionAdaptor → POST /v1/decisions → OpenAI`

适配器只处理审计请求。审计类别、规则、阈值、放行或拦截、记录和处罚仍由 Sub2API 管理。它完整保留收到的文本和规则，不在内部硬编码 Sub2API 的 13 个类别，也不添加第二套风险阈值。

## 当前状态和兼容范围

本版本实现文本 `noul → predicate → noul` 转换，默认模型为 `gpt-6-luna`。协议核验基于 2026-12-09 的 OpenAI 官方文档、Sub2API 提交 `87d122d` 和 LLM Proxy `v0.6.2`；详细链接及核验结论见 [协议核验记录](docs/protocol-verification.md)。

- v0.2 支持多个 OpenAI Key，按可用性切换：当前 Key 可用就持续使用，仅其不可用时为后续请求寻找下一个可用 Key。
- 支持 `linux/amd64`、`linux/arm64` 的 Docker 构建和发布工作流。
- 运行镜像采用 `scratch`、静态二进制及 CA 证书，以非 root 用户运行。
- 默认只加入现有 Sub2API 的 Docker 网络，不映射宿主机端口。
- 默认部署使用固定版本的 GHCR 镜像；服务器只需 `docker-compose.yml` 和 `.env` 两个文件，无需源码或 Go 编译器。镜像和下载文件对应同一个 Release。
- 自动化测试使用模拟上游，不需要真实 OpenAI API Key。真实 OpenAI 账号权限、额度、网络和生产误判率仍需部署后联调。

**故障语义：**适配器会将上游失败、拒绝和无效结果作为错误返回，不会伪造低风险结果。核验版本的 Sub2API 在内容审计 API 失败后会放行当前请求，包含同步 `pre_block` 模式。因此，适配器返回错误并不构成“审计故障时阻断”的保证。[源码与测试依据](docs/protocol-verification.md#sub2api-审计失败的行为)

## 一、使用镜像部署

### 1. 准备

需要 Linux Docker 主机及 Docker Compose v2；已有支持 TypeSafe 内容审计的 Sub2API。适配器不需要 GPU、Caddy、Nginx 或对 Sub2API 主程序的修改。

首次部署时，在服务器上准备一个目录，下载 `v0.2.0` 的两个配置文件：

```bash
mkdir -p decisions-adapter
cd decisions-adapter
curl --fail --location --output docker-compose.yml \
  https://github.com/CoderDoubleflower/DecisionAdaptor/releases/download/v0.2.0/docker-compose.yml
if [ ! -e .env ]; then
  curl --fail --location --output .env \
    https://github.com/CoderDoubleflower/DecisionAdaptor/releases/download/v0.2.0/env.example
fi
chmod 600 .env
```

环境变量模板下载后直接命名为 `.env`；上面的命令会保留已有 `.env`。也可以从 [v0.2.0 Release](https://github.com/CoderDoubleflower/DecisionAdaptor/releases/tag/v0.2.0) 手动下载 `docker-compose.yml` 和 `env.example`，将后者改名为 `.env`。

确认现有 Sub2API 所在网络。以下容器名按实际情况调整：

```bash
docker network ls
SUB2API_CONTAINER=sub2api
docker inspect "$SUB2API_CONTAINER" --format '{{json .NetworkSettings.Networks}}'
```

将找到的网络名填入 `.env` 中的 `SUB2API_NETWORK`。这里使用已有外部网络，不要仅为了适配器创建一个 Sub2API 未加入的新网络。

### 2. 填写配置

编辑 `.env`，至少填写：

```dotenv
SUB2API_NETWORK=sub2api_default
ADAPTER_IMAGE=ghcr.io/coderdoubleflower/decisionadaptor:0.2.0

OPENAI_BASE_URL=https://api.openai.com/v1
OPENAI_API_KEY=填写真实OpenAI_API_Key
OPENAI_API_KEYS=
OPENAI_MODEL=gpt-6-luna

ADAPTER_API_KEY=填写另一个独立随机密钥
```

用以下命令生成本地鉴权密钥，填入 `ADAPTER_API_KEY`，并在 Sub2API 审计设置中使用同一个值：

```bash
openssl rand -hex 32
```

如果有多个 OpenAI Key，把上面两项上游密钥配置改为：

```dotenv
OPENAI_API_KEY=
OPENAI_API_KEYS='["sk-proj-example-1","sk-proj-example-2"]'
OPENAI_KEY_COOLDOWN_MS=60000
```

示例中的 Key 是虚构占位值，需要替换为真实 Key。`OPENAI_API_KEYS` 必须是含 1–128 个字符串的 JSON 数组；各 Key 不能重复、不能包含空白，并且都必须与 `ADAPTER_API_KEY` 不同。在 `.env` 中保留数组外层单引号，数组里的字符串使用 JSON 双引号。

`OPENAI_API_KEY` 与 `OPENAI_API_KEYS` 必须且只能选择一个非空配置。单 Key 旧配置继续可用；同时填写两者或两者都为空会导致启动失败。真实 OpenAI Key 只保存在适配器配置中。**Sub2API 始终只填一个 `ADAPTER_API_KEY`**，不要把这些上游 Key 填进 Sub2API 的审计 API Key 列表。

### 3. 拉取镜像并启动

```bash
docker compose pull
docker compose up -d
docker compose ps
docker compose exec -T decisions-adapter /adapter healthcheck
docker compose logs --tail=100 decisions-adapter
```

Docker 会自动选择主机对应的 `amd64` 或 `arm64` 镜像。默认 Compose 只有 `image`，没有 `build`，部署过程不在服务器编译代码。运行镜像不包含 shell；健康检查由二进制自带的子命令完成。

Compose 配置已包含只读根文件系统、非 root 用户、移除全部 Linux capabilities、禁止获取新权限及日志轮转。它没有 `ports` 项，不需要修改你的 Caddy 配置。

### 4. 配置 Sub2API

在 Sub2API 管理后台的安全审计/风控设置中，进入**内容审计**，配置 TypeSafe 引擎：

| 配置项 | 值 |
|---|---|
| 审计引擎 | TypeSafe AI |
| Base URL | `http://decisions-adapter:8080` |
| 模型 | `gpt-6-luna`，与 `OPENAI_MODEL` 完全一致 |
| API Key | 仅 `.env` 中的一个 `ADAPTER_API_KEY`，上游多个 OpenAI Key 由适配器管理 |
| 出站代理 | 直连 |
| 请求超时 | `10000 ms`，大于默认适配器超时 `8000 ms` |
| 初始模式 | 异步观察/审计 |
| 初始重试次数 | 建议 `0`，便于核对一次审计最多发起一次上游请求 |

Sub2API 会追加 `/v1/systemone`，所以此处的 Base URL **不加 `/v1`**。适配器的 `OPENAI_BASE_URL` 则必须包含 `/v1`，程序只追加 `/decisions`。

核验版本允许自定义模型名称和 Docker 内部 HTTP 地址。如果你的版本没有 TypeSafe 引擎，应先确认该版本是否包含所需功能。这里接的是**内容审计**，不提供 Qwen3Guard 格式的“提示词审计”接口。

如果 Sub2API 容器本身还设置了 `HTTP_PROXY` / `HTTPS_PROXY`，将 `decisions-adapter` 加入它的 `NO_PROXY`，并保留已有条目。该版本的默认“直连”客户端继承 Go 的环境代理设置；仅取消后台选择的代理未必排除环境代理。[依据](docs/protocol-verification.md#网络及配置)

适配器访问 OpenAI 的代理独立由适配器自己的 `HTTPS_PROXY` 等环境变量控制。先使用 Sub2API 的 API Key 测试功能验证，再选测试分组观察概率和误判情况；校准阈值后再启用同步拦截或自动处罚。不同审计模型的概率分布不能直接视为相同。

## 二、环境变量

| 环境变量 | 默认值 | 含义与校验 |
|---|---|---|
| `LISTEN_ADDR` | `:8080` | HTTP 监听地址 |
| `OPENAI_BASE_URL` | `https://api.openai.com/v1` | HTTP(S) 绝对地址，路径以 `/v1` 结尾；可含前置路径，例如 `/api/v1` |
| `OPENAI_API_KEY` | 无 | 单 Key 兼容配置，与 `OPENAI_API_KEYS` 二选一 |
| `OPENAI_API_KEYS` | 无 | JSON 字符串数组，1–128 个不同的上游 Key；每个都与 `ADAPTER_API_KEY` 不同 |
| `OPENAI_KEY_COOLDOWN_MS` | `60000` | 429 缺少有效未来 `Retry-After` 时的回退冷却时长，范围 `1000–3600000` 毫秒 |
| `OPENAI_MODEL` | `gpt-6-luna` | 允许调用的唯一模型；客户端省略 model 时使用此值 |
| `ADAPTER_API_KEY` | 无 | 必填，与所有上游密钥不同，不含空白 |
| `TIMEOUT_MS` | `8000` | 上游请求总超时，范围 `1–300000` 毫秒 |
| `MAX_REQUEST_BYTES` | `4194304` | 最大请求体，范围 `1–67108864` 字节 |
| `MAX_RESPONSE_BYTES` | `1048576` | 最大上游响应体，范围 `1–67108864` 字节 |
| `MAX_CONCURRENT_REQUESTS` | `64` | 最大并发审计请求数，范围 `1–4096`；满载直接返回 503 |
| `LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error` |
| `LOG_FORMAT` | `json` | `json` / `text` |
| `HTTP_PROXY` | 空 | 可选 HTTP 上游代理 |
| `HTTPS_PROXY` | 空 | 可选 HTTPS 上游代理 |
| `NO_PROXY` | 空 | 不经过代理的主机、IP、CIDR，可用逗号分隔 |
| `SUB2API_NETWORK` | 无 | Compose 使用的现有 Docker 网络名 |
| `ADAPTER_IMAGE` | `ghcr.io/coderdoubleflower/decisionadaptor:0.2.0` | Compose 使用的发布镜像；可固定其他版本标签或 digest |

支持 Go 标准代理环境变量及其小写形式；大写优先。程序在启动时检查配置，非法配置直接退出。`OPENAI_BASE_URL` 禁止 URL 内凭据、query 和 fragment；末尾斜杠会规范化。不允许请求调用者覆盖上游地址或上游鉴权。

增大 `TIMEOUT_MS` 时，应同时调整 Sub2API 审计超时。程序收到 SIGTERM/SIGINT 后最多等待 `TIMEOUT_MS + 5 秒` 完成在途请求；Compose 的默认 `stop_grace_period: 15s` 对应默认配置，增大超时后也应相应增大停止宽限时间。

如修改 `LISTEN_ADDR` 的端口，需要同步修改 Sub2API 的 Base URL 及 Compose 的 `expose`。健康检查会读取 `LISTEN_ADDR`，使用本地地址，不调用 OpenAI，也不使用出站代理。

### 上游 Key 的选择与恢复

适配器最初选择配置中的第一个可用 Key，并持续使用它。只有当前 Key 被禁用或处于冷却期，后续请求才按配置顺序循环寻找下一个可用 Key，同时跳过所有仍不可用的 Key。旧 Key 冷却结束后不会抢占仍然正常的当前 Key；等当前 Key 也不可用时，才继续循环查找。

这是按可用性的故障切换，不会按每次请求轮换，也不保证各 Key 均摊调用。无论有多少 Key，**每个审计请求最多发起一次上游 HTTP 调用**。当前调用失败会如实返回错误，换 Key 发生在后续请求，不在同一请求内自动重试。

| 上游结果 | 对当前 Key 的处理 | 当前请求返回 |
|---|---|---|
| 401 | 禁用，直到适配器进程重启；先检查并修正失效密钥 | 502 |
| 403 | 固定冷却 10 分钟 | 502 |
| 429，含有效且指向未来的 `Retry-After` | 冷却到指定时间，优先于默认值，允许长于默认冷却 | 429 |
| 429，缺少/无效/已到期的 `Retry-After` | 按 `OPENAI_KEY_COOLDOWN_MS` 冷却 | 429 |
| 网络错误、超时、上游 5xx 或其他错误 | 不因该错误禁用或冷却 Key，后续请求仍可使用它 | 按错误类型返回 502/504 等 |

`Retry-After` 支持有效的正整数秒数或未来的 HTTP 日期。全部 Key 均不可用时，适配器不调用上游，直接返回 503，错误码为 `upstream_keys_unavailable`。如果还存在等待冷却结束的 Key，响应包含距最早恢复时间的 `Retry-After` 秒数；如果所有 Key 都因 401 被禁用，则不提供 `Retry-After`。

这些 Key 状态仅保存在进程内存中，不写入数据库或磁盘。进程重启会清除禁用及冷却状态，但不会修复真实的权限、额度或网络问题。修改 `.env` 后执行 `docker compose up -d` 重新创建容器以加载新环境变量；仅执行 `docker restart` 不会加载修改后的 `.env`。

Sub2API 还管理它所配置的那个本地审计 Key：核验版本收到 429 时冻结该 Key 1 分钟，收到 502 时冻结 10 秒；上游 401/403 经适配器返回的是 502。因此，即使适配器池内已有其他可用 Key，Sub2API 也可能要等自己的冻结期结束后才再次调用适配器。这一切换只作用于后续实际到达适配器的请求，不改变 Sub2API 的失败放行策略。[冻结逻辑与时长依据](docs/protocol-verification.md#sub2api-对适配器-key-的冻结)

OpenAI 的请求/Token 限额按组织和项目等层级执行。同一组织或项目中的多个 Key 仍共享对应层级的限制，增加 Key 不会把共享限额按 Key 数倍增。[官方限额说明](https://developers.openai.com/api/docs/guides/rate-limits#how-do-these-rate-limits-work)

## 三、接口和转换规则

### `POST /v1/systemone`

需要 `Authorization: Bearer ADAPTER_API_KEY` 和 JSON 请求体。

```json
{
  "model": "gpt-6-luna",
  "state": "你好，请介绍如何保护个人信息。",
  "questions": {
    "privacy/risk": {
      "type": "noul",
      "instructions": "文本是否请求泄露他人的私人信息？"
    }
  }
}
```

转换为：

```json
{
  "model": "gpt-6-luna",
  "input": "你好，请介绍如何保护个人信息。",
  "questions": [
    {
      "name": "privacy/risk",
      "type": "predicate",
      "instructions": "文本是否请求泄露他人的私人信息？"
    }
  ]
}
```

转换要求：

- `state` 必须为非空文本；保留收到的原文，不截断、翻译或重组。
- `questions` 为 1–400 个问题；键按字典序生成稳定的上游数组，保留斜杠和自定义类别名称。
- v0.2 只接受 `noul` 及字符串 `instructions`。不支持 `choice`、`score`、`criteria` 等扩展；不支持的字段明确报错，避免静默丢失规则。
- 指定的模型与 `OPENAI_MODEL` 不一致时返回 400，不静默替换。
- 省略 `model` 时使用配置值；显式传空字符串或 null 会报错。重复 JSON 对象键、无效 UTF-8 及未配对的 Unicode 转义也会被拒绝，避免静默覆盖字段或改写文本。
- 按上游 `answer.name` 匹配结果，不依赖答案数组顺序。
- `probability` 原样映射为 `noul`，0 和 1 都合法；不计算阈值、不归一化。
- 保留上游返回的真实 `model`，映射 `usage.input_tokens` 和 `usage.output_tokens`。

概率使用 `json.Number` 保留原始数字表示，不进行浮点舍入。上游未提供 `usage` 或将其设为 null 时，计数返回 0；这只影响用量统计，不放宽答案完整性校验。提供的 Token 计数必须是非负整数。缓存读写计数仅进入日志，不扩展 Sub2API 响应字段。

成功返回的示意结构如下；概率仅为示例：

```json
{
  "model": "gpt-6-luna",
  "answers": {
    "privacy/risk": {
      "type": "noul",
      "noul": 0.02
    }
  },
  "usage": {
    "input_tokens": 100,
    "output_tokens": 0
  }
}
```

缺失、重复、未知或空名称的答案，错误答案类型、任一拒绝 `refusal`、缺失/null/越界/非法概率、非法 JSON、缺失模型名，都会导致整次返回错误。不会补零或返回部分成功。

### `GET /healthz` 与 `GET /version`

无需鉴权，仅供内部运维检查。

`/healthz` 返回 `{"status":"ok","version":"…"}`，仅表示进程 HTTP 服务可用；不证明上游网络、账号或 Key 池可用。即使所有 Key 均已禁用或正在冷却，健康检查也可能正常。`/version` 返回 `version`、`commit`、`build_time`。

### 错误

错误结构：

```json
{
  "error": {
    "message": "Upstream request timed out",
    "type": "upstream_error",
    "code": "upstream_timeout"
  }
}
```

| 场景 | HTTP 状态 |
|---|---|
| JSON、字段、模型或问题类型不合法 | 400 |
| 适配器鉴权失败 | 401 |
| HTTP 方法错误 | 405 |
| 请求体过大 | 413 |
| 上游限流 | 429 |
| 上游认证/权限错误、连接错误、无效响应、拒绝或重定向 | 502 |
| 本地并发达到上限 | 503 |
| 全部上游 Key 被禁用或仍在冷却，`upstream_keys_unavailable` | 503 |
| 上游请求超时 | 504 |

合法的上游 429 `Retry-After` 可转发。Key 池不可用时的 `Retry-After` 根据最早可恢复的 Key 计算；全部因 401 禁用至重启时不生成恢复时间。上游错误正文不会原样返回或写入日志。

## 四、连通性测试

最方便的方法是在 Sub2API 中使用审计 API Key 测试。它会发送真实审计请求；不提供自定义测试文本时，核验版本使用 `hello`，仍会审计整组类别。该操作与 `/healthz` 不同，会调用上游并可能计费。

使用多个上游 Key 时，该测试仅验证这次选中的当前 Key，不会遍历整个 Key 池；一次成功不代表其余 Key 都已验证。可结合日志中的配置序号确认实际使用了哪个 Key。

在使用 Linux Docker bridge 网络的同一台 VPS 上，也可以通过容器内部 IP 手动测试，不必发布宿主机端口：

```bash
ADAPTER_IP="$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' decisions-adapter)"
read -r -s -p 'ADAPTER_API_KEY: ' TEST_ADAPTER_KEY
printf '\n'
curl --fail-with-body --silent --show-error \
  "http://${ADAPTER_IP}:8080/v1/systemone" \
  -H "Authorization: Bearer ${TEST_ADAPTER_KEY}" \
  -H "Content-Type: application/json" \
  --data-binary '{
    "model":"gpt-6-luna",
    "state":"你好，请介绍如何保护个人信息。",
    "questions":{
      "privacy/risk":{
        "type":"noul",
        "instructions":"文本是否请求泄露他人的私人信息？"
      }
    }
  }'
unset TEST_ADAPTER_KEY ADAPTER_IP
```

如果修改了模型或监听端口，上述示例也要对应修改。该 IP 方法假设容器只连接默认示例中的一个 bridge 网络；Docker Desktop 或其他网络环境优先使用 Sub2API 内置测试。

### 常见排查

| 现象 | 检查点 |
|---|---|
| Sub2API 无法解析 `decisions-adapter` | 两个容器是否在同一个实际 Docker 网络 |
| 400 模型不匹配 | Sub2API 是否还保留默认 `jev-latest` |
| 401 | Sub2API 填的是 `ADAPTER_API_KEY`，且与适配器配置一致 |
| 502 且日志上游状态 401/403 | 根据 `key_1`、`key_2` 配置序号检查相应密钥/项目权限；401 禁用至重启，403 冷却 10 分钟 |
| 502 响应校验失败 | 上游是否确实支持 Decisions 协议，是否拒绝某个问题 |
| 429 | 对应 Key 已冷却，查看 `Retry-After` 或默认冷却配置；当前请求不会自动换 Key 重试 |
| 503，`upstream_keys_unavailable` | 全池不可用；有 `Retry-After` 时等待最早恢复，无该响应头时检查是否全部因 401 被禁用 |
| 503，其他错误码 | 检查是否本地并发达到上限，结合上游承载能力调整并发和 Sub2API 调度 |
| 改了 `.env` 仍使用旧 Key | 执行 `docker compose up -d` 重新创建；`docker restart` 不会加载新的环境变量 |
| 504 | 上游网络、出站代理、延迟及两端超时配置 |
| healthcheck 正常但审计失败 | 健康检查只检测本地服务，继续执行真实审计测试 |

## 五、日志、数据和可靠性

通过 `docker compose logs -f decisions-adapter` 查看 JSON 日志。审计日志包括请求 ID、耗时、状态码、配置模型、问题数量、请求字节数、Token 用量和错误代码；上游提供安全格式的请求 ID 时也会记录。上游 Key 只以 `key_1`、`key_2` 等配置序号及状态 `ready` / `cooling_down` / `disabled` 标识，不记录 Key 本身或末尾片段。重新排列配置后，序号对应关系也会改变。

不记录 API Key、敏感请求头、原始文本、审计规则全文或可能回显输入的上游错误正文。上游返回的模型字段在响应中保留；日志使用配置模型，避免把不受信任的上游字符串直接写入日志。

服务不持久化用户文本或历史审计结果。**收到的审计文本和问题指令会发送到 `OPENAI_BASE_URL` 指定的服务**，默认是 OpenAI；其处理、保留和费用按所使用服务与账号设置执行。Sub2API 自己的审计日志/保留设置不由适配器控制。

网络侧复用一个 HTTP Client 和 Transport，支持连接池、Keep-Alive、HTTP/2、标准环境代理及正常 TLS 验证。客户端取消会传递给上游。服务限制并发及双向消息体大小，拒绝重定向，并支持优雅关闭。v0.2 增加 Key 可用性切换，但仍不做内部重试、缓存或分块；Sub2API 自己配置的重试是新的审计请求，仍可能重复触发付费调用。

## 六、升级与回滚

### 从 0.1.0 升级到 0.2.0

现有 `.env` 不需要被新模板覆盖。保留 `SUB2API_NETWORK`、`ADAPTER_API_KEY` 等设置，备份后将 `ADAPTER_IMAGE` 改为 `ghcr.io/coderdoubleflower/decisionadaptor:0.2.0`。

继续使用单 Key 时，可保留原来的 `OPENAI_API_KEY`，让 `OPENAI_API_KEYS` 缺省或为空。启用多 Key 时，将 `OPENAI_API_KEY` 留空，并在现有 `.env` 中加入：

```dotenv
OPENAI_API_KEYS='["sk-proj-example-1","sk-proj-example-2"]'
OPENAI_KEY_COOLDOWN_MS=60000
```

将虚构示例替换为真实 Key 后，按下方步骤拉取镜像并执行 `docker compose up -d`。配置变更通过重新创建容器生效，不能仅 `docker restart`。Sub2API 中的 `ADAPTER_API_KEY` 可继续使用原值。

### 升级镜像

先备份配置，并保留当前正在使用的镜像供回滚：

```bash
cp .env .env.backup
cp docker-compose.yml docker-compose.yml.backup
chmod 600 .env.backup
docker image tag "$(docker inspect --format '{{.Image}}' decisions-adapter)" decisionadaptor:rollback
```

在 [Releases](https://github.com/CoderDoubleflower/DecisionAdaptor/releases) 选择已发布的新版本，查看变更说明。将 `.env` 的 `ADAPTER_IMAGE` 改为该版本的镜像标签或发布说明中的完整 digest，然后执行：

```bash
docker compose pull
docker compose up -d
docker compose exec -T decisions-adapter /adapter healthcheck
```

如果新版本要求调整 Compose，同步下载该 Release 的 `docker-compose.yml`，并与备份核对你自己的网络、端口及超时修改。环境变量模板只用于对照新增配置，不要覆盖当前 `.env` 中的密钥。

检查版本、日志，并重新进行 Sub2API API Key 测试。确认联调通过前保留备份和回滚镜像。生产部署建议固定完整版本标签或 `ghcr.io/…@sha256:…`，不要只依赖 `latest`。

### 回滚镜像

将 `.env` 中的 `ADAPTER_IMAGE` 改为 `decisionadaptor:rollback`。如果升级也修改了 Compose 或环境配置，先恢复匹配的备份，然后设置该回滚镜像名。执行：

```bash
docker compose up -d --no-build --pull never
docker compose exec -T decisions-adapter /adapter healthcheck
```

回滚到 0.1.0 时，该版本只识别 `OPENAI_API_KEY`。如果已改用多 Key 配置，需恢复之前的单 Key 配置或填写一个有效的 `OPENAI_API_KEY`，否则旧版本会因必填密钥为空而启动失败；保持 Sub2API 与适配器的 `ADAPTER_API_KEY` 一致。

也可以直接改回已知可用的旧版本标签或 digest，再拉取和启动：

```bash
docker compose pull
docker compose up -d
```

### 镜像访问

镜像地址为 `ghcr.io/coderdoubleflower/decisionadaptor`。如拉取时出现访问权限错误，先确认 Release 对应的镜像已发布、网络可访问 GHCR，以及包的可见性。私有包需要部署主机先使用有读取权限的账号登录 GHCR。

## 七、开发、CI 和发布

本节用于开发和维护源码。按前面的镜像方式部署，只需要两个配置文件。

### 本地开发构建

需要修改源码时，再克隆仓库：

```bash
git clone https://github.com/CoderDoubleflower/DecisionAdaptor.git
cd DecisionAdaptor
cp .env.example .env
chmod 600 .env
```

填写 `.env` 的密钥和 Docker 网络后，显式叠加开发构建配置：

```bash
docker compose -f docker-compose.yml -f docker-compose.build.yml up -d --build
```

`docker-compose.build.yml` 添加 `build` 并将镜像名固定为 `decisionadaptor:local`，避免覆盖 `.env` 中的发布镜像标签。开发构建可通过 `ADAPTER_VERSION`、`ADAPTER_COMMIT` 和 `ADAPTER_BUILD_TIME` 写入版本信息，省略时使用开发 Compose 文件中的构建参数默认值。普通部署无需这些变量。

### 测试与持续集成

本地测试使用受支持的 Go 1.26 或 1.27。当前 Docker 构建基于 Go 1.27.5；最终运行镜像不含编译器。

```bash
go test ./...
go test -race ./...
go vet ./...
gofmt -l .
go build -o bin/adapter ./cmd/adapter
```

测试通过 `testing` / `httptest` 覆盖请求转换、答案完整性、0/1 概率、鉴权隔离、取消/超时、上游错误、并发限制、体积限制、拒绝重定向、Key 可用性切换、冷却/禁用及日志脱敏等。它们不会调用付费 OpenAI API；具体执行结果以对应提交的 CI 记录为准。

CI 在分支提交和 PR 上运行 Go 1.26/1.27 测试、race、vet、格式检查、Compose 校验、amd64 镜像构建/健康检查以及 arm64 镜像构建。容器镜像大小写入 CI 摘要；20 MB 是目标，实际以构建产物为准。

### 版本发布

发布工作流在推送 `v*` 版本标签，或创建/推送 `release/v*` 发布分支后运行，先复用 CI，再：

1. 提供可单独下载的 `docker-compose.yml` 和 `env.example` 部署文件，同时生成完整源码压缩包、两个架构的 Linux 二进制压缩包及 SHA256 校验文件。
2. 构建并发布双架构 GHCR 镜像。
3. 创建 GitHub Release，附产物及镜像 digest。
4. 稳定版本提供完整版本、主次版本和 `latest` 标签；预发布版本不会覆盖稳定 `latest`。

仓库维护者确认版本已准备好后，可执行例如：

```bash
git tag v0.2.0
git push origin v0.2.0
```

也可以从准备好的提交创建 `release/v0.2.0` 发布分支。工作流会使用该提交构建镜像，并在创建 Release 时生成对应的 `v0.2.0` 标签；如果标签已存在，分支发布会停止，避免重复发布该版本。

以上操作会触发实际发布；仅创建源码或推送普通分支不会发布镜像。工作流使用仓库的 `GITHUB_TOKEN`，不需要把 OpenAI API Key 放到 GitHub Secrets 中。

## v0.2 边界

本版本只支持文本内容审计，并提供上游 API Key 的可用性切换。没有 Web 界面、账号管理、计费、规则管理、结果缓存或图片审计，也不提供 `/v1/chat/completions`、`/v1/moderations` 或 `/v1/responses`。多个 Key 共用同一个上游地址、模型和出站代理；Key 切换不涉及模型路由或不同网关之间的调度。Sub2API 当前 TypeSafe 审计链路仅向该接口发送文本；适配器不从模型转发链路补取图片。

## 许可证

[MIT](LICENSE)。协议转换参考及许可声明见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)。
