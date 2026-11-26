// Package audit records who did what to which host, to a JSON-lines file and
// an in-memory ring the UI reads.
package audit

import (
	"encoding/json"
	"log/slog"
	"os"
	"sync"
	"time"
)

// Entry is one audited action.
type Entry struct {
	Time   time.Time `json:"time"`
	Actor  string    `json:"actor"`
	Host   string    `json:"host,omitempty"`
	Action string    `json:"action"`
	Detail string    `json:"detail,omitempty"`
	Result string    `json:"result"`
}

// Log is safe for concurrent use.
type Log struct {
	mu   sync.Mutex
	f    *os.File
	ring []Entry
	next int
	full bool
}

const ringSize = 1000

// Open appends to path (created mode 0600). An empty path keeps memory only.
func Open(path string) (*Log, error) {
	l := &Log{ring: make([]Entry, ringSize)}
	if path == "" {
		return l, nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	l.f = f
	return l, nil
}

// Add records an entry. result is "ok", "denied" or an error message.
func (l *Log) Add(actor, host, action, detail, result string) {
	e := Entry{Time: time.Now().UTC(), Actor: actor, Host: host, Action: action, Detail: detail, Result: result}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ring[l.next] = e
	l.next = (l.next + 1) % ringSize
	if l.next == 0 {
		l.full = true
	}
	if l.f != nil {
		b, _ := json.Marshal(e)
		if _, err := l.f.Write(append(b, '\n')); err != nil {
			slog.Error("audit write failed", "err", err)
		}
	}
	slog.Info("audit", "actor", actor, "host", host, "action", action, "detail", detail, "result", result)
}

// Recent returns up to n entries, newest first.
func (l *Log) Recent(n int) []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	size := l.next
	if l.full {
		size = ringSize
	}
	if n <= 0 || n > size {
		n = size
	}
	out := make([]Entry, 0, n)
	for i := 1; i <= n; i++ {
		out = append(out, l.ring[(l.next-i+ringSize)%ringSize])
	}
	return out
}
