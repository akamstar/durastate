package proc

import (
	"io"
	"os"
	"sync"
)

// outputs owns the stdout and stderr pipes of a process tree. The daemon
// closes its write ends once the child started, so reading ends when the
// last descendant closes them, whatever the main process does (ADR 0006).
type outputs struct {
	outR, outW *os.File
	errR, errW *os.File
	stdout     io.Writer
	stderr     io.Writer
	wg         sync.WaitGroup
}

func newOutputs(stdout, stderr io.Writer) (*outputs, error) {
	o := &outputs{stdout: stdout, stderr: stderr}
	var err error
	if o.outR, o.outW, err = os.Pipe(); err != nil {
		return nil, err
	}
	if o.errR, o.errW, err = os.Pipe(); err != nil {
		closeAll(o.outR, o.outW)
		return nil, err
	}
	return o, nil
}

// started closes the write ends and starts copying. Call it once the child
// holds its own copies of the handles.
func (o *outputs) started() {
	closeAll(o.outW, o.errW)
	o.wg.Add(2)
	go func() { defer o.wg.Done(); drain(o.outR, o.stdout) }()
	go func() { defer o.wg.Done(); drain(o.errR, o.stderr) }()
}

// abort releases everything when the child could not be started.
func (o *outputs) abort() { closeAll(o.outR, o.outW, o.errR, o.errW) }

// wait returns once both streams are fully copied.
func (o *outputs) wait() { o.wg.Wait() }

// drain copies r to w until r ends, then closes r, and w if it is an
// io.Closer. Write errors are ignored and reading goes on: the child must
// never block on its output.
func drain(r io.ReadCloser, w io.Writer) {
	defer func() { _ = r.Close() }()
	if w == nil {
		w = io.Discard
	}
	if c, ok := w.(io.Closer); ok {
		defer func() { _ = c.Close() }()
	}
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

func closeAll(files ...*os.File) {
	for _, f := range files {
		_ = f.Close()
	}
}
