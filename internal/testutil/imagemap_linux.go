//go:build linux && !android

// Package testutil contains helpers shared by Linux loader regression tests.
package testutil

import (
	"errors"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

type imageMapping struct {
	start, end uintptr
	perms      string
	device     string
	inode      int
	name       string
}

// AssertImageMapping checks every VMA covering data for shared System V backing
// and the requested permissions. Linux reports the shmid in the inode field;
// unlike a regular file's inode, that value may legitimately be zero.
func AssertImageMapping(t *testing.T, data []byte, permissions string) int {
	t.Helper()
	if len(data) == 0 {
		t.Fatal("cannot inspect an empty image mapping")
	}
	start := uintptr(unsafe.Pointer(unsafe.SliceData(data)))
	end := start + uintptr(len(data))
	cursor, id := start, -1
	for _, mapping := range readImageMappings(t) {
		if mapping.end <= start || mapping.start >= end {
			continue
		}
		if mapping.start > cursor {
			t.Fatalf("unmapped gap at %#x in image", cursor)
		}
		if mapping.name != "/SYSV00000000 (deleted)" || mapping.device == "00:00" {
			t.Fatalf("image at %#x has backing %q device %s", mapping.start, mapping.name, mapping.device)
		}
		if mapping.perms != permissions {
			t.Fatalf("image permissions = %s, want %s", mapping.perms, permissions)
		}
		if id == -1 {
			id = mapping.inode
		} else if mapping.inode != id {
			t.Fatalf("image spans different segments: %d and %d", id, mapping.inode)
		}
		cursor = mapping.end
	}
	if cursor < end || id == -1 {
		t.Fatalf("image range %#x..%#x is not fully mapped", start, end)
	}
	var info unix.SysvShmDesc
	if _, err := unix.SysvShmCtl(id, unix.IPC_STAT, &info); err != nil {
		t.Fatalf("stat backing segment %d: %v", id, err)
	}
	// Linux SHM_DEST: destruction was requested with IPC_RMID, so the
	// kernel will destroy the segment as soon as its last attachment closes.
	const shmDest = 0o1000
	if info.Perm.Mode&shmDest == 0 || info.Perm.Mode&0o777 != 0o600 {
		t.Fatalf("segment %d mode = %#o, want owner-only access and SHM_DEST", id, info.Perm.Mode)
	}
	if int(info.Cpid) != os.Getpid() || info.Nattch == 0 || uint64(info.Segsz) < uint64(len(data)) {
		t.Fatalf("unexpected backing segment metadata: %+v", info)
	}
	return id
}

// AssertImageUnmapped verifies both VMA removal and kernel segment destruction.
func AssertImageUnmapped(t *testing.T, id int) {
	t.Helper()
	for _, mapping := range readImageMappings(t) {
		if mapping.inode == id && strings.HasPrefix(mapping.name, "/SYSV") {
			t.Fatalf("image segment %d remains mapped at %#x after close", id, mapping.start)
		}
	}
	var info unix.SysvShmDesc
	if _, err := unix.SysvShmCtl(id, unix.IPC_STAT, &info); !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EIDRM) {
		t.Fatalf("stat released segment %d: got %v, want EINVAL or EIDRM", id, err)
	}
	for _, owned := range OwnedImageSegments(t) {
		if owned == id {
			t.Fatalf("released segment %d remains in /proc/sysvipc/shm", id)
		}
	}
}

// OwnedImageSegments returns this process's current System V segment IDs.
func OwnedImageSegments(t *testing.T) []int {
	t.Helper()
	raw, err := os.ReadFile("/proc/sysvipc/shm")
	if err != nil {
		t.Fatal(err)
	}
	var ids []int
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 7 || fields[0] == "key" {
			continue
		}
		creator, err := strconv.Atoi(fields[4])
		if err != nil {
			t.Fatalf("invalid creator PID in shared-memory record %q", line)
		}
		if creator != os.Getpid() {
			continue
		}
		id, err := strconv.Atoi(fields[1])
		if err != nil {
			t.Fatalf("invalid segment ID in shared-memory record %q", line)
		}
		ids = append(ids, id)
	}
	sort.Ints(ids)
	return ids
}

func readImageMappings(t *testing.T) []imageMapping {
	t.Helper()
	raw, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		t.Fatal(err)
	}
	var mappings []imageMapping
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		bounds := strings.SplitN(fields[0], "-", 2)
		if len(bounds) != 2 {
			t.Fatalf("invalid mapping header %q", line)
		}
		start, startErr := strconv.ParseUint(bounds[0], 16, 64)
		end, endErr := strconv.ParseUint(bounds[1], 16, 64)
		inode, inodeErr := strconv.ParseUint(fields[4], 10, 64)
		if startErr != nil || endErr != nil || inodeErr != nil {
			t.Fatalf("invalid mapping header %q", line)
		}
		mappings = append(mappings, imageMapping{
			start: uintptr(start), end: uintptr(end), perms: fields[1],
			device: fields[3], inode: int(inode), name: strings.Join(fields[5:], " "),
		})
	}
	return mappings
}
