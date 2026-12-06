// Package provider creates, lists and deletes burst servers.
//
// Every implementation scopes itself to servers it owns (by name prefix or
// label), so List never returns the primary or anything else on the account.
package provider

import (
	"context"
	"time"
)

type Server struct {
	ID        string
	Name      string
	IP        string
	CreatedAt time.Time
}

type Provider interface {
	// Create starts a server and returns once it has an IP. It does not wait
	// for SSH or Docker; the deployer does that.
	Create(ctx context.Context, name string) (Server, error)
	// List returns every server this provider owns, including ones a previous
	// controller run created and never cleaned up.
	List(ctx context.Context) ([]Server, error)
	Delete(ctx context.Context, id string) error
}
