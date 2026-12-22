//go:build linux && !android

// Package imagemap allocates writable image storage for native loaders.
package imagemap

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Allocate returns zero-filled, writable, non-executable System V shared
// memory. Linux records the segment's backing object in /proc/self/maps,
// including after callers make code pages executable with unix.Mprotect.
// Allocation uses no memfd, filesystem paths, or file writes.
func Allocate(size int) ([]byte, error) {
	if size <= 0 {
		return nil, fmt.Errorf("invalid image allocation size %d", size)
	}
	id, err := unix.SysvShmGet(unix.IPC_PRIVATE, size, unix.IPC_CREAT|0o600)
	if err != nil {
		return nil, fmt.Errorf("create image shared memory: %w", err)
	}

	mapping, attachErr := unix.SysvShmAttach(id, 0, 0)
	// Request removal even when attach fails. After a successful attach the
	// kernel retains the segment until its last attachment is detached, so
	// ordinary close and process exit both release the backing object.
	_, removeErr := unix.SysvShmCtl(id, unix.IPC_RMID, nil)
	if removeErr != nil {
		removeErr = fmt.Errorf("mark image shared memory %d for removal: %w", id, removeErr)
	}
	if attachErr != nil {
		return nil, errors.Join(fmt.Errorf("attach image shared memory %d: %w", id, attachErr), removeErr)
	}
	if removeErr != nil {
		return nil, errors.Join(removeErr, unix.SysvShmDetach(mapping))
	}
	return mapping, nil
}

// Free detaches an entire allocation, including VMAs split by Mprotect.
// The slice must be the original slice returned by Allocate.
func Free(mapping []byte) error {
	if len(mapping) == 0 {
		return nil
	}
	// Linux closes the System V attachment as its VMAs are unmapped. Use
	// munmap for the complete range so instruction translators also invalidate
	// cached code before a later image can reuse these virtual addresses.
	// shmdt alone leaves stale translations under Docker's Rosetta runtime.
	return unix.MunmapPtr(unsafe.Pointer(unsafe.SliceData(mapping)), uintptr(len(mapping)))
}
