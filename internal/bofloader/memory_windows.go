//go:build windows && (386 || amd64 || arm64)

package bofloader

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"unsafe"

	"github.com/sliverarmory/reflektor/internal/pebwalk"
	"golang.org/x/sys/windows"
)

// flushInstructionCache is resolved at first use from the already-resident
// kernel32.dll via the PEB walk and hash-based export lookup, so the BOF
// loader never touches Go's lazy DLL machinery or GetProcAddress.
var (
	flushInstructionCacheOnce sync.Once
	flushInstructionCache    uintptr
	flushInstructionCacheErr error
)

type memoryRegion struct {
	address uintptr
	data    []byte
}

func allocateMemory(size int) (*memoryRegion, error) {
	if size <= 0 || size > maxImageSize {
		return nil, fmt.Errorf("invalid allocation size %d", size)
	}
	address, err := windows.VirtualAlloc(0, uintptr(size), windows.MEM_COMMIT|windows.MEM_RESERVE, windows.PAGE_READWRITE)
	if err != nil {
		return nil, err
	}
	if address == 0 {
		return nil, errors.New("VirtualAlloc returned a nil address")
	}
	return &memoryRegion{address: address, data: unsafe.Slice((*byte)(unsafe.Pointer(address)), size)}, nil
}

func (region *memoryRegion) base() uintptr {
	if region == nil {
		return 0
	}
	return region.address
}

func (region *memoryRegion) protect(offset, length int, requested protection) error {
	if err := region.validateRange(offset, length); err != nil || length == 0 {
		return err
	}
	if requested&protWrite != 0 && requested&protExec != 0 {
		return errors.New("writable and executable memory protection is forbidden")
	}
	var nativeProtection uint32
	switch requested {
	case 0:
		nativeProtection = windows.PAGE_NOACCESS
	case protRead:
		nativeProtection = windows.PAGE_READONLY
	case protWrite, protRead | protWrite:
		nativeProtection = windows.PAGE_READWRITE
	case protExec:
		nativeProtection = windows.PAGE_EXECUTE
	case protRead | protExec:
		nativeProtection = windows.PAGE_EXECUTE_READ
	default:
		return fmt.Errorf("unsupported memory protection %#x", requested)
	}
	var previous uint32
	return windows.VirtualProtect(region.address+uintptr(offset), uintptr(length), nativeProtection, &previous)
}

func (region *memoryRegion) flushInstructionCache(offset, length int) error {
	if err := region.validateRange(offset, length); err != nil || length == 0 {
		return err
	}
	flushInstructionCacheOnce.Do(func() {
		base, resident := pebwalk.PEBModuleBase("kernel32.dll")
		if !resident {
			handle, err := windows.LoadLibraryEx("kernel32.dll", 0, windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
			if err != nil {
				flushInstructionCacheErr = err
				return
			}
			base = uintptr(handle)
			defer windows.FreeLibrary(handle)
		}
		address, err := pebwalk.ResolveExportByName(base, "FlushInstructionCache", make(map[string]struct{}))
		if err != nil {
			flushInstructionCacheErr = err
			return
		}
		flushInstructionCache = address
	})
	if flushInstructionCacheErr != nil {
		return flushInstructionCacheErr
	}
	// NtCurrentProcess pseudo-handle (-1) needs no handle lookup call.
	result, _, callErr := syscall.Syscall(flushInstructionCache, 3, ^uintptr(0), region.address+uintptr(offset), uintptr(length))
	if result == 0 {
		return callErr
	}
	return nil
}

func (region *memoryRegion) close() error {
	if region == nil || region.address == 0 {
		return nil
	}
	address := region.address
	if err := windows.VirtualFree(address, 0, windows.MEM_RELEASE); err != nil {
		return err
	}
	region.address = 0
	region.data = nil
	return nil
}

func (region *memoryRegion) validateRange(offset, length int) error {
	if region == nil || region.address == 0 || len(region.data) == 0 {
		return errors.New("memory region is closed")
	}
	if offset < 0 || length < 0 || offset > len(region.data) || length > len(region.data)-offset {
		return fmt.Errorf("memory range offset=%d length=%d exceeds %d-byte region", offset, length, len(region.data))
	}
	if length != 0 {
		pageSize := memoryPageSize()
		if offset%pageSize != 0 || length%pageSize != 0 {
			return fmt.Errorf("memory range offset=%d length=%d is not page aligned to %d", offset, length, pageSize)
		}
	}
	return nil
}

func memoryPageSize() int {
	return os.Getpagesize()
}
