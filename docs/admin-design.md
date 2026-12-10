# 管理页面设计记录

管理页面用于查看审计调用元数据，以及在线添加、命名、启用、停用和删除 OpenAI 密钥。它由 Go 服务内嵌的原生 HTML、CSS、JavaScript 提供，不依赖前端构建工具或第三方 CDN。

## 界面与信息层级

页面沿用 Sub2API 管理后台的使用方式：蓝色操作按钮、灰白背景、边框卡片、紧凑的统计与列表。深色主题使用相同的结构与语义颜色，不增加侧边导航或宣传区域。

从上到下依次为：

1. 页面标题、模型、版本、手动刷新和退出。
2. 最新读取时间、自动刷新状态，以及连接或持久化异常提示。
3. 累计请求、成功率、平均耗时和 Token 四项指标。
4. 最近 24 个整点小时的成功/失败请求量，包含当前未结束的小时。
5. 密钥列表与新增入口。
6. 支持密钥/结果筛选、每页 20 条的最近调用记录。

图表直接使用 API 返回的小时统计，空数据展示空状态。累计指标使用 `totals`，不会根据最近 500 条记录推算总量。耗时单位根据实际数值选择毫秒或秒；时间统一由浏览器本地时区格式化。

### 视觉变量

| 用途 | 浅色 | 深色 |
| --- | --- | --- |
| 页面背景 | `#f6f8fb` | `#101827` |
| 卡片背景 | `#ffffff` | `#172234` |
| 主要文字 | `#172033` | `#e7edf7` |
| 次要文字 | `#637087` | `#a0aec2` |
| 主色 | `#2563eb` | `#60a5fa` |
| 分隔线 | `#e4e9f1` | `#2d3b50` |

字体使用系统中文字体栈，包含 PingFang SC、Microsoft YaHei 和 Noto Sans CJK SC。调用 ID 使用系统等宽字体。状态同时展示颜色和文字，避免只用红绿区分。

宽屏使用四列指标与表格；760px 以下使用两列指标、密钥卡片和调用卡片。窄屏仍保留启停、删除、详情、筛选和分页入口。所有样式位于 `styles.css`，无内联 style、内联事件处理器或外部字体。

## 认证与嵌入边界

v0.4 复用 Sub2API 当前管理员登录，不提供额外管理密码输入框。初始状态卡片显示“正在验证管理员身份”，只有 `GET api/state` 成功且响应结构有效后才显示 dashboard。管理 API 的后端每次实时调用固定 `/api/v1/auth/me`，验证 active 管理员，不缓存授权结果；普通用户同样可能持有有效 JWT，不能仅检查 token 存在。

页面只在启动时捕获唯一的 `token`（1–8192 个可打印 ASCII 字符）和合法 `theme`，随后立即通过 `history.replaceState` 清理其余 query/hash。凭据仅保留在当前页面内存，不写入 sessionStorage/localStorage，不获取 refresh token，也不读取父窗口存储。唯一的旧存储操作是删除 v0.3 遗留的当前 pathname 对应管理凭据。后续请求使用相对 API 路径、Authorization Bearer、`credentials: omit`、`cache: no-store`、`redirect: error`、`referrerPolicy: no-referrer`。

| 状态 | 界面行为 |
| --- | --- |
| 首次验证中 | 状态卡片；dashboard 保持隐藏 |
| 缺失或格式无效的 token | 提示从 Sub2API 管理员自定义页面进入，不发送无效身份请求 |
| 401 登录失效或上下文不一致 | 停止轮询、清空 token 与管理数据，提示回 Sub2API 重新进入 |
| 403 普通用户 | 提示需要管理员权限，清空 token 与数据 |
| 503 身份服务不可用或首次网络故障 | 不显示管理数据，保留内存 token 供“重试验证” |
| 结束管理 | 仅清除适配器当前页面会话，不退出 Sub2API |

只有存在实际同源父窗口时才显示“从 Sub2API 重新打开”，用户点击后重新加载真实父页面；不信任 query 中的 src_url 作为跳转地址。独立刷新已经清理 URL 的页面没有 token，会显示进入指引。服务端固定身份源与每次授权检查是安全边界，前端状态和菜单可见性不能赋予权限。

### 与已核验 Sub2API 源码的关系

依据提交 `741c287a78c0d70dbfeaed0c7d2ee7a84f962495`：

- URL 模式自定义页自动附带当前 token、theme 等参数，见 [embedded-url.ts](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/frontend/src/utils/embedded-url.ts#L16-L45)。配置必须使用完整 URL。
- iframe 没有 sandbox，见 [iframe 标记](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/frontend/src/views/user/CustomPageView.vue#L96-L121)。本项目使用同源子路径和响应头约束嵌入。
- [computed URL](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/frontend/src/views/user/CustomPageView.vue#L245-L253)依赖 authStore.token；父页面[续期后更新 token](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/frontend/src/stores/auth.ts#L210-L223)，iframe 会重新带入新 token，因此适配器不自行续期。
- 主题变化同样通过 URL 更新，不依赖 postMessage，见 [主题监听](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/frontend/src/views/user/CustomPageView.vue#L424-L434)。
- 自定义页[路由](https://github.com/Wei-Shaw/sub2api/blob/741c287a78c0d70dbfeaed0c7d2ee7a84f962495/frontend/src/router/index.ts#L411-L420)仅要求已登录；管理员菜单可见性不能保护适配器 API，仍需后端 active admin 检查。

会话 IP/UA 绑定与代理信任条件详见 [协议核验记录](protocol-verification.md#会话绑定与代理契约)。不能假设所有 Caddy/CDN/自定义 IP 头部署天然具有一致的客户端上下文，也不应通过关闭绑定来掩盖配置错误。

## 操作与状态

密钥列表只展示服务端生成的 ID、用户命名、状态和统计，不显示已保存的密钥原文或尾号。

| 状态 | 呈现与可执行操作 |
| --- | --- |
| `ready` | 可用；若被标记为当前密钥，同时显示“当前使用” |
| `cooling_down` | 冷却中，显示可重新选择的时间；当前/最近选中标记显示“最近选择” |
| `disabled` | 已停用，可启用 |
| `auth_failed` | 上游认证失败，可显式重新启用 |
| `removed` | 已停用；调用记录仍可通过 ID 识别已移除的密钥 |

所有状态变化仅影响后续新请求，在途请求可以完成。界面不把“重新启用”描述为验证密钥成功，也不把健康检查描述为上游可用。

新增和编辑使用对话框；删除需要明确确认。提交期间禁用重复操作，关闭对话框会清空新增密钥输入框。Escape 可以关闭对话框，关闭后将焦点还给原操作按钮，若原按钮已被移除或禁用则返回对应列表标题。

后台数据每 10 秒读取一次，用户可暂停或手动刷新；页面隐藏后停止轮询，返回时可重新读取。刷新不重置筛选、分页和表单输入。键盘焦点位于调用记录操作按钮时，暂缓重绘该列表，待焦点离开再更新。

调用列表可单独筛选拒答。累计失败仍含拒答，历史拒答保留原状态码。详情包括两端请求 ID、状态码、耗时、Token、问题数、请求体大小和固定错误代码。新增的诊断可区分明确拒答与兼容字段，展示分类、来源、字段类型、是否为空和有效评分情况。缺失或无效的用量与真实零消耗分别呈现。页面不展示提示词、审核规则、请求头或上游响应正文。

连接失败时保留最后一次成功读取的数据，并显示更新时间与异常提示。持久化失败单独显示，避免将“页面读取成功”误认为“数据已落盘”。变更请求超时或断网时明确提示结果尚未确认，建议刷新后再操作，不自动重复写请求。

## 验收范围

前端静态检查包括 JavaScript 语法、无内联脚本/事件/样式、无 HTML 字符串注入、无 `localStorage`、无第三方资源、DOM ID 与事件绑定一致。动态验收应覆盖：

- 管理员自动进入、普通用户 403、失效 token 401、上下文不匹配、身份服务异常重试、直接刷新无 token、父页面更新 token 后重新验证。
- 同域子路径下的相对资源/API URL，以及 Sub2API 参数清理。
- 新增、改名、启停、认证失败后重新启用、删除和重复提交防护。
- 自动刷新期间保留编辑输入和键盘焦点，隐藏页面暂停读取。
- 空列表、筛选无结果、每页 20 条、完整调用详情。
- 网络错误与持久化异常反馈。
- 375px 和 1440px 的浅/深主题、无页面水平溢出、Escape 与焦点还原。

页面本身不引入模拟数据；测试夹具仅用于开发验收。
