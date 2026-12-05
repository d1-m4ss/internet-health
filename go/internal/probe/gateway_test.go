package probe

import "testing"

func TestGatewayFromRoute(t *testing.T) {
	table := "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n" +
		"eth0\t00000000\t0101A8C0\t0003\t0\t0\t0\t00000000\t0\t0\t0\n" +
		"eth0\t0001A8C0\t00000000\t0001\t0\t0\t0\x00FFFFFF\t0\t0\t0\n"
	if g := GatewayFromRoute(table); g != "192.168.1.1" {
		t.Fatalf("got %q", g)
	}
	if g := GatewayFromRoute("Iface\tDestination\tGateway\tFlags\n"); g != "" {
		t.Fatalf("got %q", g)
	}
}
