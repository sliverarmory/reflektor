//go:build (darwin && !ios) || freebsd

package imagemap

import "golang.org/x/sys/unix"

// Allocate returns zero-filled, writable image storage on Darwin and FreeBSD.
func Allocate(size int) ([]byte, error) {
	return unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
}

// Free releases an entire allocation returned by Allocate.
func Free(mapping []byte) error {
	return unix.Munmap(mapping)
}
