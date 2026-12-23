package ffmpeg

import (
	"runtime"
	"syscall"
	"testing"
	"unsafe"
)

var getCurrentThreadID = syscall.NewLazyDLL("kernel32.dll").NewProc("GetCurrentThreadId")

func threadID() uintptr {
	id, _, _ := getCurrentThreadID.Call()
	return id
}

// leaveThread moves the calling goroutine to another OS thread, as Go may
// between any two calls, by having goroutines locked to their threads take
// the one it runs on. It reports false when the goroutine is locked to its
// thread, which nothing can then take. release lets the threads go.
func leaveThread() (moved bool, release func()) {
	from, held := threadID(), make(chan struct{})
	release = func() { close(held) }
	for range 200 {
		started := make(chan struct{})
		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			close(started)
			if threadID() == from {
				<-held
			}
		}()
		<-started
		if threadID() != from {
			return true, release
		}
	}
	return false, release
}

// TestD3D11LockIsReleased locks a device whose lock is a Windows mutex, as
// hwcontext_d3d11va.c makes it, tries to move the goroutine to another
// thread, and checks that Unlock gives the mutex back: another thread can
// take it, as the decoder must. It needs no device that decodes.
func TestD3D11LockIsReleased(t *testing.T) {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	createMutex, releaseMutex := kernel32.NewProc("CreateMutexW"), kernel32.NewProc("ReleaseMutex")
	mutex, _, err := createMutex.Call(0, 0, 0)
	if mutex == 0 {
		t.Fatal(err)
	}
	defer syscall.CloseHandle(syscall.Handle(mutex))
	// An AVD3D11VADeviceContext with d3d11va_default_lock and
	// d3d11va_default_unlock, which run on the thread calling them.
	dev := new([16]uintptr)
	set := func(off uintptr, v uintptr) { dev[off/unsafe.Sizeof(v)] = v }
	set(offAVD3D11VADeviceContextLockCtx, mutex)
	set(offAVD3D11VADeviceContextLock, syscall.NewCallback(func(ctx uintptr) uintptr {
		syscall.WaitForSingleObject(syscall.Handle(ctx), syscall.INFINITE)
		return 0
	}))
	set(offAVD3D11VADeviceContextUnlock, syscall.NewCallback(func(ctx uintptr) uintptr {
		releaseMutex.Call(ctx)
		return 0
	}))
	s := D3D11Surface{dev: unsafe.Pointer(dev)}

	s.Lock()
	moved, release := leaveThread()
	s.Unlock()
	if moved {
		t.Error("the goroutine left the thread that owns the lock")
	}
	taken := make(chan uint32)
	go func() {
		// Never unlocked, this thread ends with the goroutine, so it is not
		// the one that took the lock above.
		runtime.LockOSThread()
		r, _ := syscall.WaitForSingleObject(syscall.Handle(mutex), 0)
		if r == syscall.WAIT_OBJECT_0 {
			releaseMutex.Call(mutex)
		}
		taken <- r
	}()
	if r := <-taken; r != syscall.WAIT_OBJECT_0 {
		t.Errorf("the lock is still held after Unlock: WaitForSingleObject gave %#x", r)
	}
	release()
}
