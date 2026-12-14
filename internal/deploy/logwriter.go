package deploy

import (
	"bytes"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/getgroupmy/get.host/internal/store"
)

// logSink receives finished pieces of a deployment log.
type logSink interface {
	AppendDeploymentLog(id int64, text string)
}

// logWriter collects deployment output, masks secrets and stores the log in chunks of whole lines,
// so readers can follow it with a cursor.
type logWriter struct {
	sink logSink
	id   int64

	mu      sync.Mutex
	partial []byte          // output after the last newline
	ready   strings.Builder // complete, masked lines waiting to be stored
	secrets []string
	total   int
	capped  bool
	closed  bool

	flushMu sync.Mutex // one flush at a time, so chunks are stored in order
	done    chan struct{}
	once    sync.Once
}

const (
	maxLogBytes   = 4 << 20 // command output kept per deployment
	maxLineBytes  = 16 << 10
	minSecretLen  = 6 // shorter values would mask ordinary words
	maxCmdDisplay = 600
	redacted      = "********"
)

// credentials in URLs (https://user:token@host/…) are masked even when they were not registered
var urlCredentials = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@'"]*):[^/\s@'"]+@`)

func newLogWriter(sink logSink, id int64) *logWriter {
	w := &logWriter{sink: sink, id: id, done: make(chan struct{})}
	go func() {
		t := time.NewTicker(500 * time.Millisecond)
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

var _ logSink = (*store.Store)(nil)

// Redact masks a secret value in everything logged from now on. Multi-line secrets
// (private keys, certificates) are masked line by line.
func (w *logWriter) Redact(secret string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	add := func(part string) {
		for _, s := range w.secrets {
			if s == part {
				return
			}
		}
		w.secrets = append(w.secrets, part)
	}
	for _, part := range strings.Split(secret, "\n") {
		part = strings.TrimSpace(part)
		if len(part) < minSecretLen {
			continue
		}
		add(part)
		// A command line spells a value with a single quote differently (executor.Quote), and
		// command lines are logged.
		if quoted := strings.ReplaceAll(part, "'", `'\''`); quoted != part {
			add(quoted)
		}
	}
	// longest first: a secret that contains another one must be masked as a whole
	sort.SliceStable(w.secrets, func(i, j int) bool { return len(w.secrets[i]) > len(w.secrets[j]) })
}

// cutPoint returns where an overlong line without a line break is cut: at about maxLineBytes, at a
// character boundary, and not inside a secret — neither half would be recognised. The caller makes
// sure that a secret beginning before that point is in the buffer as a whole. Call with w.mu held.
func (w *logWriter) cutPoint() int {
	cut := maxLineBytes
	for cut > maxLineBytes-utf8.UTFMax && !utf8.RuneStart(w.partial[cut]) {
		cut--
	}
	for round := 0; round < 8; round++ {
		moved := false
		for _, s := range w.secrets {
			// every occurrence that fits into this window begins before the cut and ends after it
			from, to := max(0, cut-len(s)+1), min(len(w.partial), cut+len(s)-1)
			if from >= to {
				continue
			}
			if i := bytes.Index(w.partial[from:to], []byte(s)); i >= 0 {
				if from+i > 0 {
					cut = from + i
				} else {
					cut = len(s) // a secret longer than a line: cut behind it
				}
				moved = true
			}
		}
		if !moved {
			break
		}
	}
	return cut
}

// mask must be called with w.mu held.
func (w *logWriter) mask(line string) string {
	for _, s := range w.secrets {
		if strings.Contains(line, s) {
			line = strings.ReplaceAll(line, s, redacted)
		}
	}
	if strings.Contains(line, "://") {
		line = urlCredentials.ReplaceAllString(line, "${1}:"+redacted+"@")
	}
	return line
}

// Write accepts raw command output.
func (w *logWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return len(p), nil
	}
	w.partial = append(w.partial, p...)
	for {
		i := bytes.IndexByte(w.partial, '\n')
		if i < 0 {
			break
		}
		w.addLine(string(w.partial[:i]), false)
		w.partial = w.partial[i+1:]
	}
	// A very long line without a newline (progress output) is stored in pieces — once enough of it
	// is here to tell whether a secret lies where it would be cut.
	longest := 0
	if len(w.secrets) > 0 {
		longest = len(w.secrets[0])
	}
	for len(w.partial) > maxLineBytes+longest {
		cut := w.cutPoint()
		w.addLine(string(w.partial[:cut]), false)
		w.partial = w.partial[cut:]
	}
	if len(w.partial) == 0 {
		w.partial = nil // release the backing array
	}
	return len(p), nil
}

// addLine normalises, masks and queues one line. Status lines (always=true) are never dropped by the size cap.
func (w *logWriter) addLine(line string, always bool) {
	line = strings.TrimRight(line, "\r")
	if i := strings.LastIndexByte(line, '\r'); i >= 0 {
		line = line[i+1:] // a progress bar redrawn in place: keep its final state
	}
	if !utf8.ValidString(line) {
		line = strings.ToValidUTF8(line, "�")
	}
	line = w.mask(line)
	if !always {
		if w.capped {
			return
		}
		if w.total+len(line)+1 > maxLogBytes {
			w.capped = true
			w.ready.WriteString("[gethost] output truncated: this deployment logged more than 4 MB\n")
			return
		}
		w.total += len(line) + 1
	}
	w.ready.WriteString(line)
	w.ready.WriteByte('\n')
}

func (w *logWriter) status(text string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	if len(w.partial) > 0 { // finish the line a command left open
		w.addLine(string(w.partial), false)
		w.partial = nil
	}
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		w.addLine(line, true)
	}
}

// Logf adds a timestamped status line (server-local time).
func (w *logWriter) Logf(format string, args ...any) {
	w.status("[" + time.Now().Format("15:04:05") + "] " + fmt.Sprintf(format, args...))
}

// Cmd logs a command line before it runs. Secrets are masked before the line is shortened,
// so a secret can never be cut in half and slip through.
func (w *logWriter) Cmd(c string) {
	w.mu.Lock()
	c = w.mask(strings.ReplaceAll(c, "\n", " "))
	w.mu.Unlock()
	if len(c) > maxCmdDisplay {
		cut := maxCmdDisplay
		for cut > 0 && !utf8.RuneStart(c[cut]) {
			cut--
		}
		c = c[:cut] + " …"
	}
	w.status("$ " + c)
}

func (w *logWriter) flush() {
	w.flushMu.Lock()
	defer w.flushMu.Unlock()
	w.mu.Lock()
	text := w.ready.String()
	w.ready.Reset()
	w.mu.Unlock()
	if text != "" {
		w.sink.AppendDeploymentLog(w.id, text)
	}
}

// Close stores what is left. Later writes are ignored.
func (w *logWriter) Close() {
	w.once.Do(func() {
		close(w.done)
		w.mu.Lock()
		if len(w.partial) > 0 {
			w.addLine(string(w.partial), false)
			w.partial = nil
		}
		w.closed = true
		w.mu.Unlock()
	})
	w.flush()
}
