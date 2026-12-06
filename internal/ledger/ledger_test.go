package ledger

import (
	"path/filepath"
	"testing"
	"time"
)

func perStartedHour(created, end time.Time) float64 {
	return float64(int(end.Sub(created)/time.Hour)+1) * 0.01
}

func TestSpentSurvivesRestartAndIsPerMonth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	nov := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	dec := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	must(t, l.Created("old", "", nov))
	must(t, l.Deleted("old", nov.Add(30*time.Minute))) // November only
	must(t, l.Created("a", "10.0.0.1", dec))
	must(t, l.Deleted("a", dec.Add(90*time.Minute))) // 2 hours
	must(t, l.Created("b", "10.0.0.2", dec.Add(2*time.Hour)))
	// b is still alive

	l2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	got := l2.Spent(dec.Add(2*time.Hour+10*time.Minute), perStartedHour)
	if want := 0.03; got < want-1e-9 || got > want+1e-9 {
		t.Fatalf("spent = %v, want %v (a: 2 periods, b: 1, November excluded)", got, want)
	}
}

func TestRecreatingKeepsOriginalCreationTime(t *testing.T) {
	l, _ := Open("")
	t1 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	must(t, l.Created("a", "", t1))
	must(t, l.Created("a", "10.0.0.1", t1.Add(time.Hour)))
	if !l.Entries["a"].Created.Equal(t1) || l.Entries["a"].IP != "10.0.0.1" {
		t.Fatalf("got %+v", l.Entries["a"])
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
