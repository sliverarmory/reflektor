//go:build linux && !android && (386 || amd64 || (arm && arm.7) || arm64 || ppc64le || riscv64)

package memmod

import (
	"bytes"
	"debug/elf"
	"slices"
	"testing"

	"github.com/sliverarmory/reflektor/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestMapELFImageBacked(t *testing.T) {
	page := unix.Getpagesize()
	raw := bytes.Repeat([]byte{0xa5}, page+16)
	image := &elf.File{Progs: []*elf.Prog{
		{ProgHeader: elf.ProgHeader{Type: elf.PT_LOAD, Flags: elf.PF_R | elf.PF_X,
			Vaddr: uint64(page), Filesz: uint64(page), Memsz: uint64(page)}},
		{ProgHeader: elf.ProgHeader{Type: elf.PT_LOAD, Flags: elf.PF_R | elf.PF_W,
			Off: uint64(page), Vaddr: uint64(2 * page), Filesz: 16, Memsz: uint64(page)}},
	}}
	mapped, err := mapELFImage(raw, image)
	if err != nil {
		t.Fatal(err)
	}
	module := &Module{mapping: mapped.mapping, loadBias: mapped.loadBias}
	t.Cleanup(module.Free)
	if len(mapped.mapping) != 2*page || !bytes.Equal(mapped.mapping[:len(raw)], raw) {
		t.Fatal("mapped ELF segments do not match source bytes")
	}
	for index, value := range mapped.mapping[len(raw):] {
		if value != 0 {
			t.Fatalf("BSS byte %d = %#x, want zero", index, value)
		}
	}
	mapped.mapping[0] = 0x5a
	mapped.mapping[len(mapped.mapping)-1] = 0x5a
	id := testutil.AssertImageMapping(t, mapped.mapping, "rw-s")
	if err := applySegmentProtections(mapped); err != nil {
		t.Fatal(err)
	}
	testutil.AssertImageMapping(t, mapped.mapping[:page], "r-xs")
	testutil.AssertImageMapping(t, mapped.mapping[page:], "rw-s")
	if mapped.mapping[0] != 0x5a {
		t.Fatal("executable page lost relocation bytes during protection transition")
	}
	mapped.mapping[page] = 0x3c
	module.Free()
	testutil.AssertImageUnmapped(t, id)
	module.Free()
}

func TestMapELFImageFailureReleasesBacking(t *testing.T) {
	before := testutil.OwnedImageSegments(t)
	page := unix.Getpagesize()
	image := &elf.File{Progs: []*elf.Prog{{ProgHeader: elf.ProgHeader{
		Type: elf.PT_LOAD, Flags: elf.PF_R | elf.PF_X,
		Vaddr: uint64(page), Filesz: uint64(page), Memsz: uint64(page),
	}}}}
	if _, err := mapELFImage([]byte{1}, image); err == nil {
		t.Fatal("invalid segment source range was accepted")
	}
	if after := testutil.OwnedImageSegments(t); !slices.Equal(before, after) {
		t.Fatalf("failed mapping leaked segments: before=%v after=%v", before, after)
	}
}

func TestRecursiveFreeReleasesImageBacking(t *testing.T) {
	group := &linuxRecursiveGroup{}
	t.Cleanup(group.free)
	var ids []int
	for range 3 {
		page := unix.Getpagesize()
		image := &elf.File{Progs: []*elf.Prog{{ProgHeader: elf.ProgHeader{
			Type: elf.PT_LOAD, Flags: elf.PF_R | elf.PF_X, Memsz: uint64(page),
		}}}}
		mapped, err := mapELFImage(nil, image)
		if err != nil {
			t.Fatal(err)
		}
		node := &linuxRecursiveNode{mapped: mapped}
		group.nodes = append(group.nodes, node)
		group.initOrder = append(group.initOrder, node)
		if err := applySegmentProtections(mapped); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, testutil.AssertImageMapping(t, mapped.mapping, "r-xs"))
	}
	module := &Module{recursive: group, mapping: group.nodes[0].mapped.mapping}
	module.Free()
	for _, id := range ids {
		testutil.AssertImageUnmapped(t, id)
	}
	module.Free()
}
