# Agent 避坑与快速上手指南 (AGENTS.md)

未来在此仓库工作的 OpenCode 或其他 Agent 请务必遵守以下 Repo 特定规则，以避免多网卡广播、端口冲突及同步逻辑中的常见错误。

## 1. 核心架构与运行命令

- **主入口**: `src/server.ts` (基于 Express, Socket.io 与 node-ssdp)
- **下载逻辑**: `src/downloader.ts` (并发数上限为 5，队列容量上限为 50，支持 node-id3 写入及本地文件跳过)
- **编译校验**: 每次修改后，必须运行 `npx tsc --noEmit` 进行 TypeScript 严格类型检查。由于配置了 `"exactOptionalPropertyTypes": true`，所有可选属性（如 `creator?: string`）在赋 `undefined` 值或作为变量处理时，在定义中应声明为 `creator?: string | undefined;`。
- **启动命令**: 
  - 自动匹配网卡启动: `npm start`
  - 手动指定 IP 启动: `npm start -- <局域网物理IP>` (如 `npm start -- 192.168.1.100`)

## 2. 局域网 SSDP 广播与网络天坑

- **虚拟网卡干扰**: 电脑中有 Docker, VMware, VPN, Clash TUN (`198.18.x.x`) 等虚拟网卡时，SSDP 默认可能绑定错误网卡导致手机搜不到设备。启动时控制台会打印活跃 IPv4 网卡列表。如果手机搜不到，必须要求用户通过 `npm start -- <物理网卡IP>` 指定与其手机在同一 WiFi 网段下的真实物理网卡 IP 启动。
- **SSDP 端口占用故障**: 在 Windows 系统上运行常因系统自带的 `SSDP Discovery` (SSDPSRV) 服务独占 `1900` 端口而抛出 `Error: No sockets available, cannot start.` 错误。服务器已有 `try...catch` 保护 HTTP 服务不崩，如遇到此冲突，提示用户在管理员终端执行 `net stop SSDPSRV` 关闭该服务以释放 1900 端口。

## 3. 双向控制与进度跳转同步

- **手机 UI 进度条不跳转问题**: 手机端轮询进度是通过调用 `GetPositionInfo`。若该响应中的 `TrackMetaData` 为空，手机端会丢弃该进度。因此在 `SetAVTransportURI` 时，服务器必须在 `currentMedia.metadata` 中缓存手机发来的原始元数据 XML，并在 `GetPositionInfo` 的 `<TrackMetaData>` 节点中通过 `escapeXml` 函数对其进行合规实体化转义后返回。
- **防止进度同步回环振荡**: PC 前端在收到手机跳转 `dlna-seek` 事件并修改 `currentTime` 时，会产生原生 `seeking` -> `timeupdate` 的反馈上报，导致进度被手机反复拉回。前端在 `dlna-seek` 时应开启 `isDLNASeeking = true` 锁，锁定 1 秒上报，以阻断事件环路冲突。
- **PC网页端切歌同步手机**: PC网页播放新文件时，前端必须通过 Socket 发送 `player-media-change` 事件通知后端更新 `currentMedia.uri` 和 `currentMedia.title`，这样手机在下一次轮询进度时，检测到当前 TrackURI 的改变，才会自动将手机端的歌名与封面切换为新歌。

## 4. 本地文件去重校验

- **去重不仅看歌名，还看作者**: 去重只在本地同名且文件大小非 0 时触发。对于 `.mp3` 音频，必须使用 `node-id3` 读取本地 MP3 的 `artist` 标签：
  - 如果本地文件的 `artist` 与推送来的 `creator` **不一致**，说明是不同歌手的同名歌曲，**不能跳过下载**。下载器会自动将新任务的文件名改名为 `${创作者} - ${原歌名}.mp3`，然后再行启动后台下载以防覆盖。
  - 只有同名且作者一致，或者非 MP3 文件，才会被标记为 `100% Completed` 并直接跳过网络下载。

## 5. 本地模拟测试

- 当无法在物理局域网下连接手机测试时，可在服务器运行状态下在另一个终端运行：
  `node test-push.js`
  该脚本会模拟并发推送三个音频并自动检验多线程下载、去重和 ID3 写入行为，可作为冒烟测试手段。
