# DecisionAdaptor

DecisionAdaptor 将 Sub2API 的 TypeSafe 内容审计请求转换为 OpenAI Decisions 请求，再把评分返回给 Sub2API。无需修改 Sub2API。

- 仅支持文本审计。规则、阈值和拦截策略由 Sub2API 管理。
- 支持多个 OpenAI Key。上游返回 401、403 或 429 时，若有其他可用 Key，当前审计会自动换 Key 再试一次。
- 可在 Sub2API 管理页查看调用记录和 Token 用量，添加、启停或删除 Key。

## 部署

准备好 Docker Compose v2 和支持 TypeSafe 的 Sub2API。首次部署只需下载两个配置文件。

```bash
mkdir -p decisions-adapter
cd decisions-adapter
base=https://github.com/CoderDoubleflower/DecisionAdaptor/releases/latest/download
curl -fsSL "$base/docker-compose.yml" -o docker-compose.yml
test -e .env || curl -fsSL "$base/env.example" -o .env
chmod 600 .env
```

编辑 `.env`（[配置模板](.env.example)），填写以下几项。

| 变量 | 填写方式 |
| --- | --- |
| `SUB2API_NETWORK` | Sub2API 容器所在的 Docker 网络名，例如 `sub2api_default` |
| `ADAPTER_API_KEY` | 用 `openssl rand -hex 32` 生成独立密钥，供 Sub2API 调用适配器 |
| `OPENAI_API_KEY` | 填一个可调用 Decisions 的 OpenAI Key。使用多个 Key 时留空，改填 `OPENAI_API_KEYS='["key-1","key-2"]'` |
| `SUB2API_BASE_URL` | 管理页验证登录用的站点根地址，默认 `http://sub2api:8080`。留空可关闭管理页 |

默认只在首次启动时从 `.env` 导入 OpenAI Key，之后通过管理页修改。

首次启动和后续升级都在部署目录执行以下命令，直接拉取 `latest` 正式版镜像，无需本地构建。

```bash
docker compose up -d --pull always --no-build decisions-adapter
```

## 用法

### 配置内容审计

在 Sub2API 后台打开「内容审计」，按下表填写并执行 API Key 测试。

| 配置项 | 值 |
| --- | --- |
| 审计引擎 | TypeSafe AI |
| Base URL | `http://decisions-adapter:8080`，Sub2API 会自动追加 `/v1/systemone` |
| 模型 | `gpt-6-luna`，与 `OPENAI_MODEL` 保持一致 |
| API Key | 只填 `ADAPTER_API_KEY` 的值，OpenAI Key 留在适配器中 |
| 建议初始设置 | 直连，超时 `10000 ms`，先用异步观察模式 |

### 接入管理页（可选）

如果 Caddy 运行在宿主机，将以下片段加入 Sub2API 的站点块并重载配置。

```caddyfile
@decision_admin path /decision-adaptor/admin /decision-adaptor/admin/*
log_skip @decision_admin
handle @decision_admin {
    uri strip_prefix /decision-adaptor
    reverse_proxy 127.0.0.1:18080
}
```

在 Sub2API 添加**仅管理员可见**的自定义页面，填写完整地址 `https://sub2api.example.com/decision-adaptor/admin/`，将示例域名换成 Sub2API 的实际域名。

从菜单进入时自动验证管理员身份，无需额外密码。请避免在代理日志中记录该页面的登录参数。

<a name="六日志数据和可靠性"></a>
<a name="备份数据卷"></a>

### 日常维护

- 升级前备份 `.env` 和 `adapter-data` 数据卷，保留密钥与统计。回滚时使用对应版本的备份。
- 调用失败时，运行 `docker compose logs --tail=50 decisions-adapter` 查看 `request_id` 和 `error_code`。
