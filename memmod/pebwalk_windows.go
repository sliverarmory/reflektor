//go:build windows

package memmod

import (
	"fmt"
	"strings"
	"unicode"
	"unsafe"

	"golang.org/x/sys/windows"
)

// exportNameHash is a small non-cryptographic hash (djb2 variant) used to
// compare export names without materializing them as Go strings in the
// resolver. Names are hashed in place from the mapped export table.
func exportNameHash(name *byte) uint32 {
	var hash uint32 = 5381
	for p := name; *p != 0; p = (*byte)(unsafe.Pointer(uintptr(unsafe.Pointer(p)) + 1)) {
		hash = hash*33 ^ uint32(*p)
	}
	return hash
}

// hashGoString computes the same hash as exportNameHash for a Go string.
func hashGoString(name string) uint32 {
	var hash uint32 = 5381
	for i := 0; i < len(name); i++ {
		hash = hash*33 ^ uint32(name[i])
	}
	return hash
}

// pebModuleBase looks up an already-loaded module by base DLL name by walking
// the PEB loader module list. It returns the module's DllBase, which is
// usable as an HMODULE, without taking a reference and without touching the
// loader lock beyond reading the lists.
func pebModuleBase(name string) (uintptr, bool) {
	peb := windows.RtlGetCurrentPeb()
	if peb == nil || peb.Ldr == nil {
		return 0, false
	}
	head := &peb.Ldr.InMemoryOrderModuleList
	for entry := head.Flink; entry != nil && entry != head; entry = entry.Flink {
		tableEntry := (*windows.LDR_DATA_TABLE_ENTRY)(unsafe.Pointer(uintptr(unsafe.Pointer(entry)) - unsafe.Offsetof(windows.LDR_DATA_TABLE_ENTRY{}.InMemoryOrderLinks)))
		if tableEntry.DllBase == 0 {
			continue
		}
		if ntUnicodeStringEndsWithFold(&tableEntry.FullDllName, `\`+name) || ntUnicodeStringEqualFold(&tableEntry.FullDllName, name) {
			return tableEntry.DllBase, true
		}
	}
	return 0, false
}

// ntUnicodeStringEndsWithFold reports whether the NTUnicodeString content
// ends with suffix, case-insensitively, without allocating.
func ntUnicodeStringEndsWithFold(s *windows.NTUnicodeString, suffix string) bool {
	if s == nil || s.Buffer == nil {
		return false
	}
	if int(s.Length) < len(suffix)*2 {
		return false
	}
	start := int(s.Length)/2 - len(suffix)
	for i := 0; i < len(suffix); i++ {
		c := *(*uint16)(unsafe.Pointer(uintptr(unsafe.Pointer(s.Buffer)) + uintptr(2*(start+i))))
		if uint16(unicode.ToLower(rune(c))) != uint16(unicode.ToLower(rune(suffix[i]))) {
			return false
		}
	}
	return true
}

// ntUnicodeStringEqualFold compares an NTUnicodeString against a Go string,
// case-insensitively, without allocating.
func ntUnicodeStringEqualFold(s *windows.NTUnicodeString, name string) bool {
	if s == nil || s.Buffer == nil {
		return false
	}
	if int(s.Length) != len(name)*2 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := *(*uint16)(unsafe.Pointer(uintptr(unsafe.Pointer(s.Buffer)) + uintptr(2*i)))
		if uint16(unicode.ToLower(rune(c))) != uint16(unicode.ToLower(rune(name[i]))) {
			return false
		}
	}
	return true
}

// resolveExportByName resolves an exported function on a loaded module by
// comparing the hash of each export name against the hash of the wanted
// name, avoiding GetProcAddress entirely. Forwarded exports are followed
// through the PEB.
func resolveExportByName(moduleBase uintptr, name string, chain map[string]struct{}) (uintptr, error) {
	exports, err := exportDirectory(moduleBase)
	if err != nil {
		return 0, err
	}
	if exports.NumberOfNames == 0 {
		return 0, fmt.Errorf("module exports no functions by name")
	}
	wanted := hashGoString(name)
	names := (*uint32)(a2p(moduleBase + uintptr(exports.AddressOfNames)))
	for i := uint32(0); i < exports.NumberOfNames; i++ {
		nameRva := *(*uint32)(a2p(uintptr(unsafe.Pointer(names)) + uintptr(4*i)))
		if exportNameHash((*byte)(a2p(moduleBase + uintptr(nameRva)))) != wanted {
			continue
		}
		ordinals := (*uint16)(a2p(moduleBase + uintptr(exports.AddressOfNameOrdinals)))
		idx := *(*uint16)(a2p(uintptr(unsafe.Pointer(ordinals)) + uintptr(2*i)))
		return resolveExportByIndex(moduleBase, exports, uint32(idx), name, chain)
	}
	return 0, fmt.Errorf("function %q not found in module", name)
}

// resolveExportByOrdinal resolves an exported function by its ordinal.
func resolveExportByOrdinal(moduleBase uintptr, ordinal uint16, chain map[string]struct{}) (uintptr, error) {
	exports, err := exportDirectory(moduleBase)
	if err != nil {
		return 0, err
	}
	if uint32(ordinal) < exports.Base {
		return 0, fmt.Errorf("ordinal number too low")
	}
	symbol := "#" + fmt.Sprint(uint64(ordinal))
	return resolveExportByIndex(moduleBase, exports, uint32(ordinal)-exports.Base, symbol, chain)
}

func resolveExportByIndex(moduleBase uintptr, exports *IMAGE_EXPORT_DIRECTORY, idx uint32, symbol string, chain map[string]struct{}) (uintptr, error) {
	if idx >= exports.NumberOfFunctions {
		return 0, fmt.Errorf("ordinal number too high")
	}
	directoryRva, directorySize, err := exportDirectoryRva(moduleBase)
	if err != nil {
		return 0, err
	}
	rva := *(*uint32)(a2p(moduleBase + uintptr(exports.AddressOfFunctions) + uintptr(4*idx)))
	if rva >= directoryRva && rva < directoryRva+directorySize {
		// Forwarded export: "MODULE.Function" or "MODULE.#Ordinal".
		forwarder := windows.BytePtrToString((*byte)(a2p(moduleBase + uintptr(rva))))
		moduleName, targetName, ordinal, byOrdinal, err := parseExportForwarder(forwarder)
		if err != nil {
			return 0, err
		}
		chainKey := strings.ToLower(moduleName) + "!" + symbol
		if _, ok := chain[chainKey]; ok {
			return 0, fmt.Errorf("export forwarder cycle at %s", chainKey)
		}
		chain[chainKey] = struct{}{}
		defer delete(chain, chainKey)
		targetBase, ok := pebModuleBase(moduleName)
		if !ok {
			return 0, fmt.Errorf("forwarded module %q not loaded", moduleName)
		}
		if byOrdinal {
			return resolveExportByOrdinal(targetBase, ordinal, chain)
		}
		return resolveExportByName(targetBase, targetName, chain)
	}
	return moduleBase + uintptr(rva), nil
}

func exportDirectoryRva(moduleBase uintptr) (uint32, uint32, error) {
	dosHeader := (*IMAGE_DOS_HEADER)(a2p(moduleBase))
	if dosHeader.E_magic != IMAGE_DOS_SIGNATURE {
		return 0, 0, fmt.Errorf("module without DOS header")
	}
	ntHeaders := (*IMAGE_NT_HEADERS)(a2p(moduleBase + uintptr(dosHeader.E_lfanew)))
	if ntHeaders.Signature != IMAGE_NT_SIGNATURE {
		return 0, 0, fmt.Errorf("module without NT header")
	}
	directory := ntHeaders.OptionalHeader.DataDirectory[IMAGE_DIRECTORY_ENTRY_EXPORT]
	if directory.VirtualAddress == 0 {
		return 0, 0, fmt.Errorf("module without export table")
	}
	return directory.VirtualAddress, directory.Size, nil
}

func exportDirectory(moduleBase uintptr) (*IMAGE_EXPORT_DIRECTORY, error) {
	rva, _, err := exportDirectoryRva(moduleBase)
	if err != nil {
		return nil, err
	}
	return (*IMAGE_EXPORT_DIRECTORY)(a2p(moduleBase + uintptr(rva))), nil
}

// PEBModuleBase returns the load address of an already-resident module found by
// walking the PEB loader list, without calling GetModuleHandle.
func PEBModuleBase(name string) (uintptr, bool) {
	return pebModuleBase(name)
}

// ResolveExportByName resolves an export of a mapped module using djb2 hash
// name comparison against its export table, without calling GetProcAddress.
// The chain tracks forwarded-export recursion.
func ResolveExportByName(moduleBase uintptr, name string, chain map[string]struct{}) (uintptr, error) {
	return resolveExportByName(moduleBase, name, chain)
}
