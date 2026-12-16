package desktop

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var kernel = windows.NewLazySystemDLL("kernel32.dll")

func prepareSession(bool) error { return nil }
func hasTray() bool             { return true }

// Explorer allocates a console exclusively for the new process. Never detach
// a caller's terminal, or intercept redirected stdin/stdout used by MCP.
func GraphicalLaunch() bool {
	var mode uint32
	if windows.GetConsoleMode(windows.Stdin, &mode) != nil || windows.GetConsoleMode(windows.Stdout, &mode) != nil {
		return false
	}
	var pids [2]uint32
	n, _, _ := kernel.NewProc("GetConsoleProcessList").Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)))
	return n == 1 && pids[0] == uint32(os.Getpid())
}

func Prepare() {
	if GraphicalLaunch() {
		kernel.NewProc("FreeConsole").Call()
	}
}

func openBrowser(url string) error {
	path, err := windows.UTF16PtrFromString(url)
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, nil, path, nil, nil, windows.SW_SHOWNORMAL)
}

func Alert(err error) {
	windows.MessageBox(0, windows.StringToUTF16Ptr(err.Error()), windows.StringToUTF16Ptr(title), windows.MB_ICONERROR|windows.MB_OK)
}

const loginKey = `Software\Microsoft\Windows\CurrentVersion\Run`

type windowsLogin string

func currentLoginItem() (loginItem, error) {
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return windowsLogin(path), nil
}

func (item windowsLogin) command() string {
	return syscall.EscapeArg(string(item)) + " desktop -login"
}

func (item windowsLogin) matches(command string) bool {
	args, err := windows.DecomposeCommandLine(command)
	return err == nil && len(args) == 3 && strings.EqualFold(args[0], string(item)) && args[1] == "desktop" && args[2] == "-login"
}

func (item windowsLogin) status() (loginState, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, loginKey, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return loginOff, nil
	}
	if err != nil {
		return "", err
	}
	defer k.Close()
	command, _, err := k.GetStringValue(title)
	if errors.Is(err, registry.ErrNotExist) {
		return loginOff, nil
	}
	if err != nil {
		return "", err
	}
	if !item.matches(command) {
		return loginStale, nil
	}
	return loginOn, nil
}

func (item windowsLogin) set(enabled bool) error {
	command := item.command()
	if enabled && len(command) > 260 {
		return fmt.Errorf("move %s to a shorter path before enabling start at sign-in", title)
	}
	k, _, err := registry.CreateKey(registry.CURRENT_USER, loginKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if enabled {
		return k.SetStringValue(title, command)
	}
	err = k.DeleteValue(title)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	return err
}
