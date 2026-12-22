### Fixed

- Apply `codec.Encoder.SetBitRate` on VideoToolbox encoders, from a keyframe at the next frame. (#111 by @oneo-me)
- Keep the frames an encoder still delays when `SetBitRate` reopens it, as on Media Foundation. (#111 by @oneo-me)
- Stop `codec.Encoder.SetBitRate` from forcing a keyframe when the rate is unchanged. (#111 by @oneo-me)
