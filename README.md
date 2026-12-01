# ttft-retry —— CLIProxyAPI 插件：首字超时丢弃重试

给 CLIProxyAPI（CPA）用的原生插件。它接管 `deepseek-v4.1` 这类走 OpenCode Go 的模型，
在**上游迟迟不给第一个字节**时主动丢弃这次尝试、原样重发，用 20 秒的弃单预算换掉
85 秒的干等。

- 插件 ID：`ttft-retry`
- 版本：`0.2.2`
- 产物：`build\ttft-retry-v0.2.2.dll`（Windows amd64，CGO 构建的 Go `c-shared`，纯标准库、无外部依赖）
- 目标宿主：CLIProxyAPI v8.1.3（ABI 1 / schema 1）
- 自带网页控制台：`http://127.0.0.1:8317/v0/resource/plugins/ttft-retry/console`

**v0.2.2 起：插件不保存任何 base_url / API Key。** 上游实时取自网关 `config.yaml` 里已配置的
OpenAI 兼容服务（`openai-compatibility` 段），在控制台「接管模型」页勾选
`服务::模型` 即接管——沿用该服务自己的 base_url、密钥与请求头，无需手填、也不会二次落盘。
网关里改了服务配置，插件热重载后自动跟上；服务被删除时对应勾选失效并在日志提示。

---

## 1. 为什么是插件，而不是在前面套一层代理

CPA 有一条硬规则（`config.example.yaml`）：

> If the same provider is configured as OpenAI-compatible, the native executor wins.

也就是说，只要 `openai-compatibility` 里配了那个 provider，任何插件的 executor 都不会被用来
「包一层」它。所以想插手请求，只有一条路：

1. 声明 `model_router` 能力，在**模型→provider 解析和鉴权选择之前**把 `deepseek-v4.1` 劫走；
2. 同时声明 `executor` 能力，自己成为这条请求的最终执行者：自己发上游、自己把 SSE 分片
   推回宿主、自己把上游的 `usage` 原样带回，面板里的 token / 缓存命中才不会失真。

插件跑在网关进程内，随网关启停，不需要额外的守护进程或第二个端口。

```
agent ──► CPA(8317) ──► [插件 ttft-retry] ──► https://opencode.ai/inference/go/openai/v1
                    └─ 模型路由阶段把 deepseek-v4.1 交给插件执行器
```

## 2. 工作方式

一次客户端请求在插件里是这样走的：

1. `model.route`：`model` 命中已勾选的服务模型（勾选 `zhen::deepseek-v4.1` 会同时覆盖
   `deepseek-v4.1` 与 `deepseek-v4.1-flash` 两个客户端名）
   → 返回 `{Handled:true, TargetKind:"self"}`，交给自己的执行器；其他模型返回未处理，
   完全走 CPA 原生通道（插件对它们零影响）。
2. `executor.execute_stream`：立刻把 `200 + text/event-stream` 头还给宿主，然后在一个
   goroutine 里干活。
3. 每轮尝试有 **20 秒的首字预算**。这个预算**从请求发出那一刻就开始计时**——包括等待上游
   响应头的时间。实测 OpenCode Go 的响应头本身就要 3–10 秒，甚至更久，所以「拿到 header
   之后才开始计时」的实现等于没有超时。
4. 预算内没等到第一行 `data:` → 丢弃这次尝试（取消 ctx、关连接）、**原样重发**：
   同一个 `x-opencode-session`、同一份 body。前缀缓存因此不会丢（实测重发命中率 99.96%）。
5. 最多 3 次尝试，总预算 80 秒。**最后一次尝试吃满剩余预算**，不会出现「三次 20 秒用光
   预算、第三次还没跑完就放弃」。
6. 一旦上游吐出第一个字节就**锁定**，之后逐行透传，绝不中途换连接。
7. 等待期间给下游发 SSE 注释 `: keep-alive`（默认每 5 秒），避免客户端自己先超时。
8. 上游返回 408/409/429/5xx → 重试；401 等非重试状态码原样透传给客户端。
9. 出门前把 `usage.opencode.allowance` 复制成 `usage.cost`（见第 6 节）。

## 3. 安装

把 DLL 放到：

```text
<cpa-core>\plugins\windows\amd64\ttft-retry-v0.2.2.dll
```

文件名规则：`<id>-v<version>.dll`。放进去之后宿主要在**下一次 ApplyConfig 或进程启动**时才会发现
它，然后 quiesce 旧实例、加载新实例（热重载，请见第 8 节）。宿主的 `plugin.register` 要求
metadata 的 `Name`/`Version`/`Author`/`GitHubRepository` 四项都非空，缺一项会被判无效、退回
`registered:false`。

在 `config.yaml` 的 `plugins:` 段里加（GUI 保存后会按字母序重排键，但会保留全部键）：

```yaml
plugins:
  enabled: true
  configs:
    ttft-retry:
      enabled: true
      priority: 0
      first_byte_ms: 20000
      max_attempts: 3
      total_ms: 80000
      commit_after_ms: 2500
      keepalive_ms: 5000
      debug: true
```

接管哪些模型**不在这里配**：打开控制台，在「接管模型」页勾选网关服务里的模型，保存即可。

改完这份 config，宿主会在约 5 秒内重新下发 `plugin.reconfigure`，参数**即时生效**，不用重启。

> ⚠️ 在 GUI 里保存配置时，GUI 会重写整份 `config.yaml`。实测它会**保留**插件块的每个键，
> 但可能把 `enabled` 写回 `false`。装完或改完 GUI 配置后，回来确认这一项是 `true`。

## 4. 参数

| 键 | 默认 | 说明 |
| --- | --- | --- |
| `enabled` | — | 关闭后 `model.route` 一律放行，等于没装 |
| `first_byte_ms` | `20000` | 单次尝试的首字预算（含等响应头） |
| `max_attempts` | `3` | 最多尝试次数 |
| `total_ms` | `80000` | 一次客户端请求的总预算 |
| `commit_after_ms` | `2500` | 开始发 keep-alive 前的静默期 |
| `keepalive_ms` | `5000` | keep-alive 间隔 |
| `debug` | `false` | 预留开关（当前诊断日志恒开） |

上游地址 / API Key / 请求头 / 模型映射**不再是配置项**：全部实时取自被勾选的网关服务。

### 4.1 预设：保守 / 均衡 / 激进 / 自定义

控制台的「重试策略」页顶部有四个预设按钮，点一下就把下面五个数字填好：

| 预设 | 首字预算 | 尝试次数 | 总预算 | 提交前静默 | 保活间隔 | 适合 |
| --- | --- | --- | --- | --- | --- | --- |
| 保守 | 30000 | 2 | 120000 | 3000 | 8000 | 长文本、宁可多等也不想被丢弃 |
| 均衡（推荐） | 15000 | 3 | 80000 | 2500 | 5000 | 默认；按实测 20s 阈值附近取值 |
| 激进 | 8000 | 4 | 60000 | 2000 | 3000 | 交互式短请求，最坏情况更早报错 |
| 自定义 | — | — | — | — | — | 手动改任意数字，页面自动切到这一档 |

页面加载时会按当前生效值自动反推属于哪一档，所以重启、重装后状态不会迷路；预设只是
「批量填表」，落盘仍然是那五个独立参数，`config.yaml` 结构不变。

## 5. 网页控制台（不用改配置文件）

浏览器打开：

```text
http://127.0.0.1:8317/v0/resource/plugins/ttft-retry/console
```

页面分四个标签：**接管模型**（左侧服务列表、右侧模型勾选、顶部「已勾选」chip 点 × 移除）、
**重试策略**（`first_byte_ms` / `max_attempts` / `total_ms` / `commit_after_ms` /
`keepalive_ms` / `debug`）、**运行状态**（接管次数、超时丢弃、重试成功、失败 + 最近 40 条事件）、
**关于**（当前生效配置与版本）。保存后**下一次请求立即生效**，不需要重启内核，也不碰
`config.yaml`。

页面顶部有 **自动 / 暗 / 亮** 三个主题按钮：「自动」优先跟随宿主/系统的
`prefers-color-scheme`，读不到时嗅探宿主页面背景亮度决定，切换后实时生效。

同样内容的 JSON 快照在 `.../v0/resource/plugins/ttft-retry/state`（`config` / `source` /
`stats` 三段，不含任何凭据与请求头），可以直接 `curl` 或用监控脚本轮询。

实现方式：插件注册了 4 条资源路由（`/console`、`/save`、`/reset`、`/state`）。宿主把带
`Menu` 的 GET 路由挂到 `/v0/resource/plugins/<id>/` 下，**命令行输入即可访问、不需要管理密钥**
（宿主的资源通道明确不做管理鉴权）。为了防跨站改写，页面里嵌了一个随机 token，`/save` 和
`/reset` 必须带上它。

保存落盘在：

```text
<cpa-core>\ttft-retry-settings.json
```

内容只有策略参数 + `picks`（形如 `zhen::deepseek-v4.1` 的勾选清单），**不含 base_url 和密钥**。
优先级：**`ttft-retry-settings.json` > `config.yaml` 的插件块**——也就是说页面改过一次之后，
再改 `config.yaml` 里这几项不会覆盖页面里的值；要回到配置文件的值，点页面上的「恢复默认」
（或删掉这个 json）再重载。

> 资源路由必须逐条注册：宿主只把插件**声明过**的路径交给插件，没声明的路径直接 404。

## 6. 费用回填

CPA 自己的计费只认载荷里的标准字段：`usage.cost`、`usage.cost_in_usd_ticks`、
`usage.cost_details.*`。OpenCode Go 返回的是私有结构：

```json
"usage": {
  "opencode": {
    "billing_source": "go",
    "list_cost": 0.0000381,
    "allowance": 0.00002286
  }
}
```

`allowance` 才是这次请求实际扣的额度，但宿主不认识这个键，直接丢弃——这就是插件路由的请求
在面板里没有费用的原因。插件在转发 usage 帧之前把它映射成标准字段：

```json
"usage": {
  "completion_tokens": 24,
  "cost": 0.00002286,
  "opencode": { "billing_source": "go", "list_cost": 0.0000381, "allowance": 0.00002286 },
  "prompt_tokens": 31,
  "total_tokens": 55
}
```

只改含 `"usage"` 的那一行 `data:`，其余字节原样透传（流式和非流式都处理）。

回填之后，这些请求在网关的用量管道里就有了费用：`usage-records\usage.db` 的
`usage_inbox.raw_message` 里 `provider='ttft-retry'` 的行会出现
`"cost_details":{"cost":0.00130897}`，面板「请求明细」的费用列才有数可显示。
（`usage_events` 表本身没有 cost 列，费用走的是 `cost_details` 这条链路。）

## 7. 验证

注册状态（管理密钥 = GUI 里设的那个）：

```powershell
curl.exe -H "Authorization: Bearer <management-secret>" http://127.0.0.1:8317/v0/management/plugins
```

要看到 `registered:true`、`effective_enabled:true`，并且 `menus` 里有控制台入口：

```json
{"id":"ttft-retry","configured":true,"registered":true,"enabled":true,"effective_enabled":true,
 "path":"plugins\\windows\\amd64\\ttft-retry-v0.2.2.dll",
 "menus":[{"path":"/v0/resource/plugins/ttft-retry/console","menu":"TTFT 首字重试"}]}
```

运行日志在 `<cpa-core>\ttft-retry-plugin.log`（8 MB 自动轮转到 `.log.1`）。一次被重试的请求：

```text
14:20:16.594 rid=3 attempt 1/3 start model=deepseek-v4.1-flash wait=1.5s first_byte=1.5s
14:20:18.094 rid=3 header timeout attempt=1 after=1500ms
14:20:18.094 rid=3 attempt 2/3 start model=deepseek-v4.1-flash wait=1.5s first_byte=1.5s
14:20:19.594 rid=3 header timeout attempt=2 after=1500ms
14:20:19.594 rid=3 attempt 3/3 start model=deepseek-v4.1-flash wait=1m17s first_byte=1.5s
14:20:22.460 rid=3 got first line attempt=3 len=209 after=2865ms
14:20:22.460 rid=3 first byte ok attempt=3 bytes=209
```

（上面是 1.5 秒阈值下的压测记录，方便看清重试链路；生产值是 20 秒。）

## 8. 构建与部署

```powershell
.\build.cmd     # 产物 build\ttft-retry-v<version>.dll
.\deploy.cmd    # 拷到本机 cpa-core\plugins\windows\amd64\（可传别的 cpa-core 目录）
```

`build.cmd` 等价于：

```powershell
$env:CC='C:\msys64\ucrt64\bin\gcc.exe'
$env:CGO_ENABLED='1'
$env:CGO_CFLAGS='-O2 -march=x86-64'
$env:Path='C:\msys64\ucrt64\bin;'+$env:Path
go build -buildmode=c-shared -trimpath -ldflags "-s -w" -o build\ttft-retry-v0.2.2.dll .
```

`VERSION` 在 `build.cmd` / `deploy.cmd` 顶部，和 `main.go` 里的 `pluginVersion` 一起改。
依赖：Go 1.26+、MSYS2 UCRT64 的 gcc。产物只链接系统 DLL，宿主不需要额外运行时。

发新版流程（推荐用官方 toggle API，不用重启内核）：升 `VERSION`（和 `main.go` 的
`pluginVersion`）→ `build.cmd` → 拷 DLL 进 plugins 目录、旧 DLL 改名 `.old` →

```powershell
# 管理密钥在 GUI 的 config.toml: management-secret-key
Invoke-RestMethod -Method Patch -H @{Authorization="Bearer <密钥>"} `
  -ContentType 'application/json' -Body '{"enabled":false}' `
  'http://127.0.0.1:8317/v0/management/plugins/ttft-retry/enabled'
Start-Sleep 8
Invoke-RestMethod -Method Patch -H @{Authorization="Bearer <密钥>"} `
  -ContentType 'application/json' -Body '{"enabled":true}' `
  'http://127.0.0.1:8317/v0/management/plugins/ttft-retry/enabled'
```

disable 会让路由 404（真卸载，期间流量自动走 CPA 原生通道、不报错），enable 加载新 DLL。
确认管理 API 里 `metadata.version` 变了 → 再删旧的 `ttft-retry-v*.old`
（`.shadow\` 里的副本会留到进程重启）。

> 只把新版本 DLL 丢进目录**不会**被发现：宿主的插件发现只在 ApplyConfig（或启动）时执行。
> 实测改 `config.yaml` 触发文件监听这条路**不可靠**（16:40 后宿主对插件段不再 re-init），
> 请用上面的 toggle API。

## 9. 已知限制

- **keep-alive 可能被吃掉**：插件发的是 SSE 注释行 `: keep-alive`，CPA 在做协议翻译时大概率
  丢弃注释，所以 agent 端不一定能看到保活。它的主要作用是让插件到 CPA 这段连接不空转。
- **被丢弃的尝试仍然计费**：上游已经 prefill 的 token 会记进 allowance（前缀缓存命中时极少）。
  一次重试的成本远低于一次 85 秒的干等。
- **不做并行对冲**：同一个 `x-opencode-session` 会被路由到同一节点，对冲收益有限，还会双倍
  计费；换 session 对冲则会丢缓存、退回 30 秒冷启动。
- **只接管勾选过的 服务::模型**，其他模型行为与未装插件完全一致；全部取消勾选 = 插件空转。
- 非流式请求也支持，但语义是「整包超时」：`first_byte_ms` 覆盖从发请求到读完整个 body。
- **走插件路由的 usage 行没有 auth 信息**：router-self 路径宿主的 auth 为 nil，所以
  `auth_id`/`auth_index` 为空，token 语义被归到 `unclassified`；token / 缓存命中 / 费用本身正常。
- **3 次尝试、80 秒总预算之后仍然没首字就直接报错**：这是设计边界，不是无限制重试。

## 10. 与 `ttft-proxy` 的关系

同目录之外还有个独立的 `ttft-proxy`（Go 写的独立小代理，挡在 CPA 后面）。两者解决的是同一
问题：插件版更省事（随网关启停、参数面板下发、自带网页控制台、没有额外端口），独立代理版
则不需要改 CPA 的 provider 配置。当前生产环境用的是**插件版**。
