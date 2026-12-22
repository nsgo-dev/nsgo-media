<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/banner/en-dark.webp">
    <img src=".github/banner/en-light.webp" alt="NSGo Media: Video player core for NSGo apps, powered by FFmpeg" width="100%">
  </picture>
</p>

<p align="center">
  <strong>English</strong> |
  <a href="docs/readme/README.zh-CN.md">简体中文</a>
</p>

<p align="center">
  <a href="https://pkg.go.dev/github.com/nsgo-dev/nsgo-media"><img alt="Go Reference" src="https://pkg.go.dev/badge/github.com/nsgo-dev/nsgo-media.svg"></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/license-MIT-blue"></a>
</p>

<p align="center">
  <a href="https://nsgo.dev"><img alt="Website" src="https://img.shields.io/badge/Website-nsgo.dev-0969da"></a>
  <a href="https://nsgo.dev/sponsors/"><img alt="Sponsors" src="https://img.shields.io/badge/Sponsors-nsgo.dev-ea4aaa?logo=githubsponsors&logoColor=white"></a>
</p>

<p align="center">
  A video player core for <a href="https://github.com/nsgo-dev/nsgo">NSGo</a> apps: it decodes with FFmpeg, keeps sound and picture in sync and draws the picture in a view, while the app builds its own controls.
</p>

## Install

In an NSGo app's directory:

```sh
go get github.com/nsgo-dev/nsgo-media@latest
```

Playback, sound, seeking, subtitles and hardware decoding work on macOS, Windows, Linux and iOS. The module is in development, so its API may still change between versions.

## Usage

An app opens a player, places its view and calls its methods from its own controls:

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

The player's state, such as `p.State()`, `p.Position()` and `p.Cues()`, is NSGo signals the app's views read.

The core loads FFmpeg's shared libraries at run time. `nsgo dev` and `nsgo build` download the ones this repository publishes and put them into the app; with `go run`, the system's FFmpeg 9 serves (`brew install ffmpeg` on macOS).

## Documentation

- [Guides](https://nsgo.dev/media/docs/core/): playback, streams, subtitles, passthrough and the FFmpeg libraries.
- [`examples/demo`](examples/demo): a small player with its own controls.
- [NSGo Player](docs/architecture/app.md), in `app/`: the first-party desktop app, playing local folders and other sources through [plugins](https://nsgo.dev/media/docs/plugins/).
- [Requirements](docs/architecture/requirements.md) and the [roadmap](https://github.com/nsgo-dev/nsgo-media/issues/2): what the core does and what comes next.

## Development

With [Go](https://go.dev/dl/) 1.27.5 or later, from the repository root:

```sh
go tool nsgo dev examples/demo  # run the demo app with hot reload
go tool nsgo check              # vet every package
go tool nsgo test               # every package's tests
cd app && go tool nsgo dev      # run NSGo Player, a module of its own; check and test it there too
```

See [ARCHITECTURE.md](ARCHITECTURE.md) for the design and [AGENTS.md](AGENTS.md) for how to work on the project.

## Sponsors

<a href="https://blacksmith.sh"><img src=".github/sponsors/blacksmith-powered-wob.png" alt="CI powered by Blacksmith" width="300"></a>

## License

Licensed under the [MIT License](LICENSE). The FFmpeg libraries the project builds are under the LGPL 2.1 or later; [what an app that ships them owes](https://nsgo.dev/media/docs/core/ffmpeg/#what-an-app-that-ships-them-owes) lists its duties.

Unless you explicitly state otherwise, any contribution you submit is licensed under the MIT License, without any additional terms or conditions.
