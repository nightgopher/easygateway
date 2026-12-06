# PRD：个人 AI 基础设施网关

> 版本：2.5
> 状态：持续演进
> 最后更新：2026-11-21

## 1. 文档目的

本文只定义产品需求和范围，不替代技术设计、接口实现文档或部署手册。

## 2. 背景

目前同时使用 Claude Code、Codex CLI、Pi、飞书内置能力等多个 AI 应用，也使用智谱、阿里以及其他模型 Provider。

如果每个应用都直接连接 Provider，会产生以下问题：

- Provider 地址、Key、代理和模型配置重复；
- 不同应用的协议转换、模型别名和 fallback 行为不一致；
- 文本模型和视觉模型容易选错；
- Provider 故障无法统一恢复；
- 请求、错误和使用记录分散；
- 有价值的对话无法统一沉淀为个人知识。

因此，网关需要从“API 转发器”升级为所有 AI 应用共用的个人基础设施。

## 3. 产品定位

EasyGateway 负责四件事：

1. 统一接入：为所有 AI 应用提供统一地址、认证和模型目录；
2. 统一调度：根据模型能力和运行状态选择 Provider；
3. 统一管理：提供健康、路由、日志和配置控制；
4. 统一沉淀：在用户开启后归档对话，并向知识库提供导出。

网关是个人部署、单用户优先的基础设施，不是面向公众的多租户 SaaS。

## 4. 目标与非目标

### 4.1 目标

- 一个端点接入多个 AI 应用和多个 Provider；
- 兼容 OpenAI Chat Completions、OpenAI Responses、Anthropic Messages；
- 支持文本、多模态、工具调用、推理和流式请求；
- 支持模型能力路由、fallback、健康检查和熔断；
- 提供 MyGo 原生 Go 桌面管理端；
- 记录统一指标，并支持个人场景下的完整对话归档；
- 将网关对话导出到 agent-lessons、hwj-wiki 等知识处理工具；
- 保持单二进制、跨平台、易安装和易升级。

### 4.2 非目标

- 不训练或托管模型；
- 不向上层应用暴露 Provider Key；
- 不在网关内实现完整 Wiki、向量数据库或知识编译器；
- 不维护手机 App、浏览器管理端或静态 UI 原型；
- 当前不做多租户、计费和复杂组织权限。

## 5. 典型使用场景

### 场景 A：AI 应用统一调用

Claude Code、Codex CLI、Pi 和后续应用只配置网关地址与 Key，不再分别配置 Provider。

### 场景 B：模型能力选择

文本请求使用文本模型；图片请求自动选择声明了视觉能力的模型（如 `glm-5.3-flash`），而不是错误地落到纯文本的 `glm-5.3`。

### 场景 C：Provider 故障恢复

主 Provider 超时、限流或不可用时，网关按配置切换备用 Provider；连续失败后熔断，恢复后自动探测。

### 场景 D：个人对话沉淀

用户开启归档后，网关保存经过脱敏处理的请求和响应，随后导出给知识处理工具，形成知识卡、项目日志和可检索内容。

### 场景 E：运行管理

用户通过原生桌面端查看 Provider、模型、路由、请求日志和健康状态，并执行启停、健康探测和熔断重置。

## 6. 核心需求

### R1：统一 API 入口

- 提供一个稳定的网关地址和 Bearer 认证；
- 支持 OpenAI Chat Completions；
- 支持 OpenAI Responses；
- 支持 Anthropic Messages；
- 支持 System One 原生结构化判断（state/questions → answers），与文本生成协议隔离；
- 支持流式和非流式请求；
- 生成 request ID，便于排查和关联日志；
- 上层应用不需要知道 Provider 的真实地址和 Key。

### R2：模型目录与能力路由

网关通过 /v1/models 暴露当前可用模型和能力，至少包括：

- 模型 ID、Provider 和实际绑定模型；
- text、vision、video、file、tool_calling、streaming、reasoning 等能力；
- 输入模态和协议类型。

路由要求：

- 先判断请求需要的能力，再选择 Provider；
- 图片请求不能静默发送给纯文本模型；
- 客户端不得把某个 Provider 的模型硬编码为所有场景的默认值；
- Provider 配置和 /v1/models 是模型信息的事实来源。

### R3：Provider 调度与可靠性

- 支持 Provider 优先级和模型链；
- 支持可重试错误的自动 fallback；
- 支持健康检查；
- 支持连续失败熔断和恢复探测；
- 支持运行时启用、禁用和重置 Provider；
- 账号渠道（EasyCode）的请求收到 429 配额限制时，先在同渠道账号池内切换到未耗尽账号重试一次，全部账号耗尽才走 Provider 级冷却与链上降级；账号级配额冷却对管理端可见；
- 记录最终 Provider 以及各次 Provider 尝试；
- 不把一次用户请求的多次 fallback 误算成多次逻辑请求。

### R4：管理控制面

Admin API 和管理端至少支持：

- 查看 Provider 状态、健康结果和熔断状态；
- 查看模型和路由；
- 修改路由优先级；
- 启停 Provider；
- 手动执行健康检查；
- 重置熔断器；
- 查看运行概览、请求日志和聚合统计；
- 返回脱敏配置摘要，不返回明文 Key。

### R5：统一指标与日志

网关至少记录：

- 时间、请求 ID、协议和路径；
- 请求模型、最终 Provider；
- 状态码、错误摘要和延迟；
- 输入/输出 Token；
- 是否流式；
- fallback 和 Provider 尝试结果。

指标日志与完整正文分开保存，不能依赖 stdout 作为唯一历史记录，也不能让指标表被大请求正文拖垮。

成本维度：daily_stats 按 input/output token 拆分落库；按 providers.yaml 声明的单价折算美元成本，按「模型 × 渠道」与渠道维度输出；未配置单价的模型不计成本并明确列出，不按 0 冒充免费。

### R6：可控的完整对话归档

个人部署可以开启完整请求/响应归档，但必须具备：

- Chat、Messages、Responses 三条路径一致处理；
- 非流式响应完整保存；
- 流式响应聚合后保存终态；
- passthrough 路径也能被关联；
- Authorization、Cookie、Token、密码和 API Key 永不落库；
- 支持大小限制、保留天数、清理和导出；
- 归档失败不影响主请求返回；
- 归档数据只对经过认证的管理端可见。

多媒体内容默认保存类型、大小、哈希和描述，原始大文件或 Base64 只有在用户明确开启时才保留。

### R7：知识库导出

网关不负责知识编译，只负责提供稳定导出：

- 支持按时间和游标增量导出；
- 导出内容默认脱敏；
- 导出格式包含 schema 版本；
- 重复导出可以去重；
- 导出记录包含来源、请求 ID、模型、Provider、消息、工具调用、状态和使用信息。

职责分工：

- 网关：采集、保护、归档、导出；
- agent-lessons：多源采集、清洗、编译和分类；
- 个人知识库：个人知识与检索（原 hwj-wiki 已归档，消费方随知识库工具演进）。

### R8：管理端与部署

正式管理端：

- desktop/：MyGo 原生 Go 桌面客户端，直接调用 Admin API；
- 网关只提供 API，不内嵌浏览器页面或静态资源；
- 客户端与网关运行代码均使用 Go，不依赖 TypeScript 或 Node.js 构建。

部署要求：

- Go 单二进制运行；
- 提供 macOS、Linux 安装脚本与 Debian/Ubuntu .deb 包；
- 支持本地、服务器和个人设备部署；
- 配置与密钥分离；
- 支持健康检查、版本发布和手动部署；网关本体不自动部署，迷你主机更新器是用户显式安装的可选组件，自动跟进 main 的 CI 产物；
- 升级不覆盖用户配置和数据。

### R9：记忆与常驻助理

网关内嵌跨客户端的个人记忆层和常驻助理：

- 记忆按 global / client / project 作用域路由，命题化存储、去重吸收；
- 客户端与助理起草的记忆一律先进入 candidate，确认生效必须由人完成；
- 疑似密钥、Token、密码在写入前被拒绝，永不落库；
- 助理通过网关自身调用模型，享受统一路由、fallback 和指标；
- 助理可检索与提案记忆，可流式输出并展示工具调用状态；
- 助理人设可自定义并热更新，回复可评分反馈用于人工迭代；
- 停用记忆或助理时，端点行为可预期，不影响主转发链路。

## 7. 当前实现状态

| 能力 | 状态 | 说明 |
|---|---|---|
| 三种协议入口 | ✅ 已实现 | Chat Completions、Responses、Messages |
| 流式请求 | ✅ 已实现 | 三种协议均有实现 |
| Provider 配置与模型链 | ✅ 已实现 | providers.yaml + 环境变量 |
| fallback、健康和熔断 | ✅ 已实现 | 支持运行时控制 |
| 429 渠道内账号轮转 | ✅ 已实现 | EasyCode 多账号配额耗尽自动换号，账号级冷却经 `GET /admin/channels` 摘要可见 |
| 账号渠道收缩 | ✅ 已完成 | 仅保留 EasyCode；minimax/cline 等十个渠道 2026-11 移除，标准上游接入移交外部工具（AstrLink） |
| 能力感知模型目录 | ✅ 已实现 | /v1/models 返回能力和输入模态 |
| 多模态路由 | ✅ 已实现 | 纯文本 `glm-5.3` 与具备视觉能力的 `glm-5.3-flash` 区分 |
| SQLite 指标 | ✅ 已实现 | request_logs、daily_stats |
| 用量成本统计 | ✅ 已实现 | input/output 拆分落库 + `GET /admin/usage`（providers.yaml pricing 单价） |
| gateway key 多密钥 | ✅ 已实现 | 模型白名单 + 日/周/月 token 限额 + Admin API 管理 |
| 失败模型清理 | ✅ 已实现 | 探活确定性拒绝的模型一键移除（预览确认 + 备份 + 热重载） |
| 网关自更新 | ✅ 已实现 | `gateway update`：Release 签名清单 + 验签 + 预检 + 原子替换 + 回滚 |
| 请求关联与 Provider 尝试记录 | ✅ 已实现 | `X-Request-ID`、最终 Provider、每次 fallback 尝试均进入轻量指标日志 |
| Admin API | ✅ 已实现 | Provider、模型、路由、日志和统计 |
| provider preset 快速接入 | ✅ 已实现 | `gateway provider add` 一条命令写 providers.yaml + .env，配合 SIGHUP 热重载 |
| 原生桌面管理端 | ✅ 已实现 | desktop/，MyGo Go 原生控件 |
| 跨平台安装和发布 | ✅ 已实现 | GitHub Actions；版本线自 v0.1.0 重启 |
| 完整对话归档 | ✅ 已实现 | `ARCHIVE_ENABLED` 独立数据面，脱敏、限长、保留期清理 |
| 流式终态归档 | ✅ 已实现 | SSE 聚合后记录终态或中断原因 |
| 网关知识导出 | ✅ 已实现 | `/admin/archives/export` JSONL + 游标增量 |
| 记忆层（R9） | ✅ 已实现 | 作用域路由、candidate/active 治理、密钥守门 |
| 常驻助理（R9） | ✅ 已实现 | SSE 流式、记忆工具、人设热更新与反馈 |
| 技能同步 | ✅ 已实现 | custom-skills 清单管理与符号链接落盘 |
| 技能市场 | ✅ 已实现 | 远端商城浏览、搜索、安装与卸载；安装目录与 EasyAgent 共用 |
| 客户端模型同步 | ✅ 已实现 | Pi、ZCode、deepseek-harness 配置写入；Claude Code / Codex CLI 接管与一键还原（键级/字节级快照） |
| 配置热加载与迁移 | ✅ 已实现 | `.env` 的 API key 随 providers.yaml 一起热加载；`gateway config check / export / import` 离线预检与加密配置包迁移 |
| 路由方案切换 | ✅ 已实现 | providers.yaml `profiles` 保存链顺序快照，`POST /admin/profiles/<名称>/apply` 一键切换并写回 `chains` |
| 模型元数据补全 | ✅ 已实现 | models.dev 目录只补全留空的能力、模态、 token 上限与单价，写了的永远优先；`catalog` 字段显式绑定 |
| 套餐额度窗口 | ✅ 已实现 | GLM Coding Plan 额度读取与 `GET /admin/quotas`，桌面端概览卡片 |
| 会话视图 | ✅ 已实现 | 按会话请求头聚合的元数据索引、游标回填与 `GET /admin/sessions`，桌面端会话页 |
| 多源统一检索 | ⏸ 消费方已归档 | 原由 hwj-wiki openwiki 连接器提供只读检索（hwj-wiki 2026-09 归档），随个人知识库演进调整 |

## 8. 验收标准

### API 和路由

- 三种协议均可完成流式和非流式请求；
- 工具调用、推理和多模态内容不会被静默丢失；
- 图片请求不会错误路由到只支持文本的模型；
- /v1/models 与实际可用配置一致；
- Provider 失败时 fallback、熔断和恢复行为符合配置。

### 管理和安全

- 未认证访问 Admin API 返回 401；
- 原生桌面端使用统一的 Admin API；
- Provider Key 不出现在 API 响应、日志和发布产物中；
- Provider 启停、路由调整、健康检查和熔断重置可生效；
- 本地和服务器部署均能通过健康检查。

### 归档和知识

- 三种协议都能产生统一格式的归档记录；
- 流式请求能记录完整终态或明确中断原因；
- 归档支持脱敏、清理和大小限制；
- 导出支持增量、断点续跑和去重；
- 导出结果可以被知识处理工具消费。

## 9. 交付顺序

### P0：基础设施稳定

- [x] 补齐 request ID、最终 Provider 和 Provider attempt 记录；
- [x] 让轻量指标与请求正文分离，默认不把正文写入 stdout；
- [x] 让 README、PRD、providers.yaml 和 /v1/models 保持一致；
- [ ] 继续统一错误、认证和原生管理端行为。

### P1：对话归档

- [x] 独立归档数据模型；
- [x] 覆盖三种协议、流式和 passthrough；
- [x] 完成脱敏、大小限制、保留和清理；
- [x] 增加归档相关回归测试。

### P1：知识出口

- [x] 实现 JSONL/CLI 增量导出；
- [x] 接入 agent-lessons；
- [x] 导入 hwj-wiki personal。

### P2：统一检索

- [x] 明确 agent-lessons、hwj-wiki 和 EasyAgent 的职责；
- [ ] 提供跨来源的关键词、标签和向量检索。

### P3：记忆与助理演进

- [ ] 请求路径记忆注入（通道 A 兜底）；
- [ ] 归档驱动的候选记忆自动提取；
- [ ] 助理会话持久化。

## 10. 关键决策

1. 网关是个人 AI 基础设施，不只是 API 代理。
2. 数据平面、控制平面、指标日志和知识导出分层。
3. 完整对话归档是个人部署的可控能力，不与轻量指标表混用。
4. Provider 和模型以配置及 /v1/models 为准，客户端不硬编码 Provider。
5. desktop/ 是唯一正式管理端，界面与网络层使用 Go；不维护浏览器管理端、手机 App 或静态 mockup。
6. 先完成个人单机闭环，再考虑多用户、分布式和计费。
7. 账号渠道收缩为 EasyCode（2026-11）：通用渠道登录不再内置，标准上游与订阅类账号的接入由外部工具（AstrLink）承接；模型目录只保留实际使用的供给，未使用的模型与免费池下架。
