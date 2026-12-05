package pyfmt

import "testing"

func TestIntUnicodeAndHuge(t *testing.T) {
	for in, want := range map[string]int64{"３６００": 3600, "٣٦٠٠": 3600, " 1_0 ": 10, "-5": -5, "99999999999999999999": 1 << 62, "-99999999999999999999": -(1 << 62)} {
		if got, ok := Int(in); !ok || got != want {
			t.Errorf("Int(%q) = %d,%v want %d", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "1__0", "_1", "1e3", "٣a"} {
		if _, ok := Int(in); ok {
			t.Errorf("Int(%q) accepted", in)
		}
	}
}

func TestJSONString(t *testing.T) {
	if got := JSONString("Сайт<1>\"\n😀"); got != `"\u0421\u0430\u0439\u0442<1>\"\n\ud83d\ude00"` {
		t.Fatal(got)
	}
	if JSONStrings([]string{"a", "b"}) != `["a", "b"]` {
		t.Fatal()
	}
}
