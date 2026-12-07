// Package ledger records every burst server's lifetime, on disk, so spend
// survives controller restarts and the monthly budget can't be reset by
// restarting.
package ledger

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type Entry struct {
	ID      string    `json:"id"`
	IP      string    `json:"ip,omitempty"`
	Created time.Time `json:"created"`
	Deleted time.Time `json:"deleted,omitzero"`
}

type Ledger struct {
	mu      sync.Mutex
	path    string
	Entries map[string]*Entry `json:"entries"`
}

func Open(path string) (*Ledger, error) {
	l := &Ledger{path: path, Entries: map[string]*Entry{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, l); err != nil {
		return nil, err
	}
	return l, nil
}

// Created records a server. Re-recording a known ID keeps the earliest time.
func (l *Ledger) Created(id, ip string, at time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e, ok := l.Entries[id]; ok && !e.Created.IsZero() && e.Deleted.IsZero() {
		if ip != "" {
			e.IP = ip
		}
		return l.save()
	}
	l.Entries[id] = &Entry{ID: id, IP: ip, Created: at}
	return l.save()
}

func (l *Ledger) Deleted(id string, at time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e, ok := l.Entries[id]; ok && e.Deleted.IsZero() {
		e.Deleted = at
	}
	return l.save()
}

// Spent sums cost(created, end) for every server that existed in now's
// calendar month. A live server is costed up to now.
func (l *Ledger) Spent(now time.Time, cost func(created, end time.Time) float64) float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	var total float64
	for _, e := range l.Entries {
		end := e.Deleted
		if end.IsZero() {
			end = now
		}
		if end.Before(month) {
			continue
		}
		total += cost(e.Created, end)
	}
	return total
}

func (l *Ledger) save() error {
	if l.path == "" {
		return nil
	}
	b, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o755); err != nil {
		return err
	}
	tmp := l.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, l.path)
}
