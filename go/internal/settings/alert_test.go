package settings

import (
	"reflect"
	"strings"
	"testing"
)

func TestAlertParseEdges(t *testing.T) {
	for _, raw := range []string{`{"enabled": false}}`, `{}]`, `{} x`, `[]`, `null`} {
		if _, _, err := ParseAlertPatch([]byte(raw), DefaultAlert()); err == nil {
			t.Errorf("%q accepted", raw)
		}
	}
	for i := 0; i < 30; i++ {
		_, _, err := ParseAlertPatch([]byte(`{"enabled": 1, "loss_pct": -1, "turbo": 2, "dns_ms": 0}`), DefaultAlert())
		if err == nil || !strings.Contains(err.Error(), "enabled must be a boolean") {
			t.Fatalf("got %v", err)
		}
	}
	got := KeyOrder([]byte(`{"b": {"x": 1, "y": [1, {"z": 2}]}, "a": "s", "c": 3, "b": 4}`))
	if !reflect.DeepEqual(got, []string{"b", "a", "c"}) {
		t.Fatalf("%v", got)
	}
}
