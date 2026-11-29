# RTSP 播放器

一个基于 Wails 框架开发的跨平台 RTSP 视频流播放器，支持 WebRTC 技术实现低延迟视频播放。

## 📋 项目概述

本项目是一个现代化的 RTSP 视频流播放器，采用 Go 后端处理视频流，React + TypeScript 前端构建用户界面。通过 WebRTC 技术实现 RTSP 流到 Web 端的高效转换和播放，具有低延迟、高画质的特点。

## ✨ 核心功能

- 🎥 **RTSP 流播放**: 支持标准 RTSP 协议视频流播放
- 🚀 **WebRTC 转换**: 将 RTSP 流转换为 WebRTC 格式，实现低延迟播放
- 🖥️ **跨平台支持**: 基于 Wails 框架，支持 Windows、macOS、Linux
- 📱 **现代化界面**: React + TypeScript + TailwindCSS 构建的响应式界面
- ⚡ **高性能**: Go 语言后端，高效的视频流处理

## 🏗️ 技术架构

### 后端技术栈

- **Go 1.23+**: 主要开发语言
- **Wails v2**: 跨平台桌面应用框架
- **deepch/vdk**: 视频处理库，支持 RTSP 和 WebRTC
- **Logrus**: 结构化日志记录

### 前端技术栈

- **React 18**: 用户界面库
- **TypeScript**: 类型安全的 JavaScript
- **Vite**: 快速构建工具
- **TailwindCSS**: 原子化 CSS 框架

## 📸 平台预览

|              Windows 平台              |              macOS 平台              |
| :------------------------------------: | :----------------------------------: |
| ![Windows 平台预览](./preview_win.jpg) | ![macOS 平台预览](./preview_mac.jpg) |

## 🚀 快速开始

### 环境要求

- Go 1.23 或更高版本
- Node.js 16+ 和 npm
- Wails CLI 工具

### 安装依赖

1. **安装 Wails CLI**

   ```bash
   go install github.com/wailsapp/wails/v2/cmd/wails@latest
   ```

2. **克隆项目**

   ```bash
   git clone git@github.com:knight-L/rtspPlayer.git
   cd rtspPlayer
   ```

3. **安装前端依赖**

   ```bash
   cd frontend
   npm install
   cd ..
   ```

### 开发模式

启动开发服务器（支持热重载）：

```bash
wails dev
```

开发模式特性：

- 前端热重载
- 后端自动重编译
- DevTools 支持
- 浏览器调试模式（访问 http://localhost:34115）

### 生产构建

构建可发布的应用程序：

```bash
wails build
```

构建产物将生成在 `build/bin/` 目录下。

## 📖 使用说明

### 基本使用

1. **启动应用**: 运行构建后的可执行文件
2. **输入 RTSP 地址**: 在输入框中输入有效的 RTSP 流地址
   ```
   示例: rtsp://192.168.1.110:8557
   ```
3. **开始播放**: 点击"播放"按钮开始视频流播放

### 支持的 RTSP 格式

- RTSP over TCP/UDP
- H.264 视频编码
- 标准 RTSP 认证

## 🧩 播放会话模型（会话归属确定性）

播放链路为：RTSP 地址（同时作为流标识）→ 确保流存在并按需启动唯一拉流协程 → 等待编码信息就绪 → 建立 WebRTC 会话推送画面。会话相关的核心设计：

- **一会话一通道**：每次成功的 `Play` 都会创建独立的 `playSession`，各自拥有独立的客户端条目、收包 channel 和 WebRTC muxer，两个会话绝不共享同一条收包通道。同一地址的重复播放只是同一条流上的不同客户端，拉流协程仍然只有一个。
- **会话句柄与显式释放**：`Play` 返回结构化结果（`ok` / `session_id` / `answer` / `error`），前端在切流、卸载或断开时凭 `session_id` 调用 `Stop`。会话结束（主动停止、写包失败、无视频超时）时由唯一的 pump 收尾逻辑同步释放客户端名额并关闭 muxer，已结束的会话不会再被计入在线观看者。
- **按需拉流自行退出**：流以 on-demand 方式运行，拉流协程周期性检查真实客户端数量；最后一个会话释放后协程退出并关闭物理连接，不会在后台继续拉流。
- **拉流 epoch 与关键帧闸门**：每次（重）连接都会推进流的 epoch、清空旧编码信息并排空客户端缓冲区中的旧连接数据。pump 以流的当前 epoch 为准丢弃旧帧，并在 epoch 变化后重新等待关键帧，因此重连期间的数据不会混入会话，恢复播放时一定从关键帧开始，不会先出现残缺画面。
- **并发发起**：并发的首次播放通过存储锁串行化，输掉建流竞争的请求加入已建好的流而不是失败；每个请求要么拿到独立可用的会话，要么收到带明确错误信息的失败结果（不再用空字符串表示失败）。

### 测试与新旧行为对照

后端通过可注入的假拉流端（`streamDialer`）和假 WebRTC muxer（`muxerFactory`）在不打开真实网络端口的情况下验证全链路：

```bash
go test -race ./...
```

覆盖场景：正常播放、同一地址重复发起、切流、播放器断开、拉流端断线重连、并发发起、关闭后无残留拉流、拨号失败重试、编码信息延迟就绪。`comparison_test.go` 用旧实现的内存模型（ack 判定观看者、无会话注册表、无 epoch、无关键帧闸门、断开不删客户端）对同一组操作做对照，可观察到旧行为下的僵尸客户端、后台残留拉流、重连串帧和空字符串失败，而新行为下这些现象全部消失。

## 🔧 配置说明

**wails.json** - Wails 项目配置

```json
{
  "name": "rtspPlayer",
  "outputfilename": "rtspPlayer",
  "frontend:install": "npm install",
  "frontend:build": "npm run build",
  "frontend:dev:watcher": "npm run dev",
  "author": {
    "name": "",
    "email": ""
  }
}
```

### WebRTC 配置

项目支持自定义 WebRTC 配置，包括：

- ICE 服务器设置
- 端口范围配置
- 连接认证

## 📁 项目结构

```
.
├── frontend/                # 前端代码
│   ├── src/
│   │   ├── App.tsx
│   │   ├── WebRtcPlayer.tsx
│   │   ├── Loading.tsx
│   │   └── main.tsx
│   ├── package.json
│   └── vite.config.ts
├── main.go                  # 应用入口
├── app.go
├── streamCore.go
├── streamWebRTC.go
├── storageStruct.go
├── storageServer.go
├── storageClient.go
├── storageStreamChannel.go
├── supportFunc.go
├── loggingLog.go
└── wails.json
```

## 🐛 故障排除

### 常见问题

1. **无法连接 RTSP 流**

   - 检查 RTSP 地址是否正确
   - 确认网络连接是否正常
   - 验证 RTSP 服务是否在线

2. **视频无法播放**

   - 检查浏览器 WebRTC 支持
   - 确认视频编码格式兼容性
   - 查看控制台错误信息

3. **连接频繁断开**

   - 检查网络稳定性
   - 调整 WebRTC 端口范围
   - 查看后端日志信息

### 日志调试

开启调试模式查看详细日志：

```bash
wails dev -debug
```

## 📝 许可证

本项目采用 MIT 许可证 - 查看 [LICENSE](LICENSE) 文件了解详情。

## 🙏 致谢

- [Wails](https://wails.io/) - 跨平台桌面应用框架
- [deepch/vdk](https://github.com/deepch/vdk) - 视频处理库
- [React](https://reactjs.org/) - 用户界面库
- [TailwindCSS](https://tailwindcss.com/) - CSS 框架
