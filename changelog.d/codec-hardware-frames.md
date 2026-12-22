### Added

- Add `codec.Decoder.DecodeHardware` to draw decoded frames through `gpu.Device.ImportTexture` uncopied. (#112 by @oneo-me)
- Report the color matrix, range, transfer and primaries of pictures `codec` decodes as YUV. (#112 by @oneo-me)
- Add `codec.Decoder.DecodeNV12Into` to decode into the caller's buffers. (#112 by @oneo-me)
