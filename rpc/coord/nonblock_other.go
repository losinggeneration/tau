//go:build !unix

package coord

// openNonblock is zero where opening a FIFO can't block the way it does on
// Unix.
const openNonblock = 0
