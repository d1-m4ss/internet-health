package turbo

import (
	"reflect"
	"testing"
)

func TestTargets(t *testing.T) {
	r, h := Targets(" 192.168.1.1 ", []string{"fast.com", "8.8.8.8", "192.168.1.1", "1.1.1.1", "9.9.9.9", "8.8.8.8"}, []string{"4.4.4.4"})
	if r != "192.168.1.1" || !reflect.DeepEqual(h, []string{"8.8.8.8", "1.1.1.1"}) {
		t.Fatal(r, h)
	}
	_, h = Targets("", []string{"fast.com"}, []string{"192.168.1.1", "8.8.4.4", "8.8.4.4"})
	if !reflect.DeepEqual(h, []string{"8.8.4.4"}) {
		t.Fatal(h)
	}
}

func TestShortDuration(t *testing.T) {
	for in, want := range map[int64]string{5: "5 s", 60: "1 min", 75: "1 min 15 s", 3599: "59 min 59 s"} {
		if got := ShortDuration(in); got != want {
			t.Errorf("%d: %q", in, got)
		}
	}
}
