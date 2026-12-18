### Added

- Add `VideoWriter.ClosePartial` to keep the frames written before a failed write. (#91 by @houko)

### Fixed

- Windows: Stop listing Media Foundation encoders that cannot encode in `mediafile.Encoders`. (#91 by @houko)
