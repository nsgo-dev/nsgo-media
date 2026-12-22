//go:build !windows && !linux && !darwin

package gpuframe

import "github.com/nsgo-dev/nsgo-media/internal/ffmpeg"

// Slot is empty where pictures never go to the GPU.
type Slot struct{}

func (*Slot) Export(*ffmpeg.Frame, bool) (Picture, error) { return Picture{}, errNoGPU }
func (*Slot) Unmap()                                      {}
func (*Slot) Free()                                       {}

// Supported is 1 where pictures export, else 0.
const Supported = 0

// Copies reports that a Slot holds a copy of its picture, so the decoded
// frame need not outlive Export.
const Copies = false
