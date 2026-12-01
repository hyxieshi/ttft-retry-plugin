# ttft-retry —— CLIProxyAPI 插件：首字超时丢弃重试

上游迟迟不吐第一个字节时，丢弃这次尝试并原样重发（同 session、同 body，前缀缓存不丢），
用 20 秒的弃单预算换掉 85 秒的干等。首个字节一到即锁定连接，不再切换。

- 插件 ID `ttft-retry`，当前版本 `0.2.6`，目标宿主 CLIProxyAPI v8.1.3（ABI 1 / schema 1）
- 跑在网关进程内，随网关启停，不占端口、不需要守护进程
- 只接管你在控制台勾选的「服务::模型」，其他模型行为与未装插件完全一致
- 不保存任何 base_url / API Key：上游、密钥、请求头全部实时取自网关 `config.yaml` 里已配置的
  OpenAI 兼容服务

```text
agent ──► CPA(8317) ──► [插件 ttft-retry] ──► 上游（如 https://opencode.ai/inference/go/openai/v1）
```

## 安装

1. 把 `ttft-retry-v0.2.6.dll` 放到 `<cpa-core>\plugins\windows\amd64\`（文件名规则 `<id>-v<version>.dll`）。
2. 在 `config.yaml` 的 `plugins.configs` 里加插件块：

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
```

3. 打开控制台，在「接管模型」页勾选要接管的模型，保存。

> GUI 保存配置后会重写 `config.yaml`，可能把插件的 `enabled` 写回 `false`，改完回来确认是 `true`。

控制台地址：`http://127.0.0.1:8317/v0/resource/plugins/ttft-retry/console`

## 参数

| 键 | 默认 | 说明 |
| --- | --- | --- |
| `first_byte_ms` | `20000` | 单次尝试的首字预算，从发出请求时开始计时（含等响应头） |
| `max_attempts` | `3` | 最多尝试次数 |
| `total_ms` | `80000` | 一次客户端请求的总预算；最后一次尝试吃满剩余预算 |
| `commit_after_ms` | `2500` | 超过此时长仍无数据才开始给下游发保活注释 |
| `keepalive_ms` | `5000` | 保活注释间隔 |
| `enabled` | — | 关闭后一律放行，等于没装 |

控制台「重试策略」页顶部有三套预设 + 自定义，点一下批量填好上面五个数字：

| 预设 | 首字 | 尝试 | 总预算 | 适合 |
| --- | --- | --- | --- | --- |
| 保守 | 30s | 2 | 120s | 长文本，宁可多等也不想被丢弃 |
| 均衡（推荐） | 15s | 3 | 80s | 默认 |
| 激进 | 8s | 4 | 60s | 交互式短请求，最坏情况更早报错 |

页面按当前生效值自动反推属于哪一档；预设只是填表，落盘仍是五个独立参数。

## 控制台

四个标签：**接管模型**（勾选网关服务里的模型）、**重试策略**（预设 + 五个参数）、
**运行状态**（接管次数 / 超时丢弃 / 重试成功 / 失败 + 最近事件）、**关于**（生效配置与版本）。
保存后下一个请求立即生效，不用重启内核。

顶部 自动 / 暗 / 亮 三档主题，默认跟随宿主。

JSON 快照：`.../v0/resource/plugins/ttft-retry/state`，不含凭据，可直接轮询。

页面保存落盘在 `<cpa-core>\ttft-retry-settings.json`，内容只有策略参数和 `picks` 勾选清单。
优先级：该文件 > `config.yaml` 的插件块；点「恢复默认值」或删掉该文件即回到配置文件的值。

## 已知限制

- 被丢弃的尝试仍会计费（上游已完成 prefill 的 token），前缀缓存命中时极少。
- 保活注释可能被网关的协议翻译吃掉，agent 端不一定看得到；它主要防止插件到网关这段空转。
- 非流式请求也支持，但语义是整包超时：`first_byte_ms` 覆盖到读完整个 body。
- 走插件的请求 `auth_id` 为空（token 归到 unclassified），token、缓存命中、费用本身正常。
- 3 次尝试、80 秒后仍无首字就直接报错，这是设计边界。

## 构建

需要 Go 1.26+ 和 MSYS2 UCRT64 的 gcc：

```powershell
.\build.cmd     # 产物 build\ttft-retry-v<version>.dll
.\deploy.cmd    # 拷到 cpa-core\plugins\windows\amd64\（可传别处）
```

发版：改 `main.go` 的 `pluginVersion` 和 `build.cmd` / `deploy.cmd` 的 `VERSION` → 构建 →
拷 DLL 进 plugins 目录 → 用管理 API 关再开插件（或重启内核）让它加载新版本：

```powershell
Invoke-RestMethod -Method Patch -H @{Authorization="Bearer <密钥>"} `
  -ContentType 'application/json' -Body '{"enabled":false}' `
  'http://127.0.0.1:8317/v0/management/plugins/ttft-retry/enabled'
Start-Sleep 8
Invoke-RestMethod -Method Patch -H @{Authorization="Bearer <密钥>"} `
  -ContentType 'application/json' -Body '{"enabled":true}' `
  'http://127.0.0.1:8317/v0/management/plugins/ttft-retry/enabled'
```

只把新 DLL 丢进目录不会自动加载，必须走上面这步（或重启网关）。

## 费用回填

OpenCode Go 的 `usage.opencode.allowance` 才是实际扣费，宿主不认这个键；插件在转发 usage
帧时把它复制成标准的 `usage.cost`，面板「请求明细」的费用列才有数。只改含 `"usage"` 的
那一行 `data:`，其余字节原样透传。

## 相关

同目录外的 `ttft-proxy` 是同一思路的独立小代理（挡在网关后面、不需要改 provider 配置）。
当前生产用插件版。
