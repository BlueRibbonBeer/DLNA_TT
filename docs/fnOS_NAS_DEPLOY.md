# 飞牛 NAS (fnOS / Debian 12) 无头版部署指南

本文档记录将 `DLNA_TT` 移植到飞牛 NAS（无桌面 Linux 环境）并支持 **3.5mm 有线声卡** 与 **蓝牙音箱/耳机** 本机播放的完整方案。

## 1. 架构说明

- **无头服务入口** (`headless_app.go`，构建标签 `headless`)：剥离 Wails GUI 与系统托盘，仅运行 DLNA/UPnP 服务、并发下载器及内置 Web 控制台（`web_bridge.go`）。
- **本机音频引擎** (`internal/player/`)：通过 `mpv` JSON IPC Socket 控制本机播放，支持：
  - 3.5mm 模拟音频 / USB 声卡（ALSA `alsa/plughw:<card>,<dev>`）
  - 蓝牙 A2DP 音频（`alsa/bluealsa:DEV=<MAC>,PROFILE=a2dp`）
  - 后台 10 秒蓝牙守护重连（`bluetoothWatchdog`）
- **网页端遥控模式** (`frontend/index.html` / `frontend/styles.css`)：无头模式下禁用浏览器本地 `<audio>` 发声，改为实时同步 NAS 播放进度、远程控制播放/暂停/拖动/音量，并支持在「设置」中切换有线/蓝牙输出及扫描配对新蓝牙设备。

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
