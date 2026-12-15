package photowindow

import "golang.org/x/sys/windows"

// Request physical device pixels even when Windows scales the desktop.
func enableDPI() {
	proc := windows.NewLazySystemDLL("user32.dll").NewProc("SetProcessDpiAwarenessContext")
	if proc.Find() == nil {
		proc.Call(^uintptr(3)) // DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2
	}
}
