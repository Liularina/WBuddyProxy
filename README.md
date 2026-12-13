# WorkBuddy2API + Responses Proxy 使用说明

> 整理日期：2026-12-13
> 本机目录：`C:\workbuddy-free_windows`

---

## 一、这套东西是干什么的

让 **OpenAI Codex（桌面版 / CLI）** 能使用两类模型：

| 类别 | 模型 | 实际后端 |
|---|---|---|
| 云智助手（ctyun） | `yzzs_codex/deepseek-v4.1-flash`<br>`yzzs_codex/deepseek-v4-pro-0813-oc` | 天翼云 `eaichat.ctyun.cn` |
| workbuddy | `cn:deepseek-v4-pro` | 本地 workbuddy 网关 |

背景：新版 Codex（≥0.152）**只支持 OpenAI Responses API**（`/v1/responses`），
而 workbuddy 网关只提供 Chat Completions（`/v1/chat/completions`），且自带闭源 Web 面板。
因此加了一层轻量代理做协议转换与路由分流。

---

## 二、程序清单

全部位于 `C:\workbuddy-free_windows`：

| 文件 | 作用 |
|---|---|
| `wb2api.exe` | 原版 workbuddy 网关 + Web 面板（监听 7863） |
| `responses-proxy.exe` | 本协议转换代理（监听 7864） |
| `wb2api.log` | 网关日志 |
| `responses-proxy.log` | 代理日志 |
| `config.json` | 网关配置 |
| `auths\` | 账号凭证目录 |
| `data\state.json` | 网关状态 |
| `wb2api.exe.bak-original` | 原始网关备份（与当前 exe 哈希一致） |

> 源码另存于 `C:\Harness_Workspace\responses-proxy\`（`main.go`、`responses.go`、`go.mod`），
> Go 工具链：`C:\Harness_Workspace\go\go\bin\go.exe`（v1.24.5）。

---

## 三、架构 / 数据流向

```
Codex 桌面应用 / CLI
        │  全部请求发到 http://127.0.0.1:7864/v1
        ▼
responses-proxy.exe  (7864)
        │
        ├─ model 以 yzzs_codex/ 开头 ──► 天翼云 /ai/platform/v2/cp/openai/responses
        │                                 （原生 responses，替换 Authorization key）
        │
        └─ 其他 model（cn:*） ─────────► 转 chat 格式 ──► wb2api.exe (7863)
                                                      └─ /v1/chat/completions
                                                      └─ /panel  Web 面板

另：/v1/models、/healthz 等非 responses 请求 → 原样透传到 7863。
```

**关键点**：Codex 桌面应用切换模型时不会切换 provider，始终连 7864。
所以路由必须做在代理里，按模型名自动分流——这正是本代理的核心功能。

---

## 四、服务管理

两个服务由 [NSSM 2.24](C:\nssm-2.24\win64\nssm.exe) 托管，**开机自启、无窗口运行**。

```powershell
# 服务名
wb2api            # 网关 + 面板 (7863)
responses-proxy   # 协议代理 (7864)

# 常用操作（需管理员权限）
C:\nssm-2.24\win64\nssm.exe status  wb2api
C:\nssm-2.24\win64\nssm.exe stop    wb2api
C:\nssm-2.24\win64\nssm.exe start   wb2api
C:\nssm-2.24\win64\nssm.exe restart wb2api
C:\nssm-2.24\win64\nssm.exe restart responses-proxy
C:\nssm-2.24\win64\nssm.exe edit    responses-proxy   # 图形化编辑
```

也可用 `services.msc` 正常管理，显示名分别为：
- `WorkBuddy wb2api`
- `WorkBuddy Responses Proxy`

### 服务参数

| 服务 | 程序 | 工作目录 | 端口 | 日志 |
|---|---|---|---|---|
| wb2api | `wb2api.exe -config config.json` | `C:\workbuddy-free_windows` | 7863 | `wb2api.log` |
| responses-proxy | `responses-proxy.exe -listen :7864 -upstream http://127.0.0.1:7863 -ctyun-url https://eaichat.ctyun.cn/ai/platform/v2/cp/openai -ctyun-key <KEY>` | `C:\workbuddy-free_windows` | 7864 | `responses-proxy.log` |

> API Key 以命令行参数形式存在服务配置里，不在本文件中明文保存。

---

## 五、Codex 配置

配置文件：`C:\Users\Administrator\.codex\config.toml`

```toml
model_provider = "workbuddy"
model = "cn:deepseek-v4-pro"

[model_providers.workbuddy]
name = "workbuddy"
base_url = "http://127.0.0.1:7864/v1"     # 注意：指向代理，不是 7863
wire_api = "responses"                     # 新版 codex 唯一支持的协议
experimental_bearer_token = "<WORKBUDDY_API_KEY>"
requires_openai_auth = false

[model_providers.agent-config-sdk]         # 保留的云智助手 provider
name = "ctyunprovider"
base_url = "https://eaichat.ctyun.cn/ai/platform/v2/cp/openai"
wire_api = "responses"
experimental_bearer_token = "<CTYUN_API_KEY>"
requires_openai_auth = false
```

模型清单：`C:\Users\Administrator\.codex\agent-config-sdk-models.json`（3 个模型）：
- `yzzs_codex/deepseek-v4.1-flash` → 显示「云智助手/DeepSeek-V4.1-Flash-1017」
- `yzzs_codex/deepseek-v4-pro-0813-oc` → 显示「云智助手/DeepSeek-V4-Pro-0813」
- `cn:deepseek-v4-pro` → 显示「workbuddy / DeepSeek-V4-Pro」

### 环境变量要求

必须在用户级环境变量中设置（已配置，新开窗口自动生效）：

```
NO_PROXY = 127.0.0.1,localhost
```

**原因**：本机配置了 HTTP 代理，若不排除 localhost，Codex 访问 `127.0.0.1:7864` 会走代理并返回 `502 Bad Gateway: Unknown error`。

---

## 六、使用方法

1. 打开 **Codex 桌面应用**（或 CLI）。
2. 在模型选择器中选三个模型之一，全部可用：
   - 云智助手/DeepSeek-V4.1-Flash-1017
   - 云智助手/DeepSeek-V4-Pro-0813
   - workbuddy / DeepSeek-V4-Pro
3. 正常对话即可。工具调用（shell / 文件操作）均已验证可用。
4. Web 面板：<http://127.0.0.1:7863/panel>（Bearer token 为 `config.json` 里的 `api_key`）。

CLI 示例：

```powershell
$env:NO_PROXY = '127.0.0.1,localhost'
$env:no_proxy = '127.0.0.1,localhost'
& 'C:\Users\Administrator\AppData\Local\OpenAI\Codex\bin\f97869c762977708\codex.exe' `
  exec --skip-git-repo-check 'Say OK'
```

---

## 七、故障排查

| 现象 | 原因 | 处理 |
|---|---|---|
| `502 Bad Gateway: Unknown error` | 本机 HTTP 代理拦截了 127.0.0.1 | 确认 `NO_PROXY` 含 `127.0.0.1,localhost`；重开终端/应用 |
| `该模型不存在或无访问权限` (`model_not_found`) | 老会话锁定了另一个 provider；或模型发到了不认识它的网关 | **新建会话**再选模型；确认走 7864 代理 |
| `11102 model service not found` / `503 all accounts unavailable` | 云智助手模型没走天翼云路由 | 确认代理启动参数含 `-ctyun-url` 和 `-ctyun-key`，然后 `restart responses-proxy` |
| Web 面板打不开 | 7863 服务没起 | `nssm start wb2api`，看 `wb2api.log` |
| 模型列表里出现多余的「workbuddy」 | 老版 catalog 残留 | 已从 catalog 移除 `cn:auto`；若桌面仍显示，完全退出并重启桌面应用 |

日志位置：
- 代理路由日志：`C:\workbuddy-free_windows\responses-proxy.log`
  - `ctyun responses model=... -> 200` 表示云智助手走天翼云成功
  - `responses model=cn:... -> backend 200` 表示 workbuddy 走本地网关成功
- 网关日志：`C:\workbuddy-free_windows\wb2api.log`

---

## 八、重新编译代理（可选）

源码在 `C:\Harness_Workspace\responses-proxy\`。修改后：

```powershell
$env:GOROOT='C:\Harness_Workspace\go\go'
$go='C:\Harness_Workspace\go\go\bin\go.exe'
$env:PATH="$env:GOROOT\bin;$env:PATH"
$env:GOTMPDIR='C:\Harness_Workspace\gotmp'
$env:GOCACHE='C:\Harness_Workspace\gocache'
$env:GOMODCACHE='C:\Harness_Workspace\gomodcache'
Set-Location 'C:\Harness_Workspace\responses-proxy'
& $go build -o 'C:\workbuddy-free_windows\responses-proxy.exe' .
C:\nssm-2.24\win64\nssm.exe restart responses-proxy
```

---

## 九、安全提示

- 本目录中不含任何 API Key 明文（除 `config.json` 中网关自身的 key，属原有配置）。
- 代理的天翼云 key 存在 Windows 服务配置（注册表）中，以命令行参数形式传给进程。
- 如曾把 GitHub Token / API Key 粘贴到聊天或公开仓库，请及时在对应平台**撤销并重新生成**。
