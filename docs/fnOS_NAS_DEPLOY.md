# 飞牛 NAS (fnOS / Debian 12) 无头版部署指南

本文档记录将 `DLNA_TT` 移植到飞牛 NAS（无桌面 Linux 环境）并支持 **3.5mm 有线声卡** 与 **蓝牙音箱/耳机** 本机播放的完整方案。

## 1. 架构说明

- **无头服务入口** (`headless_app.go`，构建标签 `headless`)：剥离 Wails GUI 与系统托盘，仅运行 DLNA/UPnP 服务、并发下载器及内置 Web 控制台（`web_bridge.go`）。
- **本机音频引擎** (`internal/player/`)：通过 `mpv` JSON IPC Socket 控制本机播放，支持：
  - 3.5mm 模拟音频 / USB 声卡（ALSA `alsa/plughw:<card>,<dev>`）
  - 蓝牙 A2DP 音频（`alsa/bluealsa:DEV=<MAC>,PROFILE=a2dp`）
  - 后台 10 秒蓝牙守护重连（`bluetoothWatchdog`）
- **网页端遥控模式** (`frontend/index.html` / `frontend/styles.css`)：无头模式下禁用浏览器本地 `<audio>` 发声，改为实时同步 NAS 播放进度、远程控制播放/暂停/拖动/音量，并支持在「设置」中切换有线/蓝牙输出及扫描配对新蓝牙设备。
- **语音喊话**（`intercom.go` / `headless_intercom.go` / `internal/intercom/`）：浏览器按住说话 → 上传到 NAS → 由 mpv 从当前输出设备播放；放歌时通过 `af=lavfi`（`amovie` + `amix`）把喊话叠加到压低后的音乐上。浏览器录音需要 HTTPS，服务因此额外监听 `38443` 端口（详见第 6 节）。

## 1.1 端口一览

| 端口 | 协议 | 用途 | 是否需要对外放行 |
| --- | --- | --- | --- |
| 1900 | UDP | SSDP 发现与广播 | 是（Windows 需注意 SSDPSRV 占用） |
| 38200 | TCP | UPnP/SOAP 控制、GENA 事件、`/media/`、Web 控制台与 `/api/*` | 是 |
| 38443 | TCP | HTTPS 版 Web 控制台（自签名证书），供手机/局域网浏览器访问麦克风录音 | 需要手机喊话时放行 |

## 2. 飞牛 NAS 宿主机依赖安装

SSH 登录飞牛后执行：

```bash
sudo apt-get update
sudo apt-get install -y mpv alsa-utils bluez bluez-alsa-utils
sudo usermod -aG audio,bluetooth admin
sudo systemctl enable --now bluetooth bluealsa
```

若板载 3.5mm 声卡默认静音，可解除静音并保存：

```bash
amixer -c 0 sset Master 80% unmute
sudo alsactl store
```

> **蓝牙适配器硬件提示**：部分低价 Actions（`10d7:b012`）USB 蓝牙适配器在 Linux 下容易出现 USB 总线掉线与配对不持久问题，建议优先使用 **RTL8761B** 芯片的免驱 USB 蓝牙适配器。

## 3. 交叉编译

在开发机（Windows PowerShell）执行：

```powershell
$env:GOOS="linux"; $env:GOARCH="amd64"
go build -buildvcs=false -tags headless -o build/bin/dlna_tt_linux_amd64 .
```

（原有 Windows Wails 桌面版构建不受影响，仍使用 `wails build`。）

## 4. `systemd` 自启配置（重要：用户权限）

将编译产物上传至 `/opt/dlna_tt/dlna_tt` 并赋予可执行权限，创建 `/etc/systemd/system/dlna_tt.service`：

```ini
[Unit]
Description=DLNA_TT Headless DLNA Renderer & Downloader
After=network-online.target bluetooth.service bluealsa.service
Wants=network-online.target

[Service]
Type=simple
User=admin
Group=Users
SupplementaryGroups=audio bluetooth
WorkingDirectory=/opt/dlna_tt
ExecStart=/opt/dlna_tt/dlna_tt -ip <飞牛局域网IP>
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
```

> **为什么必须指定 `User=admin` 与 `Group=Users`？**
> 飞牛共享目录（如 `/vol1/1000/DLAN_TT_MUSIC`）权限为 `admin:Users (0700)`。若以 `root` 运行服务，新下载的歌曲归属 `root:root`，会导致 Windows Samba 挂载看不到新文件。

启用服务：

```bash
sudo chown -R admin:Users /opt/dlna_tt
sudo systemctl daemon-reload
sudo systemctl enable --now dlna_tt
```

## 5. 与「道理鱼音乐」等 Docker 应用共享下载目录

若在飞牛上还安装了容器版音乐管理应用（如 `daoliyu-music`），需在其 `docker-compose.yaml` 的 `backend` 卷挂载中追加：

```yaml
- /vol1/1000/DLAN_TT_MUSIC:/data/media/DLNA_TT
```

重启容器后，在应用内扫描 `/data/media/DLNA_TT` 即可。

## 6. 语音喊话（录音 → NAS 音箱播放）

无头版同样支持顶部「**喊话**」功能：用手机/电脑浏览器按住说话，声音从 NAS 当前选中的输出设备（3.5mm 声卡或蓝牙音箱）播放。

- **HTTPS 端口**：浏览器只在安全上下文（HTTPS / localhost）下开放麦克风，因此服务启动时会在 `38200` 之外额外监听 `0.0.0.0:38443`（自签名证书，首次启动自动生成在程序目录的 `intercom-cert.pem` / `intercom-key.pem`）。
  - 电脑本机：`https://127.0.0.1:38443/` 或 `http://localhost:38200/` 均可录音；
  - 手机等局域网设备：请访问 `https://<飞牛IP>:38443/`，首次需点「高级 → 继续访问」信任证书。
  - 如无法访问，请确认飞牛防火墙已放行 TCP `38443`；若端口被占用，启动日志会打印 `HTTPS 端口 38443 监听失败`，此时普通投屏与下载功能不受影响，仅局域网 HTTPS 录音不可用（仍可通过 NAS 本机 `localhost` 访问）。
  - 网卡 IP 发生变化（如切换网卡）后证书会在下次启动时自动重新生成以覆盖新 IP。
- **叠加播放（ducking）**：NAS 正在播放投屏音乐时，`mpv` 通过运行时音频滤镜链 `af=lavfi` 实现叠加：主链路 `volume=<压低增益>` 把音乐压到约 20%，`amovie` 滤镜从 0 秒开始读取喊话临时文件，两者经 `amix=inputs=2:normalize=0:duration=first` 混音输出；喊话结束后把 `af` 清空即可立即恢复音乐，音乐播放进度全程不中断。若当前 NAS 上的 mpv/ffmpeg 不支持该滤镜链（日志会记录 `[Intercom] Overlay unavailable (...)`），则自动降级为“暂停音乐 → 播放喊话 → 从原进度与原暂停状态恢复”。
  - 该模式要求 mpv 为 0.35+（Debian 12 自带版本满足）、ffmpeg 的 libavfilter 内置 `amovie`、`amix`（支持 `normalize=0`，ffmpeg 4.4+，Debian 12 为 5.1）。
  - 注意：曾尝试的 `lavfi-complex` + `audio-add` 方案在 mpv 0.35 上不可用（外部音轨按主文件时间轴从 0 秒对齐，歌曲播到中段后加入只能听到喊话尾部；且清理后音乐音轨不会被重新选中导致音乐停播），现已改用上述 `af=lavfi` 方案。
- **中断规则**：喊话期间若手机或用户在网页上执行播放/暂停/停止/拖动进度/切歌，会立刻结束喊话并优先执行用户操作；新的喊话请求在上一路结束前会收到“正在喊话中，请稍候”。
- **下滑取消**：按住按钮开始录音后，手指不要松开、向下滑动超过约 70px，按钮会由红色“松开 发送”变为灰色“松开 取消”，底部指引同步高亮为“松开手指，取消本次喊话”，此时松手即丢弃本次录音（不上传、不播放、不影响 NAS 正在播放的音乐）；滑回取消区上方松手则正常发送。录音中也可点击「取消本次录音」、或窗口失焦/切后台时自动取消。
- **界面指引**：喊话面板静态提示为“按住下方按钮说话，松开立即从音箱播放；按住时向下滑动再松开可取消本次喊话”，按钮下方常驻口诀条“按住说话 · 松开发送 · 下滑取消”；录音中显示“向下滑动，取消发送”，进入取消区后变为红底白字“松开手指，取消本次喊话”，并伴随手机轻微振动反馈（`navigator.vibrate`，不支持的设备忽略）。
- **临时文件**：录音仅写入系统临时目录 `dlna_tt_intercom/`（权限 0600），播放结束即删除；内存中最多保留最近 8 条、3 分钟过期，不进入音乐目录与曲库。
- **安全说明**：喊话接口目前**没有访问口令/鉴权**，同局域网内能访问 `38200` / `38443` 端口的设备均可发起喊话并读取最近 3 分钟内的喊话音频。请只在可信家庭局域网使用，不要在路由器上把这两个端口映射到公网；如需限制来源，可在防火墙层只放行家庭网段。
