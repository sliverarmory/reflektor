//go:build linux && !android

package imagemap

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sliverarmory/reflektor/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestAllocateRejectsInvalidSizes(t *testing.T) {
	for _, size := range []int{0, -1} {
		if mapping, err := Allocate(size); err == nil || mapping != nil {
			t.Fatalf("Allocate(%d) = %v, %v; want nil and an error", size, mapping, err)
		}
	}
}

func TestAllocateSegmentsAreIndependent(t *testing.T) {
	first, err := Allocate(unix.Getpagesize())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Free(first) })
	second, err := Allocate(unix.Getpagesize())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Free(second) })
	firstID := testutil.AssertImageMapping(t, first, "rw-s")
	secondID := testutil.AssertImageMapping(t, second, "rw-s")
	if firstID == secondID {
		t.Fatal("independent image allocations share the same segment")
	}
	first[0] = 0x5a
	if second[0] != 0 {
		t.Fatal("writing the first image changed the second image")
	}
}

func TestAllocateProcessExitRemovesBacking(t *testing.T) {
	const childEnv = "REFLEKTOR_TEST_SYSV_EXIT_CHILD"
	const marker = "SYSV-SEGMENT="
	if os.Getenv(childEnv) == "1" {
		mapping, err := Allocate(unix.Getpagesize())
		if err != nil {
			t.Fatal(err)
		}
		id := testutil.AssertImageMapping(t, mapping, "rw-s")
		fmt.Printf("%s%d\n", marker, id)
		// Deliberately omit Free: IPC_RMID must make normal process exit
		// release the final attachment and destroy the backing object.
		os.Exit(0)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestAllocateProcessExitRemovesBacking$")
	cmd.Env = append(os.Environ(), childEnv+"=1")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("allocation child: %v\n%s", err, output)
	}
	for _, line := range strings.Split(string(output), "\n") {
		if !strings.HasPrefix(line, marker) {
			continue
		}
		id, err := strconv.Atoi(strings.TrimPrefix(line, marker))
		if err != nil || id < 0 {
			t.Fatalf("invalid child segment ID: %q", line)
		}
		// An instruction translator can retain the exiting process's address
		// space briefly after Wait returns. Bound that final cleanup delay;
		// explicit Free is still required to release its segment immediately.
		deadline := time.Now().Add(5 * time.Second)
		for {
			var info unix.SysvShmDesc
			_, err := unix.SysvShmCtl(id, unix.IPC_STAT, &info)
			if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EIDRM) {
				break
			}
			if err != nil {
				t.Fatalf("stat child segment %d: %v", id, err)
			}
			if int(info.Cpid) != cmd.Process.Pid || info.Perm.Mode&0o1000 == 0 {
				t.Fatalf("unexpected pending child segment %d: %+v", id, info)
			}
			if time.Now().After(deadline) {
				t.Fatalf("child segment %d remains after process exit: cpid=%d nattch=%d mode=%#o", id, info.Cpid, info.Nattch, info.Perm.Mode)
			}
			time.Sleep(time.Millisecond)
		}
		testutil.AssertImageUnmapped(t, id)
		return
	}
	t.Fatalf("allocation child did not report its segment: %s", output)
}
