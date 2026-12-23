package audioout

import (
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// leaveThread moves the calling goroutine to another OS thread, as Go may
// between any two calls, by having goroutines locked to their threads take
// the one it runs on. It reports false when the goroutine is locked to its
// thread, which nothing can then take. release lets the threads go.
func leaveThread() (moved bool, release func()) {
	from, held := syscall.Gettid(), make(chan struct{})
	release = func() { close(held) }
	for range 200 {
		started := make(chan struct{})
		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			close(started)
			if syscall.Gettid() == from {
				<-held
			}
		}()
		<-started
		if syscall.Gettid() != from {
			return true, release
		}
	}
	return false, release
}

// TestPulseLockKeepsItsThread runs a passthrough stream against a main loop
// whose lock, like PulseAudio's, belongs to the thread that took it, and
// tries to move the goroutine off that thread within every locked section.
// It needs no PulseAudio, so it runs on every machine.
func TestPulseLockKeepsItsThread(t *testing.T) {
	var (
		loop     sync.Mutex // the main loop's lock
		owner    int        // the thread holding it, 0 for none
		release  func()
		sections int
		bad      = map[string]bool{}
	)
	// held checks a call that needs the lock.
	held := func(call string) {
		if syscall.Gettid() != owner {
			bad[call] = true
		}
	}
	swap(t, &paMainloopLock, func(uintptr) {
		loop.Lock()
		owner = syscall.Gettid()
		sections++
		_, release = leaveThread()
	})
	swap(t, &paMainloopUnlock, func(uintptr) {
		held("pa_threaded_mainloop_unlock")
		release()
		owner = 0
		loop.Unlock()
	})
	swap(t, &paMainloopAPI, func(uintptr) uintptr { held("pa_threaded_mainloop_get_api"); return 1 })
	swap(t, &paMainloopStop, func(uintptr) {})
	swap(t, &paMainloopFree, func(uintptr) {})
	swap(t, &paContextNew, func(uintptr, string) uintptr { held("pa_context_new"); return 1 })
	swap(t, &paContextConnect, func(uintptr, uintptr, int32, uintptr) int32 { held("pa_context_connect"); return 0 })
	swap(t, &paContextGetState, func(uintptr) int32 { held("pa_context_get_state"); return paContextReady })
	swap(t, &paContextErrno, func(uintptr) int32 { held("pa_context_errno"); return 0 })
	swap(t, &paContextDisconnect, func(uintptr) { held("pa_context_disconnect") })
	swap(t, &paContextUnref, func(uintptr) { held("pa_context_unref") })
	swap(t, &paStrerror, func(int32) string { return "refused" })
	info := new([8]uint64) // a pa_format_info
	swap(t, &paFormatInfoNew, func() uintptr { return uintptr(unsafe.Pointer(info)) })
	swap(t, &paFormatInfoFree, func(uintptr) {})
	swap(t, &paFormatInfoSetRate, func(uintptr, int32) {})
	swap(t, &paFormatInfoSetChans, func(uintptr, int32) {})
	swap(t, &paStreamNewExtended, func(uintptr, string, *uintptr, uint32, uintptr) uintptr {
		held("pa_stream_new_extended")
		return 1
	})
	var refuse int32
	swap(t, &paStreamConnectPlayback, func(uintptr, uintptr, unsafe.Pointer, int32, uintptr, uintptr) int32 {
		held("pa_stream_connect_playback")
		return refuse
	})
	var state int32 = paStreamReady
	swap(t, &paStreamGetState, func(uintptr) int32 { held("pa_stream_get_state"); return state })
	swap(t, &paStreamWritableSize, func(uintptr) uintptr { held("pa_stream_writable_size"); return 64 })
	swap(t, &paStreamWrite, func(uintptr, unsafe.Pointer, uintptr, uintptr, int64, int32) int32 {
		held("pa_stream_write")
		return 0
	})
	swap(t, &paStreamGetLatency, func(uintptr, *uint64, *int32) int32 { held("pa_stream_get_latency"); return 0 })
	swap(t, &paStreamCork, func(uintptr, int32, uintptr, uintptr) uintptr { held("pa_stream_cork"); return 1 })
	swap(t, &paOperationUnref, func(uintptr) { held("pa_operation_unref") })
	swap(t, &paStreamDisconnect, func(uintptr) int32 { held("pa_stream_disconnect"); return 0 })
	swap(t, &paStreamUnref, func(uintptr) { held("pa_stream_unref") })

	f := IEC{Codec: "ac3", SampleRate: 48000, Channels: 6}
	filled := make(chan struct{}, 1)
	open := func() *pulseIEC {
		return &pulseIEC{ml: 1, rate: f.CarrierRate(), frameBytes: 2 * f.CarrierChannels(), done: make(chan struct{}), fill: func([]byte) {
			select {
			case filled <- struct{}{}:
			default:
			}
		}}
	}
	// A stream that plays, pauses, stops being ready and closes.
	p := open()
	if err := p.connect(paEncodings[f.Codec], f); err != nil {
		t.Fatal(err)
	}
	p.wg.Add(1)
	go p.run()
	<-filled
	p.SetPaused(true)
	p.SetPaused(false)
	loop.Lock()
	state = paStreamFailed
	ran := sections
	loop.Unlock()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		loop.Lock()
		n := sections
		loop.Unlock()
		if n > ran {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the stream stopped polling")
		}
	}
	p.Close()
	// Streams the server refuses, at once and later.
	for _, refuse = range []int32{-1, 0} {
		p = open()
		if err := p.connect(paEncodings[f.Codec], f); err == nil {
			t.Error("a refused stream connected")
		}
		p.free()
	}
	if owner != 0 {
		t.Error("the lock is still held")
	}
	for call := range bad {
		t.Errorf("%s ran on a thread not holding the main loop's lock", call)
	}
	t.Logf("%d locked sections", sections)
}

// swap sets *v to fake until the test ends.
func swap[T any](t *testing.T, v *T, fake T) {
	old := *v
	*v = fake
	t.Cleanup(func() { *v = old })
}
