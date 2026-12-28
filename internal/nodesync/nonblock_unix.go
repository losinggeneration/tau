//go:build unix

package nodesync

import "syscall"

// openNonblock keeps an open of a FIFO planted in a mirror from blocking.
// Whatever opens with it checks what it opened before using it.
const openNonblock = syscall.O_NONBLOCK
