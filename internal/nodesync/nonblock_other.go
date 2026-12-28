//go:build !unix

package nodesync

// openNonblock is zero where opening a FIFO can't block a reader or writer
// the way it does on Unix.
const openNonblock = 0
