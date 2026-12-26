# Capy 私有 API 协议（逆向结果）

全部结论来自 **Capy 桌面端 0.10.0 真机抓包与实测**（2026-12-01），不是推测。

---

## 1. 认证

### 1.1 两级 token

| token | 形态 | 来源 | 生命周期 |
|---|---|---|---|
| client JWT | RS256，518 字节，含 `id` + `rotating_token` | `%APPDATA%\Capy\session-credential.json`，DPAPI + AES-256-GCM 加密 | 长 |
| session JWT | RS256，**782 字节**，含 `azp` | Clerk 换取 | 约 60 秒（`exp - iat`） |

### 1.2 client JWT 的解密

```
Local State → os_crypt.encrypted_key → 去掉 "DPAPI" 前缀 → CryptUnprotectData → 32 字节 AES key
session-credential.json → ciphertext → base64 → "v10" 后 12 字节 nonce，其余为 AES-256-GCM 密文
明文 = client JWT 字符串（不是 JSON）
```

注意：`device-credentials.json` 的密文解出来是 `capyd_...` 形式的设备令牌（49 字符），不是 JWT。

### 1.3 换 session JWT（最容易做错的一步）

```http
POST https://clerk.capy.ai/v1/client/sessions/{session_id}/tokens
Cookie: __client=<client_jwt>
Origin: capy://app
Content-Type: application/json

{}
```

→ `200 {"object":"token","jwt":"<782 字节>"}`

**为什么必须这样**：业务 API 校验 `azp` claim。Clerk 只在 token 请求带 `Origin` 时写入 `azp`，
而非 http scheme 的 Origin 与 `Authorization` 头互斥。四种组合的实测结果：

| 组合 | 结果 |
|---|---|
| `Cookie: __client` + `Origin: capy://app` | ✅ 782 字节，`azp=capy://app` |
| `Authorization: Bearer` + `Origin: capy://app` | ❌ 400 `origin_authorization_headers_conflict` |
| `Authorization: Bearer`，无 Origin | ⚠️ 200 但只有 757 字节，**无 `azp`**，业务 API 一律 401 |
| `Cookie: __client`，无 Origin | ⚠️ 同上，757 字节无 `azp` |

后两行是最隐蔽的坑：**token 能拿到、格式完全正常、长度只差 25 字符，但业务 API 全 401**。

### 1.4 无头登录（邮箱 + 密码）

面板添加账号不需要桌面端，也不需要在装有 Capy 的机器上导入。Clerk 的登录
可以直接调，实测 2026-12-01 通过。

**两步，且两步都必须是 form 编码**：

```http
# step 1：提交 identifier（不发信，只创建 attempt）
POST https://clerk.capy.ai/v1/client/sign_ins
Content-Type: application/x-www-form-urlencoded

identifier=<email>
```

→ `200`，`response.id` 是 `sia_...`，`response.status` 变成 `needs_first_factor`，
**client JWT 在响应头 `Authorization` 里**（518 字节）。

```http
# step 2：把密码作为第一因子提交
POST https://clerk.capy.ai/v1/client/sign_ins/{sia_id}/attempt_first_factor
Authorization: Bearer <step 1 拿到的 client JWT>
Content-Type: application/x-www-form-urlencoded

strategy=password&password=<password>
```

→ `200`，`response.status=complete`，`response.created_session_id` 就是 `sess_...`。
响应头里会返回**轮换后的新 client JWT**，要存这一个。

四个必须记住的点，每一个都在实测中误导过我：

| 坑 | 现象 | 正确做法 |
|---|---|---|
| 子路径名 | `attempts/first_factor` 一律 404 | 是 `attempt_first_factor`，直接在 sia id 下面 |
| 编码 | 用 JSON 发 step 1 得到 200 + `needs_identifier`，看起来像"账号不存在" | **form 编码**；JSON 会让 identifier 被静默忽略 |
| `Origin` 头 | 带上 Origin 后仍 200，但响应头不再返回 client JWT | 登录调用**不要**带 Origin（与 §1.3 的 token 换取正好相反） |
| 一次合一 | `{identifier, password}` 一起发仍停在 `needs_identifier` | 必须分两次调用 |

路径与编码的来源不是猜的：`clerk-js@6.48.1` 的
`SignIn.attemptFirstFactor` 调用 `_basePost({action:"attempt_first_factor"})`，
而 `SignIn.pathRoot = "/client/sign_ins"`。

**注册不可用**：`POST /v1/client/sign_ups` 返回
`captcha_missing_token`，所以只能登录已存在的账号。

**邮箱验证码**（`strategy=email_code`）走完全相同的两步，step 2 的 body 换成
`strategy=email_code&code=<6位>`；gateway 里两条路都已实测通过，面板登录页发送验证码并完成登录可用。

### 1.5 登录后必补 device_id

登录只给你 session 和 org，**不给你 device**，而创建 thread 必须有：

```
POST /app/orgs/{org}/jams -> 400 capy/InvalidRequest
  "A thread without a project runs in a new folder on a device"
```

从组织里挑一台设备即可：

```http
GET /app/orgs/{org}/devices
```

返回数组，含 `id`、`connected`、`lastConnectedAt`、`revokedAt`。
优先选 `connected=true`、未撤销、最近连接的那台。桌面端导入所得
的 device id（`device-ids.json`）与这里是同一个值。

2026-12-17 起网关在登录成功后若账号仍无 `device_id`，会自动执行
`POST /app/devices/code` → approve → poll 完成绑定并保存 `device_token`；若启用 `device_tunnel` 则立即
`Tunnels.Ensure` 启动隧道。绑定失败不阻断登录，只在响应 `warnings` 里返回原因（`device_enrolled=false`）；
面板手动「绑定设备」复用同一套 helper。

---

## 2. 业务 API

Base：`https://api.capy.ai`
**所有业务路径都带 `/app` 前缀。** 不带前缀一律 404 空 body——这正是最初误判「API 不可达」的原因。

### 2.1 请求头族（每次都要带全）

```http
Authorization: Bearer <session_jwt>
Origin: capy://app
x-capy-client-surface: desktop
x-capy-client-features: message-edit,visual,ads-models
x-capy-client-timezone: Asia/Shanghai
x-capy-client-id: <32 位 hex 客户端实例 id>
traceparent: 00-<32hex trace>-<16hex span>-01
b3: <32hex trace>-<16hex span>-1
User-Agent: Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Capy/0.10.0 Chrome/156.0.8078.80 Electron/45.2.3 Safari/537.36
Accept: */*
```

`traceparent` 与 `b3` 是同一组 id 的两种编码，每个请求新生成。

### 2.2 已确认端点

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/app/me` | 用户资料 |
| GET | `/app/models` | 模型目录，实测 63 个（**不含 ads 变体**） |
| GET | `/app/orgs/{org}/models/routing` | **路由表，ads 变体在这里** |
| GET | `/app/orgs/{org}/models/settings` | `{"outOfUsage":"free_model",...}` |
| GET | `/app/orgs/{org}/models/connections` | 订阅 / BYOK 状态 |
| GET | `/app/me/themes`、`/app/me/passkeys`、`/app/me/notifications` | |
| GET | `/app/organizations` | |
| GET | `/app/orgs/{org}`、`/app/orgs/{org}/members` | |
| GET | `/app/orgs/{org}/jams?limit=N` | thread 列表（简版） |
| POST | `/app/orgs/{org}/threads` | thread 列表（带 pages/folders 的完整版） |
| POST | `/app/orgs/{org}/jams` | **建 thread + 发首条消息** |
| POST | `/app/orgs/{org}/jams/{jam}/message` | **发消息** |
| POST | `/app/orgs/{org}/jams/{jam}/interrupt` | 中断当前轮 |
| POST | `/app/orgs/{org}/jams/{jam}/messages/{eventId}/cancel` | 取消排队消息 |
| GET | `/app/orgs/{org}/jams/{jam}/events?limit=N` | **事件列表（轮询用这个）** |
| GET | `/app/orgs/{org}/jams/{jam}/events/stream` | NDJSON 事件流（对新建 jam 会立刻 end，见 3.4） |
| GET | `/app/orgs/{org}/jams/{jam}/events/outline` | 事件大纲，含问答对 |
| GET | `/app/orgs/{org}/jams/{jam}/events/context-usage` | 上下文用量 |
| GET | `/app/orgs/{org}/jams/{jam}` | thread 详情（`status` / `runStatus`） |
| GET | `/app/orgs/{org}/jams/{jam}/machines`、`/usage` | |
| GET | `/app/orgs/{org}/jams/{jam}/git/status`、`/git/turns` | |
| GET | `/app/orgs/{org}/jams/{jam}/plugins`、`/pulls`、`/handoff`、`/local-pulls` | |
| GET | `/app/orgs/{org}/jams/{jam}/paper/files`、`/operations`、`/service-previews` | |
| GET | `/app/orgs/{org}/jams/{jam}/children/page`、`/ad` | |
| GET | `/app/orgs/{org}/devices` | |
| GET | `/app/orgs/{org}/projects`、`/service-users`、`/automations` | |
| GET | `/app/orgs/{org}/billing`、`/billing/catalog`、`/billing/offer` | |
| GET | `/app/orgs/{org}/issues/assigned-count`、`/issue-prefix` | |
| GET | `/app/orgs/{org}/onboarding` | |
| GET | `/app/orgs/{org}/integrations/{github,slack}/...` | |

### 2.3 发消息

```http
POST /app/orgs/{org}/jams/{jam}/message
Content-Type: application/json

{
  "text": "用户输入",
  "mentions": [],
  "model": null,
  "delivery": "interrupt",
  "files": null,
  "clientKey": "<随机 UUID v4>",
  "editOf": null,
  "switchTo": null,
  "retryOf": null
}
```

真实客户端发**全字段带显式 null**，而不是省略字段——照抄这一点，别自己精简。
`model: null` 表示「用 thread 当前模型」；传 `{"modelId":"..."}` 则本条消息覆盖模型。

`delivery` 取值：`queue`（排队）/ `steer`（引导，不打断）/ `interrupt`（打断当前轮）。

响应：`200 {"id":"<eventId>","deduped":false}`

### 2.4 建 thread

```http
POST /app/orgs/{org}/jams
Content-Type: application/json

{
  "jamId": "jam_<26 位 ULID>",
  "requestId": "<26 位 ULID>",
  "title": null,
  "message": "首条用户输入",
  "model": { "modelId": "...", "reasoningMode": null, "modes": null },
  "mentions": null,
  "files": null,
  "clientKey": "<UUID v4>",
  "machineSize": null,
  "device": {
    "deviceId": "device_...",
    "workspace": { "kind": "worktree" }
  },
  "branches": null,
  "environmentVariables": null,
  "slackChannelId": null,
  "promptVariant": null,
  "personal": null,
  "memberIds": null
}
```

两个要点，错了就建不出能跑的线程：

1. **`jamId` 由客户端生成**（26 位 Crockford base32 ULID），不是服务端分配。
   `requestId` 同样是 ULID，作为幂等键。
2. **`device` 必须给**。不给的话线程没有执行机器，agent 跑不起来。
   `deviceId` 来自 `%APPDATA%\Capy\device-ids.json`（org → device_xxx）。
   `workspace.kind` 用 `"worktree"`，与桌面端一致。

`title` 传 null，服务端会用首条消息生成标题。

---

## 3. 事件

### 3.1 事件流是 NDJSON，不是 SSE

`GET /app/orgs/{org}/jams/{jam}/events/stream` 返回 `application/x-ndjson`，每行一个 JSON：

```json
{"kind":"page","serverNow":"2026-12-01T08:48:15.606Z"}
{"kind":"event","item":{"id":"01M8...","jamId":"jam_...","kind":"message","state":"...","payload":{...}}}
{"kind":"end","cursor":"...","avatarUrls":[...]}
```

### 3.2 事件类型

| kind | 说明 |
|---|---|
| `message` | 用户消息。`payload.actor.type == "user"`，`state` 为 `failed`/`answered` |
| `assistant` | agent 输出，见 3.3 |
| `tool_result` | 工具返回。`actor.type == "system"`，`payload.assistantEventId` 指回发起它的 assistant 事件 |
| `error` | 错误。`payload.code` / `payload.message`，如 `region_unsupported` |
| `control` | 控制指令。`payload.command.type == "stop"` 表示用户中断 |
| `rule` | 规则触发 |
| `notification` | 通知（见 3.5：会插在两次 assistant 之间） |

### 3.3 助手输出：**答案是工具调用，不是文本块**

助手事件 `kind: "assistant"` 的 `payload.blocks[]` 是分块数组：

```json
{
  "actor": {"type": "agent", "jamId": "jam_..."},
  "blocks": [
    {"id":"reasoning-0","type":"thinking","text":"模型的思考过程","presentation":"displayed"},
    {"id":"b1","type":"tool_use","toolCallId":"...","toolName":"bash",
     "args":{"command":"ls","description":"list files"}},
    {"id":"b2","type":"tool_use","toolCallId":"...","toolName":"message_user",
     "args":{"state":"final","text":"<真正的回答>"}}
  ],
  "stopReason": "tool_use",
  "model": {"modelId":"deepseek/deepseek-v4.1-flash-ads",
            "providerModelId":"@cf/deepseek-ai/deepseek-v4.1-flash-1017",
            "reasoningMode":"high"},
  "route": {"source":"capy","providerId":"gravity"},
  "usage": {"inputTokens":61439,"outputTokens":245,"cacheReadTokens":60928,
            "reasoningTokens":25}
}
```

**取回答的正确方式：**

| block type | toolName | 含义 | 是否要转发 |
|---|---|---|---|
| `thinking` | — | 模型思考 | 否（可作 `reasoning_content`） |
| `tool_use` | `message_user` | **对用户说话** | **是，`args.text`** |
| `tool_use` | `bash` / `read` / … | 工具调用 | 否 |
| `text` | — | 文本块 | 见 3.5，需去重 |

`message_user.args.state` 取值（均已实测）：

| state | 含义 | 是否终止本轮 |
|---|---|---|
| `final` | 正常交答案 | 是 |
| `needs_you` | agent 反问用户、等回复 | **是**（`args.ask` 是问题） |
| `progress` | 中途进度播报 | 否 |

**完成判定不能用 `stopReason`**：deepseek 所有轮次都是 `stopReason: "tool_use"`，
包括交付答案那一轮。可靠信号是 `message_user` 且 `state ∈ {final, needs_you}`。

### 3.4 读事件：用轮询，不要用流

这是踩过的坑。`/events/stream` 对**新建的 jam** 会立刻发
`{"kind":"page"}` `{"kind":"end"}`——它先回放历史（空）、然后结束。
把 `end` 当成「本轮结束」会让网关在 agent 还没启动时就返回空答案
（实测 4 秒返回空内容）。

正确做法：**轮询 `GET /events?limit=N`**，用事件 `id` 去重，直到：

1. 出现 `message_user` 且 `state ∈ {final, needs_you}` → 完成
2. jam `status` 变成 `idle` 且期间见过 agent 事件 → 完成
3. jam `status` 变成 `failed` → 报错
4. 自己设的 deadline 到 → 超时

`GET /jams/{jam}` 返回的 `status` / `runStatus` 实测取值：`idle` / `working` / `failed`。
注意：jam 创建后初始状态就是 `idle`，所以「idle」只有在**已经见过 agent 事件**后才能当成完成。

### 3.5 关键坑：同一答案会以两个事件发两遍

`zai/glm-5.3-flash-ads` 和 `particle/particle-1` 会先发 `type:"text"` 块
（`stopReason: "end_turn"`），随后通过 `message_user` **重发**同一答案，
两者是**独立事件**：

```
assistant A  stop=end_turn  [text]         "……"   ← 第一份
notification
assistant B  stop=tool_use  [message_user] "……"   ← 第二份（官方交付）
```

只在单个 payload 内去重不够，必须在**会话层面**去重：
缓冲 `text` 块，一旦本轮出现 `message_user` 就丢弃缓冲、只发 `message_user`；
若整轮都没出现 `message_user`，才把缓冲的 `text` 块作为兜底发出。

---

## 4. 免费模型识别（本项目的核心）

这个网关只反代 **免费** 模型，免费分两档，判定来源不同，**必须两个源合并**。

### 4.1 判据（客户端原文）

renderer `index-BSCfgbnX.js`：

```js
function yPn(e){ return e.kind === `credits`
                    && e.entry.pricing?.input === 0
                    && e.entry.pricing?.output === 0 }
function vPn(e){ ... ads: e.routes[0].entry.ads === true,
                     note: ads ? `Free, supported by ads` : `Free on Capy` }
```

| 档位 | 判据 | 出现在哪个接口 |
|---|---|---|
| Capy 免费 | `pricing.input == 0 && pricing.output == 0` | `GET /app/models` |
| 广告支持免费 | `entry.ads == true`（id 以 `-ads` 结尾） | `GET /app/orgs/{org}/models/routing` |

### 4.2 两个源都不能省

- `GET /app/models` 的 63 个模型里，**只有一个** pricing 是 0/0
  （`particle/particle-1`），且它的 `ads` 是 `null` 而不是 `true`。
  只按 `-ads` 后缀判断会漏掉它。
- `-ads` 变体**完全不在** `/app/models` 里（63 个 id 中不含 "ads" 子串），
  只出现在 routing 的 `credentials[].ticks[].models[]` 里。
  只按 pricing 判断会漏掉它们。

合并后本账号结果正好 3 个：

```
particle/particle-1                 Free on Capy
deepseek/deepseek-v4.1-flash-ads    Free, supported by ads
zai/glm-5.3-flash-ads               Free, supported by ads
```

### 4.3 坑：`pricing` 可能是 `null`

`openai/gpt-6-cyber`、`openai/gpt-5.6-cyber` 等模型的 `pricing` 是 **`null`**：

```json
{"id":"openai/gpt-6-cyber", "pricing": null, ...}
```

Go 里若把 `Pricing` 声明成值类型，`null` 会解成零值 `{0,0,0}`，
和「真的免费」无法区分，导致这些付费模型被误判为免费。
**必须用指针并显式判空**（`m.Pricing != nil`）。客户端的 `pricing?.input === 0`
天然规避了这一点。

实测对比：修复前网关返回 5 个「免费」模型（多出两个 cyber），修复后正好 3 个。

---

## 5. 三模型行为差异（实测）

| | deepseek-v4.1-flash-ads | glm-5.3-flash-ads | particle-1 |
|---|---|---|---|
| `stopReason` | 始终 `tool_use` | 出现 `end_turn` | 出现 `end_turn` |
| 是否发 `type:"text"` 块 | 从不 | 先发，再用 `message_user` 重发 | 先发，再用 `message_user` 重发 |
| 单次问答耗时 | ~9.6s | ~11.3s | ~11.5s |
| 去重是否必需 | 否 | **是** | **是** |

---

## 6. 已知上游限制

- `deepseek/deepseek-v4.1-flash-ads`（广告支持的免费版）**仅限美/加/英/澳/新/爱六国**，
  在中国区调用会立刻失败，通知原文：
  > The free version of this model, supported by ads, is available only in these countries:
  > United States, Canada, United Kingdom, Australia, New Zealand, and Ireland.
  > Pick the paid version of the same model, or pick another model.
- 该失败会写进 `GET /app/me/notifications`（`kind: "error"`），
  jam 的 `status` / `runStatus` 变成 `failed`，事件流里出现
  `{"kind":"error","payload":{"code":"region_unsupported",...}}`。

---

## 7. 已验证的端到端链路

2026-12-01 用网关实跑通过，三个免费模型全部 200：

| 模型 | 耗时 | 返回 |
|---|---|---|
| `deepseek/deepseek-v4.1-flash-ads` | 9.6s | 118 字符 |
| `zai/glm-5.3-flash-ads` | 11.3s | 39 字符 |
| `particle/particle-1` | 11.5s | 40 字符 |

流式同样通过：`role` 帧 → 内容帧 → `[DONE]`。UTF-8 往返无损。

轮询生命周期（网关日志实录）：

```
poll#1 events=1 new=1 status="idle"     sawAssistant=false
poll#2 events=1 new=0 status="idle"     sawAssistant=false
poll#3 events=2 new=1 status="working"  sawAssistant=false
poll#4 events=2 new=0 status="working"  sawAssistant=false
done after 5 polls (message_user states=[final])
```

---

## 8. 验证边界与已知限制

- **工具调用（2026-12-17 已实测）**：OpenAI 的 `tools` / `tool_calls` 与 Capy 的
  agent 工具不是一一对应；网关改用提示词级 JSON envelope（`capy_tool_call` / `capy_tool_calls`）
  让模型输出调用意图，解析、校验后转换为标准 `tool_calls`。详见 §11.2。属于提示词级桥接，
  不暴露 Capy 内部 bash/read/write 工具；模型偶发不守 envelope 时最多单次纠正重试后报 `invalid_tool_call`。
- **多模态输入（2026-12-17 三协议已实测）**：`POST /api/v1/files` 申请 presign，直传后把
  `{fileId,name,mediaType,sizeBytes}` 随消息发送。当前仅支持图片（data URI 或公网 http(s) URL），
  暂不支持音频/视频/PDF 与 `file_id` 引用。详见 §11.7。
- **增量粒度**：公开 API SSE 的最终答案仍是按消息回报（§9.3）；2026-12-17 起流式网关优先叠加
  Capy 桌面端 realtime WebSocket，提前透出 `reasoning_content` 与 `message_user` 最终文本增量（§11.1），
  但这不是公开 API 的能力，也不包含上游未提供的 token 级元数据。
- **`reasoningMode`**：`low` / `medium` / `high` / `max` 按模型不同，
  可选值全集未逐一验证。
- **多组织切换**：当前账号只有一个 org。
- **其他账号的免费集合**：免费模型集合是按账号/地区下发的，
  换账号后需要重新发现，未验证跨账号差异。
- **`POST /api/v1/threads`**：公开端点需要 project，当前免费 org 没有 project，未能打通（§9.4）；
  gateway 建线程统一走 `/app/orgs/{org}/jams`，已实测可用。

---

## 9. 公开 API（`/api/v1`）与传输选择

Capy 除桌面端那套私有 `/app` API 外，还有**官方公开、有 OpenAPI 文档**的一套：

```bash
curl https://docs.capy.ai/openapi.json      # 358KB，openapi 3.1.0，100+ 端点
```

鉴权是 `bearerAuth`，凭证形如 `capy_...`（48 字符），与 session JWT 完全无关，
**不轮换**。用户在 Capy 设置页 → API 可以自己建，也可以程序化签发（见 9.1）。

### 9.1 签发 API key

```http
POST /app/orgs/{org}/api-keys
Content-Type: application/json

{"name": "capy2api-gateway"}
```

→ `200 {"key": {...}, "plaintext": "capy_..."}`

**明文只返回这一次**，丢了只能重新签发。网关在加号/登录/测试时自动签发并存进
账号文件的 `api_key` 字段。

注意这个端点的 `Content-Type` 必须显式给 `application/json`；用 form 编码
会得到 `415 Unsupported content-type`。

### 9.2 流式读答案

```http
GET /api/v1/threads/{threadId}/stream?until=run
Authorization: Bearer <capy_key>
Accept: text/event-stream
```

`until=run` 让服务端在当前轮结束时关闭流，调用方不用自己判断轮次边界。

帧类型（来自文档 `StreamEvent`）：

| event | data | 用途 |
|---|---|---|
| `status` | 线程状态 | 忽略 |
| `transcript` | `MessageEncoded`，带 `source`/`text`/`id` | 已提交消息，**权威文本** |
| `run` | `{phase:start\|end}` | 忽略 |
| `turn` | `{phase:start\|end, outcome:settled\|aborted\|dropped}` | 忽略 |
| `assistant` | `{callId, text}` | 实时文本 |
| `tool_call` / `subagent` / `task` | 各自结构 | 忽略 |
| `heartbeat` | JSON | 忽略 |
| `error` | `{code: unauthorized\|forbidden\|stream_unavailable\|internal, message}` | 报错 |
| `done` | JSON | 结束 |

### 9.3 实测：免费模型**不逐 token 流式**

用 `maybe` 逐帧打时间戳，三个免费模型的行为一致：

```
+0.91s  status
+3.13s  turn
+6.42s  assistant  call=call_2b7  len=149   ← 整段答案，一个帧
+6.43s  turn end
+6.71s  transcript source=assistant len=149
+6.71s  done
```

`assistant` 帧只有 **1 个**，`text` 就是完整答案。原因是答案由服务端 agent 产出后
整块回报，模型侧没有增量可透传。

所以：**原生 SSE 不能带来逐字流式**。它能带来的是更精确的轮次结束信号。

同一提示词、各跑 3 次的对比：

| 传输 | 平均 | 区间 | 波动 |
|---|---|---|---|
| 公开 API SSE | 6.11s | 5.66–6.74 | 1.08s |
| 轮询 `/events` | 7.11s | 5.43–8.47 | 3.04s |

平均快约 1 秒，但真正值得换的是**波动从 3 秒收到 1 秒**：轮询的完成检测取决于
poll 恰好落在轮次结束后多久，SSE 的 `done` 帧是精确的。

### 9.4 `POST /api/v1/threads` 建不了无 project 线程

公开 API 的建线程端点在 schema 里只要求 `requestId` + `message`，但实测：

- 不带 `projectId` → `400`，**空 body**
- 带 `projectId`（先 `GET /api/v1/projects` 拿）→ 该组织 `items` 为空，没有可用的 project

而 `/app/orgs/{org}/jams` 允许无 project 的线程（报错原文：
"A thread without a project runs in a new folder on a device"）。

**因此当前分工**：

| 步骤 | 用哪条 |
|---|---|
| 建 thread | `/app/orgs/{org}/jams`（无 project，带 device） |
| 发消息 | `/api/v1/threads/{id}/message` 或 `/app/.../messages` 都行 |
| 读流 | `/api/v1/threads/{id}/stream`（原生 SSE） |
| 模型 / 用量 | `/api/v1/models`、`/api/v1/usage`、`/usage/balance` |
| 免费模型发现 | 仍必须用 `/app`（见 §4） |

`/api/v1/threads/{id}/message` 在 `/app` 建的无 project 线程上实测可用（200），
所以后续可以逐步把发消息也迁过去。


## 10. 设备隧道（让服务器自己当设备）

### 10.1 为什么需要

Capy 的线程跑在**设备**上，不是云端。绑定了设备之后建线程仍然会失败：

```
POST /app/orgs/{org}/jams -> 400
{"_tag":"capy/InvalidRequest","message":"This device is offline"}
```

设备记录存在 ≠ 设备可用。**必须有客户端连在设备隧道上**，Capy 才认为它在线。
桌面端就是那个客户端；本项目的 `internal/devicetunnel` 是它的替代实现，
让服务器自己成为一台在线设备，不再依赖任何桌面安装。

### 10.2 握手

```
dials wss://device-tunnel-production.cloud.capy.ai/tunnel
      Authorization: Bearer <capyd_ token>
```

鉴权走**握手阶段的 HTTP 头**，不是帧内字段。token 来自绑定流程
（`POST /app/devices/code` → approve → poll 返回的 `enrolled.token`），
49 字符，`capyd_` 前缀。

连上后客户端必须先发 hello：

```json
{"type":"hello","contractVersion":2,"deviceId":"device_...",
 "hostname":"srv-xxxxxxxx","os":"linux","arch":"x86_64",
 "workspaces":[],"worktreeBase":"/path","clientVersion":"..."}
```

服务端依次回：

```
<- {"type":"ping"}                                  → {"type":"pong"}
<- {"type":"session-config","backingId":...,"bearer":...,"transferSecret":...}
      → {"type":"workspaces-changed","workspaces":[]} 然后 {"type":"ready"}
<- {"type":"preference-changed","autoSync":true}
```

**顺序是个坑**：必须先进入读循环再等 `session-config`。如果先阻塞等它，
那帧只能由读循环收到，就会死锁——本项目第一版正是卡在这里，表现为
"连上了但 20 秒无响应"。

`session-config` 里带 `bearer` 和 `transferSecret`，属于密钥，**不能写日志**。

### 10.3 机器 RPC

服务端要设备干活时开一个流：

```
<- {"type":"open","streamId":N,"path":"/v1/invocations","headers":{...}}
<- 二进制帧：4 字节大端 streamId + body
<- {"type":"close","streamId":N}
```

请求体是 `{"handler":"...","params":{...}}`，客户端回三段：

```
→ {"type":"response","streamId":N,"status":200,
   "headers":{"content-type":"application/json","content-length":"..."}}
→ 二进制帧：4 字节大端 streamId + JSON body
→ {"type":"close","streamId":N}
```

结果信封两种形态：

```json
{"status":"succeeded","result":{...}}
{"status":"failed","error":{"code":"MachineServer.*","message":"..."}}
```

已实现并实测的 handler：

| handler | 参数 | 说明 |
|---|---|---|
| `worktree_ensure` | `root` | 建目录，拒绝逃出 worktreeBase |
| `worktree_list` | — | 返回已 `worktree_ensure` 登记的 root/state/commit/checkouts/createdJamId（修复云端等约 5.5s 才起 turn） |
| `volume_landed` | `mounts` | 直接回报已就绪 |
| `volume_probe` | `mounts` | 检查挂载点是否存在 |
| `bash` | `command`, `timeoutSeconds` | **默认关闭**，见 10.4 |
| `bash_output` | — | 固定回 `not-running`（命令跑完即返回） |
| `read` | `path`, `offset`, `limit` | 按行切片 |
| `write` | `path`, `content` | 整文件写入 |
| `edit` | `path`, `oldString`, `newString`, `replaceAll` | 唯一匹配才改 |
| `file_read` | `path` | 带 sha256，不存在回 `missing` |
| `file_write` | `path`, `content`, `baseSha` | sha 不匹配回 `conflict` |

除 `bash` 外所有路径都经 `resolveIn` 限制在 `worktree_base` 内，
并做 `EvalSymlinks`，防止软链接跳出沙箱。

### 10.4 安全边界

`bash` 执行的是**远端 agent 发来的任意命令**，以服务进程的用户身份运行。
这是协议本身的性质，不是实现缺陷。因此：

- 默认 `allow_bash: false`，未开启时回 `MachineServer.Unavailable`
- 开启前应把服务用户权限压到最小，并对 `worktree_base` 单独设权限
- 设备 token 等同于该设备的身份凭证，泄露即可被他人当作该设备接入

### 10.5 实测结果

两个账号各自绑一个随机名设备（`srv-xxxxxxxx`），服务器持两条独立隧道：

```
device tunnel: online as srv-382nq7vv (device_01M8V83ST...)
device tunnel: online as srv-tbx6llxl (device_01M8V83QT...)
```

生产环境连续 6 次对话：**6/6 成功**，耗时 7.4–11.9s，全部走
`jam=... done via public SSE`，桌面端自始至终未运行。

---

## 11. 流式早期通道与工具桥接（2026-12-17）

### 11.1 Capy realtime WebSocket 早期流

公开 API SSE 的最终答案仍是一次性帧（§9.3）。为压低首字延迟，流式请求在调用 public SSE 的同时
后台连接桌面端同款 realtime 通道：

```
wss://realtime-production.cloud.capy.ai/realtime
→ {"type":"auth","token":"<Clerk session JWT>"}
→ {"type":"subscribe","scopes":["jam:<jamID>"]}
← subscribed
← llm-event: reasoning-delta / tool-input-start|delta|end / tool-call ...
```

- 模型的最终答案通过 `message_user` 工具参数流式下发，JSON 为 `{"state":"final","text":"..."}`；
  网关的 `FinalTextTracker` 增量解析 `text`（支持任意碎片切分与转义）。
- 流式响应映射：`delta.reasoning_content` = 思考增量，`delta.content` = 最终答案增量；
  首个增量到达即记 TTFT（`ttft_ms`），不再把 HTTP 首字节（`ttfb_ms`）当首字。
- 两条来源（realtime vs public SSE）做前缀对账：以已发送 `clientText` 为准，任一来源累计文本
  是其严格前缀扩展时只发新增后缀，分歧时记录日志并停用该来源，避免重复/截断。
- 开关：`realtime.enabled` 默认开启；环境变量 `CAPY2API_REALTIME=0` 可禁用回退 public SSE。
- 边界：realtime 与 public SSE 是内容相同但切分/时序不同的两条流；非流式请求不使用早期流。

### 11.2 OpenAI tools 提示词级桥接

Capy agent 的内置工具与 OpenAI 客户端 `tools` 不是同一体系，因此网关不把 `tools` 透传给 Capy
内部工具，而是：

1. `directiveFor(req)` 把有效 `type=="function"` 定义（name/description/JSON Schema）写入指令，
   要求模型只输出单个 JSON envelope：`{"capy_tool_call":{"name":"...","arguments":{...}}}`，
   多调用用 `{"capy_tool_calls":[...]}`；禁止 markdown fence / 解释文字。
2. `toolGate` 在流式输出开始时缓冲“可能为工具调用 JSON”的前缀（空白 / code fence /
   `{"capy_tool_call`），普通文本第一个 delta 不缓冲直接放行；确认普通文本后立即 flush。
3. `parseToolCalls` 解析 envelope，校验工具名存在、`arguments` 为 JSON object、required 字段、
   基础 JSON 类型、enum、`additionalProperties:false`，生成 `call_<24hex>` ID。
4. 流式返回标准 `delta.tool_calls` + `finish_reason:"tool_calls"`；非流式返回
   `message:{role:"assistant",content:null,tool_calls:[...]}`。
5. 解析/校验失败且尚未向客户端输出时，向同一账号同一 jam 发一次错误反馈纠正提示并重试一次；
   仍失败返回 `invalid_tool_call`（HTTP 422 / 流内错误），不把畸形 JSON 当文本泄漏或执行不完整参数。
6. 后续 `role:"tool"` 结果消息会渲染为 `Tool result (<name>): ...` 注入下一轮；暖会话下
   `latestTurn` 优先取最后一条 user 之后的 trailing tool results，避免重复问旧问题。
7. 稳健性增强（2026-12-17）：`tool_calls` / `function_call` 形状与 `capy_tool_call*` 一样被识别和缓冲；
   输出前后夹杂解释文字或代码围栏时，`extractToolEnvelopeObject` 扫描平衡 JSON 对象恢复调用；
   标准 OpenAI `tool_calls`（嵌套 `function`）与 `function_call` 形状直接兼容；纠正提示会附带
   截断到 600 字符的参数字段 schema，帮助模型一次改对（162 e2e 已用 `get_weather(city=北京)` 回归通过）。

### 11.3 暖对话、会话区分与首字口径

- 会话 key 解析优先级：
  1. 显式会话 header：`X-Capy-Session`、`X-Session-ID`、`X-Session-Affinity`、`Session-ID`/`Session_ID`、
     `X-Conversation-ID`/`Conversation-ID`，以及 Claude Code / OpenCode / multi-turn-session / LiteLLM /
     TFY 等 agent 客户端常见会话头；
  2. 请求体显式字段：`conversation_id`、`session_id`、`prompt_cache_key`；
  3. 旧兼容：`pool.default_session` **仅在 `pool.force_default_session=true` 时生效**；
  4. 自动会话：按最早一条非空 user 消息生成 anchor；OpenAI `user` 只作为命名空间与 anchor 组合，
     不再单独当会话键（避免同一用户的所有新对话被折叠）。
- 会话命名空间：`k:<API key 名>|c:<clientFingerprint>|...`。`clientFingerprint` 由请求路径、`Originator`、
  `User-Agent` 生成：DSH 与 Codex 等不同客户端即使用同一 API key、同一 `Session-ID` 头值，也会落到不同
  命名空间；同一客户端各轮请求指纹稳定，不影响暖会话命中。
- 显式 key 形式 `k:<namespace>|sid:<source>=<value>`；同一 API key 下的请求串行锁也按最终 key 生效。
- 自动会话用**消息血缘**区分“同一对话续轮”与“开头相同的新对话”：
  - 会话完成一轮时记录 `lastReplySig`（最终文本或 tool_calls 的规范化摘要）、`historySig`（经规范化
    转换的请求历史 + 本轮 assistant 回复的完整摘要）和 `userCount`；
  - 下一轮请求携带上一轮 assistant 消息时：优先选择 `historySig` 精确匹配的 slot；若所有候选都不精确
    匹配但只有唯一候选（客户端做了上下文压缩/工具结果裁剪），继续复用该 slot 保持暖对话；若存在多个
    候选且无精确匹配，则拒绝猜测、分配新 slot，防止相同开场白和相同简短回复的两个对话串 jam；
  - 没有任何 assistant 历史的请求一律新开 slot（不再有 10s 相同首轮重试复用窗口）；同一开场白的新对话
    不再合并，客户端重试同样会得到新 jam（语义正确优先）；
  - 新 jam 用首条用户消息生成短标题（≤60 字），可在 Capy 页面区分。
- SSE 游标保护：公开 SSE 若在 committed `transcript` 处提前停止（未见 `done`），会给会话打
  `needsCursorResync`；下一暖轮发送前先用 `latestEventID` 把游标重锚到 jam 最新事件并清除标记，
  避免上一轮尾部事件/旧 transcript 被当成新回答下发；重锚失败则回退新建 jam。该标记随
  `sessions.json` 持久化。`earlyStream` 对负切片偏移做保护，不再 panic。
- Responses `previous_response_id` 存储改用 `scope + "\x00" + id` 复合键，同 response id 在不同
  API key scope 下互不覆盖。
- 暖对话每轮只发送**新增输入**（最新 user 消息或 trailing tool results），不再重复发送 system/developer
  prompt、directive 与历史；`instrSig` 变化（plain-text ↔ tools 桥接模式切换）时才新建 jam。
  新 jam 的 `max_prompt_chars` 默认 120000，截断时**固定保留 system/directive**，优先裁掉最早的对话历史。
- `reqlog.Event` / 面板新增 `session_source`、`jam_id`、`sticky`、`prompt_chars`、`instruction_changed`、
  `system_changed`；面板“会话”列显示“新对话/复用”，悬停可见 jam id、来源与本次发送字符数。
- `reqlog.Event.TTFTMs` / `/status` `ttft_p50_ms`/`ttft_p95_ms`/`ttft_samples` / `/metrics`
  `capy2api_ttft_p50_ms`、`capy2api_ttft_p95_ms` 按首个模型增量（reasoning/content/tool_calls）统计；
  `ttfb_ms` 保留为 HTTP 首字节。
- `upstream.reasoning_mode`（env `CAPY2API_REASONING_MODE`）可传 `none|instant|minimal|low|medium|high|xhigh|max|persistent`；
  为空则用模型默认。162 实测 `low` 比默认最快且工具调用正常（见 `OPTIMIZATION_BACKLOG.md`）。
- 剩余首字延迟的主要来源是 Capy 云端 `turn-start` 固定约 1.5s + 模型 prefill/思考；
  网关自身在暖轮次只发增量文本、setup 约 0.5–0.9s，无法把最终答案首字压到本地 App 的 1s 级。

### 11.4 分段延迟观测、账号 TTFT 加权、工具策略与错误分级（2026-12-17，借鉴 workbuddy-manager）

- **分段首字口径**：`trace` 记录 `firstFrame`（首个带推理/正文/工具负载的增量；`status`/`heartbeat`/
  `turn-start`/`step-start` 等无负载帧不计）、`firstReasoning`（首个 `reasoning_content`）、
  `firstContent`（首个对客户端可见的 `content` 或 `tool_calls`）。
  强制工具模式下被缓冲且最终丢弃的普通文本只记模型首 token（影响 `ttft_ms`），不记 `firstContent`。
  `reqlog.Event` 新增 `first_frame_ms` / `first_reasoning_ms` / `first_content_ms`；`/status.requests` 新增
  `first_frame_p50/p95/samples` 与 `first_content_p50/p95/samples`；面板“首字 / 正文”列与汇总卡分开展示。
- **账号级 TTFT 统计与选号加权**：每次成功尝试从开始到首个模型 token（reasoning/text/tool gate）的时延写入
  `Lease.NoteFirstToken`，`EntryStats` / `Snapshot` 新增 `ttft_p50_ms` / `ttft_p95_ms` / `ttft_samples`；
  `/metrics` 新增 `capy2api_account_ttft_p50_ms` / `capy2api_account_ttft_p95_ms`。自适应选号在有 TTFT 样本时
  按 `8/(8+p50秒)` 计算 speed（无样本回退整段耗时 `25/(25+p50秒)`），避免回答越长越被误判为慢号。
- **错误分级**：`pool.FailureClient`（`client_error`）覆盖 HTTP 400/404/405/413/415/422、`context.Canceled`
  和本地 `invalidToolCall` 校验错误（device offline / 401 / 403 / 429 仍走原有优先分类）。客户端/请求级错误
  不轮转账号、不增加 `fails`、不缩 AIMD limit、不拉熔断、不写入延迟/成功样本，也不走熔断阻塞路径；
  blocking 返回 HTTP 400 `invalid_request`（`invalid_tool_call` 仍为 422），stream 结束帧错误码区分
  `canceled` / `invalid_request` / `invalid_tool_call`。`retryableUpstream` 对客户端错误直接返回 false。
- **请求体上限**：`server.max_body_mb`（env `CAPY2API_MAX_BODY_MB`，默认 32）。`http.MaxBytesReader` 显式
  读体，超限返回 HTTP 413 `request_too_large`（提示上限字段），不再截断成误导性的 JSON 解析错误。
- **工具策略**：`tool_choice` 支持 `auto` / `none` / `required`(any) / `{"type":"function","function":{"name":...}}`
  （兼容顶层 `name`）；`parallel_tool_calls=false` 禁止多调用。`none` 禁用工具桥接；named 过滤到指定工具，
  未知工具或 required 无可用工具返回 400 `invalid_tool_choice`。强制模式下 `toolGate` 暂存全部文本直到
  收到 `tool_calls`，普通文本不泄漏给客户端，改为工具纠正提示重试一次，仍失败返回 422 `invalid_tool_call`；
  空回合恢复在强制模式下也使用工具纠正提示。
- **流式 usage 兼容**：请求带 `stream_options.include_usage=true` 时，在 `finish_reason` 帧与 `[DONE]`
  之间追加一个 `choices:[]` 的 usage 帧；usage 来自回合后 app API 回填（见 §11.8）。
- **回合后 usage 回填**：公开 SSE 路径（有 org API key 时的主路径）的 transcript 帧不带 usage，因此
  成功回合后在 `upstream.usage_fetch_timeout`（默认 4s，0 关闭）内最多尝试 2 次调 `GET /app/orgs/{org}/jams/{jam}/events?limit=10`
  取最新 `kind=="assistant"` 且 `usage.inputTokens>0`、事件 ID 大于本轮起点 cursor、创建时间不早于回合
  开始前 2s 的事件，累加到请求 usage；收集器 `collectTurnCache` 复用这份 usage，不再重复 ListEvents。

### 11.5 realtime 直接 text-delta、思考回落正文与 SSE 保活（2026-12-17 续）

- **直接文本块流式**：realtime `llm-event` 除 `reasoning-delta` / `message_user` 工具参数外，还存在
  `text-start` → `text-delta` → `text-end` 的普通文本通道（实测 `particle/particle-1` 直接以 `text-delta`
  吐答案，未走 `message_user`；另有模型先发 text 块、再通过 `message_user` 重发同一答案）。`FinalTextTracker`
  现统一跟踪两条通道：
  - 未出现终态 `message_user` 时，`text-delta` 立即作为答案增量返回，早于公开 SSE 收尾；
  - `message_user` 的 `state` 为 `final` 或 `needs_you` 都视为终态并成为权威通道，按已发前缀对账，
    只补未见后缀；终态 `message_user` 之后的迟到 text 块被忽略，避免重复；
  - `progress` 与非 `message_user` 工具调用仍被忽略。
  162 实测：fresh 请求 41 个 `content` 分片、正文首字 5.17s / 总耗时 7.44s（此前公开 SSE 只在收尾给整段）；
  warm 请求 reasoning 10 个分片（首字 2.47s）、正文首字 3.03s / 总耗时 3.37s。
- **首帧指标修正**：realtime 仅在 `reasoning-delta` 非空或 tracker 产生答案增量时 `markFirstFrame`；
  public SSE 仅在 Accumulator 产生非空 delta 时标记；polling 仅在出现 `assistant` 事件时标记。此前的
  `first_frame` 会把 `turn-start` / `status` 当首帧（约 0.8s），掩盖真实正文延迟；修正后 162 实测
  `first_frame` 与真实首个 reasoning/content 增量一致。
- **公开 SSE 心跳不续命看门狗**：`streamViaPublic` 对 `event: heartbeat` 帧不调用 `guard.Touch()`；
  `: keepalive` 注释本就被 `ReadSSE` 忽略。只有真实事件/内容才延后 `first_token_timeout`。
- **下游 SSE 注释保活**：`server.heartbeat_interval`（env `CAPY2API_HEARTBEAT_INTERVAL`，默认 10s，0/off 关闭）
  控制流式响应等待上游时的 `: keepalive\n\n` 注释，只在距上一个数据帧超过间隔时发送，带写锁与退出等待；
  注释无 `data:` 负载，OpenAI 客户端与网关自己的 `ReadSSE` 都会忽略。作用仅是防止中间代理/客户端空闲超时。
- **reasoning-only 回落正文（借鉴 workbuddy #135）**：`server.reasoning_as_content`（env
  `CAPY2API_REASONING_AS_CONTENT`，默认 true）开启时，若整轮既无正文也无工具调用、错误为 `errEmptyTurn`
  且已累计思考文本，则把思考文本作为正文下发（流式在 finish_reason 前补一帧 `delta.content`，非流式填
  `message.content`）；已有正文/工具调用、或 `tool_choice` 为 `required`/named 时不触发。

### 11.6 Anthropic Messages / OpenAI Responses 协议兼容层（2026-12-17 续，提交 `d71e08e`）

三种协议共用 `internal/server/protocol.go` 抽出的 `prepareChat`（提示词/模型校验、工具策略、模型权限、
会话选择）、`bindChatContext`（请求超时 + 会话上下文）、`runBlocking`（非流式聚合与错误分类）与
`runStreamChat`（SSE 头、心跳、reasoning-only 回落、流内错误、finish 原因），OpenAI Chat 的对外行为不变。

- **Anthropic Messages（`POST /v1/messages`）**：
  - 鉴权同时接受 `x-api-key`（Claude Code / Anthropic SDK 默认）与 `Authorization: Bearer`；
    错误统一为 Anthropic 信封 `{"type":"error","error":{"type":"...","message":"..."}}`，流内错误为
    `event: error` 且不再发 `message_stop`。
  - 请求转换：`system`（字符串或文本块数组）→ system 消息；user 文本块 → user 消息；
    assistant 的 `text`/`tool_use` → assistant 消息（tool_use 的 `input` 归一化为 JSON 参数字符串）；
    user 的 `tool_result` → `role=tool` 消息（`is_error` 加 `Error:` 前缀），同条消息中的文本留在 tool 之后；
    `thinking`/`redacted_thinking` 历史块忽略（Capy jam 已有线程记忆）。
  - 工具映射：`{name, description, input_schema}` → OpenAI function 定义；`tool_choice` 的
    `auto`→auto、`any`→required、`none`→none、`{type:tool,name}`→named；`disable_parallel_tool_use=true`
    → `parallel_tool_calls=false`。
  - 非流式响应：`content` 为块数组，依次为 `thinking`（有 reasoning 且未走回落时，`signature` 为思考
    文本的 base64，便于客户端原样回传）、`text`、每个工具调用一个 `tool_use`（`input` 为 JSON 对象）；
    `stop_reason` 为 `end_turn` 或 `tool_use`。
  - 流式响应：`message_start`；思考/正文/工具块按需 `content_block_start`，分别发
    `thinking_delta`（关闭前补 `signature_delta`）/`text_delta`/`input_json_delta`，每块
    `content_block_stop`；收尾 `message_delta`（`stop_reason`）+ `message_stop`。块 index 单调递增，
    思考块→文本块→工具块顺序关闭。`server.heartbeat_interval` 的空闲 `: keepalive` 注释对 Anthropic
    SSE 同样有效。
  - `POST /v1/messages/count_tokens`：本地估算（ASCII 约 4 字符/token，非 ASCII 约 1 字符/token），
    不访问上游、不计入请求日志。
- **OpenAI Responses（`POST /v1/responses`，另注册 `POST /responses` 兼容 baseURL 不带 `/v1` 的 SDK）**：
  - 请求转换：`instructions` → system 消息；`input` 为字符串时视为一条 user 消息，为数组时支持
    `message`（`input_text`/`output_text`/`text`/`input_image`）、`function_call`（连续调用合并进上一条
    assistant 的 `tool_calls`）、`function_call_output`（→ `role=tool`，支持字符串或内容块数组）；
    `reasoning` / `item_reference` 忽略。`tools` 支持扁平 `{type:"function",name,description,parameters}`
    与旧式嵌套 `function` 字段，非 function 内置工具忽略；`tool_choice` 支持 auto/none/required 与
    `{type:function,name}`。
  - 非流式响应：`{"id":"resp_...","object":"response","status":"completed","output":[...],"usage":...}`；
    `output` 依次包含 message（`output_text` 块）与 function_call（`call_id`/`name`/`arguments`）条目。
  - 流式响应：事件均带 `type` 与递增 `sequence_number`，且写 `event: <type>` 行：
    `response.created` → `response.in_progress`；文本按 `response.output_item.added`（message）→
    `response.content_part.added` → `response.output_text.delta` → `response.output_text.done` →
    `response.content_part.done` → `response.output_item.done`；工具调用按
    `response.output_item.added`（function_call）→ `response.function_call_arguments.delta/done` →
    `response.output_item.done`；收尾 `response.completed`。失败时发 `event: error` +
    `response.failed`（status=failed + error）。reasoning 仅用于 reason 回落与指标，不产生 Responses
    reasoning 条目。
  - `previous_response_id` 续聊：`internal/server/response_store.go` 维护有界映射
    `responseID -> (scope, sessionKey)`，scope 为调用方 API key 名称，TTL 取 `pool.sticky_ttl`（默认 30m），
    容量为 `pool.session_max * 2`（不足时淘汰最旧）。`handleResponses` 在请求前解析该 id 并写入内部
    `continuationKey`，`resolveSession` 以 `previous_response_id` 为最高优先级直接绑定原会话粘性键；
    id 未知/过期/跨 key 返回 400 `invalid_request`。只有成功完成（非流式 200 或流式 `response.completed`）
    的响应才写入映射；非流式 id 与流式 `Start` 生成的 `resp_...` 一致。过期队列用最小堆、容量淘汰用
    链表，均为 O(log n)；`pool.session_persist` 开启时原子落盘到 `<data_dir>/responses.json`（5s 周期
    与退出时 flush），重启后仍可续聊。
- **模型清单兼容**：`/v1/models` 只返回模型身份字段（`id`/`object`/`created`/`owned_by`/`name`），
  不再写入 `modalities`/`supports_vision`/`supports_reasoning` 等能力判断；模型能力边界由上层 AI Agent
  自行声明，网关不维护模型能力表也不据此拦截请求。`GET /v1/models/{model...}` 支持含 `/` 的模型 id
  （如 `particle/particle-1`），隐藏或未知模型返回 404 `model_not_found`。
- **162 验证**：见 `docs/OPTIMIZATION_BACKLOG.md` 末尾「协议兼容层」章节（历史轮次）；2026-12-18 轮次
  的当前行为见 §11.10。

### 11.7 多模态图片输入（2026-12-17 续，三协议已实测）

- **输入格式**：OpenAI Chat `content[].image_url`、Responses `input_image`（`image_url`）、Anthropic `image`
  块（base64 / url source）。`data:` URI 直接解码；公网 http(s) URL 由网关拉取（20s 超时，自定义 dialer
  拒绝 loopback/private/link-local/multicast、CGNAT/Tailscale 共享段、文档/基准测试/保留段、
  NAT64/6to4/ULA 等，禁用代理防绕过），并校验响应 Content-Type 与魔数一致且为受支持图片，拒绝 HTML/JSON/
  远程 SVG。限制：每轮最多 8 张、单图 20MB、总 40MB；畸形 base64/不支持 scheme/`file_id:` 返回 HTTP 400
  `invalid_request`。纯图片无文本时用默认提示词。
- **上传链路**：`POST /api/v1/files` body `{"files":[{name,mediaType,sizeBytes}]}` → 返回 presign
  `targets`；网关对 `url` 直接 `PUT` 原始字节（精确 `Content-Type`/`Content-Length`，不带 Authorization）。
  结果按账号缓存在本次请求内，重试/恢复不重复上传。
- **App 端兼容坑**：桌面 `/app/.../jams` 与 `/message` 的 `files` 必须带
  `{fileId,name,mediaType,sizeBytes}` 全字段，只给 `fileId/name` 会 400；上传成功后已补齐。
- **会话语义**：图片摘要纳入 `promptKey` / `requestDigest`，避免同文不同图碰撞；纯图片轮次的
  `transcriptBlock` 记为 `[attached image]` / `[attached N images]`。
- **162 实测（2026-12-17 历史轮次）**：128×128 四象限 PNG（左上红/右上绿/左下蓝/右下黄，避免 1×1、64×64 小图失真和可猜）
  经 OpenAI Chat（非流式/流式）、Anthropic、Responses 三协议对 DeepSeek 与 GLM-5.3-Flash 均正确回答
  `红/绿/蓝/黄`，usage 非零。当前 `/v1/models` 不再携带能力字段（见 §11.10）；畸形 base64 立即 400。
- **未支持**：非图片文件（PDF/音频/视频）、Responses/Chat 的 `file_id` 引用、内网 URL。

### 11.8 P0/P1 稳健性收尾：public SSE usage 回填、`previous_response_id`、CI（2026-12-17 续）

- **public SSE usage 回填**：`streamViaPublic` 成功返回后若 `req.usage.empty()` 且非流式，调用
  `fetchTurnUsage`（`internal/server/usage_fetch.go`）在 `upstream.usage_fetch_timeout`（默认 `4s`，
  `0` 关闭）内读 app API 事件列表（最多 2 次尝试、两次间 200ms 退避、`limit=10`，共用一个总预算），取最新
  匹配 assistant 用量并 `req.usage.add`。2026-12-18 起流式回合不再同步等待该回填（避免 SSE Finish 被拖慢
  最多 4s），由异步 `collectTurnCache` 回填 token/cache 统计；流式 `include_usage` 帧在上游 SSE 未给 usage
  时可能为 0。非流式 Chat / Anthropic / Responses 的 usage 仍同步回填、不为 0。超时或查询失败只记日志、
  不改变已成功回合的结果。
- **`previous_response_id`**：见 §11.6；成功响应建立 `responseID -> sessionKey` 内存映射（按 API key
  隔离、TTL=`pool.sticky_ttl`、容量=`pool.session_max*2`），后续请求最高优先级绑定原会话；未知/过期 id
  返回 400 `invalid_request`，不会静默丢上下文。仅内存保存，重启/build 切换后失效。
- **协议级回归**：`internal/server/next_round_test.go` 覆盖响应映射 TTL/容量/跨 key 隔离、续聊会话
  解析优先级、未知 `previous_response_id` 的 400、app API usage 解析与过滤、`usage_fetch_timeout=0`、
  Anthropic 中途失败不发 `message_stop`/`message_delta`、Anthropic 收尾 usage；朋友 PR 的
  `stream_reliability_test.go` 覆盖 public SSE 中途断流不成功、双路前缀合并、partial 失败不 complete。
- **CI**：新增 `.github/workflows/ci.yml`（push main / pull_request / manual），执行 gofmt 检查、
  `go vet ./...`、`go test ./...`、核心包 `-race`、`go build ./cmd/server`；与上游 `privacy-scan.yml`
  并存。

### 11.9 流式重连、模型级终端模式与流式观测（2026-12-17 续）

- **public SSE 断流续读**：`streamViaPublic` 对同一回合最多尝试 3 次，失败后按 `after=<lastID>` 重连
  （首次失败间隔 150ms）。多次尝试复用同一个 `publicapi.Accumulator`，因此重连时上游重放的
  cumulative assistant/transcript 只补未见后缀，不会重复或丢失已发内容；`lastID` 持续前移并在成功
  回合落盘到会话游标。传输错误、异常 EOF（已有输出但未见 done）与 5xx 可重连；4xx、`event: error`
  事件、`context` 取消与 stall watchdog 不重连。`stream stats` / `reqlog` 的 `stream_reconnects`
  记录重连次数。
- **realtime 订阅时序**：sticky 与 prewarm 分支在发送消息前更早 `announceJam`（例如把订阅启动提前到
  `latestEventID` 查询之前）；`realtime.subscribe_wait` 默认 `0` 为非阻塞检查，避免给正常请求增加
  setup 延迟；设置正时长时最多等待该时长获取订阅 ack，超时只记录日志并继续发送。订阅成功/失败通过
  内部 ready 通道回报，未就绪时 public SSE 仍作为权威兜底。
- **DeepSeek terminal-only 可配置**：PR #2 中写死的 `strings.HasPrefix(model,"deepseek/")` 改为
  `realtime.terminal_only_models`（默认 `["deepseek/"]`，按模型 ID 前缀匹配；显式 `[]` 或 env
  `CAPY2API_REALTIME_TERMINAL_ONLY_MODELS=none` 关闭）。抑制的是 provisional `text-delta`，终态
  `message_user` 仍通过 `tool-input-delta` 或 public SSE/fallback 正常下发；`reasoning-delta` 不受影响。
  162 实测（2026-12-17，旧二进制）`particle/particle-1` 正文 42 个分片（2797–3927ms），
  `deepseek/deepseek-v4.1-flash-ads` reasoning 17 个分片（5129–6258ms）但正文只有 1 个 72 字分片
  （6684ms）——后者的整块来自上游终态通道，网关无法伪造 token 流。
- **PR #2 行为保留**：`runExchange` 使用 app SendMessage ack 事件 ID 作为本轮 polling 下界并等待
  quiet idle + user 事件边界；Responses 只有 `suggestion` JSON schema 的请求走独立 side-branch
  key，不推进前台会话；`chatSession.continues` 在历史分支不匹配时触发 `history_branch` 重建 jam。
- **流式观测**：`earlyStream` 统计实际写给客户端的 `content_chunks/content_bytes/reasoning_chunks/
  reasoning_bytes/first_content/last_content/max_gap/pub_bytes/rt_bytes/reconnects`，在 `runExchange`
  结束日志打 `stream stats (..., one_block=..., terminal_only=...)`。`reqlog.Event` 新增
  `content_chunks` / `reasoning_chunks` / `last_content_ms` / `stream_gap_ms` / `stream_reconnects` /
  `stream_one_block`（仅元数据，不含正文）；`stream_one_block` 表示正文 >0 且只下发过 1 个分片。
- **`responseStore` 确定性淘汰**：同毫秒创建多个 response id 时，容量淘汰改按单调 `seq` 而非
  `createdAt`，避免固定时钟/同时间戳下随机淘汰；`TestResponseStoreScopeTTLAndCapacity` 不再抖动。
- **测试**：`TestStreamViaPublicReconnectsWithCursorAndContinuesPrefix`（断流重连、cursor、前缀去重、
  `stream_reconnects`）、`TestEarlyStreamStatsTrackChunksAndGaps`、`TestRealtimeTerminalOnlyConfigurable`、
  `TestRealtimeTerminalOnlyAndSubscribeWaitConfig`（默认/环境变量/显式空数组覆盖）。

### 11.10 2026-12-18 审计加固（10 项）

1. **配置并发安全**：`Config` 增 `mu`（RWMutex）与 `ModelsSnapshot/SetModels/APIKeysSnapshot/SetAPIKeys`；
   面板保存模型策略/命名 key 时串行化并原子替换配置；`Config.Save` 改为同目录临时文件 + fsync + chmod 0600
   + 保留原 uid/gid + rename，避免并发写入撕裂。服务端 `/v1/models` 与模型过滤均读快照。
2. **Realtime Hub 慢消费者隔离**：`dispatch` 非阻塞发送，队列满直接摘除并 `markLost` 该订阅，不再阻塞
   readLoop；`HubStats.slow_drops` 与 `/metrics capy2api_realtime_slow_subscriber_drops_total` 可观测；
   SSE 写入和心跳加 30s 写超时（`statusWriter` 实现 `Unwrap` 支持 `http.ResponseController`），客户端断开后
   流式回调返回错误。
3. **SSRF 加固**：远程图片拉取 dial-time 拒绝 CGNAT/Tailscale（100.64/10）、文档/基准/组播/保留段与
   IPv6 特殊前缀（NAT64/6to4/ULA 等），校验响应声明 Content-Type 与实际图片魔数一致（当时仅允许位图；2026-12-18 二轮起改为合法 SVG 可接受，HTML 伪装图片仍拒绝，见 §11.11）。
4. **管理面鉴权收紧**：`/status`、`/metrics` 只接受 legacy/master API key（命名推理 key 401）；
   `keyGate` 无凭据时 fail-closed；面板未配置 `api_key` 返回 503 `panel_disabled`；`/status` 账号 UID
   哈希化并清空 Email/Name/Org，`/metrics` 的 `uid` 标签为 `acct-<sha256 前 6 字节>`。
5. **usage 回填**：流式终态与同步 `fetchTurnUsage` 解耦；两次尝试间加 200ms 退避；日志带 `req=<id>`。
6. **上传错误分类**：`POST /files` 的 5xx/传输错误/畸形 JSON/目标数量不匹配，以及 target 缺字段/非法 URL
   均归为 `fileUploadError`（`StorageFailure`，HTTP 503，不惩罚账号池）；401/403/429/4xx 保留 `StatusError`
   供池分类；传输错误文案不泄露上游 URL。
7. **Responses 映射与 client 缓存**：`responseStore` 用过期最小堆 + 插入顺序链表实现 O(log n) 过期/淘汰，
   并在 `pool.session_persist` + `data_dir` 下 5s 周期/退出原子落盘 `responses.json`、启动恢复；出站
   `publicClient` 缓存上限 64 项/30 分钟 TTL，淘汰时 `CloseIdleConnections`，面板删号经 `ClientCache`
   显式驱逐。
8. **模型能力不硬编码**：删除 `visionModelPrefixes/modelSupportsImage/modelModalities/decorateModelObject`；
   `/v1/models` 不注入 `modalities`/`supports_vision`/`supports_reasoning`，能力由上层 AI Agent 声明。
9. **流式分歧可观测**：`earlyStream` 记录 `Divergences` 并回调 server 原子计数；`reqlog.Event` 增
   `stream_divergences`；日志含 `req=<id>`；`/status.stream_diagnostics` 与
   `/metrics capy2api_stream_divergences_total`、`capy2api_stream_single_block_turns_total` 暴露。
10. **测试与指标**：新增 `by_model`（每模型请求数/成功率/TTFT p50/p95，Prometheus
    `capy2api_model_ttft_p50_ms/p95_ms`）；补充 config 并发/原子写、面板并发保存与 fail-closed、Hub 慢消费者、
    CGNAT/保留网段与 MIME 校验、管理面鉴权与脱敏、response 持久化、client 缓存、上传分类、流式分歧等单测；
    `go test -race ./...` 全通过；日志关键路径（public SSE 重连/done/stats、realtime、usage fetch、SSE 写错误）
    统一带 request_id。

### 11.11 2026-12-18 二轮审计加固（10 项 + 通用附件）

1. **API key 作用域与配置校验**：`config.ValidateAPIKeys` 校验命名 key（禁止保留名 `default`、name/key 不重复、
   key 不等于主 key、RPM/MaxConcurrent 非负、models 去重并规范化），`Load` 与面板 `SetAPIKeys` 共用；
   `keyIdentity`/`keyState` 增加稳定 `scope`（主 key `default`，命名 key `key-<sha256 前 16 字节 hex>`，改名不变），
   会话粘性键按 scope 隔离，避免改名串会话或不同 key 共用 namespace。
2. **通用附件与安全边界**：`chatImage.Kind` 区分 image/file；OpenAI Chat `image_url/input_image/image` 与
   `file/input_file/document`、Anthropic `image/document`、Responses `input_image/input_file/file/document`
   统一解析为图片与文件附件。每轮最多 8 个、单个 20MB、总 40MB、并发解析上限 4，按 `mediaType+sha256(data)` 去重；
   `file_id:` 返回明确 400（提示改用内联 base64/`file_data` 或公开 URL）；`unsupported://` 明确 400。
   data URI 增加解码上限；图片块必须真实图片字节，支持 PNG/JPEG/GIF/WebP/AVIF/HEIC 与合法 XML 根 `<svg>` 的 SVG，
   HTML 伪装图片拒绝；文件块保留合法声明 MIME（如 `text/html`、`image/svg+xml`、`application/pdf`、`text/plain`），
   空/octet-stream 回退嗅探/扩展名；MIME 经 `mime.ParseMediaType` 去参数并校验 token 防 header 注入；
   文件名去路径/控制字符、限 200 字节且按 UTF-8 边界截断；远程抓取保留 SSRF 公网校验、dial-time 防护、20MB 与
   重定向上限；请求体通用上限 32MB。网关不渲染/执行附件，只上传至 Capy。
3. **流式 SSE 写失败传播与 usage 有界回填**：`sseStream` 增 `onWriteErr`/`writeFailed`，首次写失败调用回调取消
   上游 stream context，text/reasoning/tools sink 写入前后检查 `st.Err()`，心跳与数据帧共用写 deadline/失败路径；
   `fetchTurnUsageBounded` 在流式终态帧前最多等待 350ms 回填 usage，未完成则终止等待并交由异步 collector 续记。
4. **Responses 持久化加固**：`responseStore` 增 `saveMu` 串行化保存；过期堆压缩保持 ≤2×items+64；
   主文件缺失/损坏回退 `.bak`；`SetPersistPath` 合并内存与磁盘条目并由 `.bak` 恢复 dirty/gen；临时文件唯一命名
   +0600+write/fsync/close+rename，并备份旧主文件为 `.bak`，保存后同步目录。
5. **Realtime Hub 订阅重试与指标**：`hubSub.isLost` 检测断线/摘除；`Subscribe` 最多 3 次尝试（先 ensureConn，
   锁内确认连接未变后注册，ack/lost 失败走清理或重试）；`earlyStream` 持久 Hub 路径最多重订阅 2 次（指数退避
   150ms 起），`realtimeResubscribes` 计数；慢订阅者回调锁外触发进程级 `realtimeSlowDrops`。
6. **缓存亲和选号**：`pool.cache_affinity`（默认 true）维护 `prefixKey -> accountUID` 亲和表（TTL 6h、上限 2048），
   `AcquireModelPinnedAffinity` 在 preferUID 之后、加权/轮询之前软优先命中 live 账号；缓存命中且 fresh 的回合
   `RecordCacheAffinity` 记录亲和；`CacheAffinityLookups/Hits` 接入 Prometheus。
7. **Prometheus/状态规范化**：`renderMetrics` 单次快照、按名排序、所有 family 补 HELP/TYPE、标签按 Prometheus
   规则转义（`\\`、`\"`、`\n`，控制字符替换空格）；新增 `capy2api_cache_affinity_*`、
   `capy2api_realtime_resubscribes_total`、`capy2api_invalid_tool_calls_total` 及按模型 cache/stream 系列指标；
   `/status.stream_diagnostics` 增加 `realtime_slow_drops_total`/`realtime_resubscribes`/`invalid_tool_calls_total`。
8. **工具调用鲁棒性**：工具名去重排序；正文含 sentinel 但既无平衡 envelope 对象也不以 `{` 开头时按普通散文处理，
   不再误报 `invalid_tool_call`；真正畸形 envelope（含强制 tool_choice 重试仍失败/无输出合成失败）计入
   `invalidToolCalls` 并暴露指标。
9. **测试覆盖**：新增 `internal/config/keys_validate_test.go`、`internal/pool/cache_affinity_test.go`、
   `internal/server/audit_hardening_test.go`，更新 `media_ssrf_test.go`（SVG 合法接受、HTML 伪装仍拒绝）与
   `hub_slow_test.go`（slow drop 回调计数）；覆盖附件多协议解析、MIME/文件名、key scope、Responses `.bak`
   恢复/合并/并发保存、SSE 写失败只回调一次、指标转义与新增指标。
10. **162 部署与线上验证（2026-12-18）**：Linux amd64 二进制
    `dist/capy2api-linux-amd64-audit2` 9,293,984B，SHA256
    `a635adf463679fe66e27b2de046b5e20f0a46d23c04fd11a6ad2ed2ea96886e7`；备份
    `/opt/capy2api/capy2api.bak-20261218-pre-audit2` 与 `config.json.bak-20261218-pre-audit2` 后覆盖重启；
    healthz `2/2` 设备在线，config 保持 `capy2api:capy2api 600`；旧回归 `verify_auditfix2.py pre/post` 全通过，
    `verify_audit2_new.py` 全通过（Chat HTML、Chat SVG 图片、Anthropic HTML document、Responses PDF 附件均 200 且
    usage 非零，`file_id` 明确 400，HTML 伪装图片 400，新指标齐全）；无 error/panic/timeout 日志。

### 11.12 2026-12-18 三轮审计加固（10 项）

1. **缓存亲和表与容量感知选号**：缓存亲和表改为严格上限 + LRU/TTL 淘汰（不会无限增长），
   `AcquireModelPinnedAffinity` 在选择账号时结合负载/容量状态，避免软亲和把请求压到满载账号。
2. **API Key 热更新与配置保存**：面板保存命名 key 时重建 `keyGate` 保留已有 `keyState` 运行态
   （RPM/并发桶、计数不丢）；`Config.Save` 保存前执行 `ValidateAPIKeys`；面板保存失败同时回滚
   配置快照与运行时 key 表，查询/保存互不撕裂。
3. **附件预算前置与真去重**：data URI 解码前按 `DecodedLen` 预检预算，流式累计总量限制，单轮
   共享预算与解析并发控制；同内容附件按 `mediaType+sha256` 去重但保留全部**文件名别名**与出现次数，
   上游上传复用同一 FileID 且只 declare/PUT 一次。Capy 会以 400 拒绝同一条消息 `files` 数组中重复的
   `fileId`，因此最终只发送唯一文件引用，别名与出现次数改由提示词中的
   `[Attachment note: identical attachments were deduplicated; ...]` 传递（`attachmentAliasNote`）。
4. **跨轮与跨协议附件还原**：历史轮附件在重建 jam、换号或 compaction 时按配额重传（跳过失效链接并
   按 `freshJamMedia` 缓存顺序）；支持 Anthropic `tool_result` 内嵌图片/文档、`document source.type=content`、
   Responses `function_call_output` 内嵌 `input_image`/`input_file`；修复仅含 tool 消息（无 user 消息）续轮时
   `turnAttachments` 丢失尾部附件的问题。
5. **非附件校验前移**：模型解析、模型白名单、命名 API Key 的 `models` 限制、`tool_choice`/工具定义、
   基础消息校验在附件解析/下载之前执行；非法模型/Key 模型限制返回 403，非法工具策略返回 400，
   不再触发附件 URL 请求或大文件解码。
6. **Responses 持久化备份恢复**：损坏主文件隔离后回退 `.bak`，修复“加载损坏主文件后保存覆盖 `.bak`”
   的问题；支持“恢复 → 保存 → 再次损坏”循环；临时文件 0600 + fsync + rename，旧主文件保留为备份。
7. **Prometheus 累计与窗口分离**：`capy2api_*_total` 改为进程生命周期单调计数器（基于 `reqlog.Lifetime`，
   含按 key 的 `capy2api_key_completed_total`），窗口统计只用于 `/status` 与 `_window`/gauge 指标；
   窗口滚动不再让 `_total` 下降。
8. **Realtime Hub 订阅生命周期治理**：上游退订延迟发送并设 grace 窗口，grace 内重新订阅直接复用现有
   上游订阅（不重复 subscribe/unsubscribe）；新增 per-jam/total 订阅表上限、subscribe 重试/超时/退订失败/
   限流拒绝指标（`capy2api_realtime_subscribe_retries_total`、`_subscribe_timeouts_total`、
   `_unsubscribes_total`、`_unsubscribe_errors_total`、`_subscription_limit_rejects_total`）；
   Close/定时器退出清理 `unsubTimers` 且不再发上游退订。
9. **附件 MIME 规范化**：按声明 MIME / Magic 嗅探 / 扩展名优先级解析；JSON/Markdown/CSV 等文本格式不再被
   误判为通用 `text/plain`；图片块严格校验真实字节（SVG 必须为合法根 `<svg>`，HTML 伪装仍 400）；
   声明 MIME 去参数并做 token 校验防 header 注入。
10. **流式尾部延迟与线上验证面**：
    - `upstream.streaming_usage_wait`（默认 `0`，移除原先硬编码的 350ms 终态前同步等待）与
      `upstream.streaming_usage_wait_by_model`（最长前缀匹配，负值归一为 0）；`wait=0` 时流式终态前
      跳过同步 usage 回填，仍由异步 collector 补记。
    - `collectTurnCache` 后台并发限制为 8，满时计数 `cache_collector_skipped_total` 并跳过；
      `/status.stream_diagnostics` 与 Prometheus `capy2api_cache_collector_skipped_total` 暴露。
    - 新增测试 `internal/server/r3_audit_test.go`（预算/MIME/去重别名、Anthropic/Responses 嵌套与 tool-only
      续轮、历史附件重建、`uploadTurnMedia` 唯一引用与别名说明、Responses 多轮 corrupt 恢复与备份保护、lifetime
      计数器跨窗口滚动、校验前移零附件请求、`streamingUsageWaitFor` 覆盖与 collector 饱和计数）及
      `internal/realtime/hub_lifecycle_test.go`（延迟退订/grace 复用、subscribe 超时、订阅上限、Close 清理）。
    - 162 线上部署与验收：首版 `dist/capy2api-linux-amd64-audit3`（9,363,616B，SHA256
      `08c3193230b0aeaf5ceea817dd8fc646447f58eddef5fd1ca5d54a8ae8af8a51`）部署后线上验证发现同内容
      不同文件名附件虽只上传一次，但重复 fileId 描述被 Capy 以 400 拒绝（流式 HTTP 200 内实际为 SSE error
      frame）；修复后最终部署 `dist/capy2api-linux-amd64-audit3b`（9,371,808B，SHA256
      `1B2205D5627979B6BE35370E720F3DB79064D7DC260EFB3679D4B49344DAE3E0`），备份仍保留
      `capy2api.bak-20261218-pre-audit3` 与 `config.json.bak-20261218-pre-audit3`；
      `verify_audit3.py`（已加“流内必须实际出现 OK 且无 error 字段”校验）线上全通过：`/healthz`
      双设备在线、`/status` 401/200 脱敏、新指标齐全、Chat/Anthropic 流式 200、HTML 附件 200、同内容
      `a.csv`/`b.csv` 别名请求 200 且返回 `OK`（4.69s）、HTML 伪装 400、`file_id` 400；面板创建
      `a3-lim-*`/`a3-rpm-*`/`a3-conc-*` 三个命名 key 并热生效（列表脱敏、重复名/保留名 `default` 400、
      非法保存后运行态 key 仍可用）；命名 key 模型限制 403 且 0.00s 内未触发附件下载、非法 `tool_choice` 400；
      RPM=1 第二次 429 `rate_limit_exceeded`、`max_concurrent=1` 并发第二请求 429 `concurrency_limit_exceeded`；
      Responses `previous_response_id` 跨 key scope 400、同 key 续聊 200；`/metrics` 出现命名 key lifetime
      计数且请求完成总数由 2 增至 18；`finally` 恢复 `api_keys=[]` 后命名 key 401、master 200、磁盘配置无
      `api_keys`；`journalctl` 复查无 error/exchange failed/panic/timeout/diverged。
    - 同轮发现并修复 162 运维配置问题：`/opt/capy2api` 为 root 所有且 systemd 仅把 `config.json` 单文件列
      入 `ReadWritePaths`，导致原子保存创建 `.config-*.tmp` 报 `read-only file system`；已 chown
      `capy2api:capy2api /opt/capy2api` 并新增 drop-in
      `/etc/systemd/system/capy2api.service.d/20-panel-config-write.conf`（`ReadWritePaths=/opt/capy2api`），
      重启后命名 key 保存/恢复成功。面板保存后 `config.json` 会写出展开默认值后的完整配置（约 2.4KB，
      保持 `capy2api:capy2api 600`，`api_keys` 为空）。

**限制/说明**：公开 SSE 在最后一个正文增量后仍约有 0.5–1.0s 的上游终态确认延迟（线上多次实测 Anthropic 流
`content_block_delta -> message_stop` 约 494–1049ms），移除的是网关额外 350ms usage 等待，无法消除上游终态延迟；
默认 `streaming_usage_wait=0` 时若上游流内无 usage，客户端流内 usage 可能为 0（异步日志/指标仍补记）；
`realtime/hub.go` 延迟退订在持锁路径写上游 subscribe/unsubscribe（单测通过，未做高并发压测）；
附件超大文件边界（20MB/40MB）仍仅单测；全量 `go test -race ./...` 已在本地通过。

---

## 12. 流式提前收尾、usage 采集、原生工具桥接与常驻实时连接（2026-12-26）

### 12.1 指令改写与回合提前收尾

- **message_user 交付指令**：`plainTextInstruction` 改为要求模型直接调用 `message_user`，`state="final"`，
  完整回答放在 `text` 字段，并声明普通 text 不交付给用户、不得调用其他工具/命令/文件。此前“只用文本回答、
  不要工具”的写法会被 Capy `delivery_reminder` 拒绝并补跑第二个 `message_user` 回合，平白多 4–6s。
  162 真机探针：particle 14.4s→4.9s（首字 10.3s→3.95s），deepseek 7.95s，glm 5.58s，均单回合直达。
- **流式早收尾**：realtime `run-end` 到达后等待 `earlyFinishGrace=250ms` 让残留 delta 落地，若已有内容交付
  则取消 public SSE 流并返回成功（`markCursorResync`），不再空等 public 流直到上游超时。公开 SSE 对最终答案
  从不发 `done` 帧，这是旧路径“正文完成后还等 5–6s”的根因。
- **new jam 订阅顺序**：新建 jam 不再在 `CreateJam` 前 `announceJam(preJamID)`；jam 不存在时 subscribe 不会
  ack，旧顺序必然触发 `subscribe retry ... ack not received`。改为 `CreateJam` 返回后再 `announceJam`，同时
  `realtime.subscribe_wait` 默认 0→800ms。
- **预热占位订阅**：`createPrewarm` 在 jam ready 后立刻 `hub.Subscribe(jamID)` 持有占位订阅，真实请求
  `takePrewarm` 时先释放占位再发消息；上游订阅在 `realtime.unsubscribe_delay`（默认 5m）内保持，真实回合
  走 hub 已订阅快路径。

### 12.2 流式 usage 采集

- realtime `turn-end` 的 `eventId` 即已提交 assistant 事件 ID：`earlyStream` 记录
  `terminalEventID/turnOutcome`，流式 `include_usage` 走 `fetchTurnUsageBoundedForEvent`，在
  `upstream.streaming_usage_wait`（默认 1500ms，可按模型前缀 `streaming_usage_wait_by_model` 覆盖）内查
  `ListEvents(limit=20)` 并按 eventId 精确取 usage；带 eventId 时**不再猜测其他 assistant 事件**，避免把
  同一回合更早的拒答/计划消息用量算到本次请求。公开流内无 usage 时客户端 usage 由该有界补查提供。

### 12.3 原生 tool_use 桥接（`tools_mode`）

- 默认 `upstream.tools_mode="envelope"`：沿用 JSON envelope 提示词（仍改为 `message_user state=final` 交付）。
- `tools_mode="native"`（或请求体 `tools_mode`/`client_tools` 字段）：指令要求模型使用原生 tool-calling
  调用客户端工具，失败时回退 message_user 文本内 JSON envelope。
- 两条捕获通道：realtime `llm-event` 的 `tool-call` delta，以及轮询 assistant payload 的 `tool_use` block；
  经 `nativeToolResolver` 按精确名→小写→族（bash/shell→command、read/view→read、edit/replace→edit、
  write/create→write、grep/search→search、list→list）唯一匹配到客户端声明的工具，跳过 Capy 内置保留工具
  （`message_user`/`end_turn`/`update_plan`/`update_todo_list`/`request_user_input`）。参数经别名归一
  （`cmd/script/input→command`、`path/file→file_path`、`old_str→old_string` 等；bare string 绑定到唯一
  required 字段），required 缺失/空白/null 直接拒绝。按事件键与参数签名去重，避免 realtime 与轮询重复计数。
- 回合结束时将捕获的调用渲染为 `{"capy_tool_call":...}` / `{"capy_tool_calls":[...]}` 交给现有
  `toolGate`，因此 OpenAI Chat / Anthropic Messages / Responses 三个适配器输出的都是标准 `tool_calls`，
  正文不会泄漏 envelope JSON。未知工具名与内置工具静默忽略。

### 12.4 指标与日志口径

- TTFT 只统计流式请求（`reqlog`：`TTFTSamples`/`ByModel.TTFT` 加 `e.Stream &&` 条件；非流式不写 TTFT）。
- 新增 `stream_turns`、`stream_burst_turns`（`Snapshot`、`LifetimeStats`、Prometheus
  `capy2api_stream_burst_turns_total` / `capy2api_model_stream_burst_turns_total`）与
  `stream_diagnostics.burst_turns`；一次流式正文只有 1 个 chunk 或首末 chunk 间隔 ≤100ms 记为 burst。
- 账号池 `sticky_wait_instant` 单独统计“命中粘性亲和但无需等待”的次数；`sticky_wait_*` 只在真正等待路径累加。
- `device_tunnel.verbose_logs` 默认 false：隧道控制帧除 open/close 外不再逐帧打日志（旧版每秒打印
  `<- ping` 刷满 syslog）；`session-config` 仅保留一行脱敏日志。
- `realtime.keepalive_interval` 默认 30s：`StartRealtimeKeepalive` 启动时为每个已登录账号建 hub 并后台拨号，
  每 30s 补建新账号；`Hub.keepaliveOnce` 无连接时后台拨号、有连接时 `Ping` 并在失败时 `connLost`，避免
  半开连接拖到真实回合才暴露。