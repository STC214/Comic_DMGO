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

## 当前下载流程

1. 使用真实 Chromium 和任务独立 profile 启动浏览器。
2. 浏览器以普通有头模式启动，但窗口在首次显示前移出桌面并隐藏。
3. 检测到验证页面时显示同一个浏览器窗口，等待用户完成验证。
4. 验证完成后隐藏窗口，采集标题、分页和原图地址。
5. 优先通过浏览器会话读取图片；失败时携带 Cookie、Referer 和 User-Agent 走 HTTP 回退。
6. 图片先写入临时文件，解码校验后提交图片与来源记录；中断后检查提交日志再恢复。
7. 已存在且校验通过的图片直接复用，支持任务重试和断点续传。
8. 任务结束、失败或取消后关闭浏览器并清理任务 profile 和相关进程。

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

浏览器选择优先级：

1. 程序目录下的 `runtime\chromium\chrome.exe`。
2. 开发期原项目 Chromium。
3. UI 中保存的浏览器路径。
4. 系统 Chrome、Edge、Chromium 或 Brave。

因此便携包始终优先使用包内 Chromium。

手动选择 Chromium 时，版本探测在后台运行。超时仍为 30 秒；超时或退出时会取消并等待探测子进程。自动安装探测失败时保留旧安装。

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

默认 Rod 线路不需要额外安装。Playwright 开发线路首次使用可执行：

```powershell
.\scripts\setup-playwright.ps1
```

然后启动：

```powershell
.\bin\ComicPC.exe
```

默认下载目录为 `download\<作品标题>\`。

## 便携包

便携包包括：

- `Comic_PC.exe`
- 不包含浏览器；使用系统或手动选择的 Chromium 系浏览器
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

下载续传只会复用同一任务及同一页来源的已验证文件。旧版按标题命名的下载目录不会被自动搬迁或覆盖。若启动时任务记录读取失败，程序会保留原文件，并暂停本次运行的自动保存。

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
