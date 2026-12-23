//go:build windows

package pebwalk

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unsafe"

	"golang.org/x/sys/windows"
)



type IMAGE_FILE_HEADER struct {
	Machine              uint16
	NumberOfSections     uint16
	TimeDateStamp        uint32
	PointerToSymbolTable uint32
	NumberOfSymbols      uint32
	SizeOfOptionalHeader uint16
	Characteristics      uint16
}

type IMAGE_DATA_DIRECTORY struct {
	VirtualAddress uint32
	Size           uint32
}

type IMAGE_OPTIONAL_HEADER struct {
	Magic                       uint16
	MajorLinkerVersion         uint8
	MinorLinkerVersion         uint8
	SizeOfCode                 uint32
	SizeOfInitializedData      uint32
	SizeOfUninitializedData    uint32
	AddressOfEntryPoint        uint32
	BaseOfCode                 uint32
	BaseOfData                 uint32 // PE32 only; overlaps ImageBase on PE32+ but is unused for exports.
	ImageBase                  uint64
	SectionAlignment           uint32
	FileAlignment              uint32
	MajorOperatingSystemVersion uint16
	MinorOperatingSystemVersion uint16
	MajorImageVersion          uint16
	MinorImageVersion          uint16
	MajorSubsystemVersion      uint16
	MinorSubsystemVersion      uint16
	Win32VersionValue          uint32
	SizeOfImage                uint32
	SizeOfHeaders              uint32
	CheckSum                   uint32
	Subsystem                  uint16
	DllCharacteristics         uint16
	SizeOfStackReserve         uint64
	SizeOfStackCommit          uint64
	SizeOfHeapReserve          uint64
	SizeOfHeapCommit           uint64
	LoaderFlags                uint32
	NumberOfRvaAndSizes        uint32
	DataDirectory              [16]IMAGE_DATA_DIRECTORY
}

type IMAGE_NT_HEADERS struct {
	Signature      uint32
	FileHeader     IMAGE_FILE_HEADER
	OptionalHeader IMAGE_OPTIONAL_HEADER
}

type IMAGE_DOS_HEADER struct {
	E_magic                     uint16
	E_cblp                      uint16
	E_cp                        uint16
	E_crlc                      uint16
	E_cparhdr                   uint16
	E_minalloc                  uint16
	E_maxalloc                  uint16
	E_ss                        uint16
	E_sp                        uint16
	E_csum                      uint16
	E_ip                        uint16
	E_cs                        uint16
	E_lfarlc                    uint16
	E_ovno                      uint16
	E_res                       [4]uint16
	E_oemid                     uint16
	E_oeminfo                   uint16
	E_res2                      [10]uint16
	E_lfanew                    int32
}

const (
	IMAGE_DOS_SIGNATURE    = 0x5A4D
	IMAGE_NT_SIGNATURE     = 0x00004550
	IMAGE_DIRECTORY_ENTRY_EXPORT = 0
)

type IMAGE_EXPORT_DIRECTORY struct {
	Characteristics       uint32
	TimeDateStamp         uint32
	MajorVersion          uint16
	MinorVersion          uint16
	Name                  uint32
	Base                  uint32
	NumberOfFunctions     uint32
	NumberOfNames         uint32
	AddressOfFunctions   uint32
	AddressOfNames        uint32
	AddressOfNameOrdinals uint32
}

// ExportNameHash is a small non-cryptographic hash (djb2 variant) used to
// compare export names without materializing them as Go strings in the
// resolver. Names are hashed in place from the mapped export table.
func ExportNameHash(name *byte) uint32 {
	var hash uint32 = 5381
	for p := name; *p != 0; p = (*byte)(unsafe.Pointer(uintptr(unsafe.Pointer(p)) + 1)) {
		hash = hash*33 ^ uint32(*p)
	}
	return hash
}

// HashGoString computes the same hash as ExportNameHash for a Go string.
func HashGoString(name string) uint32 {
	var hash uint32 = 5381
	for i := 0; i < len(name); i++ {
		hash = hash*33 ^ uint32(name[i])
	}
	return hash
}

// PEBModuleBase looks up an already-loaded module by base DLL name by walking
// the PEB loader module list. It returns the module's DllBase, which is
// usable as an HMODULE, without taking a reference and without touching the
// loader lock beyond reading the lists.
func PEBModuleBase(name string) (uintptr, bool) {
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

// ResolveExportByName resolves an exported function on a loaded module by
// comparing the hash of each export name against the hash of the wanted
// name, avoiding GetProcAddress entirely. Forwarded exports are followed
// through the PEB.
func ResolveExportByName(moduleBase uintptr, name string, chain map[string]struct{}) (uintptr, error) {
	exports, err := exportDirectory(moduleBase)
	if err != nil {
		return 0, err
	}
	if exports.NumberOfNames == 0 {
		return 0, fmt.Errorf("module exports no functions by name")
	}
	wanted := HashGoString(name)
	names := (*uint32)(addrToPtr(moduleBase + uintptr(exports.AddressOfNames)))
	for i := uint32(0); i < exports.NumberOfNames; i++ {
		nameRva := *(*uint32)(unsafe.Add(unsafe.Pointer(names), 4*int(i)))
		if ExportNameHash((*byte)(addrToPtr(moduleBase + uintptr(nameRva)))) != wanted {
			continue
		}
		ordinals := (*uint16)(addrToPtr(moduleBase + uintptr(exports.AddressOfNameOrdinals)))
		idx := *(*uint16)(unsafe.Add(unsafe.Pointer(ordinals), 2*int(i)))
		return resolveExportByIndex(moduleBase, exports, uint32(idx), name, chain)
	}
	return 0, fmt.Errorf("function %q not found in module", name)
}

// ResolveExportByOrdinal resolves an exported function by its ordinal.
func ResolveExportByOrdinal(moduleBase uintptr, ordinal uint16, chain map[string]struct{}) (uintptr, error) {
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
	rva := *(*uint32)(addrToPtr(moduleBase + uintptr(exports.AddressOfFunctions) + uintptr(4*idx)))
	if rva >= directoryRva && rva < directoryRva+directorySize {
		// Forwarded export: "MODULE.Function" or "MODULE.#Ordinal".
		forwarder := windows.BytePtrToString((*byte)(addrToPtr(moduleBase + uintptr(rva))))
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
		targetBase, ok := PEBModuleBase(moduleName)
		if !ok {
			return 0, fmt.Errorf("forwarded module %q not loaded", moduleName)
		}
		if byOrdinal {
			return ResolveExportByOrdinal(targetBase, ordinal, chain)
		}
		return ResolveExportByName(targetBase, targetName, chain)
	}
	return moduleBase + uintptr(rva), nil
}

func exportDirectoryRva(moduleBase uintptr) (uint32, uint32, error) {
	dosHeader := (*IMAGE_DOS_HEADER)(addrToPtr(moduleBase))
	if dosHeader.E_magic != IMAGE_DOS_SIGNATURE {
		return 0, 0, fmt.Errorf("module without DOS header")
	}
	ntHeaders := (*IMAGE_NT_HEADERS)(addrToPtr(moduleBase + uintptr(dosHeader.E_lfanew)))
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
	return (*IMAGE_EXPORT_DIRECTORY)(addrToPtr(moduleBase + uintptr(rva))), nil
}


func addrToPtr(addr uintptr) unsafe.Pointer { return unsafe.Pointer(addr) }

func parseExportForwarder(forwarder string) (moduleName string, targetName string, ordinal uint16, byOrdinal bool, err error) {
	separator := strings.LastIndexByte(forwarder, '.')
	if separator <= 0 || separator == len(forwarder)-1 {
		err = fmt.Errorf("malformed export forwarder %q", forwarder)
		return
	}
	moduleName = forwarder[:separator]
	if !strings.HasSuffix(strings.ToLower(moduleName), ".dll") {
		moduleName += ".dll"
	}
	targetName = forwarder[separator+1:]
	if !strings.HasPrefix(targetName, "#") {
		return
	}
	value, parseErr := strconv.ParseUint(strings.TrimPrefix(targetName, "#"), 10, 16)
	if parseErr != nil {
		err = fmt.Errorf("malformed ordinal export forwarder %q", forwarder)
		return
	}
	ordinal = uint16(value)
	byOrdinal = true
	return
}
