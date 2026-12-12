package main

import (
	"errors"
	"io"
	"os"
	"time"
)

// readerGraceAfterExit is how long weir keeps reading a command's output after
// the command has exited. Whatever is still holding the pipe after that is a
// background process, not the command.
const readerGraceAfterExit = 2 * time.Second

// eofOnClose reports end of input, not an error, when the pipe is closed under
// a reader. That is how weir lets go of a pipe a background process still holds.
type eofOnClose struct{ f *os.File }

func (r *eofOnClose) Read(p []byte) (int, error) {
	n, err := r.f.Read(p)
	if errors.Is(err, os.ErrClosed) {
		return n, io.EOF
	}
	return n, err
}
