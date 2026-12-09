package main

import "testing"

func TestParseMTSUpstreams(t *testing.T) {
	got, err := parseMTSUpstreams("127.0.0.1:10808,127.0.0.1:10809")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "127.0.0.1:10808" || got[1] != "127.0.0.1:10809" {
		t.Fatalf("unexpected endpoints: %#v", got)
	}
	for _, raw := range []string{
		"",
		"0.0.0.0:10808",
		"127.0.0.1:10808,127.0.0.1:10808",
		"127.0.0.1:10808,127.0.0.1:10809,127.0.0.1:10810,127.0.0.1:10811,127.0.0.1:10812",
	} {
		if _, err := parseMTSUpstreams(raw); err == nil {
			t.Fatalf("invalid upstream list accepted: %q", raw)
		}
	}
}

func TestMTSUpstreamPoolRoundRobin(t *testing.T) {
	pool := &mtsUpstreamPool{endpoints: []string{"127.0.0.1:10808", "127.0.0.1:10809", "127.0.0.1:10810"}}
	for i, want := range []string{"127.0.0.1:10808", "127.0.0.1:10809", "127.0.0.1:10810", "127.0.0.1:10808"} {
		if got := pool.nextEndpoint(); got != want {
			t.Fatalf("selection %d: got %s, want %s", i, got, want)
		}
	}
}
