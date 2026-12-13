package deploy

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/getgroupmy/get.host/internal/store"
)

// logWriter buffers deployment output and flushes it to the database periodically,
// masking secret values on the way.
type logWriter struct {
	s       *store.Store
	id      int64
	mu      sync.Mutex
	buf     strings.Builder
	secrets []string
	done    chan struct{}
	once    sync.Once
	total   int
}

const maxLogBytes = 4 << 20

func newLogWriter(s *store.Store, id int64) *logWriter {
	w := &logWriter{s: s, id: id, done: make(chan struct{})}
	go func() {
		t := time.NewTicker(700 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				w.flush()
			case <-w.done:
				return
			}
		}
	}()
	return w
}

func (w *logWriter) Redact(secret string) {
	w.mu.Lock()
	w.secrets = append(w.secrets, secret)
	w.mu.Unlock()
}

func (w *logWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.total < maxLogBytes {
		w.buf.Write(p)
		w.total += len(p)
		if w.total >= maxLogBytes {
			w.buf.WriteString("\n[gethost] log truncated (4 MB limit)\n")
		}
	}
	return len(p), nil
}

func (w *logWriter) Logf(format string, args ...any) {
	fmt.Fprintf(w, "[%s] %s\n", time.Now().UTC().Format("15:04:05"), fmt.Sprintf(format, args...))
}

// Cmd logs a command line before running it (secrets are redacted on flush).
func (w *logWriter) Cmd(c string) {
	if len(c) > 600 {
		c = c[:600] + " …"
	}
	fmt.Fprintf(w, "$ %s\n", c)
}

func (w *logWriter) flush() {
	w.mu.Lock()
	text := w.buf.String()
	w.buf.Reset()
	secrets := w.secrets
	w.mu.Unlock()
	if text == "" {
		return
	}
	for _, s := range secrets {
		text = strings.ReplaceAll(text, s, "********")
	}
	w.s.AppendDeploymentLog(w.id, text)
}

func (w *logWriter) Close() {
	w.once.Do(func() { close(w.done) })
	w.flush()
}
