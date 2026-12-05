package pyfmt

import "testing"

func TestInt(t *testing.T) {
	for in, want := range map[string]int64{"5": 5, " 7 ": 7, "+3": 3, "-4": -4, "1_000": 1000, "007": 7} {
		if got, ok := Int(in); !ok || got != want {
			t.Fatalf("%q -> %d %v", in, got, ok)
		}
	}
	for _, in := range []string{"", " ", "abc", "1.5", "1__0", "_1", "1_", "+", "0x10", "5 5"} {
		if _, ok := Int(in); ok {
			t.Fatalf("%q must fail", in)
		}
	}
}

func TestFloatRepr(t *testing.T) {
	for in, want := range map[float64]string{0: "0.0", 1: "1.0", 22.5: "22.5", 0.1: "0.1", 100: "100.0", 1e-5: "1e-05",
		1.5e-7: "1.5e-07", 1e16: "1e+16", 123456789012345.0: "123456789012345.0", 0.0001: "0.0001", -2.25: "-2.25", 1e15: "1000000000000000.0"} {
		if got := Float(in); got != want {
			t.Fatalf("%v -> %q want %q", in, got, want)
		}
	}
}

func TestISOAndHTML(t *testing.T) {
	if ISO(1700000000) != "2023-11-14T22:13:20+00:00" {
		t.Fatal(ISO(1700000000))
	}
	if BadRequestHTML("a<b") != "<!doctype html>\n<html lang=en>\n<title>400 Bad Request</title>\n<h1>Bad Request</h1>\n<p>a&lt;b</p>\n" {
		t.Fatal("html")
	}
}

func TestCSVSafe(t *testing.T) {
	for in, want := range map[string]string{"=1+1": "'=1+1", " -2": "' -2", "ok": "ok", "\tx": "'\tx", "@a": "'@a", "a=": "a="} {
		if got := CSVSafe(in); got != want {
			t.Fatalf("%q -> %q", in, got)
		}
	}
}
