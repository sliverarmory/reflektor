//go:build linux && !android && (386 || amd64 || (arm && arm.7) || arm64 || ppc64le || riscv64)

package bofloader

import (
	"testing"

	"github.com/sliverarmory/reflektor/internal/testutil"
)

func TestAllocateMemoryBacked(t *testing.T) {
	page := memoryPageSize()
	region, err := allocateMemory(2 * page)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = region.close() })
	for index, value := range region.data {
		if value != 0 {
			t.Fatalf("new mapping byte %d = %#x, want zero", index, value)
		}
		region.data[index] = 0xa5
	}
	id := testutil.AssertImageMapping(t, region.data, "rw-s")
	if err := region.protect(0, page, protRead|protWrite|protExec); err == nil {
		t.Fatal("writable executable mapping was accepted")
	}
	if err := region.protect(0, page, protRead|protExec); err != nil {
		t.Fatal(err)
	}
	testutil.AssertImageMapping(t, region.data[:page], "r-xs")
	testutil.AssertImageMapping(t, region.data[page:], "rw-s")
	if region.data[0] != 0xa5 {
		t.Fatal("executable page lost its bytes during protection transition")
	}
	region.data[page] = 0x5a
	if err := region.close(); err != nil {
		t.Fatal(err)
	}
	testutil.AssertImageUnmapped(t, id)
	if region.base() != 0 {
		t.Fatal("closed region retains its base address")
	}
	if err := region.close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
}
