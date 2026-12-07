package provider

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestULIDTime(t *testing.T) {
	// A real OrbStack machine ID, created 2026-12-06 21:42:07 UTC.
	got, err := ulidTime("01M96MX7M8YBFT47X4M044TCSN")
	if err != nil {
		t.Fatal(err)
	}
	if got.UnixMilli() != 1796593327752 {
		t.Fatalf("got %d", got.UnixMilli())
	}
	if _, err := ulidTime("nope"); err == nil {
		t.Fatal("want error for non-ULID")
	}
}

func TestListOnlyOwnedWithIPs(t *testing.T) {
	o := &OrbStack{Prefix: "burst-", run: func(_ context.Context, args ...string) ([]byte, error) {
		if strings.Join(args, " ") == "list -f json" {
			return []byte(`[
				{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","name":"burst-1","state":"running"},
				{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","name":"scaler-golden","state":"stopped"},
				{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","name":"burst-2","state":"running"}]`), nil
		}
		return []byte("burst-1        running  ubuntu  noble  arm64  9.0 MB  192.168.139.193\n" +
			"scaler-golden  stopped  ubuntu  noble  arm64  1.5 GB\n" +
			"burst-2        running  ubuntu  noble  arm64  9.0 MB\n"), nil
	}}
	got, err := o.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 owned servers, got %+v", got)
	}
	if got[0].IP != "192.168.139.193" || got[1].IP != "" {
		t.Fatalf("IPs wrong: %+v", got)
	}
	if got[0].CreatedAt.Before(time.Date(2016, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("bad CreatedAt %v", got[0].CreatedAt)
	}
}

func TestDeleteRefusesUnowned(t *testing.T) {
	o := &OrbStack{Prefix: "burst-", run: func(context.Context, ...string) ([]byte, error) {
		t.Fatal("orb must not be called")
		return nil, nil
	}}
	if err := o.Delete(context.Background(), "scaler-golden"); err == nil {
		t.Fatal("want refusal")
	}
}
