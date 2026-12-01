package main

import (
	"fmt"
	"os/exec"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	dxgiDLL  = windows.NewLazySystemDLL("dxgi.dll")

	procSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	procGetSystemMetrics              = user32.NewProc("GetSystemMetrics")
	procMessageBoxTimeoutW            = user32.NewProc("MessageBoxTimeoutW")
	procMessageBoxW                   = user32.NewProc("MessageBoxW")
	procSetConsoleOutputCP            = kernel32.NewProc("SetConsoleOutputCP")
	procSetConsoleTitleW              = kernel32.NewProc("SetConsoleTitleW")
	procGetConsoleProcessList         = kernel32.NewProc("GetConsoleProcessList")
	procCreateDXGIFactory1            = dxgiDLL.NewProc("CreateDXGIFactory1")
)

// initPlatform 让进程按物理像素工作（DXGI 坐标、SendInput 坐标、虚拟桌面尺寸一致），并把控制台切到 UTF-8。
func initPlatform() {
	if procSetProcessDpiAwarenessContext.Find() == nil {
		// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = -4
		procSetProcessDpiAwarenessContext.Call(uintptr(^uintptr(3)))
	}
	procSetConsoleOutputCP.Call(65001)
}

func setConsoleTitle(s string) {
	p, _ := syscall.UTF16PtrFromString(s)
	procSetConsoleTitleW.Call(uintptr(unsafe.Pointer(p)))
}

// ownsConsole 为 true 表示是双击 exe 启动的（控制台只有本进程），退出前要停一下，不然窗口一闪就没了。
func ownsConsole() bool {
	var pids [4]uint32
	n, _, _ := procGetConsoleProcessList.Call(uintptr(unsafe.Pointer(&pids[0])), 4)
	return n == 1
}

func getSystemMetrics(i int) int32 {
	r, _, _ := procGetSystemMetrics.Call(uintptr(i))
	return int32(r)
}

type rect struct{ Left, Top, Right, Bottom int32 }

// virtualScreen 返回整个虚拟桌面（所有显示器拼起来）的物理像素矩形。
func virtualScreen() rect {
	x := getSystemMetrics(76) // SM_XVIRTUALSCREEN
	y := getSystemMetrics(77)
	w := getSystemMetrics(78)
	h := getSystemMetrics(79)
	return rect{x, y, x + w, y + h}
}

// ---------- DXGI 显示器枚举（不用 cgo，直接走 COM vtable） ----------

type Monitor struct {
	Adapter     int // DXGI adapter 序号，对应 ffmpeg -init_hw_device d3d11va:N
	Output      int // 该 adapter 下的 output 序号，对应 ddagrab output_idx
	Index       int // 全局序号，给用户选
	Name        string
	AdapterName string
	Rect        rect
	Primary     bool
}

func (m Monitor) Width() int  { return int(m.Rect.Right - m.Rect.Left) }
func (m Monitor) Height() int { return int(m.Rect.Bottom - m.Rect.Top) }

var iidIDXGIFactory1 = windows.GUID{Data1: 0x770aae78, Data2: 0xf26f, Data3: 0x4dba, Data4: [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}

func comCall(obj uintptr, index int, args ...uintptr) uintptr {
	vtbl := *(*uintptr)(unsafe.Pointer(obj))
	fn := *(*uintptr)(unsafe.Pointer(vtbl + uintptr(index)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{obj}, args...)...)
	return r
}

func comRelease(obj uintptr) { comCall(obj, 2) }

type dxgiOutputDesc struct {
	DeviceName         [32]uint16
	DesktopCoordinates rect
	AttachedToDesktop  int32
	Rotation           uint32
	Monitor            uintptr
}

type dxgiAdapterDesc1 struct {
	Description           [128]uint16
	VendorID              uint32
	DeviceID              uint32
	SubSysID              uint32
	Revision              uint32
	DedicatedVideoMemory  uintptr
	DedicatedSystemMemory uintptr
	SharedSystemMemory    uintptr
	AdapterLuid           [8]byte
	Flags                 uint32
}

func listMonitors() ([]Monitor, error) {
	if err := procCreateDXGIFactory1.Find(); err != nil {
		return nil, err
	}
	var factory uintptr
	hr, _, _ := procCreateDXGIFactory1.Call(uintptr(unsafe.Pointer(&iidIDXGIFactory1)), uintptr(unsafe.Pointer(&factory)))
	if int32(hr) < 0 {
		return nil, fmt.Errorf("CreateDXGIFactory1 失败: 0x%08x", uint32(hr))
	}
	defer comRelease(factory)

	var mons []Monitor
	for ai := 0; ; ai++ {
		var adapter uintptr
		// IDXGIFactory1::EnumAdapters1 = vtable[12]
		if int32(comCall(factory, 12, uintptr(ai), uintptr(unsafe.Pointer(&adapter)))) < 0 {
			break
		}
		var ad dxgiAdapterDesc1
		comCall(adapter, 10, uintptr(unsafe.Pointer(&ad))) // GetDesc1
		adName := windows.UTF16ToString(ad.Description[:])
		for oi := 0; ; oi++ {
			var output uintptr
			// IDXGIAdapter::EnumOutputs = vtable[7]
			if int32(comCall(adapter, 7, uintptr(oi), uintptr(unsafe.Pointer(&output)))) < 0 {
				break
			}
			var od dxgiOutputDesc
			comCall(output, 7, uintptr(unsafe.Pointer(&od))) // IDXGIOutput::GetDesc
			comRelease(output)
			if od.AttachedToDesktop == 0 {
				continue
			}
			mons = append(mons, Monitor{
				Adapter:     ai,
				Output:      oi,
				Index:       len(mons),
				Name:        windows.UTF16ToString(od.DeviceName[:]),
				AdapterName: adName,
				Rect:        od.DesktopCoordinates,
				Primary:     od.DesktopCoordinates.Left == 0 && od.DesktopCoordinates.Top == 0,
			})
		}
		comRelease(adapter)
	}
	if len(mons) == 0 {
		return nil, fmt.Errorf("没有找到可采集的显示器")
	}
	return mons, nil
}

// ---------- 子进程树管理 ----------
//
// 每个 ffmpeg 进程放进自己的 Job Object：先挂起启动 → 放进 job → 再恢复，保证它之后派生的子进程也都在 job 里。
// 这样“杀掉 job”就能杀掉整棵进程树。必须这样做：例如 Chocolatey 装的 ffmpeg 是个 shim，真正的 ffmpeg.exe
// 是它的子进程，只杀 shim 会留下继续占用 GPU 和桌面复制的孤儿进程。job 设了 KILL_ON_JOB_CLOSE，主程序退出时也会一并清掉。

var procNtResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

const processSuspendResume = 0x0800

func startTree(cmd *exec.Cmd) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	if err := cmd.Start(); err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|processSuspendResume, false, uint32(cmd.Process.Pid))
	if err == nil {
		err = windows.AssignProcessToJobObject(job, h)
		if err == nil {
			procNtResumeProcess.Call(uintptr(h))
		}
		windows.CloseHandle(h)
	}
	if err != nil {
		cmd.Process.Kill()
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

func killTree(job windows.Handle) {
	if job != 0 {
		windows.TerminateJobObject(job, 1)
		windows.CloseHandle(job)
	}
}

func hiddenProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}

// ---------- 被控端本人确认弹窗 ----------

// askConsent 弹出置顶的“是/否”对话框，超时自动拒绝。
func askConsent(text, caption string, timeout time.Duration) bool {
	res := make(chan bool, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		t, _ := syscall.UTF16PtrFromString(text)
		c, _ := syscall.UTF16PtrFromString(caption)
		const flags = 0x00000004 | 0x00000020 | 0x00000100 | 0x00010000 | 0x00040000 // YESNO|ICONQUESTION|DEFBUTTON2|SETFOREGROUND|TOPMOST
		var r uintptr
		if procMessageBoxTimeoutW.Find() == nil {
			r, _, _ = procMessageBoxTimeoutW.Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), flags, 0, uintptr(timeout.Milliseconds()))
		} else {
			r, _, _ = procMessageBoxW.Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), flags)
		}
		res <- r == 6 // IDYES
	}()
	select {
	case ok := <-res:
		return ok
	case <-time.After(timeout + 2*time.Second):
		return false
	}
}
