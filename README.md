# WeTrakr for NovaEmby（wt-emby）

把 NovaEmby 的播放、观看记录、续播点、收藏和评分与 [WeTrakr](https://wetrakr.com) 同步。

> **官方 WeTrakr 的 Emby 插件不能直接运行在 NovaEmby 上。**
> 官方插件是 C#/.NET 的 `Emby.Plugin.WeTrakr.dll`，依赖 Emby 的 .NET 插件宿主；NovaEmby 的插件是独立运行的 Go 程序（功能插件协议 1），文档明确说明「Emby 原版插件（.dll）不能运行」。
> 本项目按官方插件的功能和 WeTrakr API 重新实现了一个 NovaEmby 插件（插件 ID：`wetrakr`），对应官方插件 v0.4.4。

## 能做什么

- **实时播放上报**：播放开始、暂停、继续、停止时上报 WeTrakr（Now Playing、看完记录）。
- **双向同步**（需要 NovaEmby API Key）：
  - **NovaEmby → WeTrakr**：已看历史、续播点、收藏、评分。首次全量，之后只传变化。
  - **WeTrakr → NovaEmby**：在其他地方（Kodi、Plex、Stremio、网页等）的观看记录、续播点、收藏、评分写回 NovaEmby。
- **每个用户独立链接**自己的 WeTrakr 账号（设备码流程，`wetrakr.com/activate`）。
- **后台自动检查变化**：间隔可配置，无变化时自动退避；每日 03:30 做一次完整核对（可在「计划任务」里手动运行）。
- 可跳过指定媒体库（不做实时上报、不参与同步）。
- 管理员页面可替任意用户完成链接、解除链接、立即同步。

## 与官方 Emby 插件的差异

| 能力 | 官方 Emby 插件 | 本插件 |
| --- | --- | --- |
| 实时播放上报 | ✅ | ✅ |
| 手动标记已看 / 评分 / 收藏的实时上报 | ✅（Emby 有 UserDataSaved 事件） | ⚠️ 通过后台同步在下次检查时上传（NovaEmby 插件协议 1 没有 UserData 变更事件） |
| 双向同步观看记录、续播点、收藏、评分 | ✅ | ✅（需要 API Key） |
| Planning 列表 → 播放列表 | ✅ 创建 "WeTrakr Watchlist" 播放列表 | ❌ NovaEmby 没有播放列表接口（`/Playlists` 404） |
| 按库跳过 | ✅ | ✅（填媒体库名称或 ID） |
| 插件内独立用户设置页 | ✅ | ⚠️ 用户直接打开插件页面即可为自己链接；左侧「插件」菜单只对管理员显示 |
| 完整核对任务 | ✅ | ✅ |

另外：

- 本插件需要 **NovaEmby 插件功能已激活**（宿主侧要求，插件无法绕过）。
- 双向同步读取/写入用户数据走 NovaEmby 的 Emby 兼容接口，需要一个 **管理员 API Key**；实时播放上报不需要。
- 同步会按用户遍历「已看 / 收藏 / 续播 / 点赞」的条目；媒体库很大时首次导入和核对会慢一些。

## 安装

1. 在 NovaEmby 的「插件商店 → 仓库」添加本仓库：
   ```
   https://raw.githubusercontent.com/richard3025/wt-emby/main/index.json
   ```
   然后在插件商店安装 **WeTrakr**（第三方仓库未签名，需要确认一次）。
2. 在 NovaEmby「控制台 → API 密钥」新建一个 API Key（权限等同管理员），用于读写用户观看数据。
3. 打开「插件 → WeTrakr → 插件设置」，填写：
   - **NovaEmby 地址（服务端调用）**：本机插件进程访问宿主用的地址，例如 `http://127.0.0.1:8098`
   - **NovaEmby API Key**：上一步创建的密钥
   - 其余按需要（实时上报、两个同步方向、检查间隔、跳过的媒体库）
4. 打开「插件 → WeTrakr」页面：
   - 你会看到「我的账户」：点「链接 WeTrakr」，按提示在 `wetrakr.com/activate` 输入一次性代码。
   - 管理员还会看到「所有用户」表格，可以为任何用户生成激活码、解除链接、立即同步。
5. 普通用户想自己链接时，登录 NovaEmby 后直接打开：
   ```
   http://<你的 NovaEmby 地址>/api/wetrakr/page
   ```
   页面只会显示并操作自己的账号。

> 链接完成后首次同步会自动开始。可在页面点「立即同步」，或到「计划任务 → 同步 WeTrakr 媒体库」手动运行；插件日志在「插件 → WeTrakr → 插件日志」。

## 配置项

| key | 说明 |
| --- | --- |
| `apiBaseUrl` | WeTrakr API 地址，默认 `https://api.wetrakr.com` |
| `scrobblePlaying` | 实时上报播放（不需要 API Key） |
| `syncToWeTrakr` | NovaEmby → WeTrakr |
| `syncFromWeTrakr` | WeTrakr → NovaEmby |
| `serverUrl` | NovaEmby 本机地址，例如 `http://127.0.0.1:8098` |
| `apiKey` | NovaEmby API Key（secret，不会发往 WeTrakr） |
| `checkIntervalMinutes` | 后台检查新变化的间隔，默认 30 分钟 |
| `maxCheckIntervalHours` | 无变化时最长间隔，默认 6 小时 |
| `excludedLibraries` | 跳过的媒体库，每行一个名称或 ID |

## 工作方式

- **实时上报**：订阅 `playback.started` / `playback.paused` / `playback.stopped` 事件，读取条目外部 ID 后 `POST /webhooks/emby/{token}`。暂停/继续由 `IsPaused` 的变化推导（Emby 语义）。停止时 `PlayedToCompletion` 决定是否记为看完。上报失败会在下次同步里由差分补上。
- **账户**：`links.json` 和每用户 `state-*.json` 保存在插件数据目录；卸载默认不丢数据（宿主可保留数据目录）。
- **同步**：后台每 60 秒检查一次到期的账号（启动后约 20 秒开始第一次）：
  - 读取 NovaEmby 的已看 / 收藏 / 续播 / 点赞条目，与上次状态比较，把变化按 WeTrakr 的 import 协议分批上传（首轮 `initial`，之后 `incremental`）。
  - 拉取 WeTrakr 的 changes（首次先取 tracks / ratings / favorites 快照），按外部 ID 匹配本地电影/剧集/单集，写回 `Played`、`IsFavorite`、`Rating`、`PlaybackPositionTicks`。写入失败时退回到 `PlayedItems` / `FavoriteItems` 专用接口。
  - 无变化时指数退避，最长 `maxCheckIntervalHours`；有人开始播放时会提前检查。
- **插件页面 CSRF**：兼容 NovaEmby 0.18.13 起的按实例 Cookie 名（`nova_csrf_<sid8>`，从响应头 `X-Nova-CSRF-Cookie` / `localStorage['nova.csrf_cookie']` 获取），并回退旧名 `nova_csrf`；写请求 401 时会自动刷新后重试一次。
- **用户身份**：链接同时记录 NovaEmby 账号主键与 Emby 兼容 API 的对外 `User.Id`，并订阅 `user.created` / `user.updated` / `user.deleted` 维护用户目录。用户改名后链接会自动更新，同步优先按对外 ID 查找，不再只依赖用户名。
- **时区**：`LastPlayedDate`、`since` 等按 UTC 处理；页面显示按浏览器本地时间。

## 已知限制 / 排错

- 实时播放上报成功但同步没动：先检查「插件设置」是否填了 `serverUrl` 和 `apiKey`，页面顶部的黄色提示会告诉你 `apiConfigured`。
- `GET /api/wetrakr/status` 或 `更多用户` 列表为空：通常是 API Key 无效或 `serverUrl` 不可达。页面会显示 NovaEmby API 的报错原文。
- 标记已看 / 评分 / 收藏的实时上报：NovaEmby 事件里没有这项，插件只能在后台同步时补传，因此会有最多一个检查间隔（默认 30 分钟）的延迟。
- 本插件不会创建 WeTrakr Watchlist 播放列表（宿主没有 Playlist 接口）。
- 从 NovaEmby 取消已看不会上传到 WeTrakr；WeTrakr 上显式取消已看会写回 NovaEmby（受 WeTrakr「Settings → Emby」的同步开关控制）。
- 插件运行在 Linux（amd64 / arm64）；NovaEmby 以容器或二进制运行时插件进程与宿主同机，`http://127.0.0.1:<端口>` 一般直接可用。

## 开发

```sh
go test ./...
go run ./tools/mkrepo check -plugin plugins/wetrakr
go run ./tools/mkrepo build -plugin plugins/wetrakr -out dist
```

`plugins/wetrakr/` 的目录结构：

```
manifest.json     清单（事件、路由、配置、任务、页面）
main.go           入口
api.go            WeTrakr API 客户端与 DTO
emby.go           NovaEmby（Emby 兼容）API 客户端
app.go            links/state 持久化、调度辅助
link.go           设备码链接
scrobble.go       播放事件 → 上报
sync.go           上传 / 下载 / 差分 / 计划任务
filter.go         跳过的媒体库
page.go           插件页面与全部 HTTP 路由
assets/page.html  插件页面（Vanilla JS，跟随明暗）
```

发布：修改 `plugins/wetrakr/manifest.json` 的 `version`，推送到 `main`，Actions 会检查、测试、编译 amd64/arm64、创建 Release `wetrakr-v<版本>` 并更新 `index.json`。

## 致谢与许可

- 功能设计参考官方插件 [wetrakr/wetrakr-emby](https://github.com/wetrakr/wetrakr-emby)（MIT）v0.4.4 与 WeTrakr 的 Emby 集成 API。
- 用户 ID 映射（账号主键 ↔ 对外 `User.Id`）和「访问宿主 API 不走代理」的做法参考了殊途的 [playback-reporting](https://github.com/shutu777/novaemby-plugins/tree/main/plugins/playback-reporting)。
- 插件模板、SDK、打包工具和工作流来自 [Mzxya/novaemby-plugins](https://github.com/Mzxya/novaemby-plugins)。
