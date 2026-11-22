package fixture

import (
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// spammer writes numbered lines ("spam 000042 xxx...") at a given rate and
// records the longest time a single write blocked.
type spammer struct {
	quit  chan struct{}
	done  chan struct{}
	mu    sync.Mutex
	lines int
	block time.Duration
}

const spamTick = 10 * time.Millisecond

func startSpam(w io.Writer, rate int64, lineSize int) *spammer {
	s := &spammer{quit: make(chan struct{}), done: make(chan struct{})}
	perTick := int(rate * int64(spamTick) / int64(time.Second) / int64(lineSize))
	if perTick < 1 {
		perTick = 1
	}
	go s.run(w, perTick, lineSize)
	return s
}

func (s *spammer) run(w io.Writer, perTick, lineSize int) {
	defer close(s.done)
	tick := time.NewTicker(spamTick)
	defer tick.Stop()
	line := make([]byte, lineSize)
	for seq := 0; ; {
		for i := 0; i < perTick; i++ {
			fillLine(line, seq)
			start := time.Now()
			_, err := w.Write(line)
			d := time.Since(start)
			seq++
			s.mu.Lock()
			s.lines = seq
			s.block = max(s.block, d)
			s.mu.Unlock()
			if err != nil {
				return
			}
		}
		select {
		case <-s.quit:
			return
		case <-tick.C:
		}
	}
}

// fillLine writes "spam <seq> " padded with 'x' and ending with '\n'.
func fillLine(line []byte, seq int) {
	head := fmt.Sprintf("spam %06d ", seq)
	n := copy(line[:len(line)-1], head)
	for i := n; i < len(line)-1; i++ {
		line[i] = 'x'
	}
	line[len(line)-1] = '\n'
}

// stop ends the flood and returns the lines written and the longest write.
func (s *spammer) stop() (int, time.Duration) {
	close(s.quit)
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lines, s.block
}

var sizeRe = regexp.MustCompile(`^(\d+)(B|KB|MB|GB)?$`)

// parseSize reads "512", "64KB" or "20MB".
func parseSize(v string) (int64, error) {
	m := sizeRe.FindStringSubmatch(strings.ToUpper(strings.TrimSpace(v)))
	if m == nil {
		return 0, fmt.Errorf("invalid size %q", v)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, err
	}
	unit := map[string]int64{"": 1, "B": 1, "KB": 1 << 10, "MB": 1 << 20, "GB": 1 << 30}[m[2]]
	return n * unit, nil
}

// SpamSeq returns the sequence number of a -spam line, or -1.
func SpamSeq(line string) int {
	f := strings.Fields(line)
	for i := 0; i+1 < len(f); i++ {
		if f[i] == "spam" {
			if n, err := strconv.Atoi(f[i+1]); err == nil {
				return n
			}
		}
	}
	return -1
}
