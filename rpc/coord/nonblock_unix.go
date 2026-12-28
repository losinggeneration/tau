//go:build unix

package coord

import "syscall"

// openNonblock keeps opening a FIFO planted at a result file's path from
// blocking. Whatever opens with it checks what it opened before using it.
const openNonblock = syscall.O_NONBLOCK
