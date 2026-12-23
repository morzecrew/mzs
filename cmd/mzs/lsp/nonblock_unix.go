//go:build unix

package lsp

import "syscall"

// openNonblock opens without waiting: a FIFO opened for reading would otherwise block
// until a writer comes. It has no effect on a regular file.
const openNonblock = syscall.O_NONBLOCK
