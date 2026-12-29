# DLNA_TT (Wails Go 桌面版) — DLNA 投屏接收与自动下载器

本分支为基于 **Go + Wails v2** 重写的独立桌面客户端版本。它复用 Windows 系统自带的 WebView2 内核，打包后仅需单个 **`DLNA_TT.exe`（约 12.7 MB）**，**用户无需安装 Node.js 或 Go 环境，双击即可运行**。

它可以作为局域网 DLNA 媒体渲染器（DMR），接收手机端 App（如网易云音乐、Bilibili、腾讯视频、爱奇艺等）推送的音视频流，自动并发下载到本地，并在独立桌面窗口中提供全中文控制台与双向同步播放控制。

## 核心特性

- **轻量独立桌面客户端**：基于 Wails v2 构建，单文件 `.exe` 约 12.7 MB，开箱即用。
- **SSDP 自动发现**：纯 Go 实现 UDP `239.255.255.250:1900` 多播监听与周期 `NOTIFY` 广播，手机投屏列表可直接搜到 `DLNA TT`。
- **完整 UPnP / GENA 协议支持**：
  - 实现 `AVTransport`（`SetAVTransportURI`、`SetNextAVTransportURI`、`Play`、`Pause`、`Stop`、`Seek`、`Next`、`Previous`、`GetPositionInfo`、`GetTransportInfo`、`GetMediaInfo`）与 `ConnectionManager`。
  - 实现标准 UPnP **GENA `NOTIFY` 事件订阅与推送**（支持网易云音乐等依赖 `LastChange` 状态通知触发自动下一曲的客户端）。
- **多网卡智能过滤与热切换**：
  - 启动时自动过滤虚拟网卡与代理 TUN 网卡（如 `198.18.x.x`），优先匹配物理局域网网卡。
  - 支持在界面「**设置**」弹窗中随时切换监听网卡并自动重启 SSDP 广播。
- **自定义音乐保存目录（原生弹窗 + 可记忆）**：
  - 默认保存至程序同级 `downloads/` 目录，支持在「**设置**」中调用系统原生文件夹选择框（`浏览...`）或手动输入路径。
  - 配置持久化保存于程序同级 `settings.json`，重启软件自动恢复上次选择的网卡与目录。
- **Go 并发下载与 MP3 ID3 智能去重**：
  - 最多支持 **5 个任务并发下载**，队列上限 **50 个任务**（超限自动清理早期已完成/失败记录）。
  - 使用 `id3v2` 读取本地同名非空 `.mp3` 的 `Artist` 标签：作者一致则跳过下载；作者不一致则自动重命名为 `${作者} - ${歌名}.mp3` 防止覆盖，并在下载完成后自动写入 UTF-8 ID3 歌名与作者标签。
- **全中文界面与双向同步播放**：
  - 内置音视频播放器，默认开启**同步播放**，支持手机与桌面端双向播放/暂停、进度跳转（Seek，带防振荡锁）、切歌与自动下一曲。

## 项目结构

```text
├── main.go                       # Wails 应用入口与前端资源嵌入
├── app.go                        # Wails 绑定方法（设置持久化、原生目录选择、播放同步）
├── wails.json                    # Wails 构建配置
├── go.mod / go.sum               # Go 依赖声明
├── internal/
│   ├── dlna/
│   │   ├── server.go             # UPnP HTTP/SOAP 服务、GENA NOTIFY 与 /media/ 服务
│   │   ├── ssdp.go               # UDP 多播 SSDP 发现与广播
│   │   ├── xml.go                # UPnP 设备与服务描述 XML 模板
│   │   └── server_test.go        # SOAP 控制与 XML 转义单元测试
│   └── downloader/
│       └── downloader.go         # Go 并发下载队列、ID3 去重与标签写入
├── frontend/
│   └── index.html                # 全中文桌面控制台界面与设置弹窗
└── build/
    └── bin/DLNA_TT.exe           # wails build 生成的独立可执行文件
```

## 开发与构建

### 环境要求（仅开发构建需要，最终用户无需安装）
- Go 1.24+
- Wails CLI v2（`go install github.com/wailsapp/wails/v2/cmd/wails@latest`）
- Windows 10/11（系统已自带 WebView2；若缺失可安装 Microsoft Edge WebView2 Runtime）

### 常用命令

```bash
# 开发模式热启动
wails dev

# 运行 Go 单元测试
go test ./...

# 构建独立可执行文件（输出到 build/bin/DLNA_TT.exe）
wails build
```

构建完成后，直接双击 `build/bin/DLNA_TT.exe` 即可运行，同级目录会自动生成 `downloads/` 与 `settings.json`。

## 常见问题

1. **手机搜索不到投屏设备？**
   - 请确认手机与电脑处于同一局域网 Wi-Fi，可在右上角「**设置**」中选择对应的物理网卡并保存。
   - Windows 防火墙需放行 UDP `1900`（SSDP）与 TCP `38200` 端口。
   - 若因 Windows 自带 `SSDP Discovery` 服务占用 `1900` 端口导致广播失败，可在管理员命令行执行 `net stop SSDPSRV` 释放端口。
2. **需要回到 Node.js / TypeScript 版本？**
   - 请切换回 `master` 分支。

## 飞牛 NAS（fnOS / Linux 无头版）部署

本项目同时支持以**无头服务（`headless` 构建标签）**运行在飞牛 NAS 等无桌面 Debian/Linux 主机上，直接通过 NAS 本机 **3.5mm 有线声卡** 或 **USB 蓝牙音箱/耳机** 播放投屏音乐，并通过网页端远程遥控与切换输出设备。

- **交叉编译（Linux amd64）**：
  ```powershell
  $env:GOOS="linux"; $env:GOARCH="amd64"
  go build -buildvcs=false -tags headless -o build/bin/dlna_tt_linux_amd64 .
  ```
- **宿主机音频与蓝牙依赖**：`mpv`、`alsa-utils`、`bluez`、`bluez-alsa-utils`（需将运行用户加入 `audio` 与 `bluetooth` 组）。
- **核心要点**：
  - 使用 `systemd` 托管自启时，建议配置 `User=admin` / `Group=Users`（与飞牛共享目录权限一致），避免新下载歌曲归属 `root` 导致 Windows Samba 挂载不可见。
  - 若需与「道理鱼音乐」等 Docker 音乐服务共享歌曲，需在对应容器的 `docker-compose.yaml` 中挂载下载目录（如 `/vol1/1000/DLAN_TT_MUSIC:/data/media/DLNA_TT`）。
  - 内置 10 秒蓝牙守护重连；如需稳定蓝牙体验，建议使用 **RTL8761B** 芯片的免驱 USB 蓝牙适配器。

详细步骤与排障说明请查看：[飞牛 NAS 部署指南](docs/fnOS_NAS_DEPLOY.md)。
