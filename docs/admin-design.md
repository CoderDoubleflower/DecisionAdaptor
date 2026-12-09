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

**管理页面只使用独立的 `ADMIN_API_KEY`。** 它不调用 Sub2API 的身份接口，也不使用 Sub2API JWT、用户 ID、Cookie 或父页面存储中的登录信息。

成功调用 `GET api/state` 后，管理密钥保存在当前标签页的 `sessionStorage` 中，存储键包含页面 pathname；若浏览器拒绝该存储，则仅保留在当前 JavaScript 内存中。退出或任何管理请求返回 401 时，会清除已保存的管理密钥并返回登录页。管理密钥不进入 URL 或 `localStorage`。

页面只读取 `theme=light|dark` 查询参数，随后通过 `history.replaceState` 删除其他参数及 hash。服务端也会先执行同样的 URL 清理跳转。前端 API 请求统一使用：

- 相对路径，例如 `api/state`、`api/keys/<id>`。
- `Authorization: Bearer <ADMIN_API_KEY>`。
- `credentials: omit`、`cache: no-store`、`redirect: error` 和 `referrerPolicy: no-referrer`。

这使资源和接口能够在 `/admin/` 或经 Caddy 去掉前缀后的同域子路径运行。服务端的 CSP、Referrer-Policy、Cache-Control 和同源嵌入限制仍是必要的响应头；前端不是认证边界。服务端必须对每个管理 API 单独验证管理密钥。

### 与已核验 Sub2API 源码的关系

依据 Sub2API 提交 `87d122ded648e96a74bcdb1c5ab92fabd29cc1b5`：

- URL 模式的自定义页面会自动带上 `token`、`user_id`、`theme` 等参数，所以管理页面必须清除不需要的参数；见 [embedded-url.ts](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/frontend/src/utils/embedded-url.ts#L16-L45)。
- iframe 没有 `sandbox`；见 [CustomPageView.vue](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/frontend/src/views/user/CustomPageView.vue#L96-L121)。
- 自定义页面只接受完整 HTTP(S) URL，不能在菜单配置中只填写站点相对路径；见 [URL 验证](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/frontend/src/views/user/CustomPageView.vue#L245-L259)。
- 主题变化通过更新 `theme` 参数和 iframe URL 实现，并非 `postMessage`；见 [主题监听](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/frontend/src/views/user/CustomPageView.vue#L424-L434)。页面重新载入后，可以复用同路径标签页中已保存的独立管理密钥。
- 自定义菜单的 admin 可见性不能保护适配器的直接 URL；自定义页路由本身为 `requiresAuth: true`、`requiresAdmin: false`，见 [路由定义](https://github.com/Wei-Shaw/sub2api/blob/87d122ded648e96a74bcdb1c5ab92fabd29cc1b5/frontend/src/router/index.ts#L411-L420)。因此仍需独立后端认证。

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

调用详情包含请求 ID、适配器/上游状态码、时间、耗时、Token、问题数、请求体字节数和固定错误代码，不包含提示词、审核规则、请求头或上游响应正文。错误提示从固定代码翻译，不直接插入服务端任意 message。

连接失败时保留最后一次成功读取的数据，并显示更新时间与异常提示。持久化失败单独显示，避免将“页面读取成功”误认为“数据已落盘”。变更请求超时或断网时明确提示结果尚未确认，建议刷新后再操作，不自动重复写请求。

## 验收范围

前端静态检查包括 JavaScript 语法、无内联脚本/事件/样式、无 HTML 字符串注入、无 `localStorage`、无第三方资源、DOM ID 与事件绑定一致。动态验收应覆盖：

- 正确与错误管理密钥、401 自动退出、标签页存储不可用时的内存回退。
- 同域子路径下的相对资源/API URL，以及 Sub2API 参数清理。
- 新增、改名、启停、认证失败后重新启用、删除和重复提交防护。
- 自动刷新期间保留编辑输入和键盘焦点，隐藏页面暂停读取。
- 空列表、筛选无结果、每页 20 条、完整调用详情。
- 网络错误与持久化异常反馈。
- 375px 和 1440px 的浅/深主题、无页面水平溢出、Escape 与焦点还原。

页面本身不引入模拟数据；测试夹具仅用于开发验收。
