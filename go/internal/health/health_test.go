package health

import (
	"testing"
	"time"
)

func TestLastErrorSurvivesASuccessfulCycle(t *testing.T) {
	now := time.Unix(1000, 0)
	s := New(now)
	s.CycleFailed("boom")
	s.CycleOK(now)
	snap, ok := s.Check(now, 30)
	if !ok || snap.LastError == nil || *snap.LastError != "boom" || snap.ErrorsInRow != 0 {
		t.Fatalf("%+v", snap)
	}
}
