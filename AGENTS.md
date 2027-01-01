# Agent 避坑与快速上手指南 (AGENTS.md)

未来在此仓库工作的 OpenCode 或其他 Agent 请务必遵守以下 Repo 特定规则，以避免多网卡广播、端口冲突、mpv 控制及同步逻辑中的常见错误。

## 1. 核心架构与构建校验

- **语言/框架**：Go 1.26 + Wails v2（桌面版，构建标签 `!headless`），同一份代码用 `headless` 构建标签编译为 Linux 无头服务版（飞牛 NAS）。
- **入口**：`main.go` + `app.go`（桌面版，Wails 绑定、托盘）；`headless_app.go` + `headless_intercom.go`（无头版，systemd 托管）。
- **核心包**：
  - `internal/dlna/`：UPnP HTTP/SOAP、GENA 事件、SSDP、`/media/` 与 `/proxy`，以及同端口的 Web UI / `extraRoutes`（`RegisterRoute`）和额外 HTTPS 监听（`StartHTTPS`）。
  - `internal/downloader/`：并发下载（上限 5、队列 50）与 MP3 ID3 去重。
  - `internal/player/mpv.go`：通过 JSON IPC Socket 控制后台 `mpv`（桌面版不使用 mpv，由前端 `<audio>` 播放）。
  - `internal/intercom/`：喊话录音内存存储（`store.go`）与局域网 HTTPS 自签名证书（`cert.go`）。
- **前端**：`frontend/index.html`（单文件内联 JS + 样式在 `styles.css`），用 `isWails` 判断走 Wails 绑定还是 HTTP `/api/*`（路由在 `web_bridge.go`）。新增后端能力时两套入口都要补：`App` 方法 + `web_bridge.go` 路由 + `Bridge` 封装，桌面版还要重新 `wails build` 生成绑定。
- **校验命令**（每次修改后至少跑这些，不要用 `npx tsc`，本项目没有 TS/Node 构建）：
  ```bash
  gofmt -l .
  go build -buildvcs=false ./...
  go vet -buildvcs=false ./...
  go vet -buildvcs=false -tags headless ./...
  go test -buildvcs=false ./...
  # 交叉编译 NAS 版
  GOOS=linux GOARCH=amd64 go build -buildvcs=false -tags headless -o build/bin/dlna_tt_linux_amd64 .
  # Windows 桌面版发布
  wails build
  ```
- **Git 坑**：本机仓库可能报 `dubious ownership`，使用 `git -c safe.directory=D:/D_DEV/ToyProject/DLNA_TT ...`；`go build` 需要 `-buildvcs=false`。

## 2. 局域网 SSDP 广播与网络天坑

- **虚拟网卡干扰**：Docker/VMware/VPN/Clash TUN（`198.18.x.x`）等虚拟网卡可能让 SSDP 绑错网卡。`GetLocalIP` 会优先物理局域网网卡；手机搜不到时，在界面「设置」中切换监听网卡，或启动参数 `-ip <局域网物理IP>`（桌面版传 `-- <IP>`）。
- **SSDP 端口占用**：Windows 上 `SSDP Discovery`(SSDPSRV) 独占 1900 时 `ssdp.Start` 报 `No sockets available, cannot start.`，HTTP 服务与 HTTPS 仍会启动；提示管理员执行 `net stop SSDPSRV`。
- **端口**：HTTP `38200`、喊话 HTTPS `38443`（`dlna.DefaultHTTPSPort`），Windows 防火墙需放行 UDP 1900 + TCP 38200 + TCP 38443。

## 3. 播放、事件与双向同步

- **事件统一走 `App.Emit`**：桌面版发 Wails runtime 事件，同时经 `sseHub` 广播给网页端 `/api/events`；前端在 `bindBackendEvents()` 注册处理。
- **headless 的媒体控制有两个入口**：DLNA 手机指令走 `Emit("play-now"/"dlna-play"/...)`；**网页遥控走 `RemoteControl()`（`/api/player/control`），不经过 `Emit`**。任何"用户操作优先"的逻辑（如打断喊话）两处都要处理。
- **防止进度同步回环**：前端 `dlna-seek` 时开启 `isDLNASeeking` 锁 1 秒；喊话压低音乐期间用 `isIntercomDucking()` 抑制 `volumechange` 上报（否则会被当成用户调音量写回 DLNA）。
- **mpv 回调必须经 `dispatch` 到串行 goroutine**：`readEvents` 所在的 IPC 读线程绝不能被同步命令等待（`sendCommandSync` 需要它读响应），否则死锁/超时。

## 4. 语音喊话（最容易踩坑）

- **接口**：`POST /api/intercom/send?from=&duration=`（原始音频字节，Content-Type 为 `audio/*`）、`GET /api/intercom/audio?id=`、`POST /api/intercom/finished`、`GET /api/intercom/state`；事件 `intercom-state` / `intercom-play` / `intercom-end`。
- **互斥与时长**：`intercomManager` 串行占用；忙碌返回 `{ok:false,busy:true,error:"正在喊话中，请稍候"}`（HTTP 409）。结束由 `duration+0.8s` 定时器兜底；headless 替换模式可被 mpv 的 `end-file` 提前结束。
- **按住说话 + 下滑取消（前端手势）**：PTT 按钮 `pointerdown` 记录 `startY` 并开始录音；`pointermove` 时 `clientY - startY >= INTERCOM_CANCEL_DISTANCE(70px)` 进入 `ic.cancelArmed`，UI 切换为灰色“松开 取消”+ 指引高亮；`pointerup` 时 `cancelArmed` 为真则 `stopIntercomRecording(true)` 丢弃，否则发送。`pointercancel`/`lostpointercapture`/窗口 `blur` 一律按取消处理（防误发送）；键盘按住空格/回车说话、按住期间 `Esc` 取消。权限弹窗期间松手（`!ic.pressing`）不得再开始录音。
- **mpv 叠加（NAS 放歌中）必须用 `af=lavfi` 方案**：`lavfi=graph="volume=<g>[m];amovie=filename=<临时文件>[ic];[m][ic]amix=inputs=2:normalize=0:duration=first"`，喊话结束/被打断时 `set_property af ""` 并在 Go 侧恢复音量/静音。
  - **不要**用 `audio-add` + `lavfi-complex`：mpv 0.35 上外部音轨按主文件时间轴从 0 秒对齐（歌曲播到中段后再加入只能听到喊话尾部甚至无声）；清掉 `lavfi-complex` 后音乐音轨不会重新选中（`aid=false`，`time-pos` 冻结），音乐直接停摆。这是实测结论，别再走回头路。
  - `amovie` 的 filename 直接嵌入滤镜串，路径只允许安全字符（临时目录 `/tmp/dlna_tt_intercom/<hex>.<ext>` 满足）。
- **降级路径（音乐暂停/停止或滤镜链失败）**：`PlayIntercomReplace` 替换播放并设 `suppressDLNA=true` 屏蔽进度/状态/结束上报（防止手机自动下一曲）；结束后 `PlayURLAt(uri, pos, pauseAfter)` 恢复，位置优先用 `mpv.GetTimePos()` 精确查询。
- **mpv 版本差异**：`loadfile url replace -1 start=X` 是 mpv ≥0.38 语法，<0.38 为 `loadfile url replace start=X`；启动时用 `mpv --version` 探测（`ParseMPVMinor`），未知时两种都试。**不要**在 `monitorLoop` 启动前发需要响应的 IPC 命令（会超时）。
- **`start-file` 事件要读 `p.paused`**：暂停状态下 loadfile 仍是暂停（`PAUSED_PLAYBACK`）；`PlayURL` 先 `pause=false` 再 `loadfile`。
- **浏览器录音必须安全上下文**：`https://<IP>:38443/`（自签证书 `intercom-cert.pem`/`intercom-key.pem` 保存在程序目录，覆盖全部网卡 IP，IP 变化时下次启动重签）或 `localhost`；Wails 窗口的 `http://wails.localhost` 下 WebView2 默认放行麦克风。HTTP 局域网 IP 下前端会提示改用 HTTPS 地址。
- **无鉴权**：喊话接口当前没有口令，仅适用于可信局域网；不要把它暴露到公网（文档中已注明）。

## 5. 本地与真机验证

- 单元测试：`internal/intercom/store_test.go`（存储/证书/过期/数量）、`internal/player/mpv_test.go`（版本解析）、`intercom_test.go`（忙碌拒绝、定时结束、打断、并发抢占、校验）、`internal/dlna/server_test.go`。
- 不接手机时可直接打 HTTP API 验证（`/api/player/media` + `/api/player/control` 播本地 `/media/xxx`，再 `POST /api/intercom/send` 上传测试音频，用 `/api/state` 看 `mediaState.state`/`intercom.state`）。
- 在 NAS 真机上验证 mpv 音频链路可用 `snd-aloop` 环回声卡抓包：`modprobe snd-aloop` → `POST /api/audio-device {"device":"alsa/plughw:CARD=Loopback,DEV=0"}` → `arecord -D plughw:CARD=Loopback,DEV=1 -f S16_LE -r 48000 -c 2 -t wav -d N out.wav` 播放/喊话 → `ffmpeg showspectrumpic` / `volumedetect` 分析。**测试后必须恢复原 audioDevice（bluetooth/3.5mm）、`POST /api/player/control stop`、SOAP `SetAVTransportURI` 清空当前媒体，并 `rmmod snd-aloop`**，避免影响用户。
- 排查 headless 问题时注意 `mpv --no-terminal` 不会把 stderr 写进日志，journal 里只有 Go 自己打印的 `[Intercom]` / `[MPV]` 行与 bluealsa 调试输出（`journalctl -u dlna_tt --no-pager -o cat | grep -aiE 'intercom|\[MPV\]'`，需要 sudo）。
