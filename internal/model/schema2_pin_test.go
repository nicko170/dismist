package model

import (
	"encoding/json"
	"testing"
)

// TestLegacyDigestSurvivesThePinRemoval pins the schema-1 legacy digest to
// what 1.0.0 computed for the same state. The stored management_ip is part of
// that projection: if the digest moved, every typed database holding a pinned
// AP would read as written by an older binary at its first start under 1.1.0
// and fall back to schema 1. The expected values came from the 1.0.0 code.
func TestLegacyDigestSurvivesThePinRemoval(t *testing.T) {
	key := []byte("digest-key-0123456789abcdef")
	state := State{
		Sites:    []Site{{ID: "home", Name: "Home", Country: "AU", Timezone: "Australia/Sydney"}},
		APs:      []APRecord{{ID: "a8-f7-d9-00-dc-37", Name: "ap01.home", SiteID: "home", LegacySourcePin: "203.0.113.247", Advanced: json.RawMessage(`{"LED":{"Brightness":40}}`)}},
		Networks: []Network{{ID: "internet", SiteID: "home", SSID: "INTERNET", PSK: "example-passphrase-01", VLANID: 1, Enabled: true}},
	}
	if got := LegacyDigest(key, state); got != "212d41539e627428d754250e8314f0859aefecb6f9869a603d78ab585828fb43" {
		t.Fatalf("pinned AP legacy digest moved: %s", got)
	}
	state.APs[0].LegacySourcePin = ""
	if got := LegacyDigest(key, state); got != "08cccca5d0d8bc2bceccf57f3af29c8b457eb42b52eebb4d1080c3f6efb21978" {
		t.Fatalf("unpinned AP legacy digest moved: %s", got)
	}
}
