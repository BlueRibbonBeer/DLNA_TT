# DLNA_TT — DLNA 投屏接收与自动下载器 (DMR)

这是一个基于 **Node.js + TypeScript** 实现的轻量级 **DLNA 媒体渲染器（DMR）**。它可以伪装成局域网内的投屏设备，接收手机端 App（如网易云音乐、Bilibili、腾讯视频、爱奇艺等）推送的音视频流 URL，并在本地自动并发下载保存，同时提供全中文 Web 控制台进行实时监控、内置播放与双向同步控制。

## 核心特性

- **SSDP 自动发现**：在局域网内广播 UPnP/DLNA 设备（`DLNA TT`），手机投屏列表可直接搜索连接。
- **完整 UPnP / GENA 协议支持**：
  - 实现 `AVTransport`（`SetAVTransportURI`、`SetNextAVTransportURI`、`Play`、`Pause`、`Stop`、`Seek`、`Next`、`Previous`、`GetPositionInfo`、`GetTransportInfo`、`GetMediaInfo`）与 `ConnectionManager` 服务。
  - 实现标准 UPnP **GENA `NOTIFY` 事件订阅与推送**（兼容网易云音乐等依赖 `LastChange` 状态通知触发自动下一曲的客户端）。
- **多网卡智能过滤与网页端切换**：
  - 启动时自动过滤虚拟网卡与代理 TUN 网卡（如 Clash `198.18.x.x`），优先绑定物理局域网网卡。
  - 支持在 Web 控制台「设置」弹窗中随时切换监听网卡并自动重启 SSDP 广播，或通过命令行参数 `npm start -- <IP>` 指定。
- **自定义音乐保存目录（可记忆）**：
  - 默认保存至项目根目录 `downloads/`，支持在「设置」中通过**系统目录选择框（浏览...）**或手动输入更改保存目录。
  - 配置持久化保存于 `settings.json`，重启服务依然生效。
- **多线程并发下载与智能去重**：
  - 最大支持 **5 个任务并发下载**，队列上限 **50 个任务**（超限自动修剪历史已完成/失败记录）。
  - 本地存在同名非空 `.mp3` 文件时，通过 `node-id3` 读取 `artist` 标签比对创作者：作者一致则跳过下载（标记 `100%`）；作者不一致则自动重命名为 `${作者} - ${歌名}.mp3` 再下载，防止覆盖。
  - 下载完成的 `.mp3` 自动写入歌名与创作者 ID3 标签。
- **全中文 Web 控制台与双向同步播放**：
  - 基于 Express 5 + Socket.io 实时展示投屏状态、媒体直链、下载队列与进度。
  - 内置音视频播放器，默认开启**同步播放**，支持手机与网页端双向播放/暂停、进度跳转（Seek，带防振荡锁）、切歌与自动下一曲。

## 项目结构

```text
├── public/
│   └── index.html         # 全中文 Web 控制台、设置弹窗与内置音视频播放器
├── src/
│   ├── server.ts          # Express 主服务、Socket.io、UPnP SOAP/GENA 与 SSDP 广播
│   ├── downloader.ts      # 并发下载队列、本地去重校验与 ID3 标签写入
│   └── xml.ts             # DLNA / UPnP 设备与服务描述 XML 模板
├── downloads/             # 默认媒体保存目录（自动创建）
├── settings.json          # 网卡与保存目录持久化配置（自动生成）
├── test-push.js           # 本地模拟推送冒烟测试脚本
├── package.json
└── tsconfig.json
```

## 安装与运行

### 1. 安装依赖

```bash
npm install
```

### 2. 启动服务

```bash
# 自动选择物理局域网网卡启动
npm start

# 或手动指定网卡 IP 启动
npm start -- 192.168.1.100
```

启动后在浏览器打开控制台输出的访问地址（默认端口 `38200`，例如 `http://192.168.1.100:38200`）。

### 3. 本地模拟测试

在服务端运行状态下，另开终端执行：

```bash
node test-push.js
```

可模拟并发推送音频并验证下载、同歌手去重、同名不同歌手重命名与 ID3 写入流程。

## 常见问题

1. **手机搜索不到投屏设备？**
   - 检查手机与电脑是否处于同一局域网 Wi-Fi，可在网页右上角「**设置**」中切换正确的物理网卡并保存。
   - Windows 防火墙需放行 UDP `1900`（SSDP）与 TCP `38200` 端口。
   - 若控制台提示 `No sockets available, cannot start.`，通常是 Windows 自带的 `SSDP Discovery` 服务占用了 `1900` 端口，可在管理员命令行执行 `net stop SSDPSRV` 释放端口。
2. **浏览器提示“拦截了自动播放”？**
   - 现代浏览器默认阻止未交互页面的带声音自动播放，点击页面任意位置或手动点一次播放按钮即可恢复同步自动播放。
