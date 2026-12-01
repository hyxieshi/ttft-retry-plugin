# 发布 ttft-retry 插件（商店上架流程）

> 调研结论（2026-12-01，官方文档 + 两个商店仓库 README）：
> 商店 registry 只登记指针；二进制永远放在**你自己插件仓库的 GitHub Release**。
> 官方商店 `router-for-me/CLIProxyAPI-Plugins-Store`（schema_version 1，宿主内置源）
> 与 ECPA 精选 `stark-shadow/ecpa-plugins-store`（schema_version 2，带 locales）格式互通。

## 硬性契约（安装器会校验，不满足 = 一键安装失败）

1. Release tag 必须是 `v + 点分数字`（如 `v0.2.3`）；**tag 即版本**，registry 里的 `version` 只是展示兜底。
2. 每个 release 必须带：
   - 每平台一个 zip：`ttft-retry_<version>_<goos>_<goarch>.zip`（版本号**不带 v**）
   - 一个 `checksums.txt`，sha256sum 格式：`<64位hash>  <zip文件名>`（两个空格）
3. zip **根目录**直接放动态库，文件名 = 插件 ID：`ttft-retry.dll` / `.so` / `.dylib`。
   嵌套目录、多个动态库、绝对路径、zip-slip、文件名不匹配 → 全部拒装。
4. `main.go` 里 `pluginRepository` / `pluginAuthor` 必须与 registry 条目一致（宿主按 `GitHubRepository` 找 release）。

## 发布步骤

### 1. 建仓（一次性）
```powershell
# 用 gh 或网页建公开仓库 hyxieshi/ttft-retry-plugin
git init ; git add . ; git commit -m "v0.2.3"
# 把 release-kit\workflow-release.yml 复制为 .github/workflows/release.yml
git remote add origin https://github.com/hyxieshi/ttft-retry-plugin.git
git push -u origin main
```
仓库里至少要有：`main.go` `ui.go` `services.go` `*_test.go` `go.mod`、
`release-kit/`（本目录）、README、LICENSE（MIT）、`logo.png`（128px+ 方图，registry 用）。

### 2. 发版
```powershell
git tag v0.2.3 ; git push origin v0.2.3
```
CI（workflow-release.yml）自动构建 windows/linux/darwin 三平台 zip + checksums.txt 并发 GitHub Release。
只想本地出 Windows 包：`powershell -File release-kit\build-release.ps1`（产物在 `release-kit\dist\`）。

### 3. 提 PR 进商店
- 官方商店：fork `router-for-me/CLIProxyAPI-Plugins-Store`，**只改 registry.json** 追加
  `release-kit\registry-entry.json` 这条；PR 描述里给：仓库 URL、latest tag、
  release 资产存在证据（截图/链接）、一句话能力描述。
- ECPA 商店（你 GUI 里那个）：fork `stark-shadow/ecpa-plugins-store`，按其 README 用
  Python 脚本编辑 registry.json（保序、`ensure_ascii=False`），`locales.zh-CN.description` 必填，
  logo 用真实 avatar id（`gh api repos/hyxieshi/ttft-retry-plugin --jq .owner.id`）。
- 更新版本**不需要**再动 registry（宿主读 latest release）。

### 4. 验证上架
```powershell
# 商店列表 + 本地安装状态
Invoke-RestMethod http://127.0.0.1:8317/v0/management/plugin-store -Headers @{Authorization="Bearer <mgmt-key>"}
# 一键安装/更新
Invoke-RestMethod -Method Post -Uri http://127.0.0.1:8317/v0/management/plugin-store/ttft-retry/install -Headers @{Authorization="Bearer <mgmt-key>"}
```

## 注意事项
- 版本首位保持 0（`0.x.y` = 预发布语义，用户约定）。
- 商店安装会覆盖 `plugins\windows\amd64\` 里的文件；我们手动部署时用的 `ttft-retry-v<ver>.dll`
  带版本后缀的文件名与商店的 `ttft-retry.dll`（zip 根名）不冲突——宿主按 ID 去重，
  上架后建议直接改用商店安装，删掉手动版本。
- 第三方来源可用 `plugins.store-sources:` 追加，无需 PR 也能让自己机器一键装
  （比如把 registry.json 放你自己仓库 raw 链接）。
