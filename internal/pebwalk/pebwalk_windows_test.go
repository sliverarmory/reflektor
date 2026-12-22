//go:build windows

package pebwalk

import (
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestPEBModuleBaseFindsResidentModule(t *testing.T) {
	base, ok := PEBModuleBase("KERNEL32.dll")
	if !ok || base == 0 {
		t.Fatalf("kernel32.dll not found via PEB walk (ok=%v base=%#x)", ok, base)
	}
	// The PEB-reported DllBase must match the module handle for a resident module.
	var handle windows.Handle
	if err := windows.GetModuleHandleEx(0, windows.StringToUTF16Ptr("kernel32.dll"), &handle); err != nil {
		t.Fatalf("GetModuleHandleEx(kernel32.dll): %v", err)
	}
	if base != uintptr(handle) {
		t.Fatalf("PEB base %#x != GetModuleHandle %#x", base, handle)
	}
	if _, ok := PEBModuleBase("reflektor-definitely-not-a-module.dll"); ok {
		t.Fatal("PEB walk found a nonexistent module")
	}
}

func TestResolveExportByNameMatchesGetProcAddress(t *testing.T) {
	base, ok := PEBModuleBase("kernel32.dll")
	if !ok {
		t.Fatal("kernel32.dll not resident")
	}
	for _, name := range []string{"VirtualAlloc", "VirtualProtect", "LoadLibraryExW", "GetModuleHandleW"} {
		want, err := windows.GetProcAddress(windows.Handle(base), name)
		if err != nil {
			t.Fatalf("GetProcAddress(kernel32, %s): %v", name, err)
		}
		got, err := ResolveExportByName(base, name, make(map[string]struct{}))
		if err != nil {
			t.Fatalf("ResolveExportByName(kernel32, %s): %v", name, err)
		}
		if got != want {
			t.Fatalf("hash-resolved %s = %#x, GetProcAddress = %#x", name, got, want)
		}
	}
}

func TestResolveExportFollowsForwarder(t *testing.T) {
	// kernelbase.dll forwards many exports to other modules; pick one that is
	// forwarded on modern Windows and verify the hash resolver follows it.
	base, ok := PEBModuleBase("kernelbase.dll")
	if !ok {
		t.Skip("kernelbase.dll not resident")
	}
	want, err := windows.GetProcAddress(windows.Handle(base), "LoadLibraryExW")
	if err != nil {
		t.Skip("LoadLibraryExW not an export of kernelbase.dll here")
	}
	got, err := ResolveExportByName(base, "LoadLibraryExW", make(map[string]struct{}))
	if err != nil {
		t.Fatalf("ResolveExportByName(kernelbase, LoadLibraryExW): %v", err)
	}
	if got != want {
		t.Fatalf("forwarded resolution %#x != GetProcAddress %#x", got, want)
	}
}

func TestResolveExportByOrdinal(t *testing.T) {
	base, ok := PEBModuleBase("ntdll.dll")
	if !ok {
		t.Fatal("ntdll.dll not resident")
	}
	// ntdll exports by-name; verify ordinal path resolves to something in range.
	exports, err := exportDirectory(base)
	if err != nil {
		t.Fatalf("exportDirectory(ntdll): %v", err)
	}
	if exports.NumberOfNames == 0 {
		t.Fatal("ntdll has no named exports")
	}
	nameRva := *(*uint32)(addrToPtr(base + uintptr(exports.AddressOfNames)))
	name := windows.BytePtrToString((*byte)(addrToPtr(base + uintptr(nameRva))))
	byName, err := ResolveExportByName(base, name, make(map[string]struct{}))
	if err != nil {
		t.Fatalf("ResolveExportByName(ntdll, %s): %v", name, err)
	}
	ordinalLookup := exports.Base
	_ = ordinalLookup
	ordinals := (*uint16)(addrToPtr(base + uintptr(exports.AddressOfNameOrdinals)))
	idx := *(*uint16)(addrToPtr(uintptr(unsafe.Pointer(ordinals))))
	byOrdinal, err := ResolveExportByOrdinal(base, uint16(exports.Base)+idx, make(map[string]struct{}))
	if err != nil {
		t.Fatalf("ResolveExportByOrdinal(ntdll, %s): %v", name, err)
	}
	if byName != byOrdinal {
		t.Fatalf("name %#x and ordinal %#x resolution differ for %s", byName, byOrdinal, name)
	}
}
