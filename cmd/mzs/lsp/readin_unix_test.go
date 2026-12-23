//go:build unix && !aix && !solaris

// syscall.Mkfifo is missing on AIX and Solaris (illumos builds as solaris too).

package lsp

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A FIFO under an include root is refused without opening it: opening one for reading
// blocks until a writer comes, and the server answers requests one at a time.
func TestReadInRefusesAFIFO(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe.mzs"), 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := readIn(dir, "pipe.mzs")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("readIn read a FIFO")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("readIn blocked on a FIFO")
	}
}
