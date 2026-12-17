//go:build darwin && !ios && (amd64 || arm64)

package memmod

import (
	"bytes"
	"debug/macho"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Keep these fixture symbols independent of the resolver's allowlist. Both
// signatures must remain testable even when the host dyld only provides one.
var darwinJITFixtures = []struct {
	name      string
	symbol    string
	hasLayout bool
}{
	{
		name:      "MachOFileWithLayout",
		symbol:    "__ZN5dyld416JustInTimeLoader4makeERNS_12RuntimeStateEPKN5dyld39MachOFileEPKcRKNS_6FileIDEybbbtPKN6mach_o6LayoutE",
		hasLayout: true,
	},
	{
		name:   "UnsafeHeader",
		symbol: "__ZN5dyld416JustInTimeLoader4makeERNS_12RuntimeStateEPKN6mach_o12UnsafeHeaderEPKcRKNS_6FileIDEybbbt",
	},
}

func TestDarwinJITMakeKnownSignatures(t *testing.T) {
	if got := unsafe.Sizeof(fileID{}); got != 32 {
		t.Fatalf("FileID scratch size = %d, want 32 bytes for both dyld layouts", got)
	}
	for _, fixture := range darwinJITFixtures {
		t.Run(fixture.name, func(t *testing.T) {
			path := buildDarwinJITProbe(t, fixture.hasLayout, fixture.symbol)
			for _, diskFallback := range []bool{false, true} {
				t.Run(fmt.Sprintf("diskFallback=%t", diskFallback), func(t *testing.T) {
					base, slide, values := mapDarwinJITProbe(t, path, diskFallback)
					diskPath := ""
					if diskFallback {
						diskPath = path
					}
					resolved := resolveDyldJITMake(base, slide, diskPath)
					wantAddress := uintptr(values[fixture.symbol] + slide)
					if resolved.address != wantAddress || resolved.hasLayout != fixture.hasLayout {
						t.Fatalf("resolved = %#v, want address %#x and hasLayout=%t", resolved, wantAddress, fixture.hasLayout)
					}
					// The native probes use dyld's C parameter widths, including the
					// bools, stack-passed uint16_t, and optional Layout pointer.
					id, err := unix.Mmap(-1, 0, int(unsafe.Sizeof(fileID{})), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
					if err != nil {
						t.Fatalf("allocate native FileID scratch: %v", err)
					}
					t.Cleanup(func() {
						if err := unix.Munmap(id); err != nil {
							t.Errorf("unmap native FileID scratch: %v", err)
						}
					})
					got := resolved.call(0x11, 0x22, 0x33, uintptr(unsafe.Pointer(&id[0])))
					if got != 0x3ff {
						t.Fatalf("JIT make argument bitmap = %#x, want %#x", got, 0x3ff)
					}
				})
			}
		})
	}
}

func TestDarwinJITMakeRejectsUnknownSignatures(t *testing.T) {
	// Similar names must not result in a call through an unverified private ABI.
	legacy := darwinJITFixtures[0].symbol
	current := darwinJITFixtures[1].symbol
	path := buildDarwinJITProbe(t, false, legacy+"b", current+"b", current+".cold.1")
	base, slide, _ := mapDarwinJITProbe(t, path, false)
	resolved := resolveDyldJITMake(base, slide, path)
	if resolved.address != 0 {
		t.Fatalf("resolved unsupported JIT make signature to %#x", resolved.address)
	}
}

func TestDarwinJITMakePrefersMappedImage(t *testing.T) {
	// The mapped dyld's signature must win over a different known signature on
	// disk, irrespective of the order of entries in the resolver's allowlist.
	paths := make([]string, len(darwinJITFixtures))
	for i, fixture := range darwinJITFixtures {
		paths[i] = buildDarwinJITProbe(t, fixture.hasLayout, fixture.symbol)
	}
	for i, fixture := range darwinJITFixtures {
		t.Run(fixture.name, func(t *testing.T) {
			base, slide, values := mapDarwinJITProbe(t, paths[i], false)
			resolved := resolveDyldJITMake(base, slide, paths[1-i])
			wantAddress := uintptr(values[fixture.symbol] + slide)
			if resolved.address != wantAddress || resolved.hasLayout != fixture.hasLayout {
				t.Fatalf("resolved = %#v, want mapped address %#x and hasLayout=%t", resolved, wantAddress, fixture.hasLayout)
			}
		})
	}
}

func TestDarwinJITDiagnosticsBoolReturn(t *testing.T) {
	// Diagnostics::hasError returns a C++ bool. Native code may leave unrelated
	// bits above the return value set, so testing the whole uintptr is incorrect.
	const source = `
#include <stdint.h>
#include <stdbool.h>

__attribute__((naked)) bool probe_false(uintptr_t argument) {
#if defined(__x86_64__)
    __asm__("movabsq $0x0102030405060700, %rax\n\tretq");
#else
    __asm__("movz x0, #0x0102, lsl #48\n\tmovk x0, #0x0304, lsl #32\n\tret");
#endif
}

__attribute__((naked)) bool probe_true(uintptr_t argument) {
#if defined(__x86_64__)
    __asm__("movabsq $0x0102030405060701, %rax\n\tretq");
#else
    __asm__("movz x0, #0x0102, lsl #48\n\tmovk x0, #0x0304, lsl #32\n\tmovk x0, #1\n\tret");
#endif
}
`
	path := buildDarwinJITProbeSource(t, source)
	_, slide, values := mapDarwinJITProbe(t, path, false)
	for _, test := range []struct {
		symbol string
		want   bool
	}{
		{symbol: "_probe_false", want: false},
		{symbol: "_probe_true", want: true},
	} {
		t.Run(test.symbol, func(t *testing.T) {
			value := values[test.symbol]
			if value == 0 {
				t.Fatalf("missing boolean return probe %s", test.symbol)
			}
			address := uintptr(value + slide)
			// Verify that this fixture actually triggers the former false-positive
			// condition rather than relying on an optimizer's register contents.
			raw := call1(address, 0)
			if raw>>32 == 0 || (uint8(raw) != 0) != test.want {
				t.Fatalf("invalid boolean return probe value %#x", raw)
			}
			if got := callBool1(address, 0); got != test.want {
				t.Fatalf("callBool1 = %t, want %t (raw return register %#x)", got, test.want, raw)
			}
		})
	}
}

func buildDarwinJITProbe(t *testing.T, hasLayout bool, symbols ...string) string {
	t.Helper()
	var source strings.Builder
	source.WriteString("#include <stdint.h>\n#include <stdbool.h>\n")
	parameters := "void *state, const void *image, const char *path, const uint64_t *fileID, uint64_t sliceOffset, bool willNeverUnload, bool leaveMapped, bool overridesCache, uint16_t cacheIndex"
	layoutCheck := "1"
	if hasLayout {
		parameters += ", const void *layout"
		layoutCheck = "layout == 0"
	}
	for i, symbol := range symbols {
		fmt.Fprintf(&source, `
uintptr_t probe%d(%s) __asm__(%q);
uintptr_t probe%d(%s) {
    uintptr_t matched = 0;
    if ((uintptr_t)state == 0x11) matched |= 1 << 0;
    if ((uintptr_t)image == 0x22) matched |= 1 << 1;
    if ((uintptr_t)path == 0x33) matched |= 1 << 2;
    if (fileID && fileID[0] == 0 && fileID[1] == 0 && fileID[2] == 0 && fileID[3] == 0) matched |= 1 << 3;
    if (sliceOffset == 0) matched |= 1 << 4;
    if (!willNeverUnload) matched |= 1 << 5;
    if (leaveMapped) matched |= 1 << 6;
    if (!overridesCache) matched |= 1 << 7;
    if (cacheIndex == 0) matched |= 1 << 8;
    if (%s) matched |= 1 << 9;
    return matched;
}
`, i, parameters, symbol, i, parameters, layoutCheck)
	}
	return buildDarwinJITProbeSource(t, source.String())
}

func buildDarwinJITProbeSource(t *testing.T, source string) string {
	t.Helper()
	directory := t.TempDir()
	sourcePath := filepath.Join(directory, "jit_probe.c")
	if err := os.WriteFile(sourcePath, []byte(source), 0o600); err != nil {
		t.Fatalf("write JIT ABI probe: %v", err)
	}
	path := filepath.Join(directory, "libjit_probe.dylib")
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x86_64"
	}
	command := exec.Command("clang", "-arch", arch, "-dynamiclib", "-O2", "-fno-stack-protector", "-o", path, sourcePath)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build JIT ABI probe: %v\n%s", err, output)
	}
	return path
}

func mapDarwinJITProbe(t *testing.T, path string, hideSymbols bool) (uintptr, uint64, map[string]uint64) {
	t.Helper()
	image, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read JIT ABI probe: %v", err)
	}
	file, err := macho.NewFile(bytes.NewReader(image))
	if err != nil {
		t.Fatalf("inspect JIT ABI probe: %v", err)
	}
	defer file.Close()
	if file.Symtab == nil || file.Segment("__TEXT") == nil {
		t.Fatal("JIT ABI probe is missing its symbol table or text segment")
	}
	values := make(map[string]uint64)
	for _, symbol := range file.Symtab.Syms {
		values[symbol.Name] = symbol.Value
	}
	if hideSymbols {
		// Leave the on-disk table intact, but make it unavailable in the mapped
		// copy so resolution must use the file fallback with the image's slide.
		for i := uint32(0); i < file.Symtab.Nsyms; i++ {
			offset := file.Symtab.Symoff + i*16 // nlist_64.n_strx
			binary.LittleEndian.PutUint32(image[offset:], 0)
		}
	}
	mapped, status := mapMachOImage(image)
	if status != 0 {
		t.Fatalf("map JIT ABI probe: %v", loaderStatusError(status))
	}
	t.Cleanup(func() {
		if err := unix.Munmap(mapped.mapping); err != nil {
			t.Errorf("unmap JIT ABI probe: %v", err)
		}
	})
	slide := uint64(mapped.loadAddress) - file.Segment("__TEXT").Addr
	return mapped.loadAddress, slide, values
}
