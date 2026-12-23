//go:build !unix

package lsp

// openNonblock is zero where opening a file cannot wait for a writer.
const openNonblock = 0
