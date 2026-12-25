//go:build !windows

package ffmpeg

func (e *Encoder) mfLowLatency() error { return nil }
