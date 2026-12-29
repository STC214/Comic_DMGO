# Comic PC

Windows 漫画下载器。目前 `myreadingmanga` 下载链路由 Go 实现，并保留两条可切换的浏览器控制线路：

- `rod`：Rod + CDP，默认线路。
- `playwright`：Playwright-Go + CDP，备用线路。

两条线路共用相同 UI、任务状态、验证会话、图片校验、断点续传、实时速度和资源回收逻辑。

[最新发布与版本说明](https://github.com/STC214/Comic_DMGO/releases/latest) · [20261206101610 历史版本说明](docs/发布说明-20261206101610.md)

## 下载工作台

- 在网址框粘贴 MyReading 链接，点击「添加任务」或按 Enter。列表为空时可按提示新建任务或导入历史。
- 概览分别显示等待、下载中、暂停／验证、完成和失败；选中数量在任务列表标题旁显示。
- 窗口底部独立显示最近一次操作反馈，后台进度刷新不会覆盖提交结果或错误提示。

### 下载目录命名

自 [20261229161536](https://github.com/STC214/Comic_DMGO/releases/tag/20261229161536) 起，新任务默认以作品标题命名目录，不再加 `comic-`、任务编号或摘要。例如：

```text
download\[Moonkun] The Final Exam [Eng]\
```

- 如果同名目录已被占用，新任务使用 ` (2)`、` (3)` 等后缀，不覆盖已有文件。
- 中断后重试会优先找到属于同一任务的已有目录；即使原先占用纯标题名称的目录后来被移走，也会继续使用已创建的编号目录。
- 升级不会自动改名或搬迁历史目录，已有任务仍可在原目录续传。

## 当前下载流程

1. 使用真实 Chromium 和任务独立 profile 启动浏览器。
2. 浏览器以普通有头模式启动，但窗口在首次显示前移出桌面并隐藏。
3. 检测到验证页面时显示同一个浏览器窗口，等待用户完成验证。
4. 验证完成后隐藏窗口，采集标题、分页和原图地址。
5. 优先通过浏览器会话读取图片；失败时携带 Cookie、Referer 和 User-Agent 走 HTTP 回退。
6. 图片先写入临时文件，解码校验后提交图片与来源记录；中断后检查提交日志再恢复。
7. 已存在且校验通过的图片直接复用，支持任务重试和断点续传。
8. 任务结束、失败或取消后关闭浏览器并清理任务 profile 和相关进程。

Rod 会按请求 ID 区分同一图片地址的多次请求。前一次请求取消后，后续收到的完整响应仍可使用；`206` 或带 `Content-Range` 的部分响应不会当作完整图片保存。

## 实时下载速度

- Rod 和 Playwright 通过 CDP `Network.dataReceived` 报告单张图片传输中的字节增量。
- HTTP 回退通过 `io.Copy` 写入增量报告传输字节。
- UI 约每 500ms 采样一次；停滞时显示 `实时 0 B/s`，恢复传输后继续显示实时速率。
- 断点续传时复用的本地文件不计入网络速度。

## 配置

源码目录的开发默认配置为 `src/config.json`；打包后仍为便携目录中的 `config.json`：

```json
{
  "engine": "rod",
  "proxy": "",
  "maxPages": 100,
  "retries": 3,
  "requestDelayMs": 250,
  "pageTimeoutSeconds": 90
}
```

将 `engine` 设为 `rod` 或 `playwright`。环境变量 `MYREADING_ENGINE` 可临时覆盖该值。

`proxy` 同时用于浏览器和图片的 HTTP 回退。回退支持单个 HTTP、HTTPS、SOCKS5 代理地址（可简写为 `主机:端口`），以及显式直连 `direct://`。留空保留默认行为。不受支持的显式代理配置会阻止 HTTP 回退，不会自动改成直连。

`pageTimeoutSeconds` 限制每次阅读页采集（导航和图片地址加载），不是单张图片的下载时限。任务总时限仍按 `pageTimeoutSeconds × maxPages` 计算。

### 浏览器选择与资料复用

正式便携包不内置浏览器。有多个浏览器时，可在顶部「浏览器」手动选择路径和引擎。有效的手动路径优先，设置对后续启动的任务生效。未设置有效路径时，程序会自动查找兼容浏览器；开发环境和旧目录也可能使用已有的 Chromium。

手动选择 Chromium 时，版本探测在后台运行。超时仍为 30 秒；超时或退出时会取消并等待探测子进程。自动安装探测失败时保留旧安装。

程序通过 EXE 产品信息区分 Chromium、Chrome、Edge 和 Brave，不凭目录名猜测。会读取浏览器的 `Local State` 来识别活动资料夹，不要求目录名为 `Default`。同一产品和渠道升级或改变安装目录时，后续任务可继续使用兼容的应用资料；找到多个候选资料目录时不会随意选用。

验证仍须由用户在浏览器中完成。任务浏览器关闭后，程序会按条件保存应用自己的资料，不写回日常浏览器资料。验证成功后即使图片下载失败，已确认的资料仍可供后续任务复用。首次运行、换用不兼容的浏览器资料或站点要求重新验证时，仍可能弹出验证窗口。

## 构建与测试

```powershell
go -C src test ./... -count=1
go -C src test -race ./... -count=1
go -C src vet ./...
.\scripts\build.ps1
```

`scripts/build.ps1` 会先执行测试，再生成 `bin\ComicPC.exe`。版本号采用本地构建时间：

```text
yyyyMMddHHmmss
```

例如：`20260812100307`。

## 开发环境运行

两条线路都需要兼容的浏览器。默认 Rod 线路不需要额外安装 Playwright 驱动；Playwright 开发线路首次使用可执行：

```powershell
.\scripts\setup-playwright.ps1
```

然后启动：

```powershell
.\bin\ComicPC.exe
```

## 便携包

便携包包括：

- `Comic_PC.exe`
- Playwright 驱动及 Node.js
- Rod 和 Playwright 所需资源
- 字体、配置及可写运行目录
- SHA256 文件清单

在[最新发布页](https://github.com/STC214/Comic_DMGO/releases/latest)下载 `Comic_PC_Portable_NoBrowser_<版本>.zip`。独立 EXE 只用于已有完整运行时的便携目录，不替代完整 ZIP。

解压后运行 `Comic_PC.exe`。目标机器需要兼容的 Edge、Chrome、Chromium 或 Brave，也可在顶部「浏览器」选择现有浏览器；无需预装 Go、Node.js、Python 或 Playwright。

重新制作便携包：

```powershell
.\scripts\build.ps1
.\scripts\package-portable.ps1 -Version <上一步输出的14位版本号>
```

正式发布和部署仅使用无浏览器包。打包会核对同一次构建生成的版本和 EXE 校验值，即使开发机的 `runtime\chromium` 存在也不会打入发布包。用 `scripts/deploy-portable.ps1` 更新已安装的同结构目录，先预检，再带 `-Apply` 执行；它不覆盖任务、配置和外置浏览器设置。

### 更新、回退与清理

更新前先退出程序，解压新版 ZIP，并指定安装目录之外的新备份目录。部署脚本仅接受无浏览器包；如果旧安装仍有内置浏览器，它会停止，不会自动删除。

```powershell
# $bundle：解压后的便携目录；$install：现有安装目录；$backup：安装目录之外的备份路径
.\scripts\deploy-portable.ps1 -Bundle $bundle -Destination $install -BackupDirectory $backup
.\scripts\deploy-portable.ps1 -Bundle $bundle -Destination $install -BackupDirectory $backup -Apply
# 需要回退程序文件时：
.\scripts\deploy-portable.ps1 -Destination $install -BackupDirectory $backup -Rollback -Apply
```

需要腾出空间时，优先检查已不再用于回退的旧 `.tmp\update-*`、旧 EXE 备份，以及确认已无对应任务的 `task-<ID>` 浏览器资料目录。只有确认不再使用旧流程、也不再需要回滚到旧流程时，才清理旧版 `verified-base`。请保留最近的回退副本、`runtime\comic_downloader_state.json`、现用的 `verified-<标识>`、下载内容及 `runtime\playwright`。即使当前用 Rod，Playwright 仍是发布包和部署校验的一部分。

下载续传只会复用同一任务及同一页来源的已验证文件。无法确认归属的同名目录不会被自动搬迁或覆盖。若启动时任务记录读取失败，程序会保留原文件，并暂停本次运行的自动保存。

## 目录布局

- [`src/`](src/)：Go 主模块、源码、开发默认配置、字体和图标。Go 工具从这里运行；IDE 也可以直接打开此目录。
- [`scripts/`](scripts/)：构建、便携打包、环境安装和历史回滚脚本。
- `tests/`、`third_party/`：测试素材和本地依赖。
- `bin/`、`dist/`、`artifacts/`：开发构建、便携包和验证产物。
- `runtime/`、`download/`、`logs/`：运行数据、下载和日志，位置不变。
- [项目工作区规则](src/AGENTS.md)：修改源码和脚本前请阅读。
- [审查与收口规则](AGENTS.md)、[场景验收表](docs/审查对账与验收.md)、[历史证据索引](docs/历史审查证据索引.md)。

Windows x64 图标资源随源码检出，不依赖本机遗留文件。替换 `src/assets/app.ico` 后，可从项目根目录用 GNU `windres` 更新资源对象：

```powershell
windres --target pe-x86-64 -O coff -i scripts/resources/app-icon.rc -o src/app_icon_windows_amd64.syso
```

## 文档与历史回滚

- [设计思路](docs/思路.md) 和 [旧项目迁移说明](docs/旧项目说明.md) 位于 `docs/`。
- [历史回滚脚本及用法](scripts/rollback/README.md) 位于 `scripts/rollback/`。这些脚本只对应特定旧版本，默认仅检查备份；显式加 `-Apply` 才会写入目标。
- 从项目根目录运行上面的命令；不需要进入 `scripts/`。

## 已验证行为

- 完整阅读任务下载成功。
- 验证窗口仅在需要用户操作时显示。
- 验证完成后浏览器保持隐藏并继续下载。
- Rod、Playwright 两条线路可采集页面和图片。
- 实时速度、零速显示、断点续传和资源回收通过单元测试及竞态检测。
- 便携包在空 `LOCALAPPDATA`、无外部 Playwright 路径的隔离条件下启动成功。
