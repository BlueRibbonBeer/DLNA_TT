# DLNA_TT (Wails Go 桌面版) — DLNA 投屏接收与自动下载器

本分支为基于 **Go + Wails v2** 重写的独立桌面客户端版本。它复用 Windows 系统自带的 WebView2 内核，打包后仅需单个 **`DLNA_TT.exe`（约 14 MB）**，**用户无需安装 Node.js 或 Go 环境，双击即可运行**。

它可以作为局域网 DLNA 媒体渲染器（DMR），接收手机端 App（如网易云音乐、Bilibili、腾讯视频、爱奇艺等）推送的音视频流，自动并发下载到本地，并在独立桌面窗口中提供全中文控制台与双向同步播放控制。

## 核心特性

- **轻量独立桌面客户端**：基于 Wails v2 构建，单文件 `.exe` 约 14 MB，开箱即用。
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
- **语音喊话（录音 + 叠加播放）**：
  - 点击顶部「**喊话**」打开喊话面板，**按住说话、松开即发送**（单次最长 60 秒），声音从 DLNA_TT 所接的音箱播放出来：Windows 桌面版由程序窗口发声，飞牛 NAS 无头版由 NAS 上的 mpv 从 3.5mm 有线声卡或蓝牙音箱发声。
  - **下滑取消**：按住录音过程中，把手指/鼠标**向下滑动**（超过约 70px）会进入“松开取消”状态——圆形按钮由红色“松开 发送”变为灰色“松开 取消”，底部指引高亮为“松开手指，取消本次喊话”；此时松手会直接丢弃本次录音，不会发送也不会打断/影响正在播放的音乐，往回滑到取消区上方则恢复为正常发送。兜底方式：录音中点击「取消本次录音」、按住空格说话时按 `Esc`、窗口失焦/来电打断也会自动取消；60 秒到时若仍处于取消区则同样按取消处理。
  - **叠加播放**：正在播放投屏音乐时，音乐音量自动压低到约 20% 作为背景，喊话结束（或中途被手机/用户切歌、停止等操作打断）后恢复原音量、原曲与原进度；NAS 端通过 mpv 音频滤镜链 `af=lavfi`（`amovie` 读取喊话文件 + 主链路压低音乐 + `amix` 混音）在不打断音乐播放的前提下实时叠加，喊话结束后移除滤镜即可立即恢复音乐，若当前 mpv 不支持该滤镜链则自动降级为“暂停音乐 → 播放喊话 → 从原进度与原暂停状态恢复”。
  - 同一时刻只允许一路喊话，其他客户端会显示“正在喊话中，请稍候”，新的喊话请求会被拒绝并提示稍后再试。
  - 录音数据仅暂存在内存中，不写入下载目录/曲库，播放后自动清理（最多保留最近 8 条、3 分钟过期）。
  - **手机/局域网浏览器录音需要 HTTPS**：程序会额外启动一个使用自签名证书的 HTTPS 端口（默认 `38443`），用 `https://<电脑或NAS的IP>:38443/` 打开 Web 控制台即可录音（首次访问需在浏览器中点击“高级 → 继续访问”信任证书）。证书自动生成并保存在程序目录（`intercom-cert.pem` / `intercom-key.pem`），有效期 10 年，网卡 IP 变化时会自动重新生成。

## 项目结构

```text
├── main.go                       # Wails 应用入口与前端资源嵌入
├── app.go                        # Wails 绑定方法（设置持久化、原生目录选择、播放同步）
├── headless_app.go               # 无头 NAS 版入口（headless 构建标签，systemd 托管）
├── wails.json                    # Wails 构建配置
├── go.mod / go.sum               # Go 依赖声明
├── intercom.go                   # 语音喊话公共逻辑：内存存储、占用状态、喊话定时结束
├── headless_intercom.go          # NAS 端喊话播放：mpv 叠加混音 / 暂停恢复两种模式
├── web_bridge.go                 # Web UI 静态资源、/api/* 路由与 SSE 事件桥
├── internal/
│   ├── dlna/
│   │   ├── server.go             # UPnP HTTP/SOAP 服务、GENA NOTIFY、/media/ 服务与 HTTPS 监听
│   │   ├── ssdp.go               # UDP 多播 SSDP 发现与广播
│   │   ├── xml.go                # UPnP 设备与服务描述 XML 模板
│   │   └── server_test.go        # SOAP 控制与 XML 转义单元测试
│   ├── intercom/
│   │   ├── store.go              # 喊话录音内存环形存储（大小/时长/数量/过期限制）
│   │   └── cert.go               # 局域网 HTTPS 自签名证书生成与缓存
│   ├── player/
│   │   └── mpv.go                # mpv JSON IPC 控制、喊话叠加混音与恢复
│   └── downloader/
│       └── downloader.go         # Go 并发下载队列、ID3 去重与标签写入
├── frontend/
│   ├── index.html                # 全中文控制台界面（含喊话面板与录音逻辑）
│   └── styles.css                # 界面样式
├── docs/
│   └── fnOS_NAS_DEPLOY.md        # 飞牛 NAS 无头版部署与排障指南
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
   - Windows 防火墙需放行 UDP `1900`（SSDP）、TCP `38200` 与 TCP `38443`（喊话 HTTPS）端口。
   - 若因 Windows 自带 `SSDP Discovery` 服务占用 `1900` 端口导致广播失败，可在管理员命令行执行 `net stop SSDPSRV` 释放端口。
2. **手机浏览器点「喊话」提示无法使用麦克风？**
   - 浏览器只允许在 HTTPS 或 localhost 下访问麦克风。用 `http://192.168.x.x:38200/` 打开时录音会被浏览器禁用，请改用地址栏的 `https://192.168.x.x:38443/` 打开控制台。
   - 该 HTTPS 证书是程序自动生成的自签名证书，首次访问浏览器会提示“连接不是私密连接”，点击「高级 → 继续访问」即可；之后手机麦克风权限按浏览器提示允许。
   - 若 `38443` 端口被占用或防火墙拦截，启动日志和服务端「运行日志」中会有 `[HTTPS] Server error` / `HTTPS startup warning` 提示，请放行端口或排查占用。
   - Windows 桌面版直接在程序窗口内录音；若系统「隐私和安全性 → 麦克风」中禁用了桌面应用权限，请在系统设置中允许。
3. **喊话期间音乐怎么处理？**
   - 音乐会被压低到约 20% 继续播放，喊话叠在上方；喊话本身音量至少为 60%（播放器静音时喊话也会临时解除静音以便听清），结束后恢复喊话前的音量与静音状态。
   - 喊话期间若手机或用户执行播放/暂停/停止/拖动进度/切歌，会立即中断喊话，以用户操作优先。
   - 按错了想取消：按住录音时**向下滑动再松手**即可取消（详见上方“下滑取消”说明），取消的录音不会上传、不会压低或打断音乐。
4. **喊话接口有鉴权吗？**
   - 当前版本**没有**鉴权：同一局域网内能访问 `38200 / 38443` 端口的任何人都可以发起喊话、读取最近 3 分钟内的喊话录音。请仅在可信的家庭局域网中使用，不要把这两个端口直接暴露到公网。若需访问控制，可在路由器/防火墙层限制来源 IP，或后续为喊话接口增加口令。
5. **NAS 上喊话听不到或音乐不恢复？**
   - 请确认 NAS 的 `mpv` ≥ 0.35 且 ffmpeg 的 libavfilter 带 `amovie`/`amix`（Debian 12 自带版本满足，`ffmpeg -filters | grep -E "amovie|amix"` 可检查）。不满足时日志会出现 `[Intercom] Overlay unavailable (...)` 并自动降级为“暂停→喊话→恢复”模式。
   - 服务端「运行日志」中可看到 `[Intercom] Overlay mode: ...` 或 `[Intercom] Replace mode ...`，用于判断本次喊话走了哪条播放路径。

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
