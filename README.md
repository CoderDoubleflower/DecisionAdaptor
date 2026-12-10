# DecisionAdaptor

将 Sub2API 的 **TypeSafe System One 内容审计请求**转换为 **OpenAI Decisions API** 请求的轻量服务。使用 Go 标准库，内嵌中文管理页面与本地 JSON 状态存储，无第三方 Go 模块、数据库或 Redis。

`Sub2API → POST /v1/systemone → DecisionAdaptor → POST /v1/decisions → OpenAI`

适配器只处理审计请求，按收到的文本、问题和规则转换。审计类别、规则、阈值、放行或拦截、记录和处罚仍由 Sub2API 管理。适配器只在诊断信息中识别 Sub2API 的 13 个标准分类，不限制自定义问题，也不另设风险阈值。

## 当前状态和兼容范围

本版本实现文本 `noul → predicate → noul` 转换，默认模型为 `gpt-6-luna`。审计协议核验基于 2026-12-09 的 OpenAI 官方文档、Sub2API 提交 `87d122d` 和 LLM Proxy `v0.6.2`；v0.4 的自定义页面、登录接入及审计密钥冻结规则另核验至 Sub2API 提交 `741c287`。详细链接及结论见 [协议核验记录](docs/protocol-verification.md)。

- v0.4 从 Sub2API 管理员自定义页面进入即可自动验证身份，无需额外管理密码。每次管理 API 都向固定 Sub2API 地址实时验证管理员权限，不缓存授权结果。
- 管理页面提供累计用量、近 24 小时趋势和最近调用，以及 OpenAI Key 在线添加、命名、启停和删除。
- 多个 OpenAI Key 按可用性切换：当前 Key 可用就持续使用，仅其不可用时为后续请求寻找下一个可用 Key。
- Key 列表、手动启停和调用统计持久化到专用数据卷；上游 401 失败状态及冷却仍仅保存在运行时。
- 支持 `linux/amd64`、`linux/arm64` 的 Docker 构建和发布工作流。
- 运行镜像采用 `scratch`、静态二进制及 CA 证书，以非 root 用户运行。
- 默认加入现有 Sub2API 的 Docker 网络，并只将端口映射到宿主机 `127.0.0.1:18080`，供本机 Caddy 访问；不直接绑定公网地址。
- 默认使用 GHCR 的 `latest` 稳定版镜像。服务器只需 `docker-compose.yml` 和 `.env`，无需源码或 Go 编译器。升级时只需[重新拉取并启动](#升级镜像)。
- 自动化测试使用模拟上游，不需要真实 OpenAI API Key。真实 OpenAI、Sub2API 和用户 Caddy 环境尚需部署后联调；CI 和发布结果以对应提交的实际记录为准。

**v0.4.1 起，明确拒答返回 HTTP 400 `upstream_refusal`。** 核验版本的 Sub2API 收到 400 后停止该次重试，不会因此冻结 `ADAPTER_API_KEY`。这次请求仍未获得审核评分，Sub2API 在审计 API 失败时会放行当前请求，包括同步 `pre_block` 模式。适配器不会用虚构的概率补齐结果。[冻结与重试依据](docs/protocol-verification.md#sub2api-对适配器-key-的冻结) · [审计失败处理](docs/protocol-verification.md#sub2api-审计失败的行为)

## 一、使用镜像部署

### 1. 准备

需要 Linux Docker 主机及 Docker Compose v2；已有支持 TypeSafe 内容审计的 Sub2API。审计链路不需要 GPU 或反向代理，也不需要修改 Sub2API 主程序。若要把管理页面嵌入 Sub2API，可按后文为现有 Caddy 增加一个同源子路径。

首次部署可从[最新正式版](https://github.com/CoderDoubleflower/DecisionAdaptor/releases/latest)下载两个配置文件。已有部署请直接阅读[升级镜像](#升级镜像)。

```bash
mkdir -p decisions-adapter
cd decisions-adapter
curl --fail --location --output docker-compose.yml \
  https://github.com/CoderDoubleflower/DecisionAdaptor/releases/latest/download/docker-compose.yml
if [ ! -e .env ]; then
  curl --fail --location --output .env \
    https://github.com/CoderDoubleflower/DecisionAdaptor/releases/latest/download/env.example
fi
chmod 600 .env
```

手动下载时，将 `env.example` 改名为 `.env`。上面的命令会保留已有的 `.env`。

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
ADAPTER_IMAGE=ghcr.io/coderdoubleflower/decisionadaptor:latest
ADAPTER_ADMIN_PORT=18080

OPENAI_BASE_URL=https://api.openai.com/v1
OPENAI_API_KEY=
OPENAI_API_KEYS=
OPENAI_MODEL=gpt-6-luna

ADAPTER_API_KEY=填写另一个独立随机密钥
SUB2API_BASE_URL=http://sub2api:8080
SUB2API_AUTH_TIMEOUT_MS=3000
DATA_DIR=/data
```

生成一个独立的 `ADAPTER_API_KEY`，并在 Sub2API 审计设置中使用同一个值：

```bash
openssl rand -hex 32
```

`SUB2API_BASE_URL` 填适配器容器实际能访问的 Sub2API 站点根地址，示例中的 `sub2api` 应替换为实际 Docker 服务名；不要追加 `/api/v1`。程序只调用该固定地址的 `/api/v1/auth/me` 验证当前登录，不接受浏览器提供其他验证地址。此客户端绕过适配器的出站代理环境变量。管理页面使用 Sub2API 已登录管理员的 access token，**不再配置 `ADMIN_API_KEY`，也不需要复制 Sub2API 的 JWT 签名密钥**。

使用默认 `DATA_DIR=/data` 时，可以让两项 OpenAI Key 配置都为空，启动后从管理页面添加第一把 Key。空池期间审计返回 503 `upstream_keys_unavailable`；进程健康检查仍可能正常。

也可以在首次启动时导入已有密钥：单 Key 填 `OPENAI_API_KEY` 并把 `OPENAI_API_KEYS` 留空；多个 Key 使用以下配置：

```dotenv
OPENAI_API_KEY=
OPENAI_API_KEYS='["sk-proj-example-1","sk-proj-example-2"]'
OPENAI_KEY_COOLDOWN_MS=60000
```

示例中的 Key 是虚构占位值，需要替换为真实 Key。非空 `OPENAI_API_KEYS` 必须是含 1–128 个字符串的 JSON 数组；各 Key 不能重复、不能包含空白，并且都必须与 `ADAPTER_API_KEY` 不同。在 `.env` 中保留数组外层单引号，数组里的字符串使用 JSON 双引号。

`OPENAI_API_KEY` 与 `OPENAI_API_KEYS` 不能同时非空。有持久化目录时，两项都为空也能启动；未启用管理且没有 `DATA_DIR` 的旧式内存模式仍要求上游 Key 配置非空。

**环境变量只在不存在 `state.json` 时导入一次。此后保存的列表是唯一依据，包括主动删除全部密钥后的空列表。** 修改环境变量不会覆盖已有池，停用管理页面也不会重新导入旧 Key。确认已成功导入后，可将两项环境变量留空，后续在页面管理。

真实 OpenAI Key 只保存在适配器及其受保护的配置/数据文件中。**Sub2API 的审计 API Key 列表始终只填一个 `ADAPTER_API_KEY`**，不要填上游 Key 或 Sub2API 登录令牌；审核调用鉴权与管理登录是两条独立链路。

### 3. 拉取镜像并启动

```bash
docker compose up -d --pull always --no-build decisions-adapter
docker compose ps
docker compose exec -T decisions-adapter /adapter healthcheck
docker compose logs --tail=100 decisions-adapter
```

Docker 会自动选择主机对应的 `amd64` 或 `arm64` 镜像。默认 Compose 只有 `image`，没有 `build`，部署过程不在服务器编译代码。运行镜像不包含 shell；健康检查由二进制自带的子命令完成。

Compose 配置已包含只读根文件系统、非 root 用户、移除全部 Linux capabilities、禁止获取新权限及日志轮转。专用 named volume `adapter-data` 挂载到 `/data`；新卷由镜像中的目录初始化为 UID/GID `65532:65532`、权限 `0700`。已有卷或自定义 bind mount 也须满足该所有者和权限，不能把共享目录直接作为 `DATA_DIR`。

默认端口映射是 `127.0.0.1:18080:8080`，供本机 Caddy 代理管理路径。管理页面应从下文的 Sub2API 自定义菜单进入；直接打开或刷新不带令牌的 `/admin/` 只显示进入指引。审计链路仍通过 Docker 网络访问，不需要公开 `/v1/systemone`。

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

## 二、管理页面与 Sub2API 集成

### 1. 通过现有 Caddy 提供同源入口

在 **Sub2API 已有域名的站点块内部**加入以下片段。保留原来的代理、证书和其他路径配置，不要用这个片段覆盖整个 Caddyfile；已有 `route` / `handle` 结构时，将它放入对应层级并先验证配置。

```caddyfile
@decision_admin path /decision-adaptor/admin /decision-adaptor/admin/*
log_skip @decision_admin

handle @decision_admin {
    uri strip_prefix /decision-adaptor
    reverse_proxy 127.0.0.1:18080
}
```

该匹配器只代理管理页面、资源和管理 API，不代理 `/v1/systemone`。`uri strip_prefix` 把外部 `/decision-adaptor/admin/` 转为适配器内部 `/admin/`，相对资源和 API 地址会保留浏览器中的外部前缀。Caddy 如果也运行在同一个 Docker 网络，把 upstream 改为 `decisions-adapter:8080`；容器内的 `127.0.0.1` 不是宿主机或适配器容器。[Caddy handle](https://caddyserver.com/docs/caddyfile/directives/handle) · [uri](https://caddyserver.com/docs/caddyfile/directives/uri)

`log_skip` 用于避免该路径初次请求的查询参数进入 Caddy 访问日志。它是 Caddy 2.8.0 起的名称，旧版名称为 `skip_log`；请按实际版本配置。若还有前置代理，也应避免记录该路径的原始 query。[官方说明](https://caddyserver.com/docs/caddyfile/directives/log_skip)

主机安装的 Caddy 可在调整后执行以下命令；配置路径按现有部署修改，Docker 中运行的 Caddy 则使用其对应容器命令：

```bash
caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile
caddy reload --config /etc/caddy/Caddyfile --adapter caddyfile
```

### 2. 添加管理员自定义页面

在 Sub2API 管理后台的自定义菜单/页面配置中添加：

| 配置 | 值 |
| --- | --- |
| 名称 | 审核适配器 |
| 可见性 | 管理员 / `admin` |
| URL | `https://ai.doubleflower.site/decision-adaptor/admin/`，替换为自己的 Sub2API 域名 |
| 隐藏“在新标签页打开”按钮 | 可按需开启 |

必须填写完整 HTTPS URL，不能只填 `/decision-adaptor/admin/`。管理页面通过 `frame-ancestors 'self'` 和 `X-Frame-Options: SAMEORIGIN` 限制同源嵌入；如果 Caddy 已统一设置 `DENY` 或更严格的 CSP，需要让此路径的响应允许同源嵌入。具体源码依据见 [自定义页面核验](docs/protocol-verification.md#sub2api-自定义页面与管理认证)。

**菜单的管理员可见性不替代后端授权。** 打开菜单后，页面使用 Sub2API 自动传入的 access token 验证身份，成功后直接显示管理数据，不需要再输入密码。后端每次管理请求都向固定 `/api/v1/auth/me` 验证 HTTP 200、`code:0`、正数用户 ID、`role:admin` 和 `status:active`，不使用前端传入的 `user_id` 或解码出的角色作为授权依据。

Sub2API 自动添加的唯一 `token` 只在页面启动时捕获到内存，随后立即从地址栏清理，其他 `user_id`、`src_url` 等 query/hash 也被移除，仅保留合法主题。后续 API 使用 Authorization Bearer；管理 API 本身不接受 query token。令牌不写入 sessionStorage/localStorage，也不由适配器刷新。页面会清理旧版遗留的当前路径管理密钥存储项。

如果登录过期或账号不再是管理员，页面清空令牌和管理数据，提示重新从 Sub2API 进入；验证服务暂不可用时可重试。Sub2API 自身续期并更新 access token 时，核验版本会更新 iframe 地址，重新带入新令牌。独立刷新已经清理 URL 的页面不会恢复旧令牌；请返回父页面重新打开。不要手工将登录 token 固定在菜单 URL 中。初次请求已到达 Caddy，地址清理不能替代前面的 `log_skip`。

### 3. 保持客户端 IP 和 User-Agent

Sub2API 可将会话绑定到登录时的 IP 与 User-Agent。适配器验证身份时必须让 Sub2API 看到同一客户端上下文，不能把浏览器 UA 改成服务端默认 UA，也不能把真实客户端 IP 改成 Docker、Caddy 或 CDN 节点地址。

- Caddy 应保留原 User-Agent，并提供正确的标准客户端 IP 头。其默认代理保留大部分请求头，同时处理 `X-Forwarded-*`；有前置 CDN/代理时，应结合实际可信代理范围配置，而不是无条件信任外部伪造头。[Caddy 请求头说明](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy#defaults)
- 适配器只在请求直接来源属于 `SUB2API_TRUSTED_PROXIES` 时读取 `CF-Connecting-IP`、`X-Real-IP`、`X-Forwarded-For`，按兼容规则解析有效 IP 后向 Sub2API 传递规范化的客户端地址。默认范围涵盖 loopback、RFC1918 私网与 IPv6 ULA，生产环境可收窄为实际 Caddy 来源 IP/CIDR。
- Sub2API 默认的 `security.trust_forwarded_ip_for_api_key_acl` 转发兼容模式可以使用这些标准头。如果你关闭了该设置且启用了会话绑定，必须在 **Sub2API 的 `server.trusted_proxies` 中增加适配器访问它时的实际来源 IP/CIDR，并保留原 Caddy 及其他必要代理条目**。
- 如果已有部署使用自定义真实 IP 头，应在 Caddy 的管理路径中将已可信解析的真实客户端地址映射为上述标准头，让适配器和 Sub2API 得到一致结果。不要直接用 CDN 节点地址覆盖真实 IP。

JWT 含 `bnd` 时，适配器会先检查明显的上下文不匹配，返回 `sub2api_context_mismatch`，避免继续发送必然不匹配的身份请求；这项预检不是签名验证或管理员授权。实际权限仍由在线 `/auth/me` 决定。各部署的代理与安全配置不同，需核对两端 IP 解析一致性；出现此错误应修正代理信任与转发，不建议关闭会话绑定。详细源码证据见 [协议记录](docs/protocol-verification.md#会话绑定与代理契约)。

### 4. 使用管理页面

页面提供累计请求、成功率、耗时、Token、近 24 小时趋势、密钥状态和最近调用。按密钥或结果筛选，每页 20 条。选择拒答记录查看上游请求 ID、受影响的分类、拒答标记和用量状态。累计失败仍包含拒答。页面不展示已保存的真实 Key 或尾号、提示词、拒答理由或响应正文。

每 10 秒自动刷新，可暂停或手动刷新；页面隐藏时停止轮询。主题读取 Sub2API 传入的 `theme=light|dark`，独立打开时按浏览器偏好选择。新增、改名、启停、删除会在线生效，**仅影响后续新请求，已发出的在途请求可以完成**。删除须确认；上游 401 后可显式“重新启用”，但这不会修复真实的无效 Key 或项目权限。

`SUB2API_BASE_URL` 留空时，管理页面及管理 API 返回 404。保留 `DATA_DIR=/data` 即仍使用同一个持久化池；关闭管理页面不会退回环境变量或让被删除的 Key 复活。“结束管理”只清除适配器当前页面的登录信息，不退出 Sub2API。

## 三、环境变量

| 环境变量 | 默认值 | 含义与校验 |
|---|---|---|
| `LISTEN_ADDR` | `:8080` | HTTP 监听地址 |
| `OPENAI_BASE_URL` | `https://api.openai.com/v1` | HTTP(S) 绝对地址，路径以 `/v1` 结尾；可含前置路径，例如 `/api/v1` |
| `OPENAI_API_KEY` | 无 | 单 Key 首次导入配置，与 `OPENAI_API_KEYS` 不能同时非空；已有状态文件后不覆盖池 |
| `OPENAI_API_KEYS` | 无 | 首次导入的 JSON 字符串数组，非空时含 1–128 个不同 Key；均与适配器密钥不同 |
| `OPENAI_KEY_COOLDOWN_MS` | `60000` | 429 缺少有效未来 `Retry-After` 时的回退冷却时长，范围 `1000–3600000` 毫秒 |
| `OPENAI_MODEL` | `gpt-6-luna` | 允许调用的唯一模型；客户端省略 model 时使用此值 |
| `ADAPTER_API_KEY` | 无 | 必填，与所有上游密钥不同，不含空白 |
| `SUB2API_BASE_URL` | 程序默认空，模板 `http://sub2api:8080` | 非空启用管理页面/API；固定 Sub2API 站点根地址，不追加 `/api/v1`，不允许凭据/query/fragment；空值关闭管理 |
| `SUB2API_AUTH_TIMEOUT_MS` | `3000` | 在线身份验证超时，范围 `100–10000` 毫秒；独立于 OpenAI 审计超时 |
| `SUB2API_TRUSTED_PROXIES` | loopback、RFC1918、IPv6 ULA | 允许向适配器提供原客户端 IP 头的直接代理来源，逗号分隔 IP/CIDR；可收窄为 Caddy 来源，`none` 表示不采信转发头 |
| `DATA_DIR` | Compose 为 `/data` | 专用持久化目录；非空时即启用持久化，与管理开关独立。启用管理但未配置目录时也使用 `/data`；必须是绝对路径且不能为根目录 |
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
| `ADAPTER_IMAGE` | `ghcr.io/coderdoubleflower/decisionadaptor:latest` | 默认跟随正式版，也可以指定版本标签或镜像摘要 |
| `ADAPTER_ADMIN_PORT` | `18080` | Compose 映射到宿主机 `127.0.0.1` 的端口；修改后同步调整主机 Caddy upstream |

支持 Go 标准代理环境变量及其小写形式；大写优先。程序在启动时检查配置，非法配置直接退出。`OPENAI_BASE_URL` 禁止 URL 内凭据、query 和 fragment；末尾斜杠会规范化。不允许请求调用者覆盖上游地址或上游鉴权。

增大 `TIMEOUT_MS` 时，应同时调整 Sub2API 审计超时。程序收到 SIGTERM/SIGINT 后最多等待 `TIMEOUT_MS + 5 秒` 完成在途请求；Compose 的默认 `stop_grace_period: 15s` 对应默认配置，增大超时后也应相应增大停止宽限时间。

如修改 `LISTEN_ADDR` 的端口，需要同步修改 Sub2API 的 Base URL、Compose 的 `expose` 和端口映射的容器端口。健康检查会读取 `LISTEN_ADDR`，使用本地地址，不调用 OpenAI，也不使用出站代理。

### 上游 Key 的选择与恢复

适配器最初选择池中的第一个可用 Key，并持续使用它。首次导入按环境变量顺序，在线新增的 Key 追加到列表。只有当前 Key 被停用、删除、认证失败或处于冷却期，后续请求才按列表顺序循环寻找下一个可用 Key。旧 Key 冷却结束后不会抢占仍然正常的当前 Key；等当前 Key 也不可用时，才继续循环查找。

这是按可用性的故障切换，不会按每次请求轮换，也不保证各 Key 均摊调用。无论有多少 Key，**每个审计请求最多发起一次上游 HTTP 调用**。当前调用失败会如实返回错误，换 Key 发生在后续请求，不在同一请求内自动重试。

| 上游结果 | 对当前 Key 的处理 | 当前请求返回 |
|---|---|---|
| 401 | 标记 `auth_failed`，直到显式重新启用或进程重启；先检查并修正失效密钥 | 502 |
| 403 | 固定冷却 10 分钟 | 502 |
| 429，含有效且指向未来的 `Retry-After` | 冷却到指定时间，优先于默认值，允许长于默认冷却 | 429 |
| 429，缺少/无效/已到期的 `Retry-After` | 按 `OPENAI_KEY_COOLDOWN_MS` 冷却 | 429 |
| 上游 HTTP 200，响应明确拒答 | 保持当前 Key 的状态 | 400 `upstream_refusal` |
| 网络错误、超时、上游 5xx 或其他错误 | 不因该错误禁用或冷却 Key，后续请求仍可使用它 | 按错误类型返回 502/504 等 |

`Retry-After` 支持有效的正整数秒数或未来的 HTTP 日期。全部 Key 均不可用或池为空时，适配器不调用上游，直接返回 503，错误码为 `upstream_keys_unavailable`。如果还存在等待冷却结束的可启用 Key，响应包含距最早恢复时间的 `Retry-After` 秒数；空池、全部手动停用或全部因 401 失效时，不提供恢复时间。

**手动停用、删除、名称和 Key 列表会持久化；401 认证失败及 403/429 冷却只保存在内存。** 重启会清除运行时认证失败和冷却，但不会撤销手动停用或恢复已删除 Key；显式启用也会清除该 Key 的运行时故障状态。状态清除不代表真实权限、额度或网络已经恢复。

修改 `.env` 中的 Sub2API 地址、可信代理、上游地址、模型等进程配置后，执行 `docker compose up -d` 重新创建容器；仅执行 `docker restart` 不会加载新的 `.env`。已有持久化池的 Key 列表应通过管理页面修改，不通过改变上游 Key 环境变量覆盖。

Sub2API 还管理它配置的本地审计密钥 `ADAPTER_API_KEY`。核验版本收到 400 时不新增冻结并停止当前重试，收到 429 时冻结 1 分钟，收到 502 时冻结 10 秒。上游认证或权限失败仍映射为 502，因此即便适配器池中已有其他可用 Key，Sub2API 也可能暂时无法发起新审计。将重试次数设为 0 不会关闭冻结机制。[冻结逻辑与时长依据](docs/protocol-verification.md#sub2api-对适配器-key-的冻结)

OpenAI 的请求/Token 限额按组织和项目等层级执行。同一组织或项目中的多个 Key 仍共享对应层级的限制，增加 Key 不会把共享限额按 Key 数倍增。[官方限额说明](https://developers.openai.com/api/docs/guides/rate-limits#how-do-these-rate-limits-work)

## 四、接口和转换规则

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
- v0.4 仍只接受 `noul` 及字符串 `instructions`。不支持 `choice`、`score`、`criteria` 等扩展；不支持的字段明确报错，避免静默丢失规则。
- 指定的模型与 `OPENAI_MODEL` 不一致时返回 400，不静默替换。
- 省略 `model` 时使用配置值；显式传空字符串或 null 会报错。重复 JSON 对象键、无效 UTF-8 及未配对的 Unicode 转义也会被拒绝，避免静默覆盖字段或改写文本。
- 按上游 `answer.name` 匹配结果，不依赖答案数组顺序。
- `probability` 原样映射为 `noul`，0 和 1 都合法；不计算阈值、不归一化。
- 保留上游返回的真实 `model`，映射 `usage.input_tokens` 和 `usage.output_tokens`。

概率使用 `json.Number` 保留原始数字表示，不进行浮点舍入。上游未提供 `usage` 或将其设为 null 时，计数返回 0；这只影响用量统计，不放宽答案完整性校验。提供的 Token 计数必须是非负整数。缓存读写计数进入日志和管理调用元数据，不扩展 Sub2API 响应字段。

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

- 对结构合法的上游响应，答案类型为 `"refusal"`，或 `refusal` 字段为非空白字符串或布尔值 `true` 时，适配器返回 400 `upstream_refusal`。响应顶层也可以用 `refusal` 表示整单拒答，这时允许省略答案列表。
- 对 `predicate` 答案，缺少 `refusal` 或值为 `null`、空字符串、全空白字符串、布尔值 `false` 时，仍须验证答案名称、类型和概率。空字段不会使缺失或非法的概率通过校验。
- 上游返回缺失、重复、未知或空名称的答案，或者答案类型、概率、模型、JSON 结构等不合法时，适配器返回协议错误。任何审核失败都不会补零或返回部分评分。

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
| 客户端 JSON、字段、模型或问题类型不合法 | 400 |
| 上游 HTTP 200，明确拒答，`upstream_refusal` | 400 |
| 适配器鉴权失败 | 401 |
| HTTP 方法错误 | 405 |
| 请求体过大 | 413 |
| 上游限流 | 429 |
| 上游认证/权限错误、连接错误、无效响应或重定向 | 502 |
| 本地并发达到上限 | 503 |
| 全部上游 Key 被禁用或仍在冷却，`upstream_keys_unavailable` | 503 |
| 上游请求超时 | 504 |

合法的上游 429 `Retry-After` 可转发。Key 池不可用时的 `Retry-After` 根据最早可恢复的 Key 计算；没有可恢复的冷却项时不生成恢复时间。上游错误正文不会原样返回或写入日志。

### 管理 REST API

所有 `/admin/api/*` 请求都需要 `Authorization: Bearer <Sub2API access token>`，每次都实时验证 active 管理员，无授权缓存；`ADAPTER_API_KEY`、旧管理密钥和 URL 参数不能替代它。写请求使用 `Content-Type: application/json`，最大 32 KiB，拒绝未知字段、重复字段、null 及非法 JSON。管理 API 关闭时统一返回 404。

| 方法与内部路径 | 请求体 | 成功结果 |
| --- | --- | --- |
| `GET /admin/api/state` | 无 | 200；顶层为 `version`、`model`、`selection_mode`、`keys`、`totals`、`recent`、`buckets`、保存状态等，没有 `data` envelope |
| `POST /admin/api/keys` | `{"name":"审核项目 A","key":"真实上游Key"}` | 201；返回不含密钥内容的 KeyView |
| `PATCH /admin/api/keys/{id}` | `{"name":"新名称"}` 或 `{"enabled":false}`；可同时提供 | 200；返回更新后的 KeyView；显式 `enabled:true` 可清除 401/冷却状态 |
| `DELETE /admin/api/keys/{id}` | 无 | 204；删除后不再供新请求选择 |

KeyView 提供 ID、名称、enabled、状态、current、冷却截止时间、创建/更新时间及统计，永不包含真实 Key 或尾号。`current`/`active_key_id` 表示当前或最近选中项，不能单凭它认定 Key 可用；须同时检查状态。全部 Key 共用同一个上游地址、模型和出站代理，最多 128 把。

管理错误沿用 `{ "error": { "code", "message", "type" } }`：过期或无效登录为 401 `invalid_sub2api_token`，上下文不匹配为 401 `sub2api_context_mismatch`，普通用户为 403 `sub2api_admin_required`，身份服务不可用为 503 `sub2api_auth_unavailable`。重复上游密钥仍为 409 `duplicate_key`，数量上限为 409 `key_limit`，无效字段为 400，保存失败为 503 `persistence_failed`。管理页面按固定代码显示中文，不反射身份服务或上游的任意错误正文。接口实现见 [admin.go](internal/server/admin.go) 和 [状态类型](internal/keyring/types.go)。

## 五、连通性测试

最方便的方法是在 Sub2API 中使用审计 API Key 测试。它会发送真实审计请求；不提供自定义测试文本时，核验版本使用 `hello`，仍会审计整组类别。该操作与 `/healthz` 不同，会调用上游并可能计费。

使用多个上游 Key 时，该测试仅验证这次选中的当前 Key，不会遍历整个 Key 池；一次成功不代表其余 Key 都已验证。可结合管理页面和日志中的稳定 Key ID 确认实际使用了哪一把。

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
| 400 `upstream_refusal` | 进入管理页面的调用详情查看拒答来源、分类和上游请求 ID。它表示没有完整评分，无法据此认定输入违规。 |
| 401 | Sub2API 填的是 `ADAPTER_API_KEY`，且与适配器配置一致 |
| 502 且日志上游状态 401/403 | 根据 `key_1`、`key_2` ID 检查相应密钥/项目权限；401 可在修复后显式重新启用，403 冷却 10 分钟 |
| 502 响应校验失败 | 检查 Decisions 响应中是否有缺失或非法的模型、答案、概率等字段。旧版的 502 `upstream_refusal` 记录保留原状态码。 |
| 429 | 对应 Key 已冷却，查看 `Retry-After` 或默认冷却配置；当前请求不会自动换 Key 重试 |
| 503，`upstream_keys_unavailable` | 池可能为空、全部手动停用、401 失败或冷却；有 `Retry-After` 时等待最早恢复，否则检查管理页面 |
| 503，其他错误码 | 检查是否本地并发达到上限，结合上游承载能力调整并发和 Sub2API 调度 |
| 改了 `.env` 仍使用旧 Key | 已有 `state.json` 后，Key 环境变量仅作为历史首次导入配置；请在管理页面修改池。其他进程配置变更仍需 `docker compose up -d` |
| 管理页/API 404 | 检查 `SUB2API_BASE_URL` 是否非空、容器是否已重新创建，以及 Caddy 去前缀后是否指向 `/admin/` |
| 管理页提示从 Sub2API 进入 | 从管理员自定义菜单打开；直接刷新已清理 URL 的页面不会恢复令牌 |
| 管理页 401 `invalid_sub2api_token` | 登录可能过期或无效，重新登录 Sub2API 并重新打开菜单；不要输入旧管理密钥 |
| 管理页 401 `sub2api_context_mismatch` | 核对真实客户端 IP、原 User-Agent、适配器可信代理范围及 Sub2API 的代理信任设置 |
| 管理页 403 | 当前账号必须是 active 管理员；仅将菜单设为管理员可见不能赋予管理员权限 |
| 管理页 503 `sub2api_auth_unavailable` | 适配器能否访问固定 `SUB2API_BASE_URL/api/v1/auth/me`、地址是否误带 `/api/v1`、身份超时是否合适 |
| 管理页无法嵌入 | 使用同源完整 HTTPS URL，检查页面响应是否被额外加上 `X-Frame-Options: DENY` 或冲突 CSP |
| 新增/启停提示保存失败 | 检查 `/data` 的可写数据卷、UID/GID 65532、目录 0700 和磁盘空间；先确认保存状态，再重复操作 |
| 重启后找不到后台添加的 Key | 是否仍挂载原来的数据卷、使用相同 Compose 项目/目录，是否误删卷或更改 `DATA_DIR` |
| 504 | 上游网络、出站代理、延迟及两端超时配置 |
| healthcheck 正常但审计失败 | 健康检查只检测本地服务，继续执行真实审计测试 |

## 六、日志、数据和可靠性

通过以下命令查看日志：

```bash
docker compose logs --tail=100 decisions-adapter
docker compose logs -f decisions-adapter
```

日志和管理页面的调用详情包含两侧请求 ID、耗时、状态码、配置模型、问题数、请求字节数、Token 用量和固定错误代码。上游 Key 只以 `key_1`、`key_2` 等稳定 ID 及状态标识，不记录 Key 本身或末尾片段。v0.4.1 默认记录下列诊断元数据，不用开启 debug。

| 字段 | 含义 |
| --- | --- |
| `upstream_request_id` | 上游返回且通过安全检查的请求 ID，未提供或未通过检查时为空 |
| `answered_count` / `refusal_count` | 已获得有效评分的题数 / 明确拒答的题数。整单拒答不推算题数 |
| `diagnostics` | 最多 16 条诊断，优先保留拒答。分类仅展示标准名，其他问题记为 `custom`，顶层拒答记为 `response` |
| `usage_status` | `reported` 表示已取得有效用量，`missing` 表示缺失，`invalid` 表示未通过校验。未取得有效用量时不能从 0 推断没有消耗 |

有诊断时，JSON 日志的 `diagnostics` 数组每项含 `category`、触发来源 `source`（`type` 或 `field`）、`field_type`、`field_empty`、`has_probability` 和 `refused`。`has_probability` 仅表示响应中有该字段。兼容空字段且评分合法时可能出现 `refused: false` 的诊断。上游 HTTP 200 中有效的用量也会在审计失败时计入统计。历史记录不会回填诊断或此前漏记的用量。

不记录 API Key、敏感请求头、原始文本、审计规则全文或可能回显输入的上游错误正文。上游返回的模型字段在响应中保留；日志使用配置模型，避免把不受信任的上游字符串直接写入日志。

### 保存什么，不保存什么

`DATA_DIR` 非空时，`state.json` 保存真实上游 Key、名称、手动 enabled 状态、累计统计、有限调用元数据和小时汇总。**该文件含有可使用的真实密钥，不是仅含哈希的索引，也未做应用层加密。** 数据目录权限为 `0700`，状态文件及锁文件为 `0600`；请限制主机/卷及备份访问权限，不要将其上传到代码仓库或公开工单。

| 数据 | 保存范围与时机 |
| --- | --- |
| Key 列表、名称、手动启停、删除 | 管理变更原子替换状态文件后在线生效 |
| 累计总量与当前 Key 的累计统计 | 不因最近记录过期而归零，随数据文件保存 |
| 最近调用 | 最多 500 条，且最长保留 7 天；只含调用元数据 |
| 小时汇总 | 最多 168 个小时；页面展示最近 24 个小时 |
| 上游 401 失败状态、403/429 冷却 | 仅运行时；重启或显式重新启用后清除 |

**收到的审计文本和问题指令仍会发送到 `OPENAI_BASE_URL` 指定的服务**，默认是 OpenAI。其处理、保留和费用按所使用服务与账号设置执行。Sub2API 自己的审计日志与保留设置独立于适配器。

统计在内存更新后每 5 秒批量保存，优雅退出时再次保存；崩溃或断电可能丢失最后几秒尚未写入的统计。管理 CRUD 在原子文件替换前失败时不提交变更；若文件替换已经完成、但目录同步未能确认，会保留已提交结果并显示 `state_durability_uncertain`，后台继续尝试保存。页面出现持久化异常时，应先刷新确认当前结果，不要假定变更必定成功或必定失败。实现与测试见 [Key 管理器](internal/keyring/manager.go) 和 [持久化实现](internal/keyring/persistence.go)。

### 备份数据卷

升级、迁移前先备份 `.env`、Compose 和状态文件。以下命令适用于 Linux 主机上的默认部署，以 root 身份在原 Compose 目录执行。会短暂停止服务，使用 [`docker cp -a`](https://docs.docker.com/reference/cli/docker/container/cp/) 保留状态文件的 UID/GID。0.2 或更早版本没有数据卷，只需备份配置和旧镜像。

```bash
BACKUP_DIR="$(mktemp -d ../decisionadaptor-backup.XXXXXXXX)"
(
  set -eu
  umask 077
  test -n "$BACKUP_DIR"
  mkdir "$BACKUP_DIR/data"
  cp .env "$BACKUP_DIR/env"
  cp docker-compose.yml "$BACKUP_DIR/docker-compose.yml"
  docker compose stop decisions-adapter
  trap 'docker compose start decisions-adapter' EXIT
  docker cp -a decisions-adapter:/data/state.json "$BACKUP_DIR/data/state.json"
  test -s "$BACKUP_DIR/data/state.json"
  printf '备份目录 %s\n' "$BACKUP_DIR"
)
```

备份中含真实密钥，应保存在受保护的位置。恢复时停止服务，将备份的数据文件恢复到同一个专用卷，保证目录 UID/GID 为 `65532:65532`、权限 `0700`，状态文件为 `0600`，再启动。不要在服务运行中手动编辑状态文件。Docker named volume 的实际名称带 Compose 项目前缀，移动部署目录或更改项目名时应确认仍引用原来的卷。

升级和回滚都保留数据卷，**不要执行 `docker compose down -v`**；该命令会删除 Compose 数据卷，导致后台管理的密钥和统计丢失。

网络侧复用一个 HTTP Client 和 Transport，支持连接池、Keep-Alive、HTTP/2、标准环境代理及正常 TLS 验证。客户端取消会传递给上游。服务限制并发及双向消息体大小，拒绝重定向，并支持优雅关闭。v0.4 保持按可用性选择 Key，仍不做内部重试、结果缓存或分块；Sub2API 自己配置的重试是新的审计请求，仍可能重复触发付费调用。

## 七、升级与回滚

**日常更新请直接看[升级镜像](#升级镜像)。** 以下各节记录旧版迁移要求。从 0.4.0 或更早版本直接升级到新稳定版时，也要先核对数据卷备份和登录配置。

### 从 0.4.0 升级到当前稳定版

先按[备份数据卷](#备份数据卷)保存配置和旧版 `state.json`，记下备份目录。**v0.4.1 能读取旧记录，v0.4.0 会拒绝含新增字段的状态文件。** 恢复旧镜像前须先恢复对应备份。备份未成功时先排查原因。

在现有 `.env` 中仅更新 `ADAPTER_IMAGE=ghcr.io/coderdoubleflower/decisionadaptor:latest`，保留现有项目、网络、Caddy 路径和数据卷，无需重新导入上游 Key。确认版本已发布后执行以下命令。

```bash
docker compose up -d --pull always --no-build decisions-adapter
docker compose exec -T decisions-adapter /adapter healthcheck
```

从 Sub2API 管理菜单重新打开页面，检查版本和 Key 列表。只有升级后新发生的拒答才应显示 400 和诊断信息。旧版已触发的入口 Key 冻结由 Sub2API 自己到期解除。

### 从 0.3.0 升级到当前稳定版

保留现有 `.env`、Compose 项目和 `adapter-data` 数据卷，先按上一章备份配置与数据。新版本能读取已有状态，无需重新导入 OpenAI Key。

1. 从已有 `.env` 删除旧 `ADMIN_API_KEY`。v0.4 不再识别它，也不会要求用户输入新的管理密码。
2. 将 `ADAPTER_IMAGE` 改为 `ghcr.io/coderdoubleflower/decisionadaptor:latest`。
3. 加入适配器可访问的 `SUB2API_BASE_URL` 与身份超时。保留原 `ADAPTER_API_KEY`、`DATA_DIR`、网络、模型、上游地址和代理配置。
4. 核对前文的真实客户端 IP/UA 转发与可信代理条件。已有正确的 Caddy 同源路径与管理员菜单可以继续使用。

```dotenv
ADAPTER_IMAGE=ghcr.io/coderdoubleflower/decisionadaptor:latest
SUB2API_BASE_URL=http://sub2api:8080
SUB2API_AUTH_TIMEOUT_MS=3000
DATA_DIR=/data
```

`SUB2API_TRUSTED_PROXIES` 缺省时使用 loopback、RFC1918 和 ULA 范围，也可以按实际 Caddy 来源收窄。确认发布产物可用后执行：

```bash
docker image tag "$(docker inspect --format '{{.Image}}' decisions-adapter)" decisionadaptor:rollback
docker compose up -d --pull always --no-build decisions-adapter
docker compose exec -T decisions-adapter /adapter healthcheck
docker compose logs --tail=100 decisions-adapter
```

然后从已登录的 Sub2API 管理员自定义菜单重新打开页面，确认无需额外密码、原 Key 列表和统计仍在，再执行一次审计测试。旧页面若仍显示密码框，应从父页面重新打开以加载新资源。首次验证遇到 `sub2api_context_mismatch` 时先修正代理上下文，不要通过关闭会话绑定来绕过。

### 从 0.2.0 或更早版本升级

这些版本还没有管理数据卷。先备份当前 `.env`、Compose 和镜像，再下载最新正式版的 Compose，它包含专用卷和本机端口映射：

```bash
cp .env .env.before-0.4
cp docker-compose.yml docker-compose.yml.before-0.4
chmod 600 .env.before-0.4
curl --fail --location --output docker-compose.yml \
  https://github.com/CoderDoubleflower/DecisionAdaptor/releases/latest/download/docker-compose.yml
```

不要下载新模板覆盖 `.env` 中的真实凭据。在原配置中加入上述 Sub2API 登录配置与 `DATA_DIR=/data`，保留原单/多 Key 环境变量作为首次导入种子，以及原 `ADAPTER_API_KEY`、网络、模型和代理。首次启动会创建状态文件并导入；以后以数据卷中的列表为准，包括主动清空后的空池。按上一节拉取启动，再配置 Caddy 子路径与管理员自定义菜单。

若暂不启用页面，令 `SUB2API_BASE_URL` 为空即可；保留 `DATA_DIR=/data` 仍会保存池和统计。所有配置变更通过 `docker compose up -d` 重新创建容器，不能只执行 `docker restart`。

### 升级镜像

从 v0.4.2 起，正式版默认使用 `latest`。如果现有 `.env` 还写着版本号，只需要把这一项改一次，原有的 Compose 文件可以继续使用。

```dotenv
ADAPTER_IMAGE=ghcr.io/coderdoubleflower/decisionadaptor:latest
```

发布新版本不会自动替换服务器上的容器。需要更新时，在当前部署目录运行以下命令。Compose 会拉取镜像，镜像有变化时更新容器，继续使用原来的数据卷。

```bash
docker compose up -d --pull always --no-build decisions-adapter
```

核对正在运行的版本。若调整过管理端口，请将 `18080` 替换成实际端口。

```bash
curl -fsS http://127.0.0.1:18080/version
```

如果希望固定版本，可将 `ADAPTER_IMAGE` 设为完整版本标签或 [Release](https://github.com/CoderDoubleflower/DecisionAdaptor/releases) 中的镜像摘要。若新版本涉及配置或数据格式迁移，请按发布说明操作。

### 保留回滚版本

需要保留旧版本时，先按上一章[备份配置和数据卷](#备份数据卷)，在拉取前为当前镜像另设本机标签。

```bash
docker image tag "$(docker inspect --format '{{.Image}}' decisions-adapter)" decisionadaptor:rollback
```

如备份中的 `ADAPTER_IMAGE` 使用 `latest`，回滚时还需指定旧版本的标签、摘要或 `decisionadaptor:rollback`。只恢复原来的 `.env` 仍会跟随最新正式版。

### 回滚镜像

**从 0.4.1 或更高版本回退至 0.4.0 或 0.3.0** 时，要匹配旧版的[严格字段检查](https://github.com/CoderDoubleflower/DecisionAdaptor/blob/v0.4.0/internal/keyring/persistence.go#L83-L94)。恢复备份会撤销备份之后的密钥和统计变更，包括可能重新启用期间已停用或删除的 Key。先核对变更，另存当前状态，再恢复目标版本的备份。以下示例适用于上文的默认 root 部署，在原目录执行，将目录名换成实际值。

```bash
(
  set -eu
  umask 077
  OLD_BACKUP=../decisionadaptor-backup.XXXXXXXX
  test -s "$OLD_BACKUP/data/state.json"
  test -s "$OLD_BACKUP/env"
  test -s "$OLD_BACKUP/docker-compose.yml"
  docker compose stop decisions-adapter
  docker cp -a "$OLD_BACKUP/data/state.json" decisions-adapter:/data/state.json
  cp "$OLD_BACKUP/env" .env
  chmod 600 .env
  cp "$OLD_BACKUP/docker-compose.yml" docker-compose.yml
  docker compose up -d --no-build decisions-adapter
  docker compose exec -T decisions-adapter /adapter healthcheck
)
```

恢复的配置应固定目标版本的镜像。回滚到 0.3.0 会恢复独立管理密钥登录，需要原 `ADMIN_API_KEY`，该版本不使用 `SUB2API_BASE_URL` 自动登录。仅在 0.3.0 与 0.4.0 之间切换时，状态格式兼容。

如目标版本已在本地标记为 `decisionadaptor:rollback`，也可在恢复兼容的状态文件及配置后，将 `.env` 中的 `ADAPTER_IMAGE` 改为 `decisionadaptor:rollback`，再执行下列命令。

```bash
docker compose up -d --no-build --pull never
docker compose exec -T decisions-adapter /adapter healthcheck
```

**回滚到 0.2.0 时，该版本不读取 0.3 的数据卷。** 必须在 `.env` 中重新填写有效的 `OPENAI_API_KEY` 单 Key，或 `OPENAI_API_KEYS` 多 Key 数组，两者不能同时非空。后台新增的 Key 不会自动导出到旧配置；应使用自己安全保管的原 Key。0.2 没有管理页面，Caddy 对应路径不再提供管理功能。

回滚到 0.1.0 时只识别 `OPENAI_API_KEY`，必须恢复单 Key 配置。所有回滚都保持 Sub2API 与适配器的 `ADAPTER_API_KEY` 一致，并保留 0.3 数据卷，不运行删卷命令；以后恢复 0.3 时会重新使用该卷中保存的列表。

确认配置与状态文件均兼容后，也可以改回已知可用的旧版本标签或 digest，再拉取和启动。

```bash
docker compose pull
docker compose up -d
```

### 镜像访问

镜像地址为 `ghcr.io/coderdoubleflower/decisionadaptor`。如拉取时出现访问权限错误，先确认 Release 对应的镜像已发布、网络可访问 GHCR，以及包的可见性。私有包需要部署主机先使用有读取权限的账号登录 GHCR。

## 八、开发、CI 和发布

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

测试通过 `testing` / `httptest` 覆盖请求转换、答案完整性、0/1 概率、鉴权隔离、取消/超时、上游错误、并发限制、体积限制、拒绝重定向、Key 可用性切换、冷却/禁用及日志脱敏。管理测试覆盖动态 Key 与在途请求、持久化/空池恢复、写入失败、统计保留和敏感字段隔离；v0.4 还覆盖 Sub2API 在线鉴权、普通用户拒绝、失效令牌、代理上下文与自动进入流程。它们不会调用付费 OpenAI API；具体执行结果以对应提交的 CI 记录为准。前端设计与交互验收范围见 [管理页面设计记录](docs/admin-design.md)。

CI 在分支提交和 PR 上运行 Go 1.26/1.27 测试、race、vet、格式检查、Compose 校验、amd64 镜像构建/健康检查以及 arm64 镜像构建。容器镜像大小写入 CI 摘要；20 MB 是目标，实际以构建产物为准。

### 版本发布

发布工作流在推送 `v*` 版本标签，或创建/推送 `release/v*` 发布分支后运行，先复用 CI，再：

1. 提供可单独下载的 `docker-compose.yml` 和 `env.example` 部署文件，同时生成完整源码压缩包、两个架构的 Linux 二进制压缩包及 SHA256 校验文件。
2. 构建并发布双架构 GHCR 镜像。
3. 创建 GitHub Release，附产物及镜像 digest。
4. 稳定版本提供完整版本、主次版本和 `latest` 标签，下载的 `env.example` 使用 `latest`。预发布版本的模板固定到对应预发布标签，不覆盖稳定 `latest`。

仓库维护者确认版本已准备好后，可执行例如：

```bash
git tag v0.4.2
git push origin v0.4.2
```

也可以从准备好的提交创建 `release/v0.4.2` 发布分支。工作流会使用该提交构建镜像，并在创建 Release 时生成对应的 `v0.4.2` 标签；如果标签已存在，分支发布会停止，避免重复发布该版本。

以上操作会触发实际发布；仅创建源码或推送普通分支不会发布镜像。工作流使用仓库的 `GITHUB_TOKEN`，不需要把 OpenAI API Key 放到 GitHub Secrets 中。

## v0.4 边界

本版本支持文本内容审计、上游 Key 可用性切换、复用 Sub2API 管理员登录的 Web 页面和本地 JSON 状态持久化。适配器不建立自己的多用户账号或密码体系，不负责 Sub2API access token 续期；它也不提供金额计费、审核规则管理、结果缓存、图片审计或 `/v1/chat/completions`、`/v1/moderations`、`/v1/responses`。多个 Key 共用同一个上游地址、模型和出站代理，不涉及模型路由或不同网关调度。Sub2API 当前 TypeSafe 审计链路仅发送文本；适配器不从模型转发链路补取图片。

## 许可证

[MIT](LICENSE)。协议转换参考及许可声明见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)。
