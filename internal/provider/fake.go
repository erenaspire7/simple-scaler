package provider

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Fake is an in-memory provider for tests.
type Fake struct {
	mu       sync.Mutex
	Servers  map[string]Server
	Now      func() time.Time
	FailNext int // number of upcoming Creates that fail
	n        int
}

func NewFake(now func() time.Time) *Fake {
	return &Fake{Servers: map[string]Server{}, Now: now}
}

func (f *Fake) Create(_ context.Context, name string) (Server, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailNext > 0 {
		f.FailNext--
		return Server{}, fmt.Errorf("fake create failure")
	}
	f.n++
	s := Server{ID: name, Name: name, IP: fmt.Sprintf("10.0.0.%d", f.n), CreatedAt: f.Now()}
	f.Servers[name] = s
	return s, nil
}

func (f *Fake) List(context.Context) ([]Server, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Server, 0, len(f.Servers))
	for _, s := range f.Servers {
		out = append(out, s)
	}
	return out, nil
}

func (f *Fake) Delete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.Servers, id)
	return nil
}
