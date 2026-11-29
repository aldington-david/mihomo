package dialer

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestTFOFallback(t *testing.T) {
	if mode := os.Getenv("MIHOMO_TFO_TEST_CHILD"); mode != "" {
		testTFOFallbackChild(t, mode)
		return
	}
	for _, mode := range []string{"native", "legacy", "tcp-epipe", "tcp-eopnotsupp", "permission", "control-error", "empty"} {
		t.Run(mode, func(t *testing.T) {
			command := exec.Command(os.Args[0], "-test.run=^TestTFOFallback$", "-test.v")
			command.Env = append(os.Environ(), "MIHOMO_TFO_TEST_CHILD="+mode)
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("child: %v\n%s", err, output)
			}
		})
	}
}

// Seccomp injects errors at the real syscall without adding runtime test hooks.
func installTFOTestFilter(t *testing.T, filter []unix.SockFilter) {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	_, _, err := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER,
		unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&program)))
	runtime.KeepAlive(filter)
	if err != 0 {
		t.Fatal(err)
	}
}

func rejectTFOSocketOption(t *testing.T, errno syscall.Errno) {
	installTFOTestFilter(t, []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.SYS_SETSOCKOPT, Jf: 5},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 24},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.IPPROTO_TCP, Jf: 3},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 32},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.TCP_FASTOPEN_CONNECT, Jf: 1},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(errno)},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	})
}

func rejectTFOSendmsg(t *testing.T, errno syscall.Errno) {
	installTFOTestFilter(t, []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.SYS_SENDMSG, Jf: 3},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 32},
		{Code: unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K, K: unix.MSG_FASTOPEN, Jf: 1},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(errno)},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	})
}

func testTFOFallbackChild(t *testing.T, mode string) {
	if mode == "permission" {
		rejectTFOSocketOption(t, syscall.EPERM)
	} else if mode != "native" {
		rejectTFOSocketOption(t, syscall.ENOPROTOOPT)
	}
	if mode == "tcp-epipe" {
		rejectTFOSendmsg(t, syscall.EPIPE)
	} else if mode == "tcp-eopnotsupp" {
		rejectTFOSendmsg(t, syscall.EOPNOTSUPP)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := listener.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var controls atomic.Int32
	dialer := net.Dialer{ControlContext: func(_ context.Context, network, address string, raw syscall.RawConn) error {
		controls.Add(1)
		if network != "tcp4" || address != listener.Addr().String() {
			t.Errorf("control arguments: %s %s", network, address)
		}
		if mode == "control-error" {
			return syscall.EPERM
		}
		var optionError error
		err := raw.Control(func(fd uintptr) {
			optionError = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_KEEPALIVE, 1)
		})
		if err != nil {
			return err
		}
		return optionError
	}}
	for attempt := 0; attempt < 2; attempt++ {
		controls.Store(0)
		connection, err := dialTFO(context.Background(), dialer, "tcp4", listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		first := []byte("first:" + strings.Repeat("x", 32768))
		if mode == "empty" {
			first = nil
		}
		n, err := connection.Write(first)
		if mode == "permission" || mode == "control-error" {
			connection.Close()
			if n != 0 || !errors.Is(err, syscall.EPERM) || controls.Load() != 1 {
				t.Fatalf("non-capability failure: n=%d err=%v controls=%d", n, err, controls.Load())
			}
			return
		}
		if err != nil || n != len(first) {
			connection.Close()
			t.Fatalf("first write: n=%d err=%v", n, err)
		}
		peer, err := listener.Accept()
		if err != nil {
			connection.Close()
			t.Fatal(err)
		}
		peer.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := connection.Write([]byte("second")); err != nil {
			t.Fatal(err)
		}
		connection.Close()
		got, err := io.ReadAll(peer)
		peer.Close()
		if err != nil || string(got) != string(first)+"second" {
			t.Fatalf("payload was lost or duplicated: bytes=%d err=%v", len(got), err)
		}
		wantControls := int32(1)
		if attempt == 0 && mode == "legacy" {
			wantControls = 2
		} else if attempt == 0 && strings.HasPrefix(mode, "tcp-") {
			wantControls = 3
		}
		if controls.Load() != wantControls {
			t.Fatalf("wrong fallback/cache path: attempt=%d controls=%d want=%d", attempt, controls.Load(), wantControls)
		}
	}
}
