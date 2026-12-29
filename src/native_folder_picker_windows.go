//go:build windows && !legacyui

package main

/*
#cgo LDFLAGS: -lole32 -lshell32 -luuid
#define COBJMACROS
#include <stdint.h>
#include <windows.h>
#include <shobjidl.h>

static HRESULT selectChromiumFolder(uintptr_t owner, LPCWSTR title, LPCWSTR start, PWSTR *path) {
    HRESULT hr = CoInitializeEx(NULL, COINIT_APARTMENTTHREADED | COINIT_DISABLE_OLE1DDE);
    if (FAILED(hr)) return hr;
    IFileOpenDialog *dialog = NULL;
    IShellItem *item = NULL;
    FILEOPENDIALOGOPTIONS options;
    hr = CoCreateInstance(&CLSID_FileOpenDialog, NULL, CLSCTX_INPROC_SERVER,
                          &IID_IFileOpenDialog, (void **)&dialog);
    if (SUCCEEDED(hr)) hr = IFileOpenDialog_GetOptions(dialog, &options);
    if (SUCCEEDED(hr)) hr = IFileOpenDialog_SetOptions(dialog, options | FOS_PICKFOLDERS | FOS_FORCEFILESYSTEM | FOS_PATHMUSTEXIST | FOS_NOCHANGEDIR);
    if (SUCCEEDED(hr)) hr = IFileOpenDialog_SetTitle(dialog, title);
    if (SUCCEEDED(hr) && start && SUCCEEDED(SHCreateItemFromParsingName(start, NULL, &IID_IShellItem, (void **)&item))) {
        IFileOpenDialog_SetDefaultFolder(dialog, item);
        IShellItem_Release(item);
        item = NULL;
    }
    if (SUCCEEDED(hr)) hr = IFileOpenDialog_Show(dialog, (HWND)owner);
    if (SUCCEEDED(hr)) hr = IFileOpenDialog_GetResult(dialog, &item);
    if (SUCCEEDED(hr)) hr = IShellItem_GetDisplayName(item, SIGDN_FILESYSPATH, path);
    if (item) IShellItem_Release(item);
    if (dialog) IFileOpenDialog_Release(dialog);
    CoUninitialize();
    return hr;
}
*/
import "C"

import (
	"fmt"
	"path/filepath"
	"runtime"
	"unsafe"

	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

func openNativeChromiumFolder(owner win.HWND, current string) (string, bool, error) {
	if owner == 0 {
		return "", false, fmt.Errorf("找不到浏览器设置的主窗口")
	}
	var start *uint16
	if executable := resolveChromiumExecutablePath(current); executable != "" {
		start, _ = windows.UTF16PtrFromString(filepath.Dir(executable))
	}
	title := windows.StringToUTF16Ptr("选择 Chromium 所在目录")
	var result C.PWSTR
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hr := uint32(C.selectChromiumFolder(C.uintptr_t(owner), (*C.WCHAR)(unsafe.Pointer(title)), (*C.WCHAR)(unsafe.Pointer(start)), &result))
	if result != nil {
		defer win.CoTaskMemFree(uintptr(unsafe.Pointer(result)))
	}
	if hr == 0x800704C7 { // HRESULT_FROM_WIN32(ERROR_CANCELLED)
		return "", false, nil
	}
	if int32(hr) < 0 || result == nil {
		return "", false, fmt.Errorf("Windows 文件夹选择器错误：0x%08X", hr)
	}
	return windows.UTF16PtrToString((*uint16)(unsafe.Pointer(result))), true, nil
}
