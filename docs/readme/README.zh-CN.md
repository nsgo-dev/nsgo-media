<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="../../.github/banner/zh-dark.webp">
    <img src="../../.github/banner/zh-light.webp" alt="NSGo Media：面向 NSGo 应用的视频播放器内核，由 FFmpeg 驱动" width="100%">
  </picture>
</p>

<p align="center">
  <a href="../../README.md">English</a> |
  <strong>简体中文</strong>
</p>

<p align="center">
  <a href="https://pkg.go.dev/github.com/nsgo-dev/nsgo-media"><img alt="Go 文档" src="https://pkg.go.dev/badge/github.com/nsgo-dev/nsgo-media.svg"></a>
  <a href="../../LICENSE"><img alt="许可证" src="https://img.shields.io/badge/license-MIT-blue"></a>
</p>

<p align="center">
  <a href="https://nsgo.dev"><img alt="官网" src="https://img.shields.io/badge/%E5%AE%98%E7%BD%91-nsgo.dev-0969da"></a>
  <a href="https://nsgo.dev/sponsors/"><img alt="赞助" src="https://img.shields.io/badge/%E8%B5%9E%E5%8A%A9-nsgo.dev-ea4aaa?logo=githubsponsors&logoColor=white"></a>
</p>

<p align="center">
  面向 <a href="https://github.com/nsgo-dev/nsgo">NSGo</a> 应用的视频播放器内核：用 FFmpeg 解码，同步声音和画面，并在视图中绘制画面；控制界面由应用自己实现。
</p>

## 安装

在 NSGo 应用的目录里运行：

```sh
go get github.com/nsgo-dev/nsgo-media@latest
```

播放、声音、定位、字幕和硬件解码已可在 macOS、Windows、Linux 和 iOS 上使用。模块仍在开发中，API 在版本之间可能还会变化。

## 用法

应用创建播放器，放置它的视图，并在自己的控件里调用它的方法：

```go
func Root(cx *core.Scope) core.Node {
	p := player.New(cx)
	p.Open("movie.mkv")
	return core.View{Children: []core.Node{
		player.View{Player: p},
		ui.Button{Text: "Play", OnPress: p.Play},
	}}
}
```

播放器的状态（如 `p.State()`、`p.Position()` 和 `p.Cues()`）是 NSGo 信号，应用的视图直接读取。

内核在运行时加载 FFmpeg 动态库。`nsgo dev` 和 `nsgo build` 会下载本存储库发布的库并放进应用；用 `go run` 时使用系统的 FFmpeg 9（macOS 上可 `brew install ffmpeg`）。

## 文档

- [指南](https://nsgo.dev/zh/media/docs/core/)：播放、流媒体、字幕、直通和 FFmpeg 库。
- [`examples/demo`](../../examples/demo)：带自定义控件的小播放器。
- `app/` 里的 [NSGo Player](../../docs/architecture/app.md)：第一方桌面应用，播放本地文件夹，其他来源由[插件](https://nsgo.dev/zh/media/docs/plugins/)提供。
- [需求](../../docs/architecture/requirements.md)和[路线图](https://github.com/nsgo-dev/nsgo-media/issues/2)：内核做什么，接下来做什么。

## 开发

安装 [Go](https://go.dev/dl/) 1.27.5 或更新版本后，在仓库根目录运行：

```sh
go tool nsgo dev examples/demo  # 以热重载运行 demo 应用
go tool nsgo check              # 检查所有包
go tool nsgo test               # 运行所有包的测试
cd app && go tool nsgo dev      # 运行 NSGo Player，它是独立的模块，也在那里检查和测试
```

设计见 [ARCHITECTURE.md](../../ARCHITECTURE.md)，参与方式见 [AGENTS.md](../../AGENTS.md)。

## 赞助

<a href="https://blacksmith.sh"><img src="../../.github/sponsors/blacksmith-powered-wob.png" alt="CI powered by Blacksmith" width="300"></a>

## 许可证

本项目以 [MIT 许可证](../../LICENSE) 授权。项目构建的 FFmpeg 库以 LGPL 2.1 或更新版本授权；分发这些库的应用需要履行的义务见 [FFmpeg 库](https://nsgo.dev/zh/media/docs/core/ffmpeg/)。

除非你明确声明，否则你提交的任何贡献均以 MIT 许可证授权，不附加任何额外条款或条件。
