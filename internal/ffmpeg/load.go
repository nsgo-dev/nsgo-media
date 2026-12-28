package ffmpeg

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg/library"
)

// Majors are the library major versions the binding's struct layouts are
// generated for (FFmpeg 9). Fields only move between majors, so any minor
// release of these loads.
var Majors = map[string]int{
	"avutil":     61,
	"swresample": 7,
	"swscale":    10,
	"avcodec":    63,
	"avformat":   63,
	"avfilter":   12,
}

// order is Majors' libraries in dependency order.
var order = []string{"avutil", "swresample", "swscale", "avcodec", "avformat", "avfilter"}

var (
	loadOnce sync.Once
	loadErr  error
	loadedAt string
)

// Load loads FFmpeg's libraries once, from the first directory of
// library.Dirs that holds them all at the majors the binding names, and
// binds their functions. Later calls return the first call's result.
func Load() error {
	loadOnce.Do(func() { loadErr = load() })
	return loadErr
}

// Dir is the directory the libraries were loaded from, empty for the
// system's search, once Load succeeded.
func Dir() string { return loadedAt }

func load() error {
	var tried []string
	for _, dir := range library.Dirs() {
		handles, err := openAll(dir)
		if err != nil {
			where := dir
			if where == "" {
				where = "the system's search path"
			}
			tried = append(tried, fmt.Sprintf("%s: %v", where, err))
			continue
		}
		if err := bind(handles); err != nil {
			return err
		}
		if err := checkVersions(); err != nil {
			return err
		}
		loadedAt = dir
		avLogSetLevel(logQuiet)
		return nil
	}
	return fmt.Errorf("ffmpeg: no FFmpeg %s libraries found (set %s to their directory):\n  %s",
		majorsString(), library.EnvDir, strings.Join(tried, "\n  "))
}

func openAll(dir string) (map[string]uintptr, error) {
	handles := map[string]uintptr{}
	for _, lib := range order {
		path := library.Path(runtime.GOOS, dir, lib, Majors[lib])
		h, err := dlopen(path)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", library.FileName(runtime.GOOS, lib, Majors[lib]), err)
		}
		handles[lib] = h
	}
	return handles, nil
}

func majorsString() string {
	var parts []string
	for _, lib := range order {
		parts = append(parts, fmt.Sprintf("%s %d", lib, Majors[lib]))
	}
	return strings.Join(parts, ", ")
}

// checkVersions refuses libraries whose run-time major is not the one
// their file name promised, as a renamed or rebuilt library might be.
func checkVersions() error {
	got := map[string]uint32{
		"avutil":     avutilVersion(),
		"swresample": swresampleVersion(),
		"swscale":    swscaleVersion(),
		"avcodec":    avcodecVersion(),
		"avformat":   avformatVersion(),
		"avfilter":   avfilterVersion(),
	}
	var errs []error
	for _, lib := range order {
		if major := int(got[lib] >> 16); major != Majors[lib] {
			errs = append(errs, fmt.Errorf("lib%s is version %d.%d.%d, the binding needs major %d",
				lib, got[lib]>>16, got[lib]>>8&0xff, got[lib]&0xff, Majors[lib]))
		}
	}
	return errors.Join(errs...)
}

// Version is the loaded FFmpeg's version string, such as "9.0.2".
func Version() string { return avVersionInfo() }

// sym is one function to bind: its library, C name and Go variable.
type sym struct {
	lib, name string
	fn        any
}

func bind(handles map[string]uintptr) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("ffmpeg: binding: %v", r)
		}
	}()
	for _, s := range symbols {
		addr, err := dlsym(handles[s.lib], s.name)
		if err != nil {
			return fmt.Errorf("ffmpeg: lib%s has no %s: %w", s.lib, s.name, err)
		}
		if p, ok := s.fn.(*uintptr); ok {
			*p = addr
			continue
		}
		purego.RegisterFunc(s.fn, addr)
	}
	return nil
}

// ptr is a C pointer argument or result.
type ptr = unsafe.Pointer

// Hot-path C function addresses called through purego.SyscallN to avoid
// purego.RegisterFunc's per-call reflect allocations and dispatch overhead.
var (
	symAvFree                  uintptr
	symAvFrameFree             uintptr
	symAvFrameUnref            uintptr
	symAvFrameMoveRef          uintptr
	symAvFrameGetBuffer        uintptr
	symAvFrameCopyProps        uintptr
	symAvFrameMakeWritable     uintptr
	symAvHwframeGetBuffer      uintptr
	symAvHwframeTransferData   uintptr
	symAvBufferUnref           uintptr
	symAvChannelLayoutDefault  uintptr
	symSwrConvert              uintptr
	symSwrGetDelay             uintptr
	symSwsScaleFrame           uintptr
	symAvcodecSendPacket       uintptr
	symAvcodecReceiveFrame     uintptr
	symAvcodecSendFrame        uintptr
	symAvcodecReceivePacket    uintptr
	symAvcodecFlushBuffers     uintptr
	symAvcodecDecodeSubtitle2  uintptr
	symAvsubtitleFree          uintptr
	symAvPacketFree            uintptr
	symAvPacketUnref           uintptr
	symAvPacketMoveRef         uintptr
	symAvPacketRef             uintptr
	symAvNewPacket             uintptr
	symAvBsfSendPacket         uintptr
	symAvBsfReceivePacket      uintptr
	symAvReadFrame             uintptr
	symAvformatSeekFile        uintptr
	symAvioFlush               uintptr
	symAvioSeek                uintptr
	symAvWriteFrame            uintptr
	symAvInterleavedWriteFrame uintptr
	symAvBuffersrcAddFrame     uintptr
	symAvBuffersinkGetFrame    uintptr
)

func avFree(p ptr) {
	purego.SyscallN(symAvFree, uintptr(p))
}

func avFrameFree(f **Frame) {
	purego.SyscallN(symAvFrameFree, uintptr(unsafe.Pointer(f)))
	runtime.KeepAlive(f)
}

func avFrameUnref(f *Frame) {
	purego.SyscallN(symAvFrameUnref, uintptr(unsafe.Pointer(f)))
}

func avFrameMoveRef(dst, src *Frame) {
	purego.SyscallN(symAvFrameMoveRef, uintptr(unsafe.Pointer(dst)), uintptr(unsafe.Pointer(src)))
}

func avFrameGetBuffer(f *Frame, align int32) int32 {
	r, _, _ := purego.SyscallN(symAvFrameGetBuffer, uintptr(unsafe.Pointer(f)), uintptr(uint32(align)))
	return int32(r)
}

func avFrameCopyProps(dst, src *Frame) int32 {
	r, _, _ := purego.SyscallN(symAvFrameCopyProps, uintptr(unsafe.Pointer(dst)), uintptr(unsafe.Pointer(src)))
	return int32(r)
}

func avFrameMakeWritable(f *Frame) int32 {
	r, _, _ := purego.SyscallN(symAvFrameMakeWritable, uintptr(unsafe.Pointer(f)))
	return int32(r)
}

func avHwframeGetBuffer(hwframeCtx ptr, f *Frame, flags int32) int32 {
	r, _, _ := purego.SyscallN(symAvHwframeGetBuffer, uintptr(hwframeCtx), uintptr(unsafe.Pointer(f)), uintptr(uint32(flags)))
	return int32(r)
}

func avHwframeTransferData(dst, src *Frame, flags int32) int32 {
	r, _, _ := purego.SyscallN(symAvHwframeTransferData, uintptr(unsafe.Pointer(dst)), uintptr(unsafe.Pointer(src)), uintptr(uint32(flags)))
	return int32(r)
}

func avBufferUnref(ref *ptr) {
	purego.SyscallN(symAvBufferUnref, uintptr(unsafe.Pointer(ref)))
	runtime.KeepAlive(ref)
}

func avChannelLayoutDefault(l ptr, channels int32) {
	purego.SyscallN(symAvChannelLayoutDefault, uintptr(l), uintptr(uint32(channels)))
}

func swrConvert(s ptr, out *ptr, outCount int32, in *ptr, inCount int32) int32 {
	r, _, _ := purego.SyscallN(symSwrConvert, uintptr(s), uintptr(unsafe.Pointer(out)), uintptr(uint32(outCount)), uintptr(unsafe.Pointer(in)), uintptr(uint32(inCount)))
	return int32(r)
}

func swrGetDelay(s ptr, base int64) int64 {
	r, _, _ := purego.SyscallN(symSwrGetDelay, uintptr(s), uintptr(base))
	return int64(r)
}

func swsScaleFrame(ctx ptr, dst, src *Frame) int32 {
	r, _, _ := purego.SyscallN(symSwsScaleFrame, uintptr(ctx), uintptr(unsafe.Pointer(dst)), uintptr(unsafe.Pointer(src)))
	return int32(r)
}

func avcodecSendPacket(c *CodecContext, p *Packet) int32 {
	r, _, _ := purego.SyscallN(symAvcodecSendPacket, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(p)))
	return int32(r)
}

func avcodecReceiveFrame(c *CodecContext, f *Frame) int32 {
	r, _, _ := purego.SyscallN(symAvcodecReceiveFrame, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(f)))
	return int32(r)
}

func avcodecSendFrame(c *CodecContext, f *Frame) int32 {
	r, _, _ := purego.SyscallN(symAvcodecSendFrame, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(f)))
	return int32(r)
}

func avcodecReceivePacket(c *CodecContext, p *Packet) int32 {
	r, _, _ := purego.SyscallN(symAvcodecReceivePacket, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(p)))
	return int32(r)
}

func avcodecFlushBuffers(c *CodecContext) {
	purego.SyscallN(symAvcodecFlushBuffers, uintptr(unsafe.Pointer(c)))
}

func avcodecDecodeSubtitle2(c *CodecContext, sub ptr, got *int32, p *Packet) int32 {
	r, _, _ := purego.SyscallN(symAvcodecDecodeSubtitle2, uintptr(unsafe.Pointer(c)), uintptr(sub), uintptr(unsafe.Pointer(got)), uintptr(unsafe.Pointer(p)))
	runtime.KeepAlive(got)
	return int32(r)
}

func avsubtitleFree(sub ptr) {
	purego.SyscallN(symAvsubtitleFree, uintptr(sub))
}

func avPacketFree(p **Packet) {
	purego.SyscallN(symAvPacketFree, uintptr(unsafe.Pointer(p)))
	runtime.KeepAlive(p)
}

func avPacketUnref(p *Packet) {
	purego.SyscallN(symAvPacketUnref, uintptr(unsafe.Pointer(p)))
}

func avPacketMoveRef(dst, src *Packet) {
	purego.SyscallN(symAvPacketMoveRef, uintptr(unsafe.Pointer(dst)), uintptr(unsafe.Pointer(src)))
}

func avPacketRef(dst, src *Packet) int32 {
	r, _, _ := purego.SyscallN(symAvPacketRef, uintptr(unsafe.Pointer(dst)), uintptr(unsafe.Pointer(src)))
	return int32(r)
}

func avNewPacket(p *Packet, size int32) int32 {
	r, _, _ := purego.SyscallN(symAvNewPacket, uintptr(unsafe.Pointer(p)), uintptr(uint32(size)))
	return int32(r)
}

func avBsfSendPacket(bsf ptr, p *Packet) int32 {
	r, _, _ := purego.SyscallN(symAvBsfSendPacket, uintptr(bsf), uintptr(unsafe.Pointer(p)))
	return int32(r)
}

func avBsfReceivePacket(bsf ptr, p *Packet) int32 {
	r, _, _ := purego.SyscallN(symAvBsfReceivePacket, uintptr(bsf), uintptr(unsafe.Pointer(p)))
	return int32(r)
}

func avReadFrame(c *FormatContext, p *Packet) int32 {
	r, _, _ := purego.SyscallN(symAvReadFrame, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(p)))
	return int32(r)
}

func avformatSeekFile(c *FormatContext, stream int32, minTS, ts, maxTS int64, flags int32) int32 {
	r, _, _ := purego.SyscallN(symAvformatSeekFile, uintptr(unsafe.Pointer(c)), uintptr(uint32(stream)), uintptr(minTS), uintptr(ts), uintptr(maxTS), uintptr(uint32(flags)))
	return int32(r)
}

func avioFlush(pb ptr) {
	purego.SyscallN(symAvioFlush, uintptr(pb))
}

func avioSeek(pb ptr, offset int64, whence int32) int64 {
	r, _, _ := purego.SyscallN(symAvioSeek, uintptr(pb), uintptr(offset), uintptr(uint32(whence)))
	return int64(r)
}

func avWriteFrame(c *FormatContext, p *Packet) int32 {
	r, _, _ := purego.SyscallN(symAvWriteFrame, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(p)))
	return int32(r)
}

func avInterleavedWriteFrame(c *FormatContext, p *Packet) int32 {
	r, _, _ := purego.SyscallN(symAvInterleavedWriteFrame, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(p)))
	return int32(r)
}

func avBuffersrcAddFrame(ctx ptr, f *Frame, flags int32) int32 {
	r, _, _ := purego.SyscallN(symAvBuffersrcAddFrame, uintptr(ctx), uintptr(unsafe.Pointer(f)), uintptr(uint32(flags)))
	return int32(r)
}

func avBuffersinkGetFrame(ctx ptr, f *Frame) int32 {
	r, _, _ := purego.SyscallN(symAvBuffersinkGetFrame, uintptr(ctx), uintptr(unsafe.Pointer(f)))
	return int32(r)
}

var (
	avutilVersion         func() uint32
	avVersionInfo         func() string
	avLogSetLevel         func(level int32)
	avStrerror            func(code int32, buf *byte, size uintptr) int32
	avMalloc              func(size uintptr) ptr
	avDictGet             func(d ptr, key string, prev ptr, flags int32) ptr
	avDictIterate         func(d ptr, prev ptr) ptr
	avDictSet             func(d *ptr, key, value string, flags int32) int32
	avDictFree            func(d *ptr)
	avFrameAlloc          func() *Frame
	avFrameClone          func(f *Frame) *Frame
	avGetPixFmt           func(name string) int32
	avGetPixFmtName       func(f int32) string
	avGetSampleFmt        func(name string) int32
	avGetSampleFmtName    func(f int32) string
	avSampleFmtIsPlanar   func(f int32) int32
	avGetBytesPerSample   func(f int32) int32
	avHwdeviceFindType    func(name string) int32
	avHwdeviceCtxCreate   func(ref *ptr, typ int32, device ptr, opts ptr, flags int32) int32
	avHwframeCtxAlloc     func(deviceCtx ptr) ptr
	avHwframeCtxInit      func(ref ptr) int32
	avBufferRef           func(ref ptr) ptr
	avChannelLayoutUninit func(l ptr)
	avChannelLayoutCopy   func(dst, src ptr) int32
	avOptSet              func(obj ptr, name, value string, flags int32) int32
	avOptFind             func(obj ptr, name string, unit ptr, optFlags, searchFlags int32) ptr
	avOptSetInt           func(obj ptr, name string, value int64, flags int32) int32

	swresampleVersion func() uint32
	swrAllocSetOpts2  func(s *ptr, outLayout ptr, outFmt, outRate int32, inLayout ptr, inFmt, inRate int32, logOffset int32, logCtx ptr) int32
	swrInit           func(s ptr) int32
	swrFree           func(s *ptr)

	swscaleVersion  func() uint32
	swsFreeContext  func(ctx ptr)
	swsAllocContext func() ptr

	avcodecVersion          func() uint32
	avcodecFindDecoder      func(id int32) *Codec
	avcodecFindDecoderByNm  func(name string) *Codec
	avcodecFindEncoderByNm  func(name string) *Codec
	avcodecAllocContext3    func(c *Codec) *CodecContext
	avcodecFreeContext      func(c **CodecContext)
	avcodecParametersToCtx  func(c *CodecContext, par *CodecParameters) int32
	avcodecOpen2            func(c *CodecContext, codec *Codec, opts *ptr) int32
	avcodecGetName          func(id int32) string
	avcodecGetHWConfig      func(c *Codec, i int32) ptr
	avPacketAlloc           func() *Packet
	avPacketSideDataGet     func(sd ptr, nb int32, typ int32) ptr
	avPacketGetSideData     func(p *Packet, typ int32, size *uintptr) ptr
	avcodecDescriptorByID   func(id int32) ptr
	avcodecParametersCopy   func(dst, src *CodecParameters) int32
	avcodecParamsFromCtx    func(par *CodecParameters, c *CodecContext) int32
	avcodecGetSupportedCfg  func(c *CodecContext, codec *Codec, config int32, flags uint32, out *ptr, n *int32) int32
	avcodecParametersAlloc  func() *CodecParameters
	avcodecParametersFree   func(p **CodecParameters)
	avBsfListParseStr       func(filters string, bsf *ptr) int32
	avBsfInit               func(bsf ptr) int32
	avBsfFree               func(bsf *ptr)
	avformatVersion         func() uint32
	avformatAllocContext    func() *FormatContext
	avformatOpenInput       func(c **FormatContext, url string, fmt ptr, opts *ptr) int32
	avFindInputFormat       func(name string) ptr
	avformatFindStreamInfo  func(c *FormatContext, opts ptr) int32
	avformatCloseInput      func(c **FormatContext)
	avioAllocContext        func(buf ptr, size int32, write int32, opaque uintptr, read, writeFn, seek uintptr) ptr
	avioContextFree         func(c *ptr)
	avGuessFormat           func(name string, filename, mime ptr) ptr
	avformatAllocOutputCtx2 func(c **FormatContext, ofmt ptr, name, filename string) int32
	avformatNewStream       func(c *FormatContext, codec ptr) *Stream
	avformatWriteHeader     func(c *FormatContext, opts *ptr) int32
	avWriteTrailer          func(c *FormatContext) int32
	avioOpen                func(pb *ptr, url string, flags int32) int32
	avioClosep              func(pb *ptr) int32
	avformatFreeContext     func(c *FormatContext)
	avfilterVersion         func() uint32
	avfilterGraphAlloc      func() ptr
	avfilterGraphFree       func(g *ptr)
	avfilterGetByName       func(name string) ptr
	avfilterGraphCreateFilt func(ctx *ptr, filt ptr, name, args string, opaque ptr, graph ptr) int32
	avfilterLink            func(src ptr, srcPad uint32, dst ptr, dstPad uint32) int32
	avfilterGraphConfig     func(graph ptr, log ptr) int32
)

var symbols = []sym{
	{"avutil", "avutil_version", &avutilVersion},
	{"avutil", "av_version_info", &avVersionInfo},
	{"avutil", "av_log_set_level", &avLogSetLevel},
	{"avutil", "av_strerror", &avStrerror},
	{"avutil", "av_malloc", &avMalloc},
	{"avutil", "av_free", &symAvFree},
	{"avutil", "av_dict_get", &avDictGet},
	{"avutil", "av_dict_iterate", &avDictIterate},
	{"avutil", "av_dict_set", &avDictSet},
	{"avutil", "av_dict_free", &avDictFree},
	{"avutil", "av_frame_alloc", &avFrameAlloc},
	{"avutil", "av_frame_free", &symAvFrameFree},
	{"avutil", "av_frame_unref", &symAvFrameUnref},
	{"avutil", "av_frame_move_ref", &symAvFrameMoveRef},
	{"avutil", "av_frame_clone", &avFrameClone},
	{"avutil", "av_frame_get_buffer", &symAvFrameGetBuffer},
	{"avutil", "av_frame_copy_props", &symAvFrameCopyProps},
	{"avutil", "av_frame_make_writable", &symAvFrameMakeWritable},
	{"avutil", "av_get_pix_fmt", &avGetPixFmt},
	{"avutil", "av_get_pix_fmt_name", &avGetPixFmtName},
	{"avutil", "av_get_sample_fmt", &avGetSampleFmt},
	{"avutil", "av_get_sample_fmt_name", &avGetSampleFmtName},
	{"avutil", "av_sample_fmt_is_planar", &avSampleFmtIsPlanar},
	{"avutil", "av_get_bytes_per_sample", &avGetBytesPerSample},
	{"avutil", "av_hwdevice_find_type_by_name", &avHwdeviceFindType},
	{"avutil", "av_hwdevice_ctx_create", &avHwdeviceCtxCreate},
	{"avutil", "av_hwframe_ctx_alloc", &avHwframeCtxAlloc},
	{"avutil", "av_hwframe_ctx_init", &avHwframeCtxInit},
	{"avutil", "av_hwframe_get_buffer", &symAvHwframeGetBuffer},
	{"avutil", "av_hwframe_transfer_data", &symAvHwframeTransferData},
	{"avutil", "av_buffer_unref", &symAvBufferUnref},
	{"avutil", "av_buffer_ref", &avBufferRef},
	{"avutil", "av_channel_layout_default", &symAvChannelLayoutDefault},
	{"avutil", "av_channel_layout_uninit", &avChannelLayoutUninit},
	{"avutil", "av_channel_layout_copy", &avChannelLayoutCopy},
	{"avutil", "av_opt_set", &avOptSet},
	{"avutil", "av_opt_set_int", &avOptSetInt},
	{"avutil", "av_opt_find", &avOptFind},

	{"swresample", "swresample_version", &swresampleVersion},
	{"swresample", "swr_alloc_set_opts2", &swrAllocSetOpts2},
	{"swresample", "swr_init", &swrInit},
	{"swresample", "swr_convert", &symSwrConvert},
	{"swresample", "swr_free", &swrFree},
	{"swresample", "swr_get_delay", &symSwrGetDelay},

	{"swscale", "swscale_version", &swscaleVersion},
	{"swscale", "sws_freeContext", &swsFreeContext},
	{"swscale", "sws_alloc_context", &swsAllocContext},
	{"swscale", "sws_scale_frame", &symSwsScaleFrame},

	{"avcodec", "avcodec_version", &avcodecVersion},
	{"avcodec", "avcodec_find_decoder", &avcodecFindDecoder},
	{"avcodec", "avcodec_find_decoder_by_name", &avcodecFindDecoderByNm},
	{"avcodec", "avcodec_find_encoder_by_name", &avcodecFindEncoderByNm},
	{"avcodec", "avcodec_alloc_context3", &avcodecAllocContext3},
	{"avcodec", "avcodec_free_context", &avcodecFreeContext},
	{"avcodec", "avcodec_parameters_to_context", &avcodecParametersToCtx},
	{"avcodec", "avcodec_open2", &avcodecOpen2},
	{"avcodec", "avcodec_send_packet", &symAvcodecSendPacket},
	{"avcodec", "avcodec_receive_frame", &symAvcodecReceiveFrame},
	{"avcodec", "avcodec_send_frame", &symAvcodecSendFrame},
	{"avcodec", "avcodec_receive_packet", &symAvcodecReceivePacket},
	{"avcodec", "avcodec_flush_buffers", &symAvcodecFlushBuffers},
	{"avcodec", "avcodec_get_name", &avcodecGetName},
	{"avcodec", "avcodec_get_hw_config", &avcodecGetHWConfig},
	{"avcodec", "avcodec_decode_subtitle2", &symAvcodecDecodeSubtitle2},
	{"avcodec", "avsubtitle_free", &symAvsubtitleFree},
	{"avcodec", "av_packet_alloc", &avPacketAlloc},
	{"avcodec", "av_packet_free", &symAvPacketFree},
	{"avcodec", "av_packet_unref", &symAvPacketUnref},
	{"avcodec", "av_packet_move_ref", &symAvPacketMoveRef},
	{"avcodec", "av_packet_ref", &symAvPacketRef},
	{"avcodec", "av_new_packet", &symAvNewPacket},
	{"avcodec", "av_packet_side_data_get", &avPacketSideDataGet},
	{"avcodec", "av_packet_get_side_data", &avPacketGetSideData},
	{"avcodec", "avcodec_descriptor_get", &avcodecDescriptorByID},
	{"avcodec", "avcodec_parameters_copy", &avcodecParametersCopy},
	{"avcodec", "avcodec_parameters_from_context", &avcodecParamsFromCtx},
	{"avcodec", "avcodec_get_supported_config", &avcodecGetSupportedCfg},
	{"avcodec", "avcodec_parameters_alloc", &avcodecParametersAlloc},
	{"avcodec", "avcodec_parameters_free", &avcodecParametersFree},
	{"avcodec", "av_bsf_list_parse_str", &avBsfListParseStr},
	{"avcodec", "av_bsf_init", &avBsfInit},
	{"avcodec", "av_bsf_send_packet", &symAvBsfSendPacket},
	{"avcodec", "av_bsf_receive_packet", &symAvBsfReceivePacket},
	{"avcodec", "av_bsf_free", &avBsfFree},

	{"avformat", "avformat_version", &avformatVersion},
	{"avformat", "avformat_alloc_context", &avformatAllocContext},
	{"avformat", "avformat_open_input", &avformatOpenInput},
	{"avformat", "av_find_input_format", &avFindInputFormat},
	{"avformat", "avformat_find_stream_info", &avformatFindStreamInfo},
	{"avformat", "avformat_close_input", &avformatCloseInput},
	{"avformat", "av_read_frame", &symAvReadFrame},
	{"avformat", "avformat_seek_file", &symAvformatSeekFile},
	{"avformat", "avio_alloc_context", &avioAllocContext},
	{"avformat", "avio_context_free", &avioContextFree},
	{"avformat", "avio_flush", &symAvioFlush},
	{"avformat", "avio_seek", &symAvioSeek},
	{"avformat", "av_guess_format", &avGuessFormat},
	{"avformat", "avformat_alloc_output_context2", &avformatAllocOutputCtx2},
	{"avformat", "avformat_new_stream", &avformatNewStream},
	{"avformat", "avformat_write_header", &avformatWriteHeader},
	{"avformat", "av_write_frame", &symAvWriteFrame},
	{"avformat", "av_interleaved_write_frame", &symAvInterleavedWriteFrame},
	{"avformat", "av_write_trailer", &avWriteTrailer},
	{"avformat", "avio_open", &avioOpen},
	{"avformat", "avio_closep", &avioClosep},
	{"avformat", "avformat_free_context", &avformatFreeContext},

	{"avfilter", "avfilter_version", &avfilterVersion},
	{"avfilter", "avfilter_graph_alloc", &avfilterGraphAlloc},
	{"avfilter", "avfilter_graph_free", &avfilterGraphFree},
	{"avfilter", "avfilter_get_by_name", &avfilterGetByName},
	{"avfilter", "avfilter_graph_create_filter", &avfilterGraphCreateFilt},
	{"avfilter", "avfilter_link", &avfilterLink},
	{"avfilter", "avfilter_graph_config", &avfilterGraphConfig},
	{"avfilter", "av_buffersrc_add_frame_flags", &symAvBuffersrcAddFrame},
	{"avfilter", "av_buffersink_get_frame", &symAvBuffersinkGetFrame},
}
